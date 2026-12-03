package indexer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const w3ReceiverSHA = "5e2f01ce781f6c57d5b606a34c3db560cd06bfec5866ebc29df1defe05b94243"

type w3ReceiverFixture struct {
	Files         map[string]string `json:"files"`
	MethodPath    string            `json:"method_path"`
	OldOwner      string            `json:"old_owner"`
	ExpectedOwner string            `json:"expected_owner"`
	OwnerNode     bool              `json:"owner_node"`
	Methods       int               `json:"methods"`
}

type w3ReceiverInput struct {
	Path     string `json:"path"`
	Language string `json:"language"`
	Bytes    int64  `json:"bytes"`
	SHA256   string `json:"sha256,omitempty"`
}

type w3ReceiverNode struct {
	ID       string         `json:"id"`
	Kind     graph.NodeKind `json:"kind"`
	Language string         `json:"language"`
	FilePath string         `json:"file_path"`
	Line     int            `json:"line"`
}

type w3ReceiverCut struct {
	Cut      string                     `json:"cut"`
	Rows     []json.RawMessage          `json:"rows"`
	Outgoing []json.RawMessage          `json:"outgoing"`
	Incoming []json.RawMessage          `json:"incoming"`
	Owners   map[string]*w3ReceiverNode `json:"owners"`
	Methods  map[string]*w3ReceiverNode `json:"methods"`
}

type w3ReceiverReceipt struct {
	Case           string            `json:"case"`
	Arm            string            `json:"arm"`
	FixtureSHA256  string            `json:"fixture_sha256"`
	BinarySHA256   string            `json:"binary_sha256"`
	RequestedPath  string            `json:"requested_path"`
	Shadow         bool              `json:"shadow"`
	FirstIndex     bool              `json:"first_index"`
	BulkLoader     bool              `json:"bulk_loader"`
	DrainedEdges   int               `json:"drained_edges"`
	ReceiverPasses int               `json:"receiver_passes"`
	Walk           []w3ReceiverInput `json:"walk"`
	Accepted       []w3ReceiverInput `json:"accepted"`
	Census         []string          `json:"census"`
	FileCount      int               `json:"file_count"`
	Cuts           []w3ReceiverCut   `json:"cuts"`
}

func TestW3MissingReceiverNative(t *testing.T) {
	input, err := os.ReadFile("testdata/w3-missing-receiver/fixture-spec.json")
	require.NoError(t, err)
	require.Equal(t, w3ReceiverSHA, fmt.Sprintf("%x", sha256.Sum256(input)))
	var spec map[string]w3ReceiverFixture
	require.NoError(t, json.Unmarshal(input, &spec))
	cases := []string{"go-missing", "go-present", "go-rekey", "go-ambiguous", "rust-missing", "rust-present", "swift-missing", "swift-present", "kotlin-missing", "kotlin-present"}
	require.Len(t, spec, len(cases))
	exe, err := os.Executable()
	require.NoError(t, err)
	f, err := os.Open(exe)
	require.NoError(t, err)
	h := sha256.New()
	_, err = io.Copy(h, f)
	closeErr := f.Close()
	require.NoError(t, err)
	require.NoError(t, closeErr)
	binarySHA := fmt.Sprintf("%x", h.Sum(nil))
	archive := t.TempDir()
	dir := filepath.Join(archive, "missing-receiver")
	require.NoError(t, os.Mkdir(dir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture-spec.json"), input, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "binary.sha256"), []byte(binarySHA+"\n"), 0600))
	for _, name := range cases {
		fixture, ok := spec[name]
		require.True(t, ok)
		t.Run(name, func(t *testing.T) {
			caseDir := filepath.Join(dir, name)
			require.NoError(t, os.Mkdir(caseDir, 0700))
			for _, arm := range []struct{ name, route string }{{"AUTO", "auto"}, {"ORACLE-SHADOW", "shadow"}, {"ORACLE-DIRECT", "direct"}} {
				t.Run(arm.name, func(t *testing.T) {
					receipt := w3ReceiverRun(t, name, arm.name, arm.route, binarySHA, fixture)
					data, err := json.Marshal(receipt)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(filepath.Join(caseDir, arm.name+".json"), append(data, '\n'), 0600))
				})
			}
		})
	}
	if !t.Failed() {
		w3ReceiverArchive(t, archive)
	}
}

func w3ReceiverRun(t *testing.T, name, arm, route, binarySHA string, spec w3ReceiverFixture) w3ReceiverReceipt {
	t.Helper()
	root := t.TempDir()
	for path, data := range spec.Files {
		file := filepath.Join(root, filepath.FromSlash(path))
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0700))
		require.NoError(t, os.WriteFile(file, []byte(data), 0600))
	}
	for _, key := range []string{"GORTEX_SHADOW_MAX_FILES", "GORTEX_SHADOW_MAX_BYTES", "GORTEX_SHADOW_BUDGET_BYTES", "GORTEX_SHADOW_MAX_CONCURRENT", "GORTEX_STREAMING_FLUSH"} {
		t.Setenv(key, "")
	}
	switch route {
	case "shadow":
		t.Setenv("GORTEX_SHADOW_MAX_FILES", "1000000")
		t.Setenv("GORTEX_SHADOW_MAX_BYTES", "1073741824")
	case "direct":
		t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	case "auto": // Native defaults, not a forced shadow.
	default:
		t.Fatalf("unrecognized route %s", route)
	}
	cfg := config.Default().Index
	cfg.Workers = 2
	cfg.SkipUntrackedAssets = false
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	dbPath := filepath.Join(t.TempDir(), "native.sqlite")
	store, err := store_sqlite.Open(dbPath)
	require.NoError(t, err)
	closed := false
	t.Cleanup(func() {
		if !closed {
			require.NoError(t, store.Close())
		}
	})
	idx := New(store, reg, cfg, logger)
	defer idx.Close()
	idx.SetRootPath(root)
	idx.resolver.SetLogger(logger)
	receipt := w3ReceiverReceipt{Case: name, Arm: arm, FixtureSHA256: w3ReceiverSHA, BinarySHA256: binarySHA, RequestedPath: route}
	var mu sync.Mutex
	idx.w3Receiver = &w3ReceiverObservation{
		walk: func(path, language string, size int64) {
			receipt.Walk = append(receipt.Walk, w3ReceiverInput{Path: path, Language: language, Bytes: size})
		},
		accept: func(path, language string, data []byte) {
			mu.Lock()
			defer mu.Unlock()
			receipt.Accepted = append(receipt.Accepted, w3ReceiverInput{Path: path, Language: language, Bytes: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data))})
		},
		cut: func(stage string, store graph.Store) {
			receipt.Cuts = append(receipt.Cuts, w3ReceiverReadCut(t, name, stage, store, spec))
		},
		drain: func(count int) { receipt.DrainedEdges += count },
	}
	result, err := idx.IndexCtx(t.Context(), root)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Empty(t, result.Errors)
	require.Empty(t, result.FailedFiles)
	require.Zero(t, result.SkippedFiles)
	require.Zero(t, result.QuarantinedFiles)
	receipt.FileCount = result.FileCount
	require.Same(t, store, idx.graph)
	selected := logs.FilterMessage("indexer: shadow-swap decision").All()
	require.Len(t, selected, 1)
	fields := selected[0].ContextMap()
	for _, key := range []string{"shadow_taken", "first_index", "bulk_loader"} {
		require.IsType(t, false, fields[key])
	}
	receipt.Shadow = fields["shadow_taken"].(bool)
	receipt.FirstIndex = fields["first_index"].(bool)
	receipt.BulkLoader = fields["bulk_loader"].(bool)
	require.True(t, receipt.FirstIndex)
	require.True(t, receipt.BulkLoader)
	if route != "auto" {
		require.Equal(t, route == "shadow", receipt.Shadow)
	}
	if receipt.Shadow {
		require.Positive(t, receipt.DrainedEdges)
	} else {
		require.Zero(t, receipt.DrainedEdges)
	}
	receipt.ReceiverPasses = logs.FilterMessage("resolver: attribution sub-pass starting").FilterField(zap.String("pass", "rebind_go_method_receivers")).Len()
	if strings.HasPrefix(name, "go-") {
		require.Equal(t, 1, receipt.ReceiverPasses, "Go fixture needs a real resolver pass")
	}
	idx.Close()
	err = store.Close()
	closed = true
	require.NoError(t, err)
	reopened, err := store_sqlite.Open(dbPath)
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.Close()) }()
	mtimes, err := reopened.FileMtimes("")
	require.NoError(t, err)
	for path, mtime := range mtimes {
		require.Positive(t, mtime)
		receipt.Census = append(receipt.Census, path)
	}
	slices.Sort(receipt.Census)
	receipt.Cuts = append(receipt.Cuts, w3ReceiverReadCut(t, name, "publication", reopened, spec))
	slices.SortFunc(receipt.Walk, func(a, b w3ReceiverInput) int { return strings.Compare(a.Path, b.Path) })
	slices.SortFunc(receipt.Accepted, func(a, b w3ReceiverInput) int { return strings.Compare(a.Path, b.Path) })
	t.Cleanup(func() {
		if t.Failed() {
			b, err := json.Marshal(receipt)
			require.NoError(t, err)
			t.Logf("W3_MISSING_RECEIVER_ACTUAL %s", b)
		}
	})
	w3ReceiverCheck(t, name, receipt, spec)
	return receipt
}

func w3ReceiverMethods(name string, spec w3ReceiverFixture) map[string]int {
	if name == "go-missing" {
		return map[string]int{spec.OldOwner + ".startApplyLaps": 20, spec.OldOwner + ".applyLap": 25, spec.OldOwner + ".finishApplyLaps": 38}
	}
	if strings.HasPrefix(name, "go-") {
		line := 3
		if name == "go-present" {
			line = 5
		}
		return map[string]int{spec.OldOwner + ".Touch": line}
	}
	line := 1
	if strings.HasPrefix(name, "rust-") || strings.HasSuffix(name, "-present") {
		line = 3
	}
	return map[string]int{spec.OldOwner + ".touch": line}
}

func w3ReceiverReadCut(t *testing.T, name, stage string, store graph.Store, spec w3ReceiverFixture) w3ReceiverCut {
	t.Helper()
	cut := w3ReceiverCut{Cut: stage, Rows: []json.RawMessage{}, Outgoing: []json.RawMessage{}, Incoming: []json.RawMessage{}, Owners: map[string]*w3ReceiverNode{}, Methods: map[string]*w3ReceiverNode{}}
	methods := w3ReceiverMethods(name, spec)
	// Select membership from the fixture's exact method IDs, not from their locals.
	// Keep any target from a selected method so the check can detect a wrong rekey.
	selected := func(e *graph.Edge) bool {
		_, exact := methods[e.From]
		return e.Kind == graph.EdgeMemberOf && exact && e.From != "internal/indexer/incremental_apply_laps.go::Indexer.applyLap"
	}
	record := func(e *graph.Edge) json.RawMessage {
		// Same logical edge codec as the B+ native fixture, including fields
		// omitted by response JSON.
		payload := struct {
			*graph.Edge
			ConfidenceBits uint64         `json:"confidence_bits"`
			Meta           map[string]any `json:"meta"`
		}{e, math.Float64bits(e.Confidence), e.Meta}
		b, err := json.Marshal([3]any{"E", [5]any{e.From, e.Kind, e.To, e.FilePath, e.Line}, payload})
		require.NoError(t, err)
		return b
	}
	readNode := func(id string) *w3ReceiverNode {
		n := store.GetNode(id)
		if n == nil {
			return nil
		}
		return &w3ReceiverNode{ID: n.ID, Kind: n.Kind, Language: n.Language, FilePath: n.FilePath, Line: n.StartLine}
	}
	ownerIDs := map[string]bool{spec.OldOwner: true, spec.ExpectedOwner: true}
	for path := range spec.Files {
		if path != "go.mod" && path != spec.MethodPath {
			_, receiver, _ := strings.Cut(spec.OldOwner, "::")
			ownerIDs[path+"::"+receiver] = true
		}
	}
	for edge := range store.EdgesByKind(graph.EdgeMemberOf) {
		if selected(edge) {
			cut.Rows = append(cut.Rows, record(edge))
			ownerIDs[edge.To] = true
		}
	}
	for id := range methods {
		cut.Methods[id] = readNode(id)
		for _, edge := range store.GetOutEdges(id) {
			if selected(edge) {
				cut.Outgoing = append(cut.Outgoing, record(edge))
			}
		}
	}
	for id := range ownerIDs {
		cut.Owners[id] = readNode(id)
		for _, edge := range store.GetInEdges(id) {
			if selected(edge) {
				cut.Incoming = append(cut.Incoming, record(edge))
			}
		}
	}
	for _, rows := range [][]json.RawMessage{cut.Rows, cut.Outgoing, cut.Incoming} {
		slices.SortFunc(rows, func(a, b json.RawMessage) int { return bytes.Compare(a, b) })
	}
	return cut
}

func w3ReceiverCheck(t *testing.T, name string, receipt w3ReceiverReceipt, spec w3ReceiverFixture) {
	t.Helper()
	language, _, _ := strings.Cut(name, "-")
	paths := make([]string, 0, len(spec.Files))
	var walk, accepted []w3ReceiverInput
	for path, data := range spec.Files {
		paths = append(paths, path)
		input := w3ReceiverInput{Path: path, Language: language, Bytes: int64(len(data))}
		if path == "go.mod" {
			input.Language = "manifest"
		} else {
			walk = append(walk, input)
		}
		input.SHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
		accepted = append(accepted, input)
	}
	// The Go manifest is a real cold module input, not a language file.
	require.ElementsMatch(t, walk, receipt.Walk)
	require.ElementsMatch(t, accepted, receipt.Accepted)
	require.ElementsMatch(t, paths, receipt.Census)
	require.Equal(t, len(walk), receipt.FileCount)
	require.Len(t, receipt.Cuts, 3)
	methods := w3ReceiverMethods(name, spec)
	require.Len(t, methods, spec.Methods)
	for i, stage := range []string{"native-raw-live", "after-main", "publication"} {
		cut := receipt.Cuts[i]
		require.Equal(t, stage, cut.Cut)
		owner := spec.ExpectedOwner
		present := spec.OwnerNode
		if i == 0 {
			owner = spec.OldOwner
			present = spec.OwnerNode && spec.OldOwner == spec.ExpectedOwner
		}
		require.Len(t, cut.Rows, len(methods), "%s selected rows: %s", stage, cut.Rows)
		require.Equal(t, cut.Rows, cut.Outgoing, "%s outgoing edges", stage)
		// Publication checks both SQLite adjacency directions; the shadow's
		// absent-node adjacency is an observation, not a prerequisite.
		if stage == "publication" {
			require.Equal(t, cut.Rows, cut.Incoming, "%s incoming edges", stage)
		}
		require.Contains(t, cut.Owners, owner)
		if present {
			node := cut.Owners[owner]
			require.NotNil(t, node, "%s owner %s", stage, owner)
			require.Equal(t, owner, node.ID)
			require.Equal(t, language, node.Language)
			require.Contains(t, []graph.NodeKind{graph.KindType, graph.KindInterface}, node.Kind)
		} else {
			require.Nil(t, cut.Owners[owner], "%s phantom %s", stage, owner)
		}
		for id, node := range cut.Owners {
			if id == spec.OldOwner && id != owner {
				require.Nil(t, node, "%s phantom %s", stage, id)
			} else if id != spec.OldOwner {
				require.NotNil(t, node, "%s actual declaration %s", stage, id)
				require.Equal(t, id, node.ID)
				require.Equal(t, language, node.Language)
				require.Contains(t, []graph.NodeKind{graph.KindType, graph.KindInterface}, node.Kind)
			}
		}
		seen := map[string]bool{}
		for _, row := range cut.Rows {
			var parts []json.RawMessage
			require.NoError(t, json.Unmarshal(row, &parts))
			require.Len(t, parts, 3)
			var edge graph.Edge
			require.NoError(t, json.Unmarshal(parts[2], &edge))
			line, ok := methods[edge.From]
			require.True(t, ok, "%s unexpected method %s", stage, edge.From)
			require.NotContains(t, seen, edge.From)
			seen[edge.From] = true
			method := cut.Methods[edge.From]
			require.NotNil(t, method)
			require.Equal(t, &w3ReceiverNode{ID: edge.From, Kind: graph.KindMethod, Language: language, FilePath: spec.MethodPath, Line: line}, method)
			require.Equal(t, graph.EdgeMemberOf, edge.Kind)
			require.Equal(t, spec.MethodPath, edge.FilePath)
			require.Equal(t, owner, edge.To)
			require.Equal(t, line, edge.Line)
		}
	}
}

func w3ReceiverArchive(t *testing.T, dir string) {
	t.Helper()
	var data bytes.Buffer
	z := gzip.NewWriter(&data)
	a := tar.NewWriter(z)
	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("fixture archive is not regular: %s", path)
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if err := a.WriteHeader(&tar.Header{Name: filepath.ToSlash(name), Mode: 0600, Size: info.Size()}); err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		_, err = io.Copy(a, f)
		closeErr := f.Close()
		if err != nil {
			return err
		}
		return closeErr
	}))
	require.NoError(t, a.Close())
	require.NoError(t, z.Close())
	const chunk = 3072
	whole := data.Bytes()
	count := (len(whole) + chunk - 1) / chunk
	encoded := base64.StdEncoding.EncodedLen(len(whole))
	require.Positive(t, count)
	require.LessOrEqual(t, encoded, 1<<20, "native fixture encoded archive exceeds 1 MiB")
	fmt.Printf("W3_BPLUS_FIXTURE_BEGIN native %d %d %x\n", count, encoded, sha256.Sum256(whole))
	for i := 0; i < count; i++ {
		part := whole[i*chunk : min((i+1)*chunk, len(whole))]
		fmt.Printf("W3_BPLUS_FIXTURE_CHUNK native %d %x %s\n", i, sha256.Sum256(part), base64.StdEncoding.EncodeToString(part))
	}
	fmt.Printf("W3_BPLUS_FIXTURE_END native %x\n", sha256.Sum256(whole))
}
