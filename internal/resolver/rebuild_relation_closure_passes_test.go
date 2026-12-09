package resolver

import (
	"fmt"
	"maps"
	"strings"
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
				// The held JS free function no longer wins by terminal name.
				want := "unresolved::*.Run"
				if tc.factory {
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
			activity := closureFrameworkNode("task/activity.go", "Charge", "go", graph.KindFunction)
			stub := crossPassCall(caller.FilePath, caller.ID, activity.ID)
			stub.Line++
			stub.Meta = map[string]any{"via": "temporal.stub", "temporal_kind": "activity", "temporal_name": activity.Name}
			facts := []store_pebble.ParseFacts{rebuildEventFacts(file.FilePath, file.Language, []*graph.Node{file, caller}, imp, regCall, stub),
				closureFrameworkFacts(activity),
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
			requireFrameworkClosure(t, snap, activity, tc.want)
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
		{"live wrapper", "winner", "temporal.stub", "name", "", true},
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
			// Main changing the outgoing stub's target alone does not make
			// the wrapper's callers a held Temporal cohort (R30-MG-3).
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

func crossPassFileNode(file, language string) *graph.Node {
	return &graph.Node{ID: file, Name: file, FilePath: file, Language: language, Kind: graph.KindFile}
}

func crossPassImport(file, spec string) *graph.Edge {
	return &graph.Edge{From: file, To: "unresolved::import::" + spec, Kind: graph.EdgeImports, FilePath: file}
}

func crossPassBarrelImport(file string) (*graph.Edge, store_pebble.ParseFacts) {
	barrel := crossPassFileNode("barrel/index.ts", "typescript")
	export := crossPassImport(barrel.ID, "../widgets/Comp.vue")
	export.Kind = graph.EdgeReExports
	return crossPassImport(file, "../barrel/index.ts"), closureFrameworkFacts(barrel, export)
}

func crossPassCall(file, from, to string) *graph.Edge {
	return &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, FilePath: file, Line: 4}
}

func crossPassRequireTarget(t *testing.T, g *graph.Graph, from string, kind graph.EdgeKind, want string) {
	t.Helper()
	var targets []string
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == kind {
			targets = append(targets, e.To)
		}
	}
	require.Equal(t, []string{want}, targets)
}

func TestRebuildRelationClosurePassImportFactory(t *testing.T) {
	caller := closureFrameworkNode("app/site.ts", "wire", "typescript", graph.KindFunction)
	file := crossPassFileNode(caller.FilePath, caller.Language)
	imp := crossPassImport(file.ID, "../widgets/Comp.vue")
	held := crossPassFileNode("widgets/Comp.vue", "vue")
	web := closureFrameworkNode("widgets/w.ts", "Run", "typescript", graph.KindMethod)
	web.Meta = map[string]any{"receiver": "Widget"}
	seed := closureFrameworkNode("factory/make.go", "Make", "go", graph.KindFunction)
	seed.Meta = map[string]any{"return_type": "Base"}
	next := closureFrameworkNode("factory/next.go", "Next", "go", graph.KindMethod)
	next.Meta = map[string]any{"receiver": "Base", "return_type": "Final"}
	run := closureFrameworkNode("factory/run.go", "Run", "go", graph.KindMethod)
	run.Meta = map[string]any{"receiver": "Final"}
	unrelated := closureFrameworkNode("factory/other.go", "Other", "go", graph.KindMethod)
	unrelated.Meta = map[string]any{"receiver": "Final"}
	otherSite := closureFrameworkNode("elsewhere/site.ts", "elsewhere", "typescript", graph.KindFunction)
	otherCall := crossPassCall(otherSite.FilePath, otherSite.ID, "unresolved::extern::pkg::obj.Other")
	otherCall.Meta = map[string]any{"receiver_expr": "Make().Next()"}
	call := crossPassCall(caller.FilePath, caller.ID, "unresolved::*.Run")
	call.Meta = map[string]any{"receiver_expr": "Make().Next()"}
	for _, tc := range []struct {
		name, want                      string
		cut, enabled, barrel, unrelated bool
	}{
		{"held import", "vue", false, true, false, false},
		{"live barrel to held file", "vue", false, true, true, false},
		{"unrelated held file", "", false, true, false, true},
		{"no held file", "", true, true, false, false},
		{"factory disabled", "", false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chosenImport := imp
			if tc.unrelated {
				chosenImport = crossPassImport(file.ID, "./missing")
			}
			barrel := crossPassFileNode("barrel/index.ts", "typescript")
			if tc.barrel {
				chosenImport = crossPassImport(file.ID, "../barrel/index.ts")
			}
			facts := []store_pebble.ParseFacts{rebuildEventFacts(file.FilePath, file.Language, []*graph.Node{file, caller}, chosenImport, call),
				closureFrameworkFacts(web), closureFrameworkFacts(seed), closureFrameworkFacts(next), closureFrameworkFacts(run), closureFrameworkFacts(unrelated),
				closureFrameworkFacts(otherSite, otherCall)}
			if !tc.cut {
				facts = append(facts, closureFrameworkFacts(held))
			}
			if tc.barrel {
				export := crossPassImport(barrel.ID, "../widgets/Comp.vue")
				export.Kind = graph.EdgeReExports
				facts = append(facts, closureFrameworkFacts(barrel, export))
			}
			var passes []string
			if tc.enabled {
				passes = []string{SynthFactoryChain}
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, passes...), nil), facts...)
			requireFrameworkClosure(t, snap, run, tc.want)
			requireFrameworkClosure(t, snap, unrelated, "")
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				_, err := New(native).ResolveAllContext(t.Context())
				require.NoError(t, err)
				full := includeHeld && !tc.cut && !tc.unrelated
				first := call.To
				if full {
					if tc.barrel {
						crossPassRequireTarget(t, native, file.ID, graph.EdgeImports, barrel.ID)
						crossPassRequireTarget(t, native, barrel.ID, graph.EdgeReExports, held.ID)
					} else {
						crossPassRequireTarget(t, native, file.ID, graph.EdgeImports, held.ID)
					}
					first = web.ID
				}
				crossPassRequireTarget(t, native, caller.ID, graph.EdgeCalls, first)
				if tc.enabled {
					ResolveFactoryChains(native)
					if !full {
						first = run.ID
					}
				}
				crossPassRequireTarget(t, native, caller.ID, graph.EdgeCalls, first)
			}
		})
	}
}

func TestRebuildRelationClosurePassImportObserver(t *testing.T) {
	method := func(file, name, owner string, kind graph.NodeKind) *graph.Node {
		n := closureFrameworkNode(file, name, "typescript", kind)
		n.Meta = map[string]any{"receiver": owner}
		return n
	}
	helper := method("app/stash.ts", "stash", "Bus", graph.KindMethod)
	reg := method("app/reg.ts", "subscribe", "Bus", graph.KindMethod)
	field := method("app/field.ts", "callbacks", "Bus", graph.KindField)
	disp := method("out/notify.ts", "notify", "Bus", graph.KindMethod)
	push := method("widgets/push.ts", "PushEntry", "Queue", graph.KindMethod)
	item := method("widgets/item.ts", "entries", "Queue", graph.KindField)
	cb := closureFrameworkNode("app/handler.ts", "handle", "typescript", graph.KindFunction)
	caller := closureFrameworkNode("app/wire.ts", "wire", "typescript", graph.KindFunction)
	file := crossPassFileNode(helper.FilePath, helper.Language)
	imp := crossPassImport(file.ID, "../widgets/Comp.vue")
	held := crossPassFileNode("widgets/Comp.vue", "vue")
	call := crossPassCall(helper.FilePath, helper.ID, "unresolved::*.PushEntry")
	call.Meta = map[string]any{"recv_field": field.Name}
	self := crossPassCall(reg.FilePath, reg.ID, helper.ID)
	self.Meta = map[string]any{"recv_self": true}
	write := &graph.Edge{From: push.ID, To: item.ID, Kind: graph.EdgeWrites, FilePath: push.FilePath, Line: 4}
	access := &graph.Edge{From: disp.ID, To: field.ID, Kind: graph.EdgeAccessesField, FilePath: disp.FilePath, Line: 4}
	ref := &graph.Edge{From: caller.ID, To: cb.ID, Kind: graph.EdgeReferences, FilePath: caller.FilePath, Line: 4}
	for _, tc := range []struct {
		name, want, mutation            string
		cut, enabled, barrel, unrelated bool
	}{
		{"held import", "vue", "vue", false, true, false, false},
		{"barrel", "vue", "vue", false, true, true, false},
		{"unrelated held file", "", "", false, true, false, true},
		{"no held file", "", "", true, true, false, false},
		{"observer disabled", "", "vue", false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chosenImport := imp
			var barrelFacts store_pebble.ParseFacts
			if tc.unrelated {
				chosenImport = crossPassImport(file.ID, "./missing")
			}
			if tc.barrel {
				chosenImport, barrelFacts = crossPassBarrelImport(file.ID)
			}
			facts := []store_pebble.ParseFacts{rebuildEventFacts(file.FilePath, file.Language, []*graph.Node{file, helper}, chosenImport, call),
				closureFrameworkFacts(reg, self), closureFrameworkFacts(field), closureFrameworkFacts(disp, access),
				closureFrameworkFacts(push, write), closureFrameworkFacts(item), closureFrameworkFacts(cb),
				closureFrameworkFacts(caller, crossPassCall(caller.FilePath, caller.ID, reg.ID), ref)}
			if !tc.cut {
				facts = append(facts, closureFrameworkFacts(held))
			}
			if tc.barrel {
				facts = append(facts, barrelFacts)
			}
			var passes []string
			if tc.enabled {
				passes = []string{SynthObserverChannel}
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, passes...), nil), facts...)
			requireFrameworkClosure(t, snap, disp, tc.want)
			requireFrameworkClosure(t, snap, cb, tc.want)
			requireFrameworkClosure(t, snap, field, tc.mutation)
			requireFrameworkClosure(t, snap, reg, tc.mutation)
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				_, err := New(native).ResolveAllContext(t.Context())
				require.NoError(t, err)
				full := includeHeld && !tc.cut && !tc.unrelated
				target := call.To
				if full {
					wantImport := held.ID
					if tc.barrel {
						wantImport = barrelFacts.File.FilePath
					}
					crossPassRequireTarget(t, native, file.ID, graph.EdgeImports, wantImport)
					target = push.ID
				}
				crossPassRequireTarget(t, native, helper.ID, graph.EdgeCalls, target)
				crossPassAddReceiverMutations(t, native)
				for _, source := range []*graph.Node{helper, reg} {
					var targets []string
					for _, e := range native.GetOutEdges(source.ID) {
						if e.Kind == graph.EdgeAccessesField {
							targets = append(targets, e.To)
						}
					}
					if full {
						require.Equal(t, []string{field.ID}, targets)
					} else {
						require.Empty(t, targets)
					}
				}
				if tc.enabled {
					ResolveObserverChannelCalls(native)
				}
				require.Equal(t, full && tc.enabled, observerChannelEdgeBetween(native, disp.ID, cb.ID) != nil)
			}
		})
	}
}

func crossPassAddReceiverMutations(t *testing.T, native *graph.Graph) {
	t.Helper()
	b := openRebuildGRPCBuild(t)
	b.AddBatch(native.AllNodes(), native.AllEdges())
	_, err := b.RebuildView().VisitReceiverMutations(t.Context(), t.TempDir(), 1<<20, store_pebble.ReceiverMutationRules{
		OwnerKey: func(id, owner string) string {
			if owner == "" {
				return ""
			}
			file, _, _ := strings.Cut(id, "::")
			if i := strings.LastIndexByte(file, '/'); i >= 0 {
				return file[:i] + "\x00" + owner
			}
			return "\x00" + owner
		},
		BareCallName:    func(id string) string { return laravelSimpleName(id) },
		IsStdlibMutator: func(string) bool { return false },
	}, func(e *graph.Edge) error {
		native.AddEdge(e)
		return nil
	})
	require.NoError(t, err)
}

func TestRebuildRelationClosurePassImportReact(t *testing.T) {
	caller := closureFrameworkNode("app/site.tsx", "view", "typescript", graph.KindFunction)
	file := crossPassFileNode(caller.FilePath, caller.Language)
	imp := crossPassImport(file.ID, "../widgets/Comp.vue")
	held := crossPassFileNode("widgets/Comp.vue", "vue")
	plain := closureFrameworkNode("widgets/auth.ts", "AuthContext", "typescript", graph.KindFunction)
	context := closureFrameworkNode("lib/context/auth.ts", "Auth", "typescript", graph.KindFunction)
	other := closureFrameworkNode("lib/context/other.ts", "AuthProvider", "typescript", graph.KindFunction)
	call := crossPassCall(caller.FilePath, caller.ID, "unresolved::AuthContext")
	for _, tc := range []struct {
		name, want                            string
		cut, enabled, read, barrel, unrelated bool
	}{
		{"held import", "vue", false, true, false, false, false},
		{"barrel", "vue", false, true, false, true, false},
		{"unrelated held file", "", false, true, false, false, true},
		{"main promotes read", "vue", false, true, true, false, false},
		{"no held file", "", true, true, false, false, false},
		{"React disabled", "", false, false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chosenImport := imp
			var barrelFacts store_pebble.ParseFacts
			if tc.unrelated {
				chosenImport = crossPassImport(file.ID, "./missing")
			}
			if tc.barrel {
				chosenImport, barrelFacts = crossPassBarrelImport(file.ID)
			}
			raw := *call
			wantKind := graph.EdgeCalls
			if tc.read {
				raw.Kind = graph.EdgeReads
				wantKind = graph.EdgeReferences
			}
			facts := []store_pebble.ParseFacts{rebuildEventFacts(file.FilePath, file.Language, []*graph.Node{file, caller}, chosenImport, &raw),
				closureFrameworkFacts(plain), closureFrameworkFacts(context), closureFrameworkFacts(other)}
			if !tc.cut {
				facts = append(facts, closureFrameworkFacts(held))
			}
			if tc.barrel {
				facts = append(facts, barrelFacts)
			}
			var passes []string
			if tc.enabled {
				passes = []string{SynthReactResolve}
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, passes...), nil), facts...)
			requireFrameworkClosure(t, snap, context, tc.want)
			requireFrameworkClosure(t, snap, other, "")
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				_, err := New(native).ResolveAllContext(t.Context())
				require.NoError(t, err)
				full := includeHeld && !tc.cut && !tc.unrelated
				want := call.To
				if full {
					want = plain.ID
				}
				crossPassRequireTarget(t, native, caller.ID, wantKind, want)
				if tc.enabled {
					ResolveReactHooksContext(native)
					if !full {
						want = context.ID
					}
				}
				crossPassRequireTarget(t, native, caller.ID, wantKind, want)
			}
		})
	}
}

func TestRebuildRelationClosurePassHeldMacroUse(t *testing.T) {
	for _, tc := range []struct {
		name, macroName, callerRepo, kind, want string
		body, enabled                           bool
	}{
		{"same repo", "APPLY", "r", "function", "c", true, true},
		{"different name", "OTHER", "r", "function", "", true, true},
		{"different repo", "APPLY", "s", "function", "", true, true},
		{"object-like", "APPLY", "r", "object", "", true, true},
		{"no body", "APPLY", "r", "function", "", false, true},
		{"macro disabled", "APPLY", "r", "function", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			macro := closureFrameworkNode("r/c/apply.c", tc.macroName, "c", graph.KindMacro)
			macro.RepoPrefix = "r"
			macro.Meta = map[string]any{"macro_kind": tc.kind}
			callee := closureFrameworkNode(macro.FilePath, "handle", "c", graph.KindFunction)
			callee.RepoPrefix = macro.RepoPrefix
			caller := closureFrameworkNode(tc.callerRepo+"/go/site.go", "Site", "go", graph.KindFunction)
			caller.RepoPrefix = tc.callerRepo
			var body []*graph.Edge
			if tc.body {
				body = []*graph.Edge{crossPassCall(macro.FilePath, macro.ID, "unresolved::handle")}
			}
			call := crossPassCall(caller.FilePath, caller.ID, "unresolved::APPLY")
			facts := []store_pebble.ParseFacts{closureFrameworkFacts(caller, call),
				rebuildEventFacts(macro.FilePath, macro.Language, []*graph.Node{macro, callee}, body...)}
			var passes []string
			if tc.enabled {
				passes = []string{SynthMacroExpansion}
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, passes...), nil), facts...)
			requireFrameworkClosure(t, snap, caller, tc.want)
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				_, err := New(native).ResolveAllContext(t.Context())
				require.NoError(t, err)
				crossPassRequireTarget(t, native, caller.ID, graph.EdgeCalls, call.To)
				if tc.body && includeHeld {
					crossPassRequireTarget(t, native, macro.ID, graph.EdgeCalls, callee.ID)
				}
				if tc.enabled {
					ResolveMacroExpansionCalls(native)
				}
				want := []string{call.To}
				if includeHeld && tc.want != "" {
					want = append(want, callee.ID)
				}
				var got []string
				for _, e := range native.GetOutEdges(caller.ID) {
					if e.Kind == graph.EdgeCalls {
						got = append(got, e.To)
					}
				}
				require.ElementsMatch(t, want, got)
			}
		})
	}
}

func TestRebuildRelationClosurePassImportMacro(t *testing.T) {
	caller := closureFrameworkNode("app/site.ts", "wire", "typescript", graph.KindFunction)
	file := crossPassFileNode(caller.FilePath, caller.Language)
	imp := crossPassImport(file.ID, "../widgets/Comp.vue")
	held := crossPassFileNode("widgets/Comp.vue", "vue")
	plain := closureFrameworkNode("widgets/apply.ts", "APPLY", "typescript", graph.KindFunction)
	macro := closureFrameworkNode("macros/apply.ts", "APPLY", "c", graph.KindMacro)
	macro.Meta = map[string]any{"macro_kind": "function"}
	callee := closureFrameworkNode("body/handler.go", "Handle", "go", graph.KindFunction)
	body := crossPassCall(macro.FilePath, macro.ID, callee.ID)
	call := crossPassCall(caller.FilePath, caller.ID, "unresolved::APPLY")
	for _, tc := range []struct {
		name, want                                  string
		cut, enabled, mainWinner, barrel, unrelated bool
	}{
		{"held import", "vue", false, true, false, false, false},
		{"barrel", "vue", false, true, false, true, false},
		{"unrelated held file", "", false, true, false, false, true},
		{"held main winner", "html", false, true, true, false, false},
		{"no held file", "", true, true, false, false, false},
		{"macro disabled", "", false, false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chosenImport := imp
			var barrelFacts store_pebble.ParseFacts
			if tc.unrelated {
				chosenImport = crossPassImport(file.ID, "./missing")
			}
			if tc.barrel {
				chosenImport, barrelFacts = crossPassBarrelImport(file.ID)
			}
			// A selected receipt keeps the function-like macro and its body
			// on both sides. Stock C custody is tested separately above.
			facts := []store_pebble.ParseFacts{rebuildEventFacts(file.FilePath, file.Language, []*graph.Node{file, caller}, chosenImport, call),
				closureFrameworkFacts(callee), rebuildEventFacts(macro.FilePath, "typescript", []*graph.Node{macro}, body)}
			winner := plain
			if tc.mainWinner {
				winner = closureFrameworkNode("app/inline.html", "APPLY", "javascript", graph.KindFunction)
				winner.ID = winner.FilePath + "#script:1::" + winner.Name
				facts = append(facts, rebuildEventFacts(winner.FilePath, "html", []*graph.Node{winner}))
			} else {
				facts = append(facts, closureFrameworkFacts(plain))
				if !tc.cut {
					facts = append(facts, closureFrameworkFacts(held))
				}
			}
			if tc.barrel {
				facts = append(facts, barrelFacts)
			}
			var passes []string
			if tc.enabled {
				passes = []string{SynthMacroExpansion}
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, passes...), nil), facts...)
			requireFrameworkClosure(t, snap, callee, tc.want)
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				_, err := New(native).ResolveAllContext(t.Context())
				require.NoError(t, err)
				full := includeHeld && !tc.cut && !tc.unrelated
				want := call.To
				if full {
					want = winner.ID
				}
				crossPassRequireTarget(t, native, caller.ID, graph.EdgeCalls, want)
				if tc.enabled {
					ResolveMacroExpansionCalls(native)
				}
				var expanded []*graph.Edge
				for _, e := range native.GetOutEdges(caller.ID) {
					if e.Kind == graph.EdgeCalls && e.Meta["via"] == macroExpansionVia {
						expanded = append(expanded, e)
					}
				}
				if tc.enabled && !full {
					require.Len(t, expanded, 1)
					require.Equal(t, callee.ID, expanded[0].To)
					require.Equal(t, call.Line, expanded[0].Line)
				} else {
					require.Empty(t, expanded)
				}
			}
		})
	}
}
func TestRebuildRelationClosurePassImportExpress(t *testing.T) {
	caller := closureFrameworkNode("app/routes.ts", "route", "typescript", graph.KindFunction)
	file := crossPassFileNode(caller.FilePath, caller.Language)
	imp := crossPassImport(file.ID, "../widgets/Comp.vue")
	held := crossPassFileNode("widgets/Comp.vue", "vue")
	plain := closureFrameworkNode("widgets/auth.ts", "authMiddleware", "typescript", graph.KindFunction)
	handler := closureFrameworkNode("lib/middleware/auth.ts", "auth", "typescript", graph.KindFunction)
	other := closureFrameworkNode("lib/middleware/other.ts", "other", "typescript", graph.KindFunction)
	call := crossPassCall(caller.FilePath, caller.ID, "unresolved::authMiddleware")
	call.Meta = map[string]any{"express_handler_ref": true, "express_ref_name": "authMiddleware"}
	for _, tc := range []struct {
		name, want                             string
		cut, enabled, barrel, unrelated, react bool
	}{
		{"held import", "vue", false, true, false, false, false},
		{"React and Express", "vue", false, true, false, false, true},
		{"barrel", "vue", false, true, true, false, false},
		{"unrelated held file", "", false, true, false, true, false},
		{"no held file", "", true, true, false, false, false},
		{"Express disabled", "", false, false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chosenImport := imp
			if tc.unrelated {
				chosenImport = crossPassImport(file.ID, "./missing")
			}
			barrel := crossPassFileNode("barrel/index.ts", "typescript")
			if tc.barrel {
				chosenImport = crossPassImport(file.ID, "../barrel/index.ts")
			}
			facts := []store_pebble.ParseFacts{rebuildEventFacts(file.FilePath, file.Language, []*graph.Node{file, caller}, chosenImport, call),
				closureFrameworkFacts(plain), closureFrameworkFacts(handler), closureFrameworkFacts(other)}
			if !tc.cut {
				facts = append(facts, closureFrameworkFacts(held))
			}
			if tc.barrel {
				export := crossPassImport(barrel.ID, "../widgets/Comp.vue")
				export.Kind = graph.EdgeReExports
				facts = append(facts, closureFrameworkFacts(barrel, export))
			}
			var passes []string
			if tc.enabled {
				passes = []string{SynthExpressResolve}
			}
			if tc.react {
				passes = append(passes, SynthReactResolve)
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, passes...), nil), facts...)
			requireFrameworkClosure(t, snap, handler, tc.want)
			requireFrameworkClosure(t, snap, other, "")
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				_, err := New(native).ResolveAllContext(t.Context())
				require.NoError(t, err)
				full := includeHeld && !tc.cut && !tc.unrelated
				want := call.To
				if full {
					want = plain.ID
				}
				crossPassRequireTarget(t, native, caller.ID, graph.EdgeCalls, want)
				if tc.enabled {
					ResolveExpressHandlers(native)
					if !full {
						want = handler.ID
					}
				}
				crossPassRequireTarget(t, native, caller.ID, graph.EdgeCalls, want)
			}
		})
	}
}

func TestRebuildRelationClosurePassReactRenderedChild(t *testing.T) {
	for _, tc := range []struct {
		rawName, want string
	}{
		{"AuthProvider", "html"},
		{"Ordinary", ""},
	} {
		t.Run(tc.rawName, func(t *testing.T) {
			caller := closureFrameworkNode("app/site.tsx", "view", "typescript", graph.KindFunction)
			held := closureFrameworkNode("widgets/comp.html", tc.rawName, "javascript", graph.KindFunction)
			held.ID = held.FilePath + "#script:1::" + held.Name
			provider := closureFrameworkNode("lib/providers/auth.ts", "Auth", "typescript", graph.KindFunction)
			render := &graph.Edge{From: caller.ID, To: "unresolved::" + tc.rawName, Kind: graph.EdgeRendersChild, FilePath: caller.FilePath}
			facts := []store_pebble.ParseFacts{closureFrameworkFacts(caller, render), closureFrameworkFacts(provider),
				rebuildEventFacts(held.FilePath, "html", []*graph.Node{held})}
			selection := crossPassSelection(t, SynthReactResolve)
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(selection, nil), facts...)
			requireFrameworkClosure(t, snap, provider, tc.want)
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				_, err := New(native).ResolveAllContext(t.Context())
				require.NoError(t, err)
				want := render.To
				if includeHeld {
					want = held.ID
				}
				crossPassRequireTarget(t, native, caller.ID, graph.EdgeRendersChild, want)
				ResolveReactHooksContext(native)
				if !includeHeld && tc.want != "" {
					want = provider.ID
				}
				crossPassRequireTarget(t, native, caller.ID, graph.EdgeRendersChild, want)
			}
		})
	}
}

func TestRebuildRelationClosurePassMacroBodyWinner(t *testing.T) {
	macro := closureFrameworkNode("app/defs.ts", "APPLY", "typescript", graph.KindMacro)
	macro.Meta = map[string]any{"macro_kind": "function"}
	file := crossPassFileNode(macro.FilePath, macro.Language)
	imp := crossPassImport(file.ID, "../widgets/Comp.vue")
	held := crossPassFileNode("widgets/Comp.vue", "vue")
	target := closureFrameworkNode("widgets/handle.ts", "Handle", "typescript", graph.KindFunction)
	body := crossPassCall(macro.FilePath, macro.ID, "unresolved::Handle")
	// A bare unresolved use is itself a guard candidate, even with Macro
	// disabled. Use native direct macro IDs to isolate the body-to-use join.
	caller := closureFrameworkNode("consumer/use.go", "Use", "go", graph.KindFunction)
	use := crossPassCall(caller.FilePath, caller.ID, macro.ID)
	otherMacro := closureFrameworkNode(file.FilePath, "OTHER", file.Language, graph.KindMacro)
	otherMacro.Meta = map[string]any{"macro_kind": "function"}
	otherBody := crossPassCall(file.FilePath, otherMacro.ID, target.ID)
	wrong := closureFrameworkNode("consumer/other.go", "UseOther", "go", graph.KindFunction)
	wrongUse := crossPassCall(wrong.FilePath, wrong.ID, otherMacro.ID)
	facts := []store_pebble.ParseFacts{
		rebuildEventFacts(file.FilePath, file.Language, []*graph.Node{file, macro, otherMacro}, imp, body, otherBody),
		closureFrameworkFacts(held), closureFrameworkFacts(target), closureFrameworkFacts(caller, use), closureFrameworkFacts(wrong, wrongUse),
	}
	for _, enabled := range []bool{false, true} {
		var passes []string
		wantLabel := ""
		if enabled {
			passes = []string{SynthMacroExpansion}
			wantLabel = "vue"
		}
		snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, passes...), nil), facts...)
		requireFrameworkClosure(t, snap, caller, wantLabel)
		requireFrameworkClosure(t, snap, wrong, "")
		for _, includeHeld := range []bool{false, true} {
			native := crossPassNative(facts, includeHeld)
			_, err := New(native).ResolveAllContext(t.Context())
			require.NoError(t, err)
			want := body.To
			if includeHeld {
				want = target.ID
			}
			crossPassRequireTarget(t, native, macro.ID, graph.EdgeCalls, want)
			if enabled {
				ResolveMacroExpansionCalls(native)
			}
			var got []string
			for _, e := range native.GetOutEdges(caller.ID) {
				if e.Meta["via"] == macroExpansionVia {
					got = append(got, e.To)
				}
			}
			if enabled {
				require.Equal(t, []string{want}, got)
			} else {
				require.Empty(t, got)
			}
		}
	}
}

func TestRebuildRelationClosurePassRTKHook(t *testing.T) {
	for _, tc := range []struct {
		name, want                           string
		enabled, react, unrelated, generated bool
		foreign, tagged, differentName       bool
	}{
		{"RTK only", "vue", true, false, false, true, false, false, false},
		{"React and RTK", "vue", true, true, false, true, false, false, false},
		{"different import", "", true, true, true, true, false, false, false},
		{"RTK disabled", "", false, true, false, true, false, false, false},
		{"other workspace", "", true, true, false, true, true, false, false},
		{"not generated", "", true, true, false, false, false, false, false},
		{"tagged carrier", "", true, true, false, true, false, true, false},
		{"different name", "", true, true, false, true, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := closureFrameworkNode("app/site.ts", "component", "typescript", graph.KindFunction)
			file := crossPassFileNode(caller.FilePath, caller.Language)
			imp := crossPassImport(file.ID, "../a-widgets/Comp.vue")
			if tc.unrelated {
				imp = crossPassImport(file.ID, "./missing")
			}
			held := crossPassFileNode("a-widgets/Comp.vue", "vue")
			// RTK uses exact names. Avoid a React-shaped name so the combined
			// selection tests the RTK projection rather than the React join.
			winner := closureFrameworkNode("a-widgets/ordinary.ts", "fetchQuery", "typescript", graph.KindFunction)
			// The Go hook isolates the RTK projection from the web guard join.
			hookName := winner.Name
			if tc.differentName {
				hookName = "fetchOtherQuery"
			}
			hook := closureFrameworkNode("z-query/api.go", hookName, "go", graph.KindFunction)
			hook.Meta = map[string]any{"rtk_generated_hook": tc.generated}
			if tc.foreign {
				hook.WorkspaceID = "foreign"
			}
			endpoint := closureFrameworkNode(hook.FilePath, "get", "typescript", graph.KindFunction)
			endpoint.Meta = map[string]any{"rtk_endpoint": "get"}
			// A bare unresolved carrier would label the hook file through
			// GuardScope. RTK re-elects tagged carriers even when settled.
			carrier := crossPassCall(hook.FilePath, hook.ID, endpoint.ID)
			carrier.Meta = map[string]any{"via": rtkQueryVia, "rtk_endpoint": "get"}
			call := crossPassCall(caller.FilePath, caller.ID, "unresolved::"+winner.Name)
			if tc.tagged {
				call.Meta = map[string]any{"via": rtkQueryVia, "rtk_endpoint": winner.Name}
			}
			facts := []store_pebble.ParseFacts{rebuildEventFacts(file.FilePath, file.Language, []*graph.Node{file, caller}, imp, call),
				closureFrameworkFacts(held), closureFrameworkFacts(winner),
				rebuildEventFacts(hook.FilePath, hook.Language, []*graph.Node{hook, endpoint}, carrier)}
			var passes []string
			if tc.enabled {
				passes = append(passes, SynthRTKQuery)
			}
			if tc.react {
				passes = append(passes, SynthReactResolve)
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, passes...), nil), facts...)
			requireFrameworkClosure(t, snap, hook, tc.want)
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				_, err := New(native).ResolveAllContext(t.Context())
				require.NoError(t, err)
				want := call.To
				if includeHeld && !tc.unrelated {
					want = winner.ID
				}
				crossPassRequireTarget(t, native, caller.ID, graph.EdgeCalls, want)
				if tc.enabled {
					ResolveRTKQueryCalls(native)
					if tc.tagged {
						want = "unresolved::*." + winner.Name
					} else if want == call.To && tc.generated && !tc.foreign && !tc.differentName {
						want = hook.ID
					}
				}
				crossPassRequireTarget(t, native, caller.ID, graph.EdgeCalls, want)
			}
		})
	}
}

func TestRebuildRelationClosurePassExpressMember(t *testing.T) {
	caller := closureFrameworkNode("app/routes.ts", "route", "typescript", graph.KindFunction)
	file := crossPassFileNode(caller.FilePath, caller.Language)
	imp := crossPassImport(file.ID, "../widgets/Comp.vue")
	held := crossPassFileNode("widgets/Comp.vue", "vue")
	ordinary := closureFrameworkNode("widgets/plain.ts", "list", "typescript", graph.KindFunction)
	class := closureFrameworkNode("lib/controllers/user.ts", "UserController", "typescript", graph.KindType)
	// Separate method files isolate the class/member key from the class key.
	method := closureFrameworkNode("lib/controllers/list.go", "list", "go", graph.KindMethod)
	other := closureFrameworkNode("lib/controllers/remove.go", "remove", "go", graph.KindMethod)
	member := func(n *graph.Node) *graph.Edge {
		return &graph.Edge{From: n.ID, To: class.ID, Kind: graph.EdgeMemberOf, FilePath: n.FilePath}
	}
	call := crossPassCall(caller.FilePath, caller.ID, "unresolved::list")
	call.Meta = map[string]any{"express_handler_ref": true, "express_ref_class": class.Name, "express_ref_method": method.Name}
	facts := []store_pebble.ParseFacts{rebuildEventFacts(file.FilePath, file.Language, []*graph.Node{file, caller}, imp, call),
		closureFrameworkFacts(held), closureFrameworkFacts(ordinary), closureFrameworkFacts(class),
		closureFrameworkFacts(method, member(method)), closureFrameworkFacts(other, member(other))}
	snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, SynthReactResolve, SynthExpressResolve), nil), facts...)
	requireFrameworkClosure(t, snap, class, "vue")
	requireFrameworkClosure(t, snap, method, "vue")
	requireFrameworkClosure(t, snap, other, "")
	for _, includeHeld := range []bool{false, true} {
		native := crossPassNative(facts, includeHeld)
		_, err := New(native).ResolveAllContext(t.Context())
		require.NoError(t, err)
		before, after := call.To, method.ID
		if includeHeld {
			before, after = ordinary.ID, ordinary.ID
		}
		crossPassRequireTarget(t, native, caller.ID, graph.EdgeCalls, before)
		ResolveExpressHandlers(native)
		crossPassRequireTarget(t, native, caller.ID, graph.EdgeCalls, after)
	}
}

func TestRebuildRelationClosurePassImportFactoryRead(t *testing.T) {
	caller := closureFrameworkNode("app/site.ts", "wire", "typescript", graph.KindFunction)
	file := crossPassFileNode(caller.FilePath, caller.Language)
	held := crossPassFileNode("widgets/Comp.vue", "vue")
	web := closureFrameworkNode("widgets/w.ts", "Run", "typescript", graph.KindMethod)
	web.Meta = map[string]any{"receiver": "Widget"}
	seed := closureFrameworkNode("factory/make.go", "Make", "go", graph.KindFunction)
	seed.Meta = map[string]any{"return_type": "Base"}
	next := closureFrameworkNode("factory/next.go", "Next", "go", graph.KindMethod)
	next.Meta = map[string]any{"receiver": "Base", "return_type": "Final"}
	run := closureFrameworkNode("factory/run.go", "Run", "go", graph.KindMethod)
	run.Meta = map[string]any{"receiver": "Final"}
	other := closureFrameworkNode("factory/other.go", "Other", "go", graph.KindMethod)
	other.Meta = map[string]any{"receiver": "Final"}
	raw := &graph.Edge{From: caller.ID, To: "unresolved::*.Run", Kind: graph.EdgeReads, FilePath: caller.FilePath, Line: 4,
		Meta: map[string]any{"receiver_expr": "Make().Next()"}}
	facts := []store_pebble.ParseFacts{
		rebuildEventFacts(file.FilePath, file.Language, []*graph.Node{file, caller}, crossPassImport(file.ID, "../widgets/Comp.vue"), raw),
		closureFrameworkFacts(held), closureFrameworkFacts(web), closureFrameworkFacts(seed), closureFrameworkFacts(next),
		closureFrameworkFacts(run), closureFrameworkFacts(other),
	}
	snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, SynthFactoryChain), nil), facts...)
	// The Go terminal cannot get a main/guard vote from this TypeScript read.
	requireFrameworkClosure(t, snap, run, "vue")
	requireFrameworkClosure(t, snap, other, "")
	for _, includeHeld := range []bool{false, true} {
		native := crossPassNative(facts, includeHeld)
		_, err := New(native).ResolveAllContext(t.Context())
		require.NoError(t, err)
		before, after := raw.To, run.ID
		if includeHeld {
			crossPassRequireTarget(t, native, file.ID, graph.EdgeImports, held.ID)
			before, after = web.ID, web.ID
		}
		crossPassRequireTarget(t, native, caller.ID, graph.EdgeReferences, before)
		ResolveFactoryChains(native)
		crossPassRequireTarget(t, native, caller.ID, graph.EdgeReferences, after)
	}
}

func TestRebuildRelationClosurePassImportObserverRead(t *testing.T) {
	for _, tc := range []struct {
		name, want       string
		barrel, nonGuard bool
	}{
		{"direct import", "vue", false, false},
		{"barrel", "vue", true, false},
		{"non-guard extern read", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := closureFrameworkNode("bus/reg.ts", "subscribe", "typescript", graph.KindFunction)
			disp := closureFrameworkNode("bus/dispatch.ts", "notify", "typescript", graph.KindFunction)
			field := closureFrameworkNode("bus/field.ts", "callbacks", "typescript", graph.KindField)
			cb := closureFrameworkNode("widgets/handler.ts", "handle", "typescript", graph.KindFunction)
			caller := closureFrameworkNode("app/wire.ts", "wire", "typescript", graph.KindFunction)
			file := crossPassFileNode(caller.FilePath, caller.Language)
			held := crossPassFileNode("widgets/Comp.vue", "vue")
			access := func(n *graph.Node) *graph.Edge {
				return &graph.Edge{From: n.ID, To: field.ID, Kind: graph.EdgeAccessesField, FilePath: n.FilePath}
			}
			imp := crossPassImport(file.ID, "../widgets/Comp.vue")
			var barrelFacts store_pebble.ParseFacts
			if tc.barrel {
				imp, barrelFacts = crossPassBarrelImport(file.ID)
			}
			call := crossPassCall(caller.FilePath, caller.ID, reg.ID)
			read := &graph.Edge{From: caller.ID, To: "unresolved::handle", Kind: graph.EdgeReads, FilePath: caller.FilePath, Line: call.Line}
			if tc.nonGuard {
				read.To = "unresolved::extern::widgets::handle"
			}
			facts := []store_pebble.ParseFacts{
				rebuildEventFacts(file.FilePath, file.Language, []*graph.Node{file, caller}, imp, call, read),
				closureFrameworkFacts(reg, access(reg)), closureFrameworkFacts(disp, access(disp)),
				closureFrameworkFacts(field), closureFrameworkFacts(cb), closureFrameworkFacts(held),
			}
			if tc.barrel {
				facts = append(facts, barrelFacts)
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, SynthObserverChannel), nil), facts...)
			requireFrameworkClosure(t, snap, caller, "vue")
			// The callback itself can get a main/guard label; the dispatcher
			// has a different name and file and needs the observer site route.
			requireFrameworkClosure(t, snap, disp, tc.want)
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				_, err := New(native).ResolveAllContext(t.Context())
				require.NoError(t, err)
				if includeHeld {
					if tc.barrel {
						barrel := barrelFacts.File.FilePath
						crossPassRequireTarget(t, native, file.ID, graph.EdgeImports, barrel)
						crossPassRequireTarget(t, native, barrel, graph.EdgeReExports, held.ID)
					} else {
						crossPassRequireTarget(t, native, file.ID, graph.EdgeImports, held.ID)
					}
				}
				kind, want := graph.EdgeReferences, read.To
				if tc.nonGuard {
					kind, want = graph.EdgeReads, cb.ID
				} else if includeHeld {
					want = cb.ID
				}
				crossPassRequireTarget(t, native, caller.ID, graph.EdgeCalls, reg.ID)
				crossPassRequireTarget(t, native, caller.ID, kind, want)
				ResolveObserverChannelCalls(native)
				if includeHeld || tc.nonGuard {
					crossPassRequireTarget(t, native, disp.ID, graph.EdgeCalls, cb.ID)
					require.NotNil(t, observerChannelEdgeBetween(native, disp.ID, cb.ID))
				} else {
					require.Nil(t, observerChannelEdgeBetween(native, disp.ID, cb.ID))
				}
			}
		})
	}
}

func TestRebuildRelationClosurePassImportResolvedMutation(t *testing.T) {
	caller := closureFrameworkNode("app/update.ts", "update", "typescript", graph.KindMethod)
	callee := closureFrameworkNode("app/helper.ts", "stash", "typescript", graph.KindMethod)
	field := closureFrameworkNode("app/state.ts", "entries", "typescript", graph.KindField)
	for _, n := range []*graph.Node{caller, callee, field} {
		n.Meta = map[string]any{"receiver": "Queue"}
	}
	file := crossPassFileNode(caller.FilePath, caller.Language)
	held := crossPassFileNode("widgets/Comp.vue", "vue")
	call := crossPassCall(caller.FilePath, caller.ID, callee.ID)
	call.Meta = map[string]any{"recv_self": true}
	write := &graph.Edge{From: callee.ID, To: field.ID, Kind: graph.EdgeWrites, FilePath: callee.FilePath, Line: 4}
	facts := []store_pebble.ParseFacts{
		rebuildEventFacts(file.FilePath, file.Language, []*graph.Node{file, caller}, crossPassImport(file.ID, "../widgets/Comp.vue"), call),
		closureFrameworkFacts(callee, write), closureFrameworkFacts(field), closureFrameworkFacts(held),
	}
	// Mutation is unconditional; disabling frameworks excludes other binders.
	snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t), nil), facts...)
	requireFrameworkClosure(t, snap, caller, "vue")
	requireFrameworkClosure(t, snap, field, "")
	for _, includeHeld := range []bool{false, true} {
		native := crossPassNative(facts, includeHeld)
		_, err := New(native).ResolveAllContext(t.Context())
		require.NoError(t, err)
		if includeHeld {
			crossPassRequireTarget(t, native, file.ID, graph.EdgeImports, held.ID)
		}
		crossPassRequireTarget(t, native, caller.ID, graph.EdgeCalls, callee.ID)
		crossPassAddReceiverMutations(t, native)
		crossPassRequireTarget(t, native, caller.ID, graph.EdgeAccessesField, field.ID)
	}
}

func TestRebuildRelationClosurePassHeldMacroUseBody(t *testing.T) {
	macro := closureFrameworkNode("defs/macros.ts", "APPLY", "go", graph.KindMacro)
	macro.Meta = map[string]any{"macro_kind": macroFunctionKindMeta}
	target := closureFrameworkNode("defs/handle.go", "Handle", "go", graph.KindFunction)
	other := closureFrameworkNode("targets/other.go", "Other", "go", graph.KindFunction)
	held := closureFrameworkNode("legacy/use.c", "apply", "c", graph.KindFunction)
	use := crossPassCall(held.FilePath, held.ID, "unresolved::APPLY")
	for _, tc := range []struct {
		name, want          string
		enabled, unresolved bool
	}{
		{"settled body", "c", true, false},
		{"main settles body", "c", true, true},
		{"macro disabled", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var passes []string
			if tc.enabled {
				passes = []string{SynthMacroExpansion}
			}
			body := crossPassCall(macro.FilePath, macro.ID, target.ID)
			if tc.unresolved {
				body.To = "unresolved::" + target.Name
			}
			facts := []store_pebble.ParseFacts{closureFrameworkFacts(macro, body), closureFrameworkFacts(target),
				closureFrameworkFacts(other), closureFrameworkFacts(held, use)}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, passes...), nil), facts...)
			requireFrameworkClosure(t, snap, target, tc.want)
			requireFrameworkClosure(t, snap, other, "")
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				_, err := New(native).ResolveAllContext(t.Context())
				require.NoError(t, err)
				crossPassRequireTarget(t, native, macro.ID, graph.EdgeCalls, target.ID)
				if tc.enabled {
					ResolveMacroExpansionCalls(native)
				}
				var expanded []string
				for _, e := range native.GetInEdges(target.ID) {
					if e.Meta["via"] == macroExpansionVia {
						expanded = append(expanded, e.From)
					}
				}
				if includeHeld && tc.enabled {
					require.Equal(t, []string{held.ID}, expanded)
				} else {
					require.Empty(t, expanded)
				}
			}
		})
	}
}

func TestRebuildRelationClosurePassMacroBodyMainWinner(t *testing.T) {
	macro := closureFrameworkNode("app/defs.ts", "APPLY", "typescript", graph.KindMacro)
	macro.Meta = map[string]any{"macro_kind": macroFunctionKindMeta}
	held := closureFrameworkNode("app/handle.html", "Handle", "javascript", graph.KindFunction)
	held.ID = held.FilePath + "#script:1::" + held.Name
	body := crossPassCall(macro.FilePath, macro.ID, "unresolved::Handle")
	caller := closureFrameworkNode("consumer/use.go", "Use", "go", graph.KindFunction)
	use := crossPassCall(caller.FilePath, caller.ID, "unresolved::APPLY")
	wrong := closureFrameworkNode("consumer/other.go", "UseOther", "go", graph.KindFunction)
	wrongUse := crossPassCall(wrong.FilePath, wrong.ID, "unresolved::OTHER")
	facts := []store_pebble.ParseFacts{closureFrameworkFacts(macro, body),
		rebuildEventFacts(held.FilePath, "html", []*graph.Node{held}), closureFrameworkFacts(caller, use), closureFrameworkFacts(wrong, wrongUse)}
	for _, tc := range []struct {
		name, want string
		enabled    bool
	}{
		{"macro enabled", "html", true},
		{"macro disabled", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var passes []string
			if tc.enabled {
				passes = []string{SynthMacroExpansion}
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, passes...), nil), facts...)
			requireFrameworkClosure(t, snap, caller, tc.want)
			requireFrameworkClosure(t, snap, wrong, "")
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				_, err := New(native).ResolveAllContext(t.Context())
				require.NoError(t, err)
				want := body.To
				if includeHeld {
					want = held.ID
				}
				crossPassRequireTarget(t, native, macro.ID, graph.EdgeCalls, want)
				crossPassRequireTarget(t, native, caller.ID, graph.EdgeCalls, use.To)
				if tc.enabled {
					ResolveMacroExpansionCalls(native)
				}
				var expanded []string
				for _, e := range native.GetOutEdges(caller.ID) {
					if e.Meta["via"] == macroExpansionVia {
						expanded = append(expanded, e.To)
					}
				}
				if tc.enabled {
					require.Equal(t, []string{want}, expanded)
				} else {
					require.Empty(t, expanded)
				}
			}
		})
	}
}

func TestRebuildRelationClosurePassTemporalGuardIncoming(t *testing.T) {
	for _, tc := range []struct {
		name, heldType, want, importSpec       string
		wrappers                               int
		enabled, alias, forward, tagged, scope bool
		separateRoot, noParams                 bool
	}{
		{name: "direct registered name", heldType: "TB", want: "python", wrappers: 2, enabled: true},
		{name: "registered alias", heldType: "TB", want: "python", wrappers: 2, enabled: true, alias: true},
		{name: "unstamped forwarding wrapper", heldType: "TB", want: "python", wrappers: 2, enabled: true, forward: true},
		{name: "two unstamped forwarding wrappers", heldType: "TB", want: "python", wrappers: 2, enabled: true, separateRoot: true},
		{name: "tagged incoming call", heldType: "TB", want: "python", wrappers: 2, enabled: true, tagged: true},
		{name: "held import only", want: "python", wrappers: 2, enabled: true, scope: true},
		{name: "directory fallback import", want: "python", importSpec: "example.com/missing/wrappers", wrappers: 2, enabled: true},
		{name: "directory fallback alias", want: "python", importSpec: "example.com/missing/wrappers", wrappers: 2, enabled: true, alias: true},
		{name: "different import directory", importSpec: "example.com/missing/unrelated", wrappers: 2, enabled: true},
		{name: "same-name callables without parameters", heldType: "TB", enabled: true, noParams: true},
		{name: "one wrapper, same output", heldType: "TB", wrappers: 1, enabled: true},
		{name: "no live Temporal stamps", heldType: "TB", enabled: true, alias: true},
		{name: "unrelated held type", heldType: "Other", wrappers: 2, enabled: true},
		{name: "Temporal disabled", heldType: "TB", wrappers: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := closureFrameworkNode("app/use.go", "Use", "go", graph.KindFunction)
			file := crossPassFileNode(caller.FilePath, caller.Language)
			callee := "Log"
			if tc.tagged {
				callee = "ExecuteWorkflow"
			}
			method := closureFrameworkNode("internal/wrappers/method.go", callee, "go", graph.KindMethod)
			method.Meta = map[string]any{"receiver": "Runner"}
			free := closureFrameworkNode("internal/wrappers/free.go", callee, "go", graph.KindFunction)
			first := closureFrameworkNode("handlers/first.go", "FirstActivity", "go", graph.KindFunction)
			secondName, secondArg := "Second", "Second"
			if tc.alias {
				secondName, secondArg = "SecondActivity", "SecondAlias"
			}
			second := closureFrameworkNode("handlers/second.go", secondName, "go", graph.KindFunction)
			register := closureFrameworkNode("worker/register.go", "Register", "go", graph.KindFunction)
			reg := crossPassCall(register.FilePath, register.ID, "unresolved::extern::go.temporal.io/sdk/worker::RegisterActivity")
			reg.Meta = map[string]any{"via": "temporal.register", "temporal_kind": "activity", "temporal_name": second.Name, "temporal_registered_name": secondArg}
			held := closureFrameworkNode("legacy/type.py", tc.heldType, "python", graph.KindType)
			call := crossPassCall(caller.FilePath, caller.ID, "unresolved::*."+callee)
			call.Meta = map[string]any{"callee": callee, "receiver_type": "TB", "arg_names": []string{first.Name, secondArg}}
			if tc.tagged {
				call.Meta["via"] = "temporal.start"
				call.Meta["temporal_kind"] = "workflow"
				call.Meta["temporal_name"] = secondArg
			}
			wrapperFacts := func(n *graph.Node, pos int, enabled bool) store_pebble.ParseFacts {
				if !enabled {
					return closureFrameworkFacts(n)
				}
				if n.Meta == nil {
					n.Meta = map[string]any{}
				}
				param := &graph.Node{ID: n.ID + "#param:name", Name: "name", Kind: graph.KindParam,
					Language: n.Language, FilePath: n.FilePath, Meta: map[string]any{"position": pos}}
				n.Meta["temporal_wrapper_kind"] = "activity"
				n.Meta["temporal_wrapper_param"] = param.Name
				stub := rebuildTemporalOracleStub(n.FilePath, n.ID, param.Name)
				stub.Meta["temporal_name_param"] = param.Name
				return rebuildEventFacts(n.FilePath, n.Language, []*graph.Node{n, param}, stub)
			}
			forwardFacts := func(n, root *graph.Node, pos int) store_pebble.ParseFacts {
				// Native discovers the wrapper in the next round through its
				// forwarded parameter, without an extractor wrapper stamp.
				param := &graph.Node{ID: n.ID + "#param:name", Name: "name", Kind: graph.KindParam,
					Language: n.Language, FilePath: n.FilePath, Meta: map[string]any{"position": pos}}
				forward := crossPassCall(n.FilePath, n.ID, root.ID)
				forward.Meta = map[string]any{"callee": root.Name, "arg_names": []string{param.Name}}
				return rebuildEventFacts(n.FilePath, n.Language, []*graph.Node{n, param}, forward)
			}
			root := closureFrameworkNode("engine/root.go", "Exec", "go", graph.KindFunction)
			methodFacts := wrapperFacts(method, 0, tc.wrappers >= 1 && !tc.separateRoot)
			if tc.separateRoot {
				methodFacts = forwardFacts(method, root, 0)
			}
			methodFile := crossPassFileNode(method.FilePath, method.Language)
			methodFacts = rebuildEventFacts(method.FilePath, method.Language, append(methodFacts.Nodes, methodFile), methodFacts.Edges...)
			callerEdges := []*graph.Edge{call}
			if tc.importSpec != "" {
				callerEdges = append(callerEdges, crossPassImport(file.ID, tc.importSpec))
			}
			facts := []store_pebble.ParseFacts{rebuildEventFacts(file.FilePath, file.Language, []*graph.Node{file, caller}, callerEdges...),
				methodFacts, closureFrameworkFacts(first), closureFrameworkFacts(second)}
			if tc.separateRoot || tc.noParams {
				facts = append(facts, wrapperFacts(root, 0, true))
			}
			if tc.wrappers == 2 || tc.wrappers == 0 {
				freeFacts := wrapperFacts(free, 1, tc.wrappers == 2 && !tc.forward && !tc.separateRoot)
				switch {
				case tc.separateRoot:
					freeFacts = forwardFacts(free, root, 1)
				case tc.forward:
					freeFacts = forwardFacts(free, method, 1)
				}
				facts = append(facts, freeFacts)
			}
			heldImportFile := crossPassFileNode("internal/wrappers/fallback.py", "python")
			switch {
			case tc.scope:
				// A held first recorder imports on behalf of the retained caller.
				heldFile := crossPassFileNode("legacy/recorder.py", "python")
				imp := &graph.Edge{From: file.ID, To: methodFile.ID, Kind: graph.EdgeImports, FilePath: heldFile.FilePath}
				facts = append(facts, closureFrameworkFacts(heldFile, imp))
			case tc.importSpec != "":
				// A held file declaration only: no held import or receiver type
				// can seed an initial GuardScope or a receiver key.
				facts = append(facts, closureFrameworkFacts(heldImportFile))
			default:
				facts = append(facts, closureFrameworkFacts(held))
			}
			if tc.wrappers > 0 {
				facts = append(facts, closureFrameworkFacts(register, reg))
			}
			var passes []string
			if tc.enabled {
				passes = []string{SynthTemporalStub}
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(crossPassSelection(t, passes...), nil), facts...)
			requireFrameworkClosure(t, snap, second, tc.want)
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				r := New(native)
				if tc.importSpec != "" {
					r.SetGoPackageOwnership(func(q GoImportCandidate) GoPackageOwnershipResult {
						if q.ImportPath == tc.importSpec && q.ImporterFilePath == file.FilePath && q.CandidateFilePath == methodFile.FilePath {
							return GoPackageOwnershipDifferent
						}
						return GoPackageOwnershipUnknown
					})
				}
				_, err := r.ResolveAllContext(t.Context())
				require.NoError(t, err)
				importHit := includeHeld && tc.importSpec == "example.com/missing/wrappers"
				if tc.importSpec != "" {
					wantImport := "external::" + tc.importSpec
					if importHit {
						wantImport = heldImportFile.ID
					}
					crossPassRequireTarget(t, native, file.ID, graph.EdgeImports, wantImport)
				}
				keep := importHit || includeHeld && (tc.heldType == "TB" || tc.scope)
				target := call.To
				if keep {
					target = method.ID
				}
				crossPassRequireTarget(t, native, caller.ID, graph.EdgeCalls, target)
				if tc.enabled {
					ResolveTemporalCalls(native)
				}
				var got, want []string
				for _, e := range native.GetOutEdges(caller.ID) {
					if e.Meta["via"] == "temporal.stub" {
						got = append(got, e.To)
					}
				}
				if tc.enabled && tc.wrappers >= 1 {
					want = append(want, first.ID)
					if tc.wrappers == 2 && !keep {
						want = append(want, second.ID)
					}
				}
				require.ElementsMatch(t, want, got)
			}
		})
	}
}
