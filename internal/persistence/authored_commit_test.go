package persistence

import (
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/stretchr/testify/require"
)

// The catalog's native sync barrier is the precedent. Pebble still performs
// the actual WAL write and Sync; channels only hold its acknowledgement.
type authoredSyncFS struct {
	vfs.FS
	enabled                               atomic.Bool
	before, allowSync, after, allowReturn chan struct{}
	once                                  sync.Once
}
type authoredSyncFile struct {
	vfs.File
	owner *authoredSyncFS
	wal   bool
}

func (f *authoredSyncFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	file, err := f.FS.Create(name, category)
	if err != nil {
		return nil, err
	}
	return &authoredSyncFile{File: file, owner: f, wal: strings.HasSuffix(name, ".log")}, nil
}
func (f *authoredSyncFile) Sync() error {
	if f.wal && f.owner.enabled.Load() {
		first := false
		f.owner.once.Do(func() { first = true })
		if first {
			close(f.owner.before)
			<-f.owner.allowSync
			err := f.File.Sync()
			close(f.owner.after)
			<-f.owner.allowReturn
			return err
		}
	}
	return f.File.Sync()
}
func (f *authoredSyncFile) SyncData() error            { return f.Sync() }
func (f *authoredSyncFile) SyncTo(int64) (bool, error) { return true, f.Sync() }

func TestAuthoredNativeReadersWaitForAcknowledgedWALSync(t *testing.T) {
	fs := &authoredSyncFS{FS: vfs.NewMem(), before: make(chan struct{}), allowSync: make(chan struct{}), after: make(chan struct{}), allowReturn: make(chan struct{})}
	require.NoError(t, fs.MkdirAll("authored", 0o700))
	lock, err := pebble.LockDirectory("authored", fs)
	require.NoError(t, err)
	db, err := pebble.Open("authored", &pebble.Options{FS: fs, Lock: lock, DisableWAL: false})
	require.NoError(t, err)
	store := &AuthoredStore{dir: filepath.Clean("authored"), root: true, engine: &authoredEngine{db: db, lock: lock, published: db.NewSnapshot()}}
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	old := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n", Body: "old"})
	require.NoError(t, store.Write([]AuthoredRecord{old}))
	next := authoredTestRecord(t, AuthoredNotes, "repo", "n", 2, NoteEntry{ID: "n", Body: "new"})
	fs.enabled.Store(true)
	done := make(chan error, 1)
	var syncRelease, returnRelease sync.Once
	joined := false
	t.Cleanup(func() {
		syncRelease.Do(func() { close(fs.allowSync) })
		returnRelease.Do(func() { close(fs.allowReturn) })
		if !joined {
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Error("writer did not join after native sync release")
			}
		}
	})
	go func() { done <- store.Write([]AuthoredRecord{next}) }()
	select {
	case <-fs.before:
	case <-time.After(5 * time.Second):
		t.Fatal("native WAL sync not reached")
	}
	// The underlying DB has applied the new memtable while Sync is pending.
	raw, err := store.readRecord(db, store.recordKey(next))
	require.NoError(t, err)
	require.Equal(t, next, raw)
	checkOld := func() {
		t.Helper()
		revision, rows, err := store.Snapshot()
		require.NoError(t, err)
		require.Equal(t, uint64(1), revision)
		require.Equal(t, []AuthoredRecord{old}, rows)
	}
	checkOld()
	syncRelease.Do(func() { close(fs.allowSync) })
	select {
	case <-fs.after:
	case <-time.After(5 * time.Second):
		t.Fatal("native WAL sync did not complete")
	}
	checkOld()
	returnRelease.Do(func() { close(fs.allowReturn) })
	select {
	case err := <-done:
		joined = true
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("native sync acknowledgement did not return")
	}
	revision, rows, err := store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(2), revision)
	require.Equal(t, []AuthoredRecord{next}, rows)
}
