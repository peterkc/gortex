package store_pebble

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
)

func TestHeadPublicationIDDistinguishesEqualColdPublications(t *testing.T) {
	publish := func() (map[string]string, LocalPublicationRecord, PublicationID) {
		o := ownerTestInit(t)
		stages := ownerTestStages(t, routeTestSource, StageSearch, nil)
		b, err := o.begin(t.Context(), routeTestOldLease, nil, stages[0].Witness)
		require.NoError(t, err)
		require.NotNil(t, b)
		defer func() { require.NoError(t, b.head.Close()) }()
		ownerTestPublish(t, b, stages)
		row := ownerTestRow(t, o)

		snap := b.head.OpenSnapshotWithPublicationID()
		defer func() { require.NoError(t, snap.Close()) }()
		w, id, err := snap.PublicationWithID()
		require.NoError(t, err)
		require.NotZero(t, id)
		require.Equal(t, stages[len(stages)-1].Witness, w)
		_, digest, err := snap.PublicationWithDigest()
		require.NoError(t, err)
		require.Equal(t, row.Publication.WitnessDigest, digest)
		require.Equal(t, row.Publication.Version, w.Version())

		reuse, err := o.begin(t.Context(), routeTestNewLease, b.head, stages[0].Witness)
		require.NoError(t, err)
		require.Nil(t, reuse, "an equal version must reuse the serving route")
		require.Equal(t, row, ownerTestRow(t, o))

		rows := publicationIDRows(t, b.head)
		raw, ok := rows["W"]
		require.True(t, ok, "the full keyspace must include the physical witness row")
		require.Equal(t, digest, HeadDigest(blake3.Sum256([]byte(raw))))
		require.NoError(t, os.Remove(filepath.Join(b.head.directory, publicationIDFile)))
		reuse, err = o.begin(t.Context(), routeTestNewLease, b.head, stages[0].Witness)
		require.NoError(t, err)
		require.Nil(t, reuse, "the same version also reuses the route without an ID file")
		require.Equal(t, row, ownerTestRow(t, o))
		return rows, row.Publication, id
	}
	firstRows, first, firstID := publish()
	secondRows, second, secondID := publish()
	require.Equal(t, firstRows, secondRows, "the entire Pebble keyspace must be identical")
	require.Equal(t, first.WitnessDigest, second.WitnessDigest)
	require.Equal(t, first.Version, second.Version)
	require.NotEqual(t, firstID, secondID)
}

func TestHeadPublicationIDRotatesOnDuplicateNoOpDelta(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "head")
	stages := ownerTestStages(t, routeTestSource, StageSearch, nil)
	want := stages[len(stages)-1].Witness
	var digest HeadDigest
	var latestID PublicationID
	func() {
		h, err := OpenHead(dir, testHeadIncarnation, FullProfile)
		require.NoError(t, err)
		defer func() { require.NoError(t, h.Close()) }()
		for _, stage := range stages {
			digest, err = h.PublishStage(ctx, stage)
			require.NoError(t, err)
		}
		rows := publicationIDRows(t, h)
		// No data tables: PublishDelta still ingests the unchanged witness.
		delta := StageTables{Dir: t.TempDir(), Incarnation: testHeadIncarnation, Base: digest, Witness: want}
		firstDigest, err := h.PublishDelta(ctx, delta)
		require.NoError(t, err)
		require.Equal(t, digest, firstDigest)
		firstSidecar, err := os.ReadFile(filepath.Join(dir, "publication-id"))
		require.NoError(t, err)
		old := h.OpenSnapshotWithPublicationID()
		defer func() { require.NoError(t, old.Close()) }()

		secondDigest, err := h.PublishDelta(ctx, delta)
		require.NoError(t, err)
		require.Equal(t, digest, secondDigest)
		require.Equal(t, rows, publicationIDRows(t, h))

		// Decode the old pin for the first time after the duplicate commits.
		oldWitness, oldID, err := old.PublicationWithID()
		require.NoError(t, err)
		require.NotZero(t, oldID)
		require.Equal(t, want, oldWitness)
		require.Equal(t, fmt.Sprintf("%x\n%x\n", oldID[:], digest[:]), string(firstSidecar))

		fresh := h.OpenSnapshotWithPublicationID()
		defer func() { require.NoError(t, fresh.Close()) }()
		w, id, err := fresh.PublicationWithID()
		require.NoError(t, err)
		require.Equal(t, want, w)
		require.NotZero(t, id)
		require.NotEqual(t, oldID, id)
		latestID = id
	}()

	// Check what an offline reader sees without opening Pebble.
	sidecar, err := os.ReadFile(filepath.Join(dir, "publication-id"))
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%x\n%x\n", latestID[:], digest[:]), string(sidecar))

	reopened, err := OpenHead(dir, testHeadIncarnation, FullProfile)
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.Close()) }()
	snap := reopened.OpenSnapshotWithPublicationID()
	defer func() { require.NoError(t, snap.Close()) }()
	w, id, err := snap.PublicationWithID()
	require.NoError(t, err)
	require.Equal(t, want, w)
	require.Equal(t, latestID, id)
}

func publicationIDRows(t *testing.T, h *Head) map[string]string {
	t.Helper()
	iter, err := h.db.NewIterWithContext(t.Context(), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, iter.Close()) }()
	rows := make(map[string]string)
	for ok := iter.First(); ok; ok = iter.Next() {
		value, err := iter.ValueAndErr()
		require.NoError(t, err)
		rows[string(iter.Key())] = string(value)
	}
	require.NoError(t, iter.Error())
	return rows
}
