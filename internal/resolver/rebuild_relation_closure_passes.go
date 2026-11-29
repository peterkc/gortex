package resolver

import (
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// Cross-pass dependency table (native order: framework_synth.go:1136–1273).
//
//	Producer                 Output consumed by later fallback
//	Main + guard             settled/reverted Calls, References, MemberOf,
//	                         hierarchy (resolver.go:4032–4040, 4205–4246;
//	                         cross_pkg_guard.go:117–190): Temporal, Observer, Factory.
//	gRPC, Temporal           reindexed Calls (grpc_stub_calls.go:116–140;
//	                         temporal_calls.go:550–570): Observer, residual Factory.
//	Events                   added Calls (event_channel_calls.go:133–178): Observer.
//	SwiftObjC                References and Implements (swift_objc_bridge.go:94–185):
//	                         Observer; Factory through existing adopter bridge.
//	ReactNative, pairing     Calls/References (react_native_bridge.go:63–107;
//	                         react_native_native_pairing.go:64–109): Observer.
//	Observer                 added Calls (observer_channel.go:160–175); no factory site.
//	Later residual binders   reindex raw Calls/References: Factory (table below).
//	Gin                      only reads node declarations (gin_middleware.go:35–62).
//	Events                   only reads Emits/ListensOn (event_channel_calls.go:73–100).
//	Guard                    precedes frameworks (rebuild_link_main.go:158–167).
//
// Each bridge consumes the original held key, not another bridge's output.
// Dynamic name and path keys are recorded at the live input site below.
// Import path and guard-scope routes use file-local destinations, except the
// explicit live Temporal wrapper guard-scope route. Raw site-name and receiver
// keys retain the exact global endpoint joins.
var rebuildPassObserverInputs = []struct {
	pass string
	keys []string
}{
	{SynthGRPCStub, []string{"framework-role:grpc"}},
	{SynthEventChannel, []string{"events", "framework-marker:" + SynthEventChannel}},
	{SynthSwiftObjC, []string{"framework-marker:" + frameworkMarkerSwift, "framework-marker:" + frameworkMarkerObjC}},
	{SynthReactNative, []string{"framework-role:rn"}},
	{SynthReactNativePair, []string{"framework-role:rn"}},
}

// These earlier passes can settle a raw factory candidate or supply a
// hierarchy edge. Add-only Calls/References without receiver_expr cannot
// enter the frozen factory site census.
var rebuildPassFactoryInputs = []struct {
	pass string
	keys []string
}{
	{SynthGRPCStub, []string{"framework-role:grpc"}},
	{SynthTemporalStub, []string{rebuildRelationTemporalForwarding, rebuildRelationTemporalHeldConst, rebuildRelationTemporalConstAlias}},
	{SynthSQLCallsite, []string{"framework-role:sql"}},
	{SynthStoreFactory, []string{"framework-role:store", "framework-role:store_binding"}},
	{SynthObjectRegistry, []string{"framework-role:registry"}},
	{SynthRTKQuery, []string{"framework-role:rtk"}},
	{SynthVuexDispatch, []string{"framework-role:vuex"}},
	{SynthCelery, []string{"framework-role:celery"}},
	{SynthSpringEvent, []string{"framework-role:spring"}},
	{SynthMediatR, []string{"framework-role:mediatr"}},
	{SynthSidekiq, []string{"framework-role:sidekiq", "framework-marker:" + SynthSidekiq}},
	{SynthLaravelEvent, []string{"framework-role:laravel", "framework-marker:" + SynthLaravelEvent}},
	{SynthFnPointerDispatch, []string{"framework-role:fnptr"}},
	{SynthExpressResolve, []string{"framework-role:express", "framework-role:express_ref"}},
	{SynthReactResolve, []string{"framework-role:react"}},
	{SynthFastAPIResolve, []string{"framework-role:fastapi"}},
	{SynthRailsResolve, []string{"framework-role:recv_const"}},
	{SynthGodotAutoload, []string{"framework-role:gd", "framework-marker:" + frameworkMarkerGDScript}},
	{SynthGodotPreloadAlias, []string{"framework-role:gd", "framework-marker:" + frameworkMarkerGDScript}},
	{SynthSwiftUIResolve, []string{"framework-marker:" + SynthSwiftUIResolve}},
	{SynthUIKitResolve, []string{"framework-marker:" + SynthUIKitResolve}},
	{SynthVaporResolve, []string{"framework-marker:" + SynthVaporResolve}},
}

func rebuildPassBridgeKeys(bridge store_pebble.RebuildRelationClosureBridge, kind store_pebble.RebuildRelationClosure, keys []string, to string) error {
	for _, key := range keys {
		if err := bridge(kind, key, store_pebble.RebuildRelationPass, to); err != nil {
			return err
		}
	}
	return nil
}

// File keys are destinations only: an import path match is an original
// seed, not a second bridge from the guard's propagated activation.
func rebuildPassFileKey(pass, file string) string {
	if file == "" {
		return ""
	}
	return "pass-file:" + pass + "\x00" + file
}

func rebuildPassCallerFile(e *graph.Edge, source *graph.Node) string {
	if source != nil && source.FilePath != "" {
		return source.FilePath
	}
	return e.FilePath
}

func rebuildPassObserverSite(e *graph.Edge, source, target *graph.Node) bool {
	return rebuildObserverMutationEdge(e, source, target) ||
		e.Kind == graph.EdgeCalls && rebuildObserverRegistrarKey(e, target) != "" ||
		(e.Kind == graph.EdgeReads || e.Kind == graph.EdgeReferences) && (graph.ObserverCallable(target) || rebuildObserverUnresolvedCallback(e) != "")
}

func rebuildPassTemporalWrapper(e *graph.Edge) bool {
	kind, _ := e.Meta["temporal_kind"].(string)
	param, _ := e.Meta["temporal_name_param"].(string)
	return e.Kind == graph.EdgeCalls && e.From != "" && e.Meta["via"] == "temporal.stub" && kind != "" && param != ""
}

func rebuildRelationPassRules(rules store_pebble.RebuildRelationClosureRules, selection FrameworkSynthesizerSelection,
	importKeys func(*graph.Edge) ([]string, []string, string, error),
) store_pebble.RebuildRelationClosureRules {
	observer := selection.allows(SynthObserverChannel)
	factory := selection.allows(SynthFactoryChain)
	temporal := selection.allows(SynthTemporalStub)
	if !observer && !factory && !temporal {
		return rules
	}
	const pass = store_pebble.RebuildRelationPass
	nodeBridge, edgeBridge, edge := rules.NodeBridge, rules.Bridge, rules.Edge
	observerPresent := false
	rules.NodeBridge = func(n *graph.Node, bridge store_pebble.RebuildRelationClosureBridge) error {
		if nodeBridge != nil {
			if err := nodeBridge(n, bridge); err != nil {
				return err
			}
		}
		if !observer || frameworkObserverRole(n) == 0 {
			return nil
		}
		observerPresent = true
		for _, row := range rebuildPassObserverInputs {
			if selection.allows(row.pass) {
				if err := rebuildPassBridgeKeys(bridge, pass, row.keys, rebuildObserverEndpoints); err != nil {
					return err
				}
			}
		}
		if temporal && n.Language == "go" && frameworkObserverRole(n)&frameworkObserverRegistrarRole != 0 && rebuildRelationTemporalCallableFallback(n) {
			return rebuildPassBridgeKeys(bridge, pass, []string{rebuildRelationTemporalForwarding, rebuildRelationTemporalHeldCaller}, rebuildObserverEndpoints)
		}
		return nil
	}
	// The store attributes a live site's projection to its recorder and
	// endpoints. Key it by the caller, not by the destination declaration.
	rules.Edge = func(e *graph.Edge, source, target *graph.Node, held bool, emit store_pebble.RebuildRelationClosureEmit, seed store_pebble.RebuildRelationClosureSeed) error {
		if err := edge(e, source, target, held, emit, seed); err != nil || held {
			return err
		}
		file := rebuildPassCallerFile(e, source)
		if factory {
			var site bool
			if err := rebuildRelationFactorySite(e, func(_, _ string) error { site = true; return nil }); err != nil {
				return err
			}
			if site || e.Kind == graph.EdgeImplements || e.Kind == graph.EdgeExtends || e.Kind == graph.EdgeMemberOf {
				if err := emit(pass, rebuildPassFileKey(SynthFactoryChain, file)); err != nil {
					return err
				}
			}
		}
		if observerPresent && rebuildPassObserverSite(e, source, target) {
			if err := emit(pass, rebuildPassFileKey(SynthObserverChannel, file)); err != nil {
				return err
			}
		}
		if temporal {
			return rebuildRelationTemporalSite(func(kind store_pebble.RebuildRelationClosure, key string) error {
				if kind == pass && key == rebuildRelationTemporalForwarding {
					return emit(pass, rebuildPassFileKey(SynthTemporalStub, file))
				}
				return nil
			}, e, source, target, false)
		}
		return nil
	}
	rules.Bridge = func(e *graph.Edge, source, target *graph.Node, bridge store_pebble.RebuildRelationClosureBridge) error {
		if err := edgeBridge(e, source, target, bridge); err != nil {
			return err
		}
		if observer && temporal && e.Kind == graph.EdgeCalls && e.From != "" && e.Meta["via"] == "temporal.register" {
			name, _ := e.Meta["temporal_name"].(string)
			kind, _ := e.Meta["temporal_kind"].(string)
			plural, _ := e.Meta["temporal_register_plural"].(bool)
			if name != "" && kind != "" && (plural || observerRegistrarRe.MatchString(name)) {
				if err := rebuildPassBridgeKeys(bridge, pass, []string{rebuildRelationTemporalForwarding, rebuildRelationTemporalHeldCaller}, rebuildObserverEndpoints); err != nil {
					return err
				}
			}
		}
		var outputs []string
		var factorySite bool
		if factory {
			if err := rebuildRelationFactorySite(e, func(_, _ string) error { factorySite = true; return nil }); err != nil {
				return err
			}
			if factorySite || e.Kind == graph.EdgeImplements || e.Kind == graph.EdgeExtends || e.Kind == graph.EdgeMemberOf {
				outputs = append(outputs, rebuildFactoryConformance)
			}
			if factorySite {
				for _, row := range rebuildPassFactoryInputs {
					if selection.allows(row.pass) {
						if err := rebuildPassBridgeKeys(bridge, pass, row.keys, rebuildFactoryConformance); err != nil {
							return err
						}
					}
				}
			}
		}
		if observerPresent && rebuildPassObserverSite(e, source, target) {
			outputs = append(outputs, rebuildObserverEndpoints)
		}
		// Only a live name-parameter stub can forward a changed main/guard
		// winner. Bridge its original keys directly: a propagated held-caller
		// token cannot activate another bridge.
		if temporal && rebuildPassTemporalWrapper(e) {
			outputs = append(outputs, rebuildRelationTemporalForwarding)
		}
		file := rebuildPassCallerFile(e, source)
		// A direct guard-type hit and a raw import key are separate original
		// inputs; the guard-import output cannot feed another hop.
		repo, _, receiver, role, _ := rebuildGuardSite(e, source)
		for _, output := range outputs {
			if err := rebuildRelationSiteNames(func(kind store_pebble.RebuildRelationClosure, key string) error {
				return bridge(kind, key, pass, output)
			}, e, source, target, false, false); err != nil {
				return err
			}
			if role != "" {
				if err := bridge(store_pebble.RebuildRelationName, rebuildGuardReceiverKey(repo, receiver), pass, output); err != nil {
					return err
				}
			}
			guardOutput := output
			switch output {
			case rebuildFactoryConformance:
				guardOutput = rebuildPassFileKey(SynthFactoryChain, file)
			case rebuildObserverEndpoints:
				guardOutput = rebuildPassFileKey(SynthObserverChannel, file)
			}
			if err := bridge(store_pebble.RebuildRelationGuardReexport, store_pebble.RebuildRelationGuardScope, pass, guardOutput); err != nil {
				return err
			}
		}
		if e.Kind == graph.EdgeImports || e.Kind == graph.EdgeReExports {
			keys, _, unproved, err := importKeys(e)
			if err != nil {
				return err
			}
			keys = append(append([]string(nil), keys...), unproved)
			file := jsTSImportCallerFile(e)
			if observerPresent {
				if err := rebuildPassBridgeKeys(bridge, store_pebble.RebuildRelationPath, keys, rebuildPassFileKey(SynthObserverChannel, file)); err != nil {
					return err
				}
			}
			if factory {
				if err := rebuildPassBridgeKeys(bridge, store_pebble.RebuildRelationPath, keys, rebuildPassFileKey(SynthFactoryChain, file)); err != nil {
					return err
				}
			}
			if temporal {
				return rebuildPassBridgeKeys(bridge, store_pebble.RebuildRelationPath, keys, rebuildPassFileKey(SynthTemporalStub, file))
			}
		}
		return nil
	}
	return rules
}
