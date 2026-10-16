package indexer

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
)

func TestFullIndexLogsOrigin(t *testing.T) {
	for _, tc := range []struct {
		origin string
		shadow bool
		first  bool
	}{
		{"unknown", false, true},
		{"test_caller", true, true},
		{"test_caller", false, false},
	} {
		t.Run(fmt.Sprintf("%s/shadow=%t/first=%t", tc.origin, tc.shadow, tc.first), func(t *testing.T) {
			core, logs := observer.New(zap.InfoLevel)
			var store graph.Store = graph.New()
			if tc.shadow {
				store = newFTSStore(t)
			}
			idx := newTestIndexer(store)
			if !tc.first {
				idx.indexCount.Store(1)
			}
			idx.logger = zap.New(core)
			idx.SetRepoPrefix("origin-repo")
			ctx := context.Background()
			if tc.origin != "unknown" {
				ctx = WithIndexOrigin(ctx, tc.origin)
			}
			_, err := idx.IndexCtx(ctx, setupTestDir(t))
			require.NoError(t, err)
			entries := logs.FilterMessage("indexer: full index started").All()
			require.Len(t, entries, 1)
			fields := entries[0].ContextMap()
			assert.Equal(t, "origin-repo", fields["repo"])
			assert.Equal(t, tc.origin, fields["origin"])
			assert.Equal(t, tc.first, fields["first_index"])
			assert.Equal(t, tc.shadow, fields["shadow"])
		})
	}
}
