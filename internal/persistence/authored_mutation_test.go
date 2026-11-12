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

func TestAuthoredMutationBuildRunsOnceUnderWriterLock(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	external := flock.New(filepath.Join(store.dir, "LOCK"))
	defer external.Close()
	calls := 0
	failure := errors.New("build refused")
	err := store.mutateAuthored([]authoredRead{{AuthoredNotes, "repo", []string{"n"}}}, func([]AuthoredRecord) ([]AuthoredRecord, error) {
		calls++
		locked, err := external.TryLock()
		require.NoError(t, err)
		if locked {
			_ = external.Unlock()
		}
		require.False(t, locked, "the build must own the cross-process writer lock")
		return nil, failure
	})
	require.ErrorIs(t, err, failure)
	require.Equal(t, 1, calls)
	_, err = os.Stat(filepath.Join(store.dir, "CURRENT"))
	require.ErrorIs(t, err, os.ErrNotExist)
	closed, err := OpenAuthoredStore(filepath.Join(t.TempDir(), "authored"))
	require.NoError(t, err)
	require.NoError(t, closed.Close())
	require.ErrorIs(t, closed.mutateAuthored([]authoredRead{{AuthoredNotes, "repo", []string{"n"}}}, func([]AuthoredRecord) ([]AuthoredRecord, error) {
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
		require.NoError(t, enc.Encode("ready"))
		var goAhead string
		require.NoError(t, dec.Decode(&goAhead))
		require.NoError(t, s.mutateAuthored([]authoredRead{{AuthoredToolSurfaceMeta, "repo", []string{""}}}, func(records []AuthoredRecord) ([]AuthoredRecord, error) {
			prior := authoredPrior(records, AuthoredToolSurfaceMeta, "repo", "")
			var epoch AuthoredSessionEpoch
			if prior.Revision > 0 && !prior.Tombstone {
				if err := json.Unmarshal(prior.Data, &epoch); err != nil {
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

func TestAuthoredMutationLockHolderProcess(t *testing.T) {
	dir := os.Getenv("GORTEX_AUTHORED_LOCK_HOLDER")
	if dir == "" {
		return
	}
	external := flock.New(filepath.Join(dir, "LOCK"))
	defer external.Close()
	require.NoError(t, external.Lock())
	require.NoError(t, json.NewEncoder(os.Stdout).Encode("locked"))
	var release string
	require.NoError(t, json.NewDecoder(os.Stdin).Decode(&release))
	require.NoError(t, external.Unlock())
}

func TestAuthoredMutationNoChangeWaitsForWriterOrReturnsBusy(t *testing.T) {
	for _, release := range []bool{true, false} {
		t.Run(map[bool]string{true: "release", false: "busy"}[release], func(t *testing.T) {
			s := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
			row := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})
			require.NoError(t, s.Write([]AuthoredRecord{row}))
			before, err := os.ReadFile(filepath.Join(s.dir, "CURRENT"))
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			t.Cleanup(cancel)
			exe, err := os.Executable()
			require.NoError(t, err)
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAuthoredMutationLockHolderProcess$")
			cmd.Env = append(os.Environ(), "GORTEX_AUTHORED_LOCK_HOLDER="+s.dir)
			input, err := cmd.StdinPipe()
			require.NoError(t, err)
			output, err := cmd.StdoutPipe()
			require.NoError(t, err)
			cmd.Stderr = os.Stderr
			require.NoError(t, cmd.Start())
			t.Cleanup(func() { _ = input.Close(); require.NoError(t, cmd.Wait()) })
			var ready string
			require.NoError(t, json.NewDecoder(output).Decode(&ready))
			require.Equal(t, "locked", ready)
			calls := 0
			done := make(chan error, 1)
			started := time.Now()
			go func() {
				done <- s.mutateAuthored([]authoredRead{{AuthoredNotes, "repo", []string{"n"}}}, func([]AuthoredRecord) ([]AuthoredRecord, error) { calls++; return nil, nil })
			}()
			if release {
				select {
				case err := <-done:
					t.Fatalf("mutation returned before the writer released LOCK: %v", err)
				case <-time.After(100 * time.Millisecond):
				}
				require.NoError(t, json.NewEncoder(input).Encode("release"))
			}
			select {
			case err := <-done:
				if release {
					require.NoError(t, err)
					require.Equal(t, 1, calls)
				} else {
					require.ErrorIs(t, err, ErrAuthoredBusy)
					require.GreaterOrEqual(t, time.Since(started), 5*time.Second, "match SQLite busy_timeout(5000)")
					require.Zero(t, calls)
					require.NoError(t, json.NewEncoder(input).Encode("release"))
				}
			case <-time.After(7 * time.Second):
				t.Fatal("mutation exceeded its busy bound")
			}
			after, err := os.ReadFile(filepath.Join(s.dir, "CURRENT"))
			require.NoError(t, err)
			require.Equal(t, before, after, "no-change or rejected build must not publish")
			revision, records, err := s.Snapshot()
			require.NoError(t, err)
			require.Equal(t, uint64(1), revision)
			require.Equal(t, []AuthoredRecord{row}, records)
		})
	}
}
