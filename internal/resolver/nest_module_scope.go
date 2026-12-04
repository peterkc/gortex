package resolver

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

type nestModuleScope struct{ repo, workspace string }

func (r *Resolver) nestModulesFor(scope nestModuleScope) []*graph.Node {
	r.nestModulesMu.Lock()
	defer r.nestModulesMu.Unlock()
	modules, ok := r.nestModules[scope]
	if !ok {
		modules = graph.ReadRepoNodesByKindsWithMetaKey(r.graph, scope.repo, scope.workspace, []graph.NodeKind{graph.KindType}, "nest_module")
		if r.nestModules == nil {
			r.nestModules = make(map[nestModuleScope][]*graph.Node)
		}
		r.nestModules[scope] = modules
	}
	return modules
}

// nestVisibleBindings filters only when the consumer has one statically known
// module. A nil result for a known scope is not the legacy repo-wide census.
func (r *Resolver) nestVisibleBindings(e *graph.Edge, token string, bound map[string][]string) map[string][]string {
	if len(bound) == 0 {
		return bound
	}
	caller := r.cachedGetNode(e.From)
	if caller == nil {
		return bound
	}
	ownerName := nodeReceiverType(caller)
	ownerID := caller.FilePath + "::" + ownerName
	modules := r.nestModulesFor(nestModuleScope{repo: caller.RepoPrefix, workspace: caller.WorkspaceID})
	var owner *graph.Node
	visible := make(map[string]bool)
	for _, module := range modules {
		if module.Meta["nest_global"] == true {
			exports, known := module.Meta["nest_exports"].(string)
			if !known {
				return bound
			}
			visible[module.ID] = slices.Contains(strings.Fields(exports), token)
		}
		members, _ := module.Meta["nest_members"].(string)
		for _, member := range strings.Fields(members) {
			if r.nestModuleRef(module.FilePath, member) == ownerID {
				if owner != nil && owner.ID != module.ID {
					return bound
				}
				owner = module
			}
		}
	}
	if owner == nil {
		return bound
	}
	imports, _ := owner.Meta["nest_imports"].(string)
	for _, name := range strings.Fields(imports) {
		id := r.nestModuleRef(owner.FilePath, name)
		module := r.cachedGetNode(id)
		if module == nil {
			return bound
		}
		exports, known := module.Meta["nest_exports"].(string)
		if !known {
			return bound
		}
		visible[id] = slices.Contains(strings.Fields(exports), token)
	}
	visible[owner.ID] = true
	filtered := make(map[string][]string)
	for class, providers := range bound {
		if slices.ContainsFunc(providers, func(id string) bool { return visible[id] }) {
			filtered[class] = providers
		}
	}
	return filtered
}

// nestModuleRef uses named TS import edges, not the repo-wide name index.
// Resolve an import in either its raw or settled state.
func (r *Resolver) nestModuleRef(file, name string) string {
	if n := r.cachedGetNode(file + "::" + name); n != nil && n.Kind == graph.KindType {
		return n.ID
	}
	for _, edge := range r.callerOutEdges(file) {
		if edge.Kind != graph.EdgeImports {
			continue
		}
		id := edge.To
		if spec, raw := strings.CutPrefix(id, "unresolved::import::"); raw {
			id = resolveJSTSImportTarget(r.cachedGetNode, r.pathAlias, file, spec)
		}
		if n := r.cachedGetNode(id); n != nil && n.Kind == graph.KindType &&
			(edge.Alias == name || (edge.Alias == "" && n.Name == name)) {
			return n.ID
		}
	}
	return ""
}
