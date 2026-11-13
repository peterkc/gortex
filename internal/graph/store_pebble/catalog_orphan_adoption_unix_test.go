//go:build darwin || linux

package store_pebble

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestSealedOrphanNeedsExplicitAdoptionInNewProcess(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "orphan", "V1"), "Orphan")
	sealBuild(t, c, b)
	root := c.root
	checkContract(t, c.Close())
	recoveryProcess(t, root, "orphan-adopt", "")
	recoveryProcess(t, root, "orphan-inspect", "")
}

func runOrphanRecoveryProcess(t *testing.T, c *catalog, mode string) {
	t.Helper()
	var record attemptRecord
	_, err := c.readMetadata("attempt", digest([]byte("orphan")), &record)
	checkContract(t, err)
	var locator sealedReference
	_, err = c.readMetadata("sealed", digest([]byte("orphan")), &locator)
	checkContract(t, err)
	if len(c.manifest.Routes) != 0 || len(c.manifest.Versions) != 0 {
		t.Fatal("orphan auto-published")
	}
	if mode == "orphan-adopt" || mode == "orphan-adopt-interrupt" {
		if len(c.manifest.SealedGenerations) != 0 {
			t.Fatal("open silently adopted orphan")
		}
		checkContract(t, c.Adopt(t.Context(), record.Request, locator, catalogGuard{Owner: c.native.owner, Manifest: c.pointer.Active, Records: map[string]recordGuard{}}))
	}
	if mode == "orphan-complete" {
		if len(c.manifest.SealedGenerations) == 0 {
			checkContract(t, c.Adopt(t.Context(), record.Request, locator, catalogGuard{Owner: c.native.owner, Manifest: c.pointer.Active, Records: map[string]recordGuard{}}))
		}
		claims := 0
		for key := range c.manifest.Records {
			if strings.HasPrefix(key, nativeCatalogPrefix+"recovered-generation/") {
				claims++
			}
		}
		if claims != 1 || c.manifest.Epoch != 1 || len(c.manifest.SealedGenerations) != 1 {
			t.Fatal("interrupted adoption admitted more than one claim", claims, c.manifest.Epoch)
		}
	}
	if c.manifest.SealedGenerations[locator.Generation] != locator {
		t.Fatal("explicit adoption omitted SealedGenerations locator")
	}
	handle, err := c.primary.AtManagedGenerationStore(locator.Generation)
	checkContract(t, err)
	if handle.GetNode("R:a").Name != "Orphan" {
		t.Fatal("adopted locator lost bytes")
	}
	wantKind(t, handle.(*store).AddBatchChecked(nil, nil), staleOwner)
	_, err = c.Open(t.Context(), "checkout-A")
	wantKind(t, err, corruptPayload) // no route was selected by adoption
	before, files := catalogState(t, c), fileNames(t, c.root)
	checkContract(t, c.Adopt(t.Context(), record.Request, locator, catalogGuard{Records: map[string]recordGuard{}}))
	if before != catalogState(t, c) || !slices.Equal(files, fileNames(t, c.root)) {
		t.Fatal("adoption replay wrote another claim")
	}
	if len(c.manifest.Routes) != 0 || len(c.manifest.Versions) != 0 {
		t.Fatal("adoption selected a route")
	}
}

func TestSealedOrphanAdoptionRefusalsPreserveState(t *testing.T) {
	for _, name := range []string{"live-owner", "inputs", "locator", "missing-file", "stale-guard", "earlier-owner", "fence", "failure", "cancelled"} {
		t.Run(name, func(t *testing.T) {
			c := newCatalog(t)
			req := requestFor(c, "orphan", "V1")
			b := startBuild(t, c, req, "Orphan")
			locator := sealBuild(t, c, b).reference
			if name != "live-owner" {
				root := c.root
				checkContract(t, c.Close())
				var err error
				c, err = openCatalog(root, catalogOptions{})
				checkContract(t, err)
				defer func() { checkContract(t, c.Close()) }()
			}
			expected := catalogGuard{Owner: c.native.owner, Manifest: c.pointer.Active, Records: map[string]recordGuard{}}
			kind := staleOwner
			ctx := t.Context()
			switch name {
			case "inputs":
				req.Inputs.SourceManifest = "changed"
				kind = invalidInput
			case "locator":
				locator.Seal = strings.Repeat("a", 64)
				kind = invalidInput
			case "missing-file":
				checkContract(t, os.Remove(filepath.Join(c.root, "objects", locator.Seal, "seal.json")))
				kind = corruptPayload
			case "stale-guard":
				expected.Manifest = strings.Repeat("a", 64)
				kind = staleGuard
			case "earlier-owner":
				expected.Owner = req.Expected.Owner
				kind = staleGuard
			case "fence":
				c.manifest.CleanupFences[locator.Version.key()] = "retiring"
				kind = staleGuard
			case "failure":
				raw, err := json.Marshal(buildFailure{Format: catalogFormat, Operation: req.Operation, InputDigest: locator.InputDigest})
				checkContract(t, err)
				checkContract(t, c.writeMetadata(t.Context(), []catalogPebbleChange{{Key: "a/failure/" + digest([]byte(req.Operation)), Value: raw}}))
			case "cancelled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
				kind = cancelled
			}
			before, files := catalogState(t, c), fileNames(t, c.root)
			wantKind(t, c.Adopt(ctx, req, locator, expected), kind)
			if before != catalogState(t, c) || !slices.Equal(files, fileNames(t, c.root)) {
				t.Fatal("refused adoption changed state/files")
			}
		})
	}
}

func TestRecoveredClaimRefusesWrongLocatorAndOwner(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "orphan", "V1"), "Orphan")
	locator := sealBuild(t, c, b).reference
	for _, name := range []string{"zero", "locator", "incarnation", "token"} {
		t.Run(name, func(t *testing.T) {
			m := cloneManifest(c.manifest)
			m.Epoch = 1
			m.GenerationHighWater = c.generationHighWater
			m.SealedGenerations[locator.Generation] = locator
			claim := recoveredGenerationClaim{Reference: locator, Incarnation: "owner", OwnerToken: "token"}
			switch name {
			case "zero":
				claim.Reference = sealedReference{}
			case "locator":
				claim.Reference.Seal = strings.Repeat("a", 64)
			case "incarnation":
				claim.Incarnation = ""
			case "token":
				claim.OwnerToken = ""
			}
			checkContract(t, nativeCatalogPut(&m, nativeCatalogKey("recovered-generation", "1"), claim))
			if validateManifest(m) == nil {
				t.Fatal("invalid recovered claim accepted")
			}
		})
	}
}

func TestRecoveredSealedLocatorEnablesExplicitDedicatedAdoption(t *testing.T) {
	c := newCatalog(t)
	desire := nativeDesire(t, c)
	claim := nativeDedicatedClaim(t, c, desire, "orphan-dedicated", 0)
	attempt := c.generations[claim.GenerationID].attempt
	b := &baseBuild{Operation: attempt.record.Request.Operation, Version: attempt.record.Request.Inputs.Version, Store: attempt.payload, attempt: attempt}
	checkContract(t, attempt.payload.AddBatchChecked([]*graph.Node{node("R:orphan", "Orphan", "a.go", "R", "go", graph.KindFunction)}, nil))
	candidate := sealBuild(t, c, b)
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	_, err = reopened.AdoptDedicatedBaseGeneration(t.Context(), storage.AdoptDedicatedBaseGenerationRequest{Claim: claim})
	if err == nil {
		t.Fatal("unpublished orphan was directly eligible")
	}
	before, err := os.ReadFile(filepath.Join(root, "objects", candidate.reference.Seal, "seal.json"))
	checkContract(t, err)
	checkContract(t, reopened.Adopt(t.Context(), attempt.record.Request, candidate.reference, catalogGuard{Owner: reopened.native.owner, Manifest: reopened.pointer.Active, Records: map[string]recordGuard{}}))
	adoption := nativeAdoptClaim(t, reopened, claim)
	if adoption.GenerationID != claim.GenerationID {
		t.Fatal("dedicated adoption changed physical locator")
	}
	generation, found, err := reopened.GetViewGeneration(t.Context(), claim.GenerationID)
	checkContract(t, err)
	if !found || generation.State != storage.ViewGenerationReady {
		t.Fatal("recovered locator was not marked ready")
	}
	after, err := os.ReadFile(filepath.Join(root, "objects", candidate.reference.Seal, "seal.json"))
	checkContract(t, err)
	if string(before) != string(after) {
		t.Fatal("adoption rewrote sealed payload")
	}
}

func TestOrphanAdoptionCrashAdmitsOnceInNewProcess(t *testing.T) {
	for _, point := range []string{"manifest_rename", "pointer_replace"} {
		t.Run(point, func(t *testing.T) {
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, "orphan", "V1"), "Orphan")
			sealBuild(t, c, b)
			root := c.root
			checkContract(t, c.Close())
			recoveryProcess(t, root, "orphan-adopt-interrupt", point)
			recoveryProcess(t, root, "orphan-complete", point)
			recoveryProcess(t, root, "orphan-inspect", point)
		})
	}
}
