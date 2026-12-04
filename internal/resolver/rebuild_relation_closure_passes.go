package resolver

import (
	"fmt"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// Cross-pass dependency table (native order: framework_synth.go:1136–1283).
//
//	Producer                 Output consumed by later fallback
//	Main + guard             settled/reverted Calls, References, MemberOf,
//	                         hierarchy (resolver.go:4032–4040, 4205–4246;
//	                         cross_pkg_guard.go:117–190): receiver mutation, Observer,
//	                         Factory, React, Express, RTK Query and Macro.
//	gRPC, Temporal           reindexed Calls (grpc_stub_calls.go:116–140;
//	                         temporal_calls.go:550–570): Observer, residual Factory.
//	Events                   added Calls (event_channel_calls.go:133–178): Observer.
//	SwiftObjC                References and Implements (swift_objc_bridge.go:94–185):
//	                         Observer; Factory through existing adopter bridge.
//	ReactNative, pairing     Calls/References (react_native_bridge.go:63–107;
//	                         react_native_native_pairing.go:64–109): Observer.
//	Observer                 added Calls (observer_channel.go:160–175); no factory site.
//	Earlier framework rows   can settle frozen factory candidates (input table below).
//	Gin                      only reads node declarations (gin_middleware.go:35–62).
//	Events                   only reads Emits/ListensOn (event_channel_calls.go:73–100).
//	Guard                    precedes frameworks (rebuild_link_main.go:158–167).
//
// Raw residual or settled-result consumers (49 native registrations audited,
// 46 worker turns; see framework_synth.go:1136–1283 and rebuild_build_worker.go:656–1046):
//
//	Receiver mutation  Settled receiver calls → fields and method sources
//	                   (internal/indexer/receiver_mutations.go:159–288).
//	Observer           Registrar Calls and callback Reads/References
//	                   (observer_channel.go:61–117,132–149).
//	Temporal           Guard-sensitive incoming Go Calls to same-name wrappers
//	                   (temporal_calls.go:210–241,259–301).
//	RTK Query          Residual component Calls → generated hook names (rtk_query_calls.go:47–76).
//	Macro              Residual use Calls and settled body Calls → repo/name cohorts
//	                   (macro_expansion_calls.go:94–179,233–279).
//	Express            Marked residual Calls → primary names or class/member keys
//	                   (express_resolve.go:35–76,98–155).
//	React              Residual Calls/References/RendersChild → primary names (react_resolve.go:54–88).
//	Factory            Residual receiver_expr Calls/References → terminal member (chain_factory.go:41–108).
//
// Store Factory, Object Registry and GoFrame re-elect from tags despite a
// main binding (store_factory_calls.go:42–85, object_registry_calls.go:93–117,
// goframe_route_calls.go:38–58). SvelteKit pairs route files (sveltekit_load.go:20–83).
// Accepted residual: GoFrame HandlesRoute mirrors depend on whether the old
// target already matched (goframe_route_calls.go:92–120). MemberOf dependence
// for Object Registry is separate from the residual-call path.
//
// Configured-extractor residuals: FastAPI (fastapi_resolve.go:40–106), Rails
// (rails_resolve.go:48–106), Godot autoload/preload (gdscript_autoload.go:30–87,
// gdscript_preload_alias.go:30–68), SwiftUI/UIKit/Vapor (swiftui_resolve.go:28–114,
// uikit_resolve.go:33–120, vapor_resolve.go:26–115) and settled C# interface
// calls (csharp_iface_dispatch.go:116–175). No stock binding flip was established
// for SetState target spelling (react_setstate.go:40–125) or Django's descriptor
// claimant (django_descriptor.go:31–116). Non-path re-exports in configured
// receipts can evade the Path marker (rebuild_relation_closure.go:143–148).
// A propagated macro use can miss a body callee that main settles later;
// stock C macro declarations are held, and expansion outputs cannot bridge.
// Accepted residual: receiver mutations can share an owner key across language
// groups (internal/indexer/receiver_mutations.go:receiverOwnerKey).
// Godot connections and Rust scope
// have no rebuild turn (godot_scene_connections.go:34–95, rust_scope.go:71–156).
//
// Import and guard scope can activate a file token. A selected live call
// site can record outputs for that token; those outputs cannot feed bridges.
// Exact main-name and guard-receiver inputs still bridge directly.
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

// Main retains the Ref kind when the guard reverts a promoted read.
func rebuildPassReferenceSite(e *graph.Edge, source *graph.Node) bool {
	if isCallLikeEdge(e.Kind) {
		return true
	}
	if e.Kind != graph.EdgeReads {
		return false
	}
	_, name, _, _, _ := rebuildGuardSite(e, source)
	return name != ""
}

func rebuildPassFactorySite(e *graph.Edge, source *graph.Node, visit func(string, string) error) error {
	if e.Kind == graph.EdgeReads && rebuildPassReferenceSite(e, source) {
		ref := *e
		ref.Kind = graph.EdgeReferences
		e = &ref
	}
	return rebuildRelationFactorySite(e, visit)
}

func rebuildPassReactSite(e *graph.Edge, source *graph.Node) []string {
	if source == nil || !isReactSourceFile(source.FilePath) || e.Kind != graph.EdgeRendersChild && !rebuildPassReferenceSite(e, source) {
		return nil
	}
	via, _ := e.Meta["via"].(string)
	head, suffix, _, ok := reactResolveEdgeShape(e.To, via)
	if !ok {
		return nil
	}
	return dirConventionNames(head, suffix)
}

func rebuildPassExpressSite(e *graph.Edge) []string {
	if e.Kind != graph.EdgeCalls {
		return nil
	}
	class, method, name, ok := expressHandlerKey(e)
	if !ok {
		return nil
	}
	if class != "" && method != "" {
		return []string{class, class + "\x00" + method}
	}
	if name != "" {
		return dirConventionNames(name, "Middleware")
	}
	return nil
}

func rebuildPassMacroSource(e *graph.Edge, source *graph.Node) string {
	if source != nil && source.Kind == graph.KindMacro && functionLikeMacro(source) && macroBodyCallee(e) != "" {
		return source.RepoPrefix + "\x00" + source.Name
	}
	return ""
}

const (
	rebuildPassReactCandidate   = "react-pass-candidate"
	rebuildPassExpressCandidate = "express-pass-candidate"
	rebuildPassRTKHook          = "rtk-pass-hook\x00"
	rebuildPassMutation         = "receiver-mutation"
	rebuildPassMacroUse         = "macro-use\x00"
	rebuildPassMacroBody        = "macro-body\x00"
)

// A held declaration alone cannot activate a candidate cohort. Keep its
// exact primary name on a separate input key until a real site looks it up.
func rebuildPassHeldConventionKey(key string) string { return "held-convention\x00" + key }

func rebuildPassMacroSite(e *graph.Edge, source, target *graph.Node) string {
	if e.Kind != graph.EdgeCalls || e.From == "" || e.To == "" {
		return ""
	}
	if target != nil && target.Kind == graph.KindMacro && functionLikeMacro(target) {
		return target.RepoPrefix + "\x00" + target.Name
	}
	if name := graph.UnresolvedName(e.To); source != nil && name != "" {
		return source.RepoPrefix + "\x00" + name
	}
	return ""
}

// A guard keep can give Temporal one exact wrapper ID; a revert can give it
// all the same-name wrappers. Direct argument keys cover matching register names.
// Accepted residual: main or guard winners can reach register-only targets via
// aliases, constants or later forwarding callers outside the forwarding cohort.
func rebuildPassTemporalIncoming(e *graph.Edge, emit store_pebble.RebuildRelationClosureEmit) error {
	var count int
	switch args := e.Meta["arg_names"].(type) {
	case []string:
		count = len(args)
	case []any:
		count = len(args)
	}
	usable := false
	for pos := range count {
		if name := argNameAt(e, pos); name != "" {
			usable = true
			if err := emit(store_pebble.RebuildRelationName, rebuildRelationTemporalRegisterKey(name)); err != nil {
				return err
			}
		}
	}
	if usable {
		return emit(store_pebble.RebuildRelationPass, rebuildRelationTemporalForwarding)
	}
	return nil
}

func rebuildRelationPassRules(rules store_pebble.RebuildRelationClosureRules, selection FrameworkSynthesizerSelection,
	importKeys func(*graph.Edge) ([]string, []string, string, error),
) store_pebble.RebuildRelationClosureRules {
	observer := selection.allows(SynthObserverChannel)
	factory := selection.allows(SynthFactoryChain)
	temporal := selection.allows(SynthTemporalStub)
	react := selection.allows(SynthReactResolve)
	macro := selection.allows(SynthMacroExpansion)
	express := selection.allows(SynthExpressResolve)
	rtk := selection.allows(SynthRTKQuery)
	const (
		name = store_pebble.RebuildRelationName
		pass = store_pebble.RebuildRelationPass
	)
	nodeBridge, edgeBridge, edge := rules.NodeBridge, rules.Bridge, rules.Edge
	macroPresent := false
	node := rules.Node
	rules.Node = func(n *graph.Node, held bool, emit store_pebble.RebuildRelationClosureEmit) error {
		if err := node(n, held, emit); err != nil {
			return err
		}
		if macro && n.Kind == graph.KindMacro && functionLikeMacro(n) {
			macroPresent = true
		}
		// Only the site's query strips suffixes. A declaration uses the
		// name actually indexed by the native convention lookup.
		if n.Name != "" && isConventionResolvable(n) {
			for _, candidate := range []struct {
				enabled bool
				prefix  string
			}{
				{react, rebuildPassReactCandidate},
				{express, rebuildPassExpressCandidate},
			} {
				if !candidate.enabled {
					continue
				}
				key := candidate.prefix + "\x00" + n.Name
				if held {
					key = rebuildPassHeldConventionKey(key)
				}
				if err := emit(name, key); err != nil {
					return err
				}
			}
		}
		if rtk && !held && n.Kind == graph.KindFunction && n.Name != "" {
			if _, generated := rtkQueryNode(n); generated {
				if err := emit(store_pebble.RebuildRelationName, rebuildPassRTKHook+n.WorkspaceID+"\x00"+n.Name); err != nil {
					return err
				}
				if err := emit(store_pebble.RebuildRelationName, rebuildPassRTKHook+n.Name); err != nil {
					return err
				}
			}
		}
		if !held && n.Kind == graph.KindField && n.Name != "" && nodeReceiverType(n) != "" {
			return emit(pass, rebuildPassMutation)
		}
		return nil
	}
	observerPresent := false
	// Like the whole-build import-directory census, cap charged retained
	// input at 64 MiB. The C++ replay census charges 64 bytes per map row
	// in addition to strings. This is a logical charge, not an RSS bound.
	const temporalCensusBytes, temporalRowCharge = 64 << 20, 64
	temporalRemaining := temporalCensusBytes
	// Native discovers unstamped wrappers through their own parameters.
	// Pair each live Go callable with its first parameter in this scan,
	// in either visit order. Count each owner once and cap each name at two.
	type paramOwner struct {
		name     string
		hasParam bool
	}
	temporalWrapperPresent := false
	var temporalOwners map[string]paramOwner
	var temporalCallableCount map[string]uint8
	if temporal {
		temporalOwners = make(map[string]paramOwner)
		temporalCallableCount = make(map[string]uint8)
	}
	if observer || temporal {
		rules.NodeBridge = func(n *graph.Node, bridge store_pebble.RebuildRelationClosureBridge) error {
			if nodeBridge != nil {
				if err := nodeBridge(n, bridge); err != nil {
					return err
				}
			}
			if temporal && n.Language == "go" {
				id := n.ID
				var name string
				var hasParam bool
				switch n.Kind {
				case graph.KindFunction, graph.KindMethod:
					name = n.Name
					kind, _ := n.Meta["temporal_wrapper_kind"].(string)
					param, _ := n.Meta["temporal_wrapper_param"].(string)
					temporalWrapperPresent = temporalWrapperPresent || name != "" && kind != "" && param != ""
				case graph.KindParam:
					var suffix string
					id, suffix, _ = strings.Cut(n.ID, "#param:")
					hasParam = id != "" && suffix != ""
				}
				if name != "" || hasParam {
					owner, exists := temporalOwners[id]
					if owner.name == "" || !owner.hasParam {
						charge := 0
						if !exists {
							charge = temporalRowCharge + len(id)
						}
						if name != "" {
							charge += len(name) - len(owner.name)
							owner.name = name
						}
						owner.hasParam = owner.hasParam || hasParam
						count := temporalCallableCount[owner.name]
						paired := owner.hasParam && owner.name != ""
						if paired && count == 0 {
							charge += temporalRowCharge + len(owner.name)
						}
						if charge > temporalRemaining {
							return fmt.Errorf("%w: Temporal closure owner census", store_pebble.ErrRebuildLinkInputSize)
						}
						temporalRemaining -= charge
						if hasParam {
							// Do not retain the uncharged parameter suffix.
							id = strings.Clone(id)
						}
						temporalOwners[id] = owner
						if paired && count < 2 {
							temporalCallableCount[owner.name]++
						}
					}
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
	}
	// Only unresolved mutation calls can change with a main or guard vote.
	// The fixpoint can carry a vote through calls on fields of another owner.
	mutationSite := func(e *graph.Edge, source, target *graph.Node) bool {
		return e.Kind == graph.EdgeCalls && graph.IsUnresolvedTarget(e.To) && rebuildObserverMutationEdge(e, source, target)
	}
	conventionSites := func(e *graph.Edge, source *graph.Node, visit func(string, string, []string) error) error {
		if react {
			if keys := rebuildPassReactSite(e, source); len(keys) != 0 {
				if err := visit(SynthReactResolve, rebuildPassReactCandidate+"\x00", keys); err != nil {
					return err
				}
			}
		}
		if express {
			if keys := rebuildPassExpressSite(e); len(keys) != 0 {
				return visit(SynthExpressResolve, rebuildPassExpressCandidate+"\x00", keys)
			}
		}
		return nil
	}
	forEachOutput := func(e *graph.Edge, source, target *graph.Node, emit func(string, store_pebble.RebuildRelationClosure, string) error) error {
		if err := conventionSites(e, source, func(id, prefix string, keys []string) error {
			for _, key := range keys {
				if err := emit(id, name, prefix+key); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if rtk && e.Kind == graph.EdgeCalls {
			if key, tagged := rtkQueryCall(e); !tagged && key != "" {
				if source != nil {
					key = source.WorkspaceID + "\x00" + key
				}
				if err := emit(SynthRTKQuery, name, rebuildPassRTKHook+key); err != nil {
					return err
				}
			}
		}
		if macroPresent {
			if key := rebuildPassMacroSite(e, source, target); key != "" {
				if err := emit(SynthMacroExpansion, pass, rebuildPassMacroBody+key); err != nil {
					return err
				}
			}
			if key := rebuildPassMacroSource(e, source); key != "" && graph.IsUnresolvedTarget(e.To) {
				if err := emit(SynthMacroExpansion, pass, rebuildPassMacroUse+key); err != nil {
					return err
				}
			}
		}
		if mutationSite(e, source, target) {
			return emit(rebuildPassMutation, pass, rebuildPassMutation)
		}
		return nil
	}
	// One predicate feeds the initial-seed bridge and the Temporal file-token expansion.
	temporalIncoming := func(e *graph.Edge, source *graph.Node, guardName string, emit store_pebble.RebuildRelationClosureEmit) error {
		callee, _ := e.Meta["callee"].(string)
		if temporalWrapperPresent && e.Kind == graph.EdgeCalls && source != nil && source.Language == "go" &&
			callee == guardName && temporalCallableCount[callee] == 2 {
			return rebuildPassTemporalIncoming(e, emit)
		}
		return nil
	}
	// Import/guard activation reaches a site's own files and these downstream
	// candidates in the same step. Factory's outgoing row is a rebind to its
	// terminal member even when the lookup walks conformance (chain_factory.go:94–108).
	rules.SiteExpand = func(e *graph.Edge, source, target *graph.Node, expand store_pebble.RebuildRelationClosureExpand) error {
		file := rebuildPassCallerFile(e, source)
		if factory {
			var terminal string
			if err := rebuildPassFactorySite(e, source, func(_, key string) error { terminal = key; return nil }); err != nil {
				return err
			}
			if terminal != "" {
				if err := expand(store_pebble.RebuildRelationFileToken(SynthFactoryChain, file), store_pebble.RebuildRelationName, terminal); err != nil {
					return err
				}
			}
		}
		if observerPresent && rebuildPassReferenceSite(e, source) && graph.IsUnresolvedTarget(e.To) && rebuildPassObserverSite(e, source, target) {
			if err := expand(store_pebble.RebuildRelationFileToken(SynthObserverChannel, file), pass, rebuildObserverEndpoints); err != nil {
				return err
			}
		}
		if temporalWrapperPresent {
			_, guardName, _, _, _ := rebuildGuardSite(e, source)
			if err := temporalIncoming(e, source, guardName, func(kind store_pebble.RebuildRelationClosure, key string) error {
				return expand(store_pebble.RebuildRelationFileToken(SynthTemporalStub, file), kind, key)
			}); err != nil {
				return err
			}
		}
		return forEachOutput(e, source, target, func(id string, kind store_pebble.RebuildRelationClosure, key string) error {
			return expand(store_pebble.RebuildRelationFileToken(id, file), kind, key)
		})
	}
	// The store attributes a live site's projection to its recorder and
	// endpoints. Key it by the caller, not by the destination declaration.
	rules.Edge = func(e *graph.Edge, source, target *graph.Node, held bool, emit store_pebble.RebuildRelationClosureEmit, seed store_pebble.RebuildRelationClosureSeed) error {
		if err := edge(e, source, target, held, emit, seed); err != nil {
			return err
		}
		if macroPresent {
			// Body presence, not the declaration alone, can change expansion.
			if key := rebuildPassMacroSource(e, source); key != "" {
				if held {
					return emit(pass, rebuildPassMacroUse+key)
				}
				if err := emit(pass, rebuildPassMacroBody+key); err != nil {
					return err
				}
			}
			if key := rebuildPassMacroSite(e, source, target); key != "" {
				if held {
					return emit(pass, rebuildPassMacroBody+key)
				}
				if err := emit(pass, rebuildPassMacroUse+key); err != nil {
					return err
				}
			}
		}
		// A real site can itself be held. Otherwise register the selected
		// caller/endpoint on the same cohorts as the declarations it reads.
		if err := conventionSites(e, source, func(_ string, prefix string, keys []string) error {
			for _, key := range keys {
				if err := emit(name, prefix+key); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if express && source != nil && e.Kind == graph.EdgeMemberOf && (source.Kind == graph.KindMethod || source.Kind == graph.KindFunction) {
			if class, ok := expressMemberOwner(e); ok {
				key := rebuildPassExpressCandidate + "\x00" + class + "\x00" + source.Name
				if held {
					key = rebuildPassHeldConventionKey(key)
				}
				if err := emit(name, key); err != nil {
					return err
				}
			}
		}
		if held {
			return nil
		}
		if e.Kind == graph.EdgeCalls && rebuildObserverMutationEdge(e, source, target) {
			if err := emit(pass, rebuildPassMutation); err != nil {
				return err
			}
		}
		file := rebuildPassCallerFile(e, source)
		if factory {
			var site bool
			if err := rebuildPassFactorySite(e, source, func(_, _ string) error { site = true; return nil }); err != nil {
				return err
			}
			if site {
				if err := emit(pass, store_pebble.RebuildRelationFileToken(SynthFactoryChain, file)); err != nil {
					return err
				}
			}
		}
		if observerPresent && rebuildPassReferenceSite(e, source) && rebuildPassObserverSite(e, source, target) {
			if err := emit(pass, store_pebble.RebuildRelationFileToken(SynthObserverChannel, file)); err != nil {
				return err
			}
		}
		if react && len(rebuildPassReactSite(e, source)) != 0 {
			if err := emit(pass, store_pebble.RebuildRelationFileToken(SynthReactResolve, file)); err != nil {
				return err
			}
		}
		if temporal {
			return rebuildRelationTemporalSite(func(kind store_pebble.RebuildRelationClosure, key string) error {
				if kind == pass && key == rebuildRelationTemporalForwarding {
					return emit(pass, store_pebble.RebuildRelationFileToken(SynthTemporalStub, file))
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
		if err := rebuildRelationFrameworkDispatchSites(e, source, selection, func(key string) error {
			return bridge(name, rebuildRelationDispatchInput(key), name, key)
		}); err != nil {
			return err
		}
		// One site can read two spellings (or a class and its method).
		// A held hit on either can change the result for the other.
		if err := conventionSites(e, source, func(_ string, prefix string, keys []string) error {
			for _, input := range keys {
				for _, output := range keys {
					if err := bridge(name, rebuildPassHeldConventionKey(prefix+input), name, prefix+output); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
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
			if err := rebuildPassFactorySite(e, source, func(_, _ string) error { factorySite = true; return nil }); err != nil {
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
		file := rebuildPassCallerFile(e, source)
		// A direct guard-type hit and a raw import key are separate original
		// inputs; the guard-import output cannot feed another hop.
		repo, guardName, receiver, role, _ := rebuildGuardSite(e, source)
		if err := temporalIncoming(e, source, guardName, func(kind store_pebble.RebuildRelationClosure, key string) error {
			if err := bridge(store_pebble.RebuildRelationGuardReexport, store_pebble.RebuildRelationGuardScope, kind, key); err != nil {
				return err
			}
			if role != "" {
				return bridge(store_pebble.RebuildRelationName, rebuildGuardReceiverKey(repo, receiver), kind, key)
			}
			return nil
		}); err != nil {
			return err
		}
		original := func(kind store_pebble.RebuildRelationClosure, output string) error {
			if err := rebuildRelationSiteNames(func(input store_pebble.RebuildRelationClosure, key string) error {
				return bridge(input, key, kind, output)
			}, e, source, target, false, false); err != nil {
				return err
			}
			if role != "" {
				return bridge(store_pebble.RebuildRelationName, rebuildGuardReceiverKey(repo, receiver), kind, output)
			}
			return nil
		}
		for _, output := range outputs {
			if err := original(pass, output); err != nil {
				return err
			}
		}
		guardScope := func(id string) error {
			return bridge(store_pebble.RebuildRelationGuardReexport, store_pebble.RebuildRelationGuardScope, pass, store_pebble.RebuildRelationFileToken(id, file))
		}
		if err := forEachOutput(e, source, target, func(id string, kind store_pebble.RebuildRelationClosure, key string) error {
			if err := original(kind, key); err != nil {
				return err
			}
			if guardName != "" {
				return guardScope(id)
			}
			return nil
		}); err != nil {
			return err
		}
		if macroPresent {
			// An original held use can reach a body callee that main will
			// settle later. Project the same candidate keys as a held site.
			if key := rebuildPassMacroSource(e, source); key != "" && graph.IsUnresolvedTarget(e.To) {
				if err := rebuildRelationSiteNames(func(kind store_pebble.RebuildRelationClosure, output string) error {
					return bridge(pass, rebuildPassMacroBody+key, kind, output)
				}, e, source, target, true, false); err != nil {
					return err
				}
			}
			if key := rebuildPassMacroSite(e, source, target); key != "" {
				if err := bridge(pass, rebuildPassMacroUse+key, pass, rebuildPassMacroBody+key); err != nil {
					return err
				}
			}
		}
		if guardName != "" {
			if factorySite {
				if err := guardScope(SynthFactoryChain); err != nil {
					return err
				}
			}
			if observerPresent && rebuildPassObserverSite(e, source, target) {
				if err := guardScope(SynthObserverChannel); err != nil {
					return err
				}
			}
		}
		if e.Kind == graph.EdgeImports || e.Kind == graph.EdgeReExports {
			keys, _, unproved, err := importKeys(e)
			if err != nil {
				return err
			}
			keys = append(append([]string(nil), keys...), unproved)
			file := jsTSImportCallerFile(e)
			for _, route := range []struct {
				id      string
				enabled bool
			}{
				{SynthObserverChannel, observerPresent},
				{SynthFactoryChain, factory},
				{SynthReactResolve, react},
				{SynthMacroExpansion, macroPresent},
				{SynthTemporalStub, temporal},
				{SynthExpressResolve, express},
				{SynthRTKQuery, rtk},
				{rebuildPassMutation, true},
			} {
				if route.enabled {
					if err := rebuildPassBridgeKeys(bridge, store_pebble.RebuildRelationPath, keys, store_pebble.RebuildRelationFileToken(route.id, file)); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	return rules
}
