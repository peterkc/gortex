package resolver

import (
	"fmt"
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func crossPassSelection(t *testing.T, passes ...string) FrameworkSynthesizerSelection {
	t.Helper()
	selection, err := NewFrameworkSynthesizerSelection(passes)
	require.NoError(t, err)
	return selection
}

func crossPassNative(facts []store_pebble.ParseFacts, includeHeld bool) *graph.Graph {
	g := graph.New()
	for _, f := range facts {
		if !includeHeld && !store_pebble.RebuildLinkedExtractor(f.EffectiveLanguage) {
			continue
		}
		for _, n := range f.Nodes {
			copy := *n
			copy.Meta = maps.Clone(n.Meta)
			g.AddNode(&copy)
		}
	}
	for _, f := range facts {
		if !includeHeld && !store_pebble.RebuildLinkedExtractor(f.EffectiveLanguage) {
			continue
		}
		for _, e := range f.Edges {
			copy := *e
			copy.Meta = maps.Clone(e.Meta)
			g.AddEdge(&copy)
		}
	}
	return g
}

func TestRebuildRelationClosurePassTemporalObserver(t *testing.T) {
	for _, tc := range []struct {
		name, annotation, want string
		producer               bool
	}{
		{"held annotation", javaActivityMethodID, "java", true},
		{"unrelated annotation", "annotation::java::Deprecated", "", true},
		{"producer disabled", javaActivityMethodID, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := closureFrameworkNode("bus/reg.go", "Subscribe", "go", graph.KindFunction)
			reg.Meta = map[string]any{"signature": "(ctx context.Context) error"}
			disp := closureFrameworkNode("bus/dispatch.go", "Notify", "go", graph.KindFunction)
			cb := closureFrameworkNode("cb.go", "Handle", "go", graph.KindFunction)
			caller := closureFrameworkNode("call.go", "Wire", "go", graph.KindFunction)
			field := closureFrameworkNode("bus/field.go", "callbacks", "go", graph.KindField)
			held := closureFrameworkNode("java/Activity.java", "work", "java", graph.KindMethod)
			anno := &graph.Node{ID: tc.annotation, Name: "Annotation", FilePath: held.FilePath, Language: held.Language, Kind: graph.KindType}
			annotation := &graph.Edge{From: held.ID, To: anno.ID, Kind: graph.EdgeAnnotated, FilePath: held.FilePath, Meta: map[string]any{"args": `name = "Subscribe"`}}
			stub := rebuildTemporalOracleStub(caller.FilePath, caller.ID, reg.Name)
			access := func(n *graph.Node) *graph.Edge {
				return &graph.Edge{From: n.ID, To: field.ID, Kind: graph.EdgeAccessesField, FilePath: n.FilePath}
			}
			ref := &graph.Edge{From: caller.ID, To: cb.ID, Kind: graph.EdgeReferences, FilePath: caller.FilePath, Line: stub.Line}
			facts := []store_pebble.ParseFacts{
				closureFrameworkFacts(reg, access(reg)), closureFrameworkFacts(disp, access(disp)), closureFrameworkFacts(field),
				closureFrameworkFacts(cb), closureFrameworkFacts(caller, stub, ref), rebuildEventFacts(held.FilePath, held.Language, []*graph.Node{held, anno}, annotation),
			}
			passes := []string{SynthObserverChannel}
			if tc.producer {
				passes = append(passes, SynthTemporalStub)
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, passes...), nil), facts...)
			requireFrameworkClosure(t, snap, disp, tc.want)
			requireFrameworkClosure(t, snap, cb, tc.want)
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				if tc.producer {
					ResolveTemporalCalls(native)
				}
				ResolveObserverChannelCalls(native)
				want := tc.producer && (!includeHeld || tc.annotation != javaActivityMethodID)
				require.Equal(t, want, observerChannelEdgeBetween(native, disp.ID, cb.ID) != nil)
			}
		})
	}
}

func TestRebuildRelationClosurePassEventObserver(t *testing.T) {
	for _, tc := range []struct {
		name, want     string
		held, producer bool
	}{
		{"held seventh emitter", "vue", true, true},
		{"no held emitter", "", false, true},
		{"events disabled", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := closureFrameworkNode("reg.ts", "subscribe", "typescript", graph.KindFunction)
			disp := closureFrameworkNode("disp.ts", "notify", "typescript", graph.KindFunction)
			cb := closureFrameworkNode("cb.ts", "handle", "typescript", graph.KindFunction)
			field := closureFrameworkNode("field.ts", "listeners", "typescript", graph.KindField)
			topic := &graph.Node{ID: emitterEventIDPrefix + "Bus::ready", Name: "ready", Kind: graph.KindEvent, FilePath: "event.ts", Language: "typescript"}
			access := func(n *graph.Node) *graph.Edge {
				return &graph.Edge{From: n.ID, To: field.ID, Kind: graph.EdgeAccessesField, FilePath: n.FilePath}
			}
			event := func(n *graph.Node, kind graph.EdgeKind, line int) *graph.Edge {
				return &graph.Edge{From: n.ID, To: topic.ID, Kind: kind, FilePath: n.FilePath, Line: line, Meta: map[string]any{"transport": "emitter"}}
			}
			emitter := closureFrameworkNode("emit.ts", "FireEvent", "typescript", graph.KindFunction)
			// Distinct emit rows, one representative call on the callback line.
			// Use distinct emitter IDs so the store cannot coalesce the cap entries.
			rows := []*graph.Edge{event(emitter, graph.EdgeEmits, 1), {From: emitter.ID, To: cb.ID, Kind: graph.EdgeReferences, FilePath: emitter.FilePath, Line: 1}}
			facts := []store_pebble.ParseFacts{closureFrameworkFacts(reg, access(reg), event(reg, graph.EdgeListensOn, 1)),
				closureFrameworkFacts(disp, access(disp)), closureFrameworkFacts(cb), closureFrameworkFacts(field), closureFrameworkFacts(topic), closureFrameworkFacts(emitter, rows...)}
			for i := 1; i < emitterLiteralFanoutCap; i++ {
				n := closureFrameworkNode(fmt.Sprintf("emit%d.ts", i), fmt.Sprintf("producer%d", i), "typescript", graph.KindFunction)
				facts = append(facts, closureFrameworkFacts(n, event(n, graph.EdgeEmits, 1)))
			}
			held := closureFrameworkNode("held.vue", "OtherProducer", "vue", graph.KindFunction)
			if tc.held {
				facts = append(facts, closureFrameworkFacts(held, event(held, graph.EdgeEmits, 1)))
			} else {
				facts = append(facts, closureFrameworkFacts(held))
			}
			passes := []string{SynthObserverChannel}
			if tc.producer {
				passes = append(passes, SynthEventChannel)
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, passes...), nil), facts...)
			requireFrameworkClosure(t, snap, disp, tc.want)
			requireFrameworkClosure(t, snap, cb, tc.want)
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				if tc.producer {
					ResolveEventChannelCalls(native)
				}
				ResolveObserverChannelCalls(native)
				require.Equal(t, tc.producer && (!includeHeld || !tc.held), observerChannelEdgeBetween(native, disp.ID, cb.ID) != nil)
			}
		})
	}
}

func TestRebuildRelationClosurePassMainFactory(t *testing.T) {
	for _, tc := range []struct {
		name, heldName, want string
		factory              bool
	}{
		{"held terminal winner", "Run", "html", true},
		{"different name", "Other", "", true},
		{"factory disabled", "Run", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := closureFrameworkNode("app/site.ts", "Caller", "typescript", graph.KindFunction)
			seed := closureFrameworkNode("factory/make.go", "Make", "go", graph.KindFunction)
			seed.Meta = map[string]any{"return_type": "Base"}
			next := closureFrameworkNode("factory/next.go", "Next", "go", graph.KindMethod)
			next.Meta = map[string]any{"receiver": "Base", "return_type": "Final"}
			run := closureFrameworkNode("factory/run.go", "Run", "go", graph.KindMethod)
			run.Meta = map[string]any{"receiver": "Final"}
			held := closureFrameworkNode("app/page.html", tc.heldName, "javascript", graph.KindFunction)
			held.ID = held.FilePath + "#script:1::" + held.Name
			call := &graph.Edge{From: caller.ID, To: "unresolved::*.Run", Kind: graph.EdgeCalls, FilePath: caller.FilePath, Meta: map[string]any{"receiver_expr": "Make().Next()"}}
			callerFile := &graph.Node{ID: caller.FilePath, Name: caller.FilePath, FilePath: caller.FilePath, Language: caller.Language, Kind: graph.KindFile}
			facts := []store_pebble.ParseFacts{rebuildEventFacts(caller.FilePath, caller.Language, []*graph.Node{callerFile, caller}, call),
				closureFrameworkFacts(seed), closureFrameworkFacts(next), closureFrameworkFacts(run), rebuildEventFacts(held.FilePath, "html", []*graph.Node{held})}
			var passes []string
			if tc.factory {
				passes = append(passes, SynthFactoryChain)
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, passes...), nil), facts...)
			requireFrameworkClosure(t, snap, run, tc.want)
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				_, err := New(native).ResolveAllContext(t.Context())
				require.NoError(t, err)
				if tc.factory {
					ResolveFactoryChains(native)
				}
				want := call.To
				if includeHeld && tc.heldName == "Run" {
					want = held.ID
				} else if tc.factory {
					want = run.ID
				}
				require.Equal(t, want, native.GetOutEdges(caller.ID)[0].To)
			}
		})
	}
}

func TestRebuildRelationClosurePassGuardObserver(t *testing.T) {
	for _, name := range []string{"QueueAlias", "Unrelated"} {
		t.Run(name, func(t *testing.T) {
			method := func(file, name, owner string, kind graph.NodeKind) *graph.Node {
				n := closureFrameworkNode(file, name, "go", kind)
				n.Meta = map[string]any{"receiver": owner}
				return n
			}
			reg := method("bus/reg.go", "Subscribe", "Bus", graph.KindMethod)
			helper := method("bus/helper.go", "stash", "Bus", graph.KindMethod)
			field := method("bus/field.go", "callbacks", "Bus", graph.KindField)
			disp := method("bus/dispatch.go", "Notify", "Bus", graph.KindMethod)
			push := method("queue/push.go", "Push", "Queue", graph.KindMethod)
			item := method("queue/item.go", "item", "Queue", graph.KindField)
			cb := closureFrameworkNode("app/cb.go", "Handle", "go", graph.KindFunction)
			caller := closureFrameworkNode("app/wire.go", "Wire", "go", graph.KindFunction)
			held := closureFrameworkNode("legacy/type.py", name, "python", graph.KindType)
			edge := func(from *graph.Node, to string, kind graph.EdgeKind) *graph.Edge {
				return &graph.Edge{From: from.ID, To: to, Kind: kind, FilePath: from.FilePath, Line: 4}
			}
			self := edge(reg, helper.ID, graph.EdgeCalls)
			self.Meta = map[string]any{"recv_self": true}
			call := edge(helper, "unresolved::*.Push", graph.EdgeCalls)
			call.Meta = map[string]any{"recv_field": field.Name, "receiver_type": "QueueAlias"}
			// Reachability is assessed for the real file, not the caller ID.
			factsOf := func(n *graph.Node, edges ...*graph.Edge) store_pebble.ParseFacts {
				file := &graph.Node{ID: n.FilePath, Name: n.FilePath, FilePath: n.FilePath, Language: n.Language, Kind: graph.KindFile}
				return rebuildEventFacts(n.FilePath, n.Language, []*graph.Node{file, n}, edges...)
			}
			facts := []store_pebble.ParseFacts{
				factsOf(reg, self), factsOf(helper, call), factsOf(field),
				factsOf(push, edge(push, item.ID, graph.EdgeWrites)), factsOf(item),
				factsOf(disp, edge(disp, field.ID, graph.EdgeAccessesField)),
				factsOf(caller, edge(caller, reg.ID, graph.EdgeCalls), edge(caller, cb.ID, graph.EdgeReferences)), factsOf(cb), factsOf(held),
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, SynthObserverChannel), nil), facts...)
			want := ""
			if name == "QueueAlias" {
				want = "python"
			}
			requireFrameworkClosure(t, snap, disp, want)
			requireFrameworkClosure(t, snap, cb, want)
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				_, err := New(native).ResolveAllContext(t.Context())
				require.NoError(t, err)
				wantKeep := includeHeld && name == "QueueAlias"
				wantTarget := call.To
				if wantKeep {
					wantTarget = push.ID
				}
				require.Equal(t, wantTarget, native.GetOutEdges(helper.ID)[0].To)
				b := openRebuildGRPCBuild(t)
				b.AddBatch(native.AllNodes(), native.AllEdges())
				_, err = b.RebuildView().VisitReceiverMutations(t.Context(), t.TempDir(), 1<<20, store_pebble.ReceiverMutationRules{
					OwnerKey:        func(_ string, owner string) string { return owner },
					BareCallName:    func(id string) string { return laravelSimpleName(id) },
					IsStdlibMutator: func(string) bool { return false },
				}, func(e *graph.Edge) error {
					native.AddEdge(e)
					return nil
				})
				require.NoError(t, err)
				ResolveObserverChannelCalls(native)
				require.Equal(t, wantKeep, observerChannelEdgeBetween(native, disp.ID, cb.ID) != nil)
			}
		})
	}
}

func TestRebuildRelationClosurePassMainHierarchy(t *testing.T) {
	for _, name := range []string{"I", "Other"} {
		t.Run(name, func(t *testing.T) {
			caller := closureFrameworkNode("chain/caller.go", "Caller", "go", graph.KindFunction)
			seed := closureFrameworkNode("chain/factory.go", "Make", "go", graph.KindFunction)
			seed.Meta = map[string]any{"return_type": "I"}
			next := closureFrameworkNode("chain/next.go", "Next", "go", graph.KindMethod)
			next.Meta = map[string]any{"receiver": "Adapt", "return_type": "Final"}
			run := closureFrameworkNode("chain/run.go", "Run", "go", graph.KindMethod)
			run.Meta = map[string]any{"receiver": "Final"}
			other := closureFrameworkNode("chain/other.go", "Run", "go", graph.KindMethod)
			other.Meta = map[string]any{"receiver": "Unrelated"}
			base := closureFrameworkNode("lib/z.ts", "I", "typescript", graph.KindType)
			held := closureFrameworkNode("lib/a.html", name, "javascript", graph.KindFunction)
			held.ID = held.FilePath + "#script:1::" + held.Name
			owner := closureFrameworkNode("Adapt.ts", "Adapt", "typescript", graph.KindType)
			arc := &graph.Edge{From: owner.ID, To: "unresolved::extern::lib::I", Kind: graph.EdgeImplements, FilePath: owner.FilePath}
			call := &graph.Edge{From: caller.ID, To: "unresolved::*.Run", Kind: graph.EdgeCalls, FilePath: caller.FilePath,
				Meta: map[string]any{"receiver_expr": "Make().Next()"}}
			facts := []store_pebble.ParseFacts{closureFrameworkFacts(caller, call), closureFrameworkFacts(seed), closureFrameworkFacts(next),
				closureFrameworkFacts(run), closureFrameworkFacts(other), closureFrameworkFacts(base), closureFrameworkFacts(owner, arc),
				rebuildEventFacts(held.FilePath, "html", []*graph.Node{held})}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, SynthFactoryChain), nil), facts...)
			want := ""
			if name == "I" {
				want = "html"
			}
			requireFrameworkClosure(t, snap, caller, want)
			requireFrameworkClosure(t, snap, run, want)
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				_, err := New(native).ResolveAllContext(t.Context())
				require.NoError(t, err)
				winner, terminal := base.ID, run.ID
				if includeHeld && name == "I" {
					winner, terminal = held.ID, call.To
				}
				require.Equal(t, winner, native.GetOutEdges(owner.ID)[0].To)
				ResolveFactoryChains(native)
				require.Equal(t, terminal, native.GetOutEdges(caller.ID)[0].To)
			}
		})
	}
}

func TestRebuildRelationClosurePassImportFileScope(t *testing.T) {
	for _, tc := range []struct {
		name, want    string
		held, enabled bool
	}{
		{"held import", "vue", true, true},
		{"no held file", "", false, true},
		{"disabled passes", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := closureFrameworkNode("app/importer.ts", "wire", "typescript", graph.KindFunction)
			file := &graph.Node{ID: caller.FilePath, Name: caller.FilePath, FilePath: caller.FilePath, Language: caller.Language, Kind: graph.KindFile}
			held := &graph.Node{ID: "widgets/Component.vue", Name: "Component.vue", FilePath: "widgets/Component.vue", Language: "vue", Kind: graph.KindFile}
			imp := &graph.Edge{From: file.ID, To: "unresolved::import::../widgets/Component.vue", Kind: graph.EdgeImports, FilePath: file.FilePath}
			reg := closureFrameworkNode("registrar/reg.ts", "subscribe", "typescript", graph.KindFunction)
			regCall := &graph.Edge{From: caller.ID, To: reg.ID, Kind: graph.EdgeCalls, FilePath: caller.FilePath}
			// The old guard activation independently labels weak bare-name sites.
			// Use extern or settled sites to isolate the new cross-pass routes.
			factory := closureFrameworkNode("other/factory.ts", "build", "typescript", graph.KindFunction)
			factoryCall := &graph.Edge{From: factory.ID, To: "unresolved::extern::pkg::obj.finish", Kind: graph.EdgeCalls, FilePath: factory.FilePath,
				Meta: map[string]any{"receiver_expr": "create().next()"}}
			observer := closureFrameworkNode("elsewhere/observer.ts", "wireOther", "typescript", graph.KindFunction)
			otherReg := closureFrameworkNode(observer.FilePath, "register", observer.Language, graph.KindFunction)
			observerCall := &graph.Edge{From: observer.ID, To: otherReg.ID, Kind: graph.EdgeCalls, FilePath: observer.FilePath}
			temporal := closureFrameworkNode("unrelated/temporal.ts", "dispatch", "typescript", graph.KindFunction)
			temporalCall := &graph.Edge{From: temporal.ID, To: "unresolved::extern::pkg::someCall", Kind: graph.EdgeCalls, FilePath: temporal.FilePath,
				Meta: map[string]any{"arg_names": []string{"symbol"}}}
			facts := []store_pebble.ParseFacts{rebuildEventFacts(file.FilePath, file.Language, []*graph.Node{file, caller}, imp, regCall),
				closureFrameworkFacts(reg), closureFrameworkFacts(factory, factoryCall),
				rebuildEventFacts(observer.FilePath, observer.Language, []*graph.Node{observer, otherReg}, observerCall), closureFrameworkFacts(temporal, temporalCall)}
			if tc.held {
				facts = append(facts, closureFrameworkFacts(held))
			}
			var passes []string
			if tc.enabled {
				passes = []string{SynthFactoryChain, SynthObserverChannel, SynthTemporalStub}
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, passes...), nil), facts...)
			// The importer is already a path candidate; its registrar endpoint
			// proves that the additional pass-local projection was consumed.
			requireFrameworkClosure(t, snap, reg, tc.want)
			requireFrameworkClosure(t, snap, factory, "")
			requireFrameworkClosure(t, snap, observer, "")
			requireFrameworkClosure(t, snap, temporal, "")
		})
	}
}

func TestRebuildRelationClosurePassTemporalMainWrapper(t *testing.T) {
	for _, tc := range []struct {
		name, heldName, via, param, want string
		enabled                          bool
	}{
		{"live wrapper", "winner", "temporal.stub", "name", "vue", true},
		{"stub without name parameter", "winner", "temporal.stub", "", "", true},
		{"start is not wrapper", "winner", "temporal.start", "name", "", true},
		{"different name", "other", "temporal.stub", "name", "", true},
		{"disabled Temporal", "winner", "temporal.stub", "name", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wrapper := closureFrameworkNode("wrapper/w.go", "Wrap", "go", graph.KindFunction)
			stub := &graph.Edge{From: wrapper.ID, To: "unresolved::winner", Kind: graph.EdgeCalls, FilePath: wrapper.FilePath,
				Meta: map[string]any{"via": tc.via, "temporal_kind": "activity", "temporal_name_param": tc.param, "temporal_name": "symbol"}}
			param := &graph.Node{ID: wrapper.ID + "#param:name", Name: "name", Kind: graph.KindParam,
				Language: wrapper.Language, FilePath: wrapper.FilePath, Meta: map[string]any{"position": 0}}
			caller := closureFrameworkNode("other/caller.ts", "entry", "typescript", graph.KindFunction)
			call := &graph.Edge{From: caller.ID, To: "unresolved::Wrap", Kind: graph.EdgeCalls, FilePath: caller.FilePath,
				Meta: map[string]any{"arg_names": []string{"symbol"}}}
			// A neutral held type carries only the original main/guard name
			// key, not a Temporal stamp, caller, constant or Go callable seed.
			held := closureFrameworkNode("widgets/Component.vue", tc.heldName, "", graph.KindType)
			var passes []string
			if tc.enabled {
				passes = []string{SynthTemporalStub}
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, passes...), nil),
				rebuildEventFacts(wrapper.FilePath, wrapper.Language, []*graph.Node{wrapper, param}, stub),
				closureFrameworkFacts(caller, call), rebuildEventFacts(held.FilePath, "vue", []*graph.Node{held}))
			requireFrameworkClosure(t, snap, caller, tc.want)
		})
	}
}
