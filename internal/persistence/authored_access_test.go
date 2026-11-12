//go:build darwin || linux

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
)

type authoredPeerRequest struct {
	Updates []AuthoredRecord
}

type authoredPeerReply struct {
	Conflict bool
	Notes    []NoteEntry
}

// The test binary itself represents daemon, CLI and MCP processes. No daemon
// routing or in-process cache can make their open handles see each other's data.
func TestAuthoredStorePeerProcess(t *testing.T) {
	dir := os.Getenv("GORTEX_AUTHORED_PEER")
	if dir == "" {
		return
	}
	sqlite := os.Getenv("GORTEX_AUTHORED_SQLITE") != ""
	var native *AuthoredStore
	var sidecar *SidecarStore
	var err error
	if sqlite {
		sidecar, err = OpenSidecar(filepath.Join(dir, "sidecar.sqlite"))
		require.NoError(t, err)
		defer sidecar.Close()
	} else {
		native, err = OpenAuthoredStore(filepath.Join(dir, "authored"))
		require.NoError(t, err)
		defer native.Close()
	}
	encoder, decoder := json.NewEncoder(os.Stdout), json.NewDecoder(os.Stdin)
	require.NoError(t, encoder.Encode(authoredPeerReply{}))
	for {
		var request authoredPeerRequest
		err := decoder.Decode(&request)
		if err == io.EOF {
			return
		}
		require.NoError(t, err)
		var reply authoredPeerReply
		if sqlite {
			for _, update := range request.Updates {
				var note authoredNoteEntry
				require.NoError(t, json.Unmarshal(update.Data, &note))
				require.NoError(t, sidecar.UpsertNote(update.RepoKey, NoteEntry(note)))
			}
			reply.Notes, err = sidecar.LoadNotesRows("repo")
			require.NoError(t, err)
		} else {
			if len(request.Updates) > 0 {
				err = native.Write(request.Updates)
				reply.Conflict = errors.Is(err, ErrAuthoredConflict)
				if !reply.Conflict {
					require.NoError(t, err)
				}
			}
			_, records, err := native.Snapshot()
			require.NoError(t, err)
			for _, record := range records {
				if record.Kind == AuthoredNotes && !record.Tombstone {
					var note authoredNoteEntry
					require.NoError(t, json.Unmarshal(record.Data, &note))
					reply.Notes = append(reply.Notes, NoteEntry(note))
				}
			}
		}
		require.NoError(t, encoder.Encode(reply))
	}
}

type authoredPeer struct {
	cmd     *exec.Cmd
	input   io.WriteCloser
	encoder *json.Encoder
	decoder *json.Decoder
}

func startAuthoredPeer(t *testing.T, dir string, sqlite bool) *authoredPeer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	exe, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAuthoredStorePeerProcess$")
	cmd.Env = append(os.Environ(), "GORTEX_AUTHORED_PEER="+dir)
	if sqlite {
		cmd.Env = append(cmd.Env, "GORTEX_AUTHORED_SQLITE=1")
	}
	input, err := cmd.StdinPipe()
	require.NoError(t, err)
	output, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { require.NoError(t, input.Close()); require.NoError(t, cmd.Wait()) })
	peer := &authoredPeer{cmd: cmd, input: input, encoder: json.NewEncoder(input), decoder: json.NewDecoder(output)}
	var ready authoredPeerReply
	require.NoError(t, peer.decoder.Decode(&ready))
	return peer
}

func (p *authoredPeer) call(t *testing.T, updates ...AuthoredRecord) authoredPeerReply {
	t.Helper()
	require.NoError(t, p.encoder.Encode(authoredPeerRequest{Updates: updates}))
	var reply authoredPeerReply
	require.NoError(t, p.decoder.Decode(&reply))
	return reply
}

func TestAuthoredStoreProcessesMergeDisjointWritesAndObserveEachOther(t *testing.T) {
	for _, sqlite := range []bool{true, false} {
		name := "native"
		if sqlite {
			name = "sqlite"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			first, second := startAuthoredPeer(t, dir, sqlite), startAuthoredPeer(t, dir, sqlite)
			a := authoredTestRecord(t, AuthoredNotes, "repo", "a", 1, NoteEntry{ID: "a", Body: "daemon"})
			b := authoredTestRecord(t, AuthoredNotes, "repo", "b", 1, NoteEntry{ID: "b", Body: "cli"})
			require.False(t, first.call(t, a).Conflict)
			require.False(t, second.call(t, b).Conflict)
			want := []NoteEntry{{ID: "a", Body: "daemon"}, {ID: "b", Body: "cli"}}
			require.Equal(t, want, first.call(t).Notes)
			require.Equal(t, want, second.call(t).Notes)
			if !sqlite {
				left := authoredTestRecord(t, AuthoredNotes, "repo", "a", 2, NoteEntry{ID: "a", Body: "new"})
				stale := authoredTestRecord(t, AuthoredNotes, "repo", "a", 2, NoteEntry{ID: "a", Body: "stale"})
				require.False(t, first.call(t, left).Conflict)
				require.True(t, second.call(t, stale).Conflict)
				fresh := authoredTestRecord(t, AuthoredNotes, "repo", "c", 1, NoteEntry{ID: "c", Body: "must not commit"})
				mixed := second.call(t, fresh, stale)
				require.True(t, mixed.Conflict)
				want[0].Body = "new"
				require.Equal(t, want, mixed.Notes)
				require.Equal(t, want, first.call(t).Notes)
				// KK5 remains a no-op even after another process advanced CURRENT.
				require.False(t, second.call(t, left, b).Conflict)
			}
		})
	}
}

func TestAuthoredStoreWriterLockFailureAndRelease(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	require.False(t, store.lock.Locked())
	external := flock.New(filepath.Join(store.dir, "LOCK"))
	ok, err := external.TryLock()
	require.NoError(t, err)
	require.True(t, ok)
	t.Cleanup(func() { require.NoError(t, external.Close()) })
	note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})
	require.ErrorIs(t, store.Write([]AuthoredRecord{note}), ErrAuthoredBusy)
	_, err = os.Stat(filepath.Join(store.dir, "CURRENT"))
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, external.Unlock())
	require.NoError(t, store.Write([]AuthoredRecord{note}))
	require.False(t, store.lock.Locked())
	store.lock = flock.New(filepath.Join(store.dir, "missing", "LOCK"))
	err = store.Write(nil)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrAuthoredBusy)
}
