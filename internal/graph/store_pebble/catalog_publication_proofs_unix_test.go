//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestAdapterWitnessPruningPreservesSelectedAndReplay(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	var selected, internal []baseBuildRequest
	for i := 0; i < 5; i++ {
		name := fmt.Sprintf("selected-%d", i)
		req := requestFor(c, name, name)
		selected = append(selected, req)
		b := startBuild(t, c, req, name)
		publishBuild(t, c, b, changesFor(b.Version))
		req = requestFor(c, "physical-"+name, "physical-"+name)
		internal = append(internal, req)
		b = startBuild(t, c, req, name)
		checkContract(t, c.primary.PublishPayloadGeneration(ctx, b.attempt.record.Generation, int64(i+1)))
	}
	if len(c.manifest.Operations) != len(selected)+1 {
		t.Fatalf("witness count grew with internal history: %d", len(c.manifest.Operations))
	}
	for _, req := range selected {
		w, err := c.Operation(ctx, req.Operation)
		checkContract(t, err)
		if w == nil {
			t.Fatal("caller outcome pruned")
		}
	}
	for _, req := range internal[:len(internal)-1] {
		w, err := c.Operation(ctx, req.Operation)
		if !errors.Is(err, storage.ErrCatalogNotFound) {
			t.Fatalf("pruned Operation is not unknown: %v", err)
		}
		if w != nil {
			t.Fatal("obsolete internal witness retained")
		}
		b, err := c.Begin(ctx, req)
		if b != nil || !errors.Is(err, storage.ErrCatalogNotFound) {
			t.Fatalf("pruned Begin returned another outcome: %v %v", b, err)
		}
	}
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	before := catalogState(t, reopened)
	for _, req := range internal[:len(internal)-1] {
		var id int64
		for generation, ref := range reopened.manifest.SealedGenerations {
			if ref.Version == req.Inputs.Version {
				id = generation
			}
		}
		if id == 0 {
			t.Fatal("native replay locator pruned")
		}
		checkContract(t, reopened.primary.PublishPayloadGeneration(ctx, id, 99))
		b, err := reopened.Begin(ctx, req)
		if b != nil || !errors.Is(err, storage.ErrCatalogNotFound) {
			t.Fatalf("restart reused pruned ID: %v %v", b, err)
		}
	}
	if catalogState(t, reopened) != before {
		t.Fatal("native replay changed completed outcome")
	}
}

func TestPrunedAttachmentWitnessReplayAndClosedGuard(t *testing.T) {
	for _, kind := range []string{"native pruning", "remove caller", "edit caller", "untyped pruning", "extra epoch", "forged digest"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			s, state, work := contractCore(t, c, "R", "actor", "one")
			// An internal physical witness may already be in the base's baseline.
			physical := startBuild(t, c, requestFor(c, "baseline-physical", "baseline-physical"), "Physical")
			checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), physical.attempt.record.Generation, 1))
			beforeManifest := cloneManifest(c.manifest)
			first := contractTarget(t, c, s, state, []graph.ContractWork{work}, "attachment-one")
			_, base := baseReplacementForAttachment(t, c, state)
			result, err := c.primary.PublishContractAttachmentsWithInputsContext(t.Context(), []storage.ContractAttachmentPublishTarget{first}, 2)
			checkContract(t, err)
			firstOperation := c.pointer.Witness.Operation
			checkContract(t, c.UpsertRepositoryFamily(t.Context(), storage.RepositoryFamily{FamilyID: "prune", CommonDirIdentity: "/prune", State: "present"}))
			w, err := c.Operation(t.Context(), firstOperation)
			if !errors.Is(err, storage.ErrCatalogNotFound) {
				t.Fatalf("pruned attachment Operation is not unknown: %v", err)
			}
			if w != nil {
				t.Fatal("attachment witness not pruned by native transition")
			}
			again, err := c.primary.PublishContractAttachmentsWithInputsContext(t.Context(), []storage.ContractAttachmentPublishTarget{first}, 88)
			checkContract(t, err)
			if !reflect.DeepEqual(result, again) {
				t.Fatal("attachment replay lost recorded result")
			}
			// Compare the attachment-only snapshot, before the unrelated catalog row.
			var attachmentManifest catalogManifest
			_, err = c.readCatalogManifest(filepath.Join(c.root, "catalog", c.pointer.Previous+".json"), &attachmentManifest)
			checkContract(t, err)
			switch kind {
			case "remove caller":
				delete(attachmentManifest.Operations, "core-R-one")
			case "edit caller":
				row := attachmentManifest.Operations["core-R-one"]
				row.PublishedAt++
				attachmentManifest.Operations["core-R-one"] = row
			case "untyped pruning":
				row := beforeManifest.Operations[physical.Operation]
				row.AdapterPublication = false
				beforeManifest.Operations[physical.Operation] = row
			case "forged digest":
				for key, row := range attachmentManifest.Operations {
					if row.AdapterPublication && key == firstOperation {
						delete(attachmentManifest.Operations, key)
						row.InputDigest = digest([]byte("forged"))
						row.PublicationDigest = row.InputDigest
						row.Operation = "contract-attachments-" + row.InputDigest
						attachmentManifest.Operations[row.Operation] = row
					}
				}
			case "extra epoch":
				attachmentManifest.Epoch++
				for key, row := range attachmentManifest.Operations {
					if row.AdapterPublication {
						row.Epoch = attachmentManifest.Epoch
						attachmentManifest.Operations[key] = row
					}
				}
			}
			accepted := c.onlyAddedAttachments(beforeManifest, attachmentManifest)
			if accepted != (kind == "native pruning") {
				t.Fatalf("closed guard accepted=%v for %s", accepted, kind)
			}
			// A real selected publish still rejects the unrelated native catalog change.
			before := catalogState(t, c)
			if err := base.Publish(t.Context(), 9); !errors.Is(err, storage.ErrCatalogStaleGuard) || catalogState(t, c) != before {
				t.Fatalf("non-attachment change accepted: %v", err)
			}
		})
	}
}

func TestAttachmentProofCacheIndependentOfSealValidation(t *testing.T) {
	c := newCatalog(t)
	target := publishProofFixture(t, c)
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	if len(reopened.attachmentProofs) != 0 {
		t.Fatal("open loaded a proof")
	}
	reopened.validationMu.Lock()
	done := make(chan error, 1)
	go func() {
		a, _, err := reopened.primary.ContractAttachmentProofContext(context.Background(), contractStateKey(target.Expected))
		if err == nil && a == nil {
			err = errors.New("missing proof")
		}
		done <- err
	}()
	select {
	case err := <-done:
		reopened.validationMu.Unlock()
		checkContract(t, err)
	case <-time.After(2 * time.Second):
		reopened.validationMu.Unlock()
		t.Fatal("proof read waited for payload hashing lock")
	}
	if len(reopened.attachmentProofs) != 1 {
		t.Fatal("first read did not cache exactly one digest")
	}
	record := reopened.manifest.Attachments[contractAttachmentKey(contractStateKey(target.Expected))]
	if record.Work != nil || record.Witnesses != nil || record.Attachment.CompletedTokens != nil {
		t.Fatal("proof cache hydrated manifest")
	}
	checkContract(t, os.WriteFile(filepath.Join(root, "catalog", record.ProofDigest+".proof"), []byte("not JSON"), 0600))
	a, _, err := reopened.primary.ContractAttachmentProofContext(t.Context(), contractStateKey(target.Expected))
	checkContract(t, err)
	if a == nil || a.PayloadGeneration != target.Attachment.PayloadGeneration {
		t.Fatal("verified immutable digest was re-read")
	}
}

func TestSealMarkerWriteFailureIsDurableAndRestartable(t *testing.T) {
	c := newCatalog(t)
	req := fullPayloadRequest()
	id, handle, err := c.primary.BeginPayloadGenerationStore(t.Context(), req)
	checkContract(t, err)
	b := c.generations[id].attempt
	path := filepath.Join(c.root, "builds", digest([]byte(b.record.Request.Operation)), "sealed.json")
	checkContract(t, os.Mkdir(path, 0700))
	if err := handle.(*store).PublishPayloadGeneration(t.Context(), id, 1); err == nil {
		t.Fatal("sealed marker failure ignored")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "failure.json")); err != nil {
		t.Fatalf("sealed marker failure not recorded: %v", err)
	}
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	next, _, adopted, err := reopened.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
	checkContract(t, err)
	if next <= id || adopted {
		t.Fatal("failed marker transferred old writer")
	}
}

func TestFencedDedicatedPointerAllowsMetadataOnlyChange(t *testing.T) {
	c := newCatalog(t)
	_, _, g := nativeCatalogFixture(t, c)
	b := startBuild(t, c, requestFor(c, "metadata-active", "ready"), "Ready")
	id := b.attempt.record.Generation
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 1))
	g.ActiveGenerationID = id
	checkContract(t, c.UpsertDedicatedGraph(t.Context(), g))
	ref := c.manifest.SealedGenerations[id]
	c.manifest.CleanupFences[ref.Version.key()] = "retiring"
	g.IsPrimaryBase = !g.IsPrimaryBase
	before := c.pointer.Active
	checkContract(t, c.UpsertDedicatedGraph(t.Context(), g))
	row, found, err := c.GetDedicatedGraph(t.Context(), g.GraphID)
	checkContract(t, err)
	if !found || row != g || c.pointer.Active == before {
		t.Fatal("metadata-only fenced update was dropped")
	}
}
