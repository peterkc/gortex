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

func TestAuthoredMutationStrictConflictAndPublicIdempotency(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	row := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n", Body: "saved"})
	require.NoError(t, store.Write([]AuthoredRecord{row}))
	require.NoError(t, store.Write([]AuthoredRecord{row}))
	require.ErrorIs(t, store.write([]AuthoredRecord{row}, authoredWriteOptions{}), ErrAuthoredConflict)
	revision, rows, err := store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(1), revision)
	require.Equal(t, []AuthoredRecord{row}, rows)
}

func TestAuthoredMutationRetryLimitAndNonConflictRefusals(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	calls := 0
	err := store.mutateAuthored(func(records []AuthoredRecord) ([]AuthoredRecord, error) {
		calls++
		row, err := authoredUpdate(records, AuthoredNotes, "repo", "n", authoredNoteEntry{ID: "n", Body: "peer"})
		if err != nil {
			return nil, err
		}
		if err := store.Write([]AuthoredRecord{row}); err != nil {
			return nil, err
		}
		row.Data = json.RawMessage(`{"id":"n","body":"requested"}`)
		return []AuthoredRecord{row}, nil
	})
	require.ErrorIs(t, err, ErrAuthoredRetryLimit)
	require.ErrorIs(t, err, ErrAuthoredConflict)
	require.Equal(t, 8, calls)
	_, rows, err := store.Snapshot()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	var note authoredNoteEntry
	require.NoError(t, json.Unmarshal(rows[0].Data, &note))
	require.Equal(t, "peer", note.Body)
	failure := errors.New("build refused")
	calls = 0
	require.ErrorIs(t, store.mutateAuthored(func([]AuthoredRecord) ([]AuthoredRecord, error) { calls++; return nil, failure }), failure)
	require.Equal(t, 1, calls)
	closed, err := OpenAuthoredStore(filepath.Join(t.TempDir(), "authored"))
	require.NoError(t, err)
	require.NoError(t, closed.Close())
	require.ErrorIs(t, closed.mutateAuthored(func([]AuthoredRecord) ([]AuthoredRecord, error) {
		t.Fatal("closed store reached callback")
		return nil, nil
	}), ErrAuthoredClosed)
}

func TestAuthoredMutationCounterProcess(t *testing.T) {
	dir := os.Getenv("GORTEX_AUTHORED_COUNTER")
	if dir == "" {
		return
	}
	enc, dec := json.NewEncoder(os.Stdout), json.NewDecoder(os.Stdin)
	var value int64
	if os.Getenv("GORTEX_AUTHORED_COUNTER_SQLITE") != "" {
		s, err := OpenSidecar(filepath.Join(dir, "sidecar.sqlite"))
		require.NoError(t, err)
		defer s.Close()
		require.NoError(t, enc.Encode("ready"))
		var goAhead string
		require.NoError(t, dec.Decode(&goAhead))
		value, err = s.BumpSessionEpoch("repo")
		require.NoError(t, err)
	} else {
		s, err := OpenAuthoredStore(filepath.Join(dir, "authored"))
		require.NoError(t, err)
		defer s.Close()
		first := true
		require.NoError(t, s.mutateAuthored(func(records []AuthoredRecord) ([]AuthoredRecord, error) {
			prior := authoredPrior(records, AuthoredToolSurfaceMeta, "repo", "")
			var epoch AuthoredSessionEpoch
			if prior.Revision > 0 && !prior.Tombstone {
				if err := json.Unmarshal(prior.Data, &epoch); err != nil {
					return nil, err
				}
			}
			if first {
				first = false
				if err := enc.Encode("ready"); err != nil {
					return nil, err
				}
				var goAhead string
				if err := dec.Decode(&goAhead); err != nil {
					return nil, err
				}
			}
			epoch.SessionEpoch++
			value = epoch.SessionEpoch
			row, err := authoredUpdate(records, AuthoredToolSurfaceMeta, "repo", "", epoch)
			return []AuthoredRecord{row}, err
		}))
	}
	require.NoError(t, enc.Encode(value))
}

func TestAuthoredMutationProcessesPreserveBothCounterIncrements(t *testing.T) {
	for _, sqlite := range []bool{true, false} {
		name := "native"
		if sqlite {
			name = "sqlite"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			t.Cleanup(cancel)
			exe, err := os.Executable()
			require.NoError(t, err)
			var inputs []io.WriteCloser
			var decoders []*json.Decoder
			for range 2 {
				cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAuthoredMutationCounterProcess$")
				cmd.Env = append(os.Environ(), "GORTEX_AUTHORED_COUNTER="+dir)
				if sqlite {
					cmd.Env = append(cmd.Env, "GORTEX_AUTHORED_COUNTER_SQLITE=1")
				}
				input, err := cmd.StdinPipe()
				require.NoError(t, err)
				output, err := cmd.StdoutPipe()
				require.NoError(t, err)
				cmd.Stderr = os.Stderr
				require.NoError(t, cmd.Start())
				inputs, decoders = append(inputs, input), append(decoders, json.NewDecoder(output))
				t.Cleanup(func() { _ = input.Close(); require.NoError(t, cmd.Wait()) })
			}
			for _, dec := range decoders {
				var ready string
				require.NoError(t, dec.Decode(&ready))
				require.Equal(t, "ready", ready)
			}
			for _, input := range inputs {
				require.NoError(t, json.NewEncoder(input).Encode("go"))
			}
			values := map[int64]bool{}
			for _, dec := range decoders {
				var value int64
				require.NoError(t, dec.Decode(&value))
				values[value] = true
			}
			require.Equal(t, map[int64]bool{1: true, 2: true}, values)
		})
	}
}

func TestAuthoredMutationNoChangeDoesNotAcquireWriter(t *testing.T) {
	s := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	row := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})
	require.NoError(t, s.Write([]AuthoredRecord{row}))
	external := flock.New(filepath.Join(s.dir, "LOCK"))
	ok, err := external.TryLock()
	require.NoError(t, err)
	require.True(t, ok)
	t.Cleanup(func() { require.NoError(t, external.Close()) })
	calls := 0
	require.NoError(t, s.mutateAuthored(func([]AuthoredRecord) ([]AuthoredRecord, error) { calls++; return nil, nil }))
	require.Equal(t, 1, calls)
	revision, records, err := s.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(1), revision)
	require.Equal(t, []AuthoredRecord{row}, records)
}
