package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func fallbackStoreDecision(tier rebuildfallbackaudit.Tier, branch string, edge *graph.Edge, target string) rebuildfallbackaudit.Decision {
	before := rebuildfallbackaudit.EdgeSite{From: edge.From, Kind: string(edge.Kind), To: edge.To, FilePath: edge.FilePath, Line: edge.Line}
	after := before
	after.To = target
	return rebuildfallbackaudit.Decision{Tier: tier, Branch: branch, Before: before, After: after}
}

// Each run opens fresh stores. Compare all saved nodes and edges and the stage
// return value (not only the selected target). The event identities are asserted
// separately against fixture inputs and the expected target.
func fallbackStorePair(t *testing.T, tier rebuildfallbackaudit.Tier, want []rebuildfallbackaudit.Decision, run func() any) {
	t.Helper()
	require.False(t, rebuildfallbackaudit.Enabled())
	off := run()
	var got []rebuildfallbackaudit.Decision
	observer := rebuildfallbackaudit.Start(func(d rebuildfallbackaudit.Decision) { got = append(got, d) })
	defer observer.Stop()
	on := run()
	report := observer.Stop()
	require.Equal(t, off, on)
	require.False(t, report.Invalid[tier])
	require.EqualValues(t, len(want), report.Counts[tier])
	require.ElementsMatch(t, want, got)
}

func TestRebuildFallbackAuditDjango(t *testing.T) {
	for _, tc := range []struct {
		name, otherHint, branch string
		otherMethod             bool
	}{
		{"method", "", "django.method", true},
		{"class_equal", "Custom", "django.class_equal", false},
		{"class_conflict", "Alternate", "django.class_conflict", false},
		{"both", "Alternate", "django.class_conflict+method", true},
		{"singleton", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const file = "query.py"
			caller := rebuildEventNode(file, "call", "python", "")
			caller.Meta = map[string]any{"receiver": "QuerySet"}
			class := func(path, hint string) *graph.Node {
				n := rebuildEventNode(path, "QuerySet", "python", "")
				n.Kind = graph.KindType
				n.Meta = map[string]any{"django_iterable_class": hint}
				return n
			}
			method := func(path string) *graph.Node {
				n := rebuildEventNode(path, "__iter__", "python", "")
				n.Kind = graph.KindMethod
				n.Meta = map[string]any{"receiver": "Custom"}
				return n
			}
			winner := method("a.py")
			call := &graph.Edge{From: caller.ID, To: "unresolved::_iterable_class", Kind: graph.EdgeCalls, FilePath: file, Line: 7}
			ref := &graph.Edge{From: caller.ID, To: "unresolved::_iterable_class", Kind: graph.EdgeReferences, FilePath: file, Line: 8}
			unrelated := &graph.Edge{From: caller.ID, To: "unresolved::other", Kind: graph.EdgeCalls, FilePath: file, Line: 9}
			facts := []store_pebble.ParseFacts{
				rebuildEventFacts(file, "python", []*graph.Node{caller}, call, ref, unrelated),
				rebuildEventFacts("a.py", "python", []*graph.Node{winner, class("a.py", "Custom")}),
				rebuildEventFacts("z.py", "python", []*graph.Node{class("z.py", tc.otherHint)}),
			}
			if tc.otherMethod {
				facts = append(facts, rebuildEventFacts("b.py", "python", []*graph.Node{method("b.py")}))
			}
			var want []rebuildfallbackaudit.Decision
			if tc.branch != "" {
				for _, e := range []*graph.Edge{call, ref} {
					want = append(want, fallbackStoreDecision(rebuildfallbackaudit.V8, tc.branch, e, winner.ID))
				}
			}
			fallbackStorePair(t, rebuildfallbackaudit.V8, want, func() any {
				b := openRebuildGRPCBuild(t, facts...)
				count, err := RunRebuildDjangoDescriptor(t.Context(), b, rebuildGRPCReceipts(facts...), FrameworkSynthesizerSelection{})
				require.NoError(t, err)
				require.EqualValues(t, 2, count)
				rows := rebuildEventSavedRows(t, b)
				require.Len(t, rows.edges, 3)
				for _, e := range rows.edges {
					if e.Line == 9 {
						require.Equal(t, unrelated.To, e.To)
					} else {
						require.Equal(t, winner.ID, e.To)
					}
				}
				return struct {
					Rows  rebuildEventRows
					Count uint64
				}{rows, count}
			})
		})
	}
}

func TestRebuildFallbackAuditGRPC(t *testing.T) {
	for _, tc := range []struct {
		name, secondDir  string
		losing, inferred bool
	}{
		{"nearby_tie", "pkg/", false, false},
		{"nearby_singleton", "other/", false, false},
		{"losing_tied_registration", "pkg/", true, false},
		{"interface_fallback", "pkg/", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const file = "pkg/rpc.go"
			node := func(path, name, repo string, kind graph.NodeKind) *graph.Node {
				n := rebuildEventNode(path, name, "go", "")
				n.Kind, n.RepoPrefix = kind, repo
				return n
			}
			caller := node(file, "Call", "near", graph.KindFunction)
			if tc.losing {
				caller.RepoPrefix = "far"
			}
			owner := node("pkg/a.go", "server", "near", graph.KindType)
			handler := node("pkg/a.go", "Hello", "near", graph.KindMethod)
			second := node(tc.secondDir+"z.go", "server", "near", graph.KindType)
			register := func(source *graph.Node, impl string, line int) *graph.Edge {
				return &graph.Edge{From: source.ID, To: "unresolved::RegisterGreeterServer", Kind: graph.EdgeCalls, FilePath: source.FilePath, Line: line,
					Meta: map[string]any{"grpc_register_service": "Greeter", "grpc_register_impl": impl}}
			}
			stub := func(target string, line int) *graph.Edge {
				return &graph.Edge{From: caller.ID, To: target, Kind: graph.EdgeCalls, FilePath: file, Line: line,
					Meta: map[string]any{"via": "grpc.stub", "grpc_service": "Greeter", "grpc_method": "Hello"}}
			}
			member := func(method, typ *graph.Node) *graph.Edge {
				return &graph.Edge{From: method.ID, To: typ.ID, Kind: graph.EdgeMemberOf, FilePath: method.FilePath, Line: 1}
			}
			var registration []*graph.Edge
			ownerNodes := []*graph.Node{owner, handler}
			ownerEdges := []*graph.Edge{member(handler, owner)}
			if tc.inferred {
				// A tied registration has no method. The interface fallback
				// supplies the actual winner from a different owner.
				iface := node(owner.FilePath, "GreeterServer", "near", graph.KindInterface)
				implementor := node(owner.FilePath, "implementation", "near", graph.KindType)
				ownerNodes = append(ownerNodes, iface, implementor)
				ownerEdges = []*graph.Edge{member(handler, implementor), {From: implementor.ID, To: iface.ID, Kind: graph.EdgeImplements, FilePath: owner.FilePath, Line: 2}}
			}
			registration = append(registration, register(caller, "server", 4))
			winner := handler
			var extra []store_pebble.ParseFacts
			if tc.losing {
				// A tied contribution exists, but the caller-local bucket chooses
				// the untied far registration, not the near handler.
				far := node("far/f.go", "otherServer", "far", graph.KindType)
				winner = node(far.FilePath, "Hello", "far", graph.KindMethod)
				registrar := node(far.FilePath, "Register", "far", graph.KindFunction)
				extra = append(extra, rebuildEventFacts(far.FilePath, "go", []*graph.Node{far, winner, registrar}, member(winner, far), register(registrar, far.Name, 5)))
			}
			first, repeat, stationary := stub("unresolved::first", 1), stub("unresolved::second", 2), stub(winner.ID, 3)
			facts := []store_pebble.ParseFacts{
				rebuildEventFacts(file, "go", []*graph.Node{caller}, append([]*graph.Edge{first, repeat, stationary}, registration...)...),
				rebuildEventFacts(owner.FilePath, "go", ownerNodes, ownerEdges...),
				rebuildEventFacts(second.FilePath, "go", []*graph.Node{second}),
			}
			facts = append(facts, extra...)
			var want []rebuildfallbackaudit.Decision
			if tc.name == "nearby_tie" {
				for _, e := range []*graph.Edge{first, repeat} {
					want = append(want, fallbackStoreDecision(rebuildfallbackaudit.V8, "grpc.registered_nearby_type", e, winner.ID))
				}
			}
			fallbackStorePair(t, rebuildfallbackaudit.V8, want, func() any {
				b := openRebuildGRPCBuild(t, facts...)
				stats, err := RunRebuildGRPC(t.Context(), b, rebuildGRPCReceipts(facts...), AllFrameworkSynthesizers())
				require.NoError(t, err)
				require.EqualValues(t, 3, stats.Stubs)
				require.EqualValues(t, 3, stats.Resolved)
				require.EqualValues(t, 2, stats.Moves)
				rows := rebuildEventSavedRows(t, b)
				var resolved int
				for _, e := range rows.edges {
					if e.From == caller.ID && e.Kind == graph.EdgeCalls && e.Line <= 3 {
						require.Equal(t, winner.ID, e.To)
						resolved++
					}
				}
				require.Equal(t, 3, resolved)
				return struct {
					Rows  rebuildEventRows
					Stats store_pebble.RebuildGRPCStats
				}{rows, stats}
			})
		})
	}
}

func TestRebuildFallbackAuditBareScope(t *testing.T) {
	for _, file := range []string{"pkg/name#tag.go", "pkg/name.go"} {
		t.Run(file, func(t *testing.T) {
			owner := file + "::F"
			local, param := owner+"#local:x@+2", owner+"#param:x"
			// These bindings have the same true owner as the source. V10 does
			// not require a wrong-owner result, only actual path truncation.
			nodes := []*graph.Node{
				{ID: owner, Kind: graph.KindFunction, Name: "F", FilePath: file},
				{ID: local, Kind: graph.KindLocal, Name: "x", FilePath: file, StartLine: 5},
				{ID: param, Kind: graph.KindParam, Name: "x", FilePath: file},
				{ID: owner + "#local:x@+8", Kind: graph.KindLocal, Name: "x", FilePath: file, StartLine: 11},
				{ID: owner + "#local:x@+8:other", Kind: graph.KindLocal, Name: "x", FilePath: file, StartLine: 11},
			}
			rows := []struct {
				kind                graph.EdgeKind
				line                int
				old, target, branch string
			}{
				{graph.EdgeReads, 2, "unresolved::x", param, "bare_scope.parameter"},
				{graph.EdgeReferences, 7, "unresolved::x", local, "bare_scope.latest_local"},
				{graph.EdgeArgOf, 11, "unresolved::x", param, "bare_scope.tied_local_parameter"},
				{graph.EdgeValueFlow, 12, "unresolved::x", param, "bare_scope.tied_local_parameter"},
				{graph.EdgeReads, 13, "unresolved::missing", "unresolved::missing", ""},
				{graph.EdgeCalls, 13, "unresolved::x", "unresolved::x", ""},
				{graph.EdgeReads, 14, "unresolved::obj.x", "unresolved::obj.x", ""},
			}
			var edges, expected []*graph.Edge
			var want []rebuildfallbackaudit.Decision
			for _, row := range rows {
				e := &graph.Edge{From: local, Kind: row.kind, To: row.old, FilePath: file, Line: row.line,
					Meta: map[string]any{"source": row.old}, Confidence: 0.6}
				edges = append(edges, e)
				after := *e
				after.To = row.target
				expected = append(expected, &after)
				if file == "pkg/name#tag.go" && row.branch != "" {
					want = append(want, fallbackStoreDecision(rebuildfallbackaudit.V10, row.branch, e, row.target))
				}
			}
			fallbackStorePair(t, rebuildfallbackaudit.V10, want, func() any {
				b := openRebuildBareScopeFixture(t)
				b.AddBatch(nodes, edges)
				count, err := b.RebuildBareNameScope(t.Context())
				require.NoError(t, err)
				require.Equal(t, 4, count)
				saved := rebuildEventSavedRows(t, b)
				require.ElementsMatch(t, expected, saved.edges)
				return struct {
					Rows  rebuildEventRows
					Count int
				}{saved, count}
			})
		})
	}
}

func TestRebuildFallbackAuditBareScopeIndependentPathProofs(t *testing.T) {
	const ordinaryFile = "pkg/owner.go"
	const ordinaryOwner = ordinaryFile + "::F"
	// These are legal stored paths. Put the first hash exactly after the
	// ordinary owner so the two spellings collide at the Product lookup key.
	const hashFile = ordinaryOwner + "#tag.go"
	const hashOwner = hashFile + "::G"
	plainSource := &graph.Node{ID: ordinaryOwner, Name: "F", Kind: graph.KindFunction, FilePath: ordinaryFile}
	hashSource := &graph.Node{ID: hashOwner, Name: "G", Kind: graph.KindFunction, FilePath: hashFile}
	plainBinding := &graph.Node{ID: ordinaryOwner + "#param:x", Name: "x", Kind: graph.KindParam, FilePath: ordinaryFile}
	hashBinding := &graph.Node{ID: hashOwner + "#param:x", Name: "x", Kind: graph.KindParam, FilePath: hashFile}
	for _, tc := range []struct {
		name            string
		source, binding *graph.Node
		from, edgeFile  string
	}{
		{"source_node_only", hashSource, plainBinding, hashOwner, ordinaryFile},
		{"chosen_binding_only", plainSource, hashBinding, ordinaryOwner, ordinaryFile},
		{"edge_file_only", nil, plainBinding, hashOwner, hashFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := []*graph.Node{tc.binding}
			if tc.source != nil {
				nodes = append(nodes, tc.source)
			}
			edge := &graph.Edge{From: tc.from, To: "unresolved::x", Kind: graph.EdgeReads, FilePath: tc.edgeFile, Line: 3}
			after := *edge
			after.To = tc.binding.ID
			want := []rebuildfallbackaudit.Decision{
				fallbackStoreDecision(rebuildfallbackaudit.V10, "bare_scope.parameter", edge, after.To),
			}
			fallbackStorePair(t, rebuildfallbackaudit.V10, want, func() any {
				b := openRebuildBareScopeFixture(t)
				b.AddBatch(nodes, []*graph.Edge{edge})
				count, err := b.RebuildBareNameScope(t.Context())
				require.NoError(t, err)
				require.Equal(t, 1, count)
				saved := rebuildEventSavedRows(t, b)
				require.Equal(t, []*graph.Edge{&after}, saved.edges)
				return saved
			})
		})
	}
}
