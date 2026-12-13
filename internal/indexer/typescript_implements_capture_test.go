package indexer

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/tsx"
	"github.com/zzet/gortex/internal/parser/tsitter/typescript"
	"github.com/zzet/gortex/internal/progress"
	"go.uber.org/zap"
)

const tsCapturePilotManifestSHA = "66a68a5eb8cadde3353e85791ae1dbf33b750fa1e55331ae3cb0fc443b87e3f0"
const tsCaptureSelector = "^TestTypeScriptImplementsCapture$"

//go:embed testdata/typescript-implements/pilot-manifest.json
var tsCapturePilotManifest []byte

//go:embed testdata/typescript-implements/fixture-manifest.json
var tsCaptureFixtureManifest []byte

type tsCaptureManifest struct {
	Corpus string            `json:"corpus"`
	Commit string            `json:"commit,omitempty"`
	Tree   string            `json:"tree,omitempty"`
	Count  int               `json:"file_count"`
	Files  map[string]string `json:"files"`
}

type tsCaptureFile struct {
	Path     string `json:"path"`
	Language string `json:"language"`
	SHA256   string `json:"sha256"`
}

type tsCaptureNode struct {
	ID        string         `json:"id"`
	Repo      string         `json:"repo"`
	Path      string         `json:"file"`
	Name      string         `json:"name"`
	Kind      graph.NodeKind `json:"kind"`
	Language  string         `json:"language"`
	Flavor    string         `json:"flavor,omitempty"`
	Line      int            `json:"line"`
	EndLine   int            `json:"end_line"`
	Column    int            `json:"column"`
	EndColumn int            `json:"end_column"`
}

func tsCaptureEndpoint(n *graph.Node) *tsCaptureNode {
	if n == nil {
		return nil
	}
	flavor, _ := n.Meta["type_flavor"].(string)
	return &tsCaptureNode{n.ID, n.RepoPrefix, n.FilePath, n.Name, n.Kind, n.Language, flavor,
		n.StartLine, n.EndLine, n.StartColumn, n.EndColumn}
}

type tsCaptureEdge struct {
	*graph.Edge
	Meta           map[string]any `json:"meta"`
	ConfidenceBits string         `json:"confidence_bits"`
}

func tsCaptureFullEdge(e *graph.Edge) tsCaptureEdge {
	return tsCaptureEdge{e, e.Meta, fmt.Sprintf("%016x", math.Float64bits(e.Confidence))}
}

type tsCaptureRows struct {
	Nodes map[string]*tsCaptureNode `json:"endpoints"`
	Edges []tsCaptureEdge           `json:"rows"`
}

type tsCaptureCut struct {
	Name        string                               `json:"name"`
	Witness     *store_pebble.Witness                `json:"witness,omitempty"`
	Publication *store_pebble.LocalPublicationRecord `json:"publication,omitempty"`
	Files       []tsCaptureFile                      `json:"files"`
	Implements  tsCaptureRows                        `json:"implements"`
}

type tsCaptureDecl struct {
	File      string   `json:"file"`
	Name      string   `json:"name"`
	Kind      string   `json:"kind"`
	Start     uint32   `json:"start"`
	End       uint32   `json:"end"`
	NameStart uint32   `json:"name_start"`
	Line      uint32   `json:"line"`
	EndLine   uint32   `json:"end_line"`
	Methods   []string `json:"methods"`
}

type tsCaptureInputs struct {
	Boundary   string                              `json:"boundary"`
	Projection string                              `json:"projection"`
	Owners     map[string]*tsCaptureNode           `json:"owners"`
	Interfaces map[string][]string                 `json:"interface_methods"`
	Methods    map[string][]graph.MemberMethodInfo `json:"member_methods"`
	Existing   tsCaptureRows                       `json:"existing_implements"`
	Membership []tsCaptureEdge                     `json:"membership"`
}

type tsCaptureOffer struct {
	File     string           `json:"file"`
	Language string           `json:"language"`
	SHA256   string           `json:"receipt_sha256"`
	Nodes    []*tsCaptureNode `json:"nodes"`
	Edges    []tsCaptureEdge  `json:"edges"`
}

type tsCaptureArgs struct {
	root, output string
	fixture      bool
}

// A nil result without an error means the capture was not requested.
func tsCaptureLookupArgs() (*tsCaptureArgs, error) {
	root, hasRoot := os.LookupEnv("GORTEX_TS_CAPTURE_ROOT")
	output, hasOutput := os.LookupEnv("GORTEX_TS_CAPTURE_OUT")
	mode, hasMode := os.LookupEnv("GORTEX_TS_CAPTURE_FIXTURE")
	if !hasRoot && !hasOutput && !hasMode {
		return nil, nil
	}
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("GORTEX_TS_CAPTURE_ROOT must be an absolute directory")
	}
	if !filepath.IsAbs(output) {
		return nil, fmt.Errorf("GORTEX_TS_CAPTURE_OUT must be an absolute empty directory")
	}
	if hasMode && mode != "1" {
		return nil, fmt.Errorf("GORTEX_TS_CAPTURE_FIXTURE must be 1, got %q", mode)
	}
	return &tsCaptureArgs{root: root, output: output, fixture: hasMode}, nil
}

func tsCaptureCheckPilotManifest(body []byte) error {
	if got := tsCaptureSHA(body); got != tsCapturePilotManifestSHA {
		return fmt.Errorf("pilot manifest digest mismatch: got %s, want %s", got, tsCapturePilotManifestSHA)
	}
	return nil
}

func tsCaptureCheckOutput(output string) error {
	entries, err := os.ReadDir(output)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("capture output must be empty")
	}
	return nil
}

type tsCaptureTiming struct {
	NativeIndexAndDrainSeconds float64 `json:"native_index_and_drain_seconds"`
	RebuildSelectedSeconds     float64 `json:"rebuild_selected_seconds"`
	RebuildReopenReadSeconds   float64 `json:"rebuild_reopen_read_seconds"`
}

func TestTypeScriptImplementsCapture(t *testing.T) {
	args, err := tsCaptureLookupArgs()
	require.NoError(t, err)
	if args == nil {
		t.Skip("capture inputs not supplied")
	}
	manifestBytes := tsCapturePilotManifest
	if args.fixture {
		manifestBytes = tsCaptureFixtureManifest
	} else {
		require.NoError(t, tsCaptureCheckPilotManifest(manifestBytes))
	}
	var manifest tsCaptureManifest
	require.NoError(t, json.Unmarshal(manifestBytes, &manifest))
	require.NotEmpty(t, manifest.Files)
	require.Len(t, manifest.Files, manifest.Count)
	require.NoError(t, tsCaptureCheckOutput(args.output))

	// Both paths read the same isolated copy. The oracle independently checks
	// the input bytes before admitting them into its compiler host.
	corpus, src := rebuildInputFixture(t)
	files, err := tsCaptureCopyCorpus(args.root, corpus, manifest)
	require.NoError(t, err)
	decls := tsCaptureDeclarations(t, files)
	t.Setenv("GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
	t.Setenv("GORTEX_TEST_REBUILD_BUILD_STARTED", "")
	t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", "false")
	t.Setenv("GORTEX_RESOLVE_FROM_RECONCILE", "")
	cfg := config.Default().Index
	cfg.Workers = 2
	cfg.SkipUntrackedAssets = false
	var timing tsCaptureTiming
	native, nativeInputs := tsCaptureNative(t, corpus, cfg, manifest, files, &timing)
	selected, reopened, first, selectedInputs, offers := tsCaptureRebuild(t, src, cfg, manifest, files, &timing)
	t.Logf("capture timing: native_index_and_drain_seconds=%.6f rebuild_selected_seconds=%.6f rebuild_reopen_read_seconds=%.6f",
		timing.NativeIndexAndDrainSeconds, timing.RebuildSelectedSeconds, timing.RebuildReopenReadSeconds)
	exe, err := os.Executable()
	require.NoError(t, err)
	digest := tsCaptureBinarySHA(t, exe)
	require.Equal(t, selected.Witness, reopened.Witness)
	require.Equal(t, selected.Publication, reopened.Publication)
	require.Equal(t, selected.Files, reopened.Files)
	require.Equal(t, selected.Implements, reopened.Implements)
	receipt := struct {
		Schema          string             `json:"schema"`
		Manifest        tsCaptureManifest  `json:"manifest"`
		ManifestSHA     string             `json:"manifest_sha256"`
		Binary          string             `json:"binary_sha256"`
		Go              string             `json:"go"`
		Platform        string             `json:"platform"`
		Selector        string             `json:"selector"`
		Config          config.IndexConfig `json:"index_config"`
		Declarations    []tsCaptureDecl    `json:"declarations"`
		Cuts            []tsCaptureCut     `json:"cuts"`
		NativeInputs    tsCaptureInputs    `json:"native_inputs"`
		RebuildFirst    tsCaptureInputs    `json:"rebuild_file_graph_inputs"`
		RebuildSelected tsCaptureInputs    `json:"rebuild_selected_inputs"`
		RebuildOffers   []tsCaptureOffer   `json:"rebuild_parse_offers"`
		Timing          tsCaptureTiming    `json:"timing"`
	}{"typescript-implements-capture/v1", manifest, tsCaptureSHA(manifestBytes), digest, runtime.Version(),
		runtime.GOOS + "/" + runtime.GOARCH, tsCaptureSelector, cfg, decls, []tsCaptureCut{native, selected, reopened},
		nativeInputs, first, selectedInputs, offers, timing}
	f, err := os.OpenFile(filepath.Join(args.output, "capture.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	require.NoError(t, err)
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	writeErr := enc.Encode(receipt)
	closeErr := f.Close()
	require.NoError(t, writeErr)
	require.NoError(t, closeErr)
}

func tsCaptureSHA(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

func tsCaptureBinarySHA(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	h := sha256.New()
	_, readErr := io.Copy(h, f)
	closeErr := f.Close()
	require.NoError(t, readErr)
	require.NoError(t, closeErr)
	return fmt.Sprintf("%x", h.Sum(nil))
}

func tsCaptureCopyCorpus(root, dest string, manifest tsCaptureManifest) (map[string][]byte, error) {
	files := make(map[string][]byte, manifest.Count)
	err := fs.WalkDir(os.DirFS(root), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		expected, ok := manifest.Files[path]
		if !ok || !d.Type().IsRegular() {
			return fmt.Errorf("unexpected source path %q", path)
		}
		body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
		if err != nil {
			return err
		}
		if tsCaptureSHA(body) != expected {
			return fmt.Errorf("source digest mismatch: %s", path)
		}
		files[path] = body
		name := filepath.Join(dest, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			return err
		}
		return os.WriteFile(name, body, 0o600)
	})
	if err != nil {
		return nil, err
	}
	if len(files) != manifest.Count {
		return nil, fmt.Errorf("source manifest incomplete: copied %d files, want %d", len(files), manifest.Count)
	}
	return files, nil
}

type tsCaptureProgress func(string)

func (report tsCaptureProgress) Report(stage string, _, _ int) { report(stage) }

func tsCaptureNative(t *testing.T, root string, cfg config.IndexConfig, manifest tsCaptureManifest, files map[string][]byte, timing *tsCaptureTiming) (tsCaptureCut, tsCaptureInputs) {
	t.Helper()
	store := builderOpenStore(t, "typescript-implements-capture")
	idx := New(store, builderRegistry(), cfg, zap.NewNop())
	defer idx.Close()
	require.NoError(t, idx.checkRebuildProvidersOff())
	var inputs tsCaptureInputs
	ctx := progress.WithReporter(t.Context(), tsCaptureProgress(func(stage string) {
		if stage != "inferring interfaces" {
			return
		}
		require.Empty(t, inputs.Boundary, "inference boundary repeated")
		// The resolver reads the shadow until it has drained into SQLite.
		settled := idx.graph
		if compact, ok := settled.(graph.MemberMethodsByType); ok {
			inputs = tsCaptureProducerInputs(settled, "native-pre-inference", "compact", compact.MemberMethodsByType())
		} else {
			inputs = tsCaptureProducerInputs(settled, "native-pre-inference", "hydrated", tsCaptureJoinedMethods(settled))
		}
	}))
	start := time.Now()
	result, err := idx.IndexCtx(ctx, root)
	timing.NativeIndexAndDrainSeconds = time.Since(start).Seconds()
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotEmpty(t, inputs.Boundary, "no pre-inference observation")
	census, err := store.FileMetasForRepoContext(ctx, idx.RepoPrefix())
	require.NoError(t, err)
	cut := tsCaptureCut{Name: "native", Implements: tsCaptureImplementsRows(store)}
	for _, item := range census {
		body, ok := files[item.FilePath]
		require.True(t, ok, "Native indexed non-manifest path %q", item.FilePath)
		language, ok := idx.effectiveLanguage(item.FilePath, body)
		require.True(t, ok, "unknown effective language: %s", item.FilePath)
		cut.Files = append(cut.Files, tsCaptureFile{item.FilePath, language, manifest.Files[item.FilePath]})
	}
	require.NotEmpty(t, cut.Files, "Native admitted no files")
	tsCaptureSortFiles(cut.Files)
	return cut, inputs
}

func tsCaptureImplementsRows(r graph.Reader) tsCaptureRows {
	rows := tsCaptureRows{Nodes: map[string]*tsCaptureNode{}, Edges: []tsCaptureEdge{}}
	for edge := range r.EdgesByKind(graph.EdgeImplements) {
		rows.Edges = append(rows.Edges, tsCaptureFullEdge(edge))
		for _, id := range []string{edge.From, edge.To} {
			if _, known := rows.Nodes[id]; !known {
				rows.Nodes[id] = tsCaptureEndpoint(r.GetNode(id))
			}
		}
	}
	tsCaptureSortEdges(rows.Edges)
	return rows
}

func tsCaptureSortEdges(edges []tsCaptureEdge) {
	slices.SortFunc(edges, func(a, b tsCaptureEdge) int {
		if k := strings.Compare(a.From, b.From); k != 0 {
			return k
		}
		if k := strings.Compare(a.To, b.To); k != 0 {
			return k
		}
		if k := strings.Compare(a.FilePath, b.FilePath); k != 0 {
			return k
		}
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		aj, err := json.Marshal(a)
		if err != nil {
			panic(err)
		}
		bj, err := json.Marshal(b)
		if err != nil {
			panic(err)
		}
		return strings.Compare(string(aj), string(bj))
	})
}

func tsCaptureSortFiles(files []tsCaptureFile) {
	slices.SortFunc(files, func(a, b tsCaptureFile) int { return strings.Compare(a.Path, b.Path) })
}

func tsCaptureJoinedMethods(r graph.Reader) map[string][]graph.MemberMethodInfo {
	methods := map[string][]graph.MemberMethodInfo{}
	for e := range r.EdgesByKind(graph.EdgeMemberOf) {
		n := r.GetNode(e.From)
		if n == nil || n.Kind != graph.KindMethod {
			continue
		}
		methods[e.To] = append(methods[e.To], graph.MemberMethodInfo{
			MethodID: n.ID, Name: n.Name, FilePath: n.FilePath, StartLine: n.StartLine, RepoPrefix: n.RepoPrefix,
		})
	}
	return methods
}

func tsCaptureProducerInputs(r graph.Reader, boundary, projection string, methods map[string][]graph.MemberMethodInfo) tsCaptureInputs {
	inputs := tsCaptureInputs{boundary, projection, map[string]*tsCaptureNode{}, map[string][]string{}, methods, tsCaptureImplementsRows(r), []tsCaptureEdge{}}
	for e := range r.EdgesByKind(graph.EdgeMemberOf) {
		inputs.Membership = append(inputs.Membership, tsCaptureFullEdge(e))
	}
	tsCaptureSortEdges(inputs.Membership)
	for iface := range r.NodesByKind(graph.KindInterface) {
		// Keep the source payload, not a fresh syntax projection.
		names := []string{}
		switch raw := iface.Meta["methods"].(type) {
		case []string:
			names = append(names, raw...)
		case []any:
			for _, item := range raw {
				if name, ok := item.(string); ok {
					names = append(names, name)
				}
			}
		}
		slices.Sort(names)
		inputs.Interfaces[iface.ID] = slices.Compact(names)
		inputs.Owners[iface.ID] = tsCaptureEndpoint(iface)
	}
	for owner, rows := range methods {
		inputs.Owners[owner] = tsCaptureEndpoint(r.GetNode(owner))
		slices.SortFunc(rows, func(a, b graph.MemberMethodInfo) int {
			if k := strings.Compare(a.MethodID, b.MethodID); k != 0 {
				return k
			}
			if k := strings.Compare(a.Name, b.Name); k != 0 {
				return k
			}
			if k := strings.Compare(a.FilePath, b.FilePath); k != 0 {
				return k
			}
			if k := strings.Compare(a.RepoPrefix, b.RepoPrefix); k != 0 {
				return k
			}
			return a.StartLine - b.StartLine
		})
	}
	return inputs
}

func tsCaptureRebuild(t *testing.T, src *source.FilesystemSource, cfg config.IndexConfig, manifest tsCaptureManifest, files map[string][]byte, timing *tsCaptureTiming) (tsCaptureCut, tsCaptureCut, tsCaptureInputs, tsCaptureInputs, []tsCaptureOffer) {
	t.Helper()
	ctx := t.Context()
	root := src.FrozenRoot().Name()
	idx := New(graph.New(), builderRegistry(), cfg, zap.NewNop())
	defer idx.Close()
	require.NoError(t, idx.checkRebuildProvidersOff())
	req := rebuildBuildRequest{
		Root: root, ParseDir: t.TempDir(), ParseLimit: 32 << 20, Incarnation: rebuildTestIncarnation,
		Policy:  freezeRebuildParsePolicy(root, cfg),
		Recipes: map[string]rebuildDigest{"go": {1}, "typescript": {2}, "javascript": {3}, "json": {4}, "csharp": {5}, "protobuf": {6}},
		Bounds:  rebuildTransformBounds{CaptureBytes: 1024, FileBytes: 4 << 20},
		Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{2}, Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest},
	}
	headDir := filepath.Join(t.TempDir(), "head")
	exe, err := os.Executable()
	require.NoError(t, err)
	var selected, reopened tsCaptureCut
	var first, selectedInputs tsCaptureInputs
	var stages []store_pebble.Stage
	func() {
		start := time.Now()
		head, err := store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
		require.NoError(t, err)
		defer func() { require.NoError(t, head.Close()) }()
		err = idx.runRebuildCheckout(ctx, src, req, nil, false, exe,
			[]string{"-test.run=^TestRebuildBuildChildEntry$", "--"}, t.TempDir(), headDir,
			func(ctx context.Context, tables store_pebble.StageTables) error {
				if _, err := head.PublishStage(ctx, tables); err != nil {
					return err
				}
				stages = append(stages, tables.Witness.Stage)
				if tables.Witness.Stage == store_pebble.StageFileGraph {
					snap := head.OpenSnapshot()
					defer func() { require.NoError(t, snap.Close()) }()
					first = tsCaptureProducerInputs(snap, "rebuild-file-graph", "file-graph-raw", snap.MemberMethodsByType())
					return snap.ReadError()
				}
				return nil
			})
		require.NoError(t, err, "published stages: %v", stages)
		order := store_pebble.CoreStages()
		require.Equal(t, order[:], stages)
		selected, selectedInputs = tsCaptureRebuildCut(t, head, "rebuild-selected", manifest, files, true)
		timing.RebuildSelectedSeconds = time.Since(start).Seconds()
	}()
	func() {
		start := time.Now()
		head, err := store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
		require.NoError(t, err)
		defer func() { require.NoError(t, head.Close()) }()
		reopened, _ = tsCaptureRebuildCut(t, head, "rebuild-reopened", manifest, files, false)
		timing.RebuildReopenReadSeconds = time.Since(start).Seconds()
	}()
	offers := tsCaptureParseOffers(t, rebuildParseStore{dir: req.ParseDir, limit: req.ParseLimit})
	return selected, reopened, first, selectedInputs, offers
}

func tsCaptureRebuildCut(t *testing.T, head *store_pebble.Head, name string, manifest tsCaptureManifest, files map[string][]byte, inputs bool) (tsCaptureCut, tsCaptureInputs) {
	t.Helper()
	w, publication, err := head.ReconcilePublication(nil)
	require.NoError(t, err)
	s := head.OpenSnapshot()
	defer func() { require.NoError(t, s.Close()) }()
	pinned, err := s.Publication()
	require.NoError(t, err)
	require.Equal(t, w, pinned)
	require.Equal(t, store_pebble.FullProfile, w.Profile)
	require.NoError(t, s.RequireStage(store_pebble.StageSearch))
	require.NoError(t, w.RequireRelationCoverage([]string{"typescript"}))
	cut := tsCaptureCut{Name: name, Witness: &w, Publication: &publication, Implements: tsCaptureImplementsRows(s)}
	seen := map[string]bool{}
	require.NoError(t, s.ManifestFiles(t.Context(), func(f store_pebble.ManifestFile) error {
		b, ok := files[f.Path]
		if !ok || seen[f.Path] || f.Kind != 'f' || f.Size != int64(len(b)) || f.Content != store_pebble.HeadDigest(blake3.Sum256(b)) || f.Language == "" {
			return fmt.Errorf("invalid rebuild manifest file %q", f.Path)
		}
		seen[f.Path] = true
		cut.Files = append(cut.Files, tsCaptureFile{f.Path, f.Language, manifest.Files[f.Path]})
		return nil
	}))
	require.NotEmpty(t, cut.Files)
	tsCaptureSortFiles(cut.Files)
	var tsPaths []string
	for _, item := range cut.Files {
		if item.Language == "typescript" {
			tsPaths = append(tsPaths, item.Path)
		}
	}
	require.NotEmpty(t, tsPaths, "no TypeScript files in the Full cut")
	require.NoError(t, s.RequireRelationCoverageContext(t.Context(), []string{"typescript"}, tsPaths))
	var observed tsCaptureInputs
	if inputs {
		observed = tsCaptureProducerInputs(s, "rebuild-selected-post-inference", "selected-compact", s.MemberMethodsByType())
	}
	require.NoError(t, s.ReadError())
	return cut, observed
}

func tsCaptureParseOffers(t *testing.T, store rebuildParseStore) []tsCaptureOffer {
	t.Helper()
	entries, err := os.ReadDir(store.dir)
	require.NoError(t, err)
	require.NotEmpty(t, entries, "missing private parse receipts")
	offers := make([]tsCaptureOffer, 0, len(entries))
	for _, entry := range entries {
		require.True(t, entry.Type().IsRegular(), entry.Name())
		key, err := hex.DecodeString(entry.Name())
		require.NoError(t, err)
		require.Len(t, key, len(rebuildDigest{}))
		raw, err := store.read(rebuildDigest(key))
		require.NoError(t, err)
		facts, err := store_pebble.DecodeContractParseFactsBase(raw)
		require.NoError(t, err, "parse receipt %s", entry.Name())
		offer := tsCaptureOffer{File: facts.File.FilePath, Language: facts.EffectiveLanguage, SHA256: tsCaptureSHA(raw)}
		for _, n := range facts.Nodes {
			switch n.Kind {
			case graph.KindMethod, graph.KindType, graph.KindInterface:
				offer.Nodes = append(offer.Nodes, tsCaptureEndpoint(n))
			}
		}
		for _, e := range facts.Edges {
			if e.Kind == graph.EdgeImplements || e.Kind == graph.EdgeMemberOf {
				offer.Edges = append(offer.Edges, tsCaptureFullEdge(e))
			}
		}
		tsCaptureSortEdges(offer.Edges)
		offers = append(offers, offer)
	}
	slices.SortFunc(offers, func(a, b tsCaptureOffer) int {
		if k := strings.Compare(a.File, b.File); k != 0 {
			return k
		}
		return strings.Compare(a.SHA256, b.SHA256)
	})
	return offers
}

func tsCaptureDeclarations(t *testing.T, files map[string][]byte) []tsCaptureDecl {
	t.Helper()
	var decls []tsCaptureDecl
	for file, body := range files {
		grammar := typescript.GetLanguage()
		switch strings.ToLower(filepath.Ext(file)) {
		case ".ts", ".mts", ".cts":
		case ".tsx":
			grammar = tsx.GetLanguage()
		default:
			continue
		}
		tree, err := parser.ParseFile(body, grammar)
		require.NoError(t, err, file)
		func() {
			defer tree.Close()
			var walk func(*sitter.Node, int)
			walk = func(node *sitter.Node, owner int) {
				kind := node.Type()
				name := node.ChildByFieldName("name")
				switch kind {
				case "class_declaration", "abstract_class_declaration", "interface_declaration":
					if kind != "interface_declaration" {
						owner = -1
					}
					if name != nil {
						d := tsCaptureDecl{file, name.Content(body), kind, node.StartByte(), node.EndByte(), name.StartByte(),
							node.StartPoint().Row + 1, node.EndPoint().Row + 1, []string{}}
						if kind == "interface_declaration" {
							b := node.ChildByFieldName("body")
							if b != nil {
								for j := range int(b.NamedChildCount()) {
									member := b.NamedChild(j)
									if k := member.Type(); k != "method_signature" && k != "property_signature" {
										continue
									}
									for i := range int(member.NamedChildCount()) {
										id := member.NamedChild(i)
										if id.Type() == "property_identifier" {
											d.Methods = append(d.Methods, id.Content(body))
											break
										}
									}
								}
							}
						} else {
							owner = len(decls)
						}
						decls = append(decls, d)
					}
				case "method_definition":
					if owner >= 0 && name != nil && name.Type() == "property_identifier" {
						decls[owner].Methods = append(decls[owner].Methods, name.Content(body))
					}
				}
				for j := range int(node.NamedChildCount()) {
					walk(node.NamedChild(j), owner)
				}
			}
			walk(tree.RootNode(), -1)
		}()
	}
	for i := range decls {
		slices.Sort(decls[i].Methods)
		decls[i].Methods = slices.Compact(decls[i].Methods)
	}
	slices.SortFunc(decls, func(a, b tsCaptureDecl) int {
		if k := strings.Compare(a.File, b.File); k != 0 {
			return k
		}
		return int(a.Start) - int(b.Start)
	})
	return decls
}
