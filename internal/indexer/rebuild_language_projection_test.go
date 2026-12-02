package indexer

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
	"go.uber.org/zap"
)

const w3NativeRevision = "1a742a090f940dfcd9469f7bebda56352fc5edf3"

type w3NativeManifest struct {
	Commit string            `json:"commit"`
	Corpus string            `json:"corpus"`
	Scope  string            `json:"scope"`
	Files  map[string]string `json:"files"`
}

type w3NativeStreamWriter struct {
	f    *os.File
	buf  *bufio.Writer
	enc  *json.Encoder
	rows int
}

type w3NativeRecorder struct {
	mu       sync.Mutex
	out      string
	writers  map[string]*w3NativeStreamWriter
	err      error
	manifest w3NativeManifest
	admitted map[string]string
	accepted map[string]string
	parsed   map[string]string
	cuts     []string
	shadow   bool
	selected int
	drained  int
	orderSeq uint64
	r51CloneContext context.Context
	bplusSites      map[graph.R51Site]bool
	r51Limits *graph.R51Limits
	r51Header graph.R51Header
	r51Started bool
}

// Hooks execute on the real parser/consumer stacks. Report recorder errors on
// the test goroutine rather than calling testing.T.Fatal from a parse worker.
func (r *w3NativeRecorder) write(stream string, row any) {
	if r.err != nil {
		return
	}
	w := r.writers[stream]
	if w == nil {
		f, err := os.OpenFile(filepath.Join(r.out, stream+".ndjson"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			r.err = err
			return
		}
		buf := bufio.NewWriterSize(f, 256<<10)
		w = &w3NativeStreamWriter{f: f, buf: buf, enc: json.NewEncoder(buf)}
		r.writers[stream] = w
	}
	if err := w.enc.Encode(row); err != nil {
		r.err = fmt.Errorf("write %s row %d: %w", stream, w.rows+1, err)
		return
	}
	w.rows++
}

func (r *w3NativeRecorder) close(t *testing.T) {
	t.Helper()
	for name, w := range r.writers {
		if w.f == nil {
			continue
		}
		if err := w.buf.Flush(); err != nil {
			t.Errorf("flush %s: %v", name, err)
			if r.err == nil {
				r.err = err
			}
		}
		if err := w.f.Close(); err != nil {
			t.Errorf("close %s: %v", name, err)
			if r.err == nil {
				r.err = err
			}
		}
		w.f = nil
	}
}

// Response JSON omits Confidence and Meta. Keep both in logical evidence.
func w3NativeEdgeValue(e *graph.Edge) any {
	return struct {
		*graph.Edge
		ConfidenceBits uint64         `json:"confidence_bits"`
		Meta           map[string]any `json:"meta"`
	}{e, math.Float64bits(e.Confidence), e.Meta}
}

func w3NativeEdgeKey(e *graph.Edge) [5]any {
	return [5]any{e.From, e.Kind, e.To, e.FilePath, e.Line}
}

func (r *w3NativeRecorder) recordAccepted(path, digest string) {
	if old, ok := r.accepted[path]; ok {
		if old != digest && r.err == nil {
			r.err = fmt.Errorf("changed bytes on second native accepted read: %s", path)
		}
		return
	}
	if r.manifest.Files[path] != digest && r.err == nil {
		r.err = fmt.Errorf("accepted source does not match W3_MANIFEST: %s", path)
		return
	}
	r.accepted[path] = digest
	r.write("accepted-inputs", [3]any{"file", path, digest})
}

func (r *w3NativeRecorder) source(event, path, lang string, data []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	if event == "parse-source" {
		r.recordAccepted(path, digest)
	}
	row := [3]any{event, path, map[string]any{"language": lang, "bytes": len(data), "sha256": digest, "nil": data == nil}}
	r.write("native-events", row)
	if event == "prepared-source" {
		r.write("native-parse-facts", row)
	}
}

func (r *w3NativeRecorder) stream(path string, f *os.File, size int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h := sha256.New()
	n, err := io.Copy(h, io.NewSectionReader(f, 0, size))
	if err != nil || n != size {
		if r.err == nil {
			r.err = fmt.Errorf("streamed accepted source %s: read %d of %d bytes (%v)", path, n, size, err)
		}
		return
	}
	digest := fmt.Sprintf("%x", h.Sum(nil))
	r.recordAccepted(path, digest)
	r.write("native-events", [3]any{"stream-source", path, map[string]any{"bytes": n, "sha256": digest}})
}

func (r *w3NativeRecorder) parse(path, lang string, nodes []*graph.Node, edges []*graph.Edge) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if lang == "" {
		for _, n := range nodes {
			r.write("native-k3-typed", [3]any{"N", n.ID, w3K3Typed(n.Meta)})
			r.write("native-contracts-before-write", [3]any{"N", n.ID, n})
			r.typedStatus("native-contracts-before-write", n.ID, n.Meta)
		}
		for _, e := range edges {
			key := w3NativeEdgeKey(e)
			r.write("native-k3-typed", [3]any{"E", key, w3K3Typed(e.Meta)})
			r.write("native-contracts-before-write", [3]any{"E", key, w3NativeEdgeValue(e)})
			r.typedStatus("native-contracts-before-write", key, e.Meta)
		}
		return
	}
	if r.bplusSites != nil {
		if r.parsed[path] != "" {
			r.err = fmt.Errorf("B+ repeated parse: %q", path)
			return
		}
		if err := w3BPlusSelectSites(r.bplusSites, path, lang, edges); err != nil {
			r.err = err
			return
		}
	}
	r.parsed[path] = lang
	for i, n := range nodes {
		if n == nil {
			r.write("native-events", [3]any{"nil-raw-node", path, i})
			continue
		}
		r.raw("N", n.ID, n, path, i)
	}
	for i, e := range edges {
		if e == nil {
			r.write("native-events", [3]any{"nil-raw-edge", path, i})
			continue
		}
		r.raw("E", w3NativeEdgeKey(e), w3NativeEdgeValue(e), path, i)
	}
	r.write("native-events", [3]any{"parse-output", path, map[string]any{
		"language": lang, "sha256": r.accepted[path], "nodes": len(nodes), "edges": len(edges),
	}})
}

func (r *w3NativeRecorder) raw(family string, key, row any, path string, ordinal int) {
	if r.err != nil {
		return
	}
	payload, err := json.Marshal(row)
	if err != nil {
		r.err = err
		return
	}
	r.write("raw-admission", [3]any{family, key, json.RawMessage(payload)})
	if r.err != nil {
		return
	}
	r.write("native-raw-row-receipts", [3]any{family, key, map[string]any{
		"path": path, "source_sha256": r.accepted[path], "ordinal_in_file_family": ordinal,
		"raw_admission_line": r.writers["raw-admission"].rows, "value_sha256": fmt.Sprintf("%x", sha256.Sum256(payload)),
	}})
}

func (r *w3NativeRecorder) typedStatus(cut string, key any, meta map[string]any) {
	v, exists := meta["status_codes"]
	r.write("native-typed-status", [3]any{cut, key, map[string]any{
		"field": "status_codes", "exists": exists, "go_type": fmt.Sprintf("%T", v), "value": v,
	}})
	for child, value := range meta {
		r.nestedStatus(cut, key, []any{child}, value)
	}
}

func (r *w3NativeRecorder) nestedStatus(cut string, key any, path []any, value any) {
	switch v := value.(type) {
	case map[string]any:
		if codes, ok := v["status_codes"]; ok {
			r.write("native-typed-status", [3]any{cut, key, map[string]any{
				"field": "status_codes", "container_path": path,
				"exists": true, "go_type": fmt.Sprintf("%T", codes), "value": codes,
			}})
		}
		for field, child := range v {
			r.nestedStatus(cut, key, append(path, field), child)
		}
	case []any:
		for i, child := range v {
			r.nestedStatus(cut, key, append(path, i), child)
		}
	case []map[string]any:
		for i, child := range v {
			r.nestedStatus(cut, key, append(path, i), child)
		}
	}
}

func (r *w3NativeRecorder) event(name string, key, value any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch name {
	case "walk-admitted":
		path := key.(string)
		r.admitted[path] = value.(map[string]any)["language"].(string)
		if r.manifest.Files[path] == "" && r.err == nil {
			r.err = fmt.Errorf("native scanner admitted a path outside the manifest: %s", path)
		}
	case "path-selected":
		r.shadow = value.(map[string]any)["shadow"].(bool)
		r.selected++
		if r.r51Limits != nil && r.err == nil {
			decision, err := json.Marshal(value)
			if err != nil || r.selected != 1 {
				r.err = fmt.Errorf("R51 lineage: invalid or repeated route decision: %v", err)
				return
			}
			r.r51Header.Route = "direct"
			if r.shadow { r.r51Header.Route = "shadow" }
			r.r51Header.Selection = fmt.Sprintf("%x", sha256.Sum256(decision))
			name := "r51-native-lineage.ndjson"
			if r.bplusSites != nil {
				name = "bplus-native-writers.ndjson"
			}
			r.err = graph.R51Start(filepath.Join(r.out, name), r.r51Header, *r.r51Limits)
			r.r51Started = r.err == nil
		}
	case "shadow-drain-edge-batch":
		r.drained += value.(int)
	}
	if name == "c5-contract-batch" {
		r.w3C5RawRows(key.([]*graph.Node), value.([]*graph.Edge))
		return
	}
	r.write("native-events", [3]any{name, key, value})
	if name == "raw-parse-sidecar" || name == "raw-contract-records" || name == "constant-contract-lookup-attempted" {
		r.write("native-parse-facts", [3]any{name, key, value})
	}
	if vals, ok := value.([]contracts.Contract); ok {
		for i, c := range vals {
			r.typedStatus(name, [5]any{c.ID, c.FilePath, c.SymbolID, c.Line, i}, c.Meta)
		}
	}
}

func (r *w3NativeRecorder) order(class, event string, key, value any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.orderSeq++
	r.write("native-order", map[string]any{"sequence":r.orderSeq, "class":class, "event":event,
		"key":key, "value":value, "last_cut":func() string { if len(r.cuts)==0 {return ""}; return r.cuts[len(r.cuts)-1] }(),
		"shadow":r.shadow, "native_path_selected":r.selected == 1})
}

func (r *w3NativeRecorder) frameworkEvent(name, key string, value any) {
	switch v := value.(type) {
	case *graph.Edge:
		r.event(name, w3NativeEdgeKey(v), map[string]any{"edge": v, "confidence": v.Confidence})
	case map[string]any:
		if e, ok := v["edge"].(*graph.Edge); ok {
			oldTo := v["old_to"].(string)
			oldKey := w3NativeEdgeKey(e)
			oldKey[2] = oldTo
			r.event(name, oldKey, map[string]any{
				"edge": e, "new_key": w3NativeEdgeKey(e), "confidence": e.Confidence,
			})
			return
		}
		if proposal, ok := v["proposal"].(*graph.Edge); ok {
			r.event(name, w3NativeEdgeKey(proposal), v)
			return
		}
		r.event(name, key, v)
	default:
		r.event(name, key, value)
	}
}

func (r *w3NativeRecorder) cut(name string, g graph.Store) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return
	}
	r.cuts = append(r.cuts, name)
	start := time.Now()
	nodes, edges, builtins, builtinEdges := 0, 0, 0, 0
	node := func(n *graph.Node) {
		nodes++
		r.write(name, [3]any{"N", n.ID, n})
		if n.Kind == graph.KindBuiltin || graph.IsBuiltinStub(n.ID) {
			builtins++
			r.write("native-builtins", [3]any{name, n.ID, n})
		}
		if name == "publication" {
			if shape, ok := n.Meta["shape"]; ok {
				r.write("c5-native-shape-owner", [3]any{"shape-owner-meta", n.ID, w3C5Meta(n.Meta)})
				r.write("native-split-shapes", [3]any{"shape", n.ID, map[string]any{"go_type": fmt.Sprintf("%T", shape), "value": shape, "logical_node": n}})
			}
			if n.Kind == graph.KindContract {
				r.typedStatus("native-sqlite-node", n.ID, n.Meta)
				r.write("c5-native-sqlite", [3]any{"N", n.ID, w3C5Meta(n.Meta)})
			}
		}
	}
	edge := func(e *graph.Edge) {
		edges++
		key := w3NativeEdgeKey(e)
		r.write(name, [3]any{"E", key, w3NativeEdgeValue(e)})
		if graph.IsBuiltinStub(e.To) || graph.IsBuiltinStub(e.From) {
			builtinEdges++
			r.write("native-builtins", [3]any{name, key, map[string]any{"edge": e, "confidence": e.Confidence}})
		}
		if name == "publication" && (e.Kind == graph.EdgeProvides || e.Kind == graph.EdgeConsumes || e.Kind == graph.EdgeHandlesRoute) {
			r.typedStatus("native-sqlite-edge", key, e.Meta)
			r.write("c5-native-sqlite", [3]any{"E", key, w3C5Meta(e.Meta)})
		}
	}
	switch s := g.(type) {
	case *store_sqlite.Store:
		if err := s.W3ProjectionVisit(node, edge); err != nil && r.err == nil {
			r.err = err
		}
	case *graph.Graph:
		for _, n := range s.AllNodes() {
			node(n)
		}
		for _, e := range s.AllEdges() {
			edge(e)
		}
	default:
		r.err = fmt.Errorf("unrecognized native graph type at %s: %T", name, g)
		return
	}
	r.write("native-events", [3]any{"graph-cut", name, map[string]any{
		"type": fmt.Sprintf("%T", g), "nodes": nodes, "edges": edges, "builtin_nodes": builtins,
		"builtin_incident_edges": builtinEdges, "observation_ns": time.Since(start).Nanoseconds(),
	}})
	if r.r51CloneContext != nil && r.err == nil {
		r.err = r.w3R51CloneCut(r.r51CloneContext, name, g)
	}
	if r.r51Started && r.err == nil {
		graph.R51Observe("packet.cut", "closed", func() map[string]any { return map[string]any{"cut": name} })
	}
}

// Keep the SQLite database alongside these observations. These are actual
// stored FTS token documents and the native backend's ordered hits, not
// documents regenerated from projected graph nodes.
func (r *w3NativeRecorder) search(t *testing.T, g *store_sqlite.Store, dbPath string) {
	t.Helper()
	uri := url.URL{Scheme: "file", Path: dbPath, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	rows, err := db.QueryContext(t.Context(), `SELECT rowid, node_id, repo_prefix, tokens FROM symbol_fts ORDER BY rowid`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	for rows.Next() {
		var rowID int64
		var id string
		var repo, tokens sql.NullString
		require.NoError(t, rows.Scan(&rowID, &id, &repo, &tokens))
		r.write("native-search-documents", [3]any{"symbol_fts", id, map[string]any{
			"rowid": rowID, "repo_prefix": repo, "tokens": tokens,
		}})
	}
	require.NoError(t, rows.Err())
	require.Contains(t, r.writers, "native-search-documents", "final SQLite symbol corpus is empty")
	for _, query := range []string{"main", "OverlayFile", "GET", "POST", "http"} {
		hits, err := g.SearchSymbolsContext(t.Context(), query, 50)
		require.NoError(t, err)
		r.write("native-search-ordered", [3]any{"native_search_ordered", query, hits})
		r.w3C5Rank(t, g, query, hits)
	}
}

func w3NativeDigest(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	h := sha256.New()
	_, err = io.Copy(h, f)
	require.NoError(t, err)
	return fmt.Sprintf("%x", h.Sum(nil))
}

func w3NativeControlOut(t *testing.T) string {
	t.Helper()
	if out := os.Getenv("W3_OUT"); out != "" {
		return out
	}
	return t.TempDir()
}

func TestW3NativeStoredFacts(t *testing.T) {
	w3NativeStoredFacts(t, w3NativeControlOut(t))
}

func TestW3NativeStatusCodes(t *testing.T) {
	w3NativeStatusCodes(t, w3NativeControlOut(t))
}

func TestRebuildNativeLanguageProjection(t *testing.T) {
	w3NativeLanguageProjection(t, false)
}

func w3NativeLanguageProjection(t *testing.T, fixture bool) {
	t.Helper()
	root, out := os.Getenv("W3_ROOT"), os.Getenv("W3_OUT")
	manifestPath := os.Getenv("W3_MANIFEST")
	corpus, scope := os.Getenv("W3_CORPUS"), os.Getenv("W3_SCOPE")
	require.True(t, filepath.IsAbs(root) && filepath.IsAbs(out) && filepath.IsAbs(manifestPath))
	require.True(t, w3BPlusProjectionMode(corpus, scope, os.Getenv("W3_BPLUS_SMALL_FIXTURE"), fixture), "foreign projection corpus/scope/mode")
	entries, err := os.ReadDir(out)
	require.NoError(t, err)
	require.Empty(t, entries, "W3_OUT must be a fresh arm receipt directory")

	var manifest w3NativeManifest
	input, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(input, &manifest))
	require.Equal(t, corpus, manifest.Corpus)
	require.Equal(t, scope, manifest.Scope)
	require.NotEmpty(t, manifest.Files)
	require.NotEmpty(t, manifest.Commit)

	p1 := fixture && os.Getenv("W3_BPLUS_SMALL_FIXTURE") == "r53-external-p1"
	if p1 {
		require.True(t, w3R53P1Manifest(input), "foreign P1 manifest")
	}

	pathMode := os.Getenv("W3_NATIVE_PATH")
	if pathMode == "" {
		pathMode = "auto"
	}
	for _, key := range []string{"GORTEX_SHADOW_MAX_FILES", "GORTEX_SHADOW_MAX_BYTES", "GORTEX_SHADOW_BUDGET_BYTES", "GORTEX_SHADOW_MAX_CONCURRENT", "GORTEX_STREAMING_FLUSH"} {
		require.Empty(t, os.Getenv(key), "%s must not preselect the native write route", key)
	}
	switch pathMode {
	case "auto":
	case "direct":
		t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	case "shadow":
		// Prior native tests use this larger file ceiling; keep the ordinary
		// native byte and memory gates. Refuse on a real shadow-admission miss.
		t.Setenv("GORTEX_SHADOW_MAX_FILES", "1000000")
	default:
		t.Fatalf("unsupported W3_NATIVE_PATH: %q", pathMode)
	}

	cfg := config.Default().Index
	if corpus == "gortex" {
		loaded, err := config.Load(filepath.Join(root, ".gortex.yaml"))
		require.NoError(t, err)
		cfg = loaded.Index
	} else if fixture {
		cfg.Workers = 2
		cfg.SkipUntrackedAssets = false
	} else {
		cfg.Workers = 8 // P1 tests-included cold-arm recipe.
	}
    // Explicitly separate the format counterexample from any pinned corpus build.
    if os.Getenv("W3_PROFILE_FORMAT_CONTROL")=="1" {
        require.Regexp(t,"^format-control:[a-f0-9]{64}$",manifest.Commit)
        cfg.Languages=nil
        cfg.Content.IndexData=true
        cfg.SkipUntrackedAssets=false
    }
	dbPath := filepath.Join(out, "native.sqlite")
	g, err := store_sqlite.Open(dbPath)
	require.NoError(t, err)
	defer func() { require.NoError(t, g.Close()) }()
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	l, err := zap.NewProduction()
	require.NoError(t, err)
	idx := New(g, reg, cfg, l)
	idx.SetRootPath(root)
	defer idx.Close()

	r := &w3NativeRecorder{out: out, manifest: manifest, writers: map[string]*w3NativeStreamWriter{},
		admitted: map[string]string{}, accepted: map[string]string{}, parsed: map[string]string{}}
	defer r.close(t)
	for _, id := range reg.SupportedLanguages() {
        extractor, ok := reg.GetByLanguage(id)
        require.True(t, ok)
        r.event("profile-extractor",id,map[string]any{"type":fmt.Sprintf("%T",extractor),"id":extractor.Language(),"extensions":extractor.Extensions()})
    }
	if os.Getenv("W3_R51_CL") == "1" {
		r.r51CloneContext = t.Context()
		w3R51NativeClonePairs = r.w3R51ClonePairs
		defer func() { w3R51NativeClonePairs = nil }()
	}
	w3NativeInput, w3NativeStream, w3NativeRows = r.source, r.stream, r.parse
	w3NativeEvent, w3NativeGraphCut = r.event, r.cut
	externalCalls := 0
	externalCallsEnabled, externalCallsEnv := false, ""
	if p1 {
		w3NativeExternalCallCut = func(name string, g graph.Store, count int) {
			if name == w3R53P1Pre {
				externalCallsEnabled = idx.externalCallSynthesisEnabled()
				externalCallsEnv = os.Getenv("GORTEX_SYNTH_EXTERNAL_CALLS")
			}
			r.cut(name, g)
			if name == w3R53P1Post {
				externalCalls = count
			}
		}
		defer func() { w3NativeExternalCallCut = nil }()
	}
	resolver.W3NativeFrameworkEvent, resolver.W3NativeFrameworkCut = r.frameworkEvent, r.cut
	graph.W3NativeOrder, contracts.W3NativeRouterOrder = r.order, r.order
	r.order("capture", "begin", manifest.Commit, map[string]any{"corpus":corpus,"scope":scope,"manifest_sha256":fmt.Sprintf("%x",sha256.Sum256(input))})
	defer func() {
		w3NativeInput, w3NativeStream, w3NativeRows = nil, nil, nil
		w3NativeEvent, w3NativeGraphCut = nil, nil
		resolver.W3NativeFrameworkEvent, resolver.W3NativeFrameworkCut = nil, nil
		graph.W3NativeOrder, contracts.W3NativeRouterOrder = nil, nil
	}()

	r.event("recipe", "native", map[string]any{"revision": w3NativeRevision, "scope": scope, "corpus": corpus,
		"commit": manifest.Commit, "manifest_sha256": fmt.Sprintf("%x", sha256.Sum256(input)),
		"native_config": corpus == "gortex", "workers": cfg.Workers, "requested_path": pathMode,
		"go": runtime.Version(), "goos": runtime.GOOS, "goarch": runtime.GOARCH,
		"gomaxprocs": runtime.GOMAXPROCS(0), "k1_c1": false})
	k3Mode := os.Getenv("W3_NATIVE_K3")
	floorMode := os.Getenv("W3_BPLUS_FLOOR")
	require.Contains(t, []string{"", "1"}, floorMode)
	if floorMode == "1" {
		manifestSHA := fmt.Sprintf("%x", sha256.Sum256(input))
		require.True(t, w3BPlusManifestAllowed(manifestSHA, fixture), "foreign B+ manifest SHA")
		require.Equal(t, "full", os.Getenv("W3_PROFILE"))
		r.bplusSites = make(map[graph.R51Site]bool)
		if k3Mode == "selected" {
			require.Equal(t, "ORACLE-D72-SELECTED", filepath.Base(out))
			require.Empty(t, os.Getenv("W3_R51_CL"))
			require.Empty(t, os.Getenv("W3_BPLUS_WRITER_SITES"))
		} else {
			require.Equal(t, map[string]string{"ORACLE": "auto", "ORACLE-DIRECT": "direct"}[filepath.Base(out)], pathMode)
			require.Equal(t, "1", os.Getenv("W3_R51_CL"))
			require.NotEmpty(t, os.Getenv("W3_R51_LINEAGE_LIMITS"))
		}
	}
	if limitsPath := os.Getenv("W3_R51_LINEAGE_LIMITS"); limitsPath != "" {
		require.Empty(t, k3Mode, "selected native arm has its own receipt protocol")
		limits, err := os.ReadFile(limitsPath)
		require.NoError(t, err)
		r.r51Limits = &graph.R51Limits{}
		require.NoError(t, json.Unmarshal(limits, r.r51Limits))
		r.r51Header = graph.R51Header{Run: out, Native: w3NativeRevision, Corpus: corpus,
			Profile: os.Getenv("W3_PROFILE"), Manifest: fmt.Sprintf("%x", sha256.Sum256(input)),
			Observer: "b7ed4afe1ab55324cd2c401e36b21748b251c09b3c9dde1862a8ff849d97300a"}
		if floorMode == "1" {
			r.r51Header.Sites, r.r51Header.SitesSHA = w3BPlusLoadSites(t, out, r.r51Header.Manifest)
			exe, err := os.Executable()
			require.NoError(t, err)
			r.r51Header.Observer = w3NativeDigest(t, exe)
		}
		defer func() {
			if r.r51Started {
				graph.R51Abort(fmt.Errorf("R51 lineage: native test did not complete"))
				require.Error(t, graph.R51Finish())
			}
		}()
	}
	require.Contains(t, []string{"", "selected"}, k3Mode)
	k3 := &w3K3Recorder{r: r, selected: k3Mode == "selected", inline: map[string]w3K3File{}}
	w3K3RecordRows, w3K3Election = k3.recordRows, k3.election
	defer func() { w3K3RecordRows, w3K3Election = nil, nil }()
	if k3.selected {
		if !fixture {
			require.Equal(t, "gortex", corpus)
		}
		require.Contains(t, []string{"mixed", "supported"}, scope)
		require.Equal(t, "shadow", pathMode)
		w3K3Inline, w3K3Finish = k3.captureInline, k3.finish
		w3K3Isolate = func(i *Indexer, reg *contracts.Registry, inputs []coldConstantContractInput, m *coldManifestCensus) ([]coldConstantContractInput, error) {
			selected, err := k3.isolate(i, reg, inputs, m)
			if err == nil { w3K3Source = k3.read }
			return selected, err
		}
		w3NativeGraphCut = func(name string, g graph.Store) {
			if name != "after-main" { r.cut(name, g) }
		}
		defer func() { w3K3Inline, w3K3Finish, w3K3Isolate, w3K3Source = nil, nil, nil, nil }()
	}
	k3.trace("schema", "native", map[string]any{"schema": w3K3Schema,"selected":k3.selected,"scope":scope,"corpus":corpus,"manifest_sha256":fmt.Sprintf("%x",sha256.Sum256(input)),"revision":w3NativeRevision})
	start := time.Now()
	result, err := idx.IndexCtx(t.Context(), root)
	indexElapsed := time.Since(start)
	if floorMode == "1" {
		if !k3.selected {
			require.Equal(t, r.r51Header.Sites, r.bplusSites, "selected and actual raw writer sites differ")
		}
		r.write("bplus-writer-sites", w3BPlusSiteRow(r.bplusSites, fmt.Sprintf("%x", sha256.Sum256(input))))
	}
	if k3.selected {
		r.close(t)
		require.ErrorIs(t, err, w3K3Stop)
		require.NoError(t, r.err)
		require.True(t, k3.complete)
		require.Nil(t, result)
		require.True(t, r.shadow)
		require.Equal(t, 1, r.selected)
		require.Zero(t, r.drained)
		require.Equal(t, []string{"native-raw-live"}, r.cuts)
		streams := map[string]any{}
		for name, writer := range r.writers {
			streams[name] = map[string]any{"sha256": w3NativeDigest(t, filepath.Join(out, name+".ndjson")), "rows": writer.rows}
		}
		for _, name := range []string{"native-k3-trace","native-raw-live","raw-admission","native-raw-row-receipts","native-parse-facts","accepted-inputs"} {
			require.Contains(t, streams, name)
		}
		b, err := json.MarshalIndent(map[string]any{"revision":w3NativeRevision,"scope":scope,"corpus":corpus,"commit":manifest.Commit,
			"manifest_sha256":fmt.Sprintf("%x",sha256.Sum256(input)),"requested_path":pathMode,"shadow":r.shadow,"drained_edges":r.drained,
			"k3_selected":true,"k3_schema":w3K3Schema,"stop":"before-clones","index_ctx_with_observers_ns":indexElapsed.Nanoseconds(),"streams":streams}, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(out, "native-receipt.json"), append(b, '\n'), 0o600))
		t.Log("W3_K3_SELECTED COMPLETE before clones")
		return
	}
	if result != nil {
		r.event("native-result", "IndexCtx", result)
	}
	if err == nil && r.err == nil {
		require.NoError(t, g.CheckpointWAL())
		r.cut("publication", g)
		if (corpus == "gortex" || fixture) && scope == "mixed" && pathMode == "auto" {
			const stream = "native-content-fts"
			require.NoError(t, g.W3ProjectionContent(t.Context(), func(id, file, repo, body string, rowID, viewGen, ordinal int64) {
				r.write(stream, [3]any{"N", id, map[string]any{
					"body": body, "file_path": file, "repo_prefix": repo,
					"fts_rowid": rowID, "view_gen": viewGen, "ordinal": ordinal,
				}})
			}))
			require.Contains(t, r.writers, stream, "mixed D26 native content FTS is empty")
		}
		r.search(t, g, dbPath)
		if os.Getenv("W3_PROFILE_QUERIES") != "" { require.NoError(t,g.W3ProfileRank(t.Context())) }
	}
	if r.r51Started {
		if err != nil || r.err != nil { graph.R51Abort(fmt.Errorf("R51 lineage: incomplete native run")) }
		finishErr := graph.R51Finish()
		r.r51Started = false
		require.NoError(t, finishErr)
	} else if r.r51Limits != nil {
		t.Fatalf("R51 lineage: path selection did not open a journal: %v", r.err)
	}
	r.order("capture", "complete", manifest.Commit, map[string]any{"index_error":err!=nil})
	r.close(t)
	require.NoError(t, err)
	require.NoError(t, r.err)
	require.NotNil(t, result)
	require.Positive(t, result.FileCount)
	wantCuts := []string{"native-raw-live", "after-main", "pre-framework-1", "post-frameworks"}
	if (corpus == "gortex" || fixture) && scope == "mixed" {
		wantCuts = append(wantCuts, "post-external-calls")
	}
	if p1 {
		wantCuts = append(wantCuts, w3R53P1Pre, w3R53P1Post)
	}
	wantCuts = append(wantCuts, "publication")
	require.Equal(t, wantCuts, r.cuts)
	require.Equal(t, 1, r.selected, "native path decision must be observed once")
	if r.shadow {
		require.Positive(t, r.drained, "native shadow must drain graph edges to SQLite")
	} else {
		require.Zero(t, r.drained, "a direct comparison cannot include shadow drain rows")
	}
	if pathMode != "auto" {
		require.Equal(t, pathMode == "shadow", r.shadow, "requested native path not exercised")
	}
	require.NotEmpty(t, r.accepted)
	require.NotEmpty(t, r.parsed)
	checkSupported := func(event, path, lang string) {
		if scope != "supported" {
			return
		}
		// The frozen supported cohort includes config and manifest inputs.
		// Record their actual languages; this is not a D72 link-free proof.
		require.Contains(t, manifest.Files, path, "unlisted %s input %s", event, path)
		switch filepath.Base(path) {
		case ".gortex.yaml", ".gitignore", "go.mod", "go.sum", "go.work", "go.work.sum",
			"package.json", "package-lock.json", "tsconfig.json", "jsconfig.json":
			return
		}
		require.Contains(t, []string{"go", "javascript", "typescript", "tsx", "jsx"}, lang, "unsupported %s file %s", event, path)
	}
	walkLangs, parseLangs := map[string]int{}, map[string]int{}
	for path, lang := range r.admitted {
		walkLangs[lang]++
		checkSupported("admitted", path, lang)
	}
	for path, lang := range r.parsed {
		parseLangs[lang]++
		require.Contains(t, r.accepted, path, "no accepted-byte evidence for parsed file")
		checkSupported("parsed", path, lang)
	}

	receipt := map[string]any{"revision": w3NativeRevision, "source_export": "see overlay receipt and input pins",
		"scope": scope, "corpus": corpus, "commit": manifest.Commit, "requested_path": pathMode, "shadow": r.shadow,
		"manifest_sha256": fmt.Sprintf("%x", sha256.Sum256(input)),
		"drained_edges": r.drained, "accepted_files": len(r.accepted), "admitted_files": len(r.admitted), "parsed_files": len(r.parsed),
		"admitted_languages": walkLangs, "parsed_languages": parseLangs,
		"index_ctx_with_observers_ns": indexElapsed.Nanoseconds(), "nodes": g.NodeCount(), "edges": g.EdgeCount()}
	streams := map[string]any{}
	for name, writer := range r.writers {
		streams[name] = map[string]any{"sha256": w3NativeDigest(t, filepath.Join(out, name+".ndjson")), "rows": writer.rows}
	}
	receipt["streams"] = streams
	if p1 {
		receipt["p1_cuts"] = r.cuts
		receipt["p1_external_calls"] = externalCalls
		receipt["p1_external_calls_enabled"] = externalCallsEnabled
		receipt["p1_external_calls_env"] = externalCallsEnv
	}
	if floorMode == "1" {
		receipt["bplus_writers_sha256"] = w3NativeDigest(t, filepath.Join(out, "bplus-native-writers.ndjson"))
	} else if r.r51Limits != nil {
		receipt["r51_lineage_sha256"] = w3NativeDigest(t,filepath.Join(out,"r51-native-lineage.ndjson"))
	}
	if r.r51CloneContext != nil {
		for _, name := range []string{"checked", "native-raw-live", "pre-framework-1", "publication"} {
			require.Contains(t, streams, "r51-cl-native-"+name, "required R51 clone stream")
		}
	}
	for _, name := range []string{"raw-admission", "native-raw-row-receipts", "native-parse-facts", "accepted-inputs"} {
		require.Contains(t, streams, name, "required native fact stream")
	}
	b, err := json.MarshalIndent(receipt, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(out, "native-receipt.json"), append(b, '\n'), 0o600))
	t.Logf("native W3 captured cuts: %s %s %s shadow=%t", corpus, scope, pathMode, r.shadow)
}

// Stored-fact controls are not corpus observations. The seed is admitted to
// the actual backend just before the native registry's census; IndexCtx owns
// all subsequent writes, including the deferred shadow-to-SQLite drain.
func w3NativeStoredFacts(t *testing.T, out string) {
	t.Helper()
	require.True(t, filepath.IsAbs(out))
	entries, err := os.ReadDir(out)
	require.NoError(t, err)
	require.Empty(t, entries)
	for _, path := range []string{"direct", "shadow"} {
		for _, fixture := range []string{"bridges", "mybatis-convergence", "mybatis-window", "sql-convergence", "sql-window"} {
			orders := []string{"forward", "reverse"}
			if fixture == "bridges" {
				orders = orders[:1]
			}
			for _, order := range orders {
				name := path + "-" + fixture + "-" + order
				t.Run(name, func(t *testing.T) {
					dir := filepath.Join(out, name)
					require.NoError(t, os.Mkdir(dir, 0o700))
					w3NativeStoredArm(t, dir, path, fixture, order)
				})
			}
		}
	}
}

func w3NativeStoredArm(t *testing.T, dir, path, fixture, order string) {
	t.Helper()
	root := filepath.Join(dir, "input")
	require.NoError(t, os.Mkdir(root, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "anchor.go"), []byte("package witness\nfunc Anchor() {}\n"), 0o600))
	limit := "0"
	if path == "shadow" {
		limit = "1000000"
	}
	t.Setenv("GORTEX_SHADOW_MAX_FILES", limit)
	t.Setenv("GORTEX_STREAMING_FLUSH", "0")
	nodes, edges, selection, from := w3NativeFixture(t, fixture, order)
	_, err := resolver.NewFrameworkSynthesizerSelection(selection)
	require.NoError(t, err)
	cfg := config.Default().Index
	cfg.Workers = 1
	cfg.FrameworkSynthesizers = &selection
	g, err := store_sqlite.Open(filepath.Join(dir, "native.sqlite"))
	require.NoError(t, err)
	defer func() { require.NoError(t, g.Close()) }()
	registry := parser.NewRegistry()
	languages.RegisterAll(registry)
	idx := New(g, registry, cfg, zap.NewNop())
	idx.SetRootPath(root)
	defer idx.Close()
	r := &w3NativeRecorder{out: dir, writers: map[string]*w3NativeStreamWriter{}, admitted: map[string]string{},
		manifest: w3NativeManifest{Files: map[string]string{"anchor.go": w3NativeDigest(t, filepath.Join(root, "anchor.go"))}}}
	defer r.close(t)
	r.event("stored-facts-fixture", fixture, map[string]any{"requested_path": path, "seed_order": order, "enabled": selection})
	seeded := false
	w3NativeSeedFramework = func(s graph.Store) {
		for _, n := range nodes {
			r.write("fixture-seed", [3]any{"N", n.ID, n})
		}
		for _, e := range edges {
			r.write("fixture-seed", [3]any{"E", w3NativeEdgeKey(e), e})
		}
		s.AddBatch(nodes, edges)
		seeded = true
	}
	w3NativeEvent, w3NativeGraphCut = r.event, r.cut
	resolver.W3NativeFrameworkCut = r.cut
	actual := map[string][][5]any{}
	resolver.W3NativeFrameworkEvent = func(event, key string, row any) {
		r.frameworkEvent(event, key, row)
		if e, ok := row.(*graph.Edge); ok && e.From == from && (event == "mybatis-input" || event == "sql-callsite-input") {
			actual[event] = append(actual[event], w3NativeEdgeKey(e))
		}
	}
	resolver.W3NativeFrameworkTurn = func(when, name string, s graph.Store) {
		r.cut(when+"-"+name, s)
	}
	defer func() {
		w3NativeSeedFramework, w3NativeEvent, w3NativeGraphCut = nil, nil, nil
		resolver.W3NativeFrameworkEvent, resolver.W3NativeFrameworkCut, resolver.W3NativeFrameworkTurn = nil, nil, nil
	}()
	result, err := idx.IndexCtx(t.Context(), root)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NoError(t, g.CheckpointWAL())
	r.cut("publication", g)
	r.close(t)
	require.NoError(t, r.err)
	require.True(t, seeded)
	require.Equal(t, 1, r.selected)
	require.Equal(t, path == "shadow", r.shadow)
	if r.shadow {
		require.Positive(t, r.drained)
	} else {
		require.Zero(t, r.drained)
	}
	for _, name := range selection {
		require.Contains(t, r.cuts, "before-"+name)
		require.Contains(t, r.cuts, "after-"+name)
	}
	if fixture == "bridges" {
		// The forced occupied key occurred and the reverse edge was emitted.
		require.NotEmpty(t, g.GetOutEdges("Widget.ts::Widget"))
		require.NotEmpty(t, g.GetOutEdges("RCTWidget.m::RCTWidget"))
		return
	}
	family := "mybatis-input"
	if selection[0] == resolver.SynthSQLCallsite {
		family = "sql-callsite-input"
	}
	var want [][5]any
	for _, edge := range edges {
		// Graph may mutate the original pointers in place. The expected
		// input order is already serialized in fixture-seed (checked below).
		if edge.From == from {
			want = append(want, w3NativeEdgeKey(edge))
		}
	}
	require.Len(t, actual[family], len(want), "registry must actually consume all stored-fact control inputs")
	assertW3FixtureOrder(t, dir, from, actual[family])
}

func assertW3FixtureOrder(t *testing.T, dir, from string, observed [][5]any) {
	t.Helper()
	in, err := os.Open(filepath.Join(dir, "fixture-seed.ndjson"))
	require.NoError(t, err)
	defer func() { require.NoError(t, in.Close()) }()
	decoder := json.NewDecoder(in)
	var keys []json.RawMessage
	for {
		var row [3]json.RawMessage
		err := decoder.Decode(&row)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if string(row[0]) != `"E"` {
			continue
		}
		var edge graph.Edge
		require.NoError(t, json.Unmarshal(row[2], &edge))
		if edge.From == from {
			keys = append(keys, row[1])
		}
	}
	b, err := json.Marshal(observed)
	require.NoError(t, err)
	want, err := json.Marshal(keys)
	require.NoError(t, err)
	require.Equal(t, string(want), string(b), "observed order differs from forced order; inspect saved rows")
}

func w3NativeFixture(t *testing.T, fixture, order string) (nodes []*graph.Node, edges []*graph.Edge, selection []string, from string) {
	t.Helper()
	if fixture == "bridges" {
		return w3NativeBridgeFixture()
	}
	from, file := "caller.ts::client", "caller.ts"
	kind, suffix, via, winner := graph.KindFunction, "query.sql::found", "sql.callsite", "found"
	lang, restub := "sql", "missing"
	selection = []string{resolver.SynthSQLCallsite}
	mybatis := fixture == "mybatis-convergence" || fixture == "mybatis-window"
	if mybatis {
		from, file = "demo.Mapper::lookup", "mapper.xml"
		kind, suffix, via, winner = graph.KindMethod, "Mapper.java::Mapper.lookup", "mybatis.mapper", "lookup"
		lang = "java"
		selection = []string{resolver.SynthMyBatis}
	}
	nodes = []*graph.Node{
		{ID: from, Kind: graph.KindMethod, Name: "client", FilePath: file, Language: "typescript"},
		{ID: suffix, Kind: kind, Name: winner, FilePath: "binding.fixture", Language: lang, Meta: map[string]any{"receiver": "Mapper"}},
	}
	if mybatis {
		nodes[0].Language = "mybatis"
	}
	edge := func(target, query, payload string, line int) *graph.Edge {
		meta := map[string]any{"via": via, "fixture_payload": payload}
		if mybatis {
			meta["mybatis_namespace"], meta["mybatis_statement"] = "demo.Mapper", query
		} else {
			meta["sql_function"] = query
		}
		return &graph.Edge{From: from, To: target, Kind: graph.EdgeCalls, FilePath: file, Line: line, Origin: graph.OriginASTResolved, Meta: meta}
	}
	window := fixture == "mybatis-window" || fixture == "sql-window"
	previous := "unresolved::w3fixture::B"
	if window {
		// Distinct sites: these 4,999 moves cannot occupy either boundary key.
		for i := range 4999 {
			edges = append(edges, edge(fmt.Sprintf("unresolved::w3fixture::filler_%d", i), winner, "filler", i+10))
		}
		previous = suffix
	}
	first := edge("unresolved::w3fixture::A", winner, "A", 4)
	last := edge(previous, winner, "B", 4)
	if window {
		last = edge(previous, restub, "B", 4)
	}
	if order == "reverse" {
		first, last = last, first
	}
	edges = append(edges, first, last)
	return nodes, edges, selection, from
}

func w3NativeBridgeFixture() ([]*graph.Node, []*graph.Edge, []string, string) {
	from := "App.tsx::App"
	shared := "Module.kt::Both.open"
	peer := "Peer.kt::Peer.open"
	spec, manager := "Widget.ts::Widget", "RCTWidget.m::RCTWidget"
	nodes := []*graph.Node{
		{ID: from, Kind: graph.KindFunction, Name: "App", FilePath: "App.tsx", Language: "typescript", StartLine: 1},
		{ID: shared, Kind: graph.KindMethod, Name: "open", FilePath: "Module.kt", Language: "kotlin", StartLine: 4,
			Meta: map[string]any{"rn_module": "WidgetModule", "rn_method": "open", "expo_module": "WidgetModule", "expo_method": "open"}},
		{ID: peer, Kind: graph.KindMethod, Name: "open", FilePath: "Peer.kt", Language: "kotlin", StartLine: 2,
			Meta: map[string]any{"expo_module": "WidgetModule", "expo_method": "open"}},
		{ID: spec, Kind: graph.KindType, Name: "Widget", FilePath: "Widget.ts", Language: "typescript", StartLine: 9,
			Meta: map[string]any{"fabric_component": "Widget"}},
		{ID: manager, Kind: graph.KindType, Name: "RCTWidget", FilePath: "RCTWidget.m", Language: "objc", StartLine: 3,
			Meta: map[string]any{"fabric_component": "RCTWidget", "fabric_native": true}},
	}
	rn := func(line int) *graph.Edge {
		return &graph.Edge{From: from, To: "unresolved::rn::WidgetModule.open", Kind: graph.EdgeCalls, FilePath: "App.tsx", Line: line,
			Meta: map[string]any{"via": "rn.native", "rn_module": "WidgetModule", "rn_method": "open"}}
	}
	edges := []*graph.Edge{rn(30), rn(4), {From: spec, To: manager, Kind: graph.EdgeReferences, FilePath: "Widget.ts", Line: 9,
		Origin: graph.OriginASTResolved, Meta: map[string]any{"fixture_payload": "fabric-incumbent"}}}
	return nodes, edges, []string{resolver.SynthReactNative, resolver.SynthExpoModules, resolver.SynthFabric}, from
}

// Independently bind full fixture payloads, raw stored meta bytes, and the
// exact checked SQLite decode result. A read error is not an absent field.
func w3NativeStatusCodes(t *testing.T, out string) {
	t.Helper()
	require.True(t, filepath.IsAbs(out))
	entries, err := os.ReadDir(out)
	require.NoError(t, err)
	require.Empty(t, entries)
	dbPath := filepath.Join(out, "native.sqlite")
	g, err := store_sqlite.Open(dbPath)
	require.NoError(t, err)
	defer func() { require.NoError(t, g.Close()) }()
	r := &w3NativeRecorder{out: out, writers: map[string]*w3NativeStreamWriter{}}
	defer r.close(t)

	vals := []struct {
		name string
		meta map[string]any
	}{
		{name: "missing", meta: map[string]any{"keeper": "missing"}},
		{name: "empty", meta: map[string]any{"status_codes": []string{}, "keeper": "empty"}},
		{name: "strings", meta: map[string]any{"status_codes": []string{"201", "204"}, "keeper": "strings"}},
		{name: "integer_top", meta: map[string]any{"status_codes": []int{201, 204}, "keeper": "integer_top"}},
		{name: "integer_nested", meta: map[string]any{"contract_meta": map[string]any{"status_codes": []int{201, 204}, "keeper": "nested"}, "keeper": "top"}},
		{name: "wrong", meta: map[string]any{"status_codes": "201", "keeper": "wrong"}},
	}
	uri := url.URL{Scheme: "file", Path: dbPath, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	for _, val := range vals {
		id := "status.go::" + val.name
		for _, kind := range []graph.NodeKind{graph.KindContract, graph.KindFunction} {
			w3C5StatusNode := &graph.Node{ID: "status.go::owner", Kind: graph.KindFunction, Name: "owner", Language: "go", FilePath: "status.go"}
			require.NoError(t, g.AddBatchChecked([]*graph.Node{w3C5StatusNode}, nil))
			n := &graph.Node{ID: id + "::" + string(kind), Kind: kind, Name: val.name, Language: "go", FilePath: "status.go", Meta: val.meta}
			r.write("native-status-control", [3]any{"before-write", n.ID, n})
			r.typedStatus("before-write", n.ID, n.Meta)
			require.NoError(t, g.AddBatchChecked([]*graph.Node{n}, nil))
			if kind == graph.KindContract {
				r.w3C5StatusEdge(t, g, db, val.name, val.meta)
			}
			var raw []byte
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT meta FROM nodes WHERE id = ?`, n.ID).Scan(&raw))
			r.write("native-status-control", [3]any{"sqlite-meta-blob", n.ID, raw})
			got, err := g.GetNodesByIDsContext(t.Context(), []string{n.ID})
			if err != nil {
				r.write("native-status-control", [3]any{"sqlite-read-error", n.ID, err.Error()})
				continue
			}
			decoded := got[n.ID]
			if decoded == nil {
				r.write("native-status-control", [3]any{"sqlite-row-absent", n.ID, nil})
				continue
			}
			r.write("native-status-control", [3]any{"sqlite-decoded", n.ID, decoded})
			r.typedStatus("sqlite-decoded", n.ID, decoded.Meta)
		}
	}
	require.NoError(t, r.err)
	require.NoError(t, g.CheckpointWAL())
}
