//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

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
	if _, err := os.Stat(filepath.Join(c.root, "catalog", orphan.ProofDigest+".proof")); err != nil {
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
		for _, failure := range []string{"write", "corrupt"} {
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
				opened, err := openCatalog(c.root, catalogOptions{})
				checkContract(t, err)
				defer func() { checkContract(t, opened.Close()) }()
				dir := filepath.Join(c.root, "builds", digest([]byte(record.Request.Operation)))
				kind := corruptPayload
				if failure == "write" {
					// Loaded identity remains, but the missing parent makes marker creation fail.
					checkContract(t, os.Rename(dir, dir+".held"))
					defer func() { checkContract(t, os.Rename(dir+".held", dir)) }()
					kind = ioFailure
				} else {
					checkContract(t, writeSyncedJSON(filepath.Join(dir, "failure.json"), buildFailure{
						Format: catalogFormat - 1, Operation: record.Request.Operation, InputDigest: record.InputDigest,
					}))
				}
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

func TestPrivateRecordWriteFailureProcessHelper(t *testing.T) {
	if os.Getenv("PEBBLE_RECORD_WRITE_LIMIT") != "yes" {
		return
	}
	dir := t.TempDir()
	var limit syscall.Rlimit
	checkContract(t, syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit))
	checkContract(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 0, Max: limit.Max}))
	defer func() { checkContract(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit)) }()
	signal.Ignore(syscall.SIGXFSZ)
	defer signal.Reset(syscall.SIGXFSZ)
	for _, marker := range []string{"sealed.json", "failure.json"} {
		err := writeSyncedJSON(filepath.Join(dir, marker), struct{}{})
		var pathErr *os.PathError
		if !errors.Is(err, syscall.EFBIG) || !errors.As(err, &pathErr) || pathErr.Op != "write" || !strings.HasPrefix(filepath.Base(pathErr.Path), "."+marker+"-") {
			t.Fatalf("failure must follow CreateTemp at Write: %v", err)
		}
		entries, readErr := os.ReadDir(dir)
		checkContract(t, readErr)
		if len(entries) != 0 {
			t.Fatalf("failed %s write retained files: %v", marker, entries)
		}
	}
}

func TestPrivateRecordWriteFailureCleansTemp(t *testing.T) {
	executable, err := os.Executable()
	checkContract(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, executable, "-test.run=^TestPrivateRecordWriteFailureProcessHelper$")
	command.Env = append(os.Environ(), "PEBBLE_RECORD_WRITE_LIMIT=yes")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("isolated marker write failure: %v\n%s", err, output)
	}
}
