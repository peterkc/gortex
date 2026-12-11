package store_pebble

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/cockroachdb/pebble/v2/vfs/errorfs"
	"github.com/stretchr/testify/require"
)

func TestHeadPublicationInvalidationRefusesBeforeIngest(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   errorfs.OpKind
	}{
		{"remove", errorfs.OpRemove},
		{"dir-open", errorfs.OpOpenDir},
		{"dir-sync", errorfs.OpFileSync},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			o := ownerTestInit(t)
			stages := ownerTestStages(t, routeTestSource, StageFileGraph, nil)
			old, next := stages[0], stages[1]
			b, err := o.begin(ctx, routeTestOldLease, nil, old.Witness)
			require.NoError(t, err)
			func() {
				defer func() { require.NoError(t, b.head.Close()) }()
				require.NoError(t, b.publishStage(ctx, old))
			}()
			want := ownerTestRow(t, o)
			mark := uint64(5)
			want.Publication.EventID = &mark
			require.NoError(t, o.recordServing(ctx, want.Serving, want.Publication))
			dir := want.Serving.Directory
			idFile := filepath.Join(dir, publicationIDFile)
			binding := readPublicationBinding(vfs.Default, dir)
			require.NotZero(t, binding.id)
			require.Equal(t, want.Publication.WitnessDigest, binding.digest)

			faultPath := dir
			if tc.op == errorfs.OpRemove {
				faultPath = idFile
			}
			var ingestOpenedWitness atomic.Bool
			options := headOptions()
			options.FS = errorfs.Wrap(options.FS, errorfs.InjectorFunc(func(op errorfs.Op) error {
				// Only Pebble's ingest opens the sealed witness SST through this FS.
				if op.Kind == errorfs.OpOpen && filepath.Dir(op.Path) == next.Dir && strings.HasPrefix(filepath.Base(op.Path), "witness-") {
					ingestOpenedWitness.Store(true)
				}
				return nil
			}))
			db, err := pebble.Open(dir, options)
			require.NoError(t, err)
			h := &Head{db: db, options: options, incarnation: next.Incarnation, profile: old.Witness.Profile, directory: dir}
			t.Cleanup(func() { require.NoError(t, h.Close()) })
			b.head = h
			// Pebble cloned options on open. Fault only the head's sidecar I/O,
			// not Pebble's own operations on the directory.
			options.FS = errorfs.Wrap(vfs.Default, errorfs.InjectorFunc(func(op errorfs.Op) error {
				if op.Kind == tc.op && op.Path == faultPath {
					return errorfs.ErrInjected
				}
				return nil
			}))

			err = b.publishStage(ctx, next)
			require.False(t, ingestOpenedWitness.Load(), "invalidation failure must refuse before ingest")
			require.ErrorIs(t, err, errorfs.ErrInjected)
			require.Equal(t, want, ownerTestRow(t, o), "serving locator and reuse receipt must not advance")
			w, receipt, err := h.ReconcilePublication(&want.Publication)
			require.NoError(t, err)
			require.Equal(t, want.Publication, receipt)
			require.Equal(t, old.Witness, w)

			snap := h.OpenSnapshotWithPublicationID()
			defer func() { require.NoError(t, snap.Close()) }()
			require.Nil(t, snap.GetNode("a.go::F"), "the offered file graph must not be visible")
			require.NoError(t, snap.ReadError())
			w, id, err := snap.PublicationWithID()
			require.NoError(t, err)
			require.Equal(t, old.Witness, w)
			if tc.op == errorfs.OpRemove {
				require.Equal(t, binding.id, id, "the failed removal left the old ID in place")
			} else {
				require.Zero(t, id, "a removed ID is unavailable even though the old witness still serves")
			}
		})
	}
}

func TestPublicationBindingInstallSyncOrder(t *testing.T) {
	dir := t.TempDir()
	temp := filepath.Join(dir, publicationIDTemp)
	var got []errorfs.Op
	fs := errorfs.Wrap(vfs.Default, errorfs.InjectorFunc(func(op errorfs.Op) error {
		if op.Kind == errorfs.OpFileSync || op.Kind == errorfs.OpRename {
			got = append(got, op)
		}
		return nil
	}))
	want := publicationBinding{id: PublicationID{1}, digest: HeadDigest{2}}
	require.NoError(t, writePublicationBinding(fs, dir, want))
	require.Equal(t, []errorfs.Op{
		{Kind: errorfs.OpFileSync, Path: temp},
		{Kind: errorfs.OpRename, Path: temp},
		{Kind: errorfs.OpFileSync, Path: dir},
	}, got)
	require.Equal(t, want, readPublicationBinding(vfs.Default, dir))
}

func TestHeadPublicationCaptureDuringEqualWitnessDelta(t *testing.T) {
	for _, capture := range []string{"snapshot", "checkpoint"} {
		t.Run(capture, func(t *testing.T) {
			ctx := t.Context()
			o := ownerTestInit(t)
			stages := ownerTestStages(t, routeTestSource, StageSearch, nil)
			b, err := o.begin(ctx, routeTestOldLease, nil, stages[0].Witness)
			require.NoError(t, err)
			h := b.head
			t.Cleanup(func() { require.NoError(t, h.Close()) })
			ownerTestPublish(t, b, stages)
			old := readPublicationBinding(h.options.FS, h.directory)
			require.NotZero(t, old.id)
			witness := stages[len(stages)-1].Witness
			delta := StageTables{Dir: t.TempDir(), Incarnation: h.incarnation, Base: old.digest, Witness: witness}

			idFile := filepath.Join(h.directory, publicationIDFile)
			var captured atomic.Bool
			var unlockedWriter bool
			var digest HeadDigest
			var publishErr error
			published := make(chan struct{})
			h.options.FS = errorfs.Wrap(h.options.FS, errorfs.InjectorFunc(func(op errorfs.Op) error {
				if op.Kind == errorfs.OpRemove && op.Path == idFile && h.publicationMu.TryRLock() {
					h.publicationMu.RUnlock()
					unlockedWriter = true
				}
				if op.Kind != errorfs.OpOpen || op.Path != idFile || !captured.CompareAndSwap(false, true) {
					return nil
				}
				// The real capture has taken its Pebble snapshot or finished its
				// checkpoint. Pause before it can open the live ID file.
				canPublish := make(chan bool)
				go func() {
					unlocked := h.publicationMu.TryLock()
					if unlocked {
						h.publicationMu.Unlock()
					}
					canPublish <- unlocked
					// Use the head, not the route owner: the latter serializes
					// retainCheckpoint using its separate catalog lock.
					digest, publishErr = h.PublishDelta(ctx, delta)
					close(published)
				}()
				// With the read lock missing, force the new ID to exist before
				// the old capture reads it. With the lock, let capture finish.
				if <-canPublish {
					<-published
				}
				return nil
			}))

			var pin *Snapshot
			var retainErr error
			if capture == "snapshot" {
				pin = h.OpenSnapshotWithPublicationID()
				t.Cleanup(func() { require.NoError(t, pin.Close()) })
			} else {
				retainErr = o.retainCheckpoint(ctx, h, ownerThirdLease)
			}
			require.True(t, captured.Load(), "capture must reach the cut before opening the sidecar")
			<-published
			require.NoError(t, publishErr)
			require.Equal(t, old.digest, digest, "the real delta must keep the witness digest")
			fresh := readPublicationBinding(vfs.Default, h.directory)
			require.Equal(t, old.digest, fresh.digest)
			require.NotZero(t, fresh.id)
			require.NotEqual(t, old.id, fresh.id)
			require.False(t, unlockedWriter, "the writer must exclude capture before touching the old ID")
			if capture == "checkpoint" {
				require.NoError(t, retainErr)
				row := ownerTestRow(t, o)
				require.Equal(t, old.digest, row.Retained.Publication.WitnessDigest)
				retained, err := OpenHead(row.Retained.Locator.Directory, h.incarnation, h.profile)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, retained.Close()) })
				pin = retained.OpenSnapshotWithPublicationID()
				t.Cleanup(func() { require.NoError(t, pin.Close()) })
			}
			w, id, err := pin.PublicationWithID()
			require.NoError(t, err)
			require.Equal(t, witness, w)
			require.Equal(t, old.id, id, "the old capture must not attach the new ID even when the witnesses match")
		})
	}
}

func TestReadPublicationBindingRejectsMalformedSidecar(t *testing.T) {
	const id = "01000000000000000000000000000000"
	digest := "02" + strings.Repeat("00", 31)
	valid := id + "\n" + digest + "\n"
	for _, tc := range []struct {
		name string
		body string
		want publicationBinding
	}{
		{name: "missing"},
		{"valid", valid, publicationBinding{id: PublicationID{1}, digest: HeadDigest{2}}},
		{name: "short", body: id + "\n" + digest[:len(digest)-2] + "\n"},
		{name: "trailing", body: valid + "x"},
		{name: "first-separator", body: id + " " + digest + "\n"},
		{name: "final-separator", body: id + "\n" + digest + " "},
		{name: "id-hex", body: id[:len(id)-1] + "g\n" + digest + "\n"},
		{name: "digest-hex", body: id + "\n" + digest[:len(digest)-1] + "g\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.name != "missing" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, publicationIDFile), []byte(tc.body), 0o600))
			}
			require.Equal(t, tc.want, readPublicationBinding(vfs.Default, dir))
		})
	}
}
