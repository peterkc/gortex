package resolver

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// Exercise the real projection, joins, restore and serving coverage check.
func sealFrameworkClosure(t *testing.T, rules store_pebble.RebuildRelationClosureRules, facts ...store_pebble.ParseFacts) *store_pebble.Snapshot {
	t.Helper()
	return sealFrameworkClosureWithLink(t, rules, nil, facts...)
}

func sealFrameworkClosureWithLink(t *testing.T, rules store_pebble.RebuildRelationClosureRules,
	link func(*store_pebble.BuildStore), facts ...store_pebble.ParseFacts,
) *store_pebble.Snapshot {
	t.Helper()
	ctx := t.Context()
	b, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "build"), store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	const incarnation = "0198abcd-0123-7abc-8def-0123456789ab"
	head, err := store_pebble.OpenHead(filepath.Join(t.TempDir(), "head"), incarnation, store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, head.Close()) })
	var inputs []store_pebble.ManifestFile
	extractors := make(map[string]string, len(facts))
	var deferred []string
	keep := func(string) (bool, error) { return true, nil }
	for _, f := range facts {
		language := f.EffectiveLanguage
		extractors[f.File.FilePath] = language
		inputs = append(inputs, store_pebble.ManifestFile{Path: f.File.FilePath, Language: language, Kind: 'f'})
		if store_pebble.RebuildLinkedExtractor(language) {
			require.NoError(t, b.AddParsedFileSelected("", f, keep, true))
		} else {
			require.NoError(t, b.AddRebuildDeferredFile("", f, keep))
			deferred = append(deferred, language)
		}
	}
	slices.Sort(deferred)
	deferred = slices.Compact(deferred)
	manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), inputs, store_pebble.Witness{
		Stage: store_pebble.StageManifest, Profile: store_pebble.FullProfile, Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2},
	}, incarnation)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, manifest)
	require.NoError(t, err)
	files, err := b.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, incarnation)
	require.NoError(t, err)
	base, err := b.RetainFileGraph(ctx, files)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, files)
	require.NoError(t, err)
	_, err = b.MarkRebuildRelationClosures(ctx, deferred, rules)
	require.NoError(t, err)
	require.NoError(t, b.IsolateRebuildLinks(ctx))
	if link != nil {
		link(b)
	}
	require.NoError(t, b.FinishRebuildRelationClosures(ctx))
	require.NoError(t, b.RestoreRebuildDeclarations(ctx))
	require.NoError(t, b.CheckRebuildIsolationCoverage(deferred))
	// The seal uses the admitted receipt, not the suffix, to validate
	// legitimate Go dataflow edges with detached sources.
	relations, err := b.PrepareRelations(ctx, t.TempDir(), base, func(file string) string { return extractors[file] })
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, relations)
	require.NoError(t, err)
	snap := head.OpenSnapshot()
	t.Cleanup(func() { require.NoError(t, snap.Close()) })
	return snap
}

func closureFrameworkNode(file, name, language string, kind graph.NodeKind) *graph.Node {
	return &graph.Node{ID: file + "::" + name, Name: name, FilePath: file, Language: language, Kind: kind}
}

func closureFrameworkFacts(n *graph.Node, edges ...*graph.Edge) store_pebble.ParseFacts {
	return rebuildEventFacts(n.FilePath, n.Language, []*graph.Node{n}, edges...)
}

func requireFrameworkClosure(t *testing.T, snap *store_pebble.Snapshot, n *graph.Node, deferred string) {
	t.Helper()
	err := snap.RequireRelationCoverageContext(t.Context(), []string{n.Language}, []string{n.FilePath})
	if deferred == "" {
		require.NoError(t, err)
		return
	}
	var partial *store_pebble.ErrLinksNotAvailable
	require.ErrorAs(t, err, &partial)
	require.Equal(t, []store_pebble.RebuildIsolationAffectedScope{{
		FilePath: n.FilePath, SupportedLanguage: n.Language, DeferredLanguage: deferred, Cause: "held-scope", Count: 1,
	}}, partial.Affected)
}

func frameworkClosureRulesFor(t *testing.T, pass string) store_pebble.RebuildRelationClosureRules {
	t.Helper()
	selection, err := NewFrameworkSynthesizerSelection([]string{pass})
	require.NoError(t, err)
	return RebuildRelationClosureRules(selection, nil)
}

func TestRebuildFrameworkClosureCompetingDeclarations(t *testing.T) {
	for _, tc := range []struct {
		name, pass, heldName, heldFile, language, liveName, to string
		heldKind, liveKind                                     graph.NodeKind
		edgeKind                                               graph.EdgeKind
		meta                                                   map[string]any
	}{
		{"ngrx", SynthNgRxEffect, "LoadUsers", "api/events.py", "python", "LoadUsers", "unresolved::*.LoadUsers", graph.KindType, graph.KindVariable, graph.EdgeCalls,
			map[string]any{"via": ngrxEffectVia, "ngrx_action": "LoadUsers"}},
		{"express", SynthExpressResolve, "auth", "api/middleware/legacy.py", "python", "authMiddleware", "unresolved::authMiddleware", graph.KindFunction, graph.KindFunction, graph.EdgeCalls,
			map[string]any{"express_handler_ref": true, "express_ref_name": "authMiddleware"}},
		{"react member head", SynthReactResolve, "AuthContext", "api/context/legacy.vue", "vue", "AuthContext", "unresolved::AuthContext.Provider", graph.KindType, graph.KindType, graph.EdgeRendersChild, nil},
		{"react suffix and package", SynthReactResolve, "Auth", "api/context/legacy.rb", "ruby", "AuthProvider", "unresolved::AuthProvider", graph.KindPackage, graph.KindType, graph.EdgeRendersChild, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := closureFrameworkNode("site/consumer.tsx", "Render", "typescript", graph.KindFunction)
			live := closureFrameworkNode("client/actions.ts", tc.liveName, "typescript", tc.liveKind)
			held := closureFrameworkNode(tc.heldFile, tc.heldName, tc.language, tc.heldKind)
			other := closureFrameworkNode("other/clean.ts", "Clean", "typescript", graph.KindFunction)
			site := &graph.Edge{From: caller.ID, To: tc.to, FilePath: caller.FilePath, Kind: tc.edgeKind, Meta: tc.meta}
			rules := frameworkClosureRulesFor(t, tc.pass)
			snap := sealFrameworkClosure(t, rules, closureFrameworkFacts(caller, site), closureFrameworkFacts(live), closureFrameworkFacts(held), closureFrameworkFacts(other))
			requireFrameworkClosure(t, snap, caller, tc.language)
			requireFrameworkClosure(t, snap, live, tc.language)
			requireFrameworkClosure(t, snap, other, "")
		})
	}
}

func TestRebuildFrameworkClosureCompetitorPassGate(t *testing.T) {
	for _, tc := range []struct {
		pass, name string
		kind       graph.NodeKind
		site       *graph.Edge
	}{
		{SynthExpressResolve, "AuthMiddleware", graph.KindFunction, &graph.Edge{
			Kind: graph.EdgeCalls, To: "unresolved::AuthMiddleware",
			Meta: map[string]any{"express_handler_ref": true, "express_ref_name": "AuthMiddleware"},
		}},
		{SynthReactResolve, "AuthContext", graph.KindType, &graph.Edge{
			Kind: graph.EdgeReferences, To: "unresolved::AuthContext", Meta: map[string]any{"via": "react_context"},
		}},
		{SynthStoreFactory, "useAccount", graph.KindVariable, &graph.Edge{
			Kind: graph.EdgeCalls, To: "unresolved::*.refresh",
			Meta: map[string]any{"via": storeFactoryVia, "store_binding": "useAccount", "store_action": "refresh"},
		}},
	} {
		t.Run(tc.pass, func(t *testing.T) {
			held := closureFrameworkNode("legacy/View.vue", tc.name, "vue", tc.kind)
			live := closureFrameworkNode("client/use.ts", tc.name, "typescript", tc.kind)
			facts := []store_pebble.ParseFacts{closureFrameworkFacts(held), closureFrameworkFacts(live)}
			if tc.site != nil {
				caller := closureFrameworkNode("site/consumer.tsx", "Render", "typescript", graph.KindFunction)
				site := *tc.site
				site.From, site.FilePath = caller.ID, caller.FilePath
				facts = append(facts, closureFrameworkFacts(caller, &site))
			}
			selected := sealFrameworkClosure(t, frameworkClosureRulesFor(t, tc.pass), facts...)
			requireFrameworkClosure(t, selected, live, "vue")
			disabled := sealFrameworkClosure(t, frameworkClosureRulesFor(t, SynthGRPCStub), facts...)
			requireFrameworkClosure(t, disabled, live, "")
		})
	}
}

func TestRebuildFrameworkClosureTemporalAnnotation(t *testing.T) {
	for _, tc := range []struct {
		name, annotation, pass, want string
	}{
		{javaActivityMethodID, javaActivityMethodID, SynthTemporalStub, "java"},
		{"annotation::java::Deprecated", "annotation::java::Deprecated", SynthTemporalStub, ""},
		{"disabled", javaActivityMethodID, SynthGRPCStub, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := closureFrameworkNode("queue/dispatch.go", "Dispatch", "go", graph.KindFunction)
			other := closureFrameworkNode("worker/control.go", "Control", "go", graph.KindFunction)
			held := closureFrameworkNode("ledger/Charge.java", "pay", "java", graph.KindMethod)
			anno := &graph.Node{ID: tc.annotation, Name: "Annotation", Kind: graph.KindType, Language: "java", FilePath: held.FilePath}
			e := &graph.Edge{From: held.ID, To: anno.ID, Kind: graph.EdgeAnnotated, FilePath: held.FilePath, Meta: map[string]any{"args": `name = "ChargeCard"`}}
			rules := frameworkClosureRulesFor(t, tc.pass)
			snap := sealFrameworkClosure(t, rules, closureFrameworkFacts(caller, rebuildTemporalOracleStub(caller.FilePath, caller.ID, "ChargeCard")),
				closureFrameworkFacts(other), rebuildEventFacts(held.FilePath, held.Language, []*graph.Node{held, anno}, e))
			requireFrameworkClosure(t, snap, caller, tc.want)
			requireFrameworkClosure(t, snap, other, "")
		})
	}
}

func TestRebuildFrameworkClosureLaravelListenMap(t *testing.T) {
	provider := closureFrameworkNode("api/Provider.php", "Provider", "php", graph.KindType)
	provider.Meta = map[string]any{"laravel_listen_map": `App\Paid=>App\Audit;App\Refunded=>App\Refund`}
	listener := closureFrameworkNode("listeners/audit.ts", "Audit", "typescript", graph.KindType)
	handle := closureFrameworkNode("callbacks/handle.go", "handle", "go", graph.KindMethod)
	handle.Meta = map[string]any{"receiver": "Audit"}
	other := closureFrameworkNode("other/control.ts", "Control", "typescript", graph.KindFunction)
	// Keep the Go MemberOf endpoint spelling. The resolved type is owned by
	// another file, so the class's declaration key cannot label handle.go.
	listener.ID = handle.FilePath + "::Audit"
	member := &graph.Edge{From: handle.ID, To: listener.ID, FilePath: handle.FilePath, Kind: graph.EdgeMemberOf}
	rules := frameworkClosureRulesFor(t, SynthLaravelEvent)
	snap := sealFrameworkClosure(t, rules, closureFrameworkFacts(provider), closureFrameworkFacts(other),
		closureFrameworkFacts(listener), closureFrameworkFacts(handle, member))
	requireFrameworkClosure(t, snap, listener, "php")
	requireFrameworkClosure(t, snap, handle, "php")
	requireFrameworkClosure(t, snap, other, "")
}

func TestRebuildFrameworkClosureVuexProducerFacts(t *testing.T) {
	for _, live := range []bool{false, true} {
		name := "held action only"
		if live {
			name = "held and live action"
		}
		t.Run(name, func(t *testing.T) {
			caller := closureFrameworkNode("ui/dispatch.ts", "Dispatch", "typescript", graph.KindFunction)
			other := closureFrameworkNode("other/control.go", "Control", "go", graph.KindFunction)
			held := closureFrameworkNode("legacy/App.vue", "login", "vue", graph.KindFunction)
			held.Meta = map[string]any{"vuex_action": "login", "vuex_namespace": "auth", "vuex_kind": "action"}
			call := &graph.Edge{From: caller.ID, To: "unresolved::*.login", FilePath: caller.FilePath, Kind: graph.EdgeCalls,
				Meta: map[string]any{"via": vuexDispatchVia, "vuex_key": "auth/login", "vuex_kind": "action"}}
			facts := []store_pebble.ParseFacts{closureFrameworkFacts(caller, call), closureFrameworkFacts(other), closureFrameworkFacts(held)}
			action := closureFrameworkNode("client/actions.ts", "login", "typescript", graph.KindFunction)
			if live {
				action.Meta = held.Meta
				facts = append(facts, closureFrameworkFacts(action))
			}
			rules := frameworkClosureRulesFor(t, SynthVuexDispatch)
			snap := sealFrameworkClosure(t, rules, facts...)
			requireFrameworkClosure(t, snap, caller, "vue")
			if live {
				requireFrameworkClosure(t, snap, action, "vue")
			}
			requireFrameworkClosure(t, snap, other, "")
		})
	}
}

func TestRebuildFrameworkClosureReducerSites(t *testing.T) {
	for _, tc := range []struct {
		name, pass, heldName, target string
		heldKind                     graph.NodeKind
		heldMeta, callMeta           map[string]any
	}{
		{"redux thunk dispatch", SynthReduxThunk, "load", "unresolved::*.load", graph.KindFunction,
			map[string]any{"redux_thunk": "load"}, map[string]any{"via": reduxThunkVia, "thunk_dispatch": "load"}},
		{"express class", SynthExpressResolve, "UsersController", "unresolved::list", graph.KindType,
			nil, map[string]any{"express_handler_ref": true, "express_ref_class": "UsersController", "express_ref_method": "list"}},
		{"store getter", SynthStoreFactory, "useCart", "unresolved::*.checkout", graph.KindVariable,
			nil, map[string]any{"via": storeFactoryVia, "store_binding": "useCart", "store_action": "checkout"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := closureFrameworkNode("site/consumer.ts", "Dispatch", "typescript", graph.KindFunction)
			held := closureFrameworkNode("external/legacy.vue", tc.heldName, "vue", tc.heldKind)
			held.Meta = tc.heldMeta
			other := closureFrameworkNode("other/control.ts", "Control", "typescript", graph.KindFunction)
			call := &graph.Edge{From: caller.ID, To: tc.target, Kind: graph.EdgeCalls, FilePath: caller.FilePath, Meta: tc.callMeta}
			facts := []store_pebble.ParseFacts{closureFrameworkFacts(caller, call), closureFrameworkFacts(held), closureFrameworkFacts(other)}
			action := closureFrameworkNode("actions/cart.ts", "checkout", "typescript", graph.KindFunction)
			if tc.name == "store getter" {
				action.Meta = map[string]any{"store_factory": "useCart", "store_member": "checkout"}
				facts = append(facts, closureFrameworkFacts(action))
			}
			snap := sealFrameworkClosure(t, frameworkClosureRulesFor(t, tc.pass), facts...)
			requireFrameworkClosure(t, snap, caller, "vue")
			if tc.name == "store getter" {
				requireFrameworkClosure(t, snap, action, "vue")
			}
			requireFrameworkClosure(t, snap, other, "")
		})
	}
}

func TestRebuildFrameworkClosureSQLFunction(t *testing.T) {
	caller := closureFrameworkNode("store/caller.ts", "Run", "typescript", graph.KindFunction)
	other := closureFrameworkNode("misc/control.ts", "Elsewhere", "typescript", graph.KindFunction)
	call := func(n *graph.Node, name string) *graph.Edge {
		return &graph.Edge{From: n.ID, To: "unresolved::sqlfn::" + name, FilePath: n.FilePath, Kind: graph.EdgeCalls}
	}
	first := closureFrameworkNode("queries/first.sql", "charge", "sql", graph.KindFunction)
	second := closureFrameworkNode("db/second.sql", "charge", "sql", graph.KindFunction)
	snap := sealFrameworkClosure(t, frameworkClosureRulesFor(t, SynthSQLCallsite),
		closureFrameworkFacts(caller, call(caller, "charge")), closureFrameworkFacts(other, call(other, "refund")), closureFrameworkFacts(first), closureFrameworkFacts(second))
	requireFrameworkClosure(t, snap, caller, "sql")
	requireFrameworkClosure(t, snap, other, "")
}

func TestRebuildFrameworkClosureRoleFields(t *testing.T) {
	for field, want := range map[string]string{"transport": "transport", "dyn_shape": "dyn_shape", "thunk_dispatch": "redux", "express_ref_method": "express_ref"} {
		require.Equal(t, want, rebuildRelationFrameworkRole(field), field)
	}
}

func TestRebuildFrameworkClosureStrictFamily(t *testing.T) {
	site := closureFrameworkNode("web/view.ts", "View", "typescript", graph.KindFunction)
	other := closureFrameworkNode("misc/control.go", "Control", "go", graph.KindFunction)
	held := closureFrameworkNode("native/Bridge.java", "Bridge", "java", graph.KindType)
	ref := func(n *graph.Node) *graph.Edge {
		return &graph.Edge{From: n.ID, To: "unresolved::Other", FilePath: n.FilePath, Kind: graph.EdgeReferences}
	}
	snap := sealFrameworkClosure(t, frameworkClosureRulesFor(t, SynthGRPCStub),
		closureFrameworkFacts(site, ref(site)), closureFrameworkFacts(other, ref(other)), closureFrameworkFacts(held))
	requireFrameworkClosure(t, snap, site, "java")
	requireFrameworkClosure(t, snap, other, "")
}

func TestRebuildFrameworkClosureGinDispatcher(t *testing.T) {
	for _, tc := range []struct {
		name, registered string
		handlerKind      graph.NodeKind
		enabled, hit     bool
	}{
		{"held callable", "HandleOrder", graph.KindFunction, true, true},
		{"different handler name", "handleOrder", graph.KindFunction, true, false},
		{"not a callable", "HandleOrder", graph.KindType, true, false},
		{"disabled", "HandleOrder", graph.KindFunction, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dispatcher := closureFrameworkNode("router/dispatch.go", "Next", "go", graph.KindMethod)
			dispatcher.WorkspaceID = "app"
			dispatcher.Meta = map[string]any{"gin_dispatcher": true}
			registrar := closureFrameworkNode("routes/register.go", "Register", "go", graph.KindFunction)
			registrar.WorkspaceID = "routes"
			registrar.Meta = map[string]any{"gin_handlers": []string{tc.registered}}
			handler := closureFrameworkNode("legacy/orders.py", "HandleOrder", "python", tc.handlerKind)
			handler.WorkspaceID = dispatcher.WorkspaceID
			other := closureFrameworkNode("misc/unrelated.go", "Unrelated", "go", graph.KindFunction)
			native := graph.New()
			native.AddBatch([]*graph.Node{dispatcher, registrar, handler, other}, nil)
			if tc.hit {
				require.Equal(t, 1, ResolveGinMiddlewareCalls(native))
				edges := native.GetOutEdges(dispatcher.ID)
				require.Len(t, edges, 1)
				require.Equal(t, handler.ID, edges[0].To)
				require.Equal(t, dispatcher.FilePath, edges[0].FilePath)
			} else {
				require.Zero(t, ResolveGinMiddlewareCalls(native))
				require.Empty(t, native.GetOutEdges(dispatcher.ID))
			}
			pass := SynthGinMiddleware
			if !tc.enabled {
				pass = SynthGRPCStub
			}
			selection, err := NewFrameworkSynthesizerSelection([]string{pass})
			require.NoError(t, err)
			// The native pass reads registration metadata even with no raw edges.
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(selection, nil), closureFrameworkFacts(dispatcher),
				closureFrameworkFacts(registrar), closureFrameworkFacts(handler), closureFrameworkFacts(other))
			want := ""
			if tc.enabled && tc.hit {
				want = "python"
			}
			requireFrameworkClosure(t, snap, dispatcher, want)
			requireFrameworkClosure(t, snap, other, want)
		})
	}
}

func TestRebuildFrameworkClosureNgRxConstantWorkspace(t *testing.T) {
	for _, tc := range []struct {
		name, workspace, pass, want string
	}{
		{"same workspace", "app", SynthNgRxEffect, "java"},
		{"other workspace", "external", SynthNgRxEffect, ""},
		{"disabled", "app", SynthGRPCStub, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held := closureFrameworkNode("legacy/Events.java", "LoadUsers", "java", graph.KindConstant)
			held.WorkspaceID = tc.workspace
			live := closureFrameworkNode("state/actions.ts", "LoadUsers", "typescript", graph.KindVariable)
			live.WorkspaceID = "app"
			selection, err := NewFrameworkSynthesizerSelection([]string{tc.pass})
			require.NoError(t, err)
			caller := closureFrameworkNode("site/effect.ts", "Load", "typescript", graph.KindFunction)
			caller.WorkspaceID = live.WorkspaceID
			call := &graph.Edge{From: caller.ID, To: "unresolved::*.LoadUsers", Kind: graph.EdgeCalls, FilePath: caller.FilePath,
				Meta: map[string]any{"via": ngrxEffectVia, "ngrx_action": "LoadUsers"}}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(selection, nil),
				closureFrameworkFacts(live), closureFrameworkFacts(held), closureFrameworkFacts(caller, call))
			requireFrameworkClosure(t, snap, live, tc.want)
		})
	}
}

// An unresolved Call source cannot be published in Relations. Test the
// detached-source fallback directly at the closure's node/site bridge.
func TestRebuildFrameworkClosureNgRxDetachedSite(t *testing.T) {
	held := closureFrameworkNode("legacy/Events.java", "LoadUsers", "java", graph.KindConstant)
	held.WorkspaceID = "external"
	live := closureFrameworkNode("state/actions.ts", "LoadUsers", "typescript", graph.KindVariable)
	live.WorkspaceID = "app"
	call := &graph.Edge{From: "unresolved::Load", To: "unresolved::*.LoadUsers", Kind: graph.EdgeCalls,
		FilePath: "site/effect.ts", Meta: map[string]any{"via": ngrxEffectVia, "ngrx_action": "LoadUsers"}}
	rules := frameworkClosureRulesFor(t, SynthNgRxEffect)
	name := store_pebble.RebuildRelationName
	inputs, outputs := map[string]bool{}, map[string]bool{}
	require.NoError(t, rules.Node(held, true, func(kind store_pebble.RebuildRelationClosure, key string) error {
		if kind == name {
			inputs[key] = true
		}
		return nil
	}))
	require.NoError(t, rules.Node(live, false, func(kind store_pebble.RebuildRelationClosure, key string) error {
		if kind == name {
			outputs[key] = true
		}
		return nil
	}))
	var linked bool
	require.NoError(t, rules.Bridge(call, nil, nil, func(inKind store_pebble.RebuildRelationClosure, in string,
		outKind store_pebble.RebuildRelationClosure, out string,
	) error {
		linked = linked || inKind == name && outKind == name && inputs[in] && outputs[out]
		return nil
	}))
	require.True(t, linked, "a detached NgRx site must join candidates across workspaces")
}

func TestRebuildFrameworkClosureTemporalForwarding(t *testing.T) {
	for _, tc := range []struct {
		name, pass string
		stub       bool
		want       string
	}{
		{"held forwarding stub", SynthTemporalStub, true, "java"},
		{"held ordinary call without live wrapper", SynthTemporalStub, false, ""},
		{"disabled", SynthGRPCStub, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := closureFrameworkNode("legacy/Dispatch.java", "Wrap", "java", graph.KindFunction)
			middle := closureFrameworkNode("step/helper.go", "Forward", "go", graph.KindFunction)
			outer := closureFrameworkNode("workflow/start.go", "Run", "go", graph.KindFunction)
			activity := closureFrameworkNode("tasks/charge.go", "ChargeActivity", "go", graph.KindFunction)
			registered := closureFrameworkNode("tasks/register.go", "explicit", "go", graph.KindFunction)
			registrar := closureFrameworkNode("worker/setup.go", "Setup", "go", graph.KindFunction)
			reg := &graph.Edge{From: registrar.ID, To: "unresolved::extern::go.temporal.io/sdk/worker::RegisterActivity",
				Kind: graph.EdgeCalls, FilePath: registrar.FilePath, Line: 5,
				Meta: map[string]any{"via": "temporal.register", "temporal_kind": "activity", "temporal_name": registered.Name}}
			other := closureFrameworkNode("control/none.go", "Unrelated", "go", graph.KindFunction)
			param := func(n *graph.Node, name string) *graph.Node {
				return &graph.Node{ID: n.ID + "#param:" + name, Name: name, Kind: graph.KindParam,
					Language: n.Language, FilePath: n.FilePath, Meta: map[string]any{"position": 1}}
			}
			call := func(from, to *graph.Node, arg string) *graph.Edge {
				return &graph.Edge{From: from.ID, To: "unresolved::" + to.Name, Kind: graph.EdgeCalls, FilePath: from.FilePath, Line: 5,
					Meta: map[string]any{"callee": to.Name, "arg_names": []string{"ctx", arg}}}
			}
			pInner, pMiddle := param(inner, "name"), param(middle, "forwarded")
			first, second := call(middle, inner, pMiddle.Name), call(outer, middle, activity.Name)
			innerFacts := rebuildEventFacts(inner.FilePath, inner.Language, []*graph.Node{inner, pInner},
				&graph.Edge{From: inner.ID, To: "unresolved::helper", Kind: graph.EdgeCalls, FilePath: inner.FilePath, Line: 7,
					Meta: map[string]any{"callee": "helper", "arg_names": []string{pInner.Name}}})
			native := graph.New()
			native.AddBatch([]*graph.Node{inner, middle, outer, activity, pInner, pMiddle}, []*graph.Edge{first, second})
			if tc.stub {
				stub := rebuildTemporalOracleStub(inner.FilePath, inner.ID, pInner.Name)
				stub.Meta["temporal_name_param"] = pInner.Name
				innerFacts.Edges = append(innerFacts.Edges, stub)
				native.AddEdge(stub)
			}
			selection, err := NewFrameworkSynthesizerSelection([]string{tc.pass})
			require.NoError(t, err)
			facts := []store_pebble.ParseFacts{innerFacts,
				rebuildEventFacts(middle.FilePath, middle.Language, []*graph.Node{middle, pMiddle}, first),
				closureFrameworkFacts(outer, second), closureFrameworkFacts(activity), closureFrameworkFacts(other), closureFrameworkFacts(registered)}
			if tc.stub {
				facts = append(facts, closureFrameworkFacts(registrar, reg))
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(selection, nil), facts...)
			requireFrameworkClosure(t, snap, registered, tc.want)
			if tc.stub {
				requireFrameworkClosure(t, snap, registrar, tc.want)
			}
			requireFrameworkClosure(t, snap, middle, tc.want)
			requireFrameworkClosure(t, snap, outer, tc.want)
			requireFrameworkClosure(t, snap, activity, tc.want)
			requireFrameworkClosure(t, snap, other, "")
			// Prove the ordinary calls suffice for native's two forwarding hops.
			ResolveTemporalCalls(native)
			require.Equal(t, tc.stub, slices.ContainsFunc(native.GetOutEdges(outer.ID), func(e *graph.Edge) bool {
				return e.To == activity.ID && e.Meta["temporal_via_wrapper"] == middle.Name
			}))
		})
	}
}

func TestRebuildFrameworkClosureGinCapBoundary(t *testing.T) {
	for _, registered := range []bool{false, true} {
		name := "unregistered held callable"
		if registered {
			name = "held registered callable crosses cap"
		}
		t.Run(name, func(t *testing.T) {
			dispatcher := closureFrameworkNode("router/dispatch.go", "Next", "go", graph.KindMethod)
			dispatcher.Meta = map[string]any{"gin_dispatcher": true}
			registrar := closureFrameworkNode("routes/register.go", "Register", "go", graph.KindFunction)
			held := closureFrameworkNode("legacy/early.py", "AEarly", "python", graph.KindFunction)
			first := closureFrameworkNode("last/alpha.go", "ZBoundary", "go", graph.KindFunction)
			last := closureFrameworkNode("last/zeta.go", "ZBoundary", "go", graph.KindFunction)
			var names []string
			var fillers []*graph.Node
			for i := range ginFanoutCap - 2 {
				name := fmt.Sprintf("H%03d", i)
				names = append(names, name)
				fillers = append(fillers, closureFrameworkNode("fill/bulk.go", name, "go", graph.KindFunction))
			}
			names = append(names, last.Name)
			if registered {
				names = append(names, held.Name)
			}
			registrar.Meta = map[string]any{"gin_handlers": names}
			native := graph.New()
			native.AddBatch([]*graph.Node{dispatcher, registrar, first, last, held}, nil)
			native.AddBatch(fillers, nil)
			require.Equal(t, ginFanoutCap, ResolveGinMiddlewareCalls(native))
			require.Equal(t, !registered, slices.ContainsFunc(native.GetOutEdges(dispatcher.ID), func(e *graph.Edge) bool {
				return e.To == last.ID
			}))
			snap := sealFrameworkClosure(t, frameworkClosureRulesFor(t, SynthGinMiddleware), closureFrameworkFacts(dispatcher),
				closureFrameworkFacts(registrar), closureFrameworkFacts(held), closureFrameworkFacts(first), closureFrameworkFacts(last),
				rebuildEventFacts("fill/bulk.go", "go", fillers))
			want := ""
			if registered {
				want = "python"
			}
			requireFrameworkClosure(t, snap, dispatcher, want)
			requireFrameworkClosure(t, snap, first, want)
			requireFrameworkClosure(t, snap, last, want)
		})
	}
}

func TestRebuildFrameworkClosureTemporalHeldCallerBridge(t *testing.T) {
	for _, tc := range []struct {
		name, want, wantRegister string
		heldCall, wrapper        bool
	}{
		{"held caller and live wrapper", "java", "java", true, true},
		{"held caller without wrapper", "", "java", true, false},
		{"live wrapper without held caller", "", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held := closureFrameworkNode("legacy/Entry.java", "Entry", "java", graph.KindFunction)
			wrap := closureFrameworkNode("worker/wrap.go", "Wrap", "go", graph.KindFunction)
			caller := closureFrameworkNode("worker/start.go", "Start", "go", graph.KindFunction)
			activity := closureFrameworkNode("tasks/work.go", "ChargeActivity", "go", graph.KindFunction)
			heldFacts := closureFrameworkFacts(held)
			if tc.heldCall {
				heldFacts.Edges = []*graph.Edge{{From: held.ID, To: "unresolved::Wrap", Kind: graph.EdgeCalls,
					FilePath: held.FilePath, Line: 2, Meta: map[string]any{"arg_names": []string{"ctx", activity.Name}}}}
			}
			wrapFacts := closureFrameworkFacts(wrap)
			if tc.wrapper {
				stub := rebuildTemporalOracleStub(wrap.FilePath, wrap.ID, "name")
				stub.Meta["temporal_name_param"] = "name"
				param := &graph.Node{ID: wrap.ID + "#param:name", Name: "name", Kind: graph.KindParam,
					Language: wrap.Language, FilePath: wrap.FilePath, Meta: map[string]any{"position": 1}}
				wrapFacts = rebuildEventFacts(wrap.FilePath, wrap.Language, []*graph.Node{wrap, param}, stub)
			}
			// A different call target isolates the pass token from raw name joins.
			call := &graph.Edge{From: caller.ID, To: "unresolved::OtherHelper", Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 1,
				Meta: map[string]any{"callee": "OtherHelper", "arg_names": []string{"ctx", activity.Name}}}
			registered := closureFrameworkNode("tasks/charge.go", "Charge", "go", graph.KindFunction)
			registrar := closureFrameworkNode("worker/setup.go", "Setup", "go", graph.KindFunction)
			snap := sealFrameworkClosure(t, frameworkClosureRulesFor(t, SynthTemporalStub), heldFacts,
				wrapFacts, closureFrameworkFacts(caller, call), closureFrameworkFacts(activity), closureFrameworkFacts(registered),
				closureFrameworkFacts(registrar, closureTemporalRegister(registrar, "activity", registered.Name)))
			requireFrameworkClosure(t, snap, caller, tc.want)
			requireFrameworkClosure(t, snap, activity, tc.want)
			requireFrameworkClosure(t, snap, registered, tc.wantRegister)
		})
	}
}

func closureTemporalRegister(caller *graph.Node, kind, name string) *graph.Edge {
	return &graph.Edge{From: caller.ID, To: "unresolved::extern::go.temporal.io/sdk/worker::Register" + capitalise(kind),
		Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 5,
		Meta: map[string]any{"via": "temporal.register", "temporal_kind": kind, "temporal_name": name}}
}

func TestRebuildFrameworkClosureTemporalAnnotatedTargets(t *testing.T) {
	for _, tc := range []struct {
		name, annotation, pass, want string
		register                     bool
	}{
		{"registered workflow", javaWorkflowMethodID, SynthTemporalStub, "java", true},
		{"exact signature competitor", javaActivityMethodID, SynthTemporalStub, "java", false},
		{"disabled", javaActivityMethodID, SynthGRPCStub, "", false},
		{"unrelated annotation", "annotation::java::Deprecated", SynthTemporalStub, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			goTarget := closureFrameworkNode("tasks/charge.go", "ChargeCard", "go", graph.KindFunction)
			if !tc.register {
				goTarget.Meta = map[string]any{"signature": "(ctx context.Context) error"}
			}
			jmethod := closureFrameworkNode("legacy/Charge.java", "chargeCard", "java", graph.KindMethod)
			anno := &graph.Node{ID: tc.annotation, Kind: graph.KindType, Language: jmethod.Language, FilePath: jmethod.FilePath}
			annotated := &graph.Edge{From: jmethod.ID, To: anno.ID, Kind: graph.EdgeAnnotated, FilePath: jmethod.FilePath,
				Meta: map[string]any{"args": `name = "ChargeCard"`}}
			other := closureFrameworkNode("tasks/other.go", "Other", "go", graph.KindMethod)
			facts := []store_pebble.ParseFacts{closureFrameworkFacts(goTarget), closureFrameworkFacts(other),
				rebuildEventFacts(jmethod.FilePath, jmethod.Language, []*graph.Node{jmethod, anno}, annotated)}
			var stub *graph.Edge
			if tc.register {
				register := closureFrameworkNode("worker/setup.go", "Setup", "go", graph.KindFunction)
				facts = append(facts, closureFrameworkFacts(register, closureTemporalRegister(register, "workflow", goTarget.Name)))
			} else {
				caller := closureFrameworkNode("worker/start.go", "Start", "go", graph.KindFunction)
				stub = rebuildTemporalOracleStub(caller.FilePath, caller.ID, goTarget.Name)
				facts = append(facts, closureFrameworkFacts(caller, stub))
			}
			snap := sealFrameworkClosure(t, frameworkClosureRulesFor(t, tc.pass), facts...)
			requireFrameworkClosure(t, snap, goTarget, tc.want)
			requireFrameworkClosure(t, snap, other, "")

			native := graph.New()
			for _, f := range facts {
				native.AddBatch(f.Nodes, f.Edges)
			}
			ResolveTemporalCalls(native)
			if tc.register {
				require.True(t, slices.ContainsFunc(native.GetOutEdges(jmethod.ID), func(e *graph.Edge) bool {
					return e.To == goTarget.ID && e.Meta["via"] == "temporal.start-workflow"
				}))
			} else {
				want := goTarget.ID
				if tc.annotation == javaActivityMethodID {
					want = jmethod.ID
				}
				require.True(t, slices.ContainsFunc(native.GetOutEdges(stub.From), func(e *graph.Edge) bool { return e.To == want }))
			}
		})
	}
}

func TestRebuildFrameworkClosureTemporalHeldNodeAndPluralMember(t *testing.T) {
	for _, stamped := range []bool{false, true} {
		name := "ordinary held declaration"
		want := ""
		if stamped {
			name, want = "held stamped declaration", "java"
		}
		t.Run(name, func(t *testing.T) {
			held := closureFrameworkNode("legacy/Source.java", "source", "java", graph.KindMethod)
			if stamped {
				held.Meta = map[string]any{"temporal_role": "workflow"}
			}
			typ := closureFrameworkNode("acts/type.go", "Acts", "go", graph.KindType)
			method := closureFrameworkNode("acts/method.go", "Charge", "go", graph.KindMethod)
			member := &graph.Edge{From: method.ID, To: method.FilePath + "::" + typ.Name, Kind: graph.EdgeMemberOf, FilePath: method.FilePath}
			otherType := closureFrameworkNode("acts/other_type.go", "OtherActs", "go", graph.KindType)
			other := closureFrameworkNode("acts/other.go", "Other", "go", graph.KindMethod)
			otherMember := &graph.Edge{From: other.ID, To: other.FilePath + "::" + otherType.Name, Kind: graph.EdgeMemberOf, FilePath: other.FilePath}
			registrar := closureFrameworkNode("worker/setup.go", "Setup", "go", graph.KindFunction)
			reg := closureTemporalRegister(registrar, "activity", typ.Name)
			reg.Meta["temporal_register_plural"] = true
			live := []store_pebble.ParseFacts{
				closureFrameworkFacts(typ), closureFrameworkFacts(method, member), closureFrameworkFacts(otherType),
				closureFrameworkFacts(other, otherMember), closureFrameworkFacts(registrar, reg),
			}
			// Mark closure against the raw extractor IDs, then run the real
			// private receiver repair before sealing Relations.
			link := func(b *store_pebble.BuildStore) {
				moved, err := b.RebuildGoMethodReceivers(t.Context(), rebuildGRPCReceipts(live...))
				require.NoError(t, err)
				require.Equal(t, 2, moved)
			}
			snap := sealFrameworkClosureWithLink(t, frameworkClosureRulesFor(t, SynthTemporalStub), link,
				append(live, closureFrameworkFacts(held))...)
			requireFrameworkClosure(t, snap, method, want)
			requireFrameworkClosure(t, snap, other, "")

			// Go receiver linking settles the phantom target before Temporal.
			native := graph.New()
			settled := *member
			settled.To = typ.ID
			caller := closureFrameworkNode("worker/start.go", "Start", "go", graph.KindFunction)
			stub := rebuildTemporalOracleStub(caller.FilePath, caller.ID, method.Name)
			native.AddBatch([]*graph.Node{typ, method, registrar, caller}, []*graph.Edge{&settled, reg, stub})
			require.Equal(t, 1, ResolveTemporalCalls(native))
			require.Equal(t, method.ID, native.GetOutEdges(caller.ID)[0].To)
		})
	}
}

func TestRebuildFrameworkClosureTemporalHeldConst(t *testing.T) {
	for _, tc := range []struct {
		name, ref, defaultRef, wantTarget, wantStub string
		kind                                        graph.NodeKind
		register                                    bool
	}{
		{"dispatch name", "ChargeName", "", "java", "java", graph.KindConstant, true},
		{"default constant", "Unknown", "ChargeName", "java", "java", graph.KindField, true},
		{"registered alternate without a stub", "", "", "java", "", graph.KindConstant, true},
		{"no live Temporal facts", "", "", "", "", graph.KindConstant, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			constant := closureFrameworkNode("legacy/Config.java", "ChargeName", "java", tc.kind)
			constant.Meta = map[string]any{"value": "Charge"}
			caller := closureFrameworkNode("worker/call.go", "Call", "go", graph.KindFunction)
			stub := rebuildTemporalOracleStub(caller.FilePath, caller.ID, tc.ref)
			if tc.defaultRef != "" {
				stub.Meta["temporal_default_const"] = tc.defaultRef
			}
			// Keep the registered symbol different from the literal alias so
			// the coarse register bridge can be tested independently below.
			target := closureFrameworkNode("tasks/handler.go", "Handle", "go", graph.KindFunction)
			other := closureFrameworkNode("tasks/signature.go", "Signature", "go", graph.KindFunction)
			other.Meta = map[string]any{"signature": "(ctx context.Context) error"}
			facts := []store_pebble.ParseFacts{closureFrameworkFacts(constant), closureFrameworkFacts(target), closureFrameworkFacts(other)}
			if tc.ref != "" {
				facts = append(facts, closureFrameworkFacts(caller, stub))
			}
			if tc.register {
				registrar := closureFrameworkNode("worker/setup.go", "Setup", "go", graph.KindFunction)
				reg := closureTemporalRegister(registrar, "activity", target.Name)
				reg.Meta["temporal_registered_name"] = "Charge"
				if tc.ref == "" {
					reg.Meta["temporal_registered_name"] = "OtherName"
				}
				facts = append(facts, closureFrameworkFacts(registrar, reg))
			}
			snap := sealFrameworkClosure(t, frameworkClosureRulesFor(t, SynthTemporalStub), facts...)
			requireFrameworkClosure(t, snap, target, tc.wantTarget)
			requireFrameworkClosure(t, snap, other, tc.wantStub)

			native := graph.New()
			for _, f := range facts {
				native.AddBatch(f.Nodes, f.Edges)
			}
			ResolveTemporalCalls(native)
			if tc.ref == "" {
				require.Empty(t, native.GetOutEdges(caller.ID))
			} else {
				require.Equal(t, target.ID, native.GetOutEdges(caller.ID)[0].To)
			}
		})
	}
}

func TestRebuildFrameworkClosureTemporalDereferenceInputs(t *testing.T) {
	for _, route := range []string{"live alias", "held alias", "held alias register", "start", "wrapper", "executor"} {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/held=%t", route, held), func(t *testing.T) {
				kind := "activity"
				suffix := "Activity"
				if route == "start" {
					kind, suffix = "workflow", "Workflow"
				}
				if route == "held alias register" {
					suffix = ""
				}
				target := closureFrameworkNode("tasks/target.go", "Charge"+suffix, "go", graph.KindFunction)
				other := closureFrameworkNode("tasks/other.go", "Unrelated", "go", graph.KindFunction)
				caller := closureFrameworkNode("worker/caller.go", "Call", "go", graph.KindFunction)
				constant := closureFrameworkNode("legacy/Config.java", "REAL", "java", graph.KindConstant)
				constant.Meta = map[string]any{"value": target.Name}
				holdout := constant
				if !held {
					holdout = closureFrameworkNode(constant.FilePath, "UnrelatedJava", "java", graph.KindVariable)
				}
				facts := []store_pebble.ParseFacts{closureFrameworkFacts(holdout), closureFrameworkFacts(target), closureFrameworkFacts(other)}
				stub := rebuildTemporalOracleStub(caller.FilePath, caller.ID, constant.Name)
				var sidecars []graph.ConstantValueRow
				switch route {
				case "live alias", "held alias", "held alias register":
					alias := closureFrameworkNode("worker/alias.go", "ALIAS", "go", graph.KindConstant)
					alias.Meta = map[string]any{"const_ref": constant.Name}
					if route == "live alias" {
						facts = append(facts, closureFrameworkFacts(alias))
					} else {
						constant = closureFrameworkNode("worker/constant.go", "REAL", "go", graph.KindConstant)
						alias = closureFrameworkNode(holdout.FilePath, "ALIAS", "java", graph.KindConstant)
						if held {
							alias.Meta = map[string]any{"const_ref": constant.Name}
							facts[0] = closureFrameworkFacts(alias)
						}
						facts = append(facts, closureFrameworkFacts(constant))
						sidecars = append(sidecars, graph.ConstantValueRow{NodeID: constant.ID, FilePath: constant.FilePath, Value: target.Name})
						if route == "held alias register" {
							registrar := closureFrameworkNode("worker/register.go", "Register", "go", graph.KindFunction)
							facts = append(facts, closureFrameworkFacts(registrar, closureTemporalRegister(registrar, kind, target.Name)))
						}
					}
					stub.Meta["temporal_name"] = alias.Name
					stub.To = temporalStubPlaceholder(kind, alias.Name)
					facts = append(facts, closureFrameworkFacts(caller, stub))
				case "start":
					stub.Meta["via"] = "temporal.start"
					stub.Meta["temporal_kind"] = kind
					stub.To = temporalStubPlaceholder(kind, constant.Name)
					facts = append(facts, closureFrameworkFacts(caller, stub))
				case "wrapper":
					wrap := closureFrameworkNode("worker/wrap.go", "Wrap", "go", graph.KindFunction)
					wrapperStub := rebuildTemporalOracleStub(wrap.FilePath, wrap.ID, "name")
					wrapperStub.Meta["temporal_name_param"] = "name"
					param := &graph.Node{ID: wrap.ID + "#param:name", Name: "name", Kind: graph.KindParam, FilePath: wrap.FilePath,
						Language: wrap.Language, Meta: map[string]any{"position": 1}}
					call := &graph.Edge{From: caller.ID, To: wrap.ID, Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 5,
						Meta: map[string]any{"arg_names": []string{"ctx", constant.Name}}}
					facts = append(facts, rebuildEventFacts(wrap.FilePath, wrap.Language, []*graph.Node{wrap, param}, wrapperStub),
						closureFrameworkFacts(caller, call))
				case "executor":
					stub.To = temporalStubPlaceholder(kind, "field")
					stub.Meta["temporal_name"] = "field"
					stub.Meta["temporal_name_field"] = "field"
					stub.Meta["temporal_recv_type"] = "Executor"
					factory := closureFrameworkNode("worker/factory.go", "New", "go", graph.KindFunction)
					marker := &graph.Edge{From: factory.ID, To: "unresolved::Executor", Kind: graph.EdgeCalls, FilePath: factory.FilePath, Line: 5,
						Meta: map[string]any{"via": "temporal.executor-field", "executor_type": "Executor", "executor_field": "field", "executor_value": constant.Name}}
					facts = append(facts, closureFrameworkFacts(caller, stub), closureFrameworkFacts(factory, marker))
				}
				snap := sealFrameworkClosure(t, frameworkClosureRulesFor(t, SynthTemporalStub), facts...)
				want := ""
				if held {
					want = "java"
				}
				requireFrameworkClosure(t, snap, caller, want)
				requireFrameworkClosure(t, snap, target, want)
				requireFrameworkClosure(t, snap, other, "")

				native := graph.New()
				for _, f := range facts {
					native.AddBatch(f.Nodes, f.Edges)
				}
				require.NoError(t, native.BulkSetConstantValues("", sidecars))
				ResolveTemporalCalls(native)
				require.Equal(t, held, slices.ContainsFunc(native.GetOutEdges(caller.ID), func(e *graph.Edge) bool { return e.To == target.ID }))
			})
		}
	}
}

func TestRebuildFrameworkClosureTemporalObserverRegistration(t *testing.T) {
	for _, tc := range []struct {
		form, name      string
		held, obs, temp bool
		wantScope       bool
		wantNativeCall  bool
	}{
		{"singular", "held literal", true, true, true, true, true},
		{"alias", "held alias", true, true, true, true, true},
		{"alias", "no alias", false, true, true, false, false},
		{"plural", "held literal", true, true, true, true, true},
		{"convention", "held literal", true, true, true, true, true},
		{"signature", "held literal displaces registrar", true, true, true, true, false},
		{"signature", "no held input retains registrar", false, true, true, false, true},
		{"singular", "no held input", false, true, true, false, false},
		{"none", "no live Temporal provider", true, true, true, false, false},
		{"singular", "observer disabled", true, false, true, false, false},
		{"singular", "Temporal disabled", true, true, false, false, false},
	} {
		t.Run(tc.form+"/"+tc.name, func(t *testing.T) {
			var passes []string
			if tc.temp {
				passes = append(passes, SynthTemporalStub)
			}
			if tc.obs {
				passes = append(passes, SynthObserverChannel)
			}
			selection, err := NewFrameworkSynthesizerSelection(passes)
			require.NoError(t, err)
			regName, stubName := "Subscribe", "ChannelName"
			switch tc.form {
			case "alias":
				stubName = "ALIAS"
			case "convention":
				regName = "OnMessageActivity"
			case "signature":
				stubName = regName
			}
			reg := closureFrameworkNode("bus/subscribe.go", regName, "go", graph.KindFunction)
			disp := rebuildEventNode("bus/dispatch.go", "Notify", "go", "local")
			callback := rebuildEventNode("handler/callback.go", "Handle", "go", "local")
			field := closureFrameworkNode("bus/state.go", "listeners", "go", graph.KindField)
			caller := closureFrameworkNode("app/event.go", "Run", "go", graph.KindFunction)
			worker := closureFrameworkNode("worker/setup.go", "Setup", "go", graph.KindFunction)
			stub := rebuildTemporalOracleStub(caller.FilePath, caller.ID, stubName)
			ref := &graph.Edge{From: caller.ID, To: callback.ID, Kind: graph.EdgeReferences, FilePath: caller.FilePath, Line: stub.Line}
			access := func(n *graph.Node) *graph.Edge {
				return &graph.Edge{From: n.ID, To: field.ID, Kind: graph.EdgeAccessesField, FilePath: n.FilePath, Line: 2}
			}
			literal := regName
			facts := []store_pebble.ParseFacts{closureFrameworkFacts(caller, stub, ref), closureFrameworkFacts(field),
				closureFrameworkFacts(disp, access(disp)), closureFrameworkFacts(callback)}
			switch tc.form {
			case "singular", "alias":
				facts = append(facts, closureFrameworkFacts(worker, closureTemporalRegister(worker, "activity", regName)),
					closureFrameworkFacts(reg, access(reg)))
			case "plural":
				typ := closureFrameworkNode("bus/type.go", "Handlers", "go", graph.KindType)
				reg.Kind = graph.KindMethod
				member := &graph.Edge{From: reg.ID, To: typ.ID, Kind: graph.EdgeMemberOf, FilePath: reg.FilePath}
				registration := closureTemporalRegister(worker, "activity", typ.Name)
				registration.Meta["temporal_register_plural"] = true
				facts = append(facts, closureFrameworkFacts(typ), closureFrameworkFacts(reg, member, access(reg)),
					closureFrameworkFacts(worker, registration))
			case "signature":
				reg.Meta = map[string]any{"signature": "(ctx context.Context) error"}
				alternate := closureFrameworkNode("tasks/activity.go", "ChargeActivity", "go", graph.KindFunction)
				literal = alternate.Name
				facts = append(facts, closureFrameworkFacts(reg, access(reg)), closureFrameworkFacts(alternate))
			default:
				facts = append(facts, closureFrameworkFacts(reg, access(reg)))
			}
			constant := closureFrameworkNode("legacy/Config.java", "UnrelatedJava", "java", graph.KindVariable)
			if tc.form == "alias" {
				realConst := closureFrameworkNode("worker/constant.go", "REAL", "go", graph.KindConstant)
				terminal := closureFrameworkFacts(realConst)
				terminal.Constants = []graph.ConstantValueRow{{NodeID: realConst.ID, FilePath: realConst.FilePath, Value: regName}}
				facts = append(facts, terminal)
				constant = closureFrameworkNode(constant.FilePath, stubName, "java", graph.KindConstant)
				if tc.held {
					constant.Meta = map[string]any{"const_ref": realConst.Name}
				}
			} else if tc.held {
				constant = closureFrameworkNode(constant.FilePath, stubName, "java", graph.KindConstant)
				constant.Meta = map[string]any{"value": literal}
			}
			facts = append(facts, closureFrameworkFacts(constant))
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(selection, nil), facts...)
			want := ""
			if tc.wantScope {
				want = "java"
			}
			requireFrameworkClosure(t, snap, disp, want)
			requireFrameworkClosure(t, snap, callback, want)

			native := graph.New()
			for _, f := range facts {
				native.AddBatch(f.Nodes, f.Edges)
				require.NoError(t, native.BulkSetConstantValues("", f.Constants))
			}
			if tc.temp {
				ResolveTemporalCalls(native)
			}
			if tc.obs {
				ResolveObserverChannelCalls(native)
			}
			require.Equal(t, tc.wantNativeCall, observerChannelEdgeBetween(native, disp.ID, callback.ID) != nil)
		})
	}
}

// This diagnostic isolates the held-endpoint edge from Python imports,
// same-name declarations, and framework passes. Suppression is test-only.
func TestRebuildP1HandlerScopeChainDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ref      bool
		suppress bool
		want     string
	}{
		{name: "held endpoint", ref: true, want: "python"},
		{name: "only chain token suppressed", ref: true, suppress: true},
		{name: "no held endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selection, err := NewFrameworkSynthesizerSelection(nil)
			require.NoError(t, err)
			rules := RebuildRelationClosureRules(selection, nil)
			owner := closureFrameworkNode("a.go", "AlphaNeedleNeedle", "go", graph.KindFunction)
			held := closureFrameworkNode("testdata/held.py", "partial", "python", graph.KindFunction)
			handler := closureFrameworkNode("handler.go", "Serve", "go", graph.KindFunction)
			ref := &graph.Edge{From: owner.ID, To: held.ID, Kind: graph.EdgeReferences, FilePath: owner.FilePath, Line: 5}
			var edges []*graph.Edge
			if tc.ref {
				edges = append(edges, ref)
			}
			seen := false
			edge := rules.Edge
			rules.Edge = func(e *graph.Edge, source, target *graph.Node, held bool, emit store_pebble.RebuildRelationClosureEmit, seed store_pebble.RebuildRelationClosureSeed) error {
				return edge(e, source, target, held, func(kind store_pebble.RebuildRelationClosure, token string) error {
					if held && e.From == ref.From && e.To == ref.To && e.Kind == ref.Kind &&
						kind == store_pebble.RebuildRelationPass && token == "link-chain:language:go" {
						seen = true
						if tc.suppress {
							return nil
						}
					}
					return emit(kind, token)
				}, seed)
			}
			snap := sealFrameworkClosure(t, rules, closureFrameworkFacts(owner, edges...), closureFrameworkFacts(held), closureFrameworkFacts(handler))
			require.Equal(t, tc.ref, seen, "held attribution on the Go reference must emit the Go chain token")
			requireFrameworkClosure(t, snap, handler, tc.want)
			if tc.ref {
				var partial *store_pebble.ErrLinksNotAvailable
				require.ErrorAs(t, snap.RequireRelationCoverageContext(t.Context(), []string{"go"}, []string{owner.FilePath}), &partial)
				require.Equal(t, []store_pebble.RebuildIsolationAffectedScope{{
					FilePath: owner.FilePath, SupportedLanguage: "go", DeferredLanguage: "python", Cause: "held-endpoint", Count: 1,
				}}, partial.Affected)
			} else {
				requireFrameworkClosure(t, snap, owner, "")
			}
		})
	}
}
