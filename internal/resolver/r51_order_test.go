package resolver

import (
	"encoding/json"
	"fmt"
	"iter"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/r51order"
)

func r51Store(t *testing.T, nodes []*graph.Node, edges []*graph.Edge) *store_sqlite.Store {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "fixture.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.AddBatchCheckedContext(t.Context(), nodes, nil))
	for _, edge := range edges {
		require.NoError(t, store.AddBatchCheckedContext(t.Context(), nil, []*graph.Edge{edge}))
	}
	return store
}

func r51SQLTrace(t *testing.T, arm *r51order.Arm, store *store_sqlite.Store, scan string, feed []*graph.Edge, ids []string) {
	t.Helper()
	access, err := store.R51OrderAccess(t.Context(), scan, feed, ids)
	require.NoError(t, err)
	r51order.Record(t, arm, "sqlite-access", scan, access)
}

func r51SaveEdges(t *testing.T, arm *r51order.Arm, g graph.Store, from string) {
	t.Helper()
	for _, e := range g.GetOutEdges(from) {
		arm.After = append(arm.After, r51order.EdgeRow(t, e))
	}
}

func r51NodeIDs(nodes []*graph.Node) []string {
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		ids = append(ids, n.ID)
	}
	return ids
}

func r51Observe(t *testing.T, arm *r51order.Arm, class string, inspect func(string, any, any)) {
	t.Helper()
	graph.W3NativeOrder = func(observedClass, event string, key, value any) {
		require.Equal(t, class, observedClass)
		r51order.Record(t, arm, event, key, value)
		inspect(event, key, value)
	}
	t.Cleanup(func() { graph.W3NativeOrder = nil })
}

func TestR51OrderFnPointerCopyCap(t *testing.T) {
	for _, scan := range []string{"raw-references", "census-references"} {
		t.Run(scan, func(t *testing.T) {
			for _, order := range []string{"forward", "reverse"} {
				t.Run(order, func(t *testing.T) { r51FnPointer(t, scan, order) })
			}
		})
	}
}

func r51FnPointer(t *testing.T, scan, order string) {
	t.Helper()
	const file, caller, handler, stub = "chain.c", "chain.c::run", "chain.c::handler", "unresolved::*.fn"
	nodes := []*graph.Node{
		{ID: caller, Name: "run", Kind: graph.KindFunction, FilePath: file, Language: "c"},
		{ID: handler, Name: "handler", Kind: graph.KindFunction, FilePath: file, Language: "c"},
	}
	reg := &graph.Edge{From: caller, To: handler, Kind: graph.EdgeReferences, FilePath: file, Line: 1,
		Meta: map[string]any{"via": fnPtrRegVia, "fnptr_struct": "s0", "fnptr_field": "fn", "fnptr_fn": "handler"}}
	var copies []*graph.Edge
	for i := 1; i <= 9; i++ {
		copies = append(copies, &graph.Edge{From: caller, To: stub, Kind: graph.EdgeReferences, FilePath: file, Line: i + 1,
			Meta: map[string]any{"via": fnPtrRegVia, "fnptr_struct": fmt.Sprint("s", i), "fnptr_field": "fn", "fnptr_copy_struct": fmt.Sprint("s", i-1), "fnptr_copy_field": "fn"}})
	}
	wantTail, wantCount, wantSweeps := handler, 2, 2
	if order == "reverse" {
		slices.Reverse(copies)
		wantTail, wantCount, wantSweeps = stub, 1, 8
	}
	edges := append([]*graph.Edge{reg}, copies...)
	for _, i := range []int{8, 9} {
		edges = append(edges, &graph.Edge{From: caller, To: stub, Kind: graph.EdgeCalls, FilePath: file, Line: 20 + i,
			Meta: map[string]any{"via": fnPtrDispatchVia, "fnptr_struct": fmt.Sprint("s", i), "fnptr_field": "fn"}})
	}
	arm := r51order.Arm{Route: "native-direct-sqlite/" + scan, Input: r51order.Seed(t, nodes, edges)}
	store := r51Store(t, nodes, edges)
	r51SQLTrace(t, &arm, store, scan, copies, nil)
	wantOrder := make([]string, 0, len(copies))
	for _, e := range copies {
		wantOrder = append(wantOrder, r51order.EdgeKey(t, e))
	}
	var sweeps, dispatches, scans, seeds int
	r51Observe(t, &arm, "#30", func(event string, key, value any) {
		switch event {
		case "registration-scan":
			scans++
			require.Equal(t, scan == "census-references", value.(map[string]any)["framework_census"])
		case "seed-lookup":
			seeds++
		case "copy":
			var observed graph.Edge
			require.NoError(t, json.Unmarshal(r51order.JSON(t, value.(map[string]any)["row"]), &observed))
			ordinal := key.(int)
			require.Len(t, arm.Order, ordinal-1)
			require.Equal(t, wantOrder[ordinal-1], r51order.EdgeKey(t, &observed))
			arm.Order = append(arm.Order, r51order.EdgeKey(t, &observed))
		case "sweep":
			sweeps++
		case "dispatch":
			dispatches++
		default:
			t.Fatalf("unexpected #30 event %q", event)
		}
	})
	if scan == "raw-references" {
		require.Equal(t, wantCount, ResolveFnPointerDispatch(store))
	} else {
		selection, err := NewFrameworkSynthesizerSelection([]string{SynthFnPointerDispatch})
		require.NoError(t, err)
		result := RunFrameworkSynthesizersWithSelection(store, selection)
		require.NoError(t, result.Err)
		require.Equal(t, wantCount, result.Total)
	}
	require.Equal(t, wantOrder, arm.Order)
	require.Equal(t, wantSweeps, sweeps)
	require.Equal(t, 2, dispatches)
	require.Equal(t, 1, scans)
	require.Equal(t, 1, seeds)
	seen := map[int]string{}
	for e := range store.EdgesByKind(graph.EdgeCalls) {
		require.Equal(t, caller, e.From)
		require.NotContains(t, seen, e.Line)
		seen[e.Line] = e.To
		if e.Line == 29 {
			arm.Outcome = append(arm.Outcome, r51order.EdgeKey(t, e))
		}
	}
	require.Equal(t, map[int]string{28: handler, 29: wantTail}, seen)
	r51SaveEdges(t, &arm, store, caller)
	r51order.Save(t, "fn-pointer-"+scan, order, arm)
}

func TestR51OrderDjangoDescriptor(t *testing.T) {
	t.Setenv("GORTEX_GRAPH_SHARDS", "1") // Both name buckets use actual single-shard insertion order.
	for _, order := range []string{"forward", "reverse"} {
		t.Run(order, func(t *testing.T) {
			const file, caller = "model.py", "model.py::QuerySet.iterator"
			const first, second = "a.py::QuerySet", "b.py::QuerySet"
			const a, b = "a.py::A.__iter__", "b.py::B.__iter__"
			const placeholder = "unresolved::*._iterable_class"
			hints := []*graph.Node{
				{ID: first, Name: "QuerySet", Kind: graph.KindType, FilePath: "a.py", Language: "python", Meta: map[string]any{"django_iterable_class": "A"}},
				{ID: second, Name: "QuerySet", Kind: graph.KindType, FilePath: "b.py", Language: "python", Meta: map[string]any{"django_iterable_class": "B"}},
			}
			want, wantHint := a, first
			if order == "reverse" {
				slices.Reverse(hints)
				want, wantHint = b, second
			}
			nodes := append(hints,
				&graph.Node{ID: caller, Name: "iterator", Kind: graph.KindMethod, FilePath: file, Language: "python", Meta: map[string]any{"receiver": "QuerySet"}},
				&graph.Node{ID: a, Name: "__iter__", Kind: graph.KindMethod, FilePath: "a.py", Language: "python", Meta: map[string]any{"receiver": "A"}},
				&graph.Node{ID: b, Name: "__iter__", Kind: graph.KindMethod, FilePath: "b.py", Language: "python", Meta: map[string]any{"receiver": "B"}},
			)
			edge := &graph.Edge{From: caller, To: placeholder, Kind: graph.EdgeCalls, FilePath: file, Line: 12}
			edges := []*graph.Edge{edge}
			arm := r51order.Arm{Route: "native-shadow-graph/one-shard", Input: r51order.Seed(t, nodes, edges)}
			g := graph.New()
			g.AddBatch(nodes, edges)
			var lookups, selections int
			r51Observe(t, &arm, "#96", func(event string, key, value any) {
				v := value.(map[string]any)
				switch event {
				case "name-lookup":
					lookups++
					arm.Order = r51NodeIDs(v["candidates"].(map[string][]*graph.Node)["QuerySet"])
					require.Equal(t, []string{a, b}, r51NodeIDs(v["candidates"].(map[string][]*graph.Node)["__iter__"]))
				case "claim":
					selections++
					require.Equal(t, wantHint, v["hint"].(*graph.Node).ID)
					require.Equal(t, want, v["target"].(*graph.Node).ID)
				default:
					t.Fatalf("unexpected #96 event %q", event)
				}
			})
			require.True(t, (DjangoDescriptorResolver{}).Resolve(g, edge))
			require.Equal(t, r51NodeIDs(hints), arm.Order)
			require.Equal(t, 1, lookups)
			require.Equal(t, 1, selections)
			after := g.GetOutEdges(caller)
			require.Len(t, after, 1)
			require.Equal(t, want, after[0].To)
			require.Equal(t, SynthDjangoDescriptor, after[0].Meta[MetaSynthesizedBy])
			arm.Outcome = []string{r51order.EdgeKey(t, after[0])}
			r51SaveEdges(t, &arm, g, caller)
			r51order.Save(t, "django-hint", order, arm)
		})
	}
}

func TestR51OrderCallbackSameFile(t *testing.T) {
	t.Setenv("GORTEX_GRAPH_SHARDS", "1")
	for _, order := range []string{"forward", "reverse"} {
		t.Run(order, func(t *testing.T) {
			const file, caller, name = "bind.ts", "bind.ts::register", "callback"
			candidates := []*graph.Node{
				{ID: file + "::a.callback", Name: name, Kind: graph.KindFunction, FilePath: file, Language: "typescript", StartLine: 3},
				{ID: file + "::z.callback", Name: name, Kind: graph.KindFunction, FilePath: file, Language: "typescript", StartLine: 7},
			}
			if order == "reverse" {
				slices.Reverse(candidates)
			}
			nodes := append(candidates, &graph.Node{ID: caller, Name: "register", Kind: graph.KindFunction, FilePath: file, Language: "typescript"})
			edge := &graph.Edge{From: caller, To: graph.FnValuePlaceholderMarker + name, Kind: graph.EdgeReferences, FilePath: file, Line: 11,
				Meta: map[string]any{"via": fnValueCandidateVia, metaFnValueName: name}}
			edges := []*graph.Edge{edge}
			arm := r51order.Arm{Route: "native-shadow-graph/one-shard", Input: r51order.Seed(t, nodes, edges)}
			want := candidates[0].ID
			g := graph.New()
			g.AddBatch(nodes, edges)
			var lookups, registrations int
			r51Observe(t, &arm, "#47", func(event string, key, value any) {
				v := value.(map[string]any)
				switch event {
				case "same-file-lookup":
					lookups++
					arm.Order = r51NodeIDs(v["candidates"].([]*graph.Node))
					require.Equal(t, want, v["selected"])
				case "registration":
					registrations++
				default:
					t.Fatalf("unexpected #47 event %q", event)
				}
			})
			require.Equal(t, 1, ResolveFnValueCallbacks(g))
			require.Equal(t, r51NodeIDs(candidates), arm.Order)
			require.Equal(t, 1, lookups)
			require.Equal(t, 1, registrations)
			var actual []*graph.Edge
			for _, e := range g.GetOutEdges(caller) {
				if e.Meta["via"] == fnValueRegistrationVia {
					actual = append(actual, e)
				}
			}
			require.Len(t, actual, 1)
			require.Equal(t, want, actual[0].To)
			arm.Outcome = []string{r51order.EdgeKey(t, actual[0])}
			r51SaveEdges(t, &arm, g, caller)
			require.Len(t, arm.After, 2)
			r51order.Save(t, "callback-file", order, arm)
		})
	}
}

func TestR51OrderSetStateMembership(t *testing.T) {
	for _, order := range []string{"forward", "reverse"} {
		t.Run(order, func(t *testing.T) {
			const file, caller = "Widget.tsx", "Widget.tsx::refresh"
			const a, z = "Widget.tsx::A", "Widget.tsx::Z"
			const ar, zr = "Widget.tsx::A.render", "Widget.tsx::Z.render"
			nodes := []*graph.Node{
				{ID: a, Name: "A", Kind: graph.KindType, FilePath: file, Language: "typescript"},
				{ID: z, Name: "Z", Kind: graph.KindType, FilePath: file, Language: "typescript"},
				{ID: ar, Name: "render", Kind: graph.KindMethod, FilePath: file, Language: "typescript", StartLine: 3},
				{ID: zr, Name: "render", Kind: graph.KindMethod, FilePath: file, Language: "typescript", StartLine: 8},
				{ID: caller, Name: "refresh", Kind: graph.KindMethod, FilePath: file, Language: "typescript", StartLine: 12},
			}
			member := func(from, to string, line int) *graph.Edge {
				return &graph.Edge{From: from, To: to, Kind: graph.EdgeMemberOf, FilePath: file, Line: line}
			}
			memberships := []*graph.Edge{member(caller, a, 12), member(caller, z, 12)}
			want, owner := ar, a
			if order == "reverse" {
				slices.Reverse(memberships)
				want, owner = zr, z
			}
			edges := append([]*graph.Edge{member(ar, a, 3), member(zr, z, 8),
				{From: caller, To: "unresolved::*.setState", Kind: graph.EdgeCalls, FilePath: file, Line: 13}}, memberships...)
			arm := r51order.Arm{Route: "native-direct-sqlite/setstate-adjacency", Input: r51order.Seed(t, nodes, edges)}
			store := r51Store(t, nodes, edges)
			// Match the reducer's single batch of sorted candidate method IDs.
			r51SQLTrace(t, &arm, store, "setstate-adjacency", memberships, []string{ar, zr, caller})
			var seen int
			W3NativeFrameworkEvent = func(event, id string, value any) {
				require.Equal(t, "setstate-membership-order", event)
				require.Equal(t, caller, id)
				seen++
				for _, e := range value.([]*graph.Edge) {
					arm.Order = append(arm.Order, r51order.EdgeKey(t, e))
					r51order.Record(t, &arm, event, id, r51order.EdgeRow(t, e))
				}
			}
			t.Cleanup(func() { W3NativeFrameworkEvent = nil })
			require.Equal(t, 1, ResolveReactSetStateCalls(store))
			require.Equal(t, 1, seen)
			require.Equal(t, []string{r51order.EdgeKey(t, memberships[0]), r51order.EdgeKey(t, memberships[1])}, arm.Order)
			var bound []*graph.Edge
			for _, e := range store.GetOutEdges(caller) {
				if e.Meta["via"] == reactSetStateVia {
					bound = append(bound, e)
				}
			}
			require.Len(t, bound, 1)
			require.Equal(t, want, bound[0].To)
			require.Equal(t, owner, bound[0].Meta["component_class"])
			arm.Outcome = []string{r51order.EdgeKey(t, bound[0])}
			r51SaveEdges(t, &arm, store, caller)
			require.Len(t, arm.After, 4)
			r51order.Save(t, "setstate-membership", order, arm)
		})
	}
}

func TestR51OrderTemporalCollapseCap(t *testing.T) {
	for _, order := range []string{"forward", "reverse"} {
		t.Run(order, func(t *testing.T) {
			const file, repo, caller = "workflow.go", "svc", "workflow.go::Workflow"
			const handler, start = "workflow.go::ChargeActivity", "ALIAS_09"
			b := newTemporalTestGraph()
			nodes := []*graph.Node{
				b.addGoFunc(caller, "Workflow", file, repo),
				b.addGoFunc(handler, "ChargeActivity", file, repo),
				b.addGoFunc("workflow.go::setup", "setup", file, repo),
				b.addGoFunc("workflow.go::LiteralControl", "LiteralControl", file, repo),
			}
			stub := b.addStubCall(caller, "activity", start, file)
			// Use a second real dispatch to put the literal in the initial name set.
			// Otherwise the discovery cap hides it before either collapse runs.
			control := b.addStubCall("workflow.go::LiteralControl", "activity", "ALIAS_00", file)
			registered := b.addGoRegister("workflow.go::setup", "activity", "ChargeActivity", file)
			var names []string
			for i := range 10 {
				name := fmt.Sprintf("ALIAS_%02d", i)
				n := &graph.Node{ID: file + "::" + name, Name: name, Kind: graph.KindConstant, FilePath: file, RepoPrefix: repo, Language: "go"}
				if i > 0 {
					n.Meta = map[string]any{"const_ref": names[i-1]}
				}
				names = append(names, name)
				b.g.AddNode(n)
				nodes = append(nodes, n)
			}
			literal := []graph.ConstantValueRow{{NodeID: file + "::ALIAS_00", FilePath: file, Value: "ChargeActivity"}}
			require.NoError(t, b.g.(graph.ConstantValueWriter).BulkSetConstantValues(repo, literal))
			arm := r51order.Arm{Route: "native-shadow-graph/temporal-alias-map", Input: r51order.Seed(t, nodes, []*graph.Edge{stub, registered, control})}
			arm.Input = append(arm.Input, r51order.JSON(t, literal[0]))
			wantOrder := slices.Clone(names[1:])
			wantTarget, wantSweeps := handler, 2
			if order == "reverse" {
				slices.Reverse(wantOrder)
				wantTarget, wantSweeps = stub.To, 8
			}
			w3R51TemporalCollapse = func(aliases map[string]string) iter.Seq2[string, string] {
				require.Len(t, aliases, len(wantOrder))
				for i, name := range names[1:] {
					require.Equal(t, names[i], aliases[name])
				}
				return func(yield func(string, string) bool) {
					for _, name := range wantOrder {
						if !yield(name, aliases[name]) {
							return
						}
					}
				}
			}
			visits := map[int][]string{}
			W3NativeFrameworkEvent = func(event, key string, value any) {
				switch event {
				case "temporal-alias-before-collapse", "temporal-alias-after-collapse":
				case "temporal-alias-collapse-visit":
					i := value.(map[string]any)["sweep"].(int)
					visits[i] = append(visits[i], key)
				default:
					t.Fatalf("unexpected Temporal event %q", event)
				}
				r51order.Record(t, &arm, event, key, value)
			}
			t.Cleanup(func() { w3R51TemporalCollapse, W3NativeFrameworkEvent = nil, nil })
			wantCount := 1
			if order == "forward" {
				wantCount = 2
			}
			require.Equal(t, wantCount, ResolveTemporalCalls(b.g))
			require.Len(t, visits, wantSweeps)
			for i := 1; i <= wantSweeps; i++ {
				require.Equal(t, wantOrder, visits[i])
			}
			arm.Order = visits[1]
			out := b.g.GetOutEdges(caller)
			require.Len(t, out, 1)
			require.Equal(t, wantTarget, out[0].To)
			require.Equal(t, handler, control.To)
			arm.Outcome = []string{r51order.EdgeKey(t, out[0])}
			r51SaveEdges(t, &arm, b.g, caller)
			r51order.Save(t, "temporal-collapse-cap", order, arm)
		})
	}
}
