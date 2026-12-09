package resolver

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func reviewV51Resolve(t *testing.T, callerFile, callerRepo, callerLanguage, spec string, candidates []*graph.Node, meta map[string]any) *graph.Edge {
	t.Helper()
	g := graph.New()
	caller := &graph.Node{ID: callerFile + "::Use", Name: "Use", Language: callerLanguage, FilePath: callerFile, RepoPrefix: callerRepo, Kind: graph.KindFunction}
	g.AddNode(caller)
	r := New(g)
	e := &graph.Edge{From: caller.ID, FilePath: caller.FilePath, Kind: graph.EdgeCalls, To: "unresolved::extern::" + spec, Meta: meta}
	scope, _ := r.resolverNameScopeForEdge(e, "")
	r.nodesByExternLanguageName = map[string]map[string][]*graph.Node{scope.languageKey: {"Open": candidates}}
	var stats ResolveStats
	r.resolveExtern(e, spec, &stats)
	return e
}

// A restubbed local bind can re-resolve to a foreign directory match.
// Neither foreign bind path should carry the prior local target forward.
func TestReviewV51ForeignBindKeepsLocalTarget(t *testing.T) {
	const spec = "example.test/app/store::Open"
	const target = "unresolved::extern::" + spec
	foreign := &graph.Node{ID: "app/store/s.go::Open", Name: "Open", FilePath: "app/store/s.go", RepoPrefix: "app", Language: "go", Kind: graph.KindFunction}
	for _, tc := range []struct{ name, callerLanguage string }{
		{"go_fallback", "go"},
		{"direct_cross_repo", ""}, // No caller language, as in a partial graph.
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := map[string]any{"go_extern_target": target, "go_import": spec}
			e := reviewV51Resolve(t, "repo/use.go", "repo", tc.callerLanguage, spec, []*graph.Node{foreign}, meta)
			if e.To != foreign.ID || !e.CrossRepo {
				t.Fatalf("setup: expected foreign bind, got To=%s CrossRepo=%v", e.To, e.CrossRepo)
			}
			if _, kept := e.Meta["go_extern_target"]; kept {
				t.Errorf("foreign resolveExtern bind kept local go_extern_target: %v", e.Meta)
			}
			if e.Meta["go_import"] != spec || meta["go_extern_target"] != target {
				t.Errorf("clearing local target changed other metadata or the input map: output=%v input=%v", e.Meta, meta)
			}
		})
	}
}
