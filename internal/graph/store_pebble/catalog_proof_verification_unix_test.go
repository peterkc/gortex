//go:build darwin || linux

package store_pebble

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestCachedAttachmentProofRestoresVerificationAfterHistoryInstall(t *testing.T) {
	c := newCatalog(t)
	source, state, work := contractCore(t, c, "R", "actor", "input")
	base, prepared := baseReplacementForAttachment(t, c, state)
	target := contractTarget(t, c, source, state, []graph.ContractWork{work}, "proof-window")
	manifestWrites := 0
	pruned := false
	c.opts.faultHook = func(point string) error {
		if point != "manifest_write" {
			return nil
		}
		manifestWrites++
		if manifestWrites != 2 {
			return nil
		}
		// The proof is durable and remembered, but the current manifest is
		// still the predecessor. Exercise the same history install Recover
		// can run in the preceding unlocked proof-write window.
		entries, err := os.ReadDir(filepath.Join(c.root, "catalog"))
		checkContract(t, err)
		var header contractAttachmentRecord
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".proof") {
				continue
			}
			key := strings.TrimSuffix(entry.Name(), ".proof")
			record, err := readAttachmentProofFile(filepath.Join(c.root, "catalog", entry.Name()), key)
			checkContract(t, err)
			header = attachmentReference(record)
		}
		if header.ProofDigest == "" || !c.attachmentProofVerified(header) {
			t.Fatal("fixture did not write an authenticated proof before its manifest")
		}
		_, err = c.loadAttachmentProof(header)
		checkContract(t, err)
		c.installContractHistory()
		if c.attachmentProofVerified(header) || c.attachmentProofs[header.ProofDigest].ProofDigest != header.ProofDigest {
			t.Fatal("fixture did not prune verification while retaining the body")
		}
		pruned = true
		return nil
	}
	result, err := c.primary.PublishContractAttachmentsWithInputsContext(t.Context(), []storage.ContractAttachmentPublishTarget{target}, 2)
	c.opts.faultHook = nil
	checkContract(t, err)
	if !pruned || len(result) != 1 || result[0].PayloadGeneration != target.Attachment.PayloadGeneration {
		t.Fatal("attachment did not complete after the interleaved install", result)
	}
	header := c.manifest.Attachments[contractAttachmentKey(contractStateKey(target.Expected))]
	if c.attachmentProofVerified(header) {
		t.Fatal("manifest installation invented missing verification")
	}
	checkContract(t, prepared.Publish(t.Context(), 3))
	if !c.attachmentProofVerified(header) {
		t.Fatal("successful cached read did not restore its authenticated header")
	}
	pin, err := c.Open(t.Context(), "R")
	checkContract(t, err)
	defer func() { checkContract(t, pin.Release()) }()
	if pin.Reader.(*store).ViewGeneration() != base.Store.(*store).ViewGeneration() || pin.Reader.GetNode("R:new") == nil {
		t.Fatal("closed attachment-only publication did not select the new base")
	}
	if got, err := c.primary.GetContractAttachmentContext(t.Context(), contractStateKey(target.Expected)); err != nil || got.PayloadGeneration != target.Attachment.PayloadGeneration {
		t.Fatal("base publication lost the attachment", got, err)
	}
}

func TestAttachmentProofCachedAndFlightResultsVerifyOnlyExactSuccess(t *testing.T) {
	for _, path := range []string{"cache", "flight"} {
		for _, outcome := range []string{"success", "mismatch", "error"} {
			if path == "cache" && outcome == "error" {
				continue // A cached body is installed only after successful validation.
			}
			t.Run(path+"/"+outcome, func(t *testing.T) {
				c := newCatalog(t)
				target := publishProofFixture(t, c)
				header := c.manifest.Attachments[contractAttachmentKey(contractStateKey(target.Expected))]
				record, err := c.loadAttachmentProof(header)
				checkContract(t, err)
				c.verifiedProofs = nil
				if path == "flight" {
					c.attachmentProofs = nil
					flight := &attachmentProofFlight{done: make(chan struct{}), record: record}
					if outcome == "error" {
						flight.err = storage.ErrCatalogNotFound
					}
					close(flight.done)
					c.proofFlights = map[string]*attachmentProofFlight{header.ProofDigest: flight}
				}
				requested := header
				if outcome == "mismatch" {
					requested.PublishedAt++
				}
				_, err = c.loadAttachmentProof(requested)
				if outcome == "success" {
					checkContract(t, err)
					if !c.attachmentProofVerified(header) {
						t.Fatal("validated body lost verification")
					}
				} else {
					if err == nil || len(c.verifiedProofs) != 0 {
						t.Fatal("refused body granted verification", err)
					}
					if outcome == "error" && !errors.Is(err, storage.ErrCatalogNotFound) {
						t.Fatal("flight lost its original error", err)
					}
				}
			})
		}
	}
}
