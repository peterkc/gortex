package indexer

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

const (
	p1Route        = "http::POST::/items"
	p1OmittedRoute = "http::POST::/partial"
	p1GoPayload    = "handler.go::Payload"
	p1HeldPayload  = "testdata/held.py::Payload"
	// Fixed unfiltered MinHash for the eight fixture shingle words, derived
	// outside Product from the 64 universal-hash slots and little-endian wire.
	p1CloneSignature = "YppYCAJlmRHEQf+IpG8QTzDyFwMWcOoTUhCtGd0kcgr6qNaHQNP7FZxhNivP7nLVlUZ3FMsbvibGV38J5uQyBVnx0AgCDsIetlL+EWRR4RErYYgCl0+mCRYoojH33YEEYOdRB5AnNCnNtFUbS4ClAM0uJAoSKjUH5xJMN1Pt2AMhWrsn1MbOCaaxuxFwpa07YMRnJtwQHimoX58MrHK/LujWJUFqYnwJDNOpAD5pHhqGN4YVP201EWWSkRJn54W0idxoFU83YBPdemUZwkrgLNGtqTA5lOQ3HC7CG9wO1DNjwbUS7koSH8+Czg6PjhYDNMLSNmcBiTJg1esCRNw0Iw=="
)

func TestRebuildP1StorageSemantic(t *testing.T) {
	for _, profile := range []store_pebble.Profile{store_pebble.FullProfile, store_pebble.DefaultProfile} {
		t.Run(string(profile), func(t *testing.T) {
			var oldCuts, newCuts []*p1StorageSnapshot
			oldHead, oldDir := buildP1StorageHead(t, p1StorageV0, profile, captureP1StorageCuts(t, &oldCuts))
			defer func() {
				for _, cut := range oldCuts {
					require.NoError(t, cut.close())
				}
				if oldHead != nil {
					require.NoError(t, oldHead.Close())
				}
			}()
			newHead, newDir := buildP1StorageHead(t, p1StorageV1, profile, captureP1StorageCuts(t, &newCuts))
			defer func() {
				for _, cut := range newCuts {
					require.NoError(t, cut.close())
				}
				if newHead != nil {
					require.NoError(t, newHead.Close())
				}
			}()
			for _, rev := range []struct {
				id   p1StorageRevision
				cuts []*p1StorageSnapshot
			}{{p1StorageV0, oldCuts}, {p1StorageV1, newCuts}} {
				for _, cut := range rev.cuts {
					p1AssertSemanticPrefix(t, cut.snap, rev.id, profile, cut.stage)
					if cut.stage == store_pebble.StageSearch {
						p1AssertSemanticSearch(t, cut.snap, rev.id)
					}
					require.NoError(t, cut.snap.ReadError())
				}
			}
			for _, cut := range append(oldCuts, newCuts...) {
				require.NoError(t, cut.close())
			}
			require.NoError(t, newHead.Close())
			newHead = nil
			require.NoError(t, oldHead.Close())
			oldHead = nil
			for _, tc := range []struct {
				revision p1StorageRevision
				dir      string
			}{{p1StorageV0, oldDir}, {p1StorageV1, newDir}} {
				t.Run(fmt.Sprintf("reopenedV%d", tc.revision), func(t *testing.T) {
					head, err := store_pebble.OpenHead(tc.dir, p1StorageIncarnation(tc.revision, profile), profile)
					require.NoError(t, err)
					defer func() { require.NoError(t, head.Close()) }()
					s := head.OpenSnapshot()
					defer func() { require.NoError(t, s.Close()) }()
					p1AssertSemanticPrefix(t, s, tc.revision, profile, store_pebble.StageSearch)
					p1AssertSemanticSearch(t, s, tc.revision)
					require.NoError(t, s.ReadError())
				})
			}
		})
	}
}

func p1AssertSemanticPrefix(t *testing.T, s *store_pebble.Snapshot, rev p1StorageRevision, profile store_pebble.Profile, stage store_pebble.Stage) {
	t.Helper()
	w, err := s.Publication()
	require.NoError(t, err)
	require.Equal(t, stage, w.Stage)
	require.Equal(t, profile, w.Profile)
	p1AssertSemanticManifest(t, s, rev)
	if stage == store_pebble.StageManifest {
		require.Empty(t, s.AllNodes())
		require.Empty(t, s.AllEdges())
		return
	}
	p1AssertSemanticNodes(t, s, rev, profile, stage)
	if stage == store_pebble.StageFileGraph {
		require.Empty(t, s.AllEdges(), "FileGraph is edge-free")
		require.Zero(t, s.EdgeCount())
	} else {
		p1AssertSemanticRelations(t, s, rev, profile, stage)
		p1AssertSemanticClone(t, s)
	}
	if stage == store_pebble.StageFileGraph || stage == store_pebble.StageRelations {
		_, err := s.ContractShapesContext(t.Context(), []string{p1GoPayload})
		var pending *store_pebble.ErrStagePending
		require.ErrorAs(t, err, &pending)
		require.Equal(t, &store_pebble.ErrStagePending{Need: store_pebble.StageContracts, Published: stage}, pending)
		require.Nil(t, s.GetNode(p1Route))
	} else {
		p1AssertSemanticContracts(t, s, rev, w)
	}
	if stage != store_pebble.StageSearch {
		var pending *store_pebble.ErrStagePending
		require.ErrorAs(t, s.RequireStage(store_pebble.StageSearch), &pending)
	}
	if stage == store_pebble.StageDerived || stage == store_pebble.StageSearch {
		require.Equal(t, []store_pebble.UnsupportedFamily{
			{Family: "analysis_cache", Reason: "D64"}, {Family: "blame", Reason: "D64"},
			{Family: "churn", Reason: "D64"}, {Family: "content_search", Reason: "D64"},
			{Family: "coverage", Reason: "D64"}, {Family: "releases", Reason: "D64"},
		}, w.Unsupported)
	}
	require.NoError(t, s.ReadError())
}

func p1AssertSemanticManifest(t *testing.T, s *store_pebble.Snapshot, rev p1StorageRevision) {
	t.Helper()
	paths := []string{"a.go", "control.ts", "gone.go", "handler.go", "observer.ts", "routes.go"}
	if rev == p1StorageV1 {
		paths = []string{"a.go", "control.ts", "handler.go", "observer.ts", "routes.go", "testdata/held.py"}
	}
	var files []store_pebble.ManifestFile
	require.NoError(t, s.ManifestFiles(t.Context(), func(f store_pebble.ManifestFile) error {
		files = append(files, f)
		return nil
	}))
	require.Len(t, files, len(paths), "complete admitted manifest")
	for i, path := range paths {
		raw := p1StorageSource(t, rev, path)
		lang := "go"
		switch path {
		case "testdata/held.py":
			lang = "python"
		case "control.ts", "observer.ts":
			lang = "typescript"
		}
		got := files[i]
		require.Equal(t, path, got.Path)
		require.Equal(t, lang, got.Language, path)
		require.Equal(t, byte('f'), got.Kind, path)
		require.EqualValues(t, len(raw), got.Size, path)
		require.Equal(t, store_pebble.HeadDigest(blake3.Sum256(raw)), got.Content, path)
		require.NotZero(t, got.Extractor, path)
		one, err := s.ManifestFile(path)
		require.NoError(t, err)
		require.Equal(t, got, one, "point manifest %s", path)
	}
}

func p1AssertSemanticNodes(t *testing.T, s *store_pebble.Snapshot, rev p1StorageRevision, profile store_pebble.Profile, stage store_pebble.Stage) {
	t.Helper()
	marker := 7
	if rev == p1StorageV1 {
		marker = 8
	}
	alphaMeta := map[string]any{"revision_marker": marker, "clone_sig": p1CloneSignature}
	if stage == store_pebble.StageFileGraph {
		alphaMeta = map[string]any{"revision_marker": marker, "clone_tokens": 80, "clone_shingles": []uint64{1, 3, 5, 7, 11, 13, 17, 19}}
	}
	file := &graph.Node{ID: "a.go", Name: "a.go", FilePath: "a.go", Kind: graph.KindFile, Language: "go"}
	alpha := &graph.Node{ID: "a.go::AlphaNeedleNeedle", Name: "AlphaNeedleNeedle", FilePath: "a.go", Kind: graph.KindFunction,
		Language: "go", StartLine: 3, EndLine: 6, Meta: alphaMeta}
	peer := &graph.Node{ID: "a.go::BetaNeedle", Name: "BetaNeedle", FilePath: "a.go", Kind: graph.KindFunction, Language: "go", StartLine: 8, EndLine: 8}
	want := []*graph.Node{file, alpha, peer}
	if profile == store_pebble.FullProfile {
		want = append(want, &graph.Node{ID: "a.go::AlphaNeedleNeedle::localMarker", Name: "localMarker", FilePath: "a.go",
			Kind: graph.KindLocal, Language: "go", StartLine: 4, EndLine: 4})
	} else {
		require.Nil(t, s.GetNode(p1Local), "default omits local")
	}
	got := s.GetFileNodes("a.go")
	got = append(got, &graph.Node{ID: "a.go::Extra", FilePath: "a.go", Name: "Extra", Kind: graph.KindFunction, Language: "go"})
	require.ElementsMatch(t, want, got, "complete a.go file-index rows")
	require.Equal(t, []*graph.Node{alpha}, s.FindNodesByName("AlphaNeedleNeedle"))
	for _, n := range want {
		require.Equal(t, n, s.GetNode(n.ID), "full node %s", n.ID)
	}
	require.Contains(t, s.GetRepoNodes(""), alpha)
	var alphaByKind []*graph.Node
	for n := range s.NodesByKind(graph.KindFunction) {
		if n.ID == "a.go::AlphaNeedleNeedle" {
			alphaByKind = append(alphaByKind, n)
		}
	}
	require.Equal(t, []*graph.Node{alpha}, alphaByKind)
	control := []*graph.Node{
		{ID: "control.ts", Name: "control.ts", Kind: graph.KindFile, FilePath: "control.ts", Language: "typescript"},
		{ID: "control.ts::CoverageAnchor", Name: "CoverageAnchor", Kind: graph.KindConstant, FilePath: "control.ts", Language: "typescript", StartLine: 1, EndLine: 1},
	}
	require.ElementsMatch(t, control, s.GetFileNodes("control.ts"), "complete unaffected file declarations")
	for _, n := range control {
		require.Equal(t, n, s.GetNode(n.ID))
	}
	probe := []*graph.Node{
		{ID: "observer.ts", Name: "observer.ts", Kind: graph.KindFile, FilePath: "observer.ts", Language: "typescript"},
		{ID: "observer.ts::ObserverProbe", Name: "ObserverProbe", Kind: graph.KindFunction, FilePath: "observer.ts", Language: "typescript", StartLine: 1, EndLine: 1},
	}
	require.ElementsMatch(t, probe, s.GetFileNodes("observer.ts"), "complete observer probe declarations")
	files := map[string]int{"a.go": 4, "control.ts": 2, "observer.ts": 2}
	if rev == p1StorageV0 {
		files["gone.go"] = 2
		require.ElementsMatch(t, []*graph.Node{
			{ID: "gone.go", Name: "gone.go", FilePath: "gone.go", Kind: graph.KindFile, Language: "go"},
			{ID: "gone.go::DepartedQuill", Name: "DepartedQuill", FilePath: "gone.go", Kind: graph.KindFunction, Language: "go", StartLine: 3, EndLine: 3},
		}, s.GetFileNodes("gone.go"))
		require.Nil(t, s.GetNode("testdata/held.py"))
	} else {
		require.Nil(t, s.GetNode("gone.go"))
		require.Nil(t, s.GetNode("gone.go::DepartedQuill"))
		require.Empty(t, s.GetFileNodes("gone.go"))
		require.Empty(t, s.FindNodesByName("DepartedQuill"))
		n := s.GetNode("testdata/held.py")
		require.NotNil(t, n)
		require.Equal(t, graph.KindFixture, n.Kind, "held fixture is not a plain file")
		require.Equal(t, "testdata/held.py", n.Name)
		require.Equal(t, "testdata/held.py", n.FilePath)
		require.Equal(t, "python", n.Language)
		require.Equal(t, true, n.Meta["fixture"])
		for _, n := range s.GetFileNodes("testdata/held.py") {
			require.NotEqual(t, graph.KindFile, n.Kind, "no plain held file")
			for _, key := range []string{"test_runner", "test_role", "is_test_file", "is_test"} {
				require.NotContains(t, n.Meta, key, "no late stamp on a held declaration")
			}
		}
		require.NotNil(t, s.GetNode(p1Held))
		require.NotNil(t, s.GetNode(p1HeldPayload))
	}
	for _, path := range []string{"a.go", "control.ts", "gone.go", "observer.ts"} {
		n, ok := files[path]
		got, err := s.FileMetadata("", path)
		require.NoError(t, err)
		want := graph.FileMetaRow{}
		if ok {
			raw := p1StorageSource(t, rev, path)
			d := blake3.Sum256(raw)
			want = graph.FileMetaRow{FilePath: path, ContentHash: hex.EncodeToString(d[:]), Size: len(raw), NodeCount: n}
		}
		require.Equal(t, want, got, "file metadata %s", path)
	}
	require.Equal(t, len(s.AllNodes()), s.NodeCount(), "node count reconciles to full primary scan")
}

func p1AssertSemanticRelations(t *testing.T, s *store_pebble.Snapshot, rev p1StorageRevision, profile store_pebble.Profile, stage store_pebble.Stage) {
	t.Helper()
	first := &graph.Edge{From: "a.go::AlphaNeedleNeedle", To: "a.go::BetaNeedle", Kind: graph.EdgeReferences, FilePath: "a.go", Line: 4,
		Confidence: math.Float64frombits(0x3fe0000000000001), Meta: map[string]any{"payload": map[string]any{
			"integer": int(7), "signed": int64(7), "unsigned": uint64(7), "float": float64(7), "text": "7",
			"bool": false, "null": nil, "list": []any{"start", map[string]any{"number": int(9)}},
		}}}
	second := &graph.Edge{From: "a.go::AlphaNeedleNeedle", To: "a.go::BetaNeedle", Kind: graph.EdgeReferences, FilePath: "a.go", Line: 5}
	out := s.GetOutEdges(p1Alpha)
	var repeated []*graph.Edge
	for _, e := range out {
		if e.Kind == graph.EdgeReferences && e.To == p1Peer && e.Line == 4 {
			repeated = append(repeated, e)
		}
	}
	require.Len(t, repeated, 1, "one first-payload row at repeated edge key")
	observed := repeated[0]
	p, ok := observed.Meta["payload"].(map[string]any)
	require.True(t, ok, "typed nested metadata map")
	require.IsType(t, int(0), p["integer"], "typed payload.integer")
	require.Contains(t, p, "null")
	require.Nil(t, p["null"])
	require.NotContains(t, p, "absent")
	require.Equal(t, uint64(0x3fe0000000000001), math.Float64bits(observed.Confidence), "first-payload confidence bits")
	require.Equal(t, first, observed, "first-payload complete edge")
	want := []*graph.Edge{first, second}
	if profile == store_pebble.FullProfile {
		want = append(want, &graph.Edge{From: "a.go::AlphaNeedleNeedle", To: "a.go::AlphaNeedleNeedle::localMarker", Kind: graph.EdgeReferences, FilePath: "a.go", Line: 4})
	}
	require.ElementsMatch(t, want, out, "complete supported outgoing rows")
	require.ElementsMatch(t, []*graph.Edge{first, second}, s.GetInEdges(p1Peer))
	byRepo, complete, err := s.GetInEdgesByNodeIDsFromRepos([]string{p1Peer}, []string{""})
	require.NoError(t, err)
	require.True(t, complete)
	require.ElementsMatch(t, []*graph.Edge{first, second}, byRepo[p1Peer])
	var peerByKind []*graph.Edge
	for e := range s.EdgesByKind(graph.EdgeReferences) {
		if e.From == p1Alpha && e.To == p1Peer {
			peerByKind = append(peerByKind, e)
		}
	}
	require.ElementsMatch(t, []*graph.Edge{first, second}, peerByKind)
	for _, kind := range []struct {
		id   string
		dir  graph.Direction
		want []*graph.Edge
	}{{p1Alpha, graph.DirectionForward, want}, {p1Peer, graph.DirectionBackward, []*graph.Edge{first, second}}} {
		adj, err := s.ReadKindAdjacency(t.Context(), kind.id, kind.dir, []graph.EdgeKind{graph.EdgeReferences})
		require.NoError(t, err)
		require.ElementsMatch(t, kind.want, adj.Edges)
		require.Equal(t, len(kind.want), adj.Total, "incident count without the omitted local/held edges")
	}
	fileAdj, err := s.ReadKindAdjacency(t.Context(), "a.go", graph.DirectionForward, []graph.EdgeKind{graph.EdgeReferences})
	require.NoError(t, err)
	require.Equal(t, 1, fileAdj.Total, "off-group edge between retained nodes still counts")
	if profile == store_pebble.DefaultProfile {
		require.Empty(t, s.GetOutEdges("a.go"))
		require.Empty(t, s.GetInEdges(p1Local))
	} else {
		require.Equal(t, []*graph.Edge{{From: "a.go", To: p1Alpha, Kind: graph.EdgeContains, FilePath: "a.go", Line: 3}}, s.GetOutEdges("a.go"))
	}
	require.Equal(t, len(s.AllEdges()), s.EdgeCount(), "materialized edge count")
	if rev == p1StorageV0 {
		require.NoError(t, s.RequireRelationCoverageContext(t.Context(), nil, nil))
		require.Equal(t, []*graph.Edge{{From: p1Gone, To: p1Alpha, Kind: graph.EdgeReferences, FilePath: "gone.go", Line: 3}}, s.GetOutEdges(p1Gone))
		return
	}
	require.Empty(t, s.GetOutEdges(p1Gone), "no stale outgoing edge from removed callable")
	var partial *store_pebble.ErrLinksNotAvailable
	require.ErrorAs(t, s.RequireRelationCoverageContext(t.Context(), []string{"go"}, []string{"a.go"}), &partial)
	require.Equal(t, []string{"python"}, partial.Languages)
	require.Equal(t, []store_pebble.RebuildIsolationAffectedScope{{FilePath: "a.go", SupportedLanguage: "go", DeferredLanguage: "python", Cause: "held-endpoint", Count: 1}}, partial.Affected)
	partial = nil
	require.ErrorAs(t, s.RequireRelationCoverageContext(t.Context(), []string{"go"}, []string{"handler.go"}), &partial)
	require.Equal(t, []string{"python"}, partial.Languages)
	require.Equal(t, []store_pebble.RebuildIsolationAffectedScope{{FilePath: "handler.go", SupportedLanguage: "go", DeferredLanguage: "python", Cause: "held-scope", Count: 1}}, partial.Affected, "coarse chain")
	requireP1StorageTypeScriptCoverage(t, s, stage)
	require.ErrorAs(t, s.RequireRelationCoverageContext(t.Context(), []string{"python"}, []string{"testdata/held.py"}), &partial)
	require.Equal(t, []string{"python"}, partial.Languages)
	var restored []*graph.Edge
	for _, e := range s.AllEdges() {
		if e.FilePath == "testdata/held.py" && e.To == p1Held {
			restored = append(restored, e)
		}
		if e.FilePath == "testdata/held.py" {
			require.Contains(t, []graph.EdgeKind{graph.EdgeDefines, graph.EdgeContains}, e.Kind, "held edge must be raw structure")
		}
	}
	if profile == store_pebble.FullProfile {
		require.Equal(t, []*graph.Edge{{From: "testdata/held.py", To: "testdata/held.py::partial", Kind: graph.EdgeDefines, FilePath: "testdata/held.py", Line: 9}}, restored)
	} else {
		require.Empty(t, restored)
	}
}

func p1AssertSemanticClone(t *testing.T, s *store_pebble.Snapshot) {
	t.Helper()
	rows, err := s.CloneCorpusPage("", "", 2)
	require.NoError(t, err)
	require.Equal(t, []graph.CloneCorpusRow{{NodeID: "a.go::AlphaNeedleNeedle", TokenCount: 80,
		Shingles: []uint64{1, 3, 5, 7, 11, 13, 17, 19}, Finalized: true, Signature: p1CloneSignature}}, rows, "complete typed clone sidecar page")
	shingles, err := s.LoadCloneShingles("")
	require.NoError(t, err)
	require.Equal(t, map[string][]uint64{"a.go::AlphaNeedleNeedle": {1, 3, 5, 7, 11, 13, 17, 19}}, shingles)
	more, err := s.CloneCorpusPage("", "a.go::AlphaNeedleNeedle", 2)
	require.NoError(t, err)
	require.Empty(t, more)
	for range s.EdgesByKind(graph.EdgeSimilarTo) {
		t.Fatal("one clone body cannot produce a distinct pair")
	}
}

func p1AssertSemanticContracts(t *testing.T, s *store_pebble.Snapshot, rev p1StorageRevision, w store_pebble.Witness) {
	t.Helper()
	n := s.GetNode(p1Route)
	require.NotNil(t, n)
	require.Equal(t, graph.KindContract, n.Kind)
	require.Equal(t, "contract", n.Language)
	require.Equal(t, "routes.go", n.FilePath)
	require.Equal(t, "provider", n.Meta["role"])
	require.Equal(t, "http", n.Meta["type"])
	require.Equal(t, "handler.go::Serve", n.Meta["symbol_id"])
	require.Equal(t, 6, n.Meta["line"])
	require.Equal(t, 0.95, n.Meta["confidence"])
	require.Equal(t, true, n.Meta["contract_owner_record"])
	meta, ok := n.Meta["contract_meta"].(map[string]any)
	require.True(t, ok, "typed contract metadata")
	require.Equal(t, "POST", meta["method"])
	require.Equal(t, "/items", meta["path"])
	require.Equal(t, "net/http", meta["framework"])
	require.Equal(t, "handler.go::Payload", meta["response_type"])
	require.Equal(t, []int{201}, meta["status_codes"])
	edges := s.GetInEdges(p1Route)
	var kinds []graph.EdgeKind
	for _, e := range edges {
		require.Equal(t, "handler.go::Serve", e.From)
		require.Equal(t, "routes.go", e.FilePath)
		require.Equal(t, 6, e.Line)
		require.Equal(t, "handler.go::Serve", e.Meta["contract_owner_symbol_id"])
		require.Equal(t, 0.95, e.Meta["contract_owner_confidence"])
		require.Equal(t, meta, e.Meta["contract_owner_meta"])
		kinds = append(kinds, e.Kind)
	}
	require.ElementsMatch(t, []graph.EdgeKind{graph.EdgeProvides, graph.EdgeHandlesRoute}, kinds)
	shapes, err := s.ContractShapesContext(t.Context(), []string{p1GoPayload, p1HeldPayload, "absent::shape"})
	require.NoError(t, err)
	want := map[string]*contracts.Shape{"handler.go::Payload": {Kind: "struct", Fields: []contracts.ShapeField{{Name: "ID", Type: "string", Required: true}}}}
	// Restoring a held raw declaration does not replay its contract shape.
	require.Equal(t, want, shapes, "typed Go shape; held and unknown shapes absent")
	require.NotContains(t, s.GetNode(p1GoPayload).Meta, "shape")
	require.Nil(t, s.GetNode(p1OmittedRoute))
	require.NotNil(t, w.Contracts)
	if rev == p1StorageV0 {
		require.Zero(t, w.Contracts.OmittedRecords)
		return
	}
	require.EqualValues(t, 2, w.Contracts.OmittedRecords, "held route and its one omitted shape")
	affected := contracts.ReadScope{FilePaths: []string{"testdata/held.py"}, Types: []contracts.ContractType{contracts.ContractHTTP}, ContractIDs: []string{p1OmittedRoute}}
	partial, err := s.ContractCoverageContext(t.Context(), affected, false)
	require.NoError(t, err)
	require.True(t, partial)
	partial, err = s.ContractCoverageContext(t.Context(), affected, true)
	require.ErrorIs(t, err, contracts.ErrContractCoverageIncomplete)
	require.True(t, partial)
	partial, err = s.ContractCoverageContext(t.Context(), contracts.ReadScope{FilePaths: []string{"testdata/held.py"}, Types: []contracts.ContractType{contracts.ContractHTTP}, ContractIDs: []string{"http::POST::/other"}}, true)
	require.ErrorIs(t, err, contracts.ErrContractCoverageIncomplete, "held router prefix makes the final ID unknown")
	require.True(t, partial)
	partial, err = s.ContractCoverageContext(t.Context(), contracts.ReadScope{FilePaths: []string{"routes.go"}}, true)
	require.NoError(t, err)
	require.False(t, partial)
}

func p1AssertSemanticSearch(t *testing.T, s *store_pebble.Snapshot, rev p1StorageRevision) {
	t.Helper()
	exact, err := s.SearchSymbols("AlphaNeedleNeedle", 3)
	require.NoError(t, err)
	require.Equal(t, []graph.SymbolHit{{NodeID: "a.go::AlphaNeedleNeedle", Score: 100}}, exact, "exact-name result")
	ranked, err := s.SearchSymbols("needle needle", 3)
	require.NoError(t, err)
	require.Len(t, ranked, 2)
	require.Equal(t, []string{"a.go::AlphaNeedleNeedle", "a.go::BetaNeedle"}, []string{ranked[0].NodeID, ranked[1].NodeID}, "typed ranked hit order")
	require.Greater(t, ranked[0].Score, ranked[1].Score)
	require.Positive(t, ranked[1].Score)
	one, err := s.SearchSymbols("needle needle", 1)
	require.NoError(t, err)
	require.Equal(t, ranked[:1], one)
	gone, err := s.SearchSymbols("DepartedQuill", 3)
	require.NoError(t, err)
	if rev == p1StorageV0 {
		require.Equal(t, []graph.SymbolHit{{NodeID: "gone.go::DepartedQuill", Score: 100}}, gone)
	} else {
		require.Empty(t, gone)
	}
	control, err := s.SearchSymbols("CoverageAnchor", 3)
	require.NoError(t, err)
	require.Equal(t, []graph.SymbolHit{{NodeID: "control.ts::CoverageAnchor", Score: 100}}, control)
	probe, err := s.SearchSymbols("ObserverProbe", 3)
	require.NoError(t, err)
	require.Equal(t, []graph.SymbolHit{{NodeID: "observer.ts::ObserverProbe", Score: 100}}, probe)
	for _, miss := range []string{"nopequasar", "localMarker"} {
		hits, err := s.SearchSymbols(miss, 3)
		require.NoError(t, err)
		require.Empty(t, hits, miss)
	}
	_, err = s.SearchContent("needle", "", 3)
	require.ErrorIs(t, err, errors.ErrUnsupported)
}
