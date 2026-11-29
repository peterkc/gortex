package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// RebuildRelationClosureRules projects native eligibility, not winners. A
// matched key is only evidence that a nominally complete relation may differ.
// observedImport reports held extractor IDs encountered by checked alias and
// workspace probes, including the native first positive that F suppressed.
func RebuildRelationClosureRules(selection FrameworkSynthesizerSelection,
	observedImport func(file, spec string) (variants, deferred []string, proved bool, err error),
) store_pebble.RebuildRelationClosureRules {
	frameworks := !selection.none()
	return store_pebble.RebuildRelationClosureRules{
		Node: func(n *graph.Node, held bool, emit store_pebble.RebuildRelationClosureEmit) error {
			if n.Kind == graph.KindFile {
				file := n.FilePath
				if file == "" {
					file = n.ID
				}
				if err := rebuildRelationPathFile(emit, n, file, held); err != nil {
					return err
				}
				if err := rebuildRelationNames(emit, n.QualName); err != nil {
					return err
				}
				if held && frameworks && languageFamily(n.Language) != "" {
					return emit(store_pebble.RebuildRelationPass, "family-census")
				}
				return nil
			}
			if err := rebuildRelationNames(emit, n.Name, n.QualName, n.ID); err != nil {
				return err
			}
			if err := emit(store_pebble.RebuildRelationPath, rebuildRelationPathKey("spec", n.QualName)); err != nil {
				return err
			}
			// Native method/return/hierarchy readers follow edges beyond the
			// declaration that originated the lookup. Keep typed participants
			// and callables, not files with only raw containment records.
			switch n.Kind {
			case graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindInterface, graph.KindField, graph.KindVariable, graph.KindConstant:
				if !held || n.Kind == graph.KindType || n.Kind == graph.KindInterface || n.Meta["return_type"] != nil || n.Meta["receiver"] != nil {
					if err := emit(store_pebble.RebuildRelationPass, "link-chain"); err != nil {
						return err
					}
				}
				// Ordinary declarations are valid candidates of several
				// framework name joins even if they have no marker.
				if held && frameworks {
					if err := emit(store_pebble.RebuildRelationPass, "framework-declaration"); err != nil {
						return err
					}
				}
			}
			if !frameworks {
				return nil
			}
			if err := rebuildRelationTags(emit, n.Meta); err != nil {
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
					return emit(store_pebble.RebuildRelationPass, "framework-declaration")
				}
			}
			if rebuildRelationFrameworkTags(n.Meta) {
				return emit(store_pebble.RebuildRelationPass, "framework-declaration")
			}
			return nil
		},
		Edge: func(e *graph.Edge, source, target *graph.Node, held bool, emit store_pebble.RebuildRelationClosureEmit, seed store_pebble.RebuildRelationClosureSeed) error {
			if err := rebuildRelationSiteNames(emit, e, source, target); err != nil {
				return err
			}
			if err := rebuildRelationImport(emit, seed, e, held, observedImport); err != nil {
				return err
			}
			switch e.Kind {
			case graph.EdgeCalls, graph.EdgeReads, graph.EdgeWrites, graph.EdgeReturns, graph.EdgeTypedAs, graph.EdgeExtends,
				graph.EdgeImplements, graph.EdgeOverrides, graph.EdgeInstantiates, graph.EdgeComposes, graph.EdgeMemberOf,
				graph.EdgeReferences, graph.EdgeRendersChild, graph.EdgeProvides, graph.EdgeConsumes:
				if err := emit(store_pebble.RebuildRelationPass, "link-chain"); err != nil {
					return err
				}
			}
			if !frameworks {
				return nil
			}
			if err := rebuildRelationTags(emit, e.Meta); err != nil {
				return err
			}
			switch e.Kind {
			case graph.EdgeEmits, graph.EdgeListensOn:
				// The transport cap can change a different topic's local vote.
				return emit(store_pebble.RebuildRelationPass, "events")
			case graph.EdgeCalls, graph.EdgeImports, graph.EdgeReferences, graph.EdgeRendersChild, graph.EdgeReads, graph.EdgeWrites, graph.EdgeProvides, graph.EdgeConsumes:
				if !held && (e.Kind == graph.EdgeReferences || e.Kind == graph.EdgeImports) {
					if err := emit(store_pebble.RebuildRelationPass, "family-census"); err != nil {
						return err
					}
				}
				if rebuildRelationFrameworkTags(e.Meta) || isSetStateTarget(e.To) {
					if err := emit(store_pebble.RebuildRelationPass, "framework-declaration"); err != nil {
						return err
					}
					if !held {
						return emit(store_pebble.RebuildRelationPass, "family-census")
					}
				}
			}
			return nil
		},
	}
}

func rebuildRelationNames(emit store_pebble.RebuildRelationClosureEmit, values ...string) error {
	for _, name := range values {
		if err := emit(store_pebble.RebuildRelationName, name); err != nil {
			return err
		}
		// Keep the qualified key above. Member, framework namespace and
		// generic lookup can each use the final segment independently.
		if i := strings.LastIndexAny(name, ":.\\"); i >= 0 {
			if err := emit(store_pebble.RebuildRelationName, name[i+1:]); err != nil {
				return err
			}
		}
	}
	return nil
}

func rebuildRelationSiteNames(emit store_pebble.RebuildRelationClosureEmit, e *graph.Edge, source, target *graph.Node) error {
	name := graph.UnresolvedName(e.To)
	if err := rebuildRelationNames(emit, name, identifierFromTarget(name), edgeReceiverType(e), e.To); err != nil {
		return err
	}
	// Settled sites are inputs to later resolver passes, not exclusions.
	for _, n := range []*graph.Node{source, target} {
		if n != nil && n.Kind != graph.KindFile {
			if err := rebuildRelationNames(emit, n.Name, n.QualName); err != nil {
				return err
			}
		}
	}
	return nil
}

// Native structured roles use explicit tags rather than arbitrary parser
// metadata such as visibility, arity or positional information. Keep the
// site cohort for those roles even when a held name changes an intermediate
// receiver rather than the final name.
func rebuildRelationFrameworkTags(meta map[string]any) bool {
	for field := range meta {
		switch field {
		case "receiver_expr", "recv_const", "express_handler_ref", "macro_kind", "fn_ref_recv_hint", "fn_value_ungated", "store_binding":
			return true
		}
		for _, prefix := range []string{"grpc_", "temporal_", "rn_", "expo_", "fabric_", "cc_", "sql_", "store_", "vuex_", "redux_", "ngrx_", "registry_", "rtk_", "celery_", "spring_", "mediatr_", "ef_", "sidekiq_", "laravel_", "fnptr_", "macro_", "gin_", "react_", "fastapi_", "gd_", "goframe_", "sveltekit_", "fn_value_", "django_"} {
			if strings.HasPrefix(field, prefix) {
				return true
			}
		}
	}
	return false
}

func rebuildRelationTags(emit store_pebble.RebuildRelationClosureEmit, meta map[string]any) error {
	// Structured framework facts may name the same key under different
	// fields on its declaring and recording sides. A string tag is only
	// a nomination; it cannot give a held node a vote in any reducer.
	for field, value := range meta {
		if field == "via" || field == MetaSynthesizedBy || field == MetaProvenance {
			continue
		}
		if key, ok := value.(string); ok {
			if err := rebuildRelationNames(emit, key); err != nil {
				return err
			}
		}
	}
	return nil
}

func rebuildRelationPathKey(role, value string) string {
	if value == "" || value == "." || value == "/" {
		return ""
	}
	return role + "\x00" + value
}

func rebuildRelationPathFile(emit store_pebble.RebuildRelationClosureEmit, n *graph.Node, file string, held bool) error {
	stem := strings.TrimSuffix(file, path.Ext(file))
	dir := path.Dir(file)
	repoDir := strings.TrimPrefix(dir, n.RepoPrefix+"/")
	if !held {
		if err := emit(store_pebble.RebuildRelationPath, "unproved-import-path"); err != nil {
			return err
		}
	}
	for _, key := range []string{file, stem, path.Base(file), path.Base(stem), n.QualName} {
		if err := emit(store_pebble.RebuildRelationPath, rebuildRelationPathKey("spec", key)); err != nil {
			return err
		}
	}
	for _, key := range []string{dir, repoDir, path.Base(dir)} {
		if err := emit(store_pebble.RebuildRelationPath, rebuildRelationPathKey("dir", key)); err != nil {
			return err
		}
		if isJSTSDirEntryPoint(file) {
			if err := emit(store_pebble.RebuildRelationPath, rebuildRelationPathKey("entry", key)); err != nil {
				return err
			}
		}
	}
	// Native Pascal form pairing works by path, even for a checked skip.
	if pascalFormRole(file) != 0 {
		return emit(store_pebble.RebuildRelationPath, rebuildRelationPathKey("form", pascalFormKey(file)))
	}
	return nil
}

func rebuildRelationImport(emit store_pebble.RebuildRelationClosureEmit, seed store_pebble.RebuildRelationClosureSeed,
	e *graph.Edge, held bool, observedImport func(string, string) ([]string, []string, bool, error),
) error {
	name := graph.UnresolvedName(e.To)
	spec, imported := strings.CutPrefix(name, "import::")
	if !imported && e.Kind != graph.EdgeImports {
		return nil
	}
	if !imported {
		spec = e.To
	}
	if spec == "" {
		return nil
	}
	caller := jsTSImportCallerFile(e)
	role := "dir"
	if isJSTSBareSpecifier(caller, spec) {
		role = "entry"
	}
	clean := path.Clean(spec)
	if strings.HasPrefix(spec, ".") {
		clean = path.Join(path.Dir(caller), spec)
	}
	module, _ := splitImportSpecSymbol(clean)
	keys := []string{
		rebuildRelationPathKey("spec", spec),
		rebuildRelationPathKey("spec", clean),
		rebuildRelationPathKey("spec", module),
		rebuildRelationPathKey(role, module),
		rebuildRelationPathKey(role, path.Base(module)),
	}
	var deferred []string
	if imported && role == "entry" && observedImport != nil {
		variants, languages, proved, err := observedImport(caller, spec)
		if err != nil {
			return err
		}
		if !held {
			deferred = languages
		}
		for _, variant := range variants {
			keys = append(keys,
				rebuildRelationPathKey("spec", variant),
				rebuildRelationPathKey("spec", strings.TrimSuffix(variant, path.Ext(variant))),
				rebuildRelationPathKey("entry", variant),
				rebuildRelationPathKey("entry", path.Base(variant)),
				rebuildRelationPathKey("entry", path.Dir(variant)),
				rebuildRelationPathKey("entry", path.Base(path.Dir(variant))))
		}
		if !proved {
			// Unknown alias ancestry or workspace proof can affect any file
			// candidate. Join that eligible cohort, not a guessed negative.
			keys = append(keys, "unproved-import-path")
		}
	}
	for _, key := range keys {
		if err := emit(store_pebble.RebuildRelationPath, key); err != nil {
			return err
		}
		for _, id := range deferred {
			if err := seed(store_pebble.RebuildRelationPath, key, id); err != nil {
				return err
			}
		}
	}
	return nil
}
