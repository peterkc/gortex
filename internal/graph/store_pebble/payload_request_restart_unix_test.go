//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestPayloadBeginNewestPublishedSiblingWinsAfterRestart(t *testing.T) {
	for _, older := range []string{"sealed-refusal", "canceled-seal"} {
		t.Run(older, func(t *testing.T) {
			c := newCatalog(t)
			req := fullPayloadRequest()
			first, raw, err := c.primary.BeginPayloadGenerationStore(t.Context(), req)
			checkContract(t, err)
			checkContract(t, raw.(*store).AddBatchChecked([]*graph.Node{node("R:old", "Old", "R/old.go", "R", "go", graph.KindFunction)}, nil))
			var refusal error
			if older == "sealed-refusal" {
				witness, err := c.primary.CapturePayloadInputWitness(t.Context(), []int64{0})
				checkContract(t, err)
				c.opts.faultHook = func(point string) error {
					if point == "payload_write" {
						c.primary.AddNode(node("R:changed", "Changed", "R/change.go", "R", "go", graph.KindFunction))
					}
					return nil
				}
				refusal = c.primary.PublishPayloadGenerationWithInputWitness(t.Context(), first, 1, witness)
				if !errors.Is(refusal, storage.ErrPayloadInputChanged) || c.generations[first].attempt.state.Load() != sealed {
					t.Fatal("fixture did not seal then refuse", refusal)
				}
			} else {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				c.opts.faultHook = func(point string) error {
					if point == "payload_write" {
						cancel()
					}
					return nil
				}
				refusal = c.primary.PublishPayloadGeneration(ctx, first, 1)
				if !errors.Is(refusal, context.Canceled) || c.generations[first].attempt.state.Load() != failed {
					t.Fatal("fixture did not cancel S", refusal)
				}
			}
			c.opts.faultHook = nil
			failurePath := filepath.Join(c.root, "builds", digest([]byte(c.generations[first].record.Request.Operation)), "failure.json")
			if _, err := os.Stat(failurePath); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("older attempt has a durable failure", err)
			}
			second, raw, adopted, err := c.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
			checkContract(t, err)
			if second <= first || adopted {
				t.Fatal(second, adopted)
			}
			checkContract(t, raw.(*store).AddBatchChecked([]*graph.Node{node("R:new", "New", "R/new.go", "R", "go", graph.KindFunction)}, nil))
			checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), second, 2))
			root := c.root
			checkContract(t, c.Close())
			opened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, opened.Close()) }()
			third, handle, adopted, err := opened.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
			checkContract(t, err)
			if third <= second || handle == nil || adopted || handle.GetNode("R:new") != nil {
				t.Fatal("published newest sibling blocked fresh work", third, adopted)
			}
			if opened.primary.AtGenerationStore(second).GetNode("R:new") == nil {
				t.Fatal("ready sibling lost payload")
			}
			identity, err := payloadRequestIdentity(req)
			checkContract(t, err)
			// Reconstruct in both orders: directory ordering is not generation ordering.
			entries := []*generationEntry{opened.generations[first], opened.generations[second]}
			for _, order := range [][]*generationEntry{entries, {entries[1], entries[0]}} {
				opened.payloadBuilds = nil
				for _, entry := range order {
					checkContract(t, opened.loadPayloadRequest(entry))
				}
				if got := opened.payloadBuilds[identity]; got == nil || got.identity.id != second {
					t.Fatal("load order changed newest request")
				}
			}
		})
	}
}

func TestPayloadBeginNewestAbandonedSiblingKeepsRecoveryRefusal(t *testing.T) {
	c := newCatalog(t)
	req := fullPayloadRequest()
	first, raw, err := c.primary.BeginPayloadGenerationStore(t.Context(), req)
	checkContract(t, err)
	bad := node("R:bad", "Bad", "R/bad.go", "R", "go", graph.KindFunction)
	bad.Meta = map[string]any{"bad": make(chan int)}
	if err := raw.(*store).AddBatchChecked([]*graph.Node{bad}, nil); err == nil {
		t.Fatal("fixture did not fail durably")
	}
	attempt := c.generations[first].attempt
	if _, err := c.Seal(t.Context(), &baseBuild{Version: attempt.record.Request.Inputs.Version, Operation: attempt.record.Request.Operation, Store: attempt.payload, attempt: attempt}); err == nil || attempt.state.Load() != failed {
		t.Fatal("fixture did not mark the durable failed attempt", err)
	}
	second, raw, adopted, err := c.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
	checkContract(t, err)
	if second <= first || raw == nil || adopted {
		t.Fatal(second, adopted)
	}
	checkContract(t, raw.(*store).AddBatchChecked([]*graph.Node{node("R:private", "Private", "R/private.go", "R", "go", graph.KindFunction)}, nil))
	root := c.root
	if err := c.Close(); err == nil {
		t.Fatal("close hid old failed write")
	}
	opened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, opened.Close()) }()
	before, highWater := fileNames(t, root), opened.generationHighWater
	id, handle, adopted, err := opened.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
	wantKind(t, err, staleOwner)
	if !strings.Contains(err.Error(), "prior incarnation owns this attempt; explicit recovery/adoption is required") || errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal("abandoned writer looked like a catalog race", err)
	}
	if id != 0 || handle != nil || adopted || opened.generationHighWater != highWater || !reflect.DeepEqual(before, fileNames(t, root)) {
		t.Fatal("older failure hid abandoned newest writer")
	}
}
