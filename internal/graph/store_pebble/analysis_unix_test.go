//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
)

// These mirrors bind the exact existing private MCP consumer declarations.
var _ interface {
	ViewGeneration() int64
	AtGenerationStore(int64) graph.Store
	ViewScopedAnalysisStore() graph.Store
	SharesSymbolSearchCore(any) bool
} = (*store)(nil)
var _ interface {
	BindAnalysisWriteContext(context.Context) graph.AnalysisGenerationStore
	SharesSymbolSearchCore(any) bool
	IsNilGenerationHandle() bool
} = (*store)(nil)

func scopedAnalysis(s *store) *store { return s.ViewScopedAnalysisStore().(*store) }
func acceptedAnalysis(t *testing.T, ok bool, err error) {
	t.Helper()
	if err != nil || !ok {
		t.Fatalf("accepted=%v err=%v", ok, err)
	}
}
func beginAnalysis(t *testing.T, s *store, header graph.AnalysisGenerationHeader) int64 {
	t.Helper()
	id, ok, err := s.BeginAnalysisGeneration(s.AnalysisMutationRevision(), header)
	acceptedAnalysis(t, ok, err)
	return id
}
func fixtureAnalysis(t *testing.T, s *store, activate bool) int64 {
	t.Helper()
	rev := s.AnalysisMutationRevision()
	id := beginAnalysis(t, s, graph.AnalysisGenerationHeader{FormatVersion: 7, CreatedAtUnix: 123, NodeCount: 3, CommunityCount: 2, ProcessCount: 1, ConceptCount: 3, PageRankMax: 9, AuthorityMax: 8, HubMax: 7, Modularity: 0.5, ProcessesTruncated: true, ProcessesTruncationReason: "bounded"})
	ok, err := s.AppendAnalysisCommunities(rev, id, []graph.AnalysisCommunitySummary{{ID: "c", Label: "Core", Hub: "a", Size: 2, Cohesion: 0.75, Files: []string{"dir/a.go", "nested/b.go"}}, {ID: "z", ParentID: "c", Size: 1, Files: []string{"z.go"}}})
	acceptedAnalysis(t, ok, err)
	ok, err = s.AppendAnalysisNodes(rev, id, []graph.AnalysisNodeMetric{{NodeID: "b", CommunityID: "c", PageRank: 9, Authority: 3, Hub: 7}, {NodeID: "a", CommunityID: "c", PageRank: 9, Authority: 8, Hub: 1}, {NodeID: "z", CommunityID: "z", PageRank: -1, Authority: 1, Hub: 0}})
	acceptedAnalysis(t, ok, err)
	ok, err = s.AppendAnalysisProcesses(rev, id, []graph.AnalysisProcessSummary{{ID: "p", Name: "Run", EntryPoint: "a", StepCount: 3, Score: 0.8, Truncated: true, Files: []string{"nested/b.go", "dir/a.go"}}}, []graph.AnalysisProcessStep{{ProcessID: "p", NodeID: "a", Ordinal: 0, Depth: 0}, {ProcessID: "p", NodeID: "b", Ordinal: 1, Depth: 1}, {ProcessID: "p", NodeID: "a", Ordinal: 2, Depth: 2}})
	acceptedAnalysis(t, ok, err)
	ok, err = s.AppendAnalysisConcepts(rev, id, []graph.AnalysisConcept{{Token: "x", InVocabulary: true}, {Token: "y", InVocabulary: true}, {Token: "z"}}, []graph.AnalysisConceptRelation{{Token: "y", RelatedToken: "x", Rank: 0}, {Token: "x", RelatedToken: "y", Rank: 1}, {Token: "x", RelatedToken: "z", Rank: 0}})
	acceptedAnalysis(t, ok, err)
	for _, blob := range []graph.AnalysisBlob{{Component: graph.AnalysisBlobAdjacency, Payload: []byte{1, 2, 3}}, {Component: graph.AnalysisBlobLeiden, Payload: []byte{4, 5}}} {
		ok, err = s.PutAnalysisBlob(rev, id, blob)
		acceptedAnalysis(t, ok, err)
	}
	counts := []int{3, 2, 1, 3, 1, 1}
	for i, c := range analysisComponents {
		ok, err = s.SealAnalysisComponent(rev, id, c, counts[i])
		acceptedAnalysis(t, ok, err)
	}
	if activate {
		ok, err = s.ActivateAnalysisGeneration(rev, id)
		acceptedAnalysis(t, ok, err)
	}
	return id
}
func emptyAnalysis(t *testing.T, s *store, activate bool) int64 {
	t.Helper()
	rev := s.AnalysisMutationRevision()
	id := beginAnalysis(t, s, graph.AnalysisGenerationHeader{FormatVersion: 7})
	for i, c := range analysisComponents {
		count := 0
		if i >= 4 {
			ok, err := s.PutAnalysisBlob(rev, id, graph.AnalysisBlob{Component: graph.AnalysisBlobComponent(c), Payload: []byte{1}})
			acceptedAnalysis(t, ok, err)
			count = 1
		}
		ok, err := s.SealAnalysisComponent(rev, id, c, count)
		acceptedAnalysis(t, ok, err)
	}
	if activate {
		ok, err := s.ActivateAnalysisGeneration(rev, id)
		acceptedAnalysis(t, ok, err)
	}
	return id
}
func TestAnalysisCompletionAndBoundedReads(t *testing.T) {
	c := newCatalog(t)
	s := scopedAnalysis(c.primary)
	before := c.primary.PayloadInputRevision()
	global := c.primary.MutationRevision()
	transactions := c.primary.WriteMark().Transactions
	id := fixtureAnalysis(t, s, true)
	if c.primary.WriteMark().Transactions <= transactions {
		t.Fatal("analysis batches were absent from native write observations")
	}
	if s.AnalysisMutationRevision() != 0 || before != c.primary.PayloadInputRevision() || global != c.primary.MutationRevision() {
		t.Fatal("analysis invalidated its payload revision")
	}
	h, found, err := s.LoadActiveAnalysisHeader(7)
	checkContract(t, err)
	if !found || h.GenerationID != id || h.CreatedAtUnix != 123 || h.NodeCount != 3 || h.CommunityCount != 2 || h.ProcessCount != 1 || h.ConceptCount != 3 || h.PageRankMax != 9 || h.Modularity != 0.5 || !h.ProcessesTruncated || h.ProcessesTruncationReason != "bounded" {
		t.Fatal(h, found)
	}
	if _, found, err = s.LoadActiveAnalysisHeader(8); found || err != nil {
		t.Fatal("wrong format appeared current", found, err)
	}
	rows, err := s.AnalysisNodeMetrics(id, []string{"z", "a", "missing"})
	checkContract(t, err)
	if len(rows) != 2 || rows[0].NodeID != "a" || rows[0].CommunityID != "c" || rows[0].Authority != 8 || rows[1].NodeID != "z" {
		t.Fatal(rows)
	}
	page, next, err := s.ListAnalysisNodeMetrics(id, 1, "")
	checkContract(t, err)
	if len(page) != 1 || page[0].NodeID != "a" || next != "a" {
		t.Fatal(page, next)
	}
	page, next, err = s.ListAnalysisNodeMetrics(id, 2, next)
	checkContract(t, err)
	if len(page) != 2 || page[0].NodeID != "b" || page[1].NodeID != "z" || next != "" {
		t.Fatal(page, next)
	}
	top, cur, err := s.TopAnalysisNodeMetrics(id, graph.AnalysisMetricPageRank, 1, nil)
	checkContract(t, err)
	if len(top) != 1 || top[0].NodeID != "b" || cur == nil {
		t.Fatal(top, cur)
	}
	top, cur, err = s.TopAnalysisNodeMetrics(id, graph.AnalysisMetricPageRank, 1, cur)
	checkContract(t, err)
	if len(top) != 1 || top[0].NodeID != "a" || cur == nil {
		t.Fatal(top, cur)
	}
	top, cur, err = s.TopAnalysisNodeMetrics(id, graph.AnalysisMetricPageRank, 1, cur)
	checkContract(t, err)
	if len(top) != 1 || top[0].NodeID != "z" || cur != nil {
		t.Fatal(top, cur)
	}
	for _, metric := range []graph.AnalysisMetric{graph.AnalysisMetricAuthority, graph.AnalysisMetricHub} {
		top, _, err = s.TopAnalysisNodeMetrics(id, metric, 100, nil)
		checkContract(t, err)
		want := "a"
		if metric == graph.AnalysisMetricHub {
			want = "b"
		}
		if len(top) != 3 || top[0].NodeID != want {
			t.Fatal(metric, top)
		}
	}
	communities, cn, err := s.ListAnalysisCommunitySummaries(id, 1, "")
	checkContract(t, err)
	if len(communities) != 1 || cn != "c" || !reflect.DeepEqual(communities[0].Files, []string{"dir/a.go", "nested/b.go"}) {
		t.Fatal(communities, cn)
	}
	communities, cn, err = s.ListAnalysisCommunitySummaries(id, 1, cn)
	checkContract(t, err)
	if len(communities) != 1 || communities[0].ParentID != "c" || cn != "" {
		t.Fatal(communities, cn)
	}
	members, mn, err := s.AnalysisCommunityMembers(id, "c", 1, "")
	checkContract(t, err)
	if len(members) != 1 || members[0].NodeID != "a" || mn != "a" {
		t.Fatal(members, mn)
	}
	members, mn, err = s.AnalysisCommunityMembers(id, "c", 1, mn)
	checkContract(t, err)
	if len(members) != 1 || members[0].NodeID != "b" || mn != "" {
		t.Fatal(members, mn)
	}
	processes, pn, err := s.ListAnalysisProcessSummaries(id, 0, "")
	checkContract(t, err)
	if len(processes) != 1 || processes[0].Name != "Run" || processes[0].EntryPoint != "a" || !processes[0].Truncated || !reflect.DeepEqual(processes[0].Files, []string{"nested/b.go", "dir/a.go"}) || pn != "" {
		t.Fatal(processes, pn)
	}
	steps, sn, err := s.AnalysisProcessSteps(id, "p", 2, -1)
	checkContract(t, err)
	if len(steps) != 2 || sn != 1 || steps[1].Depth != 1 {
		t.Fatal(steps, sn)
	}
	steps, sn, err = s.AnalysisProcessSteps(id, "p", 2, sn)
	checkContract(t, err)
	if len(steps) != 1 || steps[0].NodeID != "a" || steps[0].Ordinal != 2 || sn != -1 {
		t.Fatal(steps, sn)
	}
	memberships, err := s.AnalysisMembershipsContext(context.Background(), id, []string{"z", "a"})
	checkContract(t, err)
	wantMembership := []graph.AnalysisMembership{{NodeID: "a", CommunityID: "c", ProcessID: "p"}, {NodeID: "a", CommunityID: "c", ProcessID: "p"}, {NodeID: "z", CommunityID: "z"}}
	if !reflect.DeepEqual(memberships, wantMembership) {
		t.Fatal(memberships)
	}
	pm, err := s.AnalysisProcessesForNodes(id, []string{"a", "b", "z"})
	checkContract(t, err)
	if !reflect.DeepEqual(pm, []graph.AnalysisProcessMembership{{NodeID: "a", ProcessID: "p"}, {NodeID: "b", ProcessID: "p"}}) {
		t.Fatal(pm)
	}
	concepts, err := s.AnalysisConcepts(id, []string{"missing", "x"}, graph.AnalysisConceptForward)
	checkContract(t, err)
	if !reflect.DeepEqual(concepts.Concepts, []graph.AnalysisConcept{{Token: "missing"}, {Token: "x", InVocabulary: true}}) || !reflect.DeepEqual(concepts.Relations, []graph.AnalysisConceptRelation{{Token: "x", RelatedToken: "z", Rank: 0}, {Token: "x", RelatedToken: "y", Rank: 1}}) {
		t.Fatal(concepts)
	}
	concepts, err = s.AnalysisConcepts(id, []string{"x"}, graph.AnalysisConceptReverse)
	checkContract(t, err)
	if !reflect.DeepEqual(concepts.Relations, []graph.AnalysisConceptRelation{{Token: "y", RelatedToken: "x", Rank: 0}}) {
		t.Fatal(concepts)
	}
	concepts, tn, err := s.ListAnalysisConcepts(id, 1, "")
	checkContract(t, err)
	if len(concepts.Concepts) != 1 || tn != "x" || len(concepts.Relations) != 2 {
		t.Fatal(concepts, tn)
	}
	concepts, tn, err = s.ListAnalysisConcepts(id, 2, tn)
	checkContract(t, err)
	if len(concepts.Concepts) != 2 || concepts.Concepts[0].Token != "y" || tn != "" {
		t.Fatal(concepts, tn)
	}
	for _, item := range []struct {
		kind graph.AnalysisBlobComponent
		want []byte
	}{{graph.AnalysisBlobAdjacency, []byte{1, 2, 3}}, {graph.AnalysisBlobLeiden, []byte{4, 5}}} {
		blob, found, err := s.LoadAnalysisBlob(id, item.kind)
		checkContract(t, err)
		if !found || !slices.Equal(blob, item.want) {
			t.Fatal(blob, found)
		}
		blob[0] = 99
	}
	installed := false
	if !s.CommitAnalysisSnapshot(s.AnalysisMutationRevision(), func() { installed = true }) || !installed {
		t.Fatal("snapshot refused")
	}
	empty := emptyAnalysis(t, s, true)
	if empty <= id {
		t.Fatal("analysis ID reused")
	}
	if _, err := s.AnalysisNodeMetrics(id, []string{"a"}); !errors.Is(err, graph.ErrAnalysisGenerationInactive) {
		t.Fatal("superseded analysis readable", err)
	}
	if _, found, err := s.LoadActiveAnalysisHeader(7); err != nil || !found {
		t.Fatal("zero-output analysis absent", found, err)
	}
}
func TestAnalysisPartialAndRefusedWritesPreserveActive(t *testing.T) {
	c := newCatalog(t)
	s := scopedAnalysis(c.primary)
	old := emptyAnalysis(t, s, true)
	rev := s.AnalysisMutationRevision()
	id := beginAnalysis(t, s, graph.AnalysisGenerationHeader{FormatVersion: 7, NodeCount: 1, CommunityCount: 1, ProcessCount: 1})
	if ok, err := s.ActivateAnalysisGeneration(rev, id); ok || err == nil {
		t.Fatal("partial generation activated", ok, err)
	}
	if _, err := s.AnalysisNodeMetrics(id, []string{"a"}); !errors.Is(err, graph.ErrAnalysisGenerationInactive) {
		t.Fatal(err)
	}
	if ok, err := s.AppendAnalysisNodes(rev, id, []graph.AnalysisNodeMetric{{NodeID: "a", CommunityID: "missing"}}); ok || err == nil {
		t.Fatal("missing community accepted", ok, err)
	}
	ok, err := s.AppendAnalysisCommunities(rev, id, []graph.AnalysisCommunitySummary{{ID: "c", Size: 1}})
	acceptedAnalysis(t, ok, err)
	if ok, err = s.AppendAnalysisNodes(rev, id, []graph.AnalysisNodeMetric{{NodeID: "a"}, {NodeID: "a"}}); ok || err == nil {
		t.Fatal("duplicate chunk accepted", ok, err)
	}
	ok, err = s.AppendAnalysisNodes(rev, id, []graph.AnalysisNodeMetric{{NodeID: "a", CommunityID: "c", PageRank: 1}})
	acceptedAnalysis(t, ok, err)
	ok, err = s.AppendAnalysisNodes(rev, id, []graph.AnalysisNodeMetric{{NodeID: "a", CommunityID: "c", PageRank: 2}})
	acceptedAnalysis(t, ok, err)
	if ok, err = s.SealAnalysisComponent(rev, id, graph.AnalysisComponentNodes, 2); ok || err == nil {
		t.Fatal("wrong completion count", ok, err)
	}
	ok, err = s.SealAnalysisComponent(rev, id, graph.AnalysisComponentNodes, 1)
	acceptedAnalysis(t, ok, err)
	if ok, err = s.AppendAnalysisNodes(rev, id, nil); ok || err == nil {
		t.Fatal("sealed component writable", ok, err)
	}
	if ok, err = s.AppendAnalysisProcesses(rev, id, []graph.AnalysisProcessSummary{{ID: "p", StepCount: 1}}, []graph.AnalysisProcessStep{{ProcessID: "p", NodeID: "missing", Ordinal: 0}}); ok || err == nil {
		t.Fatal("missing step node", ok, err)
	}
	ok, err = s.AppendAnalysisProcesses(rev, id, []graph.AnalysisProcessSummary{{ID: "p", StepCount: 1}}, nil)
	acceptedAnalysis(t, ok, err)
	if ok, err = s.SealAnalysisComponent(rev, id, graph.AnalysisComponentProcesses, 1); ok || err == nil {
		t.Fatal("incomplete steps sealed", ok, err)
	}
	if ok, err = s.AppendAnalysisConcepts(rev, id, []graph.AnalysisConcept{{Token: "x"}}, []graph.AnalysisConceptRelation{{Token: "x", RelatedToken: "missing"}}); ok || err == nil {
		t.Fatal("missing concept accepted", ok, err)
	}
	if ok, err = s.PutAnalysisBlob(rev, id, graph.AnalysisBlob{Component: graph.AnalysisBlobLeiden}); ok || err == nil {
		t.Fatal("empty blob", ok, err)
	}
	checkContract(t, s.AbortAnalysisGeneration(id))
	checkContract(t, s.AbortAnalysisGeneration(id))
	if ok, err = s.AppendAnalysisCommunities(rev, id, nil); ok || err != nil {
		t.Fatal("aborted write accepted", ok, err)
	}
	if err = s.AbortAnalysisGeneration(old); err == nil {
		t.Fatal("ready analysis aborted")
	}
	h, found, err := s.LoadActiveAnalysisHeader(7)
	checkContract(t, err)
	if !found || h.GenerationID != old {
		t.Fatal("refusal changed old pointer", h, found)
	}
	if c.primary.Err() != nil {
		t.Fatal("semantic refusal poisoned owner", c.primary.Err())
	}
}
func TestAnalysisViewRevisionAndMutationInvalidation(t *testing.T) {
	c := newCatalog(t)
	first := startBuild(t, c, requestFor(c, "analysis-first", "one"), "First")
	a := scopedAnalysis(first.Store.(*store))
	second := startBuild(t, c, requestFor(c, "analysis-second", "two"), "Second")
	b := scopedAnalysis(second.Store.(*store))
	id := emptyAnalysis(t, a, true)
	// Another full base has no inheritance over this physical payload.
	b.AddNode(node("R:b", "B", "b.go", "R", "go", graph.KindFunction))
	if _, found, err := a.LoadActiveAnalysisHeader(7); err != nil || !found {
		t.Fatal("other view invalidated analysis", found, err)
	}
	rev := a.AnalysisMutationRevision()
	pending := emptyAnalysis(t, a, false)
	a.AddNode(node("R:new", "New", "n.go", "R", "go", graph.KindFunction))
	if a.AnalysisMutationRevision() == rev {
		t.Fatal("own mutation did not move revision")
	}
	if _, ok, err := a.BeginAnalysisGeneration(rev, graph.AnalysisGenerationHeader{}); ok || err != nil {
		t.Fatal("stale begin", ok, err)
	}
	for name, call := range map[string]func() (bool, error){"append": func() (bool, error) { return a.AppendAnalysisNodes(rev, pending, nil) }, "seal": func() (bool, error) { return a.SealAnalysisComponent(rev, pending, graph.AnalysisComponentNodes, 0) }, "activate": func() (bool, error) { return a.ActivateAnalysisGeneration(rev, pending) }} {
		if ok, err := call(); ok || err != nil {
			t.Fatal(name, ok, err)
		}
	}
	installed := false
	if a.CommitAnalysisSnapshot(rev, func() { installed = true }) || installed {
		t.Fatal("stale snapshot installed")
	}
	if _, err := a.AnalysisNodeMetrics(id, []string{"a"}); !errors.Is(err, graph.ErrAnalysisGenerationInactive) {
		t.Fatal("mutation left active analysis", err)
	}
	if _, ok, err := a.LoadActiveAnalysisHeader(7); err != nil || ok {
		t.Fatal("stale header loaded", ok, err)
	}
}

func TestAnalysisRefusalsAndBoundContext(t *testing.T) {
	var absent *store
	if absent.ViewScopedAnalysisStore() != nil || absent.BindAnalysisWriteContext(context.Background()) != nil {
		t.Fatal("nil analysis handle gained authority")
	}
	t.Run("catalogless", func(t *testing.T) {
		private, err := openBase(filepath.Join(t.TempDir(), "private"))
		checkContract(t, err)
		defer func() { checkContract(t, private.Close()) }()
		s := scopedAnalysis(private)
		if _, ok, err := s.BeginAnalysisGeneration(0, graph.AnalysisGenerationHeader{}); ok || err == nil {
			t.Fatal("catalogless cache write accepted", ok, err)
		}
	})
	t.Run("allocation-exhausted", func(t *testing.T) {
		c := newCatalog(t)
		s := scopedAnalysis(c.primary)
		checkContract(t, c.primary.db.Set([]byte{analysisPrefix, 'M'}, localBytes(math.MaxInt64), pebble.Sync))
		if _, ok, err := s.BeginAnalysisGeneration(0, graph.AnalysisGenerationHeader{}); ok || err == nil {
			t.Fatal("exhausted analysis ID wrapped", ok, err)
		}
	})
	c := newCatalog(t)
	s := scopedAnalysis(c.primary)
	rev := s.AnalysisMutationRevision()
	id := emptyAnalysis(t, s, true)
	if _, _, err := c.primary.BeginAnalysisGeneration(c.primary.AnalysisMutationRevision(), graph.AnalysisGenerationHeader{}); !errors.Is(err, errNotBuilt) {
		t.Fatal("global persistence did not refuse", err)
	}
	if _, _, err := c.primary.LoadActiveAnalysisHeader(7); !errors.Is(err, errNotBuilt) {
		t.Fatal("global read did not refuse", err)
	}
	if c.primary.CommitAnalysisSnapshot(c.primary.MutationRevision(), func() { t.Fatal("global install") }) {
		t.Fatal("global snapshot succeeded")
	}
	for _, header := range []graph.AnalysisGenerationHeader{{GenerationID: 1}, {GraphRevision: rev + 1}, {NodeCount: -1}, {CommunityCount: -1}, {ProcessCount: -1}, {ConceptCount: -1}, {PageRankMax: math.NaN()}, {AuthorityMax: math.Inf(1)}, {HubMax: math.Inf(-1)}, {Modularity: math.NaN()}} {
		if _, ok, err := s.BeginAnalysisGeneration(rev, header); ok || err == nil {
			t.Fatal(header, ok, err)
		}
	}
	pending := beginAnalysis(t, s, graph.AnalysisGenerationHeader{})
	for name, call := range map[string]func() (bool, error){
		"bad node": func() (bool, error) {
			return s.AppendAnalysisNodes(rev, pending, []graph.AnalysisNodeMetric{{NodeID: ""}})
		},
		"row id": func() (bool, error) {
			return s.AppendAnalysisNodes(rev, pending, []graph.AnalysisNodeMetric{{NodeID: "a", RowID: 1}})
		},
		"node metric": func() (bool, error) {
			return s.AppendAnalysisNodes(rev, pending, []graph.AnalysisNodeMetric{{NodeID: "a", Hub: math.NaN()}})
		},
		"large chunk": func() (bool, error) {
			return s.AppendAnalysisNodes(rev, pending, make([]graph.AnalysisNodeMetric, 5001))
		},
		"community size": func() (bool, error) {
			return s.AppendAnalysisCommunities(rev, pending, []graph.AnalysisCommunitySummary{{ID: "c", Size: -1}})
		},
		"community metric": func() (bool, error) {
			return s.AppendAnalysisCommunities(rev, pending, []graph.AnalysisCommunitySummary{{ID: "c", Cohesion: math.NaN()}})
		},
		"duplicate file": func() (bool, error) {
			return s.AppendAnalysisCommunities(rev, pending, []graph.AnalysisCommunitySummary{{ID: "c", Files: []string{"x", "x"}}})
		},
		"empty file": func() (bool, error) {
			return s.AppendAnalysisProcesses(rev, pending, []graph.AnalysisProcessSummary{{ID: "p", Files: []string{""}}}, nil)
		},
		"bad process": func() (bool, error) {
			return s.AppendAnalysisProcesses(rev, pending, []graph.AnalysisProcessSummary{{ID: "p", StepCount: -1}}, nil)
		},
		"bad step": func() (bool, error) {
			return s.AppendAnalysisProcesses(rev, pending, nil, []graph.AnalysisProcessStep{{ProcessID: "p", NodeID: "a", Ordinal: -1}})
		},
		"duplicate step": func() (bool, error) {
			return s.AppendAnalysisProcesses(rev, pending, nil, []graph.AnalysisProcessStep{{ProcessID: "p", NodeID: "a"}, {ProcessID: "p", NodeID: "b"}})
		},
		"bad concept": func() (bool, error) {
			return s.AppendAnalysisConcepts(rev, pending, []graph.AnalysisConcept{{Token: ""}}, nil)
		},
		"bad relation": func() (bool, error) {
			return s.AppendAnalysisConcepts(rev, pending, nil, []graph.AnalysisConceptRelation{{Token: "x", RelatedToken: "y", Rank: -1}})
		},
		"duplicate relation": func() (bool, error) {
			return s.AppendAnalysisConcepts(rev, pending, nil, []graph.AnalysisConceptRelation{{Token: "x", RelatedToken: "y"}, {Token: "x", RelatedToken: "y"}})
		},
		"blob component": func() (bool, error) {
			return s.PutAnalysisBlob(rev, pending, graph.AnalysisBlob{Component: "other", Payload: []byte{1}})
		},
		"seal component":     func() (bool, error) { return s.SealAnalysisComponent(rev, pending, "other", 0) },
		"seal rows":          func() (bool, error) { return s.SealAnalysisComponent(rev, pending, graph.AnalysisComponentNodes, -1) },
		"unknown generation": func() (bool, error) { return s.AppendAnalysisNodes(rev, 999, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			if ok, err := call(); ok || err == nil {
				t.Fatal(ok, err)
			}
		})
	}
	for _, limit := range []int{-1, 1001} {
		if _, _, err := s.ListAnalysisNodeMetrics(id, limit, ""); err == nil {
			t.Fatal("invalid limit")
		}
	}
	if _, err := s.AnalysisNodeMetrics(id, []string{"a", "a"}); err == nil {
		t.Fatal("duplicate query accepted")
	}
	if _, err := s.AnalysisNodeMetrics(id, []string{""}); err == nil {
		t.Fatal("empty query identity")
	}
	if rows, err := s.AnalysisNodeMetrics(999, nil); err != nil || len(rows) != 0 {
		t.Fatal("empty IDs read whole analysis", rows, err)
	}
	if _, _, err := s.TopAnalysisNodeMetrics(id, "other", 1, nil); err == nil {
		t.Fatal("invalid metric")
	}
	if _, _, err := s.TopAnalysisNodeMetrics(id, graph.AnalysisMetricHub, 1, &graph.AnalysisMetricCursor{Score: math.NaN(), RowID: 1}); err == nil {
		t.Fatal("invalid score")
	}
	if _, _, err := s.TopAnalysisNodeMetrics(id, graph.AnalysisMetricHub, 1, &graph.AnalysisMetricCursor{}); err == nil {
		t.Fatal("invalid row id")
	}
	if _, _, err := s.AnalysisCommunityMembers(id, "", 1, ""); err == nil {
		t.Fatal("empty community")
	}
	if _, _, err := s.AnalysisProcessSteps(id, "", 1, -1); err == nil {
		t.Fatal("empty process")
	}
	if _, _, err := s.AnalysisProcessSteps(id, "p", 1, -2); err == nil {
		t.Fatal("invalid step cursor")
	}
	if _, err := s.AnalysisConcepts(id, nil, "other"); err == nil {
		t.Fatal("invalid direction")
	}
	if _, _, err := s.LoadAnalysisBlob(id, "other"); err == nil {
		t.Fatal("invalid blob read")
	}
	if err := s.AbortAnalysisGeneration(0); err == nil {
		t.Fatal("invalid abort id")
	}
	for _, bounds := range [][2]int{{-1, 1}, {1, -1}, {1, 5001}} {
		if _, err := s.PruneAnalysisGenerations(context.Background(), bounds[0], bounds[1]); err == nil {
			t.Fatal("invalid prune", bounds)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	bound := s.BindAnalysisWriteContext(ctx).(*store)
	if bound.baseCore != s.baseCore || !bound.analysisScoped || !bound.borrowed || !bound.SharesSymbolSearchCore(s) {
		t.Fatal("bound handle dropped selected identity")
	}
	if _, ok, err := bound.BeginAnalysisGeneration(rev, graph.AnalysisGenerationHeader{}); ok || !errors.Is(err, context.Canceled) {
		t.Fatal(ok, err)
	}
	if ok, err := bound.AppendAnalysisNodes(rev, pending, nil); ok || !errors.Is(err, context.Canceled) {
		t.Fatal(ok, err)
	}
	if _, _, err := bound.LoadActiveAnalysisHeader(7); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := bound.AbortAnalysisGeneration(pending); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.PruneAnalysisGenerations(ctx, 1, 1); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.AnalysisMembershipsContext(ctx, id, []string{"a"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if bound.CommitAnalysisSnapshot(rev, func() { t.Fatal("canceled install") }) {
		t.Fatal("canceled snapshot succeeded")
	}
	if s.CommitAnalysisSnapshot(rev, nil) {
		t.Fatal("nil install")
	}
	checkContract(t, bound.Close())
	if c.primary.Err() != nil {
		t.Fatal("refusal retained failure")
	}
	checkContract(t, c.Close())
	if _, _, err := s.LoadActiveAnalysisHeader(7); err == nil {
		t.Fatal("closed owner read")
	}
	if _, ok, err := s.BeginAnalysisGeneration(rev, graph.AnalysisGenerationHeader{}); ok || err == nil {
		t.Fatal("closed owner write", ok, err)
	}
}
func TestAnalysisEveryNativeMutationInvalidatesOnlyItsView(t *testing.T) {
	for _, kind := range []string{"node", "batch", "metadata", "receipt", "provenance", "reindex", "attributes", "terminal", "eviction"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			s := scopedAnalysis(c.primary)
			a := node("a", "A", "a.go", "R", "go", graph.KindFunction)
			z := node("z", "Z", "z.go", "R", "go", graph.KindFunction)
			e := edge(a.ID, z.ID)
			s.AddBatch([]*graph.Node{a, z}, []*graph.Edge{e})
			id := emptyAnalysis(t, s, true)
			before := s.AnalysisMutationRevision()
			switch kind {
			case "node":
				s.AddNode(node("n", "N", "n.go", "R", "go", graph.KindFunction))
			case "batch":
				checkContract(t, s.AddBatchChecked([]*graph.Node{node("n", "N", "n.go", "R", "go", graph.KindFunction)}, nil))
			case "metadata":
				checkContract(t, s.SetFileMetas("R", []graph.FileMetaRow{{FilePath: "a.go", ContentHash: "x"}}))
			case "receipt":
				checkContract(t, s.SetContractBoundaryReceiptBaselineContext(context.Background(), graph.ContractBoundaryReceiptBaseline{RepoPrefix: "R", Version: "v", Fingerprint: "f"}))
			case "provenance":
				if !s.SetEdgeProvenance(e, "changed") {
					t.Fatal("fixture did not mutate")
				}
			case "reindex":
				e.To = "unresolved:new"
				s.ReindexEdge(e, z.ID)
			case "attributes":
				e.Meta = map[string]any{"value": 1}
				s.PersistEdgeAttributes(e)
			case "terminal":
				e.Meta = map[string]any{graph.EdgeMetaResolveTerminal: true}
				s.PersistEdgeTerminalStamps([]*graph.Edge{e})
			case "eviction":
				s.EvictFile("a.go")
			}
			if kind == "metadata" || kind == "receipt" {
				if before != s.AnalysisMutationRevision() {
					t.Fatal("non-graph write advanced analysis revision")
				}
				if _, found, err := s.LoadActiveAnalysisHeader(7); err != nil || !found {
					t.Fatal("non-graph write invalidated analysis", found, err)
				}
				return
			}
			if before == s.AnalysisMutationRevision() {
				t.Fatal("fixture did not advance graph revision")
			}
			if _, err := s.AnalysisNodeMetrics(id, []string{"a"}); !errors.Is(err, graph.ErrAnalysisGenerationInactive) {
				t.Fatal("mutation left stale analysis", err)
			}
		})
	}
	c := newCatalog(t)
	s := scopedAnalysis(c.primary)
	id := emptyAnalysis(t, s, true)
	rev := s.AnalysisMutationRevision()
	s.AddBatch(nil, nil)
	s.PersistEdgeAttributes(nil)
	if s.AnalysisMutationRevision() != rev {
		t.Fatal("empty mutation advanced clock")
	}
	if _, found, err := s.LoadActiveAnalysisHeader(7); err != nil || !found {
		t.Fatal("empty mutation invalidated analysis", found, err)
	}
	if _, err := s.AnalysisNodeMetrics(id, nil); err != nil {
		t.Fatal(err)
	}
}
func TestAnalysisSealedViewRestartAndForeignAuthority(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	c, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	b := startBuild(t, c, requestFor(c, "analysis-sealed", "sealed"), "Before")
	gid := b.Store.(*store).ViewGeneration()
	sealed := publishBuild(t, c, b, changesFor(b.Version))
	s := scopedAnalysis(c.primary.AtGenerationStore(gid).(*store))
	catalogBefore := catalogState(t, c)
	sealedDir := filepath.Join(c.root, "objects", sealed.reference.Seal)
	beforeFiles, err := payloadInventory(sealedDir)
	checkContract(t, err)
	id := fixtureAnalysis(t, s, true)
	unfinished := emptyAnalysis(t, s, false)
	rev := s.AnalysisMutationRevision()
	other := scopedAnalysis(c.primary)
	if _, err := other.AnalysisNodeMetrics(id, []string{"a"}); !errors.Is(err, graph.ErrAnalysisGenerationInactive) {
		t.Fatal("foreign view read", err)
	}
	if ok, err := other.AppendAnalysisNodes(other.AnalysisMutationRevision(), unfinished, nil); ok || err == nil {
		t.Fatal("foreign view append", ok, err)
	}
	if err := other.AbortAnalysisGeneration(unfinished); err == nil {
		t.Fatal("foreign view abort")
	}
	if ok, err := other.ActivateAnalysisGeneration(other.AnalysisMutationRevision(), unfinished); ok || err == nil {
		t.Fatal("foreign view activate", ok, err)
	}
	if catalogState(t, c) != catalogBefore {
		t.Fatal("analysis changed publication")
	}
	afterFiles, err := payloadInventory(sealedDir)
	checkContract(t, err)
	if !reflect.DeepEqual(beforeFiles, afterFiles) {
		t.Fatal("analysis changed sealed payload bytes")
	}
	checkContract(t, c.Close())
	c, err = openCatalog(root, catalogOptions{})
	checkContract(t, err)
	t.Cleanup(func() { checkContract(t, c.Close()) })
	s = scopedAnalysis(c.primary.AtGenerationStore(gid).(*store))
	h, found, err := s.LoadActiveAnalysisHeader(7)
	checkContract(t, err)
	if !found || h.GenerationID != id || h.GraphRevision != s.AnalysisMutationRevision() {
		t.Fatal("reopen lost active selected analysis", h, found)
	}
	rows, err := s.AnalysisNodeMetrics(id, []string{"a", "z"})
	checkContract(t, err)
	if len(rows) != 2 {
		t.Fatal(rows)
	}
	if ok, err := s.AppendAnalysisNodes(rev, unfinished, nil); ok || err != nil {
		t.Fatal("restart resumed abandoned builder", ok, err)
	}
	if _, err := s.PruneAnalysisGenerations(context.Background(), 1, 1); err != nil {
		t.Fatal(err)
	}
	newer := emptyAnalysis(t, s, false)
	if newer <= unfinished {
		t.Fatal("restart reused analysis id")
	}
	// Primary changes are not inherited by this immutable full-base view.
	c.primary.AddNode(node("primary", "Primary", "p.go", "R", "go", graph.KindFunction))
	if _, found, err := s.LoadActiveAnalysisHeader(7); err != nil || !found {
		t.Fatal("full-base analysis inherited primary mutation", found, err)
	}
}
func TestAnalysisInvalidationSurvivesRestart(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	c, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	s := scopedAnalysis(c.primary)
	id := emptyAnalysis(t, s, true)
	s.AddNode(node("a", "A", "a.go", "R", "go", graph.KindFunction))
	checkContract(t, c.Close())
	c, err = openCatalog(root, catalogOptions{})
	checkContract(t, err)
	t.Cleanup(func() { checkContract(t, c.Close()) })
	s = scopedAnalysis(c.primary)
	if _, found, err := s.LoadActiveAnalysisHeader(7); err != nil || found {
		t.Fatal("stale pointer resurrected", found, err)
	}
	if _, err := s.AnalysisNodeMetrics(id, []string{"a"}); !errors.Is(err, graph.ErrAnalysisGenerationInactive) {
		t.Fatal(err)
	}
}
func TestAnalysisPruneRetainsRootsAndResumes(t *testing.T) {
	c := newCatalog(t)
	s := scopedAnalysis(c.primary)
	active := emptyAnalysis(t, s, true)
	var old []int64
	for i := 0; i < 4; i++ {
		id := emptyAnalysis(t, s, false)
		checkContract(t, s.AbortAnalysisGeneration(id))
		old = append(old, id)
	}
	building := emptyAnalysis(t, s, false)
	removed, err := s.PruneAnalysisGenerations(context.Background(), 1, 1)
	checkContract(t, err)
	if removed == 0 {
		t.Fatal("no obsolete rows deleted")
	}
	checkContract(t, c.primary.readContext(context.Background(), func(r baseRows) error {
		for _, id := range append(old[:3:3], active, building, old[3]) {
			_, found, e := analysisGet[analysisRecord](r, analysisKey(0, id, 'H'))
			if e != nil {
				return e
			}
			want := id == active || id == building || id == old[3]
			if found != want {
				t.Fatalf("id %d found=%v want=%v", id, found, want)
			}
		}
		return nil
	}))
	again, err := s.PruneAnalysisGenerations(context.Background(), 0, 0)
	checkContract(t, err)
	if again != 0 {
		t.Fatal("prune replay removed roots", again)
	}
	if ok, err := s.ActivateAnalysisGeneration(s.AnalysisMutationRevision(), building); !ok || err != nil {
		t.Fatal("prune collected current builder", ok, err)
	}
}
func TestAnalysisCorruptionClearsOnlySelectedPointer(t *testing.T) {
	c := newCatalog(t)
	s := scopedAnalysis(c.primary)
	id := emptyAnalysis(t, s, true)
	b := startBuild(t, c, requestFor(c, "analysis-other", "other"), "Other")
	other := scopedAnalysis(b.Store.(*store))
	otherID := emptyAnalysis(t, other, true)
	key := analysisKey(0, id, 'a')
	checkContract(t, c.primary.db.Set(key, []byte(`""`), pebble.Sync))
	if _, found, err := s.LoadActiveAnalysisHeader(7); found || !errors.Is(err, graph.ErrAnalysisGenerationCorrupt) {
		t.Fatal("corrupt component accepted", found, err)
	}
	if _, found, err := s.LoadActiveAnalysisHeader(7); found || err != nil {
		t.Fatal("corrupt pointer not cleared", found, err)
	}
	if h, found, err := other.LoadActiveAnalysisHeader(7); !found || err != nil || h.GenerationID != otherID {
		t.Fatal("other pointer changed", h, found, err)
	}
}

func TestAnalysisSnapshotHoldsNativeMutationGate(t *testing.T) {
	c := newCatalog(t)
	s := scopedAnalysis(c.primary)
	locked := false
	if !s.CommitAnalysisSnapshot(s.AnalysisMutationRevision(), func() {
		if s.identity.writeMu.TryLock() {
			s.identity.writeMu.Unlock()
			t.Fatal("snapshot install escaped the native mutation gate")
		}
		locked = true
	}) || !locked {
		t.Fatal("snapshot not installed")
	}
}
func TestAnalysisUpsertsReplaceOnlyOwnedIndexes(t *testing.T) {
	c := newCatalog(t)
	s := scopedAnalysis(c.primary)
	rev := s.AnalysisMutationRevision()
	id := beginAnalysis(t, s, graph.AnalysisGenerationHeader{FormatVersion: 7, NodeCount: 2, CommunityCount: 2, ProcessCount: 1, ConceptCount: 2})
	ok, err := s.AppendAnalysisCommunities(rev, id, []graph.AnalysisCommunitySummary{{ID: "c"}, {ID: "z"}})
	acceptedAnalysis(t, ok, err)
	ok, err = s.AppendAnalysisNodes(rev, id, []graph.AnalysisNodeMetric{{NodeID: "a", CommunityID: "c", PageRank: 9}, {NodeID: "b", CommunityID: "c", PageRank: 1}})
	acceptedAnalysis(t, ok, err)
	ok, err = s.AppendAnalysisNodes(rev, id, []graph.AnalysisNodeMetric{{NodeID: "a", CommunityID: "z", PageRank: -2}})
	acceptedAnalysis(t, ok, err)
	ok, err = s.AppendAnalysisProcesses(rev, id, []graph.AnalysisProcessSummary{{ID: "p", StepCount: 1}}, []graph.AnalysisProcessStep{{ProcessID: "p", NodeID: "a"}})
	acceptedAnalysis(t, ok, err)
	ok, err = s.AppendAnalysisProcesses(rev, id, nil, []graph.AnalysisProcessStep{{ProcessID: "p", NodeID: "b"}})
	acceptedAnalysis(t, ok, err)
	concepts := []graph.AnalysisConcept{{Token: "x"}, {Token: "y"}}
	relations := []graph.AnalysisConceptRelation{{Token: "x", RelatedToken: "y"}}
	for i := 0; i < 2; i++ {
		ok, err = s.AppendAnalysisConcepts(rev, id, concepts, relations)
		acceptedAnalysis(t, ok, err)
	}
	counts := []int{2, 2, 1, 2, 1, 1}
	for i, component := range analysisComponents {
		if i >= 4 {
			ok, err = s.PutAnalysisBlob(rev, id, graph.AnalysisBlob{Component: graph.AnalysisBlobComponent(component), Payload: []byte{1}})
			acceptedAnalysis(t, ok, err)
		}
		ok, err = s.SealAnalysisComponent(rev, id, component, counts[i])
		acceptedAnalysis(t, ok, err)
	}
	ok, err = s.ActivateAnalysisGeneration(rev, id)
	acceptedAnalysis(t, ok, err)
	top, _, err := s.TopAnalysisNodeMetrics(id, graph.AnalysisMetricPageRank, 10, nil)
	checkContract(t, err)
	if len(top) != 2 || top[0].NodeID != "b" || top[1].PageRank != -2 {
		t.Fatal("upsert left old score index", top)
	}
	members, _, err := s.AnalysisCommunityMembers(id, "c", 10, "")
	checkContract(t, err)
	if len(members) != 1 || members[0].NodeID != "b" {
		t.Fatal("upsert left old community index", members)
	}
	pm, err := s.AnalysisProcessesForNodes(id, []string{"a", "b"})
	checkContract(t, err)
	if !reflect.DeepEqual(pm, []graph.AnalysisProcessMembership{{NodeID: "b", ProcessID: "p"}}) {
		t.Fatal("step update left old node index", pm)
	}
	result, err := s.AnalysisConcepts(id, []string{"x"}, graph.AnalysisConceptForward)
	checkContract(t, err)
	if !reflect.DeepEqual(result.Relations, relations) {
		t.Fatal("relation replay duplicated rows", result)
	}
}
func TestAnalysisRestartCannotResumeZeroRevisionBuilder(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	c, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	s := scopedAnalysis(c.primary)
	id := emptyAnalysis(t, s, false)
	if s.AnalysisMutationRevision() != 0 {
		t.Fatal("fixture requires zero revision")
	}
	checkContract(t, c.Close())
	c, err = openCatalog(root, catalogOptions{})
	checkContract(t, err)
	t.Cleanup(func() { checkContract(t, c.Close()) })
	s = scopedAnalysis(c.primary)
	if ok, err := s.ActivateAnalysisGeneration(0, id); ok || err != nil {
		t.Fatal("old incarnation resumed building analysis", ok, err)
	}
}

func TestAnalysisPruneRefusesShortStoredKey(t *testing.T) {
	c := newCatalog(t)
	s := scopedAnalysis(c.primary)
	id := emptyAnalysis(t, s, false)
	checkContract(t, s.AbortAnalysisGeneration(id))
	second := emptyAnalysis(t, s, false)
	checkContract(t, s.AbortAnalysisGeneration(second))
	emptyAnalysis(t, s, false)
	checkContract(t, c.primary.db.Set(analysisKey(0, id, 0), []byte{1}, pebble.Sync))
	if _, err := s.PruneAnalysisGenerations(context.Background(), 1, 1); err == nil {
		t.Fatal("malformed analysis key did not refuse")
	}

	t.Run("short-generation", func(t *testing.T) {
		c := newCatalog(t)
		s := scopedAnalysis(c.primary)
		id := emptyAnalysis(t, s, false)
		checkContract(t, s.AbortAnalysisGeneration(id))
		key := analysisKey(0, id, 0)[:11]
		checkContract(t, c.primary.db.Set(key, []byte{1}, pebble.Sync))
		if _, err := s.PruneAnalysisGenerations(context.Background(), 1, 1); err == nil {
			t.Fatal("short generation key did not refuse")
		}
	})
}
