//go:build darwin || linux

package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestIncompletePrivateAttemptDoesNotDisableReadyCatalog(t *testing.T) {
	for _, contents := range []string{"", `{"generation":`, `{"generation":1,`} {
		t.Run(contents, func(t *testing.T) {
			c := newCatalog(t)
			ctx := context.Background()
			b := startBuild(t, c, requestFor(c, "ready", "V1"), "Ready")
			publishBuild(t, c, b, changesFor(b.Version))
			req := requestFor(c, "interrupted", "V2")
			root := c.root
			checkContract(t, c.Close())
			dir := filepath.Join(root, "builds", digest([]byte(req.Operation)))
			checkContract(t, os.MkdirAll(dir, 0700))
			checkContract(t, os.WriteFile(filepath.Join(dir, "attempt.json"), []byte(contents), 0600))
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			pin, err := reopened.Open(ctx, "checkout-A")
			checkContract(t, err)
			if pin.Reader.GetNode("R:a").Name != "Ready" {
				t.Fatal("torn private bytes replaced ready route")
			}
			checkContract(t, pin.Release())
			if _, err = reopened.Begin(ctx, req); !errors.Is(err, errIncompleteAttempt) || !strings.Contains(err.Error(), "incomplete private attempt record") {
				t.Fatalf("incomplete reuse=%v", err)
			}
			if _, err = reopened.Begin(ctx, requestFor(reopened, "unrelated", "V3")); err != nil {
				t.Fatalf("unrelated build refused: %v", err)
			}
		})
	}
}
func TestPrivateAttemptRecordUsesAtomicFinalName(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	req := requestFor(c, "atomic-record", "V1")
	dir := filepath.Join(c.root, "builds", digest([]byte(req.Operation)))
	checkContract(t, os.MkdirAll(dir, 0700))
	// A destination directory makes rename fail after writing the temp file.
	// An in-place final writer instead fails before producing any temp file.
	checkContract(t, os.Mkdir(filepath.Join(dir, "attempt.json"), 0700))
	record := attemptRecord{Format: catalogFormat, Generation: 1, Request: req}
	if err := writeAttemptRecord(dir, record); err == nil {
		t.Fatal("renamed over a directory")
	}
	entries, err := os.ReadDir(dir)
	checkContract(t, err)
	temporary := false
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".attempt-") {
			temporary = true
			raw, e := os.ReadFile(filepath.Join(dir, entry.Name()))
			checkContract(t, e)
			if !json.Valid(raw) {
				t.Fatal("temporary record incomplete before rename")
			}
		}
	}
	if !temporary {
		t.Fatal("attempt final name was written in place")
	}
	checkContract(t, os.Remove(filepath.Join(dir, "attempt.json")))
	checkContract(t, os.WriteFile(filepath.Join(dir, ".attempt-torn"), []byte(`{"generation":`), 0600))
	b, err := c.Begin(ctx, req)
	checkContract(t, err)
	var stored attemptRecord
	_, err = readJSON(filepath.Join(dir, "attempt.json"), &stored)
	checkContract(t, err)
	if stored.Generation != b.Store.(*store).ViewGeneration() || stored.Request.Operation != req.Operation {
		t.Fatal("atomic attempt identity missing")
	}
}
func TestBorrowLookupRefusalDoesNotPoisonPrimary(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	ready := startBuild(t, c, requestFor(c, "ready", "V1"), "Ready")
	publishBuild(t, c, ready, changesFor(ready.Version))
	orphan := startBuild(t, c, requestFor(c, "orphan", "V2"), "Private")
	staleID := orphan.Store.(*store).ViewGeneration()
	readyID := ready.Store.(*store).ViewGeneration()
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	if reopened.primary.AtGenerationStore(staleID) != nil || reopened.primary.Err() != nil {
		t.Fatal("stale borrow retained a write failure")
	}
	reopened.uncertain = true
	if reopened.primary.AtGenerationStore(readyID) != nil || reopened.primary.Err() != nil {
		t.Fatal("uncertain borrow retained a write failure")
	}
	primary := reopened.primary.AtGenerationStore(0)
	if primary == nil || !reopened.primary.SharesSymbolSearchCore(primary) {
		t.Fatal("uncertainty gated primary identity")
	}
	checkContract(t, reopened.Recover(ctx))
	checkContract(t, reopened.primary.AddBatchChecked([]*graph.Node{node("R:after", "After", "R/after.go", "R", "go", graph.KindFunction)}, nil))
	if primary.GetNode("R:after") == nil || reopened.primary.Err() != nil {
		t.Fatal("recovered primary writer remained poisoned")
	}
}
func TestBorrowAfterSealSelectsImmutableCopy(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "sealed-copy", "V1"), "Sealed")
	id := b.Store.(*store).ViewGeneration()
	sealBuild(t, c, b)
	checkContract(t, b.attempt.payload.db.Delete(logicalKey("R:a"), pebble.Sync))
	borrowed := c.primary.AtGenerationStore(id)
	if borrowed == nil || borrowed.GetNode("R:a") == nil || borrowed.GetNode("R:a").Name != "Sealed" {
		t.Fatal("borrow selected stale mutable private bytes after seal")
	}
}
func TestGenerationManifestHighWaterSurvivesWithoutAttemptRows(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "highwater", "V1"), "One")
	c.generationHighWater = 99
	publishBuild(t, c, b, changesFor(b.Version))
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	next, err := reopened.Begin(context.Background(), requestFor(reopened, "new-id", "V2"))
	checkContract(t, err)
	if next.Store.(*store).ViewGeneration() != 100 {
		t.Fatalf("lost manifest high-water: %d", next.Store.(*store).ViewGeneration())
	}
}
func TestGenerationDirectoryAndFormatOneRefuse(t *testing.T) {
	for _, kind := range []string{"non-directory", "format-one"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			root := c.root
			checkContract(t, c.Close())
			if kind == "non-directory" {
				checkContract(t, os.WriteFile(filepath.Join(root, "builds", "intruder"), []byte("data"), 0600))
			} else {
				pointer := currentPointer{Format: 1}
				pointer.Checksum = pointerChecksum(pointer)
				raw, err := json.Marshal(pointer)
				checkContract(t, err)
				checkContract(t, os.WriteFile(filepath.Join(root, "current"), raw, 0600))
			}
			reopened, err := openCatalog(root, catalogOptions{})
			if err == nil {
				checkContract(t, reopened.Close())
				t.Fatal("unsupported generation input opened")
			}
			if kind == "format-one" {
				wantKind(t, err, unsupported)
			} else {
				wantKind(t, err, corruptPayload)
			}
		})
	}
}
func TestBuildRejectsInvalidUTF8BeforeCreatingWork(t *testing.T) {
	c := newCatalog(t)
	bad := string([]byte{0xff})
	before := fileNames(t, c.root)
	changes := map[string]func(*baseBuildRequest){
		"operation": func(r *baseBuildRequest) { r.Operation = bad }, "version": func(r *baseBuildRequest) { r.Inputs.Version.View = bad }, "source": func(r *baseBuildRequest) { r.Inputs.SourceManifest = bad },
		"fingerprint-key": func(r *baseBuildRequest) { r.Inputs.Fingerprints = map[string]string{bad: "value"} }, "recipe": func(r *baseBuildRequest) { r.Inputs.ExtractorRecipes = map[string]string{"go": bad} },
		"dependency": func(r *baseBuildRequest) {
			r.Inputs.Dependencies = map[string]versionRef{"dep": {Repository: bad, View: "v", Version: "x"}}
		}, "producer": func(r *baseBuildRequest) { r.Inputs.RequiredProducers = []string{bad} },
		"guard": func(r *baseBuildRequest) { r.Expected.Records = map[string]recordGuard{bad: {}} }, "contract-state": func(r *baseBuildRequest) {
			r.Inputs.ContractInputs = []graph.ContractInputState{{RepoPrefix: bad, InputVersion: "v", InputFingerprint: "f", Accepted: true}}
		},
		"witness": func(r *baseBuildRequest) {
			r.Inputs.ContractWitnesses = []graph.ContractInputWitness{{State: graph.ContractInputState{RepoPrefix: bad}}}
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			req := requestFor(c, "invalid-"+name, "V1")
			change(&req)
			if _, err := c.Begin(context.Background(), req); !errors.Is(err, storage.ErrCatalogInvalidValue) {
				t.Fatalf("invalid UTF8=%v", err)
			}
			if !reflect.DeepEqual(before, fileNames(t, c.root)) {
				t.Fatal("invalid text created work")
			}
		})
	}
	req := requestFor(c, "unicode-你好", "V1")
	if _, err := c.Begin(context.Background(), req); err != nil {
		t.Fatal(err)
	}
}
