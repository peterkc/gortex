//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/storage"
)

var _ graphview.GenerationLayerHandle = (*store)(nil)
var _ graphview.GenerationSourceHandle = (*store)(nil)

func corruptNativeMeta(t *testing.T, s *store, id string) {
	t.Helper()
	r := baseRows{s.db}
	local, err := r.nodeLocal(id)
	checkContract(t, err)
	raw, err := r.get(numberKey('N', local))
	checkContract(t, err)
	words, fields, err := decodeFields(raw, 15, 3)
	checkContract(t, err)
	fields[1] = "bad metadata"
	checkContract(t, s.db.Set(numberKey('N', local), encodeFields(words, fields...), pebble.Sync))
}
func TestGenerationPredicatesAndSummariesSelectPhysicalRows(t *testing.T) {
	ctx := context.Background()
	c := newCatalog(t)
	a := startBuild(t, c, requestFor(c, "d1-read-a", "a"), "Same")
	s := a.Store.(*store)
	z := node("R:z", "Same", "R/z.go", "R", "rust", graph.KindType)
	z.Meta["is_test"] = true
	other := node("S:decoy", "Same", "S/a.go", "S", "go", graph.KindFunction)
	s.AddBatch([]*graph.Node{z, other, node("R:unicode", "ÉTÉ_Café", "R/u.go", "R", "go", graph.KindFunction), node("R:unowned", "Empty", "u.go", "", "", graph.KindFile)}, nil)
	b := startBuild(t, c, requestFor(c, "d1-read-b", "b"), "Sibling")
	_ = b
	c.primary.AddNode(node("R:a", "Primary", "R/a.go", "R", "go", graph.KindFunction))
	borrowed := c.primary.AtGenerationStore(s.ViewGeneration()).(graphview.GenerationSourceHandle)
	got, err := borrowed.FindNodesByNameContext(ctx, "Same")
	checkContract(t, err)
	wantIDs(t, got, "R:a", "R:z", "S:decoy")
	byLang := borrowed.FindNodesByNamesInRepoLanguages([]string{"Same", "Same"}, "R", []string{"rust", "rust"})
	wantIDs(t, byLang["Same"], "R:z")
	wantIDs(t, borrowed.FindNodesByNamesInRepoLanguages([]string{"Same"}, "R", nil)["Same"], "R:a", "R:z")
	kinds, err := borrowed.GetNodeKindsByIDsContext(ctx, []string{"R:z", "missing", "R:z"})
	checkContract(t, err)
	if !reflect.DeepEqual(kinds, map[string]graph.NodeKindRow{"R:z": {Kind: graph.KindType, FilePath: "R/z.go", RepoPrefix: "R"}}) {
		t.Fatal(kinds)
	}
	presence, err := s.GetNodePresenceByIDsContext(ctx, []string{"R:z", "missing", ""})
	checkContract(t, err)
	if len(presence) != 1 {
		t.Fatal(presence)
	}
	summaries, err := s.NodeIdentityLocalizationSummariesContext(ctx, []string{"R:z", "R:a", "R:z"}, true)
	checkContract(t, err)
	if len(summaries) != 2 || summaries[0].ID != "R:a" || !reflect.DeepEqual(summaries[1].Meta, map[string]any{"is_test": true}) {
		t.Fatal(summaries)
	}
	masks := []storage.NodeIdentityMask{{NodeID: "R:z", Kind: storage.NodeIdentityMaskReplace}, {NodeID: "missing", Kind: storage.NodeIdentityMaskLegacy}}
	summaries, err = s.NodeIdentityMaskSummariesContext(ctx, masks)
	checkContract(t, err)
	if len(summaries) != 1 || summaries[0].Meta != nil || summaries[0].Name != "Same" {
		t.Fatal(summaries)
	}
	for _, read := range []func() error{func() error { _, e := borrowed.FileMasksContext(ctx); return e }, func() error { _, e := borrowed.EdgeSourceMasksContext(ctx); return e }, func() error { _, e := borrowed.NodeIdentityMasksContext(ctx); return e }, func() error { _, e := s.FileMasksForContext(ctx, "R", []string{"a.go"}); return e }} {
		checkContract(t, read())
	}
	var scoped []*graph.Node
	for n := range borrowed.NodesLightByKindsInScopeSeq([]string{"R", "R"}, []string{"R/z.go", "R/z.go"}, graph.KindType, graph.KindFunction, graph.KindType) {
		scoped = append(scoped, n)
	}
	if len(scoped) != 1 || scoped[0].ID != "R:z" || scoped[0].Meta != nil {
		t.Fatal(scoped)
	}
	var unowned []*graph.Node
	for n := range borrowed.NodesInScopeSeq([]string{""}, nil) {
		unowned = append(unowned, n)
	}
	wantIDs(t, unowned, "R:unowned")
	var folded []string
	checkContract(t, borrowed.VisitNodesByNameContainingFoldedContext(ctx, "été", func(n *graph.Node) bool { folded = append(folded, n.ID); return true }))
	if !slices.Equal(folded, []string{"R:unicode"}) {
		t.Fatal(folded)
	}
	ns, err := borrowed.NodesByKindsContext(ctx, []graph.NodeKind{graph.KindType, graph.KindType})
	checkContract(t, err)
	wantIDs(t, ns, "R:z")
	nodes, edges := borrowed.GenerationPayloadPresence()
	if !nodes || !edges {
		t.Fatal(nodes, edges)
	}
	values, complete, err := s.NodeIDsByKindsBoundedContext(ctx, []graph.NodeKind{graph.KindFunction}, 1)
	checkContract(t, err)
	if complete || values != nil {
		t.Fatal(values, complete)
	}
	values, complete, err = s.NodeIDsByKindsBoundedContext(ctx, []graph.NodeKind{graph.KindType, graph.KindType}, 1)
	checkContract(t, err)
	if !complete || !slices.Equal(values, []string{"R:z"}) {
		t.Fatal(values, complete)
	}
	if got, err := s.GetNodesByIDsContext(ctx, []string{"R:a"}); err != nil || got["R:a"].Name != "Same" {
		t.Fatal(got, err)
	}
}
func TestGenerationReadEarlyStopAndPredicateDoNotDecodeOtherMetadata(t *testing.T) {
	ctx := context.Background()
	s := newBase(t)
	s.AddBatch([]*graph.Node{node("a", "Same", "a.go", "R", "go", graph.KindFunction), node("z", "Same", "z.go", "S", "rust", graph.KindType)}, nil)
	corruptNativeMeta(t, s, "z")
	calls := 0
	checkContract(t, s.VisitNodesByNamesContext(ctx, []string{"Same", "Same"}, func(n *graph.Node) bool {
		calls++
		if n.ID != "a" {
			t.Fatal(n)
		}
		return false
	}))
	if calls != 1 {
		t.Fatal(calls)
	}
	var decls []*graph.Node
	checkContract(t, s.VisitNodeDeclarationsByNamesContext(ctx, []string{"Same", "Same"}, func(n *graph.Node) bool { decls = append(decls, n); return true }))
	if len(decls) != 2 || decls[1].ID != "z" || decls[1].Meta != nil {
		t.Fatal(decls)
	}
	checkContract(t, s.VisitNodeDeclarationsByNamesInRepoContext(ctx, []string{"Same"}, "R", func(n *graph.Node) bool {
		if n.ID != "a" {
			t.Fatal(n)
		}
		return true
	}))
	wantIDs(t, s.FindNodesByNamesInRepoLanguages([]string{"Same"}, "R", []string{"go"})["Same"], "a")
	n, err := s.NodesByKindsContext(ctx, []graph.NodeKind{graph.KindFunction})
	checkContract(t, err)
	wantIDs(t, n, "a")
	if got, err := s.FindNodesByNameContext(ctx, "Same"); err == nil || got != nil {
		t.Fatal("full evidence accepted corrupt selected metadata", got, err)
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = s.GetNodesByIDsContext(ctx, []string{"a"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
func TestGenerationProjectionRefusals(t *testing.T) {
	ctx := context.Background()
	c := newCatalog(t)
	build := startBuild(t, c, requestFor(c, "d1-refusals", "v"), "A")
	s := build.Store.(*store)
	if _, err := s.NodeIdentityLocalizationSummariesContext(ctx, []string{"missing"}, false); !errors.Is(err, storage.ErrGenerationMaskIntegrity) {
		t.Fatal(err)
	}
	if _, err := s.NodeIdentityLocalizationSummariesContext(ctx, make([]string, 257), false); err == nil {
		t.Fatal("missing identity cap")
	}
	for _, m := range [][]storage.NodeIdentityMask{{{NodeID: "missing", Kind: storage.NodeIdentityMaskReplace}}, {{NodeID: "R:a", Kind: "bad"}}, {{NodeID: "R:a", Kind: storage.NodeIdentityMaskReplace}, {NodeID: "R:a", Kind: storage.NodeIdentityMaskLegacy}}} {
		if out, err := s.NodeIdentityMaskSummariesContext(ctx, m); err == nil || out != nil {
			t.Fatal(m, out, err)
		}
	}
	if _, err := c.primary.NodeIdentityLocalizationSummariesContext(ctx, []string{"R:a"}, false); err == nil {
		t.Fatal("primary accepted carried summary")
	}
	for _, limit := range []int{0, -1, 65537} {
		if out, _, err := s.ContractAnalysisNodesContext(ctx, limit); err == nil || out != nil {
			t.Fatal(limit, out, err)
		}
	}
	//nolint:staticcheck // Nil context is the refusal under test.
	if _, err := s.GetNodesByIDsContext(nil, []string{"R:a"}); err == nil {
		t.Fatal("nil context")
	}
	if err := s.VisitContractBoundaryReceiptsContext(ctx, "R", "", nil, nil); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	if err := s.VisitContractBoundaryReceiptsContext(ctx, "R", "", []string{""}, func(graph.ContractBoundaryReceipt) error { return nil }); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	if err := s.VisitContractBoundaryReceiptsContext(ctx, "R", "", make([]string, 4097), func(graph.ContractBoundaryReceipt) error { return nil }); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	checkContract(t, c.Close())
	if _, err := s.FileMasksContext(ctx); err == nil {
		t.Fatal("closed mask proof")
	}
	if _, _, err := s.ContractAnalysisNodesContext(ctx, 1); err == nil {
		t.Fatal("closed bounded proof")
	}
	var absent *store
	if _, err := absent.GetNodesByIDsContext(ctx, nil); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
}
func TestGenerationEndpointsAndBoundedOutgoingEvidence(t *testing.T) {
	ctx := context.Background()
	s := newBase(t)
	a := node("a", "A", "a.go", "R", "go", graph.KindFunction)
	b := node("b", "B", "b.go", "R", "go", graph.KindType)
	s.AddBatch([]*graph.Node{a, b}, nil)
	e := edge("a", "b")
	e.FilePath = "elsewhere.go"
	provide := edge("a", "dep::external")
	provide.Kind = graph.EdgeProvides
	provide.Line = 6
	provide.FilePath = "elsewhere.go"
	s.AddBatch(nil, []*graph.Edge{e, provide})
	base := baseRows{s.db}
	local, err := base.nodeLocal("b")
	checkContract(t, err)
	original, err := base.get(numberKey('N', local))
	checkContract(t, err)
	corruptNativeMeta(t, s, "b")
	got := s.EdgeEndpointsRecordedAt([]string{"elsewhere.go", "elsewhere.go"})
	if len(got) != 2 {
		t.Fatal(got)
	}
	out := s.EdgeEndpointsFrom([]string{"a", "a"}, []graph.EdgeKind{graph.EdgeProvides})
	if len(out) != 1 || out[0].To != "dep::external" {
		t.Fatal(out)
	}
	if got := s.EdgeEndpointsFrom([]string{"a"}, []graph.EdgeKind{""}); len(got) != 0 {
		t.Fatal(got)
	}
	if got := s.OutEdgePathsFrom([]string{"a"}); !reflect.DeepEqual(got, map[string][]string{"a": {"elsewhere.go"}}) {
		t.Fatal(got)
	}
	names := s.NodeNamesByIDs([]string{"b", "missing"})
	if !reflect.DeepEqual(names, map[string]string{"b": "B"}) {
		t.Fatal(names)
	}
	// Restore only this deliberately corrupted test row before full evidence reads.
	checkContract(t, s.db.Set(numberKey('N', local), original, pebble.Sync))
	rows, truncated, err := s.ContractExtractionEdgesContext(ctx, []string{"a", "a"}, 1)
	checkContract(t, err)
	if !truncated || len(rows["a"]) != 1 {
		t.Fatal(rows, truncated)
	}
	rows, truncated, err = s.GetOutEdgesByNodeIDsWithMetadataContext(ctx, []string{"a"}, 2)
	checkContract(t, err)
	if truncated || len(rows["a"]) != 2 || rows["a"][0].Meta["semantic_source"] != "fixture" {
		t.Fatal(rows, truncated)
	}
	if got := s.RecordedEdgesAt([]string{"elsewhere.go"}); len(got) != 2 {
		t.Fatal(got)
	}
	s.RemoveEdge("a", "b", graph.EdgeCalls)
	if got := s.EdgeEndpointsRecordedAt([]string{"elsewhere.go"}); len(got) != 1 {
		t.Fatal("file index retained deleted edge", got)
	}
}
func TestGenerationIncomingSourcesRespectMaskBudgetAndDistinctSentinel(t *testing.T) {
	ctx := context.Background()
	s := newBase(t)
	s.AddBatch([]*graph.Node{node("a", "A", "a.go", "R", "go", graph.KindFunction), node("b", "B", "b.go", "R", "go", graph.KindFunction), node("target", "Target", "t.go", "R", "go", graph.KindFunction)}, nil)
	for i := 0; i < 140; i++ {
		e := edge("a", "target")
		e.FilePath = "a.go"
		e.Line = i
		s.AddEdge(e)
	}
	e := edge("b", "target")
	e.FilePath = "b.go"
	s.AddEdge(e)
	rows, err := s.ReadIncomingSourceCandidates(ctx, []string{"target", "target"}, graph.EdgeCalls)
	checkContract(t, err)
	if len(rows["target"]) != 141 {
		t.Fatal(len(rows["target"]))
	}
	got, err := s.FindIncomingSourcesScoped(ctx, []string{"target"}, graph.EdgeCalls, 1, graph.IncomingSourceScope{}, nil)
	checkContract(t, err)
	if !got.Truncated["target"] || len(got.Sources["target"]) != 0 {
		t.Fatal(got)
	}
	layer := graph.NewOverlayLayer()
	layer.MarkFile("a.go", true)
	view := graph.NewOverlaidViewWithLayer(s, layer)
	got, err = view.FindIncomingSourcesScoped(ctx, []string{"target"}, graph.EdgeCalls, 1, graph.IncomingSourceScope{}, nil)
	checkContract(t, err)
	if got.Truncated["target"] || !reflect.DeepEqual(got.Sources["target"], []string{"b"}) {
		t.Fatal(got)
	}
	budget := &graph.IncomingSourceBudget{}
	checkContract(t, budget.Charge(graph.MaxIncomingSourceCandidateRows-140))
	if got, err := s.FindIncomingSourcesScoped(ctx, []string{"target"}, graph.EdgeCalls, 2, graph.IncomingSourceScope{}, budget); err == nil || got.Sources != nil {
		t.Fatal("budget admitted partial", got, err)
	}
	exists, err := s.IncomingSourceNodeExists(ctx, "missing", nil)
	checkContract(t, err)
	if exists {
		t.Fatal("missing source exists")
	}
	if _, err := s.ReadIncomingSourceCandidates(ctx, makeTargets(graph.MaxBoundedAdjacencyKeys+1), graph.EdgeCalls); err == nil {
		t.Fatal("target cap")
	}
	got, err = s.FindIncomingSourcesScoped(ctx, []string{"target"}, graph.EdgeCalls, 0, graph.IncomingSourceScope{}, nil)
	checkContract(t, err)
	if !got.Truncated["target"] {
		t.Fatal(got)
	}
}
func makeTargets(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("target:%d", i)
	}
	return ids
}
func TestGenerationContractProjectionsPreserveOffFileOwners(t *testing.T) {
	ctx := context.Background()
	s := newBase(t)
	a := node("R:a", "A", "R/a.go", "R", "java", graph.KindMethod)
	a.Meta["spring_config_keys"] = []string{"x"}
	contract := node("contract", "Route", "R/contract.go", "R", "java", graph.KindContract)
	other := node("S:a", "Other", "S/a.go", "S", "java", graph.KindMethod)
	s.AddBatch([]*graph.Node{a, contract, other}, nil)
	e := edge(a.ID, contract.ID)
	e.Kind = graph.EdgeProvides
	e.FilePath = "R/owner.go"
	e.Meta["contract_owner_repo_prefix"] = "R"
	s.AddEdge(e)
	foreign := edge(other.ID, contract.ID)
	foreign.Kind = graph.EdgeConsumes
	foreign.FilePath = "S/owner.go"
	s.AddEdge(foreign)
	p, err := s.LayerContractFileProjectionContext(ctx, "ignored", []string{"R/owner.go", "R/owner.go"})
	checkContract(t, err)
	if len(p.OwnerRows) != 1 || p.OwnerRows[0].RepoPrefix != "R" || !reflect.DeepEqual(p.OwnerRows[0].Edge.Meta, e.Meta) || len(p.FileNodes) != 0 {
		t.Fatal(p)
	}
	p, err = s.LayerContractIDProjectionContext(ctx, []string{"contract", "R:a", "contract"})
	checkContract(t, err)
	if len(p.Targets) != 1 || len(p.SourceNodes) != 2 || len(p.OwnerRows) != 2 || len(p.OutgoingOwnerRows) != 1 {
		t.Fatal(p)
	}
	p, err = s.LayerContractRepoProjectionContext(ctx, "R")
	checkContract(t, err)
	if len(p.ScalarNodes) != 1 || p.ScalarNodes[0].Meta == nil || len(p.OwnerRows) != 1 {
		t.Fatal(p)
	}
	p, err = s.LayerContractRepoOwnerProjectionContext(ctx, "R")
	checkContract(t, err)
	if len(p.ScalarNodes) != 1 || p.ScalarNodes[0].Meta != nil || p.ScalarNodes[0].Name != "" || len(p.OwnerRows) != 1 {
		t.Fatal(p)
	}
	nodes, err := s.LayerContractFileNodesContext(ctx, "ignored", []string{"R/a.go"})
	checkContract(t, err)
	if len(nodes["R/a.go"]) != 1 || nodes["R/a.go"][0].Meta == nil {
		t.Fatal(nodes)
	}
	seeds, err := s.ContractSeedEdgesContext(ctx, "R")
	checkContract(t, err)
	if len(seeds) != 1 || seeds[0].From != "R:a" {
		t.Fatal(seeds)
	}
	seedNodes, err := s.ContractSeedNodesContext(ctx, "R")
	checkContract(t, err)
	wantIDs(t, seedNodes, "R:a")
	rows := s.RepoEdgesByKinds([]string{"R", "R"}, []graph.EdgeKind{graph.EdgeProvides, graph.EdgeCalls})
	if len(rows) != 1 || rows[0].RepoPrefix != "R" {
		t.Fatal(rows)
	}
}
func TestGenerationEditingReaderUsesOneSnapshotAndRejectsChangedRevision(t *testing.T) {
	ctx := context.Background()
	s := newBase(t)
	s.AddBatch([]*graph.Node{node("a", "Before", "a.go", "R", "go", graph.KindFunction), node("b", "B", "b.go", "R", "go", graph.KindFunction)}, []*graph.Edge{edge("a", "b")})
	err := s.WithFileEditingContextReader(ctx, func(ctx context.Context, r graph.FileEditingContextRows) error {
		if r.GetNode("a").Name != "Before" || len(r.GetFileNodes("a.go")) != 1 || len(r.GetOutEdges("a")) != 1 || len(r.GetInEdgesByNodeIDs([]string{"b"})["b"]) != 1 {
			t.Fatal("missing snapshot rows")
		}
		s.AddNode(node("a", "After", "a.go", "R", "go", graph.KindFunction))
		if r.GetNode("a").Name != "Before" {
			t.Fatal("snapshot mixed live write")
		}
		return s.WithFileEditingContextReader(ctx, func(_ context.Context, nested graph.FileEditingContextRows) error {
			if nested.GetNode("a").Name != "Before" {
				t.Fatal("nested snapshot moved")
			}
			return nil
		})
	})
	if !errors.Is(err, graph.ErrContractProjectionStale) {
		t.Fatal(err)
	}
	checkContract(t, s.WithFileEditingContextReader(ctx, func(_ context.Context, r graph.FileEditingContextRows) error {
		if r.GetNode("a").Name != "After" {
			t.Fatal("fresh snapshot stale")
		}
		return nil
	}))
}
func TestGenerationBindingsAndFootprintSurviveSealAndReopen(t *testing.T) {
	ctx := context.Background()
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "d1-bindings", "v"), "A")
	s := b.Store.(*store)
	site := graph.SemanticBindingSite{RepoPrefix: "R", FilePath: "R/a.go", Line: 3, Name: "x"}
	other := graph.SemanticBindingSite{RepoPrefix: "S", FilePath: "S/a.go", Line: 3, Name: "x"}
	checkContract(t, s.ReplaceSemanticBindingTypes("R", []graph.SemanticBindingType{{Site: site, TypeName: "int"}}))
	checkContract(t, s.ReplaceSemanticBindingTypes("S", []graph.SemanticBindingType{{Site: other, TypeName: "bool"}}))
	got, err := s.SemanticBindingTypes([]graph.SemanticBindingSite{site, site, other})
	checkContract(t, err)
	if !reflect.DeepEqual(got, map[graph.SemanticBindingSite]string{site: "int", other: "bool"}) {
		t.Fatal(got)
	}
	footprint, err := s.ContractProjectionFootprintContext(ctx, 64<<20)
	checkContract(t, err)
	if len(footprint.Declarations) != 2 || len(footprint.Bindings) != 2 || footprint.RetainedBytes <= 0 {
		t.Fatal(footprint)
	}
	clock, err := s.CaptureContractProjectionClock(ctx)
	checkContract(t, err)
	if footprint.Cursor != clock {
		t.Fatal("footprint lost cursor")
	}
	publishBuild(t, c, b, changesFor(b.Version))
	borrowed := c.primary.AtGenerationStore(s.ViewGeneration()).(*store)
	got, err = borrowed.SemanticBindingTypes([]graph.SemanticBindingSite{site, other})
	checkContract(t, err)
	if got[site] != "int" || got[other] != "bool" {
		t.Fatal(got)
	}
	if err := borrowed.ReplaceSemanticBindingTypes("R", nil); !errors.Is(err, storage.ErrPayloadGenerationSealed) {
		t.Fatal(err)
	}
	path := c.root
	checkContract(t, c.Close())
	fresh, err := openCatalog(path, catalogOptions{})
	checkContract(t, err)
	t.Cleanup(func() { checkContract(t, fresh.Close()) })
	got, err = fresh.primary.AtGenerationStore(s.ViewGeneration()).(*store).SemanticBindingTypes([]graph.SemanticBindingSite{site})
	checkContract(t, err)
	if got[site] != "int" {
		t.Fatal(got)
	}
	if err = s.ReplaceSemanticBindingTypesForFiles("R", nil, nil); err != nil {
		t.Fatal("empty file list changed behavior", err)
	}
}
func TestGenerationBindingsReplacementEvictionAndIntegrity(t *testing.T) {
	s := newBase(t)
	site := graph.SemanticBindingSite{RepoPrefix: "R", FilePath: "R/a.go", Line: 2, Name: "x"}
	other := site
	other.FilePath = "R/b.go"
	checkContract(t, s.ReplaceSemanticBindingTypes("R", []graph.SemanticBindingType{{Site: site, TypeName: "a"}, {Site: other, TypeName: "b"}}))
	checkContract(t, s.ReplaceSemanticBindingTypesForFiles("R", []string{"R/a.go"}, []graph.SemanticBindingType{{Site: site, TypeName: "new"}}))
	got, err := s.SemanticBindingTypes([]graph.SemanticBindingSite{site, other})
	checkContract(t, err)
	if got[site] != "new" || got[other] != "b" {
		t.Fatal(got)
	}
	s.EvictFile("R/a.go")
	got, err = s.SemanticBindingTypes([]graph.SemanticBindingSite{site, other})
	checkContract(t, err)
	if len(got) != 1 || got[other] != "b" {
		t.Fatal(got)
	}
	s.EvictRepo("R")
	got, err = s.SemanticBindingTypes([]graph.SemanticBindingSite{other})
	checkContract(t, err)
	if len(got) != 0 {
		t.Fatal(got)
	}
	checkContract(t, s.ReplaceSemanticBindingTypes("R", []graph.SemanticBindingType{{Site: site, TypeName: "x"}}))
	checkContract(t, s.db.Delete(bindingFileKey(site), pebble.Sync))
	if _, err := sealedSidecarInventory(context.Background(), baseRows{s.db}); err == nil {
		t.Fatal("dangling binding reference accepted")
	}
}
func TestGenerationFootprintBudgetAndAnalysisBound(t *testing.T) {
	ctx := context.Background()
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "d1-budget", "v"), "A")
	s := b.Store.(*store)
	nodes := make([]*graph.Node, 40)
	for i := range nodes {
		nodes[i] = node(fmt.Sprintf("R:%03d", i), strings.Repeat("name", 50), "R/a.go", "R", "go", graph.KindFunction)
	}
	s.AddBatch(nodes, nil)
	if out, err := s.ContractProjectionFootprintContext(ctx, 4096); !errors.Is(err, graph.ErrContractProjectionLimit) || out.Declarations != nil || out.RetainedBytes != 0 {
		t.Fatal(out, err)
	}
	for _, budget := range []int64{0, 4095, 64<<20 + 1} {
		if _, err := s.ContractProjectionFootprintContext(ctx, budget); !errors.Is(err, storage.ErrCatalogInvalidValue) {
			t.Fatal(budget, err)
		}
	}
	out, truncated, err := s.ContractAnalysisNodesContext(ctx, 2)
	checkContract(t, err)
	if !truncated || len(out) != 2 || out[0].ID != "R:000" || out[1].ID != "R:001" {
		t.Fatal(out, truncated)
	}
}
func TestGenerationBulkCountersObserveOnlyCommittedPayloadRows(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog")
	c, err := openCatalog(path, catalogOptions{})
	checkContract(t, err)
	failed := false
	t.Cleanup(func() {
		err := c.Close()
		if failed {
			if err == nil {
				t.Error("lost retained failure")
			}
		} else {
			checkContract(t, err)
		}
	})
	b, err := c.Begin(ctx, requestFor(c, "d1-counters", "v"))
	checkContract(t, err)
	s := b.Store.(*store)
	id := s.ViewGeneration()
	opened, err := s.BeginGenerationBulkLoad(id)
	checkContract(t, err)
	if !opened {
		t.Fatal("window not opened")
	}
	if again, err := s.BeginGenerationBulkLoad(id); err != nil || again {
		t.Fatal(again, err)
	}
	a := node("a", "A", "a.go", "R", "go", graph.KindFunction)
	z := node("z", "Z", "z.go", "R", "go", graph.KindFunction)
	e := edge("a", "z")
	s.AddBatch([]*graph.Node{a, z}, []*graph.Edge{e})
	s.AddBatch(nil, []*graph.Edge{e})
	checkContract(t, s.SetFileMetas("R", []graph.FileMetaRow{{FilePath: "a.go"}}))
	checkContract(t, s.EndGenerationBulkLoad())
	checkContract(t, s.EndGenerationBulkLoad())
	counts, ok := c.primary.TakeGenerationWriteCounters(id)
	if !ok || !counts.WindowOpened || counts.BulkNodeRows != 2 || counts.BulkEdgeRows != 1 || counts.Batches != 2 || counts.StatementRowChanges != 0 {
		t.Fatal(counts, ok)
	}
	if _, ok := s.TakeGenerationWriteCounters(id); ok {
		t.Fatal("counter taken twice")
	}
	if _, err := s.BeginGenerationBulkLoad(id); !errors.Is(err, storage.ErrGenerationBulkLoadPopulated) {
		t.Fatal(err)
	}
	empty, err := c.Begin(ctx, requestFor(c, "d1-counters-rollback", "v2"))
	checkContract(t, err)
	target := empty.Store.(*store)
	opened, err = target.BeginGenerationBulkLoad(target.ViewGeneration())
	checkContract(t, err)
	if !opened {
		t.Fatal("rollback window")
	}
	bad := node("bad", "Bad", "bad.go", "R", "go", graph.KindFunction)
	bad.Meta["bad"] = make(chan int)
	err = target.AddBatchChecked([]*graph.Node{a, bad}, nil)
	if err == nil {
		t.Fatal("bad batch accepted")
	}
	failed = true
	counts, ok = target.TakeGenerationWriteCounters(target.ViewGeneration())
	if !ok || counts.Batches != 0 || counts.BulkNodeRows != 0 || target.GetNode("a") != nil {
		t.Fatal(counts, ok)
	}
	failures := s.StorageFailures()
	if len(failures) != 1 || failures[0].GenerationID != target.ViewGeneration() || failures[0].Reason != "graph storage write failed; see daemon log" {
		t.Fatal(failures)
	}
	failures[0].Reason = "mutated"
	if s.StorageFailures()[0].Reason == "mutated" {
		t.Fatal("failure alias")
	}
	for _, value := range []int64{0, -1, 99999} {
		if _, err := s.BeginGenerationBulkLoad(value); err == nil {
			t.Fatal("invalid bulk id", value)
		}
	}
}
func TestGenerationLanguageAndStatsCensusUsesSelectedRows(t *testing.T) {
	ctx := context.Background()
	s := newBase(t)
	a := node("R:a", "A", "R/a.go", "R", "go", graph.KindFunction)
	doc := node("R:doc", "Doc", "R/doc.md", "R", "markdown", graph.KindDoc)
	doc.Meta["data_class"] = "content"
	s.AddBatch([]*graph.Node{a, doc, node("u", "Unowned", "u.go", "", "go", graph.KindFunction)}, nil)
	counts, err := s.RepoLanguageCountsContext(ctx, []string{"R", "R", ""})
	checkContract(t, err)
	if !reflect.DeepEqual(counts, map[string]map[string]int{"R": {"go": 1}, "": {"go": 1}}) {
		t.Fatal(counts)
	}
	countsOne, err := s.PublishedRepoLanguageCountsContext(ctx, "R")
	checkContract(t, err)
	if !reflect.DeepEqual(countsOne, map[string]int{"go": 1}) {
		t.Fatal(countsOne)
	}
	stats, err := s.RepoStatsContext(ctx)
	checkContract(t, err)
	if stats["R"].TotalNodes != 2 || stats[""].TotalNodes != 1 {
		t.Fatal(stats)
	}
	estimates, err := s.ScanRepoMemoryEstimates(ctx)
	checkContract(t, err)
	if estimates["R"].NodeCount != 2 || estimates[""].NodeCount != 1 {
		t.Fatal(estimates)
	}
}

func TestNativeProjectionFormatAndRecordedIndexIntegrity(t *testing.T) {
	if baseRevision != 3 {
		t.Fatal("projection format revision", baseRevision)
	}
	path := filepath.Join(t.TempDir(), "old")
	db, err := pebble.Open(path, &pebble.Options{})
	checkContract(t, err)
	checkContract(t, db.Set([]byte{'V'}, localBytes(1), pebble.Sync))
	checkContract(t, db.Close())
	if s, err := openBase(path); err == nil || s != nil {
		t.Fatal("old layout accepted", err)
	}
	s := newBase(t)
	s.AddBatch([]*graph.Node{node("a", "A", "a.go", "R", "go", graph.KindFunction), node("b", "B", "b.go", "R", "go", graph.KindType)}, []*graph.Edge{edge("a", "b")})
	r := baseRows{s.db}
	file, err := r.dictID("src.go")
	checkContract(t, err)
	checkContract(t, s.db.Delete(numberKey('f', file, 1), pebble.Sync))
	if _, _, err := validateBaseRows(context.Background(), r); err == nil {
		t.Fatal("missing file index accepted")
	}
}

func TestGenerationContractProjectionCapRefusesWholeResult(t *testing.T) {
	s := newBase(t)
	edges := make([]*graph.Edge, 32768)
	for i := range edges {
		edges[i] = &graph.Edge{From: "a", To: "b", Kind: graph.EdgeProvides, FilePath: "a.go", Line: i}
	}
	s.AddBatch([]*graph.Node{node("a", "A", "a.go", "R", "go", graph.KindFunction), node("b", "B", "b.go", "R", "go", graph.KindContract)}, edges)
	out, err := s.LayerContractIDProjectionContext(context.Background(), []string{"a", "b"})
	if !errors.Is(err, graph.ErrContractProjectionLimit) || out.SourceNodes != nil || out.OwnerRows != nil {
		t.Fatal("cap admitted partial evidence", len(out.OwnerRows), err)
	}
}
func TestGenerationKindReadObserverReportsNativeWork(t *testing.T) {
	s := newBase(t)
	s.AddNode(node("a", "A", "a.go", "R", "go", graph.KindFunction))
	var samples []graph.NodeKindReadTiming
	ctx := graph.WithNodeKindReadObserver(context.Background(), func(sample graph.NodeKindReadTiming) { samples = append(samples, sample) })
	_, err := s.GetNodeKindsByIDsContext(ctx, []string{"a", "a", "missing"})
	checkContract(t, err)
	_, err = s.GetNodePresenceByIDsContext(ctx, []string{"a"})
	checkContract(t, err)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.GetNodePresenceByIDsContext(cancelled, []string{"a"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(samples) != 3 || samples[0].InputIDs != 2 || samples[0].Rows != 1 || samples[0].Batches != 1 || samples[0].DriverEntries != 0 || samples[1].Rows != 1 || samples[2].Errors != 1 {
		t.Fatal(samples)
	}
}
