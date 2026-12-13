package store_pebble

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSnapshotCentralityPresenceRetainsReadError(t *testing.T) {
	b := newBuild(t, FullProfile)
	require.NoError(t, b.Publish(t.Context()))
	s := snapshot(t, b)
	read := trackSnapshotReads(s)
	const id = "lib.go::Anchor"
	fault := errors.New("injected presence read fault")
	read.failPoint, read.failure = string(keyStrings([]byte{familyNode}, id)), fault
	got, err := s.GetNodePresenceByIDsContext(t.Context(), []string{id})
	require.Nil(t, got)
	require.ErrorIs(t, err, fault)
	require.ErrorIs(t, s.ReadError(), fault, "the reply owner must refuse the failed centrality read")
}
