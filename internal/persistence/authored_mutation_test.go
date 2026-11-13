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
	calls := 0
	failure := errors.New("build refused")
	err := store.mutateAuthored([]authoredRead{{AuthoredNotes, "repo", []string{"n"}}}, func([]AuthoredRecord) ([]AuthoredRecord, error) {
		calls++
		external, err := acquireAuthoredLock(filepath.Join(store.dir, "db"))
		require.Nil(t, external)
		require.ErrorIs(t, err, ErrAuthoredOwnerHeld)
		return nil, failure
	})
	require.ErrorIs(t, err, failure)
	require.Equal(t, 1, calls)
	revision, rows, err := store.Snapshot()
	require.NoError(t, err)
	require.Zero(t, revision)
	require.Empty(t, rows)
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
		require.NoError(t, enc.Encode("ready"))
		var goAhead string
		require.NoError(t, dec.Decode(&goAhead))
		require.NoError(t, enc.Encode("epoch"))
		require.NoError(t, dec.Decode(&value))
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
			var native *AuthoredStore
			if !sqlite {
				native = openAuthoredTestStore(t, filepath.Join(dir, "authored"))
			}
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
			for n, dec := range decoders {
				if !sqlite {
					var request string
					require.NoError(t, dec.Decode(&request))
					require.Equal(t, "epoch", request)
					value, err := native.BumpSessionEpoch("repo")
					require.NoError(t, err)
					require.NoError(t, json.NewEncoder(inputs[n]).Encode(value))
				}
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
	lock, err := acquireAuthoredLock(filepath.Join(dir, "db"))
	require.NoError(t, err)
	defer lock.Close()
	require.NoError(t, json.NewEncoder(os.Stdout).Encode("locked"))
	var release string
	require.NoError(t, json.NewDecoder(os.Stdin).Decode(&release))
}

func TestAuthoredMutationNoChangeWaitsForWriterOrReturnsBusy(t *testing.T) {
	s := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	row := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})
	require.NoError(t, s.Write([]AuthoredRecord{row}))
	require.NoError(t, s.Close())
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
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
	joined := false
	t.Cleanup(func() {
		_ = input.Close()
		if !joined {
			require.NoError(t, cmd.Wait())
		}
	})
	var ready string
	require.NoError(t, json.NewDecoder(output).Decode(&ready))
	require.Equal(t, "locked", ready)
	other, err := OpenAuthoredStore(s.dir)
	require.Nil(t, other)
	require.ErrorIs(t, err, ErrAuthoredOwnerHeld)
	require.NoError(t, json.NewEncoder(input).Encode("release"))
	require.NoError(t, cmd.Wait())
	joined = true
	// Wait was observed once; cleanup only closes the pipe after this point.
	input.Close()
	s = openAuthoredTestStore(t, s.dir)
	calls := 0
	require.NoError(t, s.mutateAuthored([]authoredRead{{AuthoredNotes, "repo", []string{"n"}}}, func([]AuthoredRecord) ([]AuthoredRecord, error) { calls++; return nil, nil }))
	require.Equal(t, 1, calls)
	revision, rows, err := s.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(1), revision)
	require.Equal(t, []AuthoredRecord{row}, rows)
}
