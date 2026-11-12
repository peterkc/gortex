//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestBuildRestartProcessHelper(t *testing.T) {
	root := os.Getenv("PEBBLE_RESTART_ROOT")
	if root == "" {
		return
	}
	mode := os.Getenv("PEBBLE_RESTART_MODE")
	c, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	if mode == "payload" {
		_, h, err := c.primary.BeginPayloadGenerationStore(t.Context(), fullPayloadRequest())
		checkContract(t, err)
		h.AddNode(node("R:private", "Private", "R/private.go", "R", "go", graph.KindFunction))
	} else {
		d := nativeDesire(t, c)
		claim, err := c.ClaimDedicatedBaseBuild(t.Context(), storage.ClaimDedicatedBaseBuildRequest{Desire: d, AttemptToken: "old", CreatedAt: 20})
		checkContract(t, err)
		c.generations[claim.GenerationID].attempt.payload.AddNode(node("R:private", "Private", "R/private.go", "R", "go", graph.KindFunction))
		if mode == "dedicated-ready" {
			checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), claim.GenerationID, 25))
		}
		if mode == "dedicated-sealed" {
			b := c.generations[claim.GenerationID].attempt
			_, err := c.Seal(t.Context(), &baseBuild{Version: b.record.Request.Inputs.Version, Operation: b.record.Request.Operation, Store: b.payload, attempt: b})
			checkContract(t, err)
		}
	}
	if os.Getenv("PEBBLE_RESTART_CLOSE") == "yes" {
		checkContract(t, c.Close())
	}
	// Deliberately bypass test cleanup to model process exit during a private build.
	os.Exit(0)
}

func TestPriorBuildRestartAllocatesWithoutWriterTransfer(t *testing.T) {
	for _, mode := range []string{"payload", "dedicated", "dedicated-sealed", "dedicated-ready"} {
		for _, closeOwner := range []string{"yes", "no"} {
			t.Run(mode+"/close-"+closeOwner, func(t *testing.T) {
				root := filepath.Join(t.TempDir(), "store")
				executable, err := os.Executable()
				checkContract(t, err)
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				command := exec.CommandContext(ctx, executable, "-test.run=^TestBuildRestartProcessHelper$")
				command.Env = append(os.Environ(), "PEBBLE_RESTART_ROOT="+root, "PEBBLE_RESTART_MODE="+mode, "PEBBLE_RESTART_CLOSE="+closeOwner)
				if output, err := command.CombinedOutput(); err != nil {
					t.Fatalf("child: %v %s", err, output)
				}
				c, err := openCatalog(root, catalogOptions{})
				checkContract(t, err)
				defer func() { checkContract(t, c.Close()) }()
				old := c.generations[1].record
				if mode == "payload" {
					id, handle, adopted, err := c.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), fullPayloadRequest())
					checkContract(t, err)
					if id <= 1 || handle == nil || adopted {
						t.Fatal(id, adopted)
					}
					handle.AddNode(node("R:new", "New", "R/new.go", "R", "go", graph.KindFunction))
					checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 30))
				} else {
					p, found, err := c.DedicatedBasePublication(t.Context(), "graph-R")
					checkContract(t, err)
					if !found {
						t.Fatal("missing publication")
					}
					claim, err := c.ClaimDedicatedBaseBuild(t.Context(), storage.ClaimDedicatedBaseBuildRequest{Desire: p.Desire, AttemptToken: "new"})
					checkContract(t, err)
					if mode == "dedicated-ready" {
						if claim.GenerationID != 1 || claim.Status != "ready" {
							t.Fatal(claim)
						}
					} else {
						if claim.GenerationID <= 1 || claim.Status != "allocated" {
							t.Fatal(claim)
						}
						nativePublishClaim(t, c, claim)
					}
					nativeAdoptClaim(t, c, claim)
					g, found, err := c.GetViewGeneration(t.Context(), 1)
					checkContract(t, err)
					if !found || mode != "dedicated-ready" && g.State != storage.ViewGenerationFailed || mode == "dedicated-ready" && g.State != storage.ViewGenerationReady {
						t.Fatal(g)
					}
				}
				if mode == "dedicated-sealed" || mode == "dedicated-ready" {
					if c.primary.AtGenerationStore(1).GetNode("R:private") == nil {
						t.Fatal("sealed orphan lost")
					}
				} else {
					if c.primary.AtGenerationStore(1) != nil {
						t.Fatal("private writer transferred")
					}
					var marker buildFailure
					_, err := readJSON(filepath.Join(root, "builds", digest([]byte(old.Request.Operation)), "failure.json"), &marker)
					checkContract(t, err)
					if marker != (buildFailure{Format: catalogFormat, Operation: old.Request.Operation, InputDigest: old.InputDigest}) {
						t.Fatal(marker)
					}
				}
			})
		}
	}
}

func TestDedicatedCompletedOperationRefusesWithoutWriter(t *testing.T) {
	for _, pruned := range []bool{false, true} {
		t.Run(map[bool]string{false: "retained", true: "pruned"}[pruned], func(t *testing.T) {
			c := newCatalog(t)
			d := nativeDesire(t, c)
			claim := nativeDedicatedClaim(t, c, d, "same", 0)
			nativePublishClaim(t, c, claim)
			// Simulate the later cleanup boundary: no candidate may be reused, but
			// the deterministic operation can still have a completion witness.
			checkContract(t, nativeCatalogPut(&c.manifest, nativeCatalogKey("publication", d.Authority.GraphID), nativeIdlePublication(d)))
			ref := c.manifest.SealedGenerations[claim.GenerationID]
			c.manifest.CleanupFences[ref.Version.key()] = "retiring"
			if pruned {
				delete(c.manifest.Operations, c.generations[claim.GenerationID].record.Request.Operation)
			}
			before := catalogState(t, c)
			got, err := c.ClaimDedicatedBaseBuild(t.Context(), storage.ClaimDedicatedBaseBuildRequest{Desire: d, AttemptToken: "same", LayerID: claim.LayerID, LowerViewFingerprint: claim.LowerViewFingerprint, ProvenanceCommitOID: "commit-a", CreatedAt: 20})
			if !errors.Is(err, storage.ErrCatalogStaleGuard) || got.GenerationID != 0 || catalogState(t, c) != before {
				t.Fatal(got, err)
			}
		})
	}
}

func TestAttachmentProofBodiesStayBoundedAcrossPublications(t *testing.T) {
	c := newCatalog(t)
	var targets []storage.ContractAttachmentPublishTarget
	for i, name := range []string{"one", "two", "three", "four"} {
		s, state, work := contractCore(t, c, "R", name, name)
		target := contractTarget(t, c, s, state, []graph.ContractWork{work}, "proof-"+name)
		_, err := c.primary.PublishContractAttachmentsWithInputsContext(t.Context(), []storage.ContractAttachmentPublishTarget{target}, int64(i+1))
		checkContract(t, err)
		targets = append(targets, target)
		if len(c.attachmentProofs) != 0 {
			t.Fatal("write retained proof bodies")
		}
	}
	if len(c.verifiedProofs) != 4 {
		t.Fatal("verification headers lost")
	}
	for _, target := range targets {
		_, _, err := c.primary.ContractAttachmentProofContext(t.Context(), contractStateKey(target.Expected))
		checkContract(t, err)
		if len(c.attachmentProofs) > 1 || len(c.proofFlights) != 0 {
			t.Fatal("unbounded retained proof bodies")
		}
	}
	for _, header := range c.verifiedProofs {
		if header.Work != nil || header.Witnesses != nil || header.Attachment.CompletedTokens != nil {
			t.Fatal("verified header retained body")
		}
	}
	// All exact duplicates remain usable when their shared cache is evicted by
	// another member of the same cohort's preload.
	results, err := c.primary.PublishContractAttachmentsWithInputsContext(t.Context(), targets, 99)
	checkContract(t, err)
	if len(results) != len(targets) {
		t.Fatal(results)
	}
	for i, result := range results {
		if result.PayloadGeneration != targets[i].Attachment.PayloadGeneration {
			t.Fatal(results)
		}
	}
}

func TestAttachmentHeaderAndSummaryRefusals(t *testing.T) {
	c := newCatalog(t)
	target := publishProofFixture(t, c)
	header := c.manifest.Attachments[contractAttachmentKey(contractStateKey(target.Expected))]
	for _, mode := range []string{"input_empty", "source_nil", "generations_nil", "keys_unsorted", "keys_duplicate", "source_unsorted", "generations_duplicate"} {
		t.Run(mode, func(t *testing.T) {
			bad := header
			switch mode {
			case "input_empty":
				bad.InputKeys = nil
			case "source_nil":
				bad.SourceKeys = nil
			case "generations_nil":
				bad.SourceGenerations = nil
			case "keys_unsorted":
				bad.InputKeys = []string{"z", "a"}
			case "keys_duplicate":
				bad.InputKeys = []string{"a", "a"}
			case "source_unsorted":
				bad.SourceKeys = []string{"z", "a"}
			case "generations_duplicate":
				bad.SourceGenerations = []int64{1, 1}
			}
			if validateAttachmentHeader(bad) == nil {
				t.Fatal("accepted", mode)
			}
		})
	}
	// A valid-shaped compact summary cannot misdescribe the authenticated body.
	record, err := c.loadAttachmentProof(header)
	checkContract(t, err)
	original := record
	record.InputKeys = []string{"valid-but-wrong"}
	if validateAttachmentProof(record) == nil {
		t.Fatal("summary mismatch accepted")
	}
	// A verified immutable header survives eviction without another digest pass.
	path := filepath.Join(c.root, "catalog", header.ProofDigest+".proof")
	raw, err := os.ReadFile(path)
	checkContract(t, err)
	checkContract(t, os.WriteFile(path, append(raw, ' '), 0600))
	c.attachmentProofs = nil
	got, err := c.loadAttachmentProof(header)
	checkContract(t, err)
	if !reflect.DeepEqual(got, original) {
		t.Fatal("verified proof changed")
	}
}
