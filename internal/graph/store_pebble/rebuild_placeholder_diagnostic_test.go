package store_pebble

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRebuildPlaceholderDiagnosticDigest(t *testing.T) {
	ctx := t.Context()
	b := newBuild(t, FullProfile)
	const src = "unresolved::field"
	b.AddBatch(nil, []*graph.Edge{{From: src, To: "arg", Kind: graph.EdgeArgOf, Line: 1}, {From: src, To: "other", Kind: graph.EdgeValueFlow, Line: 2}})
	p, err := b.CapturePlaceholderSources(ctx, 1<<20)
	require.NoError(t, err)
	defer func() { require.NoError(t, p.Close()) }()
	before, err := p.DiagnosticPlaceholder(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, before.SiteRows)
	require.Zero(t, before.MoveRows)
	ref := &graph.Edge{From: "caller", To: "target", Kind: graph.EdgeReferences, Line: 1}
	require.NoError(t, p.Record(ctx, []graph.EdgeReindex{{Edge: ref, OldTo: src}}))
	after, err := p.DiagnosticPlaceholder(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, after.SiteRows)
	require.EqualValues(t, 1, after.MoveRows)
	require.EqualValues(t, 2, after.Rows)
	require.Equal(t, p.stats, after.Stats)
	require.NotEqual(t, before.SHA256, after.SHA256)
	// Independent complete row encoding, including empty values.
	var encoded []byte
	require.NoError(t, pendingVisit(ctx, b.pending, placeholderPrefix, func(r row) error {
		encoded = binary.BigEndian.AppendUint64(encoded, uint64(len(r.key)))
		encoded = append(encoded, r.key...)
		encoded = binary.BigEndian.AppendUint64(encoded, uint64(len(r.value)))
		encoded = append(encoded, r.value...)
		return nil
	}))
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(encoded)), after.SHA256)
	stats, err := p.Apply(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, stats.Reindexes)
}
