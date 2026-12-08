package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestGoBuiltinCallShadowIndex(t *testing.T) {
	f := newContractJobFixture(t, map[string]string{
		"flow.go": `package p2
func Shadow(len func([]string) int, xs []string) int { return len(xs) }
func LocalShadow(xs []string) int { len := Count; return len(xs) }
func SameLine(xs []string) int { n := len(xs); len := Count; return n + len(xs) }
`,
		"target.go": `package p2
func Count(xs []string) int { return 1 }
`,
	})
	calls := func(owner string) []string {
		var targets []string
		for _, e := range f.store.GetOutEdges("fixture/flow.go::" + owner) {
			if e.Kind == graph.EdgeCalls {
				targets = append(targets, e.To)
			}
		}
		return targets
	}
	t.Run("Parameter", func(t *testing.T) {
		shadow := calls("Shadow")
		require.Len(t, shadow, 1)
		require.True(t, graph.IsUnresolvedTarget(shadow[0]), "got %s, want unresolved", shadow[0])
	})
	t.Run("Alias", func(t *testing.T) {
		require.Equal(t, []string{"unresolved::go-local::len"}, calls("LocalShadow"))
	})
	t.Run("SameLine", func(t *testing.T) {
		require.ElementsMatch(t, []string{"fixture::builtin::go::len", "unresolved::go-local::len"}, calls("SameLine"))
	})
}

func TestGoLocalCallAliasEditChain(t *testing.T) {
	const decl = "package p\nfunc Helper() {}\n"
	f, _, l := mcpChainFixture(t, map[string]string{
		"use.go":  "package p\nfunc Use() { f := Helper; f() }\n",
		"decl.go": decl,
	}, false)
	for _, step := range []struct{ name, file, src string }{
		{"unique", "extra.go", "package p\n"},
		{"tie", "tie.go", decl},
		{"unique_again", "tie.go", "package p\n"},
		{"other_package", "decl.go", "package other\nfunc Helper() {}\n"},
	} {
		mcpEdit(t, l, f, func() { builderWriteFile(t, f.worktree, step.file, step.src) })
		t.Run(step.name, func(t *testing.T) {
			flat := builderOpenStore(t, "flat-"+step.name)
			builderIndex(t, flat, f.worktree)
			view := chainMaterialize(t, f)
			defer view.Close()
			const caller = "repo/use.go::Use"
			out := view.Reader.GetOutEdges(caller)
			require.Equal(t, builderRenderEdges(flat.GetOutEdges(caller)), builderRenderEdges(out))
			var calls []string
			for _, e := range out {
				if e.Kind == graph.EdgeCalls {
					calls = append(calls, e.To)
				}
			}
			require.Equal(t, []string{"unresolved::go-local::f"}, calls)
		})
	}
}
