//go:build darwin || linux

package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestNativeCatalogPublicationAdmission(t *testing.T) {
	t.Run("cancelled unassigned and assigned guards", func(t *testing.T) {
		c := newCatalog(t)
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		request := requestFor(c, "cancel-unassigned", "one")
		lease := request.Expected.live
		if _, err := c.Begin(cancelled, request); !errors.Is(err, context.Canceled) {
			t.Fatal("cancelled begin", err)
		}
		if lease.snapshot != nil || len(c.native.live) != 0 {
			t.Fatal("cancelled begin retained an unassigned snapshot")
		}
		request = requestFor(c, "cancel-assigned", "one")
		build, err := c.Begin(t.Context(), request)
		checkContract(t, err)
		lease = build.attempt.baseline.Load()
		if _, err := c.Begin(cancelled, request); !errors.Is(err, context.Canceled) {
			t.Fatal("cancelled assigned request", err)
		}
		if lease == nil || lease.snapshot == nil || build.attempt.baseline.Load() != lease {
			t.Fatal("cancelled retry ended the existing build")
		}
	})
	for _, point := range []string{"manifest_write", "pointer_replace"} {
		t.Run("proof admission "+point, func(t *testing.T) {
			c := newCatalog(t)
			s, physical, work := contractCore(t, c, "R", "actor", "one")
			target := contractTarget(t, c, s, physical, []graph.ContractWork{work}, "payload")
			before := c.pointer
			c.opts.faultHook = func(name string) error {
				if name == point {
					return errors.New("injected native proof selection failure")
				}
				return nil
			}
			_, err := c.primary.PublishContractAttachmentsWithInputsContext(t.Context(), []storage.ContractAttachmentPublishTarget{target}, 1)
			if err == nil {
				t.Fatal("publication ignored injected fault")
			}
			if len(c.verifiedProofs) != 0 || len(c.attachmentProofs) != 0 || !reflect.DeepEqual(c.pointer, before) {
				t.Fatal("failed selection admitted proof verification or current state")
			}
			if point == "pointer_replace" && !c.native.uncertain.Load() {
				t.Fatal("indeterminate selection did not block new work")
			}
			c.opts.faultHook = nil
			checkContract(t, c.Recover(t.Context()))
			if point == "manifest_write" {
				if len(c.manifest.Attachments) != 0 {
					t.Fatal("pre-Sync failure retained a proof header")
				}
				return
			}
			if len(c.manifest.Attachments) != 1 || len(c.verifiedProofs) != 0 {
				t.Fatal("reopen lost the durable selection or eagerly verified its body")
			}
			for _, header := range c.manifest.Attachments {
				_, err = c.loadAttachmentProof(header)
				checkContract(t, err)
				if !c.attachmentProofVerified(header) {
					t.Fatal("lazy proof did not restore verification")
				}
			}
		})
	}
	t.Run("selection bookkeeping cannot clear native uncertainty", func(t *testing.T) {
		c := newCatalog(t)
		c.native.uncertain.Store(true)
		checkContract(t, c.installNativeSelection())
		wantKind(t, c.check("uncertain owner"), indeterminate)
		checkContract(t, c.Recover(t.Context()))
		checkContract(t, c.check("reopened owner"))
	})
	t.Run("oversize proof has no effect", func(t *testing.T) {
		c := newCatalog(t)
		target := publishProofFixture(t, c)
		header := c.manifest.Attachments[contractAttachmentKey(contractStateKey(target.Expected))]
		body, err := c.loadAttachmentProof(header)
		checkContract(t, err)
		bodyRaw, err := json.Marshal(body)
		checkContract(t, err)
		body = contractAttachmentRecord{}
		checkContract(t, json.Unmarshal(bodyRaw, &body))
		body.ProofDigest = ""
		body.Work[0].Scope.Causes = []string{""}
		raw, err := json.Marshal(attachmentProofObject{Format: catalogFormat, Record: summarizeAttachment(body)})
		checkContract(t, err)
		body.Work[0].Scope.Causes[0] = strings.Repeat("x", maxCatalogBytes+1-len(raw))
		beforeCounts, beforePointer := c.native.counts, c.pointer
		beforeVerified := len(c.verifiedProofs)
		_, _, err = c.prepareAttachmentProof(body)
		var failure *lifecycleError
		if !errors.As(err, &failure) || failure.Kind != resourceCap {
			t.Fatal("oversize proof did not use the resource-cap refusal", err)
		}
		if !reflect.DeepEqual(beforeCounts, c.native.counts) || !reflect.DeepEqual(c.pointer, beforePointer) || len(c.verifiedProofs) != beforeVerified {
			t.Fatal("oversize proof changed native state or verification")
		}
	})
}

func TestNativeCatalogClosedEnvelopeRefusals(t *testing.T) {
	for _, kind := range []string{"header", "result"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			header := c.native.header
			checkContract(t, c.Close())
			rows := nativeFixtureState(t, c.root)
			key := "h"
			if kind == "result" {
				key = "d/" + header.Result
			}
			var fields map[string]json.RawMessage
			checkContract(t, json.Unmarshal(rows[key], &fields))
			fields["unknown"] = json.RawMessage(`true`)
			raw, err := json.Marshal(fields)
			checkContract(t, err)
			nativeFixtureRaw(t, c.root, catalogPebbleChange{Key: key, Value: raw})
			before := nativeFixtureState(t, c.root)
			opened, err := openCatalog(c.root, catalogOptions{})
			if opened != nil {
				checkContract(t, opened.Close())
			}
			wantKind(t, err, corruptPayload)
			if !strings.Contains(err.Error(), "unknown field") || !reflect.DeepEqual(before, nativeFixtureState(t, c.root)) {
				t.Fatal("unknown native envelope field was accepted or reset", err)
			}
		})
	}
}

func TestNativeCatalogLivePublicationEndsOnReopen(t *testing.T) {
	c := newCatalog(t)
	first := startBuild(t, c, requestFor(c, "before-reopen", "V0"), "Before")
	candidate := sealBuild(t, c, first)
	prepared, err := c.Prepare(t.Context(), candidate, changesFor(first.Version))
	checkContract(t, err)
	lease := first.attempt.baseline.Load()
	if lease == nil || lease.snapshot == nil {
		t.Fatal("publication has no live baseline")
	}
	owner := c.native.owner
	checkContract(t, c.Recover(t.Context()))
	if c.native.owner == owner || lease.snapshot != nil || lease.ended == nil {
		t.Fatal("native reopen retained live publication permission")
	}
	before := catalogState(t, c)
	err = prepared.Publish(t.Context(), 1)
	wantKind(t, err, staleGuard)
	if !errors.Is(err, storage.ErrCatalogStaleGuard) || before != catalogState(t, c) {
		t.Fatal("ended publication changed selection", err)
	}
	second := startBuild(t, c, requestFor(c, "after-reopen", "V1"), "After")
	publishBuild(t, c, second, changesFor(second.Version))
	pin := mustPin(t, c)
	if pin.Reader.GetNode("R:a").Name != "After" {
		t.Fatal("fresh authority did not publish after reopen")
	}
}
