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

func rebuildRelationFrameworkNode(emit store_pebble.RebuildRelationClosureEmit, n *graph.Node, held, frameworks bool) error {
	if !frameworks {
		return nil
	}
	if err := rebuildRelationTags(rebuildRelationFrameworkNames(emit, held, true), n.Meta); err != nil {
		return err
	}
	if err := rebuildRelationTags(rebuildRelationFrameworkNames(emit, held, false), n.Meta); err != nil {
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
	return rebuildRelationFrameworkRoles(emit, n.Meta)
}

func rebuildRelationFrameworkEdge(emit store_pebble.RebuildRelationClosureEmit, e *graph.Edge, source, target *graph.Node, held, frameworks bool) error {
	if !frameworks {
		return nil
	}
	if err := rebuildRelationTags(rebuildRelationFrameworkNames(emit, held, false), e.Meta); err != nil {
		return err
	}
	switch e.Kind {
	case graph.EdgeEmits, graph.EdgeListensOn:
		// The transport cap can change a different topic's local vote.
		return emit(store_pebble.RebuildRelationPass, "events")
	case graph.EdgeCalls, graph.EdgeImports, graph.EdgeReferences, graph.EdgeRendersChild, graph.EdgeReads, graph.EdgeWrites, graph.EdgeProvides, graph.EdgeConsumes:
		if !held && rebuildRelationStrictEndpoint(source, target) && (e.Kind == graph.EdgeReferences || e.Kind == graph.EdgeImports) {
			if err := emit(store_pebble.RebuildRelationPass, "family-census"); err != nil {
				return err
			}
		}
		if err := rebuildRelationFrameworkRoles(emit, e.Meta); err != nil {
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
	if frameworks && (rebuildRelationFrameworkTags(e.Meta) || isSetStateTarget(e.To) || rebuildRelationConventionSite(e, source)) {
		return rebuildRelationNames(rebuildRelationFrameworkNames(emit, held, false), values...)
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

func rebuildRelationFrameworkTags(meta map[string]any) bool {
	for field := range meta {
		if rebuildRelationFrameworkField(field) {
			return true
		}
	}
	return false
}

func rebuildRelationFrameworkRoles(emit store_pebble.RebuildRelationClosureEmit, meta map[string]any) error {
	for field := range meta {
		if role := rebuildRelationFrameworkRole(field); role != "" {
			if err := emit(store_pebble.RebuildRelationPass, "framework-role:"+role); err != nil {
				return err
			}
		}
	}
	return nil
}

func rebuildRelationFrameworkField(field string) bool {
	return rebuildRelationFrameworkRole(field) != ""
}

func rebuildRelationFrameworkRole(field string) string {
	switch field {
	case "receiver_expr", "recv_const", "express_handler_ref", "macro_kind", "fn_ref_recv_hint", "fn_value_ungated", "store_binding":
		return field
	}
	for _, prefix := range []string{"grpc_", "temporal_", "rn_", "expo_", "fabric_", "cc_", "sql_", "store_", "vuex_", "redux_", "ngrx_", "registry_", "rtk_", "celery_", "spring_", "mediatr_", "ef_", "sidekiq_", "laravel_", "fnptr_", "macro_", "gin_", "react_", "fastapi_", "gd_", "goframe_", "sveltekit_", "fn_value_", "django_"} {
		if strings.HasPrefix(field, prefix) {
			return strings.TrimSuffix(prefix, "_")
		}
	}
	return ""
}

func rebuildRelationTags(emit store_pebble.RebuildRelationClosureEmit, meta map[string]any) error {
	// Structured framework facts may name the same key under different
	// fields on its declaring and recording sides. A string tag is only
	// a nomination; it cannot give a held node a vote in any reducer.
	for field, value := range meta {
		if !rebuildRelationFrameworkField(field) {
			continue
		}
		for _, key := range ginHandlerNames(value) {
			if err := rebuildRelationNames(emit, key); err != nil {
				return err
			}
		}
		if key, ok := value.(string); ok {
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
