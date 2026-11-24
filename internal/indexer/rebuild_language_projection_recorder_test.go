package indexer

import (
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// rebuildRecorderSite mirrors the native Graph's five-field logical key.
// The recorded FilePath is not the input path, even when empty or foreign.
type rebuildRecorderSite struct {
	From, To, FilePath string
	Kind               graph.EdgeKind
	Line               int
}

func rebuildRecorderSiteOf(e *graph.Edge) rebuildRecorderSite {
	return rebuildRecorderSite{From: e.From, To: e.To, FilePath: e.FilePath, Kind: e.Kind, Line: e.Line}
}

type rebuildRecorderNodeClaim struct {
	RawPath, RecordedPath string
	MixedRecordedPaths    bool
}

// Read results only after the parse workers join and err is nil. An absent
// key has no observed recorder. A present key with an empty claimant collided
// across literal inputs; no worker-order-dependent representative survives.
type rebuildRecorderCensus struct {
	mu          sync.Mutex
	root        string
	verified    map[string]string // borrowed exact export manifest; read only
	keysLeft    int
	textLeft    int
	err         error
	inputs      map[string]rebuildEvidenceRecorderInput // literal export-relative paths
	nodes       map[string]rebuildRecorderNodeClaim
	imports     map[rebuildRecorderSite]string // literal export-relative claimant
	nodeObjects map[string]*graph.Node
	edgeObjects map[*graph.Edge]rebuildRecorderSite
	shadowNodes int
	shadowSites int
}

func newRebuildRecorderCensus(root string, verified map[string]string, maxKeys, maxTextBytes int) *rebuildRecorderCensus {
	return &rebuildRecorderCensus{
		root: root, verified: verified, keysLeft: maxKeys, textLeft: maxTextBytes,
		inputs: make(map[string]rebuildEvidenceRecorderInput),
		nodes:  make(map[string]rebuildRecorderNodeClaim), imports: make(map[rebuildRecorderSite]string),
		nodeObjects: make(map[string]*graph.Node), edgeObjects: make(map[*graph.Edge]rebuildRecorderSite),
	}
}

func (c *rebuildRecorderCensus) take(textBytes int) bool {
	if c.keysLeft <= 0 || textBytes > c.textLeft {
		c.err = fmt.Errorf("native recorder census exceeded key or text budget")
		return false
	}
	c.keysLeft--
	c.textLeft -= textBytes
	return true
}

func (c *rebuildRecorderCensus) observe(input rebuildEvidenceRecorderInput, nodes []*graph.Node, edges []*graph.Edge) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	path, err := filepath.Rel(c.root, input.RawPath)
	literal := filepath.ToSlash(path)
	if _, ok := c.verified[literal]; err != nil || !ok || input.GraphPath == "" || input.Language == "" {
		c.err = fmt.Errorf("native recorder has an unbound input %q", input.RawPath)
		return
	}
	if _, exists := c.inputs[literal]; exists {
		c.err = fmt.Errorf("native recorder observed two batches for %q", literal)
		return
	}
	if !c.take(len(literal) + len(input.RawPath) + len(input.GraphPath) + len(input.Language) + len(input.Dispatch)) {
		return
	}
	c.inputs[literal] = input
	for _, n := range nodes {
		if n == nil || n.ID == "" { // Graph.AddBatch ignores these.
			continue
		}
		c.nodeObjects[n.ID] = n
		claim, seen := c.nodes[n.ID]
		switch {
		case !seen:
			if !c.take(len(n.ID) + len(n.FilePath)) {
				return
			}
			c.nodes[n.ID] = rebuildRecorderNodeClaim{RawPath: literal, RecordedPath: n.FilePath}
		case claim.RawPath == "":
			// Already collided. A third claimant does not count again.
		case claim.RawPath != literal:
			c.nodes[n.ID] = rebuildRecorderNodeClaim{}
			c.shadowNodes++
		case !claim.MixedRecordedPaths && claim.RecordedPath != n.FilePath:
			// The claimant stays unique, but an explicit recorded path is not.
			c.nodes[n.ID] = rebuildRecorderNodeClaim{RawPath: literal, MixedRecordedPaths: true}
		}
	}
	for _, e := range edges {
		if e == nil || (e.Kind != graph.EdgeImports && e.Kind != graph.EdgeReExports) {
			continue
		}
		key := rebuildRecorderSiteOf(e)
		if _, seen := c.edgeObjects[e]; !seen {
			if !c.take(0) {
				return
			}
			c.edgeObjects[e] = key
		} else if c.edgeObjects[e] != key {
			c.edgeObjects[e] = rebuildRecorderSite{} // A reused object has no unique old identity.
		}
		owner, seen := c.imports[key]
		switch {
		case !seen:
			if !c.take(len(key.From) + len(key.To) + len(key.FilePath) + len(key.Kind)) {
				return
			}
			c.imports[key] = literal
		case owner != "" && owner != literal:
			c.imports[key] = ""
			c.shadowSites++
		}
	}
}

// The pinned Graph stores AddBatch edge pointers (last exact batch claimant),
// and reindexEdges mutates the winning stored pointer. A new edge object
// does not inherit a claim by key, even if its payload is identical.
func (c *rebuildRecorderCensus) origin(edge *graph.Edge) (rebuildRecorderSite, string) {
	old, ok := c.edgeObjects[edge]
	if !ok {
		return rebuildRecorderSite{}, ""
	}
	return old, c.imports[old]
}

func (c *rebuildRecorderCensus) endpoint(g *graph.Graph, id string, placement graph.NodePlacement) string {
	claim := c.nodes[id]
	if claim.RawPath == "" || claim.MixedRecordedPaths || placement.FilePath != claim.RecordedPath {
		return ""
	}
	live := g.GetNode(id)
	if live == nil || live != c.nodeObjects[id] || live.FilePath != placement.FilePath || live.Kind != placement.Kind || live.RepoPrefix != placement.RepoPrefix {
		return ""
	}
	return claim.RawPath
}

func TestRebuildNativeRecorderCensusClaims(t *testing.T) {
	root := t.TempDir()
	const rawA = "decomposed-e\u0301.ts"
	const keyA = "repo/decomposed-é.ts"
	c := newRebuildRecorderCensus(root, map[string]string{rawA: "a", "b.vue": "b", "c.js": "c"}, 32, 4096)
	const id = "repo/shared"
	shared := &graph.Node{ID: id, FilePath: "repo/foreign.ts"}
	mixedA := &graph.Node{ID: "repo/mixed", FilePath: "repo/foreign.ts"}
	mixedB := &graph.Node{ID: "repo/mixed", FilePath: keyA}
	foreign := &graph.Node{ID: "repo/foreign-path-id", FilePath: "repo/b.vue", Language: "vue"}
	site := &graph.Edge{From: id, To: "unresolved::Widget", Kind: graph.EdgeReExports, FilePath: "repo/b.vue", Line: 9}
	otherLine := *site
	otherLine.Line++
	otherPath := *site
	otherPath.FilePath = ""
	otherKind := *site
	otherKind.Kind = graph.EdgeImports
	otherTarget := *site
	otherTarget.To = "repo/foreign-path-id"
	otherSource := *site
	otherSource.From = "repo/foreign-path-id"
	omitted := &graph.Edge{From: id, To: "unresolved::DoNotTouch", Kind: graph.EdgeCalls, FilePath: keyA, Line: 9}
	beforeSite, beforeOmitted, beforeForeign := *site, *omitted, *foreign

	c.observe(rebuildEvidenceRecorderInput{RawPath: filepath.Join(root, rawA), GraphPath: keyA, Language: "typescript", Dispatch: "bytes"},
		[]*graph.Node{shared, shared, mixedA, mixedB, foreign, nil, new(graph.Node)},
		[]*graph.Edge{site, site, &otherLine, &otherPath, &otherKind, &otherTarget, &otherSource, omitted, nil})
	require.NoError(t, c.err)
	require.Zero(t, c.shadowNodes)
	require.Zero(t, c.shadowSites)
	for _, raw := range []string{"b.vue", "c.js"} {
		c.observe(rebuildEvidenceRecorderInput{RawPath: filepath.Join(root, raw), GraphPath: "repo/" + raw, Language: "vue", Dispatch: "streaming"},
			[]*graph.Node{shared}, []*graph.Edge{site})
	}
	require.NoError(t, c.err)
	require.Len(t, c.inputs, 3)
	require.Len(t, c.nodes, 3)
	require.Len(t, c.imports, 6)
	require.Equal(t, 1, c.shadowNodes)
	require.Equal(t, 1, c.shadowSites)
	require.Contains(t, c.nodes, id)
	require.Empty(t, c.nodes[id].RawPath)
	require.Contains(t, c.imports, rebuildRecorderSiteOf(site))
	require.Empty(t, c.imports[rebuildRecorderSiteOf(site)])
	for _, e := range []*graph.Edge{&otherLine, &otherPath, &otherKind, &otherTarget, &otherSource} {
		require.Equal(t, rawA, c.imports[rebuildRecorderSiteOf(e)])
	}
	require.Equal(t, rebuildRecorderNodeClaim{RawPath: rawA, RecordedPath: "repo/b.vue"}, c.nodes[foreign.ID])
	require.Equal(t, rebuildRecorderNodeClaim{RawPath: rawA, MixedRecordedPaths: true}, c.nodes[mixedA.ID])
	require.Equal(t, "typescript", c.inputs[rawA].Language)
	require.Equal(t, keyA, c.inputs[rawA].GraphPath)
	require.NotContains(t, c.nodes, site.To, "an unobserved endpoint has no claimant")
	require.NotContains(t, c.imports, rebuildRecorderSiteOf(omitted))
	require.Equal(t, beforeOmitted, *omitted)
	require.Equal(t, beforeSite, *site)
	require.Equal(t, beforeForeign, *foreign)
}

func TestRebuildNativeRecorderCensusRefusesPartialEvidence(t *testing.T) {
	root := t.TempDir()
	input := rebuildEvidenceRecorderInput{RawPath: filepath.Join(root, "x.go"), GraphPath: "x.go", Language: "go", Dispatch: "bytes"}
	node := &graph.Node{ID: "x.go"}
	manifest := map[string]string{"x.go": "hash"}
	for _, c := range []*rebuildRecorderCensus{
		newRebuildRecorderCensus(root, nil, 8, 4096),
		newRebuildRecorderCensus(root, manifest, 1, 4096),
		newRebuildRecorderCensus(root, manifest, 8, 0),
	} {
		c.observe(input, []*graph.Node{node}, nil)
		require.Error(t, c.err)
		require.Empty(t, c.nodes)
		require.Equal(t, "x.go", node.ID)
	}
}

// This is an observation of one native closure and a read-only counterfactual,
// not a different guard run or a comparison of retained graph rows.
type rebuildClosureEvidence struct {
	hops                                   []rebuildClosureHop
	changed                                []rebuildClosureCaller
	unknownCallers                         []string
	unknownHops, callers, supportedCallers int
}

type rebuildClosureHop struct {
	Raw, Settled                       rebuildRecorderSite
	Recorder, FromRecorder, ToRecorder string
	From, To                           graph.NodePlacement
	Proved, Deferred                   bool
}

type rebuildClosureCaller struct {
	File, Recorder, Language      string
	Native, WithoutProvedDeferred []string
}

func (e *rebuildClosureEvidence) probe(g *graph.Graph, c *rebuildRecorderCensus, owners map[string]string) *resolver.RebuildProjectionClosureProbe {
	supported := func(lang string) bool { return lang == "go" || lang == "typescript" || lang == "javascript" }
	return &resolver.RebuildProjectionClosureProbe{
		Hop: func(edge *graph.Edge, from, to graph.NodePlacement) (bool, bool) {
			old, recorder := c.origin(edge)
			f, target := c.endpoint(g, edge.From, from), c.endpoint(g, edge.To, to)
			lang := owners[recorder]
			proved := lang != "" && owners[f] != "" && owners[target] != ""
			deferred := proved && !supported(lang)
			if !proved {
				e.unknownHops++
			}
			e.hops = append(e.hops, rebuildClosureHop{Raw: old, Settled: rebuildRecorderSiteOf(edge), Recorder: recorder,
				FromRecorder: f, ToRecorder: target, From: from, To: to, Proved: proved, Deferred: deferred})
			return deferred, proved
		},
		Caller: func(file string, native, without []string) {
			e.callers++
			n := g.GetNode(file)
			if n == nil || n.Kind != graph.KindFile || n.FilePath != file {
				e.unknownCallers = append(e.unknownCallers, file)
				return
			}
			owner := c.endpoint(g, file, graph.NodePlacement{Kind: n.Kind, FilePath: n.FilePath, RepoPrefix: n.RepoPrefix})
			lang := owners[owner]
			if lang == "" {
				e.unknownCallers = append(e.unknownCallers, file)
				return
			}
			if !supported(lang) {
				return
			}
			e.supportedCallers++
			if !slices.Equal(native, without) {
				e.changed = append(e.changed, rebuildClosureCaller{File: file, Recorder: owner, Language: lang, Native: native, WithoutProvedDeferred: without})
			}
		},
	}
}
