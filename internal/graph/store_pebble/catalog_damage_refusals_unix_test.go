//go:build darwin || linux

package store_pebble

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestRecoveryNonDamageRefusesWithoutChangingPublication(t *testing.T) {
	for _, mode := range []string{"permission-manifest", "permission-seal", "permission-inventory", "symlink-manifest", "symlink-seal", "symlink-inventory"} {
		t.Run(mode, func(t *testing.T) {
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, "before", "V0"), "Before")
			publishBuild(t, c, b, changesFor(b.Version))
			b = startBuild(t, c, requestFor(c, "after", "V1"), "After")
			sealed := publishBuild(t, c, b, changesFor(b.Version))
			root, pointer := c.root, c.pointer
			checkContract(t, c.Close())
			path := filepath.Join(root, "catalog", pointer.Active+".json")
			if strings.HasSuffix(mode, "seal") {
				path = filepath.Join(root, "objects", sealed.reference.Seal, "seal.json")
			}
			if strings.HasSuffix(mode, "inventory") {
				var seal baseSeal
				_, err := readJSON(filepath.Join(root, "objects", sealed.reference.Seal, "seal.json"), &seal)
				checkContract(t, err)
				path = filepath.Join(root, "objects", sealed.reference.Seal, filepath.FromSlash(seal.Files[0].Path))
			}
			if strings.HasPrefix(mode, "permission") {
				checkContract(t, os.Chmod(path, 0000))
				t.Cleanup(func() { checkContract(t, os.Chmod(path, 0600)) })
				if f, err := os.Open(path); err == nil {
					checkContract(t, f.Close())
					t.Skip("filesystem permits reading chmod 0000 files")
				} else if !errors.Is(err, os.ErrPermission) {
					t.Fatal(err)
				}
			} else {
				checkContract(t, os.Rename(path, path+".original"))
				checkContract(t, os.Symlink(filepath.Base(path)+".original", path))
			}
			before, err := os.ReadFile(filepath.Join(root, "current"))
			checkContract(t, err)
			next, err := openCatalog(root, catalogOptions{})
			if next != nil {
				checkContract(t, next.Close())
			}
			wantKind(t, err, corruptPayload)
			if strings.HasPrefix(mode, "permission") && !errors.Is(err, os.ErrPermission) {
				t.Fatalf("permission refusal lost its cause: %v", err)
			}
			if strings.HasPrefix(mode, "symlink") && !strings.Contains(err.Error(), "symlink") && !strings.Contains(err.Error(), "non-regular") {
				t.Fatalf("symlink refusal lost its cause: %v", err)
			}
			after, readErr := os.ReadFile(filepath.Join(root, "current"))
			checkContract(t, readErr)
			if string(before) != string(after) {
				t.Fatal("non-damage error replaced the publication")
			}
		})
	}
}

func TestRecoveryMatchingInventoryOpenFailureIsNotDamage(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "before", "V0"), "Before")
	publishBuild(t, c, b, changesFor(b.Version))
	b = startBuild(t, c, requestFor(c, "after", "V1"), "After")
	sealed := publishBuild(t, c, b, changesFor(b.Version))
	m, pointer, root := cloneManifest(c.manifest), c.pointer, c.root
	checkContract(t, c.Close())
	dir := filepath.Join(root, "objects", sealed.reference.Seal)
	var seal baseSeal
	_, err := readJSON(filepath.Join(dir, "seal.json"), &seal)
	checkContract(t, err)
	// Digest-valid producer bytes with malformed Pebble metadata are not a
	// damaged copy of the sealed bytes. Pebble's open must refuse by name.
	malformed := false
	for _, file := range seal.Files {
		if strings.HasPrefix(filepath.Base(file.Path), "MANIFEST-") {
			checkContract(t, os.WriteFile(filepath.Join(dir, filepath.FromSlash(file.Path)), []byte("malformed native manifest"), 0600))
			malformed = true
		}
	}
	if !malformed {
		t.Fatal("fixture has no native manifest")
	}
	seal.Files, err = payloadInventory(dir)
	checkContract(t, err)
	raw, err := json.Marshal(seal)
	checkContract(t, err)
	changed := sealed.reference
	changed.Seal = digest(raw)
	checkContract(t, os.WriteFile(filepath.Join(dir, "seal.json"), raw, 0600))
	checkContract(t, os.Rename(dir, filepath.Join(root, "objects", changed.Seal)))
	m.SealedGenerations[changed.Generation] = changed
	m.Versions[changed.Version.key()] = changed
	raw, err = marshalCatalogManifest(m)
	checkContract(t, err)
	pointer.Active = digest(raw)
	pointer.Checksum = pointerChecksum(pointer)
	checkContract(t, os.WriteFile(filepath.Join(root, "catalog", pointer.Active+".json"), raw, 0600))
	raw, err = json.Marshal(pointer)
	checkContract(t, err)
	checkContract(t, os.WriteFile(filepath.Join(root, "current"), raw, 0600))
	next, err := openCatalog(root, catalogOptions{})
	if next != nil {
		checkContract(t, next.Close())
	}
	wantKind(t, err, corruptPayload)
	var damage *damagedObject
	if errors.As(err, &damage) {
		t.Fatalf("matching inventory open failure classified as damage: %v", err)
	}
	after, readErr := os.ReadFile(filepath.Join(root, "current"))
	checkContract(t, readErr)
	if string(raw) != string(after) {
		t.Fatal("malformed native payload replaced the publication")
	}
}

func TestSealDamageStillFallsBack(t *testing.T) {
	for _, mode := range []string{"missing", "digest", "torn", "inventory"} {
		t.Run(mode, func(t *testing.T) {
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, "R0", "R0"), "R0")
			publishBuild(t, c, b, changesFor(b.Version))
			b = startBuild(t, c, requestFor(c, "R1", "R1"), "R1")
			sealed := publishBuild(t, c, b, changesFor(b.Version))
			root, suspect := c.root, c.pointer.Active
			checkContract(t, c.Close())
			dir := filepath.Join(root, "objects", sealed.reference.Seal)
			path := filepath.Join(dir, "seal.json")
			switch mode {
			case "missing":
				checkContract(t, os.Remove(path))
			case "digest":
				raw, err := os.ReadFile(path)
				checkContract(t, err)
				checkContract(t, os.WriteFile(path, append(raw, ' '), 0600))
			case "torn":
				checkContract(t, os.WriteFile(path, []byte(`{"format":`), 0600))
			case "inventory":
				checkContract(t, os.WriteFile(filepath.Join(dir, "graph", "unrecorded"), []byte("unexpected payload"), 0600))
			}
			next, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, next.Close()) }()
			if next.pointer.Witness.RecoveredFrom != suspect || next.pointer.Previous != "" {
				t.Fatal("damage did not commit one complete fallback")
			}
			pin, err := next.Open(t.Context(), "checkout-A")
			checkContract(t, err)
			if pin.Reader.GetNode("R:a").Name != "R0" {
				t.Fatal("fallback did not select previous payload")
			}
			checkContract(t, pin.Release())
		})
	}
}

func TestRecoveryDamageClassification(t *testing.T) {
	for _, cause := range []error{os.ErrPermission, syscall.EMFILE, errors.New("symlink refusal")} {
		if missingOrShortRead(cause) || damagedJSON(nil, digest([]byte("expected")), cause) {
			t.Fatalf("operational refusal classified as damage: %v", cause)
		}
	}
	for _, cause := range []error{os.ErrNotExist, io.EOF, io.ErrUnexpectedEOF} {
		if !missingOrShortRead(cause) || !damagedJSON(nil, digest([]byte("expected")), cause) {
			t.Fatalf("missing/short read is not damage: %v", cause)
		}
	}
	raw := []byte(`{"format":`)
	if damagedJSON(raw, digest(raw), io.ErrUnexpectedEOF) {
		t.Fatal("digest-valid malformed JSON classified as copy damage")
	}
}

func TestMissingPublicationWithoutPreviousNamesRebuild(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "one", "V0"), "Before")
	publishBuild(t, c, b, changesFor(b.Version))
	path := filepath.Join(c.root, "current")
	checkContract(t, c.Close())
	checkContract(t, os.Remove(filepath.Join(c.root, "catalog", c.pointer.Active+".json")))
	before, err := os.ReadFile(path)
	checkContract(t, err)
	next, err := openCatalog(c.root, catalogOptions{})
	if next != nil {
		checkContract(t, next.Close())
	}
	wantKind(t, err, corruptPayload)
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "no previous publication") || !strings.Contains(err.Error(), "rebuild derived data") {
		t.Fatalf("missing state/action/cause: %v", err)
	}
	after, readErr := os.ReadFile(path)
	checkContract(t, readErr)
	if string(before) != string(after) {
		t.Fatal("missing previous publication changed current")
	}
}
