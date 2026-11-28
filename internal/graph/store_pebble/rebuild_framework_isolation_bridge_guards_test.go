package store_pebble

import (
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRebuildBridgeIsolationMarkerGuards(t *testing.T) {
	ctx := t.Context()
	marker := &graph.Edge{From: "caller", To: "placeholder", Kind: graph.EdgeCalls, FilePath: "site.ts", Line: 4,
		Meta: map[string]any{"via": "rn.native", "rn_module": "Calendar", "rn_method": "create"}}
	t.Run("held key differs from payload", func(t *testing.T) {
		b := newBuild(t, FullProfile)
		other := *marker
		other.Line++
		require.NoError(t, b.captureRebuildFrameworkHeldMarker(marker, pendingEdgeKey(&other), []string{"java"}))
		p := rebuildBridgeIsolation{rebuildFrameworkIsolation: rebuildFrameworkIsolation{b: b}}
		err := p.heldMarkers(ctx)
		require.ErrorIs(t, err, errInvalidRecord)
		require.ErrorContains(t, err, "framework held marker identity")
	})
	t.Run("indexed live marker disappears before replay", func(t *testing.T) {
		b := newBuild(t, FullProfile)
		method := &graph.Node{ID: "method", Kind: graph.KindMethod, Name: "create", Language: "typescript", FilePath: "method.ts", Meta: marker.Meta}
		b.AddBatch([]*graph.Node{method}, []*graph.Edge{marker})
		receipts := func(yield func(ParseFacts, error) bool) {
			require.NoError(t, b.pending.Delete(pendingEdgeKey(marker), pebble.NoSync))
			yield(ParseFacts{EffectiveLanguage: "typescript", File: graph.FileMetaRow{FilePath: marker.FilePath}, Edges: []*graph.Edge{marker}}, nil)
		}
		err := b.MarkRebuildBridgeIsolation(ctx, receipts, false, false, []string{"java"}, func(string) string { return "typescript" })
		require.ErrorIs(t, err, errInvalidRecord)
		require.ErrorContains(t, err, "framework isolation lost bridge marker")
	})
}
