package resolver

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// The checked callbacks return an empty string only for a proved native miss.
// pathAlias receives the module alone and returns a repo-prefixed graph stem.
// rewriteNpm receives and returns the raw import payload.
type rebuildJSTSImportInputs struct {
	pathAlias  func(caller, module string) (string, string, error)
	rewriteNpm func(caller, raw string) (string, string, error)
	heldPoint  func(id string, file bool) (string, error)
	observe    func(deferred, cause string)
}

// RebuildJSTSSelectedFile finds the native point-tier file for a selected
// alias stem or relative npm rewrite. It reads the same live graph points.
func RebuildJSTSSelectedFile(caller, selected, cause string, node func(string) (*graph.Node, error)) (string, error) {
	stem := selected
	if cause == "npm-candidate" {
		module, _ := splitImportSpecSymbol(selected)
		stem = expandJSTSSpecifier(nil, caller, module)
	}
	var inputErr error
	var file string
	probeJSTSFile(func(id string) *graph.Node {
		if inputErr != nil {
			return nil
		}
		var n *graph.Node
		n, inputErr = node(id)
		if n != nil && n.Kind == graph.KindFile {
			file = n.FilePath
		}
		return n
	}, stem)
	return file, inputErr
}

// resolveRebuildJSTSImport reads one selected TS/JS import site without editing
// it. The source and all point probes must see the same private node view.
// With no target, the next tier gets the effective spec only on nil error.
func resolveRebuildJSTSImport(edge *graph.Edge, source *graph.Node, spec string, node func(string) (*graph.Node, error), in rebuildJSTSImportInputs) (*graph.Node, string, error) {
	caller := jsTSImportCallerFile(edge)
	if spec == "" || !isJSTSPath(caller) {
		return nil, spec, nil
	}
	if source == nil || source.Language == "" {
		return nil, "", rebuildImportNeeds(edge, spec, "indexed TS/JS caller language")
	}
	switch source.Language {
	case "go":
		// Native can enter the point tier by path but gate the target by
		// the source node's Go language. This slice cannot apply that gate.
		return nil, "", rebuildImportNeeds(edge, spec, "Go package ownership for TS/JS point probes")
	case "javascript", "typescript":
	default:
		return nil, spec, nil
	}
	switch jsTSExt(caller) {
	case ".vue", ".svelte", ".astro":
		return nil, "", rebuildImportNeeds(edge, spec, "selected TS/JS caller (not an SFC host)")
	}

	var inputErr error
	var target *graph.Node
	var heldLanguage string
	module, symbol := splitImportSpecSymbol(spec)
	cause := "ts-alias"
	if strings.HasPrefix(module, "./") || strings.HasPrefix(module, "../") {
		cause = "held-endpoint"
	}
	observe := func(language, cause string) {
		if language != "" && in.observe != nil {
			in.observe(language, cause)
		}
	}
	getNode := func(id string) *graph.Node {
		if inputErr != nil {
			return nil
		}
		if node == nil {
			inputErr = rebuildImportNeeds(edge, spec, "checked graph point lookup")
			return nil
		}
		var n *graph.Node
		n, inputErr = node(id)
		if inputErr != nil {
			return nil
		}
		if n == nil {
			if heldLanguage == "" && in.heldPoint != nil {
				file := symbol == "" || !strings.HasSuffix(id, "::"+symbol)
				heldLanguage, inputErr = in.heldPoint(id, file)
			}
			return nil
		}
		if n.ID != id {
			inputErr = rebuildImportNeeds(edge, spec, "matching graph point identity")
			return nil
		}
		// A symbol miss leaves the preceding file hit available.
		target = n
		return n
	}
	alias := func(caller, module string) string {
		if in.pathAlias == nil {
			inputErr = rebuildImportNeeds(edge, spec, "checked TS path-alias/baseUrl result")
			return ""
		}
		var stem, held string
		stem, held, inputErr = in.pathAlias(caller, module)
		observe(held, "ts-alias")
		if inputErr != nil {
			return ""
		}
		return stem
	}
	id := resolveJSTSImportTarget(getNode, alias, caller, spec)
	if inputErr != nil {
		return nil, "", inputErr
	}
	observe(heldLanguage, cause)
	if id != "" {
		return target, spec, nil
	}

	// Native npm's cold indexer uses the raw FilePath (no From fallback),
	// case-sensitive extensions and the whole payload, including ::export.
	if strings.HasPrefix(spec, ".") || strings.HasPrefix(spec, "/") {
		return nil, spec, nil
	}
	switch path.Ext(edge.FilePath) {
	case ".ts", ".tsx", ".js", ".jsx", ".mts", ".cts", ".mjs", ".cjs":
	default:
		return nil, spec, nil
	}
	if in.rewriteNpm == nil {
		return nil, "", rebuildImportNeeds(edge, spec, "checked npm alias/workspace/exports rewrite result")
	}
	effective, rewritten := rewriteNpmAliasImport(func(caller, raw string) string {
		var value, held string
		value, held, inputErr = in.rewriteNpm(caller, raw)
		observe(held, "npm-candidate")
		return value
	}, edge.FilePath, spec)
	if inputErr != nil {
		return nil, "", inputErr
	}
	if !rewritten {
		return nil, effective, nil
	}
	heldLanguage = ""
	_, symbol = splitImportSpecSymbol(effective)
	cause = "npm-candidate"
	id = resolveJSTSImportTarget(getNode, alias, caller, effective)
	if inputErr != nil {
		return nil, "", inputErr
	}
	observe(heldLanguage, cause)
	if id == "" {
		return nil, effective, nil
	}
	return target, effective, nil
}

// ObserveRebuildHeldHostTargets attributes missing incoming answers from
// held script hosts. It probes only live nodes and never binds an edge.
// An exact import point stops the search. A name lookup can nominate only
// possible targets, since the held caller never enters native election.
func ObserveRebuildHeldHostTargets(ctx context.Context, view store_pebble.RebuildView, opts store_pebble.RebuildLinkOptions,
	pathAlias, rewriteNpm func(string, string) (string, bool, error),
	externalNpm func(string, string) (bool, error),
	mark func(file, deferred, cause, event string) error,
) (err error) {
	f := rebuildLinkFrontier{view: view, opts: opts}
	defer func() {
		if f.closeImportDirs != nil {
			err = errors.Join(err, f.closeImportDirs())
		}
	}()
	var unknownAliases, unknownNpm []string
	if err := view.VisitRebuildHeldUnresolvedSites(ctx, func(site graph.EdgeIdentity, deferred, event string) error {
		caller := site.FilePath
		if caller == "" {
			caller = site.From // native import caller fallback
		}
		if !isJSTSPath(caller) && jsTSExt(caller) != ".html" && jsTSExt(caller) != ".htm" {
			return nil
		}
		name := graph.UnresolvedName(site.To)
		markNode := func(n *graph.Node) error {
			if n == nil || n.FilePath == "" {
				return nil
			}
			return mark(n.FilePath, deferred, "held-endpoint", event)
		}
		if spec, ok := strings.CutPrefix(name, "import::"); ok {
			var inputErr error
			getNode := func(id string) *graph.Node {
				if inputErr != nil {
					return nil
				}
				var n *graph.Node
				n, inputErr = view.Node(ctx, id)
				return n
			}
			alias := func(file, module string) string {
				if inputErr != nil {
					return ""
				}
				var stem string
				var known bool
				if pathAlias != nil {
					stem, known, inputErr = pathAlias(file, module)
				}
				if !known && !slices.Contains(unknownAliases, deferred) {
					unknownAliases = append(unknownAliases, deferred)
				}
				return stem
			}
			id := resolveJSTSImportTarget(getNode, alias, caller, spec)
			if inputErr != nil {
				return inputErr
			}
			npmAliased := false
			if id == "" && IsNpmAliasImporter(site.FilePath) && !strings.HasPrefix(spec, ".") && !strings.HasPrefix(spec, "/") && spec != "" {
				var effective string
				var known bool
				if rewriteNpm != nil {
					effective, known, inputErr = rewriteNpm(site.FilePath, spec)
				}
				if inputErr != nil {
					return inputErr
				}
				if !known && !slices.Contains(unknownNpm, deferred) {
					unknownNpm = append(unknownNpm, deferred)
				}
				if effective != "" && effective != spec {
					spec, npmAliased = effective, true
					id = resolveJSTSImportTarget(getNode, alias, caller, spec)
				}
			}
			if inputErr != nil {
				return inputErr
			}
			if id != "" {
				n := getNode(id)
				if inputErr != nil {
					return inputErr
				}
				return markNode(n)
			}
			if err := view.VisitQualNameCandidates(ctx, spec, markNode); err != nil {
				return err
			}
			// Point and qualified-name misses can fall into the native two
			// directory buckets. A held caller has no election evidence;
			// mark the possible live file cohort instead of picking a winner.
			bare := isJSTSBareSpecifier(caller, spec)
			var external bool
			if bare && IsNpmAliasImporter(caller) && externalNpm != nil {
				module, _ := splitImportSpecSymbol(spec)
				var err error
				external, err = externalNpm(caller, module)
				if err != nil {
					return err
				}
			}
			if spec != "" && !external {
				dirs, err := f.importDirectories(ctx)
				if err != nil {
					return err
				}
				visitFile := func(file graph.FileNodeIdentity) (bool, error) {
					if bare && !isJSTSDirEntryPoint(file.FilePath) {
						return true, nil
					}
					return true, mark(file.FilePath, deferred, "held-endpoint", event)
				}
				if err := dirs.VisitExactDirectory(ctx, spec, visitFile); err != nil {
					return err
				}
				last := lastPathComponent(spec)
				if err := dirs.VisitLastDirectoryComponent(ctx, last, visitFile); err != nil {
					return err
				}
				// The last-component index omits one-component directories.
				// A held site has no native election proof; include that exact
				// bucket too, as native's unindexed suffix scan can reach it.
				if last != "" && last != spec {
					if err := dirs.VisitExactDirectory(ctx, last, visitFile); err != nil {
						return err
					}
				}
			}
			// Normally this node is an external contract, not a supported
			// receipt. Preserve attribution if a selected receipt owns it.
			dep, err := lookupRebuildDepModule(ctx, view, "", spec)
			if err != nil {
				return err
			}
			if dep != "" {
				n, err := view.Node(ctx, dep)
				if err != nil {
					return err
				}
				if err := markNode(n); err != nil {
					return err
				}
			}
			if npmAliased {
				if pkg := npmPackagePrefix(spec); pkg != "" {
					return view.VisitQualNameCandidates(ctx, pkg, markNode)
				}
			}
			return nil
		}
		if site.Kind != graph.EdgeCalls && site.Kind != graph.EdgeReferences {
			return nil
		}
		var importPath string
		if spec, ok := strings.CutPrefix(name, "extern::"); ok {
			var valid bool
			importPath, name, valid = splitExternSpec(spec)
			if !valid {
				return nil
			}
		}
		member := strings.HasPrefix(name, "*.")
		name = strings.TrimPrefix(name, "*.")
		if name == "" || strings.ContainsAny(name, `.:\/`) {
			return nil // typed framework placeholders have their own observers
		}
		return view.VisitNameCandidates(ctx, name, nil, func(n *graph.Node) error {
			callable := n.Kind == graph.KindMethod || !member && n.Kind == graph.KindFunction
			typeTarget := !member && (site.Kind == graph.EdgeReferences || importPath != "") && (n.Kind == graph.KindType || n.Kind == graph.KindInterface)
			if !callable && !typeTarget || graph.IsReExportNode(n) {
				return nil
			}
			if importPath != "" {
				dir := filePathDir(n.FilePath)
				if dir != importPath && !strings.HasSuffix(dir, importPath) && !strings.HasSuffix(dir, "/"+lastPathComponent(importPath)) {
					return nil
				}
			}
			if len(withoutAttributedTerminals([]*graph.Node{n})) == 0 {
				return nil
			}
			return markNode(n)
		})
	}); err != nil {
		return err
	}
	if len(unknownAliases) == 0 && len(unknownNpm) == 0 {
		return nil
	}
	// An unproved alias may name any live JS/TS file. The missing input
	// gives no narrower root. Label one coarse event per deferred language
	// and file, rather than multiplying the corpus by held import sites.
	return view.VisitFileIdentities(ctx, func(file, language, _, _ string) error {
		if isJSTSPath(file) || language == "javascript" || language == "typescript" {
			for _, deferred := range unknownAliases {
				if err := mark(file, deferred, "ts-alias", "unproved held host alias"); err != nil {
					return err
				}
			}
		}
		// An unknown workspace rewrite can also change the later native
		// directory buckets, whose relative tier admits non-JS files.
		for _, deferred := range unknownNpm {
			if err := mark(file, deferred, "npm-candidate", "unproved held host npm rewrite"); err != nil {
				return err
			}
		}
		return nil
	})
}
