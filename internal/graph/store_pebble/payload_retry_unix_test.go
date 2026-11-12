//go:build darwin || linux

package store_pebble

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestPayloadBeginReplacesSealedRefusedPublicationAfterFlight(t *testing.T) {
	c := newCatalog(t)
	req := fullPayloadRequest()
	id, raw, err := c.primary.BeginPayloadGenerationStore(t.Context(), req)
	checkContract(t, err)
	s := raw.(*store)
	checkContract(t, s.AddBatchChecked([]*graph.Node{node("R:old", "Old", "R/old.go", "R", "go", graph.KindFunction)}, nil))
	leader, owns, _, err := s.JoinPayloadBuildFlightHandle(t.Context(), id, false)
	checkContract(t, err)
	if !owns {
		t.Fatal("new build has no leader")
	}
	defer leader.Complete(errors.New("test ended before flight completion"))
	witness, err := c.primary.CapturePayloadInputWitness(t.Context(), []int64{0})
	checkContract(t, err)
	changed := false
	c.opts.faultHook = func(point string) error {
		if point == "payload_write" && !changed {
			changed = true
			c.primary.AddNode(node("R:changed", "Changed", "R/change.go", "R", "go", graph.KindFunction))
		}
		return nil
	}
	refusal := s.PublishPayloadGenerationWithInputWitness(t.Context(), id, 1, witness)
	c.opts.faultHook = nil
	if !errors.Is(refusal, storage.ErrPayloadInputChanged) || c.generations[id].attempt.state.Load() != sealed {
		t.Fatal("fixture did not seal then refuse", refusal)
	}
	// A live flight may still finish publication; repeats only follow it.
	same, handle, adopted, err := s.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
	checkContract(t, err)
	if same != id || !adopted {
		t.Fatal("live flight was not shared")
	}
	follower, owns, ready, err := handle.(*store).JoinPayloadBuildFlightHandle(t.Context(), same, adopted)
	checkContract(t, err)
	if owns || ready {
		t.Fatal("sealed live flight transferred leadership")
	}
	leader.Complete(refusal)
	if err := follower.Wait(t.Context()); !errors.Is(err, storage.ErrPayloadInputChanged) {
		t.Fatal(err)
	}
	next, raw, adopted, err := s.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
	checkContract(t, err)
	if next <= id || adopted || raw == nil || raw.GetNode("R:old") != nil {
		t.Fatal("sealed failed publication was re-adopted", next, adopted)
	}
	fresh := raw.(*store)
	checkContract(t, fresh.AddBatchChecked([]*graph.Node{node("R:new", "New", "R/new.go", "R", "go", graph.KindFunction)}, nil))
	flight, owns, ready, err := fresh.JoinPayloadBuildFlightHandle(t.Context(), next, false)
	checkContract(t, err)
	if !owns || ready {
		t.Fatal("replacement could not lead")
	}
	err = fresh.PublishPayloadGeneration(t.Context(), next, 2)
	flight.Complete(err)
	checkContract(t, err)
	if c.primary.AtGenerationStore(next).GetNode("R:new") == nil || c.primary.AtGenerationStore(id).GetNode("R:old") == nil {
		t.Fatal("replacement publication lost native payload")
	}
}

func TestPayloadBeginDurableFailureDoesNotBlockAfterRestarts(t *testing.T) {
	c := newCatalog(t)
	req := fullPayloadRequest()
	id, raw, err := c.primary.BeginPayloadGenerationStore(t.Context(), req)
	checkContract(t, err)
	bad := node("R:bad", "Bad", "R/bad.go", "R", "go", graph.KindFunction)
	bad.Meta = map[string]any{"unencodable": make(chan int)}
	if err := raw.(*store).AddBatchChecked([]*graph.Node{bad}, nil); err == nil {
		t.Fatal("fixture did not retain a write failure")
	}
	if err := c.Close(); err == nil {
		t.Fatal("close hid private write failure")
	}
	for attempt := 0; attempt < 2; attempt++ {
		opened, err := openCatalog(c.root, catalogOptions{})
		checkContract(t, err)
		next, handle, adopted, err := opened.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
		if err != nil {
			checkContract(t, opened.Close())
			t.Fatal("old durable failure blocked request", err)
		}
		if next <= id || adopted || handle == nil {
			t.Fatal("failed generation reused", next, adopted)
		}
		checkContract(t, handle.(*store).AddBatchChecked([]*graph.Node{node("R:good", "Good", "R/good.go", "R", "go", graph.KindFunction)}, nil))
		checkContract(t, opened.primary.PublishPayloadGeneration(t.Context(), next, int64(attempt+1)))
		if opened.primary.AtGenerationStore(next).GetNode("R:good") == nil {
			t.Fatal("replacement did not publish")
		}
		id = next
		checkContract(t, opened.Close())
	}
}

func TestPayloadBeginPriorOwnerNamesRecoveryAndRejectsBadFailure(t *testing.T) {
	for _, variant := range []string{"missing", "format", "operation", "digest", "schema"} {
		t.Run(variant, func(t *testing.T) {
			c := newCatalog(t)
			req := fullPayloadRequest()
			id, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), req)
			checkContract(t, err)
			record := c.generations[id].record
			checkContract(t, c.Close())
			if variant != "missing" {
				failure := buildFailure{Format: catalogFormat, Operation: record.Request.Operation, InputDigest: record.InputDigest}
				switch variant {
				case "format":
					failure.Format--
				case "operation":
					failure.Operation += "wrong"
				case "digest":
					failure.InputDigest = "wrong"
				}
				var value any = failure
				if variant == "schema" {
					value = map[string]any{"format": failure.Format, "operation": failure.Operation, "input_digest": failure.InputDigest, "unexpected": true}
				}
				dir := filepath.Join(c.root, "builds", digest([]byte(record.Request.Operation)))
				temp := filepath.Join(dir, "failure.fixture")
				checkContract(t, writeSyncedJSON(temp, value))
				checkContract(t, os.Rename(temp, filepath.Join(dir, "failure.json")))
				checkContract(t, syncDirectory(dir))
			}
			opened, err := openCatalog(c.root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, opened.Close()) }()
			before := fileNames(t, opened.root)
			got, h, adopted, err := opened.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
			kind := corruptPayload
			if variant == "missing" {
				kind = staleOwner
			}
			wantKind(t, err, kind)
			if variant == "missing" && (!strings.Contains(err.Error(), "prior incarnation owns this attempt; explicit recovery/adoption is required") || errors.Is(err, storage.ErrCatalogStaleGuard)) {
				t.Fatal("missing recovery looked like a catalog race", err)
			}
			if got != 0 || h != nil || adopted || opened.generationHighWater != id || !reflect.DeepEqual(before, fileNames(t, opened.root)) {
				t.Fatal("refused prior owner allocated work")
			}
		})
	}
}

func TestPayloadBeginRecordCapAndExhaustionAllocateNothing(t *testing.T) {
	for _, variant := range []string{"oversize", "exhausted"} {
		t.Run(variant, func(t *testing.T) {
			c := newCatalog(t)
			req := fullPayloadRequest()
			if variant == "oversize" {
				req.ConfigHash = strings.Repeat("x", maxCatalogBytes/2)
			} else {
				c.generationHighWater = math.MaxInt64
			}
			before, highWater := fileNames(t, c.root), c.generationHighWater
			buildsBefore, err := os.ReadDir(filepath.Join(c.root, "builds"))
			checkContract(t, err)
			id, h, adopted, err := c.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
			wantKind(t, err, resourceCap)
			buildsAfter, err := os.ReadDir(filepath.Join(c.root, "builds"))
			checkContract(t, err)
			if id != 0 || h != nil || adopted || c.generationHighWater != highWater || len(buildsAfter) != len(buildsBefore) || !reflect.DeepEqual(before, fileNames(t, c.root)) {
				t.Fatal("refused request left a build directory or burned an ID")
			}
		})
	}
}

func TestAttachmentAndPhysicalPublicationRetryBothOrders(t *testing.T) {
	for _, order := range []string{"physical-first", "attachment-first"} {
		t.Run(order, func(t *testing.T) {
			c := newCatalog(t)
			s, physical, work := contractCore(t, c, "R", "actor", "core")
			target := contractTarget(t, c, s, physical, []graph.ContractWork{work}, "attachment")
			id, h, err := c.primary.BeginPayloadGenerationStore(t.Context(), fullPayloadRequest())
			checkContract(t, err)
			checkContract(t, h.(*store).AddBatchChecked([]*graph.Node{node("R:new", "New", "R/new.go", "R", "go", graph.KindFunction)}, nil))
			before, err := json.Marshal(c.manifest.Routes)
			checkContract(t, err)
			epoch := c.manifest.Epoch
			injected := false
			publishAttachment := func() error {
				_, err := c.primary.PublishContractAttachmentsWithInputsContext(t.Context(), []storage.ContractAttachmentPublishTarget{target}, 1)
				return err
			}
			c.opts.faultHook = func(point string) error {
				if point == "payload_write" && !injected {
					injected = true
					if order == "physical-first" {
						return c.primary.PublishPayloadGeneration(t.Context(), id, 1)
					}
					return publishAttachment()
				}
				return nil
			}
			if order == "physical-first" {
				err = publishAttachment()
				if !errors.Is(err, storage.ErrCatalogStaleGuard) {
					t.Fatal("concurrent predecessor change was not refused", err)
				}
				if c.manifest.Epoch != epoch+1 || c.manifest.SealedGenerations[id].Generation != id || len(c.manifest.Attachments) != 0 {
					t.Fatal("refused attachment damaged physical publication")
				}
				c.opts.faultHook = nil
				checkContract(t, publishAttachment())
			} else {
				checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 1))
			}
			c.opts.faultHook = nil
			after, err := json.Marshal(c.manifest.Routes)
			checkContract(t, err)
			a, err := c.primary.GetContractAttachmentContext(t.Context(), contractStateKey(target.Expected))
			checkContract(t, err)
			if !injected || c.manifest.Epoch != epoch+2 || string(before) != string(after) || a == nil || a.PayloadGeneration != target.Attachment.PayloadGeneration || c.primary.AtGenerationStore(id).GetNode("R:new") == nil {
				t.Fatal("both native publications did not survive", order)
			}
		})
	}
}
