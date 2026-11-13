//go:build darwin || linux

package store_pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func publishProofFixture(t *testing.T, c *catalog) storage.ContractAttachmentPublishTarget {
	t.Helper()
	s, physical, work := contractCore(t, c, "R", "actor", "one")
	target := contractTarget(t, c, s, physical, []graph.ContractWork{work}, "payload")
	_, err := c.primary.PublishContractAttachmentsWithInputsContext(context.Background(), []storage.ContractAttachmentPublishTarget{target}, 1)
	checkContract(t, err)
	return target
}

func TestAttachmentProofTotalsExceedManifestBound(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	cause := strings.Repeat("proof-body-", (22<<20)/len("proof-body-")+1)
	targets := make([]storage.ContractAttachmentPublishTarget, 3)
	for i := range targets {
		name := fmt.Sprintf("large-%d", i)
		b, err := c.Begin(ctx, requestFor(c, "source-"+name, name))
		checkContract(t, err)
		s := b.Store.(*store)
		physical := graph.ContractInputState{RepoPrefix: "R", CheckoutID: "actor", InputVersion: "v", InputFingerprint: name, Accepted: true}
		work := workFixture("work-" + name)
		work.CheckoutID, work.OriginGeneration, work.Scope.Causes = "actor", s.ViewGeneration(), []string{cause}
		checkContract(t, s.SetContractInputStateWithWorkContext(ctx, nil, physical, []graph.ContractWork{work}))
		publishBuild(t, c, b, publicationChanges{Routes: map[string]versionRef{"R": b.Version}, Records: map[string]catalogRecord{}})
		targets[i] = contractTarget(t, c, c.primary.AtGenerationStore(s.ViewGeneration()).(*store), physical, []graph.ContractWork{work}, "payload-"+name)
		_, err = c.primary.PublishContractAttachmentsWithInputsContext(ctx, targets[i:i+1], int64(i+1))
		checkContract(t, err)
	}
	var proofBytes int64
	for _, record := range c.manifest.Attachments {
		raw, err := c.native.auxiliary("a/proof/" + record.ProofDigest)
		checkContract(t, err)
		proofBytes += int64(len(raw))
	}
	manifestRaw, err := json.Marshal(c.manifest)
	checkContract(t, err)
	if proofBytes <= maxCatalogBytes || len(manifestRaw) >= 1<<20 || bytes.Contains(manifestRaw, []byte("proof-body-")) {
		t.Fatalf("proof bytes=%d manifest bytes=%d; proof bodies must not enter manifest", proofBytes, len(manifestRaw))
	}
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	if len(reopened.attachmentProofs) != 0 {
		t.Fatal("open eagerly hydrated proof bodies")
	}
	for _, record := range reopened.manifest.Attachments {
		if record.Witnesses != nil || record.Work != nil || record.Attachment.CompletedTokens != nil {
			t.Fatal("live manifest hydrated a body")
		}
	}
	checkContract(t, reopened.UpsertRepositoryFamily(ctx, storage.RepositoryFamily{FamilyID: "header-only", CommonDirIdentity: "/header-only", State: "present"}))
	if len(reopened.attachmentProofs) != 0 {
		t.Fatal("unrelated catalog commit hydrated proofs")
	}
	for _, target := range targets {
		key := contractStateKey(target.Expected)
		a, witnesses, err := reopened.primary.ContractAttachmentProofContext(ctx, key)
		checkContract(t, err)
		if a == nil || a.PayloadGeneration != target.Attachment.PayloadGeneration || !slices.Equal(witnesses, target.Witnesses) {
			t.Fatal("large proof lost identity or witness")
		}
		got, err := reopened.primary.GetContractAttachmentContext(ctx, key)
		checkContract(t, err)
		if !reflect.DeepEqual(got.CompletedTokens, target.Attachment.CompletedTokens) {
			t.Fatal("large proof lost acknowledgments")
		}
		rows, err := reopened.primary.AtGenerationStore(target.Witnesses[0].GenerationID).(*store).ContractWorkForAttachmentScopeContext(ctx, key, "R", "actor")
		checkContract(t, err)
		if len(rows) != 1 || rows[0].State != graph.ContractWorkComplete || len(rows[0].Scope.Causes) != 1 || rows[0].Scope.Causes[0] != cause {
			t.Fatal("large proof lost complete work batch")
		}
	}
}

func TestAttachmentProofObjectsPrecedeManifestAndAreReused(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	s, physical, work := contractCore(t, c, "R", "actor", "one")
	target := contractTarget(t, c, s, physical, []graph.ContractWork{work}, "payload")
	var points []string
	old := c.pointer
	beforeSyncs := c.native.counts.Syncs
	c.opts.faultHook = func(point string) error {
		if point == "manifest_write" || point == "manifest_sync" || point == "manifest_rename" || point == "catalog_dir_sync" {
			points = append(points, point)
		}
		if point == "manifest_write" {
			iter, err := c.native.db.NewIter(&pebble.IterOptions{LowerBound: []byte("a/proof/"), UpperBound: []byte("a/proof0")})
			checkContract(t, err)
			visible := iter.First()
			checkContract(t, iter.Error())
			checkContract(t, iter.Close())
			if visible || !reflect.DeepEqual(c.pointer, old) || len(c.manifest.Attachments) != 0 {
				t.Fatal("proof or selecting model became visible before native Sync")
			}
		}
		return nil
	}
	_, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1)
	checkContract(t, err)
	c.opts.faultHook = nil
	// One nonselecting sealed-locator Sync, then one proof/header selecting Sync.
	want := []string{"manifest_write", "manifest_sync", "manifest_rename", "catalog_dir_sync"}
	if !slices.Equal(points, want) || c.native.counts.Syncs-beforeSyncs != 2 {
		t.Fatal("proof/header did not share one selecting Sync", points)
	}
	record := c.manifest.Attachments[contractAttachmentKey(contractStateKey(target.Expected))]
	before, err := c.native.auxiliary("a/proof/" + record.ProofDigest)
	checkContract(t, err)
	beforeWrites := c.native.counts.Writes
	checkContract(t, c.UpsertRepositoryFamily(ctx, storage.RepositoryFamily{FamilyID: "F", CommonDirIdentity: "/family", State: "present"}))
	if c.native.counts.Writes-beforeWrites != len(c.native.header.BeforeKeys)+2 {
		t.Fatal("unrelated transition rewrote auxiliary proof bytes")
	}
	after, err := c.native.auxiliary("a/proof/" + record.ProofDigest)
	checkContract(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("unrelated catalog change rewrote immutable proof")
	}
	beforeState := catalogState(t, c)
	_, err = c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 2)
	checkContract(t, err)
	if catalogState(t, c) != beforeState {
		t.Fatal("exact retry moved pointer")
	}
}

func replaceProofManifest(t *testing.T, c *catalog, record contractAttachmentRecord) {
	t.Helper()
	key := contractAttachmentKey(attachmentKeyOf(record.Attachment))
	raw, err := json.Marshal(record)
	checkContract(t, err)
	nativeFixtureRaw(t, c.root, catalogPebbleChange{Key: "d/attachment/" + key, Value: raw})
}

func TestAttachmentProofObjectRefusals(t *testing.T) {
	for _, kind := range []string{"missing", "digest", "truncated", "unknown field", "format", "nested proof", "header", "work", "witness", "ack", "locator", "inline"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			target := publishProofFixture(t, c)
			record := c.manifest.Attachments[contractAttachmentKey(contractStateKey(target.Expected))]
			proofKey := "a/proof/" + record.ProofDigest
			raw, err := c.native.auxiliary(proofKey)
			checkContract(t, err)
			root := c.root
			checkContract(t, c.Close())
			switch kind {
			case "missing":
				nativeFixtureRaw(t, root, catalogPebbleChange{Key: proofKey, Delete: true})
			case "digest":
				nativeFixtureRaw(t, root, catalogPebbleChange{Key: proofKey, Value: append(raw, ' ')})
			case "truncated":
				nativeFixtureRaw(t, root, catalogPebbleChange{Key: proofKey, Value: []byte(`{"format":`)})
			case "unknown field":
				nativeFixtureRaw(t, root, catalogPebbleChange{Key: proofKey, Value: []byte(`{"unknown":true}`)})
			case "format", "nested proof", "header", "work", "witness", "ack":
				var object attachmentProofObject
				checkContract(t, json.Unmarshal(raw, &object))
				switch kind {
				case "format":
					object.Format--
				case "nested proof":
					object.Record.ProofDigest = strings.Repeat("a", 64)
				case "header":
					object.Record.PublishedAt++
				case "work":
					object.Record.Work[0].State = graph.ContractWorkComplete
				case "witness":
					object.Record.Witnesses[0].State.InputFingerprint = "wrong"
				case "ack":
					object.Record.Attachment.CompletedTokens = []string{"wrong"}
				}
				raw, err = json.Marshal(object)
				checkContract(t, err)
				record.ProofDigest = digest(raw)
				nativeFixtureRaw(t, root, catalogPebbleChange{Key: "a/proof/" + record.ProofDigest, Value: raw})
				replaceProofManifest(t, c, record)
			case "locator":
				record.ProofDigest = "../alias"
				replaceProofManifest(t, c, record)
			case "inline":
				record.Work = []graph.ContractWork{{Token: "inline"}}
				replaceProofManifest(t, c, record)
			}
			reopened, err := openCatalog(root, catalogOptions{})
			if kind == "locator" || kind == "inline" {
				if reopened != nil {
					checkContract(t, reopened.Close())
				}
				var failure *lifecycleError
				if err == nil || !errors.As(err, &failure) || failure.Kind != corruptPayload {
					t.Fatalf("%s accepted at open: %v", kind, err)
				}
				if kind == "locator" && !strings.Contains(err.Error(), "invalid attachment proof locator") {
					t.Fatalf("locator did not refuse before lookup: %v", err)
				}
				return
			}
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			before := catalogState(t, reopened)
			key := contractStateKey(target.Expected)
			var first string
			messages := map[string]string{"missing": os.ErrNotExist.Error(), "digest": "digest mismatch", "truncated": "unexpected EOF", "unknown field": "unknown field", "format": "invalid attachment proof format", "nested proof": "invalid attachment proof format", "header": "header mismatch", "work": "attachment work namespace/state", "witness": "invalid or unavailable contract input vector", "ack": "attachment acknowledgment batch"}
			for read := 0; read < 2; read++ {
				a, witnesses, err := reopened.primary.ContractAttachmentProofContext(context.Background(), key)
				if a != nil || witnesses != nil || err == nil {
					t.Fatalf("%s returned partial proof: %+v %+v %v", kind, a, witnesses, err)
				}
				var failure *lifecycleError
				if kind == "witness" {
					if !errors.Is(err, graph.ErrContractInputVector) {
						t.Fatalf("witness error kind: %v", err)
					}
				} else if kind == "work" || kind == "ack" {
					if !errors.Is(err, storage.ErrCatalogInvalidValue) {
						t.Fatalf("work error kind: %v", err)
					}
				} else if !errors.As(err, &failure) || failure.Kind != corruptPayload {
					t.Fatalf("%s error kind: %v", kind, err)
				}
				if kind == "missing" && !errors.Is(err, os.ErrNotExist) {
					t.Fatal("missing native proof lost its cause", err)
				}
				if !strings.Contains(err.Error(), messages[kind]) {
					t.Fatalf("%s error message: %v", kind, err)
				}
				if read == 0 {
					first = err.Error()
				} else if err.Error() != first {
					t.Fatalf("repeat changed error: %v / %s", err, first)
				}
			}
			if len(reopened.attachmentProofs) != 0 {
				t.Fatal("bad proof became cached success")
			}
			target.Store = reopened.primary.AtGenerationStore(target.Witnesses[0].GenerationID)
			results, err := reopened.primary.PublishContractAttachmentsWithInputsContext(context.Background(), []storage.ContractAttachmentPublishTarget{target}, 2)
			if results != nil || err == nil || err.Error() != first || catalogState(t, reopened) != before {
				t.Fatalf("%s duplicate publication returned partial result or changed catalog: %v %v", kind, results, err)
			}

		})
	}
}

func TestAttachmentProofFaultsLeaveOldPublication(t *testing.T) {
	for _, point := range []string{"manifest_write", "manifest_sync", "manifest_rename", "catalog_dir_sync"} {
		t.Run(point, func(t *testing.T) {
			c := newCatalog(t)
			s, physical, work := contractCore(t, c, "R", "actor", "one")
			target := contractTarget(t, c, s, physical, []graph.ContractWork{work}, "payload")
			old, seen := c.pointer.Active, 0
			c.opts.faultHook = func(name string) error {
				if name == point {
					seen++
					return errors.New("stop native proof/header batch")
				}
				return nil
			}
			_, err := c.primary.PublishContractAttachmentsWithInputsContext(t.Context(), []storage.ContractAttachmentPublishTarget{target}, 1)
			if err == nil || seen != 1 {
				t.Fatal("native fault alias not reached once", point, seen, err)
			}
			root := c.root
			checkContract(t, c.Close())
			for key := range nativeFixtureState(t, root) {
				if strings.HasPrefix(key, "a/proof/") {
					t.Fatal("pre-Sync fault retained a separately durable proof")
				}
			}
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			if reopened.pointer.Active != old || len(reopened.manifest.Attachments) != 0 {
				t.Fatal("failed proof batch changed publication")
			}
			source := reopened.primary.AtGenerationStore(target.Witnesses[0].GenerationID).(*store)
			retry := contractTarget(t, reopened, source, physical, []graph.ContractWork{work}, "retry")
			results, err := reopened.primary.PublishContractAttachmentsWithInputsContext(t.Context(), []storage.ContractAttachmentPublishTarget{retry}, 2)
			checkContract(t, err)
			if len(results) != 1 || results[0].PayloadGeneration != retry.Attachment.PayloadGeneration {
				t.Fatal("logical retry lost result")
			}
		})
	}
}

func TestAttachmentSealValidationWaitsForFirstMap(t *testing.T) {
	for _, kind := range []string{"missing seal", "corrupt seal", "historical source"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			target := publishProofFixture(t, c)
			id := target.Attachment.PayloadGeneration
			if kind == "historical source" {
				id = target.Witnesses[0].GenerationID
				req := requestFor(c, "new-base", "new-base")
				req.Inputs.Version.Repository = "R"
				b, err := c.Begin(context.Background(), req)
				checkContract(t, err)
				publishBuild(t, c, b, publicationChanges{Routes: map[string]versionRef{"R": b.Version}, Records: map[string]catalogRecord{}})
			}
			ref, root := c.manifest.SealedGenerations[id], c.root
			checkContract(t, c.Close())
			sealPath := filepath.Join(root, "objects", ref.Seal, "seal.json")
			if kind == "corrupt seal" {
				checkContract(t, os.WriteFile(sealPath, []byte(`{}`), 0600))
			} else {
				checkContract(t, os.Remove(sealPath))
			}
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			if _, ok := reopened.validatedSeals[ref]; ok {
				t.Fatal("attachment seal validated during open")
			}
			handle, err := reopened.primary.AtManagedGenerationStore(id)
			var failure *lifecycleError
			if handle != nil || err == nil || !errors.As(err, &failure) || failure.Kind != corruptPayload {
				t.Fatalf("first map accepted unavailable seal: %T %v", handle, err)
			}
		})
	}
}
