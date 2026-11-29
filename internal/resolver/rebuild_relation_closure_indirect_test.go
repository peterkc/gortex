package resolver

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildRelationClosureObserverChannel(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		rawFieldKind                              graph.EdgeKind
		unresolved, fieldPending, callbackPending bool
		resolvedRegistrarField                    bool
	}{
		{name: "conditional resolved raw registration", rawFieldKind: graph.EdgeAccessesField},
		{name: "stock shaped unresolved registrar", rawFieldKind: graph.EdgeReads, unresolved: true},
		{name: "stock shaped field settles later", rawFieldKind: graph.EdgeReads, unresolved: true, fieldPending: true},
		{name: "stock shaped registration and callback", rawFieldKind: graph.EdgeReads, unresolved: true, fieldPending: true, callbackPending: true},
		{name: "resolved registrar field and pending dispatcher field", rawFieldKind: graph.EdgeReads, unresolved: true, fieldPending: true, callbackPending: true, resolvedRegistrarField: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := rebuildEventNode("reg.ts", "subscribe", "typescript", "registrar")
			disp := rebuildEventNode("dispatch.ts", "notify", "typescript", "sink")
			cb := rebuildEventNode("callback.ts", "handle", "typescript", "sink")
			wrong := rebuildEventNode("wrong.ts", "inspect", "typescript", "sink")
			unrelated := rebuildEventNode("unrelated.ts", "notifyElsewhere", "typescript", "foreign")
			field := &graph.Node{ID: "state.ts::listeners", Name: "listeners", FilePath: "state.ts", Kind: graph.KindField, Language: "typescript"}
			caller := rebuildEventNode("mount.vue", "mount", "vue", "caller")
			call := &graph.Edge{From: caller.ID, To: reg.ID, Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 4}
			ref := &graph.Edge{From: caller.ID, To: cb.ID, Kind: graph.EdgeReferences, FilePath: caller.FilePath, Line: 4}
			if tc.unresolved {
				// Vue delegates script Calls and uses the unclassified native lookup.
				call.To = "unresolved::subscribe"
				caller.WorkspaceID = cb.WorkspaceID
				if tc.callbackPending {
					ref.To = "unresolved::" + cb.Name
				} else {
					local := rebuildEventNode(caller.FilePath, "localHandle", "vue", cb.WorkspaceID)
					ref.To = local.ID
					cb = local
				}
			}
			access := func(n *graph.Node) *graph.Edge {
				to := field.ID
				if tc.fieldPending && (n != reg || !tc.resolvedRegistrarField) {
					to = "unresolved::*.listeners"
				}
				kind := tc.rawFieldKind
				if tc.fieldPending && n == reg {
					kind = graph.EdgeWrites
				}
				return &graph.Edge{From: n.ID, To: to, Kind: kind, FilePath: n.FilePath, Line: 2,
					Meta: map[string]any{"receiver_type": "State"}}
			}
			registrations := []*graph.Node{caller}
			facts := []store_pebble.ParseFacts{
				rebuildEventFacts(reg.FilePath, reg.Language, []*graph.Node{reg}, access(reg)),
				rebuildEventFacts(disp.FilePath, disp.Language, []*graph.Node{disp}, access(disp)),
				rebuildEventFacts(wrong.FilePath, wrong.Language, []*graph.Node{wrong}, access(wrong)),
				rebuildEventFacts(field.FilePath, field.Language, []*graph.Node{field}),
				rebuildEventFacts(unrelated.FilePath, unrelated.Language, []*graph.Node{unrelated}),
			}
			otherField := rebuildEventNode("other_field.ts", "notify", "typescript", disp.WorkspaceID)
			facts = append(facts, closureFrameworkFacts(otherField, &graph.Edge{From: otherField.ID, To: "unresolved::*.otherListeners",
				Kind: graph.EdgeReads, FilePath: otherField.FilePath, Line: 2}))
			if tc.unresolved && !tc.callbackPending {
				registrations = append(registrations, cb)
			} else {
				facts = append(facts, rebuildEventFacts(cb.FilePath, cb.Language, []*graph.Node{cb}))
			}
			facts = append(facts, rebuildEventFacts(caller.FilePath, caller.Language, registrations, call, ref))

			// Native consumes edges after main linking and field capability synthesis.
			native := graph.New()
			for _, f := range facts {
				for _, n := range f.Nodes {
					native.AddNode(n)
				}
			}
			for _, n := range []*graph.Node{reg, disp, wrong} {
				native.AddEdge(&graph.Edge{From: n.ID, To: field.ID, Kind: graph.EdgeAccessesField, FilePath: n.FilePath, Line: 2})
			}
			settled := *call
			settled.To = reg.ID
			native.AddEdge(&settled)
			settledRef := *ref
			settledRef.To = cb.ID
			native.AddEdge(&settledRef)
			require.Equal(t, 1, ResolveObserverChannelCalls(native))
			require.NotNil(t, observerChannelEdgeBetween(native, disp.ID, cb.ID))

			scopes, rows := sealRebuildIndirectClosure(t, facts, SynthObserverChannel)
			disabled, baseline := sealRebuildIndirectClosure(t, facts, SynthGRPCStub)
			require.Equal(t, baseline, rows)
			require.NoError(t, disabled("typescript", disp.FilePath))
			requireIndirectScope(t, scopes, disp.FilePath, "typescript", "vue", "held-scope")
			if !tc.unresolved {
				requireIndirectScope(t, scopes, cb.FilePath, "typescript", "vue", "held-endpoint")
			} else if tc.callbackPending {
				requireIndirectScope(t, scopes, cb.FilePath, "typescript", "vue", "held-scope")
				require.NoError(t, disabled("typescript", cb.FilePath))
			}
			if tc.callbackPending {
				require.NoError(t, scopes("typescript", otherField.FilePath))
			}
			require.NoError(t, scopes("typescript", wrong.FilePath))
			require.NoError(t, scopes("typescript", unrelated.FilePath))
		})
	}
}

func TestRebuildRelationClosureObserverRegistrationBridge(t *testing.T) {
	selection, err := NewFrameworkSynthesizerSelection([]string{SynthObserverChannel})
	require.NoError(t, err)
	reg := rebuildEventNode("r.ts", "subscribe", "typescript", "reg")
	field := &graph.Node{ID: "channel.ts::listeners", Kind: graph.KindField}
	for _, tc := range []struct {
		name, to, fieldTo, seed, output string
		target                          *graph.Node
	}{
		{"resolved", reg.ID, field.ID, "observer-channel:registrar-id\x00" + reg.ID, "observer-channel:field\x00" + field.ID, reg},
		{"unresolved", "unresolved::*.subscribe", "unresolved::*.listeners", "observer-channel:registrar-name\x00subscribe", "observer-channel:field-name\x00listeners", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := &graph.Edge{From: "mount.vue::mount", To: tc.to, Kind: graph.EdgeCalls}
			var seeds []string
			require.NoError(t, rebuildRelationIndirectEdge(func(kind store_pebble.RebuildRelationClosure, token string) error {
				require.Equal(t, store_pebble.RebuildRelationPass, kind)
				seeds = append(seeds, token)
				return nil
			}, call, nil, tc.target, true, selection))
			require.Equal(t, []string{tc.seed, rebuildObserverCallbackCount}, seeds)
			access := &graph.Edge{From: reg.ID, To: tc.fieldTo, Kind: graph.EdgeWrites}
			var outputs []string
			require.NoError(t, rebuildRelationIndirectBridge(func(input store_pebble.RebuildRelationClosure, token string, output store_pebble.RebuildRelationClosure, key string) error {
				require.Equal(t, store_pebble.RebuildRelationPass, input)
				require.Equal(t, store_pebble.RebuildRelationPass, output)
				if slices.Contains(seeds, token) {
					outputs = append(outputs, key)
				}
				return nil
			}, access, reg, field, selection))
			require.Equal(t, []string{tc.output}, outputs)
		})
	}
}

func TestRebuildRelationClosureObserverHeldDispatcher(t *testing.T) {
	reg := rebuildEventNode("reg.ts", "subscribe", "typescript", "registrar")
	disp := rebuildEventNode("notify.vue", "notify", "vue", "local")
	local := rebuildEventNode("callback.ts", "handle", "typescript", "local")
	pending := rebuildEventNode("pending.ts", "pendingHandle", "typescript", "local")
	foreign := rebuildEventNode("foreign.ts", "foreignHandle", "typescript", "foreign")
	field := &graph.Node{ID: "reg.ts::listeners", Name: "listeners", FilePath: reg.FilePath, Kind: graph.KindField, Language: reg.Language}
	caller := rebuildEventNode("setup.ts", "setup", "typescript", "caller")
	call := &graph.Edge{From: caller.ID, To: reg.ID, Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 4}
	ref := func(to string) *graph.Edge {
		return &graph.Edge{From: caller.ID, To: to, Kind: graph.EdgeReferences, FilePath: caller.FilePath, Line: 4}
	}
	access := func(n *graph.Node, k graph.EdgeKind, to string) *graph.Edge {
		return &graph.Edge{From: n.ID, To: to, Kind: k, FilePath: n.FilePath, Line: 2}
	}
	facts := []store_pebble.ParseFacts{
		rebuildEventFacts(reg.FilePath, reg.Language, []*graph.Node{reg, field}, access(reg, graph.EdgeWrites, "unresolved::*.listeners")),
		closureFrameworkFacts(disp, access(disp, graph.EdgeReads, "unresolved::*.listeners")),
		closureFrameworkFacts(caller, call, ref(local.ID), ref(foreign.ID), ref("unresolved::"+pending.Name)),
		closureFrameworkFacts(local), closureFrameworkFacts(pending), closureFrameworkFacts(foreign),
	}
	native := graph.New()
	for _, f := range facts {
		native.AddBatch(f.Nodes, nil)
	}
	native.AddEdge(access(reg, graph.EdgeAccessesField, field.ID))
	native.AddEdge(access(disp, graph.EdgeAccessesField, field.ID))
	native.AddBatch(nil, []*graph.Edge{call, ref(local.ID), ref(pending.ID), ref(foreign.ID)})
	require.Equal(t, 2, ResolveObserverChannelCalls(native))
	require.NotNil(t, observerChannelEdgeBetween(native, disp.ID, local.ID))
	require.NotNil(t, observerChannelEdgeBetween(native, disp.ID, pending.ID))
	require.Nil(t, observerChannelEdgeBetween(native, disp.ID, foreign.ID))

	scopes, _ := sealRebuildIndirectClosure(t, facts, SynthObserverChannel)
	requireIndirectScope(t, scopes, local.FilePath, local.Language, "vue", "held-scope")
	requireIndirectScope(t, scopes, pending.FilePath, pending.Language, "vue", "held-scope")
	require.NoError(t, scopes(foreign.Language, foreign.FilePath))
}

func TestRebuildRelationClosureObserverCallbackCap(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(fmt.Sprintf("held=%t", held), func(t *testing.T) {
			native := graph.New()
			var facts []store_pebble.ParseFacts
			channel := func(file, name, registrar, workspace string) (*graph.Node, *graph.Node) {
				reg := rebuildEventNode(file, registrar, "typescript", workspace)
				disp := rebuildEventNode(file, "notify", "typescript", workspace)
				field := &graph.Node{ID: file + "::" + name, Name: name, FilePath: file, Kind: graph.KindField, Language: "typescript"}
				nodes := []*graph.Node{reg, disp, field}
				for _, n := range nodes {
					native.AddNode(n)
				}
				for _, n := range []*graph.Node{reg, disp} {
					native.AddEdge(&graph.Edge{From: n.ID, To: field.ID, Kind: graph.EdgeAccessesField, FilePath: file, Line: 2})
				}
				facts = append(facts, rebuildEventFacts(file, "typescript", nodes,
					&graph.Edge{From: reg.ID, To: "unresolved::*." + name, Kind: graph.EdgeWrites, FilePath: file, Line: 2},
					&graph.Edge{From: disp.ID, To: "unresolved::*." + name, Kind: graph.EdgeReads, FilePath: file, Line: 3}))
				return reg, disp
			}
			register := func(file, name, language, workspace string, reg *graph.Node, pending bool) *graph.Node {
				caller := &graph.Node{ID: file, FilePath: file, Kind: graph.KindFile, Language: language, WorkspaceID: workspace}
				cb := rebuildEventNode(file, name, language, workspace)
				call := &graph.Edge{From: caller.ID, To: "unresolved::*." + reg.Name, Kind: graph.EdgeCalls, FilePath: file, Line: 4}
				ref := &graph.Edge{From: caller.ID, To: "unresolved::" + name, Kind: graph.EdgeReads, FilePath: file, Line: 4}
				if !pending {
					ref.To = cb.ID
				}
				nodes := []*graph.Node{caller, cb}
				facts = append(facts, rebuildEventFacts(file, language, nodes, call, ref))
				for _, n := range nodes {
					native.AddNode(n)
				}
				settledCall, settledRef := *call, *ref
				settledCall.To, settledRef.To = reg.ID, cb.ID
				native.AddEdge(&settledCall)
				native.AddEdge(&settledRef)
				return cb
			}
			reg, disp := channel("bus.ts", "listeners", "subscribe", "local")
			var callbacks []*graph.Node
			for i := range maxObserverCallbacksPerChannel {
				callbacks = append(callbacks, register(fmt.Sprintf("callback%d.ts", i), fmt.Sprintf("handle%d", i), "typescript", "local", reg, i%2 == 0))
			}
			foreignReg, foreignDisp := channel("foreign.ts", "otherListeners", "addListener", "foreign")
			foreign := register("foreignCallback.ts", "foreignHandle", "typescript", "foreign", foreignReg, true)
			if held {
				// The extra callback cannot pair with disp, but still counts
				// toward the cap of its registrar's field in native.
				register("held.vue", "heldHandle", "vue", "foreign", reg, true)
			} else {
				// An ordinary held call and declarations are not observer input.
				ordinary := rebuildEventNode("held.vue", "helper", "vue", "foreign")
				typ := closureFrameworkNode(ordinary.FilePath, "Ordinary", "vue", graph.KindType)
				facts = append(facts, rebuildEventFacts(ordinary.FilePath, ordinary.Language, []*graph.Node{ordinary, typ},
					&graph.Edge{From: ordinary.ID, To: "unresolved::*.render", Kind: graph.EdgeCalls, FilePath: ordinary.FilePath, Line: 4}))
			}
			unrelated := rebuildEventNode("unrelated.ts", "unreferenced", "typescript", "local")
			facts = append(facts, closureFrameworkFacts(unrelated))

			count := ResolveObserverChannelCalls(native)
			if held {
				require.Equal(t, 1, count)
			} else {
				require.Equal(t, maxObserverCallbacksPerChannel+1, count)
			}
			for _, cb := range callbacks {
				require.Equal(t, !held, observerChannelEdgeBetween(native, disp.ID, cb.ID) != nil)
			}
			require.NotNil(t, observerChannelEdgeBetween(native, foreignDisp.ID, foreign.ID))

			scopes, _ := sealRebuildIndirectClosure(t, facts, SynthObserverChannel)
			for _, n := range append(callbacks, disp, foreign) {
				if held {
					requireIndirectScope(t, scopes, n.FilePath, n.Language, "vue", "held-scope")
				} else {
					require.NoError(t, scopes(n.Language, n.FilePath))
				}
			}
			require.NoError(t, scopes(foreignDisp.Language, foreignDisp.FilePath))
			require.NoError(t, scopes(unrelated.Language, unrelated.FilePath))
		})
	}
}

func TestRebuildRelationClosureObserverReferenceInputs(t *testing.T) {
	selection, err := NewFrameworkSynthesizerSelection([]string{SynthObserverChannel})
	require.NoError(t, err)
	cb := rebuildEventNode("held.vue", "handle", "vue", "foreign")
	reg := rebuildEventNode("reg.ts", "subscribe", "typescript", "local")
	ref := &graph.Edge{From: "setup", To: cb.ID, Kind: graph.EdgeReads, FilePath: "a.ts", Line: 7}
	var seeds []string
	require.NoError(t, rebuildRelationIndirectEdge(func(_ store_pebble.RebuildRelationClosure, token string) error {
		seeds = append(seeds, token)
		return nil
	}, ref, nil, cb, true, selection))
	require.ElementsMatch(t, []string{rebuildObserverSiteKey(ref), rebuildObserverCallbackCount, rebuildObserverDispatchers + cb.WorkspaceID}, seeds)
	for _, tc := range []struct {
		name   string
		edge   graph.Edge
		input  string
		joined bool
	}{
		{"same site", graph.Edge{From: ref.From, To: reg.ID, Kind: graph.EdgeCalls, FilePath: ref.FilePath, Line: ref.Line}, rebuildObserverSiteKey(ref), true},
		{"different line", graph.Edge{From: ref.From, To: reg.ID, Kind: graph.EdgeCalls, FilePath: ref.FilePath, Line: ref.Line + 1}, rebuildObserverSiteKey(ref), false},
		{"registrar winner", graph.Edge{From: reg.ID, To: "unresolved::*.listeners", Kind: graph.EdgeWrites}, rebuildObserverHeldName + reg.Name, true},
		{"field winner", graph.Edge{From: reg.ID, To: "unresolved::*.listeners", Kind: graph.EdgeWrites}, rebuildObserverHeldName + "listeners", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			joined := false
			require.NoError(t, rebuildRelationIndirectBridge(func(_ store_pebble.RebuildRelationClosure, input string, _ store_pebble.RebuildRelationClosure, output string) error {
				if input == tc.input && output == rebuildObserverEndpoints {
					joined = true
				}
				return nil
			}, &tc.edge, reg, reg, selection))
			require.Equal(t, tc.joined, joined)
		})
	}
}

func TestRebuildRelationClosureObserverHeldRegistrar(t *testing.T) {
	for _, writes := range []bool{false, true} {
		t.Run(fmt.Sprintf("writes=%t", writes), func(t *testing.T) {
			reg := rebuildEventNode("reg.vue", "subscribe", "vue", "local")
			disp := rebuildEventNode("dispatch.ts", "notify", "typescript", "local")
			other := rebuildEventNode("other.ts", "notify", "typescript", "local")
			cb := rebuildEventNode("callback.ts", "handle", "typescript", "local")
			caller := rebuildEventNode("setup.ts", "setup", "", "local")
			field := closureFrameworkNode("channel.ts", "listeners", "typescript", graph.KindField)
			read := func(n *graph.Node, name string) *graph.Edge {
				return &graph.Edge{From: n.ID, To: "unresolved::*." + name, Kind: graph.EdgeReads, FilePath: n.FilePath}
			}
			registrar := closureFrameworkFacts(reg)
			if writes {
				registrar.Edges = []*graph.Edge{{From: reg.ID, To: "unresolved::*.listeners", Kind: graph.EdgeWrites, FilePath: reg.FilePath}}
			}
			call := &graph.Edge{From: caller.ID, To: "unresolved::subscribe", Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 4}
			ref := &graph.Edge{From: caller.ID, To: cb.ID, Kind: graph.EdgeReads, FilePath: caller.FilePath, Line: 4}
			facts := []store_pebble.ParseFacts{registrar, closureFrameworkFacts(disp, read(disp, field.Name)),
				closureFrameworkFacts(other, read(other, "otherListeners")), closureFrameworkFacts(field),
				rebuildEventFacts(caller.FilePath, "typescript", []*graph.Node{caller}, call, ref), closureFrameworkFacts(cb)}
			native := graph.New()
			for _, f := range facts {
				native.AddBatch(f.Nodes, nil)
			}
			settled := *call
			New(native).resolveEdge(&settled, &ResolveStats{})
			require.Equal(t, reg.ID, settled.To)
			native.AddBatch(nil, []*graph.Edge{&settled, ref, {From: disp.ID, To: field.ID, Kind: graph.EdgeAccessesField}})
			if writes {
				native.AddEdge(&graph.Edge{From: reg.ID, To: field.ID, Kind: graph.EdgeAccessesField})
				require.Equal(t, 1, ResolveObserverChannelCalls(native))
				require.NotNil(t, observerChannelEdgeBetween(native, disp.ID, cb.ID))
			} else {
				require.Zero(t, ResolveObserverChannelCalls(native))
			}
			scopes, _ := sealRebuildIndirectClosure(t, facts, SynthObserverChannel)
			for _, n := range []*graph.Node{cb, disp} {
				if writes {
					requireIndirectScope(t, scopes, n.FilePath, n.Language, "vue", "held-scope")
				} else {
					require.NoError(t, scopes(n.Language, n.FilePath))
				}
			}
			require.NoError(t, scopes(other.Language, other.FilePath))
		})
	}
}

func TestRebuildRelationClosureObserverHeldReferenceWinner(t *testing.T) {
	for _, tc := range []struct {
		name, heldName string
		kind           graph.NodeKind
		rawID          bool
		wantCalls      int
	}{
		{"held ID", "extra", graph.KindFunction, true, 0},
		{"held name", "extra", graph.KindMethod, false, 0},
		{"held type wins over function", "extra", graph.KindType, false, maxObserverCallbacksPerChannel},
		{"no matching held input", "ordinary", graph.KindFunction, false, maxObserverCallbacksPerChannel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := rebuildEventNode("reg.ts", "subscribe", "typescript", "local")
			disp := rebuildEventNode("disp.ts", "notify", "typescript", "local")
			field := closureFrameworkNode(reg.FilePath, "listeners", reg.Language, graph.KindField)
			unrelated := closureFrameworkNode("other.ts", "otherListeners", "typescript", graph.KindField)
			// The effective extractor is selected. A neutral source node allows
			// main to consider the Vue declaration in the same repo.
			caller := rebuildEventNode("setup.ts", "setup", "", "local")
			held := rebuildEventNode("held.vue", tc.heldName, "vue", "foreign")
			held.Kind = tc.kind
			access := func(n *graph.Node) *graph.Edge {
				return &graph.Edge{From: n.ID, To: field.ID, Kind: graph.EdgeAccessesField, FilePath: n.FilePath}
			}
			facts := []store_pebble.ParseFacts{
				rebuildEventFacts(reg.FilePath, reg.Language, []*graph.Node{reg, field}, access(reg)),
				closureFrameworkFacts(disp, access(disp)), closureFrameworkFacts(held), closureFrameworkFacts(unrelated),
			}
			edges := []*graph.Edge{{From: caller.ID, To: reg.ID, Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 5}}
			ref := func(to string) *graph.Edge {
				return &graph.Edge{From: caller.ID, To: to, Kind: graph.EdgeReferences, FilePath: caller.FilePath, Line: 5}
			}
			var callbacks []*graph.Node
			for i := range maxObserverCallbacksPerChannel {
				name := fmt.Sprintf("handle%d", i)
				n := rebuildEventNode(name+".ts", name, "typescript", "local")
				callbacks = append(callbacks, n)
				facts = append(facts, closureFrameworkFacts(n))
				to := n.ID
				if i%2 == 0 {
					to = "unresolved::" + n.Name
				}
				edges = append(edges, ref(to))
			}
			extra := ref("unresolved::extra")
			if tc.rawID {
				extra.To = held.ID
			}
			if held.Kind == graph.KindType {
				// Without the held type main would bind this 41st callable.
				facts = append(facts, closureFrameworkFacts(rebuildEventNode("extra.ts", "extra", "typescript", "foreign")))
			}
			edges = append(edges, extra)
			facts = append(facts, rebuildEventFacts(caller.FilePath, "typescript", []*graph.Node{caller}, edges...))

			native := graph.New()
			for _, f := range facts {
				native.AddBatch(f.Nodes, nil)
			}
			r := New(native)
			for _, f := range facts {
				for _, raw := range f.Edges {
					e := *raw
					if graph.UnresolvedName(e.To) != "" {
						r.resolveEdge(&e, &ResolveStats{})
					}
					if raw == extra && held.Name == "extra" {
						require.Equal(t, held.ID, e.To)
					}
					native.AddEdge(&e)
				}
			}
			require.Equal(t, tc.wantCalls, ResolveObserverChannelCalls(native))
			scopes, _ := sealRebuildIndirectClosure(t, facts, SynthObserverChannel)
			for _, n := range append(callbacks, disp) {
				if held.Name == "extra" {
					requireIndirectScope(t, scopes, n.FilePath, n.Language, "vue", "held-scope")
				} else {
					require.NoError(t, scopes(n.Language, n.FilePath))
				}
			}
			require.NoError(t, scopes(unrelated.Language, unrelated.FilePath))
			if tc.name == "held name" {
				disabled, _ := sealRebuildIndirectClosure(t, facts, SynthGRPCStub)
				require.NoError(t, disabled(disp.Language, disp.FilePath))
			}
		})
	}
}

func TestRebuildRelationClosureObserverHeldReceiverMutation(t *testing.T) {
	for _, tc := range []struct {
		name, pass, want        string
		heldWrite, observerSite bool
	}{
		{"held helper write", SynthObserverChannel, "vue", true, true},
		{"no live observer role", SynthObserverChannel, "", true, false},
		{"no held mutation input", SynthObserverChannel, "", false, true},
		{"observer disabled", SynthGRPCStub, "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method := func(file, name string) *graph.Node {
				n := rebuildEventNode(file, name, "typescript", "local")
				n.Kind = graph.KindMethod
				n.Meta = map[string]any{"receiver": "Bus"}
				return n
			}
			regName, dispName := "subscribe", "notify"
			if !tc.observerSite {
				regName, dispName = "remember", "traverse"
			}
			reg := method("bus/register.ts", regName)
			helper := method("bus/helper.ts", "stash")
			disp := method("bus/dispatch.ts", dispName)
			field := closureFrameworkNode("bus/field.ts", "listeners", "typescript", graph.KindField)
			field.Meta = map[string]any{"receiver": "Bus"}
			caller := rebuildEventNode("entry.ts", "setup", "typescript", "local")
			callback := rebuildEventNode("cb.ts", "handle", "typescript", "local")
			other := closureFrameworkNode("other.ts", "otherField", "typescript", graph.KindField)
			call := func(from, to *graph.Node) *graph.Edge {
				return &graph.Edge{From: from.ID, To: to.ID, Kind: graph.EdgeCalls, FilePath: from.FilePath, Line: 1}
			}
			help := call(reg, helper)
			help.Meta = map[string]any{"recv_self": true}
			read := &graph.Edge{From: disp.ID, To: field.ID, Kind: graph.EdgeReads, FilePath: disp.FilePath, Line: 1}
			ref := &graph.Edge{From: caller.ID, To: callback.ID, Kind: graph.EdgeReferences, FilePath: caller.FilePath, Line: 1}
			write := &graph.Edge{From: helper.ID, To: field.ID, Kind: graph.EdgeWrites, FilePath: helper.FilePath, Line: 1}
			// Only the recorder changes sides. A held receiver declaration
			// would mask a missing seed from the held write itself.
			heldFacts := rebuildEventFacts("bus/extra.vue", "vue", nil)
			helperFacts := closureFrameworkFacts(helper, write)
			if tc.heldWrite {
				write.FilePath = heldFacts.File.FilePath
				heldFacts.Edges = []*graph.Edge{write}
				helperFacts.Edges = nil
			}
			facts := []store_pebble.ParseFacts{
				closureFrameworkFacts(reg, help), helperFacts, closureFrameworkFacts(field), closureFrameworkFacts(disp, read),
				closureFrameworkFacts(caller, call(caller, reg), ref), closureFrameworkFacts(callback), closureFrameworkFacts(other), heldFacts,
			}
			scopes, _ := sealRebuildIndirectClosure(t, facts, tc.pass)
			for _, n := range []*graph.Node{disp, callback} {
				if tc.want == "" {
					require.NoError(t, scopes(n.Language, n.FilePath))
				} else {
					requireIndirectScope(t, scopes, n.FilePath, n.Language, tc.want, "held-scope")
				}
			}
			require.NoError(t, scopes(other.Language, other.FilePath))
		})
	}
}

func TestRebuildRelationClosureObserverIndirectRegistrar(t *testing.T) {
	for _, tc := range []struct {
		name, held             string
		noRole, access, called bool
	}{
		{"held registration ID", "id", false, true, true},
		{"held registration name", "name", false, true, true},
		{"held registrar winner", "registrar", false, true, false},
		{"held helper callee winner", "callee", false, false, false},
		{"no matching held input", "other", false, true, true},
		{"no held input", "", false, true, true},
		{"no observer role", "registrar", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			regName, dispName := "Subscribe", "Notify"
			if tc.noRole {
				regName, dispName = "Remember", "Traverse"
			}
			receiver := func(file, name, owner string, kind graph.NodeKind) *graph.Node {
				n := closureFrameworkNode(file, name, "go", kind)
				n.Meta = map[string]any{"receiver": owner}
				return n
			}
			reg := receiver("bus/reg.go", regName, "Bus", graph.KindMethod)
			helper := receiver("bus/helper.go", "stash", "Bus", graph.KindMethod)
			field := receiver("bus/field.go", "callbacks", "Bus", graph.KindField)
			disp := receiver("bus/dispatch.go", dispName, "Bus", graph.KindMethod)
			push := receiver("queue/push.go", "Push", "Queue", graph.KindMethod)
			item := receiver("queue/item.go", "item", "Queue", graph.KindField)
			cb := rebuildEventNode("cb.go", "Handle", "go", "")
			caller := rebuildEventNode("app/wire.go", "Wire", "go", "")
			if tc.held == "id" || tc.held == "name" {
				caller = rebuildEventNode("app/wire.vue", "Wire", "vue", "")
			}
			edge := func(from *graph.Node, to string, kind graph.EdgeKind) *graph.Edge {
				return &graph.Edge{From: from.ID, To: to, Kind: kind, FilePath: from.FilePath, Line: 4}
			}
			self := edge(reg, helper.ID, graph.EdgeCalls)
			self.Meta = map[string]any{"recv_self": true}
			call := edge(helper, "unresolved::*.Push", graph.EdgeCalls)
			call.Meta = map[string]any{"recv_field": field.Name, "receiver_type": "QueueAlias"}
			register := edge(caller, "unresolved::"+reg.Name, graph.EdgeCalls)
			if tc.held == "id" {
				register.To = reg.ID
			}
			ref := edge(caller, "unresolved::"+cb.Name, graph.EdgeReferences)
			facts := []store_pebble.ParseFacts{
				closureFrameworkFacts(reg, self), closureFrameworkFacts(helper, call), closureFrameworkFacts(field),
				closureFrameworkFacts(push, edge(push, item.ID, graph.EdgeWrites)), closureFrameworkFacts(item),
				closureFrameworkFacts(disp, edge(disp, field.ID, graph.EdgeAccessesField)),
				closureFrameworkFacts(caller, register, ref), closureFrameworkFacts(cb),
			}
			wantRegistrar, wantCallee := reg.ID, push.ID
			var held *graph.Node
			switch tc.held {
			case "registrar":
				held = closureFrameworkNode("app/winner.vue", reg.Name, "", graph.KindFunction)
				wantRegistrar = held.ID
			case "callee":
				held = closureFrameworkNode("bus/winner.vue", push.Name, "", graph.KindMethod)
				wantCallee = held.ID
			case "other":
				held = closureFrameworkNode("bus/winner.vue", "Pop", "", graph.KindMethod)
			}
			if held != nil {
				// The Go lookup admits neutral nodes; custody uses the extractor.
				facts = append(facts, rebuildEventFacts(held.FilePath, "vue", []*graph.Node{held}))
			}

			native := graph.New()
			for _, f := range facts {
				native.AddBatch(f.Nodes, nil)
			}
			r := New(native)
			for _, f := range facts {
				for _, raw := range f.Edges {
					e := *raw
					e.Meta = maps.Clone(raw.Meta)
					if graph.UnresolvedName(e.To) != "" {
						r.resolveEdge(&e, &ResolveStats{})
					}
					switch raw {
					case register:
						require.Equal(t, wantRegistrar, e.To)
					case call:
						require.Equal(t, wantCallee, e.To)
					case ref:
						require.Equal(t, cb.ID, e.To)
					}
					native.AddEdge(&e)
				}
			}
			access := addObserverTestReceiverMutations(t, native, reg, field)
			require.Equal(t, tc.access, access)
			ResolveObserverChannelCalls(native)
			require.Equal(t, tc.called, observerChannelEdgeBetween(native, disp.ID, cb.ID) != nil)

			scopes, _ := sealRebuildIndirectClosure(t, facts, SynthObserverChannel)
			for _, n := range []*graph.Node{disp, cb} {
				if tc.noRole || tc.held == "" || tc.held == "other" {
					require.NoError(t, scopes(n.Language, n.FilePath))
				} else {
					requireIndirectScope(t, scopes, n.FilePath, n.Language, "vue", "held-scope")
				}
			}
			if tc.held == "name" || tc.held == "callee" {
				disabled, _ := sealRebuildIndirectClosure(t, facts, SynthGRPCStub)
				require.NoError(t, disabled(disp.Language, disp.FilePath))
				require.NoError(t, disabled(cb.Language, cb.FilePath))
			}
		})
	}
}

func TestRebuildRelationClosureObserverIndirectDispatcher(t *testing.T) {
	for _, registration := range []string{"name", "id", "none"} {
		t.Run(registration, func(t *testing.T) {
			reg := closureFrameworkNode("bus/reg.go", "Subscribe", "go", graph.KindFunction)
			disp := closureFrameworkNode("bus/dispatch.go", "Notify", "go", graph.KindMethod)
			helper := closureFrameworkNode("bus/helper.go", "drain", "go", graph.KindMethod)
			field := closureFrameworkNode("bus/field.go", "listeners", "go", graph.KindField)
			for _, n := range []*graph.Node{disp, helper, field} {
				n.Meta = map[string]any{"receiver": "Bus"}
			}
			cb := closureFrameworkNode("handler/callback.go", "Handle", "go", graph.KindFunction)
			caller := closureFrameworkNode("app/wire.vue", "Wire", "vue", graph.KindFunction)
			edge := func(from *graph.Node, to string, kind graph.EdgeKind) *graph.Edge {
				return &graph.Edge{From: from.ID, To: to, Kind: kind, FilePath: from.FilePath, Line: 4}
			}
			self := edge(disp, helper.ID, graph.EdgeCalls)
			self.Meta = map[string]any{"recv_self": true}
			wire := closureFrameworkFacts(caller)
			if registration != "none" {
				to := "unresolved::" + reg.Name
				if registration == "id" {
					to = reg.ID
				}
				wire.Edges = []*graph.Edge{edge(caller, to, graph.EdgeCalls), edge(caller, "unresolved::"+cb.Name, graph.EdgeReferences)}
			}
			facts := []store_pebble.ParseFacts{
				closureFrameworkFacts(reg, edge(reg, field.ID, graph.EdgeWrites)), closureFrameworkFacts(disp, self),
				closureFrameworkFacts(helper, edge(helper, field.ID, graph.EdgeWrites)), closureFrameworkFacts(field), closureFrameworkFacts(cb), wire,
			}
			native := graph.New()
			for _, f := range facts {
				native.AddBatch(f.Nodes, nil)
			}
			r := New(native)
			for _, f := range facts {
				for _, raw := range f.Edges {
					e := *raw
					if graph.UnresolvedName(e.To) != "" {
						r.resolveEdge(&e, &ResolveStats{})
					}
					native.AddEdge(&e)
				}
			}
			// The registrar's settled write gives a direct capability. Only the
			// receiver fixpoint can supply the dispatcher's access to listeners.
			native.AddEdge(edge(reg, field.ID, graph.EdgeAccessesField))
			require.True(t, addObserverTestReceiverMutations(t, native, disp, field))
			ResolveObserverChannelCalls(native)
			require.Equal(t, registration != "none", observerChannelEdgeBetween(native, disp.ID, cb.ID) != nil)

			scopes, _ := sealRebuildIndirectClosure(t, facts, SynthObserverChannel)
			for _, n := range []*graph.Node{disp, cb} {
				if registration == "none" {
					require.NoError(t, scopes(n.Language, n.FilePath))
				} else {
					requireIndirectScope(t, scopes, n.FilePath, n.Language, "vue", "held-scope")
				}
			}
			if registration == "name" {
				disabled, _ := sealRebuildIndirectClosure(t, facts, SynthGRPCStub)
				require.NoError(t, disabled(disp.Language, disp.FilePath))
				require.NoError(t, disabled(cb.Language, cb.FilePath))
			}
		})
	}
}

// Both fixtures use unique receiver owners and named, non-stdlib callees.
func addObserverTestReceiverMutations(t *testing.T, native *graph.Graph, method, field *graph.Node) bool {
	t.Helper()
	b := openRebuildGRPCBuild(t)
	b.AddBatch(native.AllNodes(), native.AllEdges())
	access := false
	_, err := b.RebuildView().VisitReceiverMutations(t.Context(), t.TempDir(), 1<<20, store_pebble.ReceiverMutationRules{
		OwnerKey: func(_ string, owner string) string { return owner },
		BareCallName: func(id string) string {
			t.Fatalf("unexpected unnamed callee %q", id)
			return ""
		},
		IsStdlibMutator: func(string) bool { return false },
	}, func(e *graph.Edge) error {
		if e.From == method.ID && e.To == field.ID && e.Kind == graph.EdgeAccessesField {
			access = true
		}
		native.AddEdge(e)
		return nil
	})
	require.NoError(t, err)
	return access
}

func TestRebuildRelationClosureObserverReceiverMutationInputs(t *testing.T) {
	selection, err := NewFrameworkSynthesizerSelection([]string{SynthObserverChannel})
	require.NoError(t, err)
	method := closureFrameworkNode("method.vue", "stash", "vue", graph.KindMethod)
	field := closureFrameworkNode("field.vue", "listeners", "vue", graph.KindField)
	method.Meta = map[string]any{"receiver": "Bus"}
	field.Meta = method.Meta
	for _, tc := range []struct {
		node *graph.Node
		want bool
	}{
		{method, true},
		{field, true},
		{closureFrameworkNode("plain.vue", "stash", "vue", graph.KindMethod), false},
	} {
		seeded := false
		require.NoError(t, rebuildRelationIndirectNode(func(_ store_pebble.RebuildRelationClosure, key string) error {
			seeded = seeded || key == rebuildObserverHeldMutation
			return nil
		}, tc.node, true, selection))
		require.Equal(t, tc.want, seeded, tc.node.ID)
	}
	for _, tc := range []struct {
		name string
		kind graph.EdgeKind
		to   string
		meta map[string]any
		want bool
	}{
		{"receiver field call", graph.EdgeCalls, "unresolved::*.Add", map[string]any{"recv_field": field.Name}, true},
		{"own receiver call", graph.EdgeCalls, method.ID, map[string]any{"recv_self": true}, true},
		{"ordinary call", graph.EdgeCalls, method.ID, map[string]any{"recv_self": false}, false},
		{"unresolved write", graph.EdgeWrites, "unresolved::*.listeners", nil, true},
		{"ordinary read", graph.EdgeReads, "unresolved::*.listeners", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edge := &graph.Edge{Kind: tc.kind, From: method.ID, To: tc.to, Meta: tc.meta}
			seeded := false
			require.NoError(t, rebuildRelationIndirectEdge(func(_ store_pebble.RebuildRelationClosure, key string) error {
				seeded = seeded || key == rebuildObserverHeldMutation
				return nil
			}, edge, method, nil, true, selection))
			require.Equal(t, tc.want, seeded)
		})
	}
}

func TestRebuildRelationClosureGodotAutoload(t *testing.T) {
	for _, tc := range []struct {
		name, manifestLang, scriptLang, deferred, script string
		withImport                                       bool
	}{
		{"stock held manifest and script", "godot_project", "gdscript", "godot_project", "src/Clock.gd", true},
		{"conditional selected manifest", "typescript", "gdscript", "gdscript", "src/Clock.gd", true},
		{"conditional selected script", "godot_project", "typescript", "godot_project", "src/Clock.gd", true},
		{"conditional selected manifest without import", "typescript", "gdscript", "gdscript", "src/Clock.gd", false},
		{"declaration names another script", "typescript", "gdscript", "", "other/Clock.gd", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts, call, member := rebuildGodotAutoloadFacts()
			decl := facts[0].Nodes[0]
			facts[0].EffectiveLanguage = tc.manifestLang
			decl.Meta["gd_script"] = tc.script
			if tc.withImport {
				facts[0].Edges = []*graph.Edge{{From: decl.ID, To: "unresolved::import::" + tc.script, Kind: graph.EdgeImports, FilePath: decl.FilePath, Line: 2}}
			}
			facts[1].EffectiveLanguage = tc.scriptLang
			for _, tc := range []struct {
				file, receiver, target string
				kind                   graph.EdgeKind
			}{
				{"other.go", "NotAutoload", call.To, graph.EdgeCalls},
				{"settled.go", "Clock", "settled.go::tick", graph.EdgeCalls},
				{"noncall.go", "Clock", call.To, graph.EdgeReads},
			} {
				n := rebuildEventNode(tc.file, "tick", "go", "")
				e := &graph.Edge{From: n.ID, To: tc.target, Kind: tc.kind, FilePath: tc.file, Line: 2, Meta: map[string]any{"receiver_type": tc.receiver}}
				facts = append(facts, rebuildEventFacts(tc.file, "go", []*graph.Node{n}, e))
			}
			native := graph.New()
			for _, f := range facts {
				for _, n := range f.Nodes {
					native.AddNode(n)
				}
				for _, raw := range f.Edges {
					e := *raw
					e.Meta = maps.Clone(raw.Meta)
					native.AddEdge(&e)
				}
			}
			if tc.deferred == "" {
				require.Zero(t, ResolveGDScriptAutoloads(native))
				require.Equal(t, call.To, native.GetOutEdges(call.From)[0].To)
			} else {
				require.Equal(t, 1, ResolveGDScriptAutoloads(native))
				require.Equal(t, member.ID, native.GetOutEdges(call.From)[0].To)
			}

			scopes, rows := sealRebuildIndirectClosure(t, facts, SynthGodotAutoload)
			if tc.deferred == "" {
				require.NoError(t, scopes("go", call.FilePath))
			} else {
				requireIndirectScope(t, scopes, call.FilePath, "go", tc.deferred, "held-scope")
			}
			if tc.scriptLang == "typescript" {
				requireIndirectScope(t, scopes, member.FilePath, "typescript", "godot_project", "held-scope")
			}
			for _, file := range []string{"other.go", "settled.go", "noncall.go"} {
				require.NoError(t, scopes("go", file))
			}
			disabled, baseline := sealRebuildIndirectClosure(t, facts, SynthGRPCStub)
			require.NoError(t, disabled("go", call.FilePath))
			require.Equal(t, baseline, rows)
		})
	}
}

func TestRebuildRelationClosureGodotMemberProjection(t *testing.T) {
	selection, err := NewFrameworkSynthesizerSelection([]string{SynthGodotAutoload})
	require.NoError(t, err)
	for _, tc := range []struct {
		name, language string
		kind           graph.NodeKind
		want           []string
	}{
		{"method", "gdscript", graph.KindMethod, []string{
			"godot-autoload:script\x00game/src/Clock.gd", "godot-autoload:script\x00src/Clock.gd", "godot-autoload:script\x00Clock.gd",
		}},
		{"wrong language", "typescript", graph.KindMethod, nil},
		{"wrong role", "gdscript", graph.KindType, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := &graph.Node{ID: "game/src/Clock.gd::tick", Name: "tick", Language: tc.language, Kind: tc.kind}
			var got []string
			require.NoError(t, rebuildRelationIndirectNode(func(kind store_pebble.RebuildRelationClosure, token string) error {
				require.Equal(t, store_pebble.RebuildRelationPass, kind)
				got = append(got, token)
				return nil
			}, n, true, selection))
			require.Equal(t, tc.want, got)
		})
	}
}

func requireIndirectScope(t *testing.T, read func(string, string) error, file, language, deferred, cause string) {
	t.Helper()
	var missing *store_pebble.ErrLinksNotAvailable
	require.ErrorAs(t, read(language, file), &missing)
	require.Equal(t, []store_pebble.RebuildIsolationAffectedScope{{
		FilePath: file, SupportedLanguage: language, DeferredLanguage: deferred, Cause: cause, Count: 1,
	}}, missing.Affected)
}

func sealRebuildIndirectClosure(t *testing.T, facts []store_pebble.ParseFacts, pass string) (func(string, string) error, rebuildEventRows) {
	t.Helper()
	ctx := t.Context()
	b, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "build"), store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	const incarnation = "0198abcd-0123-7abc-8def-0123456789ab"
	head, err := store_pebble.OpenHead(filepath.Join(t.TempDir(), "head"), incarnation, store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, head.Close()) })
	var deferred []string
	var files []store_pebble.ManifestFile
	keep := func(string) (bool, error) { return true, nil }
	for _, f := range facts {
		file, language := f.File.FilePath, f.EffectiveLanguage
		files = append(files, store_pebble.ManifestFile{Path: file, Language: language, Kind: 'f'})
		if store_pebble.RebuildLinkedExtractor(language) {
			require.NoError(t, b.AddParsedFileSelected("", f, keep, true))
		} else {
			require.NoError(t, b.AddRebuildDeferredFile("", f, keep))
			deferred = append(deferred, language)
		}
	}
	slices.Sort(deferred)
	deferred = slices.Compact(deferred)
	manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), files, store_pebble.Witness{
		Stage: store_pebble.StageManifest, Profile: store_pebble.FullProfile, Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2},
	}, incarnation)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, manifest)
	require.NoError(t, err)
	fileGraph, err := b.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, incarnation)
	require.NoError(t, err)
	base, err := b.RetainFileGraph(ctx, fileGraph)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, fileGraph)
	require.NoError(t, err)

	selection, err := NewFrameworkSynthesizerSelection([]string{pass})
	require.NoError(t, err)
	before := rebuildEventSavedRows(t, b)
	_, err = b.MarkRebuildRelationClosures(ctx, deferred, store_pebble.RebuildRelationClosureRules{
		NodeBridge: RebuildRelationClosureRules(selection, nil).NodeBridge,
		Node: func(n *graph.Node, held bool, emit store_pebble.RebuildRelationClosureEmit) error {
			return rebuildRelationIndirectNode(emit, n, held, selection)
		},
		Edge: func(e *graph.Edge, source, target *graph.Node, held bool, emit store_pebble.RebuildRelationClosureEmit, _ store_pebble.RebuildRelationClosureSeed) error {
			return rebuildRelationIndirectEdge(emit, e, source, target, held, selection)
		},
		Bridge: func(e *graph.Edge, source, target *graph.Node, bridge store_pebble.RebuildRelationClosureBridge) error {
			return rebuildRelationIndirectBridge(bridge, e, source, target, selection)
		},
	})
	require.NoError(t, err)
	require.Equal(t, before, rebuildEventSavedRows(t, b))
	require.NoError(t, b.IsolateRebuildLinks(ctx))
	require.NoError(t, b.FinishRebuildRelationClosures(ctx))
	require.NoError(t, b.RestoreRebuildDeclarations(ctx))
	require.NoError(t, b.CheckRebuildIsolationCoverage(deferred))
	rows := rebuildEventSavedRows(t, b)
	relations, err := b.PrepareRelations(ctx, t.TempDir(), base, nil)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, relations)
	require.NoError(t, err)
	snap := head.OpenSnapshot()
	t.Cleanup(func() { require.NoError(t, snap.Close()) })
	return func(language, file string) error {
		return snap.RequireRelationCoverageContext(ctx, []string{language}, []string{file})
	}, rows
}
