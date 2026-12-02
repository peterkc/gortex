package goanalysis

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// BenchmarkGoUseApplyManyUsesOfOnePair measures the go-types pass over one
// function that calls one target from calls lines. "first" applies to a graph
// that holds only the nodes; "again" applies over the first pass's output, so
// the pair's bucket holds one edge per use. Each op is a whole Enrich call,
// so a fixed cost per call sits under both sizes: compare N=200 with N=2000
// to see how the apply grows.
func BenchmarkGoUseApplyManyUsesOfOnePair(b *testing.B) {
	for _, calls := range []int{200, 2000} {
		root, err := filepath.EvalSymlinks(b.TempDir())
		require.NoError(b, err)
		nodes := useSitesFixture(b, root, calls)
		graphWithNodes := func() graph.Store {
			g := graph.New()
			for _, n := range nodes {
				c := *n
				g.AddNode(&c)
			}
			return g
		}
		b.Run(fmt.Sprintf("first/N=%d", calls), func(b *testing.B) {
			provider := NewProvider(ModeTypeCheck, false, zap.NewNop())
			defer provider.Close()
			b.ReportAllocs()
			for b.Loop() {
				if _, err := provider.Enrich(graphWithNodes(), root); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("again/N=%d", calls), func(b *testing.B) {
			provider := NewProvider(ModeTypeCheck, false, zap.NewNop())
			defer provider.Close()
			g := graphWithNodes()
			if _, err := provider.Enrich(g, root); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := provider.Enrich(g, root); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
