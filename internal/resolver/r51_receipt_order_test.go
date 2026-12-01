package resolver

import (
	"encoding/json"
	"fmt"
	"iter"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/r51order"
)

// Read and write through the same SQLite store. Observation records the rows
// the real reducer consumes and the moves it sends to the native writer.
type r51ObservedSQLite struct {
	*store_sqlite.Store
	t    *testing.T
	arm  *r51order.Arm
	kind graph.EdgeKind
	from string
}

func (s *r51ObservedSQLite) EdgesByKind(kind graph.EdgeKind) iter.Seq[*graph.Edge] {
	read := s.Store.EdgesByKind(kind)
	if kind != s.kind {
		return read
	}
	return func(yield func(*graph.Edge) bool) {
		for e := range read {
			if e.From == s.from {
				key := r51order.EdgeKey(s.t, e)
				r51order.Record(s.t, s.arm, "native-scan", key, r51order.EdgeRow(s.t, e))
				s.arm.Order = append(s.arm.Order, key)
			}
			if !yield(e) {
				return
			}
		}
	}
}

func (s *r51ObservedSQLite) ReindexEdges(moves []graph.EdgeReindex) {
	for i, move := range moves {
		old := *move.Edge
		old.To = move.OldTo
		r51order.Record(s.t, s.arm, "native-move", r51order.EdgeKey(s.t, &old), map[string]any{
			"ordinal": i + 1, "new_key": r51order.EdgeKey(s.t, move.Edge), "row": r51order.EdgeRow(s.t, move.Edge),
		})
	}
	require.True(s.t, s.Store.ReindexEdgesApplied(moves))
}

func r51OrderedSQLite(t *testing.T, arm *r51order.Arm, scan string, kind graph.EdgeKind, from string, nodes []*graph.Node, edges, deciding []*graph.Edge) *r51ObservedSQLite {
	t.Helper()
	arm.Route = "native-direct-sqlite/" + scan
	arm.Input = r51order.Seed(t, nodes, edges)
	store := r51Store(t, nodes, edges)
	r51SQLTrace(t, arm, store, scan, deciding, nil)
	return &r51ObservedSQLite{Store: store, t: t, arm: arm, kind: kind, from: from}
}

func r51RequireVisit(t *testing.T, arm *r51order.Arm, deciding []*graph.Edge) {
	t.Helper()
	want := make([]string, 0, len(deciding))
	for _, e := range deciding {
		want = append(want, r51order.EdgeKey(t, e))
	}
	require.Equal(t, want, arm.Order)
}

func TestR51OrderEventChannelTie(t *testing.T) {
	for _, order := range []string{"forward", "reverse"} {
		t.Run(order, func(t *testing.T) {
			const first, second = "z.ts", "a.ts"
			const emitter, listener = "a.ts::emit", "a.ts::listen"
			const topic = "event::pubsub::eventemitter::tick"
			nodes := []*graph.Node{
				{ID: emitter, Name: "emit", Kind: graph.KindFunction, FilePath: second, Language: "typescript"},
				{ID: listener, Name: "listen", Kind: graph.KindFunction, FilePath: second, Language: "typescript"},
			}
			emits := []*graph.Edge{
				{From: emitter, To: topic, Kind: graph.EdgeEmits, FilePath: first, Line: 4, Meta: map[string]any{"transport": "eventemitter"}},
				{From: emitter, To: topic, Kind: graph.EdgeEmits, FilePath: second, Line: 4, Meta: map[string]any{"transport": "eventemitter"}},
			}
			if order == "reverse" {
				slices.Reverse(emits)
			}
			edges := append(slices.Clone(emits), &graph.Edge{From: listener, To: topic, Kind: graph.EdgeListensOn, FilePath: second, Line: 8})
			arm := r51order.Arm{}
			g := r51OrderedSQLite(t, &arm, "raw-emits", graph.EdgeEmits, emitter, nodes, edges, emits)
			require.Equal(t, 1, ResolveEventChannelCalls(g))
			r51RequireVisit(t, &arm, emits)
			calls := slices.Collect(g.Store.EdgesByKind(graph.EdgeCalls))
			require.Len(t, calls, 1)
			require.Equal(t, emitter, calls[0].From)
			require.Equal(t, listener, calls[0].To)
			require.Equal(t, emits[0].FilePath, calls[0].FilePath)
			require.Equal(t, 4, calls[0].Line)
			arm.Outcome = []string{r51order.EdgeKey(t, calls[0])}
			r51SaveEdges(t, &arm, g, emitter)
			r51order.Save(t, "event-channel-tie", order, arm)
		})
	}
}

func TestR51OrderReactNativePair(t *testing.T) {
	for _, order := range []string{"forward", "reverse"} {
		t.Run(order, func(t *testing.T) {
			const file, from, target = "App.tsx", "App.tsx::App", "Module.kt::Widget.open"
			nodes := []*graph.Node{
				{ID: from, Name: "App", Kind: graph.KindFunction, FilePath: file, Language: "typescript"},
				{ID: target, Name: "open", Kind: graph.KindMethod, FilePath: "Module.kt", Language: "kotlin",
					Meta: map[string]any{"rn_module": "WidgetModule", "rn_method": "open"}},
			}
			var calls []*graph.Edge
			for _, line := range []int{30, 4} {
				calls = append(calls, &graph.Edge{From: from, To: "unresolved::rn::WidgetModule.open", Kind: graph.EdgeCalls, FilePath: file, Line: line,
					Meta: map[string]any{"via": rnNativeVia, "rn_module": "WidgetModule", "rn_method": "open"}})
			}
			if order == "reverse" {
				slices.Reverse(calls)
			}
			arm := r51order.Arm{}
			g := r51OrderedSQLite(t, &arm, "raw-calls", graph.EdgeCalls, from, nodes, calls, calls)
			var proposals int
			W3NativeFrameworkEvent = func(event, key string, value any) {
				require.Equal(t, from, key)
				switch event {
				case "rn-input":
				case "rn-proposal":
					proposals++
				default:
					t.Fatalf("unexpected React Native event %q", event)
				}
				r51order.Record(t, &arm, event, key, r51order.EdgeRow(t, value.(*graph.Edge)))
			}
			t.Cleanup(func() { W3NativeFrameworkEvent = nil })
			require.Equal(t, 1, ResolveReactNativeBridge(g))
			r51RequireVisit(t, &arm, calls)
			require.Equal(t, 1, proposals)
			for _, edge := range g.GetOutEdges(from) {
				if edge.Meta["via"] == rnBridgeVia {
					require.Equal(t, target, edge.To)
					require.Equal(t, calls[0].Line, edge.Line)
					arm.Outcome = append(arm.Outcome, r51order.EdgeKey(t, edge))
				}
			}
			require.Len(t, arm.Outcome, 1)
			r51SaveEdges(t, &arm, g, from)
			require.Len(t, arm.After, 3)
			r51order.Save(t, "react-native-pair", order, arm)
		})
	}
}

func TestR51OrderStoreFactoryConvergence(t *testing.T) {
	for _, order := range []string{"forward", "reverse"} {
		t.Run(order, func(t *testing.T) {
			const file, from, target = "order.ts", "order.ts::call", "order.ts::reset"
			nodes := []*graph.Node{
				{ID: from, Name: "call", Kind: graph.KindFunction, FilePath: file, Language: "typescript"},
				{ID: target, Name: "reset", Kind: graph.KindFunction, FilePath: file, Language: "typescript",
					Meta: map[string]any{"store_factory": "useStore"}},
			}
			var calls []*graph.Edge
			for _, predecessor := range []string{"unresolved::reset", "unresolved::*.reset"} {
				calls = append(calls, &graph.Edge{From: from, To: predecessor, Kind: graph.EdgeCalls, FilePath: file, Line: 9,
					Meta: map[string]any{"via": storeFactoryVia, "store_binding": "useStore", "store_action": "reset", "fixture": predecessor}})
			}
			if order == "reverse" {
				slices.Reverse(calls)
			}
			arm := r51order.Arm{}
			g := r51OrderedSQLite(t, &arm, "raw-calls", graph.EdgeCalls, from, nodes, calls, calls)
			require.Equal(t, 2, ResolveStoreFactoryCalls(g))
			r51RequireVisit(t, &arm, calls)
			rows := g.GetOutEdges(from)
			require.Len(t, rows, 1)
			require.Equal(t, target, rows[0].To)
			require.Equal(t, calls[0].To, rows[0].Meta["fixture"])
			arm.Outcome = []string{fmt.Sprintf("%s from %s", r51order.EdgeKey(t, rows[0]), rows[0].Meta["fixture"])}
			r51SaveEdges(t, &arm, g, from)
			r51order.Save(t, "store-factory-convergence", order, arm)
		})
	}
}

func TestR51OrderTemporalMoveReceipt(t *testing.T) {
	for _, order := range []string{"forward", "reverse"} {
		t.Run(order, func(t *testing.T) {
			const file, caller, setup = "wf/order.go", "wf/order.go::Run", "wf/order.go::setup"
			const target = file + "::ChargeCard"
			nodes := []*graph.Node{
				{ID: caller, Name: "Run", Kind: graph.KindFunction, Language: "go", FilePath: file},
				{ID: setup, Name: "setup", Kind: graph.KindFunction, Language: "go", FilePath: file},
				{ID: target, Name: "ChargeCard", Kind: graph.KindFunction, Language: "go", FilePath: file},
			}
			aliases := []string{"ZCharge", "ACharge"}
			if order == "reverse" {
				slices.Reverse(aliases)
			}
			var registers, stubs []*graph.Edge
			for _, alias := range aliases {
				line := 6
				if alias == "ACharge" {
					line = 5
				}
				registers = append(registers, &graph.Edge{From: setup, To: "unresolved::RegisterActivity", Kind: graph.EdgeCalls, FilePath: file, Line: line,
					Meta: map[string]any{"via": "temporal.register", "temporal_kind": "activity", "temporal_name": "ChargeCard", "temporal_registered_name": alias}})
				stubs = append(stubs, &graph.Edge{From: caller, To: temporalStubPlaceholder("activity", alias), Kind: graph.EdgeCalls, FilePath: file, Line: 10,
					Meta: map[string]any{"via": "temporal.stub", "temporal_kind": "activity", "temporal_name": alias}})
			}
			edges := append(registers, stubs...)
			arm := r51order.Arm{}
			g := r51OrderedSQLite(t, &arm, "raw-calls", "", caller, nodes, edges, edges)
			require.Equal(t, 2, ResolveTemporalCalls(g))
			for _, wire := range arm.Trace {
				var row [3]json.RawMessage
				require.NoError(t, json.Unmarshal(wire, &row))
				if string(row[0]) == `"native-move"` {
					var key string
					require.NoError(t, json.Unmarshal(row[1], &key))
					arm.Order = append(arm.Order, key)
				}
			}
			r51RequireVisit(t, &arm, stubs)
			rows := g.GetOutEdges(caller)
			require.Len(t, rows, 1)
			require.Equal(t, target, rows[0].To)
			require.Equal(t, aliases[0], rows[0].Meta["temporal_name"])
			provider := g.GetNode(target)
			require.NotNil(t, provider)
			require.Equal(t, aliases[1], provider.Meta["temporal_name"])
			arm.Outcome = []string{fmt.Sprintf("%s from %s", r51order.EdgeKey(t, rows[0]), rows[0].Meta["temporal_name"])}
			r51SaveEdges(t, &arm, g, caller)
			arm.After = append(arm.After, r51order.JSON(t, provider))
			r51order.Save(t, "temporal-move-receipt", order, arm)
		})
	}
}
