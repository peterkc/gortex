package resolver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildTemporalClosureOwnerBound(t *testing.T) {
	// Match the configured whole-build census budget and record charge,
	// independently of the implementation constants.
	const budget, rowCharge = 64 << 20, 64
	text := strings.Repeat("x", budget)
	selection, err := NewFrameworkSynthesizerSelection([]string{SynthTemporalStub})
	require.NoError(t, err)
	accept := func(t *testing.T, rules store_pebble.RebuildRelationClosureRules, n *graph.Node) {
		t.Helper()
		require.NoError(t, rules.NodeBridge(n, nil))
	}
	refuse := func(t *testing.T, rules store_pebble.RebuildRelationClosureRules, n *graph.Node) {
		t.Helper()
		err := rules.NodeBridge(n, nil)
		require.ErrorIs(t, err, store_pebble.ErrRebuildLinkInputSize)
		require.ErrorContains(t, err, "Temporal closure owner census")
	}

	t.Run("owner record", func(t *testing.T) {
		rules := RebuildRelationClosureRules(selection, nil)
		atLimit := &graph.Node{ID: text[:budget-rowCharge-1], Name: "f", Language: "go", Kind: graph.KindFunction}
		accept(t, rules, atLimit)
		accept(t, rules, atLimit) // visiting the same owner adds no charge
		accept(t, rules, &graph.Node{ID: "foreign", Name: "f", Language: "ruby", Kind: graph.KindFunction})
		refuse(t, rules, &graph.Node{ID: "other", Name: "f", Language: "go", Kind: graph.KindMethod})
	})

	for _, paramFirst := range []bool{false, true} {
		label := "callable first"
		if paramFirst {
			label = "param first"
		}
		t.Run(label, func(t *testing.T) {
			// The ID is stored once and the name is charged in both maps.
			const id = "fn"
			const nameBytes = (budget - 2*rowCharge - len(id)) / 2
			param := &graph.Node{ID: id + "#param:0", Language: "go", Kind: graph.KindParam}
			for _, extra := range []int{0, 1} {
				rules := RebuildRelationClosureRules(selection, nil)
				fn := &graph.Node{ID: id, Name: text[:nameBytes+extra], Language: "go", Kind: graph.KindFunction}
				first, second := fn, param
				if paramFirst {
					first, second = second, first
				}
				accept(t, rules, first)
				if extra == 0 {
					accept(t, rules, second)
					accept(t, rules, second)
				} else {
					refuse(t, rules, second)
				}
			}
		})
	}
}
