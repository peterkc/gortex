//go:build darwin || linux

package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func baseReplacementForAttachment(t *testing.T, c *catalog, state graph.ContractInputState) (*baseBuild, storage.PreparedPayloadPublication) {
	t.Helper()
	req := requestFor(c, "replacement", "new-base")
	req.Inputs.Version.Repository = state.RepoPrefix
	b, err := c.Begin(context.Background(), req)
	checkContract(t, err)
	s := b.Store.(*store)
	s.AddNode(node("R:new", "New", "R/new.go", "R", "go", graph.KindFunction))
	checkContract(t, s.SetContractInputStateWithWorkContext(context.Background(), nil, state, nil))
	candidate := sealBuild(t, c, b)
	prepared, err := c.Prepare(context.Background(), candidate, publicationChanges{Routes: map[string]versionRef{state.RepoPrefix: b.Version}, Records: map[string]catalogRecord{}})
	checkContract(t, err)
	return b, prepared
}
func TestContractAttachmentsAndBaseOverlapInEitherPublishOrder(t *testing.T) {
	for _, order := range []string{"base-first", "attachment-first", "attachment-reserved-first"} {
		t.Run(order, func(t *testing.T) {
			c := newCatalog(t)
			ctx := context.Background()
			source, state, work := contractCore(t, c, "R", "actor", "old-input")
			var b *baseBuild
			var base storage.PreparedPayloadPublication
			var target storage.ContractAttachmentPublishTarget
			if order == "attachment-reserved-first" {
				target = contractTarget(t, c, source, state, []graph.ContractWork{work}, "overlap-attachment")
				b, base = baseReplacementForAttachment(t, c, state)
			} else {
				b, base = baseReplacementForAttachment(t, c, state)
				target = contractTarget(t, c, source, state, []graph.ContractWork{work}, "overlap-attachment")
			}
			publishAttachment := func() {
				_, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 2)
				checkContract(t, err)
			}
			if order == "base-first" {
				checkContract(t, base.Publish(ctx, 1))
				publishAttachment()
			} else {
				publishAttachment()
				checkContract(t, base.Publish(ctx, 3))
			}
			selected, err := c.Open(ctx, "R")
			checkContract(t, err)
			defer func() { checkContract(t, selected.Release()) }()
			if selected.Reader.GetNode("R:new") == nil || selected.Reader.(*store).ViewGeneration() != b.Store.(*store).ViewGeneration() {
				t.Fatal("base did not select replacement")
			}
			key := contractStateKey(target.Expected)
			attachment, proof, err := c.primary.ContractAttachmentProofContext(ctx, key)
			checkContract(t, err)
			if attachment == nil || attachment.PayloadGeneration != target.Attachment.PayloadGeneration {
				t.Fatal("base lost intervening attachment")
			}
			replacement := selected.Reader.(*store)
			published, err := replacement.ContractInputIdentityPublishedContext(ctx, graph.ContractInputWitness{GenerationID: replacement.ViewGeneration(), State: state, Found: true})
			checkContract(t, err)
			if published {
				t.Fatal("old attachment proved new physical source")
			}
			if _, err := replacement.CaptureContractPublicationSourceStore(ctx, target.Expected, proof); !errors.Is(err, graph.ErrContractProjectionStale) {
				t.Fatal("old attachment was admitted for new base", err)
			}
		})
	}
}
func TestContractAttachmentOverlappingCohortsDoNotStrandReservations(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	r, rs, rw := contractCore(t, c, "R", "r", "one")
	s, ss, sw := contractCore(t, c, "S", "s", "one")
	first := contractTarget(t, c, r, rs, []graph.ContractWork{rw}, "first-cohort")
	second := contractTarget(t, c, s, ss, []graph.ContractWork{sw}, "second-cohort")
	for _, target := range []storage.ContractAttachmentPublishTarget{first, second} {
		result, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1)
		checkContract(t, err)
		if len(result) != 1 || result[0].PayloadGeneration != target.Attachment.PayloadGeneration {
			t.Fatal(result)
		}
	}
	// A different exact key cannot appropriate an already-published reservation.
	invalid := second
	invalid.Attachment.CheckoutID = "other"
	invalid.Expected.CheckoutID = "other"
	invalid.Attachment.PayloadGeneration = first.Attachment.PayloadGeneration
	logical, err := graph.ComposeContractInputState("S", "other", invalid.Witnesses)
	checkContract(t, err)
	invalid.Expected = logical
	invalid.Attachment.InputVersion = logical.InputVersion
	invalid.Attachment.InputFingerprint = logical.InputFingerprint
	if _, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{invalid}, 2); !errors.Is(err, storage.ErrPayloadGenerationSealed) {
		t.Fatal("published reservation reused", err)
	}
}
func TestBasePublicationRejectsEveryNonAttachmentManifestChange(t *testing.T) {
	for _, kind := range []string{"route", "record", "version", "fence", "sealed-locator", "sealed-existing-edit", "high-water-decrease", "high-water-unallocated", "own-generation", "attachment-edit", "operation-edit", "index-edit"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			ctx := context.Background()
			source, state, work := contractCore(t, c, "R", "actor", "old")
			existingKey := ""
			if kind == "attachment-edit" {
				other, physical, debt := contractCore(t, c, "S", "s", "existing")
				prior := contractTarget(t, c, other, physical, []graph.ContractWork{debt}, "existing-attachment")
				_, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{prior}, 0)
				checkContract(t, err)
				existingKey = contractAttachmentKey(attachmentKeyOf(prior.Attachment))
			}
			b, base := baseReplacementForAttachment(t, c, state)
			target := contractTarget(t, c, source, state, []graph.ContractWork{work}, "guard-attachment")
			// Capture a known unused sealed locator, not a fabricated resource.
			extra := startBuild(t, c, requestFor(c, "unrelated-seal", "unrelated"), "Unrelated")
			extraSeal := sealBuild(t, c, extra)
			_, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1)
			checkContract(t, err)
			c.mu.Lock()
			switch kind {
			case "route":
				c.manifest.Routes["unrelated"] = c.manifest.SealedGenerations[source.ViewGeneration()].Version
			case "record":
				c.manifest.Records["new"] = catalogRecord{Revision: 1, Fingerprint: "new", Value: json.RawMessage(`{}`)}
			case "version":
				for key, ref := range c.manifest.Versions {
					delete(c.manifest.Versions, key)
					ref.Version.Version = "changed"
					c.manifest.Versions[ref.Version.key()] = ref
					break
				}
			case "fence":
				c.manifest.CleanupFences[b.Version.key()] = "fenced"
			case "sealed-locator":
				c.manifest.SealedGenerations[extraSeal.reference.Generation] = extraSeal.reference
			case "sealed-existing-edit":
				id := source.ViewGeneration()
				ref := c.manifest.SealedGenerations[id]
				ref.Seal = digest([]byte("changed sealed locator"))
				c.manifest.SealedGenerations[id] = ref
			case "high-water-decrease":
				c.manifest.GenerationHighWater = 0
			case "high-water-unallocated":
				c.manifest.GenerationHighWater = c.generationHighWater + 1
			case "own-generation":
				c.manifest.SealedGenerations[b.Store.(*store).ViewGeneration()] = b.attempt.result.reference
			case "attachment-edit":
				row := c.manifest.Attachments[existingKey]
				row.PublishedAt++
				c.manifest.Attachments[existingKey] = row
			case "operation-edit":
				for key, row := range c.manifest.Operations {
					if row.Operation == "core-R-old" {
						row.InputDigest = "changed"
						c.manifest.Operations[key] = row
					}
				}
			case "index-edit":
				delete(c.manifest.PublishedSources, contractSourceKey(target.Witnesses[0]))
			}
			c.mu.Unlock()
			before := catalogState(t, c)
			if err := base.Publish(ctx, 2); !errors.Is(err, storage.ErrCatalogStaleGuard) || catalogState(t, c) != before {
				t.Fatal("unsafe manifest advance accepted", kind, err)
			}
		})
	}
}
func TestBasePublicationRefusesEnvelopeOnlyHighWaterAdvance(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	_, state, _ := contractCore(t, c, "R", "actor", "old")
	_, base := baseReplacementForAttachment(t, c, state)
	c.mu.Lock()
	c.manifest.GenerationHighWater = c.generationHighWater
	c.manifest.Epoch++
	c.pointer.Active = digest([]byte("changed without attachment"))
	c.mu.Unlock()
	if err := base.Publish(ctx, 2); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal("unaccompanied high-water advance accepted", err)
	}
}
func TestCommittedBasePublicationReplayPrecedesWitnessFreshness(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	state := contractPrimary(t, c, "R", "actor", "before")
	req := requestFor(c, "replay-after-input-change", "ready")
	req.Inputs.ContractWitnesses = []graph.ContractInputWitness{{GenerationID: 0, State: state, Found: true}}
	b := startBuild(t, c, req, "Ready")
	candidate := sealBuild(t, c, b)
	prepared, err := c.Prepare(ctx, candidate, changesFor(b.Version))
	checkContract(t, err)
	c.opts.faultHook = func(point string) error {
		if point == "pointer_replace" {
			return errors.New("lost reply")
		}
		return nil
	}
	if err := prepared.Publish(ctx, 1); err == nil {
		t.Fatal("fault did not interrupt publish")
	} else {
		wantKind(t, err, indeterminate)
	}
	c.opts.faultHook = nil
	checkContract(t, c.Recover(ctx))
	contractPrimary(t, c, "R", "actor", "after")
	before := catalogState(t, c)
	checkContract(t, prepared.Publish(ctx, 2))
	if catalogState(t, c) != before {
		t.Fatal("replay rewrote catalog")
	}
}
func TestIncompleteAttemptWithRetainedPayloadRefusesOpen(t *testing.T) {
	for _, kind := range []string{"private", "sealed"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, "retained-torn", "one"), "Private")
			if kind == "sealed" {
				sealBuild(t, c, b)
			}
			root := c.root
			checkContract(t, c.Close())
			dir := filepath.Join(root, "builds", digest([]byte(b.Operation)))
			if kind == "sealed" {
				checkContract(t, os.RemoveAll(filepath.Join(dir, "private")))
			}
			checkContract(t, os.WriteFile(filepath.Join(dir, "attempt.json"), []byte(`{"generation":`), 0600))
			reopened, err := openCatalog(root, catalogOptions{})
			if reopened != nil {
				checkContract(t, reopened.Close())
			}
			if !errors.Is(err, errIncompleteAttempt) || !strings.Contains(err.Error(), "retained "+kind+" payload") {
				t.Fatal("torn payload authority not refused", err)
			}
		})
	}
}
func TestContractProofHeaderCanonicalShapeAndNilTokens(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	old := contractPrimary(t, c, "Z", "z", "old")
	first := contractTarget(t, c, c.primary, old, nil, "first-proof")
	_, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{first}, 1)
	checkContract(t, err)
	state := contractPrimary(t, c, "Z", "z", "next")
	if state.PreviousInputFingerprint != "old" {
		t.Fatal("fixture lacks previous rider", state)
	}
	companion := contractPrimary(t, c, "A", "a", "companion")
	target := contractTarget(t, c, c.primary, state, nil, "canonical-proof", graph.ContractInputWitness{GenerationID: 0, State: companion, Found: true})
	_, err = c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 2)
	checkContract(t, err)
	a, err := c.primary.GetContractAttachmentContext(ctx, contractStateKey(target.Expected))
	checkContract(t, err)
	if a == nil || a.CompletedTokens != nil {
		t.Fatal("empty acknowledgments are not nil", a)
	}
	header, witnesses, err := c.primary.ContractAttachmentProofContext(ctx, contractStateKey(target.Expected))
	checkContract(t, err)
	state.PreviousInputVersion, state.PreviousInputFingerprint = "", ""
	want := []graph.ContractInputWitness{{GenerationID: 0, State: companion, Found: true}, {GenerationID: 0, State: state, Found: true}}
	if !reflect.DeepEqual(header, a) || !slices.Equal(witnesses, want) {
		t.Fatal("proof shape differs from consumer contract", header, witnesses)
	}
}

func TestBasePublicationRefusesMissingOrChangedExpectedManifest(t *testing.T) {
	for _, kind := range []string{"missing", "digest"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			ctx := context.Background()
			source, state, work := contractCore(t, c, "R", "actor", "old")
			b, prepared := baseReplacementForAttachment(t, c, state)
			old := b.attempt.record.Request.Expected.Manifest
			target := contractTarget(t, c, source, state, []graph.ContractWork{work}, "guard-manifest")
			_, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1)
			checkContract(t, err)
			path := filepath.Join(c.root, "catalog", old+".json")
			if kind == "missing" {
				checkContract(t, os.Remove(path))
			} else {
				raw, err := os.ReadFile(path)
				checkContract(t, err)
				checkContract(t, os.WriteFile(path, append(raw, ' '), 0600))
			}
			before := catalogState(t, c)
			err = prepared.Publish(ctx, 2)
			wantKind(t, err, corruptPayload)
			if catalogState(t, c) != before {
				t.Fatal("missing baseline changed publication")
			}
		})
	}
}
