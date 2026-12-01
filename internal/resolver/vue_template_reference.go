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
	var w3Template any
	if graph.W3NativeOrder != nil { w3Template = graph.W3NativeOrderEdge(e) }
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
		var w3Node *graph.Node
		w3Route := ""
		if file != "" {
			for _, symbol := range []string{local, "default", importPathBasename(file)} {
				if n := r.cachedGetNode(file + "::" + symbol); n != nil {
					id = n.ID
					w3Node, w3Route = n, "symbol:" + symbol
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
				w3Node, w3Route = n, "basename-and-vue-path"
			}
			if id == "" && strings.HasSuffix(path, ".vue") {
				invalid = true
			}
		} else {
			invalid = true
		}
		if target != "" && target != id {
			invalid = true
		}
		target = id
		if graph.W3NativeOrder != nil {
			graph.W3NativeOrder("Vue MC-3", "import-probe", [5]any{e.From, e.Kind, e.To, e.FilePath, e.Line}, map[string]any{
				"template": w3Template, "import": graph.W3NativeOrderEdge(imp), "path": path, "file": file, "route": w3Route, "selected": w3Node, "invalid": invalid,
			})
		}
	}
	if graph.W3NativeOrder != nil && matched {
		graph.W3NativeOrder("Vue MC-3", "vote", [5]any{e.From, e.Kind, e.To, e.FilePath, e.Line}, map[string]any{
			"target": target, "bound": !invalid && target != "", "invalid": invalid,
		})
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
