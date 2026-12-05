package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// resolveVueTemplateImport pins template names to default imports. Bare packages
// stay unresolved; unavailable explicit Vue paths cannot fall back by name.
func (r *Resolver) resolveVueTemplateImport(e *graph.Edge, name string, stats *ResolveStats) bool {
	matched, target, invalid := false, "", false
	importedPath := ""
	raw, _ := e.Meta["template_name"].(string)
	for _, imp := range r.graph.GetOutEdges(e.FilePath) {
		local, _ := imp.Meta["vue_default_import"].(string)
		if imp.Kind != graph.EdgeImports || local == "" || (local != name && local != raw) {
			continue
		}
		matched = true
		path, _, _ := importBindingOf(imp)
		path = strings.TrimPrefix(path, "external::")
		if importedPath != "" && importedPath != path {
			invalid = true
		}
		importedPath = path
		file := path
		if n := r.cachedGetNode(file); n == nil || n.Kind != graph.KindFile {
			file = resolveJSTSImportTarget(r.cachedGetNode, r.pathAlias, e.FilePath, path)
		}
		id := ""
		if file != "" {
			for _, symbol := range []string{local, "default", importPathBasename(file)} {
				if n := r.cachedGetNode(file + "::" + symbol); n != nil {
					id = n.ID
					break
				}
			}
			if id == "" {
				invalid = true
			}
		} else if strings.HasPrefix(path, ".") || strings.HasPrefix(path, "@/") || strings.HasPrefix(path, "~/") {
			// Vite/Nuxt aliases may not be known to the JS/TS path resolver. Narrow
			// the legacy search to Vue candidates whose path has the imported tail.
			tail := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(path, "./"), "@/"), "~/")
			tail = strings.TrimSuffix(tail, ".vue") + ".vue"
			for _, n := range r.cachedFindNodesByNameInRepoForEdge(importPathBasename(path), r.callerRepoPrefix(e), e) {
				if n.Language != "vue" || n.Meta["component"] != true || (n.FilePath != tail && !strings.HasSuffix(n.FilePath, "/"+tail)) {
					continue
				}
				if id != "" && id != n.ID {
					invalid = true
				}
				id = n.ID
			}
			// A relative path names a file in this repository, so a miss means
			// the target is missing, not somewhere else. An alias the resolver
			// does not know cannot prove that, so it keeps the name fallback.
			if id == "" && (strings.HasSuffix(path, ".vue") || strings.HasPrefix(path, ".")) {
				invalid = true
			}
		} else {
			invalid = true
		}
		if target != "" && target != id {
			invalid = true
		}
		target = id
	}
	if !matched || (!invalid && target == "") {
		return false
	}
	if invalid || target == "" {
		stats.Unresolved++
		return true
	}
	e.To = target
	e.Origin = graph.OriginASTResolved
	e.Confidence = 0.95
	e.Meta["resolution"] = "import_binding"
	stats.Resolved++
	return true
}

// resolveVueTemplateName binds a template tag that no default import names
// (Nuxt auto-imports, globally registered components). With no import as
// evidence it binds only a unique Vue/JS/TS component of that name, as a
// name match: another language's symbol or a non-component is not a
// component, and two same-named components leave the tag unresolved.
func (r *Resolver) resolveVueTemplateName(e *graph.Edge, name string, stats *ResolveStats) {
	var match *graph.Node
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(name, r.callerRepoPrefix(e), e) {
		if !isVueTemplateComponent(n) {
			continue
		}
		if match != nil && match.ID != n.ID {
			stats.Unresolved++
			return
		}
		match = n
	}
	if match == nil {
		stats.Unresolved++
		return
	}
	e.To = match.ID
	e.Origin = graph.OriginTextMatched
	e.Meta["resolution"] = vueTemplateNameResolution
	stats.Resolved++
}

// vueTemplateNameResolution tags a template tag bound by name alone.
const vueTemplateNameResolution = "component_name"

func isVueTemplateNameBind(e *graph.Edge) bool {
	return e.Meta["template"] == true && e.Meta["resolution"] == vueTemplateNameResolution
}

func isVueTemplateComponent(n *graph.Node) bool {
	switch n.Language {
	case "vue", "javascript", "typescript":
	default:
		return false
	}
	ui, _ := n.Meta["ui_component"].(string)
	return ui != "" || n.Meta["component"] == true
}
