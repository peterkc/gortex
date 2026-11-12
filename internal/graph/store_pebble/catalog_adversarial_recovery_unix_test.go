//go:build darwin || linux

package store_pebble

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestUnselectedRecoveryDamageRefusesByNameWithoutBlockingOpen(t *testing.T) {
	for _, name := range []string{"truncated-seal", "wrong-format-seal", "inventory-escape", "object-symlink", "missing-graph"} {
		t.Run(name, func(t *testing.T) {
			c := newCatalog(t)
			initial := startBuild(t, c, requestFor(c, "initial", "V0"), "Before")
			publishBuild(t, c, initial, changesFor(initial.Version))
			req := requestFor(c, "candidate", "V1")
			b := startBuild(t, c, req, "Candidate")
			locator := sealBuild(t, c, b).reference
			root := c.root
			checkContract(t, c.Close())
			dir := filepath.Join(root, "objects", locator.Seal)
			switch name {
			case "truncated-seal":
				checkContract(t, os.WriteFile(filepath.Join(dir, "seal.json"), []byte(`{"format":`), 0600))
			case "missing-graph":
				checkContract(t, os.RemoveAll(filepath.Join(dir, "graph")))
			case "object-symlink":
				outside := filepath.Join(t.TempDir(), "outside")
				checkContract(t, os.Rename(dir, outside))
				if err := os.Symlink(outside, dir); err != nil {
					t.Skipf("symlink fixture unavailable: %v", err)
				}
			case "wrong-format-seal", "inventory-escape":
				var seal baseSeal
				_, err := readJSON(filepath.Join(dir, "seal.json"), &seal)
				checkContract(t, err)
				if name == "wrong-format-seal" {
					seal.Format--
				} else {
					seal.Files[0].Path = "graph/../../outside"
				}
				raw, err := json.Marshal(seal)
				checkContract(t, err)
				checkContract(t, os.WriteFile(filepath.Join(dir, "seal.json"), raw, 0600))
				locator.Seal = digest(raw)
				checkContract(t, os.Rename(dir, filepath.Join(root, "objects", locator.Seal)))
				marker := filepath.Join(root, "builds", digest([]byte(req.Operation)), "sealed.json")
				checkContract(t, os.Remove(marker))
				checkContract(t, writeSyncedJSON(marker, locator))
			}
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			before, files := catalogState(t, reopened), fileNames(t, root)
			err = reopened.Adopt(t.Context(), req, locator, catalogGuard{Manifest: reopened.pointer.Active, Records: map[string]recordGuard{}})
			kind := corruptPayload
			if name == "wrong-format-seal" {
				kind = unsupported
			}
			wantKind(t, err, kind)
			switch name {
			case "object-symlink":
				if !strings.Contains(err.Error(), "symlink") {
					t.Fatal("unnamed escape refusal", err)
				}
			case "inventory-escape":
				if !strings.Contains(err.Error(), "invalid sealed inventory") {
					t.Fatal("unnamed inventory refusal", err)
				}
			}
			if before != catalogState(t, reopened) || !slices.Equal(files, fileNames(t, root)) {
				t.Fatal("refused candidate changed catalog files")
			}
			pin, err := reopened.Open(t.Context(), "checkout-A")
			checkContract(t, err)
			if pin.Reader.GetNode("R:a").Name != "Before" {
				t.Fatal("candidate damage changed earlier state")
			}
			checkContract(t, pin.Release())
			next := startBuild(t, reopened, requestFor(reopened, "next", "V2"), "Next")
			publishBuild(t, reopened, next, changesFor(next.Version))
		})
	}
}

func TestTornUnselectedObjectsDoNotBlockEarlierPublication(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "initial", "V0"), "Before")
	publishBuild(t, c, b, changesFor(b.Version))
	root := c.root
	checkContract(t, c.Close())
	for _, name := range []string{".pointer-torn", "catalog/.manifest-torn", "catalog/" + strings.Repeat("a", 64) + ".json", "catalog/.proof-torn", "catalog/" + strings.Repeat("b", 64) + ".proof", "builds/.attempt-unselected/.attempt-torn"} {
		path := filepath.Join(root, filepath.FromSlash(name))
		checkContract(t, os.MkdirAll(filepath.Dir(path), 0700))
		checkContract(t, os.WriteFile(path, []byte(`{"format":`), 0600))
	}
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	pin, err := reopened.Open(t.Context(), "checkout-A")
	checkContract(t, err)
	if pin.Reader.GetNode("R:a").Name != "Before" {
		t.Fatal("unselected file entered route")
	}
	checkContract(t, pin.Release())
	next := startBuild(t, reopened, requestFor(reopened, "next", "V1"), "Next")
	publishBuild(t, reopened, next, changesFor(next.Version))
}

func TestMissingOrEscapingProofRefusesLazilyAndKeepsEarlierState(t *testing.T) {
	for _, name := range []string{"missing", "symlink"} {
		t.Run(name, func(t *testing.T) {
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, "initial", "V0"), "Before")
			publishBuild(t, c, b, changesFor(b.Version))
			target := publishProofFixture(t, c)
			var reference contractAttachmentRecord
			for _, value := range c.manifest.Attachments {
				reference = value
			}
			proof := filepath.Join(c.root, "catalog", reference.ProofDigest+".proof")
			root := c.root
			checkContract(t, c.Close())
			if name == "missing" {
				checkContract(t, os.Remove(proof))
			} else {
				outside := filepath.Join(t.TempDir(), "proof")
				checkContract(t, os.Rename(proof, outside))
				if err := os.Symlink(outside, proof); err != nil {
					t.Skipf("symlink fixture unavailable: %v", err)
				}
			}
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			if len(reopened.attachmentProofs) != 0 {
				t.Fatal("open eagerly hydrated proof")
			}
			before, files := catalogState(t, reopened), fileNames(t, root)
			_, _, err = reopened.primary.ContractAttachmentProofContext(t.Context(), contractStateKey(target.Expected))
			wantKind(t, err, corruptPayload)
			if before != catalogState(t, reopened) || !slices.Equal(files, fileNames(t, root)) {
				t.Fatal("proof refusal changed catalog")
			}
			pin, err := reopened.Open(t.Context(), "checkout-A")
			checkContract(t, err)
			if pin.Reader.GetNode("R:a").Name != "Before" {
				t.Fatal("proof damage changed earlier graph")
			}
			checkContract(t, pin.Release())
		})
	}
}
