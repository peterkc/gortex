package persistence

import (
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/stretchr/testify/require"
)

func authoredCommitFixture(t *testing.T, fs vfs.FS, mustExist bool) *AuthoredStore {
	t.Helper()
	lock, err := pebble.LockDirectory("authored", fs)
	require.NoError(t, err)
	db, err := pebble.Open("authored", &pebble.Options{FS: fs, Lock: lock, DisableWAL: false, ErrorIfNotExists: mustExist})
	require.NoError(t, err)
	store := &AuthoredStore{dir: "authored", root: true, engine: &authoredEngine{db: db, lock: lock, published: db.NewSnapshot()}}
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

func TestAuthoredPebbleCommitNativeCrashAndAdmission(t *testing.T) {
	mem := vfs.NewCrashableMem()
	fs := &authoredSyncFS{FS: mem, before: make(chan struct{}), allowSync: make(chan struct{}), after: make(chan struct{}), allowReturn: make(chan struct{})}
	require.NoError(t, fs.MkdirAll("authored", 0o700))
	parent, err := fs.OpenDir(".")
	require.NoError(t, err)
	require.NoError(t, parent.Sync())
	require.NoError(t, parent.Close())
	store := authoredCommitFixture(t, fs, false)
	old := []AuthoredRecord{
		authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n", Body: "old"}),
		authoredTestRecord(t, AuthoredCLIEvents, "", "1", 1, CLIEvent{Verb: "old"}),
	}
	require.NoError(t, store.Write(old))
	next := []AuthoredRecord{
		authoredTestRecord(t, AuthoredNotes, "repo", "n", 2, NoteEntry{ID: "n", Body: "new"}),
		authoredTestRecord(t, AuthoredCLIEvents, "", "1", 2, CLIEvent{Verb: "new"}),
		authoredTestRecord(t, AuthoredCLIEvents, "", "2", 1, CLIEvent{Verb: "new-next"}),
	}
	// Original composite order is kind, RepoKey, ID: CLI events before notes.
	wantOld := []AuthoredRecord{old[1], old[0]}
	wantNew := []AuthoredRecord{next[1], next[2], next[0]}
	verify := func(reader *AuthoredStore, revision, highWater uint64, want []AuthoredRecord) {
		t.Helper()
		gotRevision, rows, err := reader.Snapshot()
		require.NoError(t, err)
		require.Equal(t, want, rows, "complete linked family vector")
		require.Equal(t, revision, gotRevision, "linked batch revision")
		gotHigh, err := authoredCounter(reader.engine.published, reader.metaKey("max/"+string(AuthoredCLIEvents)))
		require.NoError(t, err)
		require.Equal(t, highWater, gotHigh, "linked sequence high-water")
	}
	clone := func() *AuthoredStore { return authoredCommitFixture(t, mem.CrashClone(vfs.CrashCloneCfg{}), true) }
	verify(clone(), 1, 1, wantOld)
	fs.enabled.Store(true)
	done := make(chan error, 1)
	joined := false
	release := func(channel chan struct{}) {
		select {
		case <-channel:
		default:
			close(channel)
		}
	}
	t.Cleanup(func() {
		release(fs.allowSync)
		release(fs.allowReturn)
		if !joined {
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Error("native writer did not join after barrier release")
			}
		}
	})
	go func() { done <- store.Write(next) }()
	wait := func(channel <-chan struct{}, label string) {
		t.Helper()
		select {
		case <-channel:
		case err := <-done:
			joined = true
			t.Fatalf("native commit acknowledged before %s: %v", label, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("native commit did not reach %s", label)
		}
	}
	wait(fs.before, "WAL Sync")
	verify(clone(), 1, 1, wantOld)
	verify(store, 1, 1, wantOld)
	release(fs.allowSync)
	wait(fs.after, "WAL Sync effect")
	verify(clone(), 2, 2, wantNew)
	verify(store, 1, 1, wantOld)
	release(fs.allowReturn)
	select {
	case err := <-done:
		joined = true
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("native commit did not acknowledge after Sync return")
	}
	verify(store, 2, 2, wantNew)
}
