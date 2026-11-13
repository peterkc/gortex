//go:build darwin || linux

package store_pebble

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/zzet/gortex/internal/storage"
)

func TestAttachmentVerificationHistoryPrunedAtCommit(t *testing.T) {
	c := newCatalog(t)
	target := publishProofFixture(t, c)
	header := c.manifest.Attachments[contractAttachmentKey(contractStateKey(target.Expected))]
	record, err := c.loadAttachmentProof(header)
	checkContract(t, err)
	record.PublishedAt++
	record.ProofDigest = ""
	orphan, err := c.writeAttachmentProof(record)
	checkContract(t, err)
	if orphan.ProofDigest == header.ProofDigest || len(c.verifiedProofs) != 2 {
		t.Fatal("fixture did not retain a distinct orphan proof")
	}
	checkContract(t, c.UpsertRepositoryFamily(t.Context(), storage.RepositoryFamily{
		FamilyID: "prune", CommonDirIdentity: "prune", State: "present",
	}))
	if len(c.verifiedProofs) != 1 || !c.attachmentProofVerified(header) || c.attachmentProofVerified(attachmentReference(orphan)) {
		t.Fatal("commit retained orphan verification or lost selected proof")
	}
	if _, err := c.native.auxiliary("a/proof/" + orphan.ProofDigest); err != nil {
		t.Fatal("cache pruning removed immutable disk bytes", err)
	}
	got, _, err := c.primary.ContractAttachmentProofContext(t.Context(), contractStateKey(target.Expected))
	checkContract(t, err)
	if got.PayloadGeneration != target.Attachment.PayloadGeneration {
		t.Fatal("selected proof became unavailable")
	}
	checkContract(t, c.Close())
	opened, err := openCatalog(c.root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, opened.Close()) }()
	checkContract(t, opened.UpsertRepositoryFamily(t.Context(), storage.RepositoryFamily{
		FamilyID: "after-reopen", CommonDirIdentity: "after-reopen", State: "present",
	}))
	if len(opened.verifiedProofs) != 0 {
		t.Fatal("commit fabricated verification for an unread proof")
	}
}

func TestPriorAttemptErrorsNameCallerAndPreserveState(t *testing.T) {
	for _, caller := range []string{"payload", "claim"} {
		for _, failure := range []string{"corrupt"} {
			t.Run(caller+"/"+failure, func(t *testing.T) {
				c := newCatalog(t)
				var id int64
				var invoke func(*catalog) error
				operation := "begin payload generation"
				if caller == "payload" {
					var err error
					id, _, err = c.primary.BeginPayloadGenerationStore(t.Context(), fullPayloadRequest())
					checkContract(t, err)
					invoke = func(c *catalog) error {
						_, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), fullPayloadRequest())
						return err
					}
				} else {
					desire := nativeDesire(t, c)
					id = nativeDedicatedClaim(t, c, desire, "old", 0).GenerationID
					operation = "claim dedicated build"
					invoke = func(c *catalog) error {
						_, err := c.ClaimDedicatedBaseBuild(t.Context(), storage.ClaimDedicatedBaseBuildRequest{Desire: desire, AttemptToken: "new"})
						return err
					}
				}
				record := c.generations[id].record
				checkContract(t, c.Close())
				raw, err := json.Marshal(buildFailure{Format: catalogFormat - 1, Operation: record.Request.Operation, InputDigest: record.InputDigest})
				checkContract(t, err)
				nativeFixtureAuxiliary(t, c.root, catalogPebbleChange{Key: "a/failure/" + digest([]byte(record.Request.Operation)), Value: raw})
				opened, err := openCatalog(c.root, catalogOptions{})
				checkContract(t, err)
				defer func() { checkContract(t, opened.Close()) }()
				kind := corruptPayload
				before, files := opened.pointer, fileNames(t, opened.root)
				err = invoke(opened)
				wantKind(t, err, kind)
				var typed *lifecycleError
				if !errors.As(err, &typed) || typed.Operation != operation || opened.generationHighWater != id {
					t.Fatal("wrong caller or refused attempt allocated", err)
				}
				nativeUnchanged(t, opened, before, files)
			})
		}
	}
}
