package resolver

import (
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
	ctx := t.Context()
	b, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "build"), store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	const incarnation = "0198abcd-0123-7abc-8def-0123456789ab"
	head, err := store_pebble.OpenHead(filepath.Join(t.TempDir(), "head"), incarnation, store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, head.Close()) })
	var inputs []store_pebble.ManifestFile
	var deferred []string
	keep := func(string) (bool, error) { return true, nil }
	for _, f := range facts {
		language := f.EffectiveLanguage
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
	require.NoError(t, b.FinishRebuildRelationClosures(ctx))
	require.NoError(t, b.RestoreRebuildDeclarations(ctx))
	require.NoError(t, b.CheckRebuildIsolationCoverage(deferred))
	relations, err := b.PrepareRelations(ctx, t.TempDir(), base, nil)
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

func TestRebuildFrameworkClosureCompetingDeclarations(t *testing.T) {
	for _, tc := range []struct {
		name, heldName, heldFile, language, liveName, to string
		heldKind, liveKind                               graph.NodeKind
		edgeKind                                         graph.EdgeKind
		meta                                             map[string]any
	}{
		{"ngrx", "LoadUsers", "api/events.py", "python", "LoadUsers", "unresolved::*.LoadUsers", graph.KindType, graph.KindVariable, graph.EdgeCalls,
			map[string]any{"via": ngrxEffectVia, "ngrx_action": "LoadUsers"}},
		{"express", "auth", "api/middleware/legacy.py", "python", "authMiddleware", "unresolved::authMiddleware", graph.KindFunction, graph.KindFunction, graph.EdgeCalls,
			map[string]any{"express_handler_ref": true, "express_ref_name": "authMiddleware"}},
		{"react member head", "AuthContext", "api/context/legacy.vue", "vue", "AuthContext", "unresolved::AuthContext.Provider", graph.KindType, graph.KindType, graph.EdgeRendersChild, nil},
		{"react suffix and package", "Auth", "api/context/legacy.rb", "ruby", "AuthProvider", "unresolved::AuthProvider", graph.KindPackage, graph.KindType, graph.EdgeRendersChild, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := closureFrameworkNode("site/consumer.tsx", "Render", "typescript", graph.KindFunction)
			live := closureFrameworkNode("client/actions.ts", tc.liveName, "typescript", tc.liveKind)
			held := closureFrameworkNode(tc.heldFile, tc.heldName, tc.language, tc.heldKind)
			other := closureFrameworkNode("other/clean.ts", "Clean", "typescript", graph.KindFunction)
			site := &graph.Edge{From: caller.ID, To: tc.to, FilePath: caller.FilePath, Kind: tc.edgeKind, Meta: tc.meta}
			rules := RebuildRelationClosureRules(AllFrameworkSynthesizers(), nil)
			snap := sealFrameworkClosure(t, rules, closureFrameworkFacts(caller, site), closureFrameworkFacts(live), closureFrameworkFacts(held), closureFrameworkFacts(other))
			requireFrameworkClosure(t, snap, caller, tc.language)
			requireFrameworkClosure(t, snap, live, tc.language)
			requireFrameworkClosure(t, snap, other, "")
		})
	}
}

func TestRebuildFrameworkClosureTemporalAnnotation(t *testing.T) {
	for _, annotation := range []string{javaActivityMethodID, "annotation::java::Deprecated"} {
		t.Run(annotation, func(t *testing.T) {
			caller := closureFrameworkNode("queue/dispatch.go", "Dispatch", "go", graph.KindFunction)
			other := closureFrameworkNode("worker/control.go", "Control", "go", graph.KindFunction)
			held := closureFrameworkNode("ledger/Charge.java", "pay", "java", graph.KindMethod)
			anno := &graph.Node{ID: annotation, Name: "Annotation", Kind: graph.KindType, Language: "java", FilePath: held.FilePath}
			e := &graph.Edge{From: held.ID, To: anno.ID, Kind: graph.EdgeAnnotated, FilePath: held.FilePath, Meta: map[string]any{"args": `name = "ChargeCard"`}}
			rules := RebuildRelationClosureRules(AllFrameworkSynthesizers(), nil)
			snap := sealFrameworkClosure(t, rules, closureFrameworkFacts(caller, rebuildTemporalOracleStub(caller.FilePath, caller.ID, "ChargeCard")),
				closureFrameworkFacts(other), rebuildEventFacts(held.FilePath, held.Language, []*graph.Node{held, anno}, e))
			want := ""
			if annotation == javaActivityMethodID {
				want = "java"
			}
			requireFrameworkClosure(t, snap, caller, want)
			requireFrameworkClosure(t, snap, other, "")
		})
	}
}

func TestRebuildFrameworkClosureLaravelListenMap(t *testing.T) {
	provider := closureFrameworkNode("api/Provider.php", "Provider", "php", graph.KindType)
	provider.Meta = map[string]any{"laravel_listen_map": `App\Paid=>App\Audit;App\Refunded=>App\Refund`}
	listener := closureFrameworkNode("listeners/audit.ts", "Audit", "typescript", graph.KindType)
	handle := closureFrameworkNode(listener.FilePath, "handle", "typescript", graph.KindMethod)
	other := closureFrameworkNode("other/control.ts", "Control", "typescript", graph.KindFunction)
	member := &graph.Edge{From: handle.ID, To: listener.ID, FilePath: listener.FilePath, Kind: graph.EdgeMemberOf}
	rules := RebuildRelationClosureRules(AllFrameworkSynthesizers(), nil)
	snap := sealFrameworkClosure(t, rules, closureFrameworkFacts(provider), closureFrameworkFacts(other),
		rebuildEventFacts(listener.FilePath, listener.Language, []*graph.Node{listener, handle}, member))
	requireFrameworkClosure(t, snap, listener, "php")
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
			rules := RebuildRelationClosureRules(AllFrameworkSynthesizers(), nil)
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
		name, heldName, target string
		heldKind               graph.NodeKind
		heldMeta, callMeta     map[string]any
	}{
		{"redux thunk dispatch", "load", "unresolved::*.load", graph.KindFunction,
			map[string]any{"redux_thunk": "load"}, map[string]any{"via": reduxThunkVia, "thunk_dispatch": "load"}},
		{"express class", "UsersController", "unresolved::list", graph.KindType,
			nil, map[string]any{"express_handler_ref": true, "express_ref_class": "UsersController", "express_ref_method": "list"}},
		{"store getter", "useCart", "unresolved::*.checkout", graph.KindVariable,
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
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(AllFrameworkSynthesizers(), nil), facts...)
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
	snap := sealFrameworkClosure(t, RebuildRelationClosureRules(AllFrameworkSynthesizers(), nil),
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
	snap := sealFrameworkClosure(t, RebuildRelationClosureRules(AllFrameworkSynthesizers(), nil),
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
			requireFrameworkClosure(t, snap, other, "")
		})
	}
}
