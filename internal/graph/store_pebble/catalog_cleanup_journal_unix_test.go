//go:build darwin || linux

package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"sync"
	"testing"

	"github.com/zzet/gortex/internal/storage"
)

type cleanupJournalTestCatalog interface {
	UpsertCleanupEntry(context.Context, storage.CleanupEntry) error
	GetCleanupEntry(context.Context, string) (storage.CleanupEntry, bool, error)
	ListCleanupEntries(context.Context) ([]storage.CleanupEntry, error)
	DeleteCleanupEntry(context.Context, string) error
	CreateCleanupAttempt(context.Context, storage.CleanupEntry, string) error
	AdvanceCleanupAttempt(context.Context, storage.CleanupEntry, string) error
	UpgradeCleanupAttempt(context.Context, storage.CleanupEntry, string) (storage.CleanupEntry, error)
	GetCleanupAttempt(context.Context, string, string) (storage.CleanupEntry, error)
	DeleteCleanupAttempt(context.Context, string, string) error
	DeleteCompletedCleanupForRecovery(context.Context, string, string, string) error
}

func journalFixture(token string) storage.CleanupEntry {
	return storage.CleanupEntry{CleanupID: "forget/字:owner:incarnation", OpaqueTargetIDs: `{"kind":"forget_checkout","checkout_id":"owner","incarnation":"incarnation","cleanup_attempt_id":"` + token + `","future":{"nested":[1,2]}}`, Reason: "forget_checkout", Phase: storage.CleanupPhasePending, GraceDeadline: 7, PrimaryEpoch: 8, LastProgress: 9, LastError: "retry"}
}

func TestCleanupJournalAndAttemptGuards(t *testing.T) {
	for _, backend := range []string{"sqlite", "pebble"} {
		t.Run(backend, func(t *testing.T) {
			c := intentCatalogFor(t, backend).(cleanupJournalTestCatalog)
			ctx := t.Context()
			old := journalFixture("old")
			checkContract(t, c.CreateCleanupAttempt(ctx, old, "old"))
			got, err := c.GetCleanupAttempt(ctx, old.CleanupID, "old")
			checkContract(t, err)
			if got != old {
				t.Fatal("journal fields changed", got)
			}
			old.Phase, old.LastProgress = storage.CleanupPhaseFailed, 11
			checkContract(t, c.AdvanceCleanupAttempt(ctx, old, "old"))
			got, err = c.GetCleanupAttempt(ctx, old.CleanupID, "old")
			checkContract(t, err)
			if got != old {
				t.Fatal("advance lost exact fields", got)
			}
			forged := journalFixture("forged")
			if err := c.AdvanceCleanupAttempt(ctx, forged, "old"); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal(err)
			}
			checkContract(t, c.DeleteCleanupAttempt(ctx, old.CleanupID, "old"))
			for _, run := range []func() error{
				func() error { return c.AdvanceCleanupAttempt(ctx, old, "old") },
				func() error { return c.DeleteCleanupAttempt(ctx, old.CleanupID, "old") },
				func() error { _, err := c.GetCleanupAttempt(ctx, old.CleanupID, "old"); return err },
			} {
				if err := run(); !errors.Is(err, storage.ErrCatalogStaleGuard) {
					t.Fatal("completed attempt resurrected", err)
				}
			}
			next := journalFixture("next")
			next.LastProgress = 20
			checkContract(t, c.CreateCleanupAttempt(ctx, next, "next"))
			for _, run := range []func() error{
				func() error { return c.CreateCleanupAttempt(ctx, old, "old") },
				func() error { return c.AdvanceCleanupAttempt(ctx, old, "old") },
				func() error { return c.DeleteCleanupAttempt(ctx, old.CleanupID, "old") },
				func() error { _, err := c.GetCleanupAttempt(ctx, old.CleanupID, "old"); return err },
			} {
				if err := run(); !errors.Is(err, storage.ErrCatalogStaleGuard) {
					t.Fatal("old attempt accepted", err)
				}
			}
			got, err = c.GetCleanupAttempt(ctx, next.CleanupID, "next")
			checkContract(t, err)
			if got != next {
				t.Fatal("successor changed", got)
			}
			other := next
			other.CleanupID = "a"
			other.OpaqueTargetIDs = "opaque is not necessarily JSON"
			checkContract(t, c.UpsertCleanupEntry(ctx, other))
			rows, err := c.ListCleanupEntries(ctx)
			checkContract(t, err)
			if !reflect.DeepEqual(rows, []storage.CleanupEntry{other, next}) {
				t.Fatal(rows)
			}
			rows[0].LastError = "caller edit"
			got, found, err := c.GetCleanupEntry(ctx, other.CleanupID)
			checkContract(t, err)
			if !found || got != other {
				t.Fatal(got, found)
			}
			checkContract(t, c.DeleteCleanupEntry(ctx, other.CleanupID))
			if err := c.DeleteCleanupEntry(ctx, other.CleanupID); !errors.Is(err, storage.ErrCatalogNotFound) {
				t.Fatal(err)
			}
			got, found, err = c.GetCleanupEntry(ctx, "missing")
			checkContract(t, err)
			if found || got != (storage.CleanupEntry{}) {
				t.Fatal(got, found)
			}
		})
	}
}

func TestCleanupLegacyUpgradeExactAndConcurrent(t *testing.T) {
	for _, backend := range []string{"sqlite", "pebble"} {
		t.Run(backend, func(t *testing.T) {
			c := intentCatalogFor(t, backend).(cleanupJournalTestCatalog)
			ctx := t.Context()
			legacy := journalFixture("")
			legacy.OpaqueTargetIDs = `{"kind":"forget_checkout","future":{"nested":[1,2]}}`
			if _, err := c.UpgradeCleanupAttempt(ctx, legacy, "x"); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal(err)
			}
			checkContract(t, c.UpsertCleanupEntry(ctx, legacy))
			stale := legacy
			stale.LastProgress++
			if _, err := c.UpgradeCleanupAttempt(ctx, stale, "x"); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal("moved snapshot accepted", err)
			}
			stale = legacy
			stale.OpaqueTargetIDs += " "
			if _, err := c.UpgradeCleanupAttempt(ctx, stale, "x"); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal("opaque bytes changed", err)
			}
			start := make(chan struct{})
			results := make(chan error, 2)
			var wg sync.WaitGroup
			for _, token := range []string{"one", "two"} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_, err := c.UpgradeCleanupAttempt(ctx, legacy, token)
					results <- err
				}()
			}
			close(start)
			wg.Wait()
			close(results)
			wins, stales := 0, 0
			for err := range results {
				if err == nil {
					wins++
				} else if errors.Is(err, storage.ErrCatalogStaleGuard) {
					stales++
				} else {
					t.Fatal(err)
				}
			}
			if wins != 1 || stales != 1 {
				t.Fatal(wins, stales)
			}
			got, found, err := c.GetCleanupEntry(ctx, legacy.CleanupID)
			checkContract(t, err)
			if !found {
				t.Fatal("legacy missing")
			}
			var body map[string]json.RawMessage
			checkContract(t, json.Unmarshal([]byte(got.OpaqueTargetIDs), &body))
			if string(body["future"]) != `{"nested":[1,2]}` {
				t.Fatal("unknown member lost", got)
			}
			got.OpaqueTargetIDs = legacy.OpaqueTargetIDs
			if got != legacy {
				t.Fatal("progress lost", got)
			}
			if _, err := c.UpgradeCleanupAttempt(ctx, legacy, "again"); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal(err)
			}
		})
	}
}

func TestCleanupRecoveryDeleteIsConditional(t *testing.T) {
	for _, backend := range []string{"sqlite", "pebble"} {
		t.Run(backend, func(t *testing.T) {
			for _, condition := range []string{"match", "incarnation", "state", "phase", "transition"} {
				t.Run(condition, func(t *testing.T) {
					base := intentCatalogFor(t, backend)
					c := base.(cleanupJournalTestCatalog)
					row := intentFixture(t, base)
					if condition != "state" {
						row.State = storage.CheckoutStateReconciling
						checkContract(t, base.UpdateCheckoutState(t.Context(), storage.UpdateCheckoutStateRequest{CheckoutID: row.CheckoutID, Incarnation: row.Incarnation, State: row.State, DesiredMode: row.DesiredMode, EffectiveMode: row.EffectiveMode, LastSeen: row.LastSeen}))
					}
					if condition == "transition" {
						checkContract(t, base.BeginIntentTransition(t.Context(), transitionRow(row, "recovery-transition")))
					}
					entry := journalFixture("recovery")
					entry.Phase = storage.CleanupPhaseDone
					if condition == "phase" {
						entry.Phase = storage.CleanupPhasePending
					}
					checkContract(t, c.UpsertCleanupEntry(t.Context(), entry))
					incarnation := row.Incarnation
					if condition == "incarnation" {
						incarnation = "old"
					}
					checkContract(t, c.DeleteCompletedCleanupForRecovery(t.Context(), row.CheckoutID, incarnation, entry.CleanupID))
					got, found, err := c.GetCleanupEntry(t.Context(), entry.CleanupID)
					checkContract(t, err)
					if condition == "match" {
						if found {
							t.Fatal("completed recovery marker kept", got)
						}
					} else if !found || got != entry {
						t.Fatal("nonmatching recovery erased marker", got, found)
					}
				})
			}
		})
	}
}

func TestCleanupJournalRefusalsHaveNoFileEffect(t *testing.T) {
	c := newCatalog(t)
	entry := journalFixture("current")
	checkContract(t, c.CreateCleanupAttempt(t.Context(), entry, "current"))
	for _, change := range []func(*storage.CleanupEntry){
		func(e *storage.CleanupEntry) { e.CleanupID = "" },
		func(e *storage.CleanupEntry) { e.OpaqueTargetIDs = "" },
		func(e *storage.CleanupEntry) { e.Reason = "" },
		func(e *storage.CleanupEntry) { e.Phase = "unknown" },
		func(e *storage.CleanupEntry) { e.LastError = string([]byte{0xff}) },
	} {
		bad := entry
		change(&bad)
		before, files := c.pointer, fileNames(t, c.root)
		if err := c.UpsertCleanupEntry(t.Context(), bad); !errors.Is(err, storage.ErrCatalogInvalidValue) {
			t.Fatal(err)
		}
		nativeUnchanged(t, c, before, files)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	before, files := c.pointer, fileNames(t, c.root)
	if err := c.AdvanceCleanupAttempt(canceled, entry, "current"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := c.DeleteCleanupAttempt(t.Context(), entry.CleanupID, "wrong"); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
}

func TestCleanupJournalRecoversInNewOwnerProcess(t *testing.T) {
	for _, point := range []string{"manifest_rename", "pointer_replace"} {
		t.Run(point, func(t *testing.T) {
			c := newCatalog(t)
			checkContract(t, c.CreateCleanupAttempt(t.Context(), journalFixture("current"), "current"))
			root := c.root
			checkContract(t, c.Close())
			recoveryProcess(t, root, "cleanup-journal-interrupt", point)
			recoveryProcess(t, root, "cleanup-journal-verify", point)
		})
	}
}
func cleanupJournalRecoveryProcess(t *testing.T, c *catalog, mode, point string) {
	entry := journalFixture("current")
	if mode == "cleanup-journal-interrupt" {
		c.opts.faultHook = func(name string) error {
			if name == point {
				os.Exit(0)
			}
			return nil
		}
		entry.Phase, entry.LastProgress = storage.CleanupPhaseFailed, 10
		checkContract(t, c.AdvanceCleanupAttempt(t.Context(), entry, "current"))
		t.Fatal("journal point not reached", point)
	}
	if point == "pointer_replace" {
		entry.Phase, entry.LastProgress = storage.CleanupPhaseFailed, 10
	}
	got, err := c.GetCleanupAttempt(t.Context(), entry.CleanupID, "current")
	checkContract(t, err)
	if got != entry {
		t.Fatal("journal identity/progress mixed after restart", got, entry)
	}
	entry.Phase, entry.LastProgress = storage.CleanupPhaseGrace, 17
	checkContract(t, c.AdvanceCleanupAttempt(t.Context(), entry, "current"))
}
