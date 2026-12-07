package store_pebble

import (
	"context"
	"io"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

type snapshotReadTracker struct {
	snapshotReader
	points       []string
	scans        []string
	scanContexts []context.Context
	steps        map[string]int
	seeks        map[string]int
	failPoint    string
	failure      error
}

func trackSnapshotReads(s *Snapshot) *snapshotReadTracker {
	tracker := &snapshotReadTracker{snapshotReader: s.snap, steps: make(map[string]int), seeks: make(map[string]int)}
	s.snap = tracker
	return tracker
}

func (r *snapshotReadTracker) Get(key []byte) ([]byte, io.Closer, error) {
	r.points = append(r.points, string(key))
	if r.failure != nil && string(key) == r.failPoint {
		return nil, nil, r.failure
	}
	return r.snapshotReader.Get(key)
}

func (r *snapshotReadTracker) NewIterWithContext(ctx context.Context, opts *pebble.IterOptions) (snapshotIterator, error) {
	prefix := string(opts.LowerBound)
	r.scans = append(r.scans, prefix)
	r.scanContexts = append(r.scanContexts, ctx)
	i, err := r.snapshotReader.NewIterWithContext(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &trackedSnapshotIterator{snapshotIterator: i, tracker: r, prefix: prefix}, nil
}

func TestSnapshotVisitNodesByKindStopsOnRequestCancel(t *testing.T) {
	b := newBuild(t, DefaultProfile)
	b.AddBatch([]*graph.Node{
		{ID: "a.go", Kind: graph.KindFile, FilePath: "a.go"},
		{ID: "b.go", Kind: graph.KindFile, FilePath: "b.go"},
	}, nil)
	require.NoError(t, b.Publish(t.Context()))
	s := snapshot(t, b)
	require.Equal(t, 2, s.NodeCount())
	reads := trackSnapshotReads(s)
	type mark struct{}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), mark{}, true))
	defer cancel()
	var got []string
	err := s.VisitNodesByKind(ctx, graph.KindFile, func(n *graph.Node) {
		got = append(got, n.ID)
		cancel()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []string{"a.go"}, got)
	require.Equal(t, []string{string(keyStrings([]byte{familyNodeKind}, string(graph.KindFile)))}, reads.scans)
	require.Equal(t, []string{string(keyStrings([]byte{familyNode}, "a.go"))}, reads.points)
	require.Equal(t, true, reads.scanContexts[0].Value(mark{}))
}

type trackedSnapshotIterator struct {
	snapshotIterator
	tracker *snapshotReadTracker
	prefix  string
}

func (i *trackedSnapshotIterator) Next() bool {
	i.tracker.steps[i.prefix]++
	return i.snapshotIterator.Next()
}

func (i *trackedSnapshotIterator) SeekGE(key []byte) bool {
	i.tracker.seeks[i.prefix]++
	return i.snapshotIterator.SeekGE(key)
}
