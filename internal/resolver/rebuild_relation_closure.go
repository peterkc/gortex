package resolver

import (
	"go/token"
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// RebuildRelationImportVariants keeps path evidence separate from actual npm
// rewrites, which alone enter the package-prefix qualified retry. Relative npm
// paths retain their raw spelling in Paths and their point paths separately.
type RebuildRelationImportVariants struct {
	Paths, NpmRewrites []string
	relativePaths      []string
}

// AddRelativeNpmPath records an importer-relative rewrite separately from
// root-relative alias stems. Project against the checkout caller before adding
// the graph prefix so an escaping path cannot consume the repository prefix.
// False means the caller-relative point could not be proved.
func (v *RebuildRelationImportVariants) AddRelativeNpmPath(caller, repoPrefix, rewrite string) bool {
	v.Paths = append(v.Paths, rewrite)
	module, symbol := splitImportSpecSymbol(rewrite)
	stem := expandJSTSSpecifier(nil, caller, module)
	if stem == "" {
		return false
	}
	if symbol != "" {
		stem += "::" + symbol
	}
	v.relativePaths = append(v.relativePaths, stem)
	if repoPrefix != "" {
		v.relativePaths = append(v.relativePaths, path.Join(repoPrefix, stem))
	}
	return true
}

type rebuildRelationImportObserver func(file, spec string) (RebuildRelationImportVariants, []string, bool, error)

// RebuildRelationClosureRules projects native eligibility, not winners. A
// matched key is only evidence that a nominally complete relation may differ.
// observedImport reports held extractor IDs encountered by checked alias and
// workspace probes, including the native first positive that F suppressed.
func RebuildRelationClosureRules(selection FrameworkSynthesizerSelection,
	observedImport rebuildRelationImportObserver,
) store_pebble.RebuildRelationClosureRules {
	frameworks := !selection.none()
	factoryChain := selection.allows(SynthFactoryChain)
	// Mark scans each immutable raw edge once and calls Bridge before its
	// Edge projections (including held endpoint attributions). Retain only
	// that edge's keys so the checked config observer runs once per edge.
	var last *graph.Edge
	var keys, deferred []string
	var unproved string
	importKeys := func(e *graph.Edge) ([]string, []string, string, error) {
		if e != last {
			var err error
			keys, deferred, unproved, err = rebuildRelationImportKeys(e, observedImport)
			if err != nil {
				return nil, nil, "", err
			}
			last = e
		}
		return keys, deferred, unproved, nil
	}
	rules := store_pebble.RebuildRelationClosureRules{
		Node: func(n *graph.Node, held bool, emit store_pebble.RebuildRelationClosureEmit) error {
			if err := rebuildRelationGuardNode(emit, n, held); err != nil {
				return err
			}
			if err := rebuildRelationIndirectNode(emit, n, held, selection); err != nil {
				return err
			}
			if factoryChain {
				if err := rebuildRelationFactoryNode(emit, n, held); err != nil {
					return err
				}
			}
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
				return rebuildRelationFrameworkFile(emit, n, held, frameworks)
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
				if err := rebuildRelationFrameworkDeclaration(emit, n, held, frameworks); err != nil {
					return err
				}
			}
			if n.Kind == graph.KindInterface {
				if err := rebuildRelationNames(rebuildRelationScope(emit, "method-set"), interfaceMethodNames(n.Meta)...); err != nil {
					return err
				}
			}
			return rebuildRelationFrameworkNode(emit, n, held, selection)
		},
		Edge: func(e *graph.Edge, source, target *graph.Node, held bool, emit store_pebble.RebuildRelationClosureEmit, seed store_pebble.RebuildRelationClosureSeed) error {
			if err := rebuildRelationGuardEdge(emit, e, source, target, held); err != nil {
				return err
			}
			if err := rebuildRelationSiteNames(emit, e, source, target, held, frameworks); err != nil {
				return err
			}
			keys, deferred, unproved, err := importKeys(e)
			if err != nil {
				return err
			}
			if err := rebuildRelationImport(emit, seed, keys, deferred, unproved, held); err != nil {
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
			if factoryChain {
				if err := rebuildRelationFactoryEdge(emit, e, source, target, held); err != nil {
					return err
				}
			}
			if err := rebuildRelationIndirectEdge(emit, e, source, target, held, selection); err != nil {
				return err
			}
			return rebuildRelationFrameworkEdge(emit, e, source, target, held, selection)
		},
	}
	rules.GuardEligible = rebuildRelationGuardEligible
	rules.GuardReexportPath = func(e *graph.Edge, mark func(string) error) error {
		keys, _, unproved, err := importKeys(e)
		if err != nil {
			return err
		}
		return rebuildRelationGuardReexportPaths(mark, keys, unproved)
	}
	if selection.allows(SynthGinMiddleware) || selection.allows(SynthGodotAutoload) || selection.allows(SynthObserverChannel) {
		rules.NodeBridge = func(n *graph.Node, bridge store_pebble.RebuildRelationClosureBridge) error {
			if selection.allows(SynthGinMiddleware) {
				if err := rebuildRelationFrameworkNodeBridge(n, bridge); err != nil {
					return err
				}
			}
			if selection.allows(SynthObserverChannel) {
				if err := rebuildRelationObserverNodeBridge(n, bridge); err != nil {
					return err
				}
				if selection.allows(SynthTemporalStub) {
					if err := rebuildRelationTemporalObserverNodeBridge(n, bridge); err != nil {
						return err
					}
				}
			}
			if selection.allows(SynthGodotAutoload) {
				return rebuildRelationGodotNodeBridge(n, bridge)
			}
			return nil
		}
	}
	rules.Bridge = func(e *graph.Edge, source, target *graph.Node, bridge store_pebble.RebuildRelationClosureBridge) error {
		if err := rebuildRelationGuardBridge(bridge, e, source, target); err != nil {
			return err
		}
		keys, _, unproved, err := importKeys(e)
		if err != nil {
			return err
		}
		if err := rebuildRelationImportBridge(bridge, e, source, keys, unproved); err != nil {
			return err
		}
		if frameworks {
			if factoryChain {
				if err := rebuildRelationFactoryBridge(bridge, e, source, selection.allows(SynthSwiftObjC)); err != nil {
					return err
				}
			}
			if err := rebuildRelationIndirectBridge(bridge, e, source, target, selection); err != nil {
				return err
			}
			return rebuildRelationFrameworkBridge(e, source, target, bridge)
		}
		return nil
	}
	return rebuildRelationPassRules(rules, selection, importKeys)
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
	if n.Kind == graph.KindFunction || n.Kind == graph.KindMethod {
		if err := rebuildRelationNames(rebuildRelationScope(emit, "main:any-callable:"+rebuildRelationDirection(held, true)), n.Name); err != nil {
			return err
		}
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

func rebuildRelationSiteNames(emit store_pebble.RebuildRelationClosureEmit, e *graph.Edge, source, target *graph.Node, held, frameworks bool) error {
	name := graph.UnresolvedName(e.To)
	if sql, ok := strings.CutPrefix(name, "sqlfn::"); ok {
		return rebuildRelationFrameworkSQL(emit, sql, frameworks)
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
		direction := rebuildRelationDirection(held, false)
		switch {
		case source == nil && e.Kind == graph.EdgeValueFlow && target != nil && target.Kind == graph.KindLocal &&
			!strings.Contains(strings.ToLower(e.To), graph.UnresolvedMarker):
			// A detached flow to a concrete local is not a main resolver site.
		case source == nil && e.Kind == graph.EdgeValueFlow && e.Origin == graph.OriginASTResolved &&
			graph.IsUnresolvedTarget(e.From) && !strings.Contains(strings.ToLower(e.To), graph.UnresolvedMarker) &&
			target != nil && target.Language == "go" && (target.Kind == graph.KindFunction || target.Kind == graph.KindMethod) &&
			e.FilePath != "" && e.FilePath == target.FilePath && len(e.Meta) == 1 && e.Meta["return_position"] != nil:
			// A Go return flow's concrete owner is not a lookup. The input
			// source can still be repointed by a reference at the same site.
		case source == nil && e.Kind == graph.EdgeArgOf && e.Origin == graph.OriginASTInferred &&
			graph.IsUnresolvedTarget(e.From) && strings.HasSuffix(e.FilePath, ".go") &&
			len(e.Meta) == 1 && e.Meta["arg_position"] != nil && token.IsIdentifier(name):
			// A raw Go dataflow site with a bare callee has no applicability
			// hints or web value fallback. Only callable nodes can change it.
			if err := rebuildRelationNames(rebuildRelationScope(emit, "main:any-callable:"+direction), name); err != nil {
				return err
			}
		default:
			if err := rebuildRelationNames(rebuildRelationScope(emit, "main:any:"+direction), values...); err != nil {
				return err
			}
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
	return rebuildRelationFrameworkSiteNames(emit, e, source, held, frameworks, values)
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

// Record every native file probe. Returning no node preserves the complete
// candidate sequence without electing a point from the pre-cut graph.
func rebuildRelationPointKeys(keys []string, stem string) []string {
	probeJSTSFile(func(id string) *graph.Node {
		keys = append(keys, rebuildRelationPathKey("spec", id))
		return nil
	}, stem)
	return keys
}

func rebuildRelationImportKeys(e *graph.Edge, observedImport rebuildRelationImportObserver) (
	keys, deferred []string, unproved string, err error,
) {
	name := graph.UnresolvedName(e.To)
	spec, imported := strings.CutPrefix(name, "import::")
	if !imported && e.Kind != graph.EdgeImports {
		return nil, nil, "", nil
	}
	if !imported {
		spec = e.To
	}
	if spec == "" {
		return nil, nil, "", nil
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
	keys = []string{
		rebuildRelationPathKey("spec", spec),
		rebuildRelationPathKey("spec", clean),
		rebuildRelationPathKey("spec", module),
		rebuildRelationPathKey(role, module),
		rebuildRelationPathKey(role, path.Base(module)),
	}
	if imported && isJSTSPath(caller) {
		rawModule, _ := splitImportSpecSymbol(spec)
		keys = rebuildRelationPointKeys(keys, expandJSTSSpecifier(nil, caller, rawModule))
	}
	if imported && role == "entry" && observedImport != nil {
		variants, languages, proved, err := observedImport(caller, spec)
		if err != nil {
			return nil, nil, "", err
		}
		deferred = languages
		for _, rewrite := range variants.NpmRewrites {
			keys = append(keys, rebuildRelationPathKey("spec", rewrite), rebuildRelationPathKey("spec", npmPackagePrefix(rewrite)))
		}
		paths := variants.Paths
		if len(variants.relativePaths) != 0 {
			paths = slices.Concat(paths, variants.relativePaths)
		}
		for _, variant := range paths {
			module, _ := splitImportSpecSymbol(variant)
			if strings.HasPrefix(module, "./") || strings.HasPrefix(module, "../") {
				continue // raw rewrites are not checkout-relative point keys
			}
			keys = rebuildRelationPointKeys(keys, module)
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
				unproved = "unproved-import-path"
			} else {
				unproved = "unproved-alias-path"
			}
		}
	}
	return keys, deferred, unproved, nil
}

func rebuildRelationImport(emit store_pebble.RebuildRelationClosureEmit, seed store_pebble.RebuildRelationClosureSeed,
	keys, deferred []string, unproved string, held bool,
) error {
	if held {
		deferred = nil
	}
	if unproved != "" {
		keys = append(slices.Clone(keys), unproved)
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

func rebuildRelationGuardReexportPaths(mark func(string) error, keys []string, unproved string) error {
	for _, key := range keys {
		if err := mark(key); err != nil {
			return err
		}
	}
	return mark(unproved)
}

func rebuildRelationImportBridge(bridge store_pebble.RebuildRelationClosureBridge, e *graph.Edge, source *graph.Node,
	keys []string, unproved string,
) error {
	const kind = store_pebble.RebuildRelationPath
	if e.Kind == graph.EdgeImports {
		// An original held import key can change this caller's guard.
		// Re-exports instead seed GuardScope before the bridge scan,
		// since their reachable importers need not belong to this file.
		for _, key := range keys {
			if err := bridge(kind, key, store_pebble.RebuildRelationGuardReexport, store_pebble.RebuildRelationGuardScope); err != nil {
				return err
			}
		}
		if err := bridge(kind, unproved, store_pebble.RebuildRelationGuardReexport, store_pebble.RebuildRelationGuardScope); err != nil {
			return err
		}
	}
	if source == nil || (source.Language != "go" && source.Language != "typescript" && source.Language != "javascript") ||
		rebuildMainBatchFamily(e, graph.UnresolvedName(e.To)) != "import" {
		return nil
	}
	// Relate concrete alternate outcomes of this site. Do not mutate the
	// keys shared with its later Edge projections or bridge unproved paths.
	keys = slices.Clone(keys)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	for _, input := range keys {
		for _, output := range keys {
			if err := bridge(kind, input, kind, output); err != nil {
				return err
			}
		}
	}
	return nil
}
