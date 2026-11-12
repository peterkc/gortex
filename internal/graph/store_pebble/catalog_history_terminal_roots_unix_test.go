//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/storage"
)

func historyGarbage(t *testing.T, c *catalog, label string) string {
	t.Helper()
	raw := []byte(label)
	name := digest(raw) + ".history"
	path := filepath.Join(c.root, "catalog", name)
	checkContract(t, os.WriteFile(path, raw, 0600))
	return path
}
func TestHistoryTerminalRequestsReleaseRootsAcrossRestart(t *testing.T) {
	for _, kind := range []string{"failure", "stopped", "claim", "label", "producer", "prior-unsealed"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			checkContract(t, c.UpsertCleanupEntry(t.Context(), journalFixture("baseline")))
			var b *baseBuild
			if kind == "label" {
				id, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), fullPayloadRequest())
				checkContract(t, err)
				a := c.generations[id].attempt
				b = &baseBuild{Version: a.record.Request.Inputs.Version, Operation: a.record.Request.Operation, Store: a.payload, attempt: a}
			} else {
				req := requestFor(c, "terminal-"+kind, "v")
				if kind == "producer" {
					req.Inputs.RequiredProducers = []string{"required"}
				}
				b = startBuild(t, c, req, "Candidate")
			}
			baseline := b.attempt.record.Request.Expected.Manifest
			switch kind {
			case "failure":
				checkContract(t, c.recordBuildFailure(b.attempt))
			case "stopped":
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				c.opts.faultHook = func(point string) error {
					if point == "payload_write" {
						cancel()
					}
					return nil
				}
				_, err := c.Seal(ctx, b)
				if !errors.Is(err, context.Canceled) {
					t.Fatal("seal did not stop", err)
				}
			case "claim":
				c.opts.faultHook = func(point string) error {
					if point == "seal_sync" {
						b.attempt.claim.Store(&buildClaim{incarnation: "revoked", token: "revoked"})
					}
					return nil
				}
				if candidate, err := c.Seal(t.Context(), b); err == nil || candidate != nil {
					t.Fatal("claim refusal absent", err)
				}
			case "label":
				c.opts.faultHook = func(point string) error {
					if point == "seal_sync" {
						c.opts.faultHook = nil
						return c.SetViewGenerationState(t.Context(), b.attempt.record.Generation, storage.ViewGenerationFailed, storage.ViewGenerationBuilding)
					}
					return nil
				}
				if candidate, err := c.Seal(t.Context(), b); !errors.Is(err, storage.ErrPayloadGenerationSealed) || candidate != nil {
					t.Fatal("label refusal absent", err)
				}
			case "producer":
				checkContract(t, b.Store.(*store).SetProducerState(storage.ProducerCompleteness{Producer: "required", State: storage.ProducerStateComplete}))
				c.opts.faultHook = func(point string) error {
					if point == "payload_write" {
						c.opts.faultHook = nil
						return c.primary.WithdrawProducer(t.Context(), b.attempt.record.Generation, "required", "withdrawn")
					}
					return nil
				}
				if candidate, err := c.Seal(t.Context(), b); !errors.Is(err, storage.ErrPayloadGenerationIncomplete) || candidate != nil {
					t.Fatal("producer refusal absent", err)
				}
			}
			c.opts.faultHook = nil
			for _, token := range []string{"advance-1", "advance-2"} {
				checkContract(t, c.UpsertCleanupEntry(t.Context(), journalFixture(token)))
			}
			path := filepath.Join(c.root, "catalog", baseline+".json")
			_, err := os.Stat(path)
			if kind == "prior-unsealed" {
				checkContract(t, err)
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatal("terminal request retained baseline", err)
			}
			root := c.root
			checkContract(t, c.Close())
			garbage := historyGarbage(t, c, "garbage-before-reopen")
			next, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, next.Close()) }()
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("terminal-only baseline protected on restart", err)
			}
			if _, err := os.Stat(garbage); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("terminal missing root deferred collection", err)
			}
			garbage = historyGarbage(t, next, "garbage-after-reopen")
			next.mu.Lock()
			next.rememberHistoryFile(filepath.Base(garbage))
			next.mu.Unlock()
			checkContract(t, next.UpsertCleanupEntry(t.Context(), journalFixture("next-owner")))
			if _, err := os.Stat(garbage); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("reopened owner stopped collecting", err)
			}
			if kind == "prior-unsealed" {
				marker := filepath.Join(root, "builds", digest([]byte(b.Operation)), "failure.json")
				if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("GC wrote FF1 failure authority", err)
				}
			}
		})
	}
}
func TestHistoryFailureEvidenceReleasesOnlyExactIdentity(t *testing.T) {
	for _, kind := range []string{"exact", "format", "operation", "digest", "schema"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			checkContract(t, c.UpsertCleanupEntry(t.Context(), journalFixture("baseline")))
			b := startBuild(t, c, requestFor(c, "failure-evidence", "v"), "Candidate")
			record := b.attempt.record
			marker := buildFailure{Format: catalogFormat, Operation: b.Operation, InputDigest: record.InputDigest}
			switch kind {
			case "format":
				marker.Format--
			case "operation":
				marker.Operation = "other"
			case "digest":
				marker.InputDigest = "other"
			}
			path := filepath.Join(c.root, "builds", digest([]byte(b.Operation)), "failure.json")
			if kind == "schema" {
				checkContract(t, os.WriteFile(path, []byte(`{"unknown":true}`), 0600))
			} else {
				checkContract(t, writeSyncedJSON(path, marker))
			}
			for _, token := range []string{"advance-1", "advance-2"} {
				checkContract(t, c.UpsertCleanupEntry(t.Context(), journalFixture(token)))
			}
			baseline := filepath.Join(c.root, "catalog", record.Request.Expected.Manifest+".json")
			root := c.root
			checkContract(t, c.Close())
			next, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, next.Close()) }()
			_, err = os.Stat(baseline)
			if kind == "exact" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("exact failure kept root", err)
				}
			} else {
				checkContract(t, err)
			}
		})
	}
}
func TestHistoryDamagedProtectedRootDefersOnlyCollection(t *testing.T) {
	c := newCatalog(t)
	checkContract(t, c.UpsertCleanupEntry(t.Context(), journalFixture("baseline")))
	baseline := filepath.Join(c.root, "catalog", c.pointer.Active+".json")
	original, err := os.ReadFile(baseline)
	checkContract(t, err)
	checkContract(t, c.UpsertCleanupEntry(t.Context(), journalFixture("next")))
	if filepath.Base(baseline) != c.pointer.Previous+".json" {
		t.Fatal("fixture lost previous protection")
	}
	root := c.root
	checkContract(t, c.Close())
	checkContract(t, os.WriteFile(baseline, append(append([]byte{}, original...), ' '), 0600))
	garbage := historyGarbage(t, c, "protected-garbage")
	next, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, next.Close()) }()
	checkContract(t, next.Recover(t.Context()))
	if _, err := os.Stat(garbage); err != nil || !next.history.collectionWarned {
		t.Fatal("damaged protected root did not defer deletion", err)
	}
	checkContract(t, os.WriteFile(baseline, original, 0600))
	checkContract(t, next.UpsertCleanupEntry(t.Context(), journalFixture("repaired")))
	if _, err := os.Stat(garbage); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("collection did not resume after repair", err)
	}
}
func TestHistoryPriorSealedBaselineCollectedBeforeSuccessfulAdopt(t *testing.T) {
	c := newCatalog(t)
	checkContract(t, c.UpsertCleanupEntry(t.Context(), journalFixture("baseline")))
	b := startBuild(t, c, requestFor(c, "orphan-no-baseline", "v"), "Orphan")
	locator := sealBuild(t, c, b).reference
	baseline := filepath.Join(c.root, "catalog", b.attempt.record.Request.Expected.Manifest+".json")
	for _, token := range []string{"advance-1", "advance-2"} {
		checkContract(t, c.UpsertCleanupEntry(t.Context(), journalFixture(token)))
	}
	if _, err := os.Stat(baseline); err != nil {
		t.Fatal("live sealed request lost baseline", err)
	}
	root := c.root
	checkContract(t, c.Close())
	garbage := historyGarbage(t, c, "prior-sealed-garbage")
	next, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, next.Close()) }()
	if _, err := os.Stat(baseline); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("prior sealed request retained old baseline", err)
	}
	if _, err := os.Stat(garbage); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("prior sealed request blocked collection", err)
	}
	checkContract(t, next.Adopt(t.Context(), b.attempt.record.Request, locator, catalogGuard{Manifest: next.pointer.Active, Records: map[string]recordGuard{}}))
	if next.manifest.SealedGenerations[locator.Generation] != locator {
		t.Fatal("explicit adoption lost locator")
	}
	handle, err := next.primary.AtManagedGenerationStore(locator.Generation)
	checkContract(t, err)
	if got := handle.GetNode("R:a"); got == nil || got.Name != "Orphan" {
		t.Fatal("adoption without old baseline lost payload", got)
	}
	wantKind(t, handle.(*store).AddBatchChecked(nil, nil), staleOwner)
	if len(next.manifest.Routes) != 0 {
		t.Fatal("adoption selected a route")
	}
}
