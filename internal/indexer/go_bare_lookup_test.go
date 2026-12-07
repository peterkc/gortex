package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestGoBareLookupRestubAcrossRoutes(t *testing.T) {
	for _, route := range []string{"memory", "sqlite-shadow", "sqlite-direct"} {
		t.Run(route, func(t *testing.T) {
			dir := t.TempDir()
			caller, callee := filepath.Join(dir, "use.go"), filepath.Join(dir, "decl.go")
			const use = "package p\nfunc Use(x int){ Hook(x) }\n"
			const decl = "package p\ntype T struct{}\nfunc (T) Hook(int) {}\n"
			writeFile(t, caller, use)
			writeFile(t, callee, decl+"func Hook(int) {}\n")
			var g graph.Store = graph.New()
			if route != "memory" {
				if route == "sqlite-direct" {
					t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
				} else {
					t.Setenv("GORTEX_SHADOW_MAX_FILES", "1000000")
				}
				g = newFTSStore(t)
			}
			reg := parser.NewRegistry()
			reg.Register(languages.NewGoExtractor())
			idx := New(g, reg, config.Default().Index, zap.NewNop())
			t.Cleanup(idx.Close)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			check := func(stage, want string, kinds ...graph.EdgeKind) {
				t.Helper()
				for _, kind := range kinds {
					from := "use.go::Use"
					if kind == graph.EdgeArgOf {
						from += "#param:x"
					}
					var targets []string
					for _, e := range g.GetOutEdges(from) {
						if e.Kind == kind {
							targets = append(targets, e.To)
							require.Equal(t, true, e.Meta[graph.MetaGoBareLookup], stage)
						}
					}
					require.Equal(t, []string{want}, targets, "%s: %s", stage, kind)
				}
			}
			check("cold", "decl.go::Hook", graph.EdgeCalls, graph.EdgeArgOf)
			// Withdraw only the function; the same-name method stays available.
			writeFile(t, callee, decl)
			require.NoError(t, idx.IndexFile(callee))
			idx.resolver.ResolveFilesAndIncoming([]string{"decl.go"})
			// Provider withdrawal drops arg_of until the caller is reparsed.
			check("callee edit", "unresolved::Hook", graph.EdgeCalls)
			writeFile(t, caller, "// edit\n"+use)
			require.NoError(t, idx.IndexFile(caller))
			check("caller edit", "unresolved::Hook", graph.EdgeCalls, graph.EdgeArgOf)
			writeFile(t, callee, decl+"func Hook(int) {}\n")
			require.NoError(t, idx.IndexFile(callee))
			idx.resolver.ResolveFilesAndIncoming([]string{"decl.go"})
			check("callee restored", "decl.go::Hook", graph.EdgeCalls, graph.EdgeArgOf)
		})
	}
}
