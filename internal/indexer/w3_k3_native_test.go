package indexer

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
)

var w3K3Stop = errors.New("W3 K3 selected native stopped before clones")

const w3K3Schema = "native-k3-v1"

type w3K3File struct {
	source, language string
	nodes []string
	edges []graph.EdgeIdentity
}

type w3K3Recorder struct {
	r *w3NativeRecorder
	selected, isolated, complete bool
	mu sync.Mutex
	inline map[string]w3K3File
	readErr error
	rootSHA string
	absent map[string]bool
}

func w3K3Live(language string) bool {
	return language == "go" || language == "javascript" || language == "typescript"
}

func (k *w3K3Recorder) trace(tag string, key, value any) {
	k.r.mu.Lock()
	defer k.r.mu.Unlock()
	k.r.write("native-k3-trace", [3]any{tag, key, value})
}

func (k *w3K3Recorder) captureInline(path, lang string, src []byte, nodes []*graph.Node, edges []*graph.Edge) {
	if !k.selected || !w3K3Live(lang) {
		return
	}
	f := w3K3File{source: fmt.Sprintf("%x", sha256.Sum256(src)), language: lang}
	for _, n := range nodes {
		f.nodes = append(f.nodes, n.ID)
	}
	for _, e := range edges {
		f.edges = append(f.edges, graph.EdgeIdentityFor(e))
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, exists := k.inline[path]; exists {
		k.readErr = fmt.Errorf("K3 duplicate inline extraction %q", path)
	}
	k.inline[path] = f
}

func (k *w3K3Recorder) fail(err error) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.readErr == nil {
		k.readErr = err
	}
	return err
}

func (k *w3K3Recorder) read(idx *Indexer, path string) ([]byte, error) {
	rel, ok := idx.sourceRelPath(path)
	if !ok {
		return nil, k.fail(fmt.Errorf("K3 source outside native root: %q", path))
	}
	if k.absent[rel] {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) { return nil, err }
		return nil, k.fail(fmt.Errorf("K3 formerly absent root input changed: %q", rel))
	}
	want := k.r.accepted[rel]
	if rel == "go.mod" {
		want = k.rootSHA
	} else if !w3K3Live(k.r.parsed[rel]) {
		return nil, k.fail(fmt.Errorf("K3 unselected source read: %q", rel))
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, k.fail(fmt.Errorf("K3 nonregular or missing source: %q: %v", rel, err))
	}
	src, err := os.ReadFile(path)
	got := fmt.Sprintf("%x", sha256.Sum256(src))
	if err != nil || want == "" || got != want {
		return nil, k.fail(fmt.Errorf("K3 source digest mismatch: %q: %v", rel, err))
	}
	k.trace("selected-source", rel, map[string]any{"sha256": got})
	return src, nil
}

// The D26 witness is deliberately single-root Go. Scope checks precede any
// native post-parse manifest reader that could open an alternate root input.
func (k *w3K3Recorder) checkRoot(idx *Indexer, manifests *coldManifestCensus) error {
	if idx.repoPrefix != "" || idx.contentSource() != nil || idx.contractCoreInputs != nil ||
		idx.deferResolve.Load() || idx.deferGlobalPasses.Load() || len(idx.trackedRepoModules) != 0 {
		return fmt.Errorf("K3 selected native requires single-root cold graph")
	}
	paths := []string{"go.work", "pnpm-workspace.yaml"}
	for _, m := range rootManifests() {
		if m.path != "go.mod" {
			paths = append(paths, m.path)
		}
	}
	k.absent = map[string]bool{}
	for _, path := range paths {
		if _, err := os.Lstat(filepath.Join(idx.rootPath, path)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("K3 alternate root input not authorized: %q: %v", path, err)
		}
		k.absent[path] = true
		k.trace("manifest-absent", path, true)
	}
	if manifests == nil || manifests.manifests["go.mod"] == nil {
		return fmt.Errorf("K3 missing native cold root manifest")
	}
	m := manifests.manifests["go.mod"]
	k.rootSHA = k.r.manifest.Files["go.mod"]
	if m.err != nil || k.rootSHA == "" || fmt.Sprintf("%x", sha256.Sum256(m.source)) != k.rootSHA {
		return fmt.Errorf("K3 unbound frozen go.mod: %v", m.err)
	}
	k.trace("manifest-present", "go.mod", map[string]any{"sha256": k.rootSHA, "tracked_repo_modules": []string{}})
	return nil
}

type w3K3Digest struct {
	Count int `json:"count"`
	XOR [32]byte `json:"xor"`
}

func (d *w3K3Digest) add(family string, key, value any) error {
	b, err := json.Marshal([3]any{family, key, value})
	if err != nil {
		return err
	}
	for i, x := range sha256.Sum256(b) {
		d.XOR[i] ^= x
	}
	d.Count++
	return nil
}

// Compare all retained primary payloads in the native graph, not only C3 rows.
// The full raw stream lets the offline verifier reconstruct both domains.
func (k *w3K3Recorder) hold(g *graph.Graph, repo string, lang map[string]string) (map[string]bool, map[graph.EdgeIdentity]bool, error) {
	removedNodes := map[string]bool{}
	removedEdges := map[graph.EdgeIdentity]bool{}
	var paths, ids []string
	for path, l := range lang {
		if l == "" || path == "" {
			return nil, nil, fmt.Errorf("K3 unclassified source: %q", path)
		}
		if !w3K3Live(l) {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	var wantN, wantE, gotN, gotE w3K3Digest
	for _, n := range g.AllNodes() {
		l := lang[n.FilePath]
		if l == "" || n.Kind == graph.KindContract {
			return nil, nil, fmt.Errorf("K3 unproved pre-seed native node %q (%q)", n.ID, n.FilePath)
		}
		if w3K3Live(l) {
			if err := wantN.add("N", n.ID, n); err != nil { return nil, nil, err }
		} else {
			ids = append(ids, n.ID)
			removedNodes[n.ID] = true
			k.trace("held-N", n.ID, n)
		}
	}
	edges := g.AllEdges()
	page := make([]*graph.Edge, 0, 4096)
	for _, e := range edges {
		l := lang[e.FilePath]
		if l == "" {
			return nil, nil, fmt.Errorf("K3 unproved native raw edge %v", w3NativeEdgeKey(e))
		}
		if w3K3Live(l) && !removedNodes[e.From] && !removedNodes[e.To] {
			if err := wantE.add("E", w3NativeEdgeKey(e), w3NativeEdgeValue(e)); err != nil { return nil, nil, err }
			continue
		}
		removedEdges[graph.EdgeIdentityFor(e)] = true
		k.trace("held-E", w3NativeEdgeKey(e), w3NativeEdgeValue(e))
		page = append(page, e)
		if len(page) == cap(page) {
			if g.RemoveEdgesExact(page) != len(page) { return nil, nil, fmt.Errorf("K3 raw edge removal differs") }
			page = page[:0]
		}
	}
	if g.RemoveEdgesExact(page) != len(page) { return nil, nil, fmt.Errorf("K3 raw edge removal differs") }
	if nn, ee := g.EvictFiles(paths); nn != len(ids) || ee != 0 {
		return nil, nil, fmt.Errorf("K3 eviction escaped frontier: nodes %d/%d, extra edges %d", nn, len(ids), ee)
	}
	if err := g.DeleteConstantValuesByFiles(repo, paths); err != nil { return nil, nil, err }
	if err := g.DeleteFileMetasByFiles(repo, paths); err != nil { return nil, nil, err }
	if err := g.DeleteCloneShingles(ids); err != nil { return nil, nil, err }
	if vals, err := g.ConstantValuesByNodeIDs(ids); err != nil || len(vals) != 0 {
		return nil, nil, fmt.Errorf("K3 held constant leak: %v", err)
	}
	if vals, err := g.FileMetasByPaths(repo, paths); err != nil || len(vals) != 0 {
		return nil, nil, fmt.Errorf("K3 held file sidecar leak: %v", err)
	}
	for _, n := range g.AllNodes() {
		if err := gotN.add("N", n.ID, n); err != nil { return nil, nil, err }
	}
	for _, e := range g.AllEdges() {
		if err := gotE.add("E", w3NativeEdgeKey(e), w3NativeEdgeValue(e)); err != nil { return nil, nil, err }
	}
	if wantN != gotN || wantE != gotE || g.NodeCount() != gotN.Count || g.EdgeCount() != gotE.Count {
		return nil, nil, fmt.Errorf("K3 retained raw primary payload differs")
	}
	for _, id := range ids {
		if g.GetNode(id) != nil || len(g.GetInEdges(id)) != 0 || len(g.GetOutEdges(id)) != 0 {
			return nil, nil, fmt.Errorf("K3 held adjacency still live: %q", id)
		}
	}
	k.trace("raw-selected", "all", map[string]any{"nodes": gotN, "edges": gotE, "held_nodes": len(ids), "held_edges": len(removedEdges)})
	return removedNodes, removedEdges, nil
}

func (k *w3K3Recorder) isolate(idx *Indexer, reg *contracts.Registry, inputs []coldConstantContractInput, manifests *coldManifestCensus) ([]coldConstantContractInput, error) {
	g, ok := idx.graph.(*graph.Graph)
	if !ok || !k.r.shadow || k.r.selected != 1 || k.r.err != nil || k.readErr != nil {
		return nil, fmt.Errorf("K3 native shadow/raw observer unavailable: %v / %v", k.r.err, k.readErr)
	}
	if err := k.checkRoot(idx, manifests); err != nil { return nil, err }
	if len(k.r.parsed) != len(k.r.accepted) || len(k.r.parsed) != len(k.r.admitted) {
		return nil, fmt.Errorf("K3 incomplete native effective-extractor census")
	}
	for path, lang := range k.r.parsed {
		sha := k.r.accepted[path]
		if sha == "" || k.r.admitted[path] == "" || lang == "" {
			return nil, fmt.Errorf("K3 unbound source %q", path)
		}
		k.trace("input", path, map[string]any{"sha256": sha, "extractor": lang, "live": w3K3Live(lang)})
		if !w3K3Live(lang) {
			reg.ReplaceFile(path, nil)
			delete(idx.contractCache, path)
		}
	}
	ns, es, err := k.hold(g, idx.repoPrefix, k.r.parsed)
	if err != nil { return nil, err }
	k.isolated = true
	idx.resolver.SetGraph(g)
	var selected []coldConstantContractInput
	refresh := map[string]bool{}
	for _, input := range inputs {
		if w3K3Live(k.r.parsed[input.path]) {
			if f, ok := k.inline[input.path]; !ok || f.language != input.language || f.source != fmt.Sprintf("%x", sha256.Sum256(input.source)) || refresh[input.path] {
				return nil, fmt.Errorf("K3 unbound constant refresh input %q", input.path)
			}
			refresh[input.path] = true
			selected = append(selected, input)
			k.trace("refresh-input", input.path, "constant-attempted")
		}
	}
	for path, file := range k.inline {
		if refresh[path] { continue }
		if !slices.ContainsFunc(file.nodes, func(id string) bool { return ns[id] }) &&
			!slices.ContainsFunc(file.edges, func(e graph.EdgeIdentity) bool { return es[e] || ns[e.To] || ns[e.From] }) {
			continue
		}
		src, err := k.read(idx, filepath.Join(idx.rootPath, path))
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(src)) != file.source {
			return nil, fmt.Errorf("K3 affected inline input mismatch %q: %v", path, err)
		}
		selected = append(selected, coldConstantContractInput{path: path, language: file.language, source: src})
		k.trace("refresh-input", path, "held-raw-claim")
	}
	return selected, nil
}

func w3K3RecordKey(c contracts.Contract) [5]string {
	return [5]string{c.RepoPrefix, c.ID, c.FilePath, c.SymbolID, string(c.Role)}
}

// json alone erases Go slice and number types in Meta. Annotate recursively
// using types at the actual native writer, without converting its payload.
func w3K3Typed(v any) any {
	if os.Getenv("W3_BPLUS_FLOOR") == "1" {
		return w3C5Meta(v)
	}
	switch vv := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(vv))
		for key, item := range vv { m[key] = w3K3Typed(item) }
		return []any{"map[string]interface {}", vv == nil, m}
	case []any:
		items := make([]any, 0, len(vv))
		for _, item := range vv { items = append(items, w3K3Typed(item)) }
		return []any{"[]interface {}", vv == nil, items}
	default:
		return []any{fmt.Sprintf("%T", v), v}
	}
}

func (k *w3K3Recorder) recordRows(reg *contracts.Registry, all []contracts.Contract) {
	// Read ByID once per occupied ID. All's representative order is captured
	// from the exact slice passed to the native writer, never by a second All.
	seen := map[string]bool{}
	for i, c := range all {
		k.trace("record", w3K3RecordKey(c), map[string]any{"all_ordinal": i, "contract": c, "typed_meta": w3K3Typed(c.Meta)})
		if !seen[c.ID] {
			seen[c.ID] = true
			for j, item := range reg.ByID(c.ID) {
				k.trace("occurrence", [2]any{c.ID, j}, map[string]any{"contract": item, "typed_meta": w3K3Typed(item.Meta)})
			}
		}
	}
	k.trace("registry-complete", "all", map[string]any{"records": len(all), "ids": len(seen)})
}

func (k *w3K3Recorder) election(c contracts.Contract, rank int, owner string, winner bool) {
	k.trace("election", w3K3RecordKey(c), map[string]any{"rank": rank, "owner": owner, "winner": winner})
}

func (k *w3K3Recorder) finish(reg *contracts.Registry) error {
	if !k.isolated || k.readErr != nil || k.r.err != nil {
		return fmt.Errorf("K3 selected native capture failed: %v / %v", k.readErr, k.r.err)
	}
	for _, c := range reg.All() {
		if c.Type == contracts.ContractDependency && c.FilePath == "go.mod" { continue }
		if !w3K3Live(k.r.parsed[c.FilePath]) {
			return fmt.Errorf("K3 selected registry contains held owner: %v", w3K3RecordKey(c))
		}
	}
	k.trace("complete", "selected", true)
	k.complete = k.r.err == nil
	if !k.complete { return k.r.err }
	return w3K3Stop
}

func TestW3K3SelectedNative(t *testing.T) {
	t.Run("held primary winner and exact edge key", func(t *testing.T) {
		g := graph.New()
		live := &graph.Node{ID: "live", Kind: graph.KindFile, FilePath: "a.ts"}
		winner := &graph.Node{ID: "shared", Kind: graph.KindType, FilePath: "z.py"}
		loser := &graph.Node{ID: "shared", Kind: graph.KindType, FilePath: "a.ts"}
		g.AddBatch([]*graph.Node{live, loser, winner}, nil)
		require.Equal(t, "z.py", g.GetNode("shared").FilePath, "fixture must have a held native winner")
		keep := &graph.Edge{From: "live", To: "unresolved::T", FilePath: "a.ts", Kind: graph.EdgeConsumes, Line: 2}
		drop := &graph.Edge{From: "live", To: "unresolved::T", FilePath: "z.py", Kind: graph.EdgeConsumes, Line: 3}
		incident := &graph.Edge{From: "live", To: "shared", FilePath: "a.ts", Kind: graph.EdgeReferences, Line: 4}
		g.AddBatch(nil, []*graph.Edge{keep, drop, incident})
		r := &w3NativeRecorder{out: t.TempDir(), writers: map[string]*w3NativeStreamWriter{}}
		t.Cleanup(func() { r.close(t) })
		k := &w3K3Recorder{r: r}
		ns, es, err := k.hold(g, "", map[string]string{"a.ts":"typescript", "z.py":"python"})
		require.NoError(t, err)
		require.Equal(t, map[string]bool{"shared": true}, ns)
		require.Len(t, es, 2)
		require.Nil(t, g.GetNode("shared"))
		require.Equal(t, []*graph.Edge{keep}, g.GetOutEdges("live"))
	})
	t.Run("unknown receipt and wrong route refuse", func(t *testing.T) {
		g := graph.New()
		g.AddNode(&graph.Node{ID: "x", Kind: graph.KindFile, FilePath: "x.go"})
		k := &w3K3Recorder{r: &w3NativeRecorder{}}
		_, _, err := k.hold(g, "", nil)
		require.ErrorContains(t, err, "unproved pre-seed native node")
		_, err = k.isolate(&Indexer{graph:g}, contracts.NewRegistry(), nil, nil)
		require.ErrorContains(t, err, "shadow/raw observer unavailable")
		require.False(t, k.complete)
	})
	t.Run("built empty differs from unfinished", func(t *testing.T) {
		r := &w3NativeRecorder{out: t.TempDir(), writers: map[string]*w3NativeStreamWriter{}}
		t.Cleanup(func() { r.close(t) })
		k := &w3K3Recorder{r:r, isolated:true}
		reg := contracts.NewRegistry()
		k.recordRows(reg, nil)
		require.ErrorIs(t, k.finish(reg), w3K3Stop)
		require.True(t, k.complete)
		k.complete = false
		k.readErr = fmt.Errorf("fixture held read")
		require.NotErrorIs(t, k.finish(reg), w3K3Stop)
		require.False(t, k.complete)
	})
}
