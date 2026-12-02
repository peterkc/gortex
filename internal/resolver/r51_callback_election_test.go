package resolver

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

type r51CallbackStore struct {
	*graph.Graph
	byName      map[string][]*graph.Node
	pointNames  []string
	batchNames  [][]string
	registrars  []string
	onPointRead func()
}

func (s *r51CallbackStore) FindNodesByName(name string) []*graph.Node {
	s.pointNames = append(s.pointNames, name)
	if s.onPointRead != nil {
		s.onPointRead()
	}
	return s.byName[name]
}

func (s *r51CallbackStore) FindNodesByNames(names []string) map[string][]*graph.Node {
	s.batchNames = append(s.batchNames, slices.Clone(names))
	out := make(map[string][]*graph.Node)
	for _, name := range names {
		if rows, ok := s.byName[name]; ok {
			out[name] = rows
		}
	}
	return out
}

func (s *r51CallbackStore) GetNode(id string) *graph.Node {
	s.registrars = append(s.registrars, id)
	return s.Graph.GetNode(id)
}

func r51CallbackEvents(events []r51ResolverEvent, op string) []map[string]any {
	var out []map[string]any
	for _, event := range events {
		if event.Producer == "fn-value" && event.Op == op {
			out = append(out, event.Data)
		}
	}
	return out
}

func r51CallbackRegistrations(t *testing.T, g graph.Store, from string) []string {
	t.Helper()
	var rows []string
	for _, edge := range g.GetOutEdges(from) {
		if edge.Meta["via"] == fnValueRegistrationVia {
			row, err := json.Marshal(graph.R51Edge(edge))
			require.NoError(t, err)
			rows = append(rows, string(row))
		}
	}
	slices.Sort(rows)
	return rows
}

func TestR51CallbackElectionNameReads(t *testing.T) {
	method := func(id, receiver string) *graph.Node {
		return &graph.Node{ID: id, Name: "m", Kind: graph.KindMethod, Meta: map[string]any{"receiver": receiver}}
	}
	fixture := func(capture bool) ([]string, []r51ResolverEvent) {
		t.Helper()
		g := &r51CallbackStore{Graph: graph.New(), byName: map[string][]*graph.Node{
			"cross": {
				nil,
				{ID: "variable", Kind: graph.KindVariable},
				{ID: "local", Kind: graph.KindFunction, Meta: map[string]any{"scope_static": true}},
				{ID: "definition-1", Kind: graph.KindFunction},
				{ID: "definition-2", Kind: graph.KindFunction},
				{ID: "suffix", Kind: graph.KindFunction, Meta: map[string]any{"prototype": true}},
			},
			"m": {{ID: "function", Kind: graph.KindFunction}, method("wrong", "Other"), method("one", "T"), method("two", "T"), method("two", "T"), method("three", "T")},
		}}
		g.AddNode(&graph.Node{ID: "caller", Kind: graph.KindMethod, FilePath: "src.go", Meta: map[string]any{"receiver": "T"}})
		var candidates []*graph.Edge
		for i, name := range []string{"cross", "cross", "m", "m", "absent", "absent", "m"} {
			candidates = append(candidates, fnValueCandidateEdge("caller", name, "src.go", i+2))
		}
		candidates[0].Meta["fn_value_ungated"] = true
		candidates[1].Meta["fn_value_ungated"] = true
		candidates[2].Meta["skip_gate"] = true
		candidates[2].Meta["fn_ref_recv_hint"] = "T"
		candidates[3].Meta["fn_ref_recv_hint"] = "T"
		candidates[4].Meta["skip_gate"] = true
		candidates[5].Meta["skip_gate"] = true
		candidates[6].Meta["fn_ref_recv_hint"] = "<self>"
		var journal string
		if capture {
			journal = r51ResolverStart(t, t.TempDir(), "shadow")
		}
		store := newFrameworkEdgeBatchStore(g)
		require.Equal(t, 6, resolveFnValueCandidatesWindow(store, candidates, nil, newR51FnValueElection(store, graph.R51Window())))
		require.Equal(t, []string{"cross"}, g.pointNames)
		require.Equal(t, [][]string{{"m", "absent"}}, g.batchNames)
		require.Equal(t, []string{"caller"}, g.registrars)
		var events []r51ResolverEvent
		if capture {
			events = r51ResolverFinish(t, journal)
		}
		return r51CallbackRegistrations(t, g, "caller"), events
	}

	off, _ := fixture(false)
	on, events := fixture(true)
	require.Len(t, off, 6)
	require.Equal(t, off, on)
	reads := r51CallbackEvents(events, "name-read")
	require.Len(t, reads, 3)
	require.Equal(t, "FindNodesByNames", reads[0]["method"])
	require.Equal(t, "m", reads[0]["name"])
	require.Equal(t, reads[0]["read"], reads[1]["read"])
	require.Equal(t, "absent", reads[1]["name"])
	require.Equal(t, false, reads[1]["present"])
	require.Equal(t, true, reads[1]["nil_slice"])
	require.Equal(t, "FindNodesByName", reads[2]["method"])
	require.Equal(t, "cross", reads[2]["name"])
	require.NotEqual(t, reads[0]["read"], reads[2]["read"])
	returns := r51CallbackEvents(events, "name-return-row")
	require.Len(t, returns, 12)
	var crossIDs []any
	for i, row := range returns[6:] {
		require.Equal(t, reads[2]["read"], row["read"])
		require.Equal(t, float64(i), row["ordinal"])
		if node := row["node"]; node == nil {
			crossIDs = append(crossIDs, nil)
		} else {
			crossIDs = append(crossIDs, node.(map[string]any)["id"])
		}
	}
	require.Equal(t, []any{nil, "variable", "local", "definition-1", "definition-2", "suffix"}, crossIDs)

	lookups := r51CallbackEvents(events, "name-lookup")
	closed := r51CallbackEvents(events, "name-lookup-closed")
	want := []struct {
		candidate      int
		read           int
		scope          string
		memoHit        bool
		examined, skip int
		stop           string
	}{
		{0, 2, "cross-module-unique", false, 5, 1, "ambiguous-definition"},
		{1, 2, "cross-module-unique", true, 5, 1, "ambiguous-definition"},
		{2, 0, "receiver-unique", true, 4, 2, "ambiguous-receiver-member"},
		{2, 0, "global-unique", true, 2, 4, "ambiguous-definition"},
		{3, 0, "receiver-all", true, 6, 0, "exhausted"},
		{4, 1, "global-unique", true, 0, 0, "exhausted"},
		{5, 1, "global-unique", true, 0, 0, "exhausted"},
		{6, 0, "receiver-all", true, 6, 0, "exhausted"},
	}
	require.Len(t, lookups, len(want))
	require.Len(t, closed, len(want))
	consulted := r51CallbackEvents(events, "name-consulted-row")
	offset := 0
	for i, w := range want {
		require.Equal(t, float64(w.candidate), lookups[i]["candidate_ordinal"])
		require.Equal(t, w.scope, lookups[i]["scope"])
		require.Equal(t, reads[w.read]["read"], lookups[i]["read"])
		require.Equal(t, w.memoHit, lookups[i]["memo_hit"])
		require.Equal(t, lookups[i]["window"], closed[i]["window"])
		require.Equal(t, lookups[i]["candidate_ordinal"], closed[i]["candidate_ordinal"])
		require.Equal(t, w.scope, closed[i]["scope"])
		require.Equal(t, float64(w.examined), closed[i]["examined_count"])
		require.Equal(t, float64(w.skip), closed[i]["skipped_count"])
		require.Equal(t, w.stop, closed[i]["stop"])
		require.GreaterOrEqual(t, len(consulted), offset+w.examined)
		for j, row := range consulted[offset : offset+w.examined] {
			require.Equal(t, float64(w.candidate), row["candidate_ordinal"])
			require.Equal(t, w.scope, row["scope"])
			require.Equal(t, float64(j), row["ordinal"])
		}
		offset += w.examined
	}
	require.Len(t, consulted, offset)
	require.Equal(t, "excluded-linkage", consulted[2]["outcome"])
	require.Equal(t, []any{"one", "two", "three"}, closed[4]["selected"])
	require.Equal(t, []any{"one", "two", "three"}, closed[7]["selected"])
	registrar := r51CallbackEvents(events, "self-receiver")
	require.Len(t, registrar, 1)
	require.Equal(t, float64(6), registrar[0]["candidate_ordinal"])
	require.Equal(t, "caller", registrar[0]["registrar"])
	require.Equal(t, "T", registrar[0]["receiver"])
	require.Equal(t, false, registrar[0]["cached"])
}

func TestR51CallbackElectionPriorReuse(t *testing.T) {
	g := graph.New()
	caller := &graph.Node{ID: "caller", Name: "registrar", FilePath: "src.go", Kind: graph.KindFunction}
	target := &graph.Node{ID: "target", Name: "handle", FilePath: "src.go", Kind: graph.KindFunction}
	g.AddNode(caller)
	g.AddNode(target)
	old := fnValueCandidateEdge(caller.ID, target.Name, caller.FilePath, 1)
	reg := func(to string) *graph.Edge {
		return &graph.Edge{From: caller.ID, To: to, Kind: graph.EdgeReferences, FilePath: caller.FilePath, Line: 1,
			Meta: map[string]any{"via": fnValueRegistrationVia, metaFnValueName: target.Name}}
	}
	prior := NewFnValuePrior()
	prior.AddFile(caller.FilePath, []*graph.Node{caller, target}, map[string][]*graph.Edge{
		caller.ID: {old, reg(target.ID), reg(target.ID), reg(caller.ID)},
	})
	reuse := fnValueCandidateEdge(caller.ID, target.Name, caller.FilePath, 3)
	resolve := fnValueCandidateEdge(caller.ID, target.Name, caller.FilePath, 4)
	resolve.Meta["skip_gate"] = true
	journal := r51ResolverStart(t, t.TempDir(), "shadow")
	require.Equal(t, 2, resolveFnValueCandidatesWindow(g, []*graph.Edge{reuse, resolve}, prior, newR51FnValueElection(g, graph.R51Window())))
	events := r51ResolverFinish(t, journal)
	decisions := r51CallbackEvents(events, "prior-decision")
	require.Len(t, decisions, 2)
	require.Equal(t, "reuse-candidate", decisions[0]["decision"])
	require.Equal(t, float64(3), decisions[0]["returned_count"])
	require.Equal(t, "candidate-inputs-changed", decisions[1]["decision"])
	fileRows := r51CallbackEvents(events, "prior-file-row")
	require.Len(t, fileRows, 2)
	for i, row := range fileRows {
		require.Equal(t, float64(i), row["ordinal"])
		require.Equal(t, true, row["callable"])
	}
	rows := r51CallbackEvents(events, "prior-registration")
	require.Len(t, rows, 3)
	for i, row := range rows {
		require.Equal(t, float64(0), row["candidate_ordinal"])
		require.Equal(t, float64(i), row["ordinal"])
		require.Equal(t, []string{"republished", "duplicate-or-self-target", "duplicate-or-self-target"}[i], row["outcome"])
	}
	close := r51CallbackEvents(events, "prior-closed")
	require.Len(t, close, 1)
	require.Equal(t, float64(3), close[0]["examined_count"])
	require.Equal(t, float64(0), close[0]["skipped_count"])
	offers := r51CallbackEvents(events, "candidate-offer")
	require.Len(t, offers, 1)
	require.Equal(t, float64(1), offers[0]["candidate_ordinal"])
	require.Equal(t, float64(1), offers[0]["offer_ordinal"])
	require.Equal(t, target.ID, offers[0]["target"])
}

func TestR51CallbackElectionRefusal(t *testing.T) {
	for _, scopedCache := range []bool{false, true} {
		name := "revision-changed"
		if scopedCache {
			name = "scoped-registrar-cache"
		}
		t.Run(name, func(t *testing.T) {
			caller := &graph.Node{ID: "caller", Name: "caller", Kind: graph.KindMethod, FilePath: "src.go", Meta: map[string]any{"receiver": "T"}}
			target := &graph.Node{ID: "winner", Name: "handle", Kind: graph.KindMethod, FilePath: "other.go", Meta: map[string]any{"receiver": "T"}}
			backend := &r51CallbackStore{Graph: graph.New(), byName: map[string][]*graph.Node{target.Name: {target}}}
			backend.AddNode(caller)
			backend.AddNode(target)
			var g graph.Store = backend
			candidate := fnValueCandidateEdge(caller.ID, target.Name, caller.FilePath, 3)
			reason := "no quiet mutation revision"
			if scopedCache {
				scope := newFrameworkScopedStore(backend, nil, nil)
				scope.lastNode = caller
				g = scope
				candidate.Meta["fn_ref_recv_hint"] = "<self>"
				reason = "unbound scoped registrar cache"
			} else {
				candidate.Meta["fn_value_ungated"] = true
				backend.onPointRead = func() {
					backend.AddNode(&graph.Node{ID: "unrelated", Name: "unrelated", Kind: graph.KindFunction})
				}
			}
			journal := r51ResolverStart(t, t.TempDir(), "shadow")
			require.Equal(t, 1, resolveFnValueCandidatesWindow(g, []*graph.Edge{candidate}, nil, newR51FnValueElection(g, graph.R51Window())))
			require.ErrorContains(t, graph.R51Finish(), reason)
			data, err := os.ReadFile(journal)
			require.NoError(t, err)
			require.NotContains(t, string(data), `"type":"footer"`)
			require.Equal(t, []string{target.Name}, backend.pointNames)
			require.Empty(t, backend.registrars, "no second read may replace the cached registrar")
			regs := r51CallbackRegistrations(t, backend, caller.ID)
			require.Len(t, regs, 1)
			require.Contains(t, regs[0], `"to":"winner"`)
		})
	}
}
