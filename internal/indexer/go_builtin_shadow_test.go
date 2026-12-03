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
		require.Equal(t, []string{"fixture/target.go::Count"}, calls("LocalShadow"))
	})
	t.Run("SameLine", func(t *testing.T) {
		require.ElementsMatch(t, []string{"fixture::builtin::go::len", "fixture/target.go::Count"}, calls("SameLine"))
	})
}
