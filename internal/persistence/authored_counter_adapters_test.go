//go:build darwin || linux

package persistence

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthoredCounterAdapterProcess(t *testing.T) {
	dir := os.Getenv("GORTEX_AUTHORED_ADAPTER_COUNTER")
	if dir == "" {
		return
	}
	var counter interface {
		BumpSessionEpoch(string) (int64, error)
		BumpSuppressionHit(string, string, time.Time) error
		AddSavingsObservation(SavingsEvent) error
		AddCLIEvent(time.Time, string, string) error
		Close() error
	}
	if os.Getenv("GORTEX_AUTHORED_ADAPTER_SQLITE") != "" {
		s, err := OpenSidecar(filepath.Join(dir, "sidecar.sqlite"))
		require.NoError(t, err)
		counter = s
	} else {
		// Native calls are sent to the parent owner after the start barrier.
	}
	if counter != nil {
		defer counter.Close()
	}
	enc, dec := json.NewEncoder(os.Stdout), json.NewDecoder(os.Stdin)
	require.NoError(t, enc.Encode("ready"))
	var start string
	require.NoError(t, dec.Decode(&start))
	if counter == nil {
		require.NoError(t, enc.Encode(os.Getenv("GORTEX_AUTHORED_ADAPTER_FAMILY")))
		var reply string
		require.NoError(t, dec.Decode(&reply))
		require.Equal(t, "done", reply)
		require.NoError(t, enc.Encode(reply))
		return
	}
	switch os.Getenv("GORTEX_AUTHORED_ADAPTER_FAMILY") {
	case "epoch":
		_, err := counter.BumpSessionEpoch("repo")
		require.NoError(t, err)
	case "hit":
		require.NoError(t, counter.BumpSuppressionHit("repo", "key", time.Unix(5, 0)))
	case "savings":
		require.NoError(t, counter.AddSavingsObservation(SavingsEvent{TS: time.Unix(5, 0), Tool: "tool", Saved: 1, Returned: 2}))
	case "all":
		_, err := counter.BumpSessionEpoch("repo")
		if err == nil {
			err = counter.BumpSuppressionHit("repo", "key", time.Unix(5, 0))
		}
		if err == nil {
			err = counter.AddCLIEvent(time.Unix(5, 0), "shared", "query")
		}
		if err == nil {
			err = counter.AddSavingsObservation(SavingsEvent{TS: time.Unix(5, 0), Tool: "tool", Saved: 1, Returned: 2})
		}
		if err != nil {
			require.NoError(t, enc.Encode("write refused: "+err.Error()))
			return
		}
	default:
		t.Fatal("unknown family")
	}
	require.NoError(t, enc.Encode("done"))
}

func TestAuthoredCounterAdaptersProcessesMatchSQLite(t *testing.T) {
	for _, family := range []string{"epoch", "hit", "savings"} {
		for _, sqlite := range []bool{true, false} {
			name := "native"
			if sqlite {
				name = "sqlite"
			}
			t.Run(family+"/"+name, func(t *testing.T) {
				dir := t.TempDir()
				if family == "hit" {
					if sqlite {
						s, err := OpenSidecar(filepath.Join(dir, "sidecar.sqlite"))
						require.NoError(t, err)
						require.NoError(t, s.UpsertSuppression("repo", SuppressionEntry{IdentityKey: "key"}))
						require.NoError(t, s.Close())
					} else {
						s, err := OpenAuthoredStore(filepath.Join(dir, "authored"))
						require.NoError(t, err)
						require.NoError(t, s.UpsertSuppression("repo", SuppressionEntry{IdentityKey: "key"}))
						require.NoError(t, s.Close())
					}
				}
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
					cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAuthoredCounterAdapterProcess$")
					cmd.Env = append(os.Environ(), "GORTEX_AUTHORED_ADAPTER_COUNTER="+dir, "GORTEX_AUTHORED_ADAPTER_FAMILY="+family)
					if sqlite {
						cmd.Env = append(cmd.Env, "GORTEX_AUTHORED_ADAPTER_SQLITE=1")
					}
					input, err := cmd.StdinPipe()
					require.NoError(t, err)
					output, err := cmd.StdoutPipe()
					require.NoError(t, err)
					cmd.Stderr = os.Stderr
					require.NoError(t, cmd.Start())
					t.Cleanup(func() { _ = input.Close(); require.NoError(t, cmd.Wait()) })
					inputs = append(inputs, input)
					decoders = append(decoders, json.NewDecoder(output))
				}
				for _, dec := range decoders {
					var ready string
					require.NoError(t, dec.Decode(&ready))
					require.Equal(t, "ready", ready)
				}
				for _, input := range inputs {
					require.NoError(t, json.NewEncoder(input).Encode("go"))
				}
				for n, dec := range decoders {
					if !sqlite {
						serveAuthoredCounter(t, native, dec, inputs[n], family)
					}
					var done string
					require.NoError(t, dec.Decode(&done))
					require.Equal(t, "done", done)
				}
				if sqlite {
					s, err := OpenSidecar(filepath.Join(dir, "sidecar.sqlite"))
					require.NoError(t, err)
					defer s.Close()
					switch family {
					case "epoch":
						var epoch int64
						require.NoError(t, s.db.QueryRow(`SELECT session_epoch FROM tool_surface_meta WHERE repo_key='repo'`).Scan(&epoch))
						require.Equal(t, int64(2), epoch)
					case "hit":
						row, ok := s.LoadSuppression("repo", "key")
						require.True(t, ok)
						require.Equal(t, int64(2), row.HitCount)
					case "savings":
						rows, _, _, err := s.SavingsTotals()
						require.NoError(t, err)
						require.Equal(t, SavingsTotalsRow{Saved: 2, Returned: 4, Calls: 2}, rows[""])
						events, err := s.SavingsEventsSince(time.Time{})
						require.NoError(t, err)
						require.Len(t, events, 2)
					}
				} else {
					s, err := OpenAuthoredStore(filepath.Join(dir, "authored"))
					require.NoError(t, err)
					defer s.Close()
					switch family {
					case "epoch":
						_, records, err := s.Snapshot()
						require.NoError(t, err)
						var epoch AuthoredSessionEpoch
						require.NoError(t, decodeAuthoredJSON(authoredPrior(records, AuthoredToolSurfaceMeta, "repo", "").Data, &epoch))
						require.Equal(t, int64(2), epoch.SessionEpoch)
					case "hit":
						row, ok := s.LoadSuppression("repo", "key")
						require.True(t, ok)
						require.Equal(t, int64(2), row.HitCount)
					case "savings":
						rows, _, _, err := s.SavingsTotals()
						require.NoError(t, err)
						require.Equal(t, SavingsTotalsRow{Saved: 2, Returned: 4, Calls: 2}, rows[""])
						events, err := s.SavingsEventsSince(time.Time{})
						require.NoError(t, err)
						require.Len(t, events, 2)
					}
				}
			})
		}
	}
}

// Every process opens the same starting state before any writer is released.
// Locked mutation builds then reload that state under LOCK, rather than all
// building against the shared stale revision and exhausting eight retries.
func TestAuthoredCounterAdaptersMoreThanEightWritersPreserveAllUpdates(t *testing.T) {
	for _, sqlite := range []bool{true, false} {
		name := "native"
		if sqlite {
			name = "sqlite"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			var native *AuthoredStore
			var sidecar *SidecarStore
			var err error
			if sqlite {
				sidecar, err = OpenSidecar(filepath.Join(dir, "sidecar.sqlite"))
				require.NoError(t, err)
				defer sidecar.Close()
				require.NoError(t, sidecar.UpsertSuppression("repo", SuppressionEntry{IdentityKey: "key"}))
			} else {
				native = openAuthoredTestStore(t, filepath.Join(dir, "authored"))
				require.NoError(t, native.UpsertSuppression("repo", SuppressionEntry{IdentityKey: "key"}))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			t.Cleanup(cancel)
			exe, err := os.Executable()
			require.NoError(t, err)
			var inputs []io.WriteCloser
			var decoders []*json.Decoder
			for range 9 {
				cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAuthoredCounterAdapterProcess$")
				cmd.Env = append(os.Environ(), "GORTEX_AUTHORED_ADAPTER_COUNTER="+dir, "GORTEX_AUTHORED_ADAPTER_FAMILY=all")
				if sqlite {
					cmd.Env = append(cmd.Env, "GORTEX_AUTHORED_ADAPTER_SQLITE=1")
				}
				input, err := cmd.StdinPipe()
				require.NoError(t, err)
				output, err := cmd.StdoutPipe()
				require.NoError(t, err)
				cmd.Stderr = os.Stderr
				require.NoError(t, cmd.Start())
				t.Cleanup(func() { _ = input.Close(); require.NoError(t, cmd.Wait()) })
				inputs = append(inputs, input)
				decoders = append(decoders, json.NewDecoder(output))
			}
			for _, dec := range decoders {
				var ready string
				require.NoError(t, dec.Decode(&ready))
				require.Equal(t, "ready", ready)
			}
			for _, input := range inputs {
				require.NoError(t, json.NewEncoder(input).Encode("go"))
			}
			for n, dec := range decoders {
				if !sqlite {
					serveAuthoredCounter(t, native, dec, inputs[n], "all")
				}
				var done string
				require.NoError(t, dec.Decode(&done))
				require.Equal(t, "done", done)
			}
			const want = int64(9)
			if sqlite {
				var epoch int64
				require.NoError(t, sidecar.db.QueryRow(`SELECT session_epoch FROM tool_surface_meta WHERE repo_key='repo'`).Scan(&epoch))
				require.Equal(t, want, epoch)
				hit, ok := sidecar.LoadSuppression("repo", "key")
				require.True(t, ok)
				require.Equal(t, want, hit.HitCount)
				totals, _, _, err := sidecar.SavingsTotals()
				require.NoError(t, err)
				require.Equal(t, SavingsTotalsRow{Saved: want, Returned: 2 * want, Calls: want}, totals[""])
				events, err := sidecar.SavingsEventsSince(time.Time{})
				require.NoError(t, err)
				require.Len(t, events, int(want))
				cli, err := sidecar.CLIEventsBySession("shared")
				require.NoError(t, err)
				require.Len(t, cli, int(want))
			} else {
				_, records, err := native.Snapshot()
				require.NoError(t, err)
				var epoch AuthoredSessionEpoch
				require.NoError(t, decodeAuthoredJSON(authoredPrior(records, AuthoredToolSurfaceMeta, "repo", "").Data, &epoch))
				require.Equal(t, want, epoch.SessionEpoch)
				hit, ok := native.LoadSuppression("repo", "key")
				require.True(t, ok)
				require.Equal(t, want, hit.HitCount)
				totals, _, _, err := native.SavingsTotals()
				require.NoError(t, err)
				require.Equal(t, SavingsTotalsRow{Saved: want, Returned: 2 * want, Calls: want}, totals[""])
				events, err := native.SavingsEventsSince(time.Time{})
				require.NoError(t, err)
				require.Len(t, events, int(want))
				cli, err := native.CLIEventsBySession("shared")
				require.NoError(t, err)
				require.Len(t, cli, int(want))
				for _, kind := range []AuthoredKind{AuthoredCLIEvents, AuthoredSavingsEvents} {
					var sequence authoredSequence
					require.NoError(t, decodeAuthoredJSON(authoredPrior(records, AuthoredSequences, "", string(kind)).Data, &sequence))
					require.Equal(t, want, sequence.Value)
				}
			}
		})
	}
}

func serveAuthoredCounter(t *testing.T, s *AuthoredStore, dec *json.Decoder, input io.Writer, family string) {
	t.Helper()
	var request string
	require.NoError(t, dec.Decode(&request))
	require.Equal(t, family, request)
	switch request {
	case "epoch":
		_, err := s.BumpSessionEpoch("repo")
		require.NoError(t, err)
	case "hit":
		require.NoError(t, s.BumpSuppressionHit("repo", "key", time.Unix(5, 0)))
	case "savings":
		require.NoError(t, s.AddSavingsObservation(SavingsEvent{TS: time.Unix(5, 0), Tool: "tool", Saved: 1, Returned: 2}))
	case "all":
		_, err := s.BumpSessionEpoch("repo")
		require.NoError(t, err)
		require.NoError(t, s.BumpSuppressionHit("repo", "key", time.Unix(5, 0)))
		require.NoError(t, s.AddCLIEvent(time.Unix(5, 0), "shared", "query"))
		require.NoError(t, s.AddSavingsObservation(SavingsEvent{TS: time.Unix(5, 0), Tool: "tool", Saved: 1, Returned: 2}))
	default:
		t.Fatal("unknown owner request")
	}
	require.NoError(t, json.NewEncoder(input).Encode("done"))
}
