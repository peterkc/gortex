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
				if err := rebuildRelationDeclarationNames(emit, n, held, n.QualName); err != nil {
					return err
				}
				if held && frameworks && languageFamily(n.Language) != "" {
					return emit(store_pebble.RebuildRelationPass, "family-census")
				}
				return nil
			}
			if err := rebuildRelationDeclarationNames(emit, n, held, n.Name, n.QualName, n.ID); err != nil {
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
				if !held {
					if err := emit(store_pebble.RebuildRelationPass, "link-chain"); err != nil {
						return err
					}
				}
				if !held || n.Kind == graph.KindType || n.Kind == graph.KindInterface || n.Meta["return_type"] != nil || n.Meta["receiver"] != nil {
					if err := rebuildRelationChain(emit, n.Language); err != nil {
						return err
					}
				}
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
			}
			if n.Kind == graph.KindInterface {
				if err := rebuildRelationNames(rebuildRelationScope(emit, "method-set"), interfaceMethodNames(n.Meta)...); err != nil {
					return err
				}
			}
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
		},
		Edge: func(e *graph.Edge, source, target *graph.Node, held bool, emit store_pebble.RebuildRelationClosureEmit, seed store_pebble.RebuildRelationClosureSeed) error {
			if err := rebuildRelationSiteNames(emit, e, source, target, held, frameworks); err != nil {
				return err
			}
			if err := rebuildRelationImport(emit, seed, e, held, observedImport); err != nil {
				return err
			}
			switch e.Kind {
			case graph.EdgeCalls, graph.EdgeReads, graph.EdgeWrites, graph.EdgeReturns, graph.EdgeTypedAs, graph.EdgeExtends,
				graph.EdgeImplements, graph.EdgeOverrides, graph.EdgeInstantiates, graph.EdgeComposes, graph.EdgeMemberOf,
				graph.EdgeReferences, graph.EdgeRendersChild, graph.EdgeProvides, graph.EdgeConsumes:
				if !held {
					if err := emit(store_pebble.RebuildRelationPass, "link-chain"); err != nil {
						return err
					}
				}
				if err := rebuildRelationChain(emit, rebuildRelationSourceLanguage(source)); err != nil {
					return err
				}
			}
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

// The native main name cache reads the source node language, not the
// effective extractor. Known families/standalone languages narrow candidates;
// unclassified sources have an unrestricted lookup, not unrestricted votes
// between two unrelated declarations (repo_language_lookup.go).
func rebuildRelationSourceLanguage(source *graph.Node) string {
	if source == nil {
		return ""
	}
	return source.Language
}

func rebuildRelationScope(emit store_pebble.RebuildRelationClosureEmit, scope string) store_pebble.RebuildRelationClosureEmit {
	return func(kind store_pebble.RebuildRelationClosure, key string) error {
		if key == "" {
			return nil
		}
		return emit(kind, scope+"\x00"+key)
	}
}

func rebuildRelationDirection(held, declaration bool) string {
	if held == declaration {
		return "held-declaration"
	}
	return "held-site"
}

func rebuildRelationFrameworkNames(emit store_pebble.RebuildRelationClosureEmit, held, declaration bool) store_pebble.RebuildRelationClosureEmit {
	return rebuildRelationScope(emit, "framework:"+rebuildRelationDirection(held, declaration))
}

func rebuildRelationDeclarationNames(emit store_pebble.RebuildRelationClosureEmit, n *graph.Node, held bool, values ...string) error {
	group, languages := resolverCompatibleLanguages(n.Language)
	if len(languages) != 0 {
		if err := rebuildRelationNames(rebuildRelationScope(emit, "main:"+group), values...); err != nil {
			return err
		}
	}
	if err := rebuildRelationNames(rebuildRelationScope(emit, "main:any:"+rebuildRelationDirection(held, true)), values...); err != nil {
		return err
	}
	// Language-neutral candidate nodes participate in every native lookup.
	if n.Language == "" {
		return rebuildRelationNames(rebuildRelationScope(emit, "main:neutral:"+rebuildRelationDirection(held, true)), values...)
	}
	return nil
}

func rebuildRelationChain(emit store_pebble.RebuildRelationClosureEmit, language string) error {
	group, candidates := resolverCompatibleLanguages(language)
	if len(candidates) == 0 {
		// An unclassified source can reach arbitrary named targets, through
		// its real site key; it is not a corpus-wide same-language vote.
		return nil
	}
	return emit(store_pebble.RebuildRelationPass, "link-chain:"+group)
}

func rebuildRelationStrictEndpoint(source, target *graph.Node) bool {
	return source != nil && languageFamily(source.Language) != "" || target != nil && languageFamily(target.Language) != ""
}

func rebuildRelationSiteNames(emit store_pebble.RebuildRelationClosureEmit, e *graph.Edge, source, target *graph.Node, held, frameworks bool) error {
	name := graph.UnresolvedName(e.To)
	if sql, ok := strings.CutPrefix(name, "sqlfn::"); ok {
		if frameworks && sql != "" {
			return emit(store_pebble.RebuildRelationName, "sqlfn:"+sql)
		}
		return nil
	}
	group, languages := resolverCompatibleLanguages(rebuildRelationSourceLanguage(source))
	values := []string{name, identifierFromTarget(name), edgeReceiverType(e), e.To}
	// Settled targets feed later passes (including method-set inference).
	if target != nil && target.Kind != graph.KindFile {
		values = append(values, target.Name, target.QualName)
	}
	// Imports use the separate path/qualified-name election, not the
	// generic identifier query. Do not match import spellings as call names.
	if e.Kind == graph.EdgeImports || strings.HasPrefix(name, "import::") || strings.HasPrefix(name, "pyrel::") {
		return nil
	}
	if len(languages) != 0 {
		if err := rebuildRelationNames(rebuildRelationScope(emit, "main:"+group), values...); err != nil {
			return err
		}
	} else {
		if err := rebuildRelationNames(rebuildRelationScope(emit, "main:any:"+rebuildRelationDirection(held, false)), values...); err != nil {
			return err
		}
	}
	if err := rebuildRelationNames(rebuildRelationScope(emit, "main:neutral:"+rebuildRelationDirection(held, false)), values...); err != nil {
		return err
	}
	// Structural inference deliberately does not use a language filter.
	// A real member name is the overlap needed by the repo method-set join.
	if e.Kind == graph.EdgeMemberOf && source != nil && source.Kind == graph.KindMethod {
		if err := rebuildRelationNames(rebuildRelationScope(emit, "method-set"), source.Name); err != nil {
			return err
		}
	}
	if frameworks && (rebuildRelationFrameworkTags(e.Meta) || isSetStateTarget(e.To) || rebuildRelationConventionSite(e, source)) {
		return rebuildRelationNames(rebuildRelationFrameworkNames(emit, held, false), values...)
	}
	return nil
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
		if isJSTSPath(file) {
			if err := emit(store_pebble.RebuildRelationPath, "unproved-alias-path"); err != nil {
				return err
			}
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
			if IsNpmAliasImporter(caller) {
				keys = append(keys, "unproved-import-path")
			} else {
				keys = append(keys, "unproved-alias-path")
			}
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
