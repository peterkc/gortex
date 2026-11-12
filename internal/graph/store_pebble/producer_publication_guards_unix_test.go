//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestCompletedSealKeepsSuccessWhenCancellationArrivesAtFinalSync(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "late-cancel", "V1"), "Complete")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.opts.faultHook = func(point string) error {
		if point == "inventory_parent_sync" {
			cancel()
		}
		return nil
	}
	candidate, err := c.Seal(ctx, b)
	checkContract(t, err)
	if candidate == nil || b.attempt.state.Load() != sealed {
		t.Fatal("completed seal was relabeled cancelled")
	}
	for _, name := range []string{"failure.json", "stopped.json"} {
		_, err := os.Stat(filepath.Join(c.root, "builds", digest([]byte(b.Operation)), name))
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal("late cancellation wrote terminal marker", name, err)
		}
	}
	c.opts.faultHook = nil
	p, err := c.Prepare(t.Context(), candidate, changesFor(b.Version))
	checkContract(t, err)
	checkContract(t, p.Publish(t.Context(), 1))
}

func TestProducerWithdrawalDuringSealRefusesFinishedCandidate(t *testing.T) {
	c := newCatalog(t)
	req := requestFor(c, "withdraw-during-seal", "V1")
	req.Inputs.RequiredProducers = []string{"required"}
	b := startBuild(t, c, req, "Candidate")
	checkContract(t, b.Store.(*store).SetProducerState(storage.ProducerCompleteness{Producer: "required", State: storage.ProducerStateComplete}))
	c.opts.faultHook = func(point string) error {
		if point == "payload_write" {
			c.opts.faultHook = nil
			return c.primary.WithdrawProducer(t.Context(), b.Store.(*store).ViewGeneration(), "required", "withdrawn while sealing")
		}
		return nil
	}
	candidate, err := c.Seal(t.Context(), b)
	if !errors.Is(err, storage.ErrPayloadGenerationIncomplete) || candidate != nil {
		t.Fatal("late producer withdrawal escaped seal check", err)
	}
	if b.attempt.result != nil {
		t.Fatal("failed seal retained eligible publication")
	}
}

type afterGateReleaseContext struct {
	context.Context
	gate  *writeGate
	armed bool
	after func()
}

func (c *afterGateReleaseContext) Err() error {
	if c.gate.TryLock() {
		c.gate.Unlock()
		if c.armed && c.after != nil {
			after := c.after
			c.after = nil
			after()
		}
	} else {
		c.armed = true
	}
	return c.Context.Err()
}

func TestAttachmentProducerRefusalPrecedesSealEffects(t *testing.T) {
	c := newCatalog(t)
	source, physical, work := contractCore(t, c, "R", "actor", "one")
	target := contractTarget(t, c, source, physical, []graph.ContractWork{work}, "payload")
	checkContract(t, c.primary.WithdrawProducer(t.Context(), target.Attachment.PayloadGeneration, "graph.contracts", "withdrawn"))
	before, files := catalogState(t, c), fileNames(t, c.root)
	_, err := c.primary.PublishContractAttachmentsWithInputsContext(t.Context(), []storage.ContractAttachmentPublishTarget{target}, 1)
	if !errors.Is(err, storage.ErrPayloadGenerationIncomplete) {
		t.Fatal("withdrawn producer admitted", err)
	}
	if before != catalogState(t, c) || !slices.Equal(files, fileNames(t, c.root)) {
		t.Fatal("early producer refusal performed seal effects")
	}
}

func TestAttachmentRechecksProducerAfterFirstValidation(t *testing.T) {
	c := newCatalog(t)
	source, physical, work := contractCore(t, c, "R", "actor", "one")
	target := contractTarget(t, c, source, physical, []graph.ContractWork{work}, "payload")
	reservation := c.generations[target.Attachment.PayloadGeneration].attempt.payload
	changed := false
	ctx := &afterGateReleaseContext{Context: t.Context(), gate: &c.identity.writeMu}
	ctx.after = func() {
		changed = true
		checkContract(t, reservation.SetProducerState(storage.ProducerCompleteness{Producer: "graph.contracts", State: storage.ProducerStateUnavailable, Reason: "changed after first validation"}))
	}
	before := c.pointer
	_, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1)
	if !changed || !errors.Is(err, storage.ErrPayloadGenerationIncomplete) {
		t.Fatal("late producer update escaped final guard", err)
	}
	if !reflect.DeepEqual(c.pointer, before) {
		t.Fatal("incomplete attachment changed publication")
	}
}
