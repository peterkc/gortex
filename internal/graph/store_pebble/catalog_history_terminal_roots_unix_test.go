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
			lease := b.attempt.baseline.Load()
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
			if lease == nil {
				t.Fatal("build never acquired a baseline")
			}
			if kind == "prior-unsealed" {
				if lease.snapshot == nil {
					t.Fatal("live unsealed request lost its baseline")
				}
			} else if lease.snapshot != nil || b.attempt.baseline.Load() != nil {
				t.Fatal("terminal request retained a native snapshot")
			}
			root := c.root
			checkContract(t, c.Close())
			if lease.snapshot != nil {
				t.Fatal("owner close retained the prior live snapshot")
			}
			next, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, next.Close()) }()
			if len(next.native.live) != 0 {
				t.Fatal("restart reconstructed ended publication authority")
			}
			if kind == "prior-unsealed" {
				var marker buildFailure
				_, err := next.readMetadata("failure", digest([]byte(b.Operation)), &marker)
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("open wrote failure authority for an abandoned build", err)
				}
			}
		})
	}
}
func TestHistoryPriorSealedBaselineCollectedBeforeSuccessfulAdopt(t *testing.T) {
	c := newCatalog(t)
	checkContract(t, c.UpsertCleanupEntry(t.Context(), journalFixture("baseline")))
	b := startBuild(t, c, requestFor(c, "orphan-no-baseline", "v"), "Orphan")
	locator := sealBuild(t, c, b).reference
	lease := b.attempt.baseline.Load()
	for _, token := range []string{"advance-1", "advance-2"} {
		checkContract(t, c.UpsertCleanupEntry(t.Context(), journalFixture(token)))
	}
	if lease == nil || lease.snapshot == nil {
		t.Fatal("live sealed request lost its baseline")
	}
	root := c.root
	checkContract(t, c.Close())
	if lease.snapshot != nil {
		t.Fatal("owner close retained the sealed publication baseline")
	}
	next, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, next.Close()) }()
	if len(next.native.live) != 0 {
		t.Fatal("restart reconstructed old publication authority")
	}
	expected, err := next.captureGuard(map[string]recordGuard{})
	checkContract(t, err)
	defer releaseUnusedGuard(expected)
	checkContract(t, next.Adopt(t.Context(), b.attempt.record.Request, locator, expected))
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
