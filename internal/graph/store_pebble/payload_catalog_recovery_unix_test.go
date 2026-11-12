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

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestNewestStoppedSealRestartsWithoutStorageFailure(t *testing.T) {
	for _, stop := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(stop.Error(), func(t *testing.T) {
			c := newCatalog(t)
			req := fullPayloadRequest()
			id, raw, err := c.primary.BeginPayloadGenerationStore(t.Context(), req)
			checkContract(t, err)
			ctx := &sealStopContext{Context: context.Background()}
			c.opts.faultHook = func(point string) error {
				if point == "payload_write" {
					ctx.stop = stop
				}
				return nil
			}
			err = raw.(*store).PublishPayloadGeneration(ctx, id, 1)
			if !errors.Is(err, stop) || raw.(*store).Err() != nil || len(c.primary.StorageFailures()) != 0 {
				t.Fatal("context stop became storage failure", err)
			}
			dir := filepath.Join(c.root, "builds", digest([]byte(c.generations[id].record.Request.Operation)))
			if _, err := os.Stat(filepath.Join(dir, "failure.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("context stop wrote failure marker", err)
			}
			var marker buildStop
			_, err = readJSON(filepath.Join(dir, "stopped.json"), &marker)
			checkContract(t, err)
			if marker.Operation != c.generations[id].record.Request.Operation || marker.InputDigest != c.generations[id].record.InputDigest || marker.Format != catalogFormat {
				t.Fatal("stop identity lost")
			}
			root := c.root
			checkContract(t, c.Close())
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			next, handle, adopted, err := reopened.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
			checkContract(t, err)
			if next <= id || handle == nil || adopted || len(reopened.primary.StorageFailures()) != 0 {
				t.Fatal("newest stopped attempt stranded replacement")
			}
			checkContract(t, handle.(*store).AddBatchChecked([]*graph.Node{node("R:new", "New", "R/new.go", "R", "go", graph.KindFunction)}, nil))
		})
	}
}

func TestNewestSealedRefusedAttemptRestartsAsRetainedOrphan(t *testing.T) {
	c := newCatalog(t)
	req := fullPayloadRequest()
	id, raw, err := c.primary.BeginPayloadGenerationStore(t.Context(), req)
	checkContract(t, err)
	checkContract(t, raw.(*store).AddBatchChecked([]*graph.Node{node("R:old", "Old", "R/old.go", "R", "go", graph.KindFunction)}, nil))
	witness, err := c.primary.CapturePayloadInputWitness(t.Context(), []int64{0})
	checkContract(t, err)
	c.opts.faultHook = func(point string) error {
		if point == "payload_write" {
			c.primary.AddNode(node("R:changed", "Changed", "R/change.go", "R", "go", graph.KindFunction))
		}
		return nil
	}
	err = raw.(*store).PublishPayloadGenerationWithInputWitness(t.Context(), id, 1, witness)
	if !errors.Is(err, storage.ErrPayloadInputChanged) || c.generations[id].attempt.state.Load() != sealed {
		t.Fatal("fixture did not seal then refuse", err)
	}
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	oldBeforeBegin, err := reopened.primary.AtManagedGenerationStore(id)
	checkContract(t, err)
	if oldBeforeBegin.GetNode("R:old") == nil {
		t.Fatal("orphan locator depends on Begin side effect")
	}
	next, handle, adopted, err := reopened.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
	checkContract(t, err)
	if next <= id || adopted || handle == nil || handle.GetNode("R:old") != nil {
		t.Fatal("sealed orphan transferred writer")
	}
	old, err := reopened.primary.AtManagedGenerationStore(id)
	checkContract(t, err)
	if old.GetNode("R:old").Name != "Old" {
		t.Fatal("old sealed orphan lost payload")
	}
	if err := old.(*store).AddBatchChecked(nil, nil); !errors.Is(err, storage.ErrPayloadGenerationSealed) {
		t.Fatal("orphan gained writer", err)
	}
	if _, ready := reopened.manifest.SealedGenerations[id]; ready || len(reopened.manifest.Routes) != 0 {
		t.Fatal("orphan was published")
	}
}

func TestNewestUnsealedAttemptStillRequiresRecovery(t *testing.T) {
	c := newCatalog(t)
	req := fullPayloadRequest()
	_, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), req)
	checkContract(t, err)
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	before, files := reopened.pointer, fileNames(t, root)
	id, handle, adopted, err := reopened.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
	if err == nil || !strings.Contains(err.Error(), "explicit recovery/adoption is required") || errors.Is(err, storage.ErrCatalogStaleGuard) || id != 0 || handle != nil || adopted {
		t.Fatal("unsealed writer ownership changed", err)
	}
	nativeUnchanged(t, reopened, before, files)
}

func TestAttemptMarkersRejectMismatchedIdentity(t *testing.T) {
	for _, kind := range []string{"stopped format", "stopped operation", "stopped digest", "stopped schema", "sealed identity"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			req := fullPayloadRequest()
			id, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), req)
			checkContract(t, err)
			record := c.generations[id].record
			dir := filepath.Join(c.root, "builds", digest([]byte(record.Request.Operation)))
			marker := buildStop{Format: catalogFormat, Operation: record.Request.Operation, InputDigest: record.InputDigest}
			switch kind {
			case "stopped format":
				marker.Format--
			case "stopped operation":
				marker.Operation = "wrong"
			case "stopped digest":
				marker.InputDigest = "wrong"
			}
			raw, err := json.Marshal(marker)
			checkContract(t, err)
			name := "stopped.json"
			if kind == "stopped schema" {
				raw = []byte(`{"unknown":true}`)
			}
			if kind == "sealed identity" {
				name = "sealed.json"
				raw = []byte(`{"generation":999}`)
			}
			checkContract(t, os.WriteFile(filepath.Join(dir, name), raw, 0600))
			root := c.root
			checkContract(t, c.Close())
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			before, files := reopened.pointer, fileNames(t, root)
			id, handle, _, err := reopened.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
			var typed *lifecycleError
			if err == nil || !errors.As(err, &typed) || typed.Kind != corruptPayload || id != 0 || handle != nil {
				t.Fatal("bad marker granted new attempt", err)
			}
			nativeUnchanged(t, reopened, before, files)
		})
	}
}

func TestAtomicFailureMarkersIgnoreTornTemporaryFiles(t *testing.T) {
	c := newCatalog(t)
	req := fullPayloadRequest()
	id, raw, err := c.primary.BeginPayloadGenerationStore(t.Context(), req)
	checkContract(t, err)
	b := c.generations[id].attempt
	if err := raw.(*store).AddBatchChecked([]*graph.Node{{ID: "R:bad", Kind: graph.KindFunction, Meta: map[string]any{"bad": make(chan int)}}}, nil); err == nil {
		t.Fatal("fixture failed to retain write error")
	}
	dir := filepath.Join(c.root, "builds", digest([]byte(b.record.Request.Operation)))
	var failure buildFailure
	_, err = readJSON(filepath.Join(dir, "failure.json"), &failure)
	checkContract(t, err)
	if failure.Operation != b.record.Request.Operation {
		t.Fatal("failure identity lost")
	}
	entries, err := os.ReadDir(dir)
	checkContract(t, err)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".failure.json-") {
			t.Fatal("successful failure marker left temporary bytes")
		}
	}
	// The existing failure remains idempotent; a wrong final record still refuses.
	checkContract(t, c.recordBuildFailure(b))
	root := c.root
	if err := c.Close(); err == nil {
		t.Fatal("close hid retained private write failure")
	}
	checkContract(t, os.WriteFile(filepath.Join(dir, ".failure.json-torn"), []byte(`{"format":`), 0600))
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	next, handle, _, err := reopened.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
	checkContract(t, err)
	if next <= id || handle == nil {
		t.Fatal("torn temporary failure stranded restart")
	}
}

func TestCatalogTransitionsKeepOnlyNewestNativeWitness(t *testing.T) {
	c := newCatalog(t)
	publishProofFixture(t, c)
	// A publication's caller-owned ID may share the native witness prefix.
	b := startBuild(t, c, requestFor(c, "catalog:caller-owned-publication", "new"), "New")
	publishBuild(t, c, b, changesFor(b.Version))
	publications := map[string]operationWitness{}
	for key, witness := range c.manifest.Operations {
		if !witness.CatalogTransition {
			publications[key] = witness
		}
	}
	f := storage.RepositoryFamily{FamilyID: "F", CommonDirIdentity: "common", State: "present"}
	for i := range 32 {
		f.LastSeen = int64(i)
		checkContract(t, c.UpsertRepositoryFamily(t.Context(), f))
		native := 0
		for key, witness := range c.manifest.Operations {
			if witness.CatalogTransition {
				native++
			} else if !reflect.DeepEqual(witness, publications[key]) {
				t.Fatal("catalog pruned or changed publication witness")
			}
		}
		if native != 1 || len(c.manifest.Operations) != len(publications)+1 || !c.pointer.Witness.CatalogTransition {
			t.Fatal("unbounded native witness history")
		}
	}
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	if len(reopened.manifest.Operations) != len(publications)+1 {
		t.Fatal("reopen lost bounded witness set")
	}
}

func TestPrimarySelectionMatchesSQLiteRefusalOrder(t *testing.T) {
	c := newCatalog(t)
	f, _, g := nativeCatalogFixture(t, c)
	for _, kind := range []string{"missing stale epoch", "foreign stale epoch", "closing stale epoch", "missing current epoch"} {
		t.Run(kind, func(t *testing.T) {
			request := storage.SetPrimaryDedicatedGraphRequest{FamilyID: f.FamilyID, GraphID: g.GraphID, ExpectedPrimaryEpoch: f.PrimaryEpoch + 1}
			want := storage.ErrCatalogStaleGuard
			switch kind {
			case "missing stale epoch":
				request.GraphID = "missing"
			case "foreign stale epoch":
				request.FamilyID = "missing-family"
			case "closing stale epoch":
				closing := g
				closing.State = storage.DedicatedGraphClosing
				checkContract(t, c.UpsertDedicatedGraph(t.Context(), closing))
				want = storage.ErrCatalogGraphClosing
			case "missing current epoch":
				request.GraphID = "missing"
				request.ExpectedPrimaryEpoch = f.PrimaryEpoch
				want = storage.ErrCatalogNotFound
			}
			before, files := c.pointer, fileNames(t, c.root)
			if err := c.SetPrimaryDedicatedGraph(t.Context(), request); !errors.Is(err, want) {
				t.Fatalf("%s=%v want %v", kind, err, want)
			}
			nativeUnchanged(t, c, before, files)
		})
	}
}

func TestNativeRecordReaderRefusesTrailingData(t *testing.T) {
	for _, tail := range []string{" {}", " true", " x", " \n\t"} {
		m := emptyManifest()
		key := nativeCatalogKey("family", "F")
		raw := []byte(`{"FamilyID":"F","CommonDirIdentity":"common","State":"present"}` + tail)
		m.Records[key] = catalogRecord{Revision: 1, Fingerprint: digest(raw), Value: raw}
		_, found, err := nativeCatalogRead[storage.RepositoryFamily](m, key)
		if tail == " \n\t" {
			checkContract(t, err)
			if !found {
				t.Fatal("whitespace tail lost value")
			}
		} else if err == nil || found {
			t.Fatal("trailing native record accepted")
		}
	}
}

func TestTornAttemptMarkerTempsGrantNoRestartAuthority(t *testing.T) {
	c := newCatalog(t)
	req := fullPayloadRequest()
	id, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), req)
	checkContract(t, err)
	dir := filepath.Join(c.root, "builds", digest([]byte(c.generations[id].record.Request.Operation)))
	root := c.root
	checkContract(t, c.Close())
	for _, name := range []string{".failure.json-torn", ".stopped.json-torn", ".sealed.json-torn"} {
		checkContract(t, os.WriteFile(filepath.Join(dir, name), []byte(`{"format":`), 0600))
	}
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	before, files := reopened.pointer, fileNames(t, root)
	next, handle, _, err := reopened.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
	if err == nil || !strings.Contains(err.Error(), "explicit recovery/adoption is required") || next != 0 || handle != nil {
		t.Fatal("torn temp granted or corrupted attempt authority", err)
	}
	nativeUnchanged(t, reopened, before, files)
}
