package resolver

import (
	"iter"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

type r51LegacySpoolStore struct {
	graph.Store
	edge *graph.Edge
}

func (s r51LegacySpoolStore) EdgesWithUnresolvedTarget() iter.Seq[*graph.Edge] {
	return func(yield func(*graph.Edge) bool) { yield(s.edge) }
}

func TestR51ResolveAllSpoolRefusal(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", filepath.Join(root, "absent"))
	// Exceed the legacy inline charge with one synthetic pending occurrence.
	edge := &graph.Edge{From: "caller", To: "unresolved::target", Kind: graph.EdgeCalls,
		FilePath: strings.Repeat("x", resolveSpoolInlineBytes+1), Line: 1}
	store := r51LegacySpoolStore{Store: graph.New(), edge: edge}
	_, err := New(store).ResolveAllContext(t.Context())
	require.Error(t, err, "the native spool must actually fail")
	require.ErrorIs(t, err, os.ErrNotExist)
	before := New(store).ResolveAll()
	require.NotNil(t, before)
	journal := r51ResolverStart(t, root, "shadow")
	after := New(store).ResolveAll()
	require.Equal(t, before, after, "capture must not alter the legacy return")
	require.Equal(t, "unresolved::target", edge.To)
	require.ErrorContains(t, graph.R51Finish(), "R51 ResolveAll:")
	data, err := os.ReadFile(journal)
	require.NoError(t, err)
	require.NotContains(t, string(data), `"type":"footer"`)
}
