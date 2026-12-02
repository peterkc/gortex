package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func rebuildRelationFrameworkDeclaration(emit store_pebble.RebuildRelationClosureEmit, n *graph.Node, held, frameworks bool) error {
	// The framework selectors with language-independent name
	// indexes can also use ordinary declarations. Require an
	// actual site/role on the opposite side of this join.
	if frameworks {
		if err := rebuildRelationNames(rebuildRelationFrameworkNames(emit, held, true), n.Name, n.QualName); err != nil {
			return err
		}
		if n.Kind == graph.KindFunction && n.Language == "sql" {
			if err := emit(store_pebble.RebuildRelationName, "sqlfn:"+n.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

func rebuildRelationFrameworkFile(emit store_pebble.RebuildRelationClosureEmit, n *graph.Node, held, frameworks bool) error {
	if held && frameworks && languageFamily(n.Language) != "" {
		return emit(store_pebble.RebuildRelationPass, "family-census")
	}
	return nil
}

func rebuildRelationFrameworkNode(emit store_pebble.RebuildRelationClosureEmit, n *graph.Node, held bool, selection FrameworkSynthesizerSelection) error {
	if selection.none() {
		return nil
	}
	if selection.allows(SynthGinMiddleware) && rebuildRelationFrameworkCallable(n) {
		if held && n.Name != "" {
			if err := emit(store_pebble.RebuildRelationName, rebuildRelationGinHandlerKey(n.Name)); err != nil {
				return err
			}
		}
		// A held registered name can affect any eligible callable through
		// the shared cap, not just its dispatcher or same-named candidates.
		if !held {
			if err := emit(store_pebble.RebuildRelationPass, rebuildRelationGinFanout); err != nil {
				return err
			}
		}
	}
	if err := rebuildRelationFrameworkCompetitors(emit, n, held, selection); err != nil {
		return err
	}
	if selection.allows(SynthTemporalStub) {
		if err := rebuildRelationTemporalCandidate(emit, n, held); err != nil {
			return err
		}
	}
	if selection.allows(SynthFnValue) && rebuildRelationFrameworkCallable(n) {
		if err := rebuildRelationFnValueName(emit, held, true, n.Name); err != nil {
			return err
		}
	}
	// KindPackage also participates in the native convention name index.
	if n.Kind == graph.KindPackage && isConventionResolvable(n) {
		if err := rebuildRelationNames(rebuildRelationFrameworkNames(emit, held, true), n.Name); err != nil {
			return err
		}
	}
	if err := rebuildRelationTags(rebuildRelationFrameworkNames(emit, held, true), n.Meta, false); err != nil {
		return err
	}
	if err := rebuildRelationTags(rebuildRelationFrameworkNames(emit, held, false), n.Meta, false); err != nil {
		return err
	}
	if held && languageFamily(n.Language) != "" {
		if err := emit(store_pebble.RebuildRelationPass, "family-census"); err != nil {
			return err
		}
	}
	markers := make(map[string]int)
	recordFrameworkNodeCandidates(markers, n, frameworkLanguageFamily(n.Language))
	for marker := range markers {
		if !strings.HasPrefix(marker, frameworkMarkerStrictFamilyPrefix) {
			if err := emit(store_pebble.RebuildRelationPass, "framework-marker:"+marker); err != nil {
				return err
			}
		}
	}
	return rebuildRelationFrameworkRoles(emit, n.Meta, selection)
}

// A held declaration seeds its input key. Only a dispatch site promotes
// that seed to the candidate cohort. A held dispatch site seeds it directly.
func rebuildRelationFrameworkCompetitors(emit store_pebble.RebuildRelationClosureEmit, n *graph.Node, held bool, selection FrameworkSynthesizerSelection) error {
	candidate := func(key string) error {
		if held {
			key = rebuildRelationDispatchInput(key)
		}
		return emit(store_pebble.RebuildRelationName, key)
	}
	if selection.allows(SynthNgRxEffect) && n.Name != "" {
		switch n.Kind {
		case graph.KindVariable, graph.KindConstant, graph.KindFunction, graph.KindType:
			if err := candidate("ngrx-action:" + n.WorkspaceID + "\x00" + n.Name); err != nil {
				return err
			}
			if err := candidate("ngrx-action-any\x00" + n.Name); err != nil {
				return err
			}
		}
	}
	if !selection.allows(SynthStoreFactory) {
		return nil
	}
	binding, _ := storeFactoryAction(n)
	switch n.Kind {
	case graph.KindVariable, graph.KindFunction, graph.KindConstant:
		if binding == "" && isStoreFactoryGetter(n, n.Name) {
			binding = n.Name
		}
	}
	if binding != "" {
		return candidate("store-getter\x00" + binding)
	}
	return nil
}

func rebuildRelationDispatchInput(key string) string { return "held-dispatch\x00" + key }

func rebuildRelationFrameworkDispatchSites(e *graph.Edge, source *graph.Node, selection FrameworkSynthesizerSelection, visit func(string) error) error {
	if e.Kind == graph.EdgeCalls && selection.allows(SynthNgRxEffect) {
		if action := ngRxEffectAction(e); action != "" {
			// Native keeps all candidates if the caller node is missing.
			scope := "ngrx-action-any"
			if source != nil {
				scope = "ngrx-action:" + source.WorkspaceID
			}
			if err := visit(scope + "\x00" + action); err != nil {
				return err
			}
		}
	}
	if !selection.allows(SynthStoreFactory) {
		return nil
	}
	binding, _ := e.Meta["store_binding"].(string)
	if binding == "" {
		return nil
	}
	// Stock extractors stamp store_binding only on Store Factory calls.
	// Other reducers can also call pickStoreAction on configured facts.
	// Keep their explicit binding, not just the Store Factory via tag.
	switch e.Kind {
	case graph.EdgeCalls:
		if e.Meta["via"] == storeFactoryVia {
			if _, action := storeFactoryCall(e); action == "" {
				return nil
			}
		}
	case graph.EdgeReferences:
		if _, copyFrom, fn := fnPtrRegistration(e); copyFrom != "" || fn == "" {
			return nil
		}
	default:
		return nil
	}
	return visit("store-getter\x00" + binding)
}

func rebuildRelationFrameworkEdge(emit store_pebble.RebuildRelationClosureEmit, e *graph.Edge, source, target *graph.Node, held bool, selection FrameworkSynthesizerSelection) error {
	if selection.none() {
		return nil
	}
	if err := rebuildRelationFrameworkDispatchSites(e, source, selection, func(key string) error {
		return emit(store_pebble.RebuildRelationName, key)
	}); err != nil {
		return err
	}
	if selection.allows(SynthTemporalStub) {
		if err := rebuildRelationTemporalSite(emit, e, source, target, held); err != nil {
			return err
		}
	}
	fnValue := graph.IsFnValuePlaceholder(e.To)
	if fnValue && selection.allows(SynthFnValue) {
		if err := rebuildRelationFnValueName(emit, held, false, rebuildFnValueSite(e).Name); err != nil {
			return err
		}
	}
	if err := rebuildRelationTags(rebuildRelationFrameworkNames(emit, held, false), e.Meta, fnValue); err != nil {
		return err
	}
	switch e.Kind {
	case graph.EdgeAnnotated:
		if source != nil && selection.allows(SynthTemporalStub) {
			iface, method := temporalRoleForJavaAnnotation(e.To)
			if iface != "" && source.Kind == graph.KindInterface ||
				method != "" && (source.Kind == graph.KindMethod || source.Kind == graph.KindFunction) {
				// The annotation can move a Go dispatch or add a Java-to-Go call.
				if err := emit(store_pebble.RebuildRelationPass, rebuildRelationTemporalForwarding); err != nil {
					return err
				}
				return emit(store_pebble.RebuildRelationPass, "framework-role:temporal")
			}
		}
	case graph.EdgeMemberOf:
		if source != nil && source.Name == "handle" && (source.Kind == graph.KindMethod || source.Kind == graph.KindFunction) {
			return rebuildRelationFrameworkNames(emit, held, false)(store_pebble.RebuildRelationName, laravelSimpleName(e.To))
		}
	case graph.EdgeEmits, graph.EdgeListensOn:
		// The transport cap can change a different topic's local vote.
		if err := rebuildRelationFrameworkRoles(emit, e.Meta, selection); err != nil {
			return err
		}
		return emit(store_pebble.RebuildRelationPass, "events")
	case graph.EdgeCalls, graph.EdgeImports, graph.EdgeReferences, graph.EdgeRendersChild, graph.EdgeReads, graph.EdgeWrites, graph.EdgeProvides, graph.EdgeConsumes:
		if !held && rebuildRelationStrictEndpoint(source, target) && (e.Kind == graph.EdgeReferences || e.Kind == graph.EdgeImports) {
			if err := emit(store_pebble.RebuildRelationPass, "family-census"); err != nil {
				return err
			}
		}
		if err := rebuildRelationFrameworkRoles(emit, e.Meta, selection); err != nil {
			return err
		}
		if isSetStateTarget(e.To) {
			for _, marker := range []string{SynthReactSetState, SynthFlutterSetState} {
				if err := emit(store_pebble.RebuildRelationPass, "framework-marker:"+marker); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func rebuildRelationFrameworkSiteNames(emit store_pebble.RebuildRelationClosureEmit, e *graph.Edge, source *graph.Node, held, frameworks bool, values []string) error {
	if !frameworks {
		return nil
	}
	keys := rebuildRelationFrameworkNames(emit, held, false)
	if e.Kind == graph.EdgeCalls {
		if class, _, name, ok := expressHandlerKey(e); ok {
			if err := rebuildRelationNames(keys, dirConventionNames(name, "Middleware")...); err != nil {
				return err
			}
			if err := rebuildRelationNames(keys, class); err != nil {
				return err
			}
		}
	}
	if source != nil && isReactSourceFile(source.FilePath) {
		switch e.Kind {
		case graph.EdgeCalls, graph.EdgeReferences, graph.EdgeRendersChild:
			via, _ := e.Meta["via"].(string)
			if head, suffix, _, ok := reactResolveEdgeShape(e.To, via); ok {
				if err := rebuildRelationNames(keys, dirConventionNames(head, suffix)...); err != nil {
					return err
				}
			}
		}
	}
	if rebuildRelationFrameworkTags(e.Meta, graph.IsFnValuePlaceholder(e.To)) || isSetStateTarget(e.To) || rebuildRelationConventionSite(e, source) {
		return rebuildRelationNames(keys, values...)
	}
	return nil
}

func rebuildRelationFrameworkSQL(emit store_pebble.RebuildRelationClosureEmit, sql string, frameworks bool) error {
	if frameworks && sql != "" {
		return emit(store_pebble.RebuildRelationName, "sqlfn:"+sql)
	}
	return nil
}

func rebuildRelationFrameworkNames(emit store_pebble.RebuildRelationClosureEmit, held, declaration bool) store_pebble.RebuildRelationClosureEmit {
	return rebuildRelationScope(emit, "framework:"+rebuildRelationDirection(held, declaration))
}

// The callback gate looks up the exact name and only accepts callable nodes.
func rebuildRelationFnValueName(emit store_pebble.RebuildRelationClosureEmit, held, declaration bool, name string) error {
	return rebuildRelationScope(emit, "fn-value:"+rebuildRelationDirection(held, declaration))(store_pebble.RebuildRelationName, name)
}

func rebuildRelationStrictEndpoint(source, target *graph.Node) bool {
	return source != nil && languageFamily(source.Language) != "" || target != nil && languageFamily(target.Language) != ""
}

// Native structured roles use explicit tags rather than arbitrary parser
// metadata such as visibility, arity or positional information. Keep the
// site cohort for those roles even when a held name changes an intermediate
// receiver rather than the final name.
func rebuildRelationConventionSite(e *graph.Edge, source *graph.Node) bool {
	if source == nil {
		return false
	}
	via, _ := e.Meta["via"].(string)
	if _, _, ok := fastapiResolveShape(e.To, via); ok && fastapiResolveSource(source.FilePath) {
		return true
	}
	if _, _, _, ok := reactResolveEdgeShape(e.To, via); ok && isReactSourceFile(source.FilePath) {
		return true
	}
	if _, _, _, ok := swiftUIRefShape(e); ok && swiftUIRefSource(source.FilePath) {
		return true
	}
	if _, _, _, ok := vaporRefShape(e.To); ok && vaporRefSource(source.FilePath) {
		return true
	}
	return isUIKitCandidateEdge(e) && isAppleSourceFile(source.FilePath)
}

func rebuildRelationFrameworkTags(meta map[string]any, fnValue bool) bool {
	for field := range meta {
		if rebuildRelationFrameworkNameField(field, fnValue) {
			return true
		}
	}
	return false
}

func rebuildRelationFrameworkRoles(emit store_pebble.RebuildRelationClosureEmit, meta map[string]any, selection FrameworkSynthesizerSelection) error {
	for field := range meta {
		if role := rebuildRelationFrameworkRole(field); role != "" && (role != "temporal" || selection.allows(SynthTemporalStub)) {
			if err := emit(store_pebble.RebuildRelationPass, "framework-role:"+role); err != nil {
				return err
			}
		}
	}
	return nil
}

func rebuildRelationFrameworkNameField(field string, fnValue bool) bool {
	if field == "gin_handlers" {
		// Gin looks up exact callable names through its typed node bridge.
		return false
	}
	if field == "goframe_request_pkg" {
		// GoFrame compares package strings on tagged routes and handlers;
		// it does not look up a declaration named after the package.
		return false
	}
	if fnValue {
		switch field {
		case metaFnValueName, "fn_ref_recv_hint", "fn_value_ungated":
			return false // Callback metadata is not a generic name lookup.
		}
	}
	return rebuildRelationFrameworkRole(field) != ""
}

func rebuildRelationFrameworkRole(field string) string {
	switch field {
	case "receiver_expr", "recv_const", "macro_kind", "fn_ref_recv_hint", "fn_value_ungated", "store_binding", "transport", "dyn_shape":
		return field
	case "thunk_dispatch":
		return "redux"
	case "express_handler_ref":
		return "express"
	}
	for _, prefix := range []string{"grpc_", "temporal_", "rn_", "expo_", "fabric_", "cc_", "sql_", "store_", "vuex_", "redux_", "ngrx_", "registry_", "rtk_", "celery_", "spring_", "mediatr_", "ef_", "sidekiq_", "laravel_", "fnptr_", "macro_", "gin_", "express_ref_", "react_", "fastapi_", "gd_", "goframe_", "sveltekit_", "fn_value_", "django_"} {
		if strings.HasPrefix(field, prefix) {
			return strings.TrimSuffix(prefix, "_")
		}
	}
	return ""
}

func rebuildRelationTags(emit store_pebble.RebuildRelationClosureEmit, meta map[string]any, fnValue bool) error {
	// Structured framework facts may name the same key under different
	// fields on its declaring and recording sides. A string tag is only
	// a nomination; it cannot give a held node a vote in any reducer.
	for field, value := range meta {
		if !rebuildRelationFrameworkNameField(field, fnValue) {
			continue
		}
		for _, key := range ginHandlerNames(value) {
			if err := rebuildRelationNames(emit, key); err != nil {
				return err
			}
		}
		if key, ok := value.(string); ok {
			if field == "laravel_listen_map" {
				var err error
				laravelListenEntries(key, func(event, class string) {
					if err == nil {
						err = rebuildRelationNames(emit, event, class)
					}
				})
				if err != nil {
					return err
				}
				continue
			}
			if field == "receiver_expr" {
				for _, part := range strings.Split(stripChainArgs(strings.ReplaceAll(key, "::", ".")), ".") {
					if err := rebuildRelationNames(emit, strings.TrimSpace(part)); err != nil {
						return err
					}
				}
			}
			if err := rebuildRelationNames(emit, key); err != nil {
				return err
			}
		}
	}
	return nil
}

const rebuildRelationGinFanout = "gin-fanout"

func rebuildRelationFrameworkCallable(n *graph.Node) bool {
	return n.Kind == graph.KindFunction || n.Kind == graph.KindMethod
}

func rebuildRelationGinHandlerKey(name string) string {
	return "gin-handler:" + name
}

// Native collects exact handler names from registrar nodes, not their edges.
// A match activates the whole callable cohort because the cap is shared.
func rebuildRelationFrameworkNodeBridge(n *graph.Node, bridge store_pebble.RebuildRelationClosureBridge) error {
	if !rebuildRelationFrameworkCallable(n) {
		return nil
	}
	for _, name := range ginHandlerNames(n.Meta["gin_handlers"]) {
		if name == "" {
			continue
		}
		if err := bridge(store_pebble.RebuildRelationName, rebuildRelationGinHandlerKey(name), store_pebble.RebuildRelationPass, rebuildRelationGinFanout); err != nil {
			return err
		}
	}
	return nil
}

const (
	rebuildRelationTemporalForwarding = "temporal-forwarding"
	rebuildRelationTemporalHeldCaller = "temporal-held-caller"
	rebuildRelationTemporalConstAlias = "temporal-const-alias"
	rebuildRelationTemporalHeldConst  = "temporal-held-const"
)

func rebuildRelationTemporalRegisterKey(name string) string {
	return "temporal-register-target:" + name
}

func rebuildRelationTemporalCandidate(emit store_pebble.RebuildRelationClosureEmit, n *graph.Node, held bool) error {
	const pass = store_pebble.RebuildRelationPass
	if rebuildRelationTemporalTagged(n.Meta) {
		if err := emit(pass, rebuildRelationTemporalForwarding); err != nil {
			return err
		}
	}
	if held && n.Name != "" {
		c := projectTemporalConstCandidate(n)
		if c.JavaLiteral != "" {
			if err := emit(pass, rebuildRelationTemporalHeldConst); err != nil {
				return err
			}
		}
		if c.Alias != "" {
			if err := emit(pass, rebuildRelationTemporalConstAlias); err != nil {
				return err
			}
		}
	}
	if n.Language != "go" || !rebuildRelationFrameworkCallable(n) || n.Name == "" {
		return nil
	}
	if rebuildRelationTemporalCallableFallback(n) {
		if err := emit(store_pebble.RebuildRelationPass, rebuildRelationTemporalForwarding); err != nil {
			return err
		}
	}
	if held {
		return nil
	}
	return emit(store_pebble.RebuildRelationName, rebuildRelationTemporalRegisterKey(n.Name))
}

// Both callers establish a named Go callable before testing the fallback.
func rebuildRelationTemporalCallableFallback(n *graph.Node) bool {
	return strings.HasSuffix(n.Name, "Activity") || strings.HasSuffix(n.Name, "Workflow") ||
		n.Name[0] >= 'A' && n.Name[0] <= 'Z' && (signatureMatchesKind(n, "activity") || signatureMatchesKind(n, "workflow"))
}

func rebuildRelationTemporalObserverNodeBridge(n *graph.Node, bridge store_pebble.RebuildRelationClosureBridge) error {
	if n.Language == "go" && frameworkObserverRole(n)&frameworkObserverRegistrarRole != 0 && rebuildRelationTemporalCallableFallback(n) {
		return rebuildRelationTemporalObserverBridge(bridge)
	}
	return nil
}

func rebuildRelationTemporalObserverBridge(bridge store_pebble.RebuildRelationClosureBridge) error {
	const kind = store_pebble.RebuildRelationPass
	if err := bridge(kind, rebuildRelationTemporalHeldConst, kind, rebuildObserverEndpoints); err != nil {
		return err
	}
	return bridge(kind, rebuildRelationTemporalConstAlias, kind, rebuildObserverEndpoints)
}

func rebuildRelationTemporalTagged(meta map[string]any) bool {
	if via, _ := meta["via"].(string); strings.HasPrefix(via, "temporal.") {
		return true
	}
	for key := range meta {
		if strings.HasPrefix(key, "temporal_") {
			return true
		}
	}
	return false
}

func rebuildRelationTemporalSite(emit store_pebble.RebuildRelationClosureEmit, e *graph.Edge, source, target *graph.Node, held bool) error {
	if e.Kind == graph.EdgeCalls && e.From != "" {
		if rebuildRelationTemporalTagged(e.Meta) {
			return emit(store_pebble.RebuildRelationPass, rebuildRelationTemporalForwarding)
		}
		// The wrapper pass reads ordinary callers with a usable arg_names
		// position. The raw graph cannot prove the eventual wrapper position.
		var count int
		switch a := e.Meta["arg_names"].(type) {
		case []string:
			count = len(a)
		case []any:
			count = len(a)
		}
		for pos := range count {
			if argNameAt(e, pos) != "" {
				if held {
					return emit(store_pebble.RebuildRelationPass, rebuildRelationTemporalHeldCaller)
				}
				return emit(store_pebble.RebuildRelationPass, rebuildRelationTemporalForwarding)
			}
		}
	}
	if !held && e.Kind == graph.EdgeMemberOf && source != nil && source.Language == "go" && source.Kind == graph.KindMethod && isExportedGoName(source.Name) {
		name := laravelSimpleName(e.To)
		if target != nil {
			name = target.Name
		}
		if name != "" {
			return emit(store_pebble.RebuildRelationName, rebuildRelationTemporalRegisterKey(name))
		}
	}
	return nil
}

func rebuildRelationFrameworkBridge(e *graph.Edge, _, _ *graph.Node, bridge store_pebble.RebuildRelationClosureBridge) error {
	if e.Kind != graph.EdgeCalls || e.From == "" {
		return nil
	}
	const (
		pass = store_pebble.RebuildRelationPass
		name = store_pebble.RebuildRelationName
	)
	kind, _ := e.Meta["temporal_kind"].(string)
	if kind == "" {
		return nil
	}
	symbol, _ := e.Meta["temporal_name"].(string)
	switch e.Meta["via"] {
	case "temporal.stub", "temporal.start":
		if param, _ := e.Meta["temporal_name_param"].(string); param != "" && e.Meta["via"] == "temporal.stub" {
			if err := bridge(pass, rebuildRelationTemporalHeldCaller, pass, rebuildRelationTemporalForwarding); err != nil {
				return err
			}
		}
		if symbol == "" {
			return nil
		}
		// Wrapper synthesis, executor rewrites and aliases can introduce
		// a dereference name that is absent from this raw call.
		if err := bridge(pass, rebuildRelationTemporalHeldConst, pass, rebuildRelationTemporalForwarding); err != nil {
			return err
		}
		return bridge(pass, rebuildRelationTemporalConstAlias, pass, rebuildRelationTemporalForwarding)
	case "temporal.register":
		if symbol == "" {
			return nil
		}
		targetKey := rebuildRelationTemporalRegisterKey(symbol)
		// Bridge from the held caller directly: a wrapper's forwarding
		// projection cannot start another hop to the registered endpoint.
		for _, seed := range []string{rebuildRelationTemporalForwarding, rebuildRelationTemporalHeldCaller, rebuildRelationTemporalHeldConst, rebuildRelationTemporalConstAlias} {
			if err := bridge(pass, seed, name, targetKey); err != nil {
				return err
			}
		}
		plural, _ := e.Meta["temporal_register_plural"].(bool)
		if plural || observerRegistrarRe.MatchString(symbol) {
			// The initial seeds and endpoint projections are emitted only
			// when their respective Temporal and observer passes are selected.
			return rebuildRelationTemporalObserverBridge(bridge)
		}
	}
	return nil
}
