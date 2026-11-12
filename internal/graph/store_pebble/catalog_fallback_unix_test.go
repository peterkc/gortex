//go:build darwin || linux

package store_pebble

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/storage"
)

func recoveryVector(t *testing.T, c *catalog, suffix string) (*baseBuild, *baseBuild) {
	t.Helper()
	r := startBuild(t, c, requestFor(c, "R"+suffix, "R"+suffix), "R"+suffix)
	publishBuild(t, c, r, changesFor(r.Version))
	req := requestFor(c, "S"+suffix, "S"+suffix)
	req.Inputs.Version.Repository = "repository-S"
	req.Inputs.Version.View = "checkout-S"
	s := startBuild(t, c, req, "S"+suffix)
	publishBuild(t, c, s, publicationChanges{Routes: map[string]versionRef{"checkout-S": s.Version}, Records: map[string]catalogRecord{}})
	return r, s
}

func verifyFallbackProcess(t *testing.T, c *catalog, suspect string) {
	t.Helper()
	if c.pointer.Previous != "" || c.manifest.Predecessor != "" || c.pointer.Witness.RecoveredFrom != suspect {
		t.Fatal("fallback was not recorded or suspect root retained")
	}
	for route, want := range map[string]string{"checkout-A": "R0", "checkout-S": "S0"} {
		pin, err := c.Open(t.Context(), route)
		checkContract(t, err)
		if pin.Reader.GetNode("R:a").Name != want {
			t.Fatal("mixed repository fallback", route)
		}
		if pin.Witness.RecoveredFrom != suspect {
			t.Fatal("fallback pin omitted freshness witness")
		}
		checkContract(t, pin.Release())
	}
	before := catalogState(t, c)
	checkContract(t, c.Recover(t.Context()))
	if before != catalogState(t, c) {
		t.Fatal("fallback repeated or followed another root")
	}
	next := startBuild(t, c, requestFor(c, "after-fallback", "next"), "Next")
	publishBuild(t, c, next, changesFor(next.Version))
}

func TestCorruptActivePublicationFallsBackAsOneWholeVector(t *testing.T) {
	for _, kind := range []string{"missing-graph", "missing-manifest", "digest-mismatch", "torn-manifest", "wrong-format"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			recoveryVector(t, c, "0")
			// Both changed routes enter one manifest. The previous vector remains R0/S0.
			r := startBuild(t, c, requestFor(c, "R1", "R1"), "R1")
			req := requestFor(c, "S1", "S1")
			req.Inputs.Version.Repository = "repository-S"
			req.Inputs.Version.View = "checkout-S"
			s := startBuild(t, c, req, "S1")
			sr := sealBuild(t, c, s)
			rr := sealBuild(t, c, r)
			// Admit S's immutable locator through a physical publication, without route
			// changes. This leaves the full previous selection R0/S0.
			p, err := c.prepare(t.Context(), sr, publicationChanges{Routes: map[string]versionRef{}, Records: map[string]catalogRecord{}}, physicalPublication)
			checkContract(t, err)
			checkContract(t, p.Publish(t.Context(), 3))
			// Build the complete two-repository publication through the real native
			// atomic commit boundary; no per-repository fallback is allowed.
			m := cloneManifest(c.manifest)
			m.Epoch++
			m.Predecessor = c.pointer.Active
			m.Versions = map[string]sealedReference{r.Version.key(): rr.reference, s.Version.key(): sr.reference}
			m.SealedGenerations[rr.reference.Generation] = rr.reference
			m.Routes = map[string]versionRef{"checkout-A": r.Version, "checkout-S": s.Version}
			w := operationWitness{Operation: "cohort", InputDigest: rr.reference.InputDigest, PublicationDigest: rr.reference.InputDigest, Epoch: m.Epoch, Predecessor: m.Predecessor, Versions: map[string]versionRef{r.Version.key(): r.Version, s.Version.key(): s.Version}}
			retainOperationWitness(&m, w)
			checkContract(t, validateManifest(m))
			checkContract(t, c.commitManifest(t.Context(), m, w, versionRef{}))
			suspect, root := c.pointer.Active, c.root
			checkContract(t, c.Close())
			switch kind {
			case "missing-graph":
				checkContract(t, os.RemoveAll(filepath.Join(root, "objects", rr.reference.Seal, "graph")))
			case "missing-manifest":
				checkContract(t, os.Remove(filepath.Join(root, "catalog", suspect+".json")))
			case "digest-mismatch":
				raw, err := os.ReadFile(filepath.Join(root, "catalog", suspect+".json"))
				checkContract(t, err)
				checkContract(t, os.WriteFile(filepath.Join(root, "catalog", suspect+".json"), append(raw, ' '), 0600))
			case "torn-manifest":
				checkContract(t, os.WriteFile(filepath.Join(root, "catalog", suspect+".json"), []byte(`{"format":`), 0600))
			case "wrong-format":
				m.Format--
				raw, err := marshalCatalogManifest(m)
				checkContract(t, err)
				key := digest(raw)
				checkContract(t, writeSyncedJSON(filepath.Join(root, "catalog", key+".json"), m))
				var pointer currentPointer
				_, err = readJSON(filepath.Join(root, "current"), &pointer)
				checkContract(t, err)
				pointer.Active = key
				pointer.Checksum = pointerChecksum(pointer)
				checkContract(t, os.Remove(filepath.Join(root, "current")))
				checkContract(t, writeSyncedJSON(filepath.Join(root, "current"), pointer))
				suspect = key
			}
			if kind == "wrong-format" {
				before, err := os.ReadFile(filepath.Join(root, "current"))
				checkContract(t, err)
				opened, err := openCatalog(root, catalogOptions{})
				if opened != nil {
					checkContract(t, opened.Close())
				}
				wantKind(t, err, unsupported)
				after, err := os.ReadFile(filepath.Join(root, "current"))
				checkContract(t, err)
				if string(before) != string(after) {
					t.Fatal("unknown valid-digest format triggered fallback")
				}
				return
			}
			recoveryProcess(t, root, "fallback", suspect)
		})
	}
}

func TestRecoveryRefusesWhenNoCompletePreviousVector(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "one", "V0"), "Before")
	s0 := publishBuild(t, c, b, changesFor(b.Version))
	b = startBuild(t, c, requestFor(c, "two", "V1"), "After")
	s1 := publishBuild(t, c, b, changesFor(b.Version))
	root := c.root
	checkContract(t, c.Close())
	for _, ref := range []sealedReference{s0.reference, s1.reference} {
		checkContract(t, os.Remove(filepath.Join(root, "objects", ref.Seal, "seal.json")))
	}
	before, err := os.ReadFile(filepath.Join(root, "current"))
	checkContract(t, err)
	opened, err := openCatalog(root, catalogOptions{})
	if opened != nil {
		checkContract(t, opened.Close())
	}
	wantKind(t, err, corruptPayload)
	after, err := os.ReadFile(filepath.Join(root, "current"))
	checkContract(t, err)
	if string(before) != string(after) {
		t.Fatal("incomplete fallback replaced pointer")
	}
}

func TestFallbackManifestWitnessAndDigestRefusals(t *testing.T) {
	for _, name := range []string{"digest", "witness", "epoch", "exhausted"} {
		t.Run(name, func(t *testing.T) {
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, "one", "V0"), "Before")
			publishBuild(t, c, b, changesFor(b.Version))
			previous := cloneManifest(c.manifest)
			b = startBuild(t, c, requestFor(c, "two", "V1"), "After")
			publishBuild(t, c, b, changesFor(b.Version))
			pointer := c.pointer
			checkContract(t, c.Close())
			// Reach recoverPrevious before active pointer-witness validation.
			checkContract(t, os.Remove(filepath.Join(c.root, "catalog", pointer.Active+".json")))
			if name == "witness" {
				previous.Operations = map[string]operationWitness{}
			}
			if name == "epoch" {
				pointer.Witness.Epoch = 0
			}
			if name == "exhausted" {
				pointer.Witness.Epoch = math.MaxUint64
			}
			raw, err := json.Marshal(previous)
			checkContract(t, err)
			key := digest(raw)
			if key != pointer.Previous {
				checkContract(t, writeSyncedJSON(filepath.Join(c.root, "catalog", key+".json"), previous))
			}
			pointer.Previous = key
			if name == "digest" {
				previous.Records["tampered"] = catalogRecord{Revision: 1, Fingerprint: "wrong-bytes", Value: json.RawMessage(`{}`)}
				tampered, err := marshalCatalogManifest(previous)
				checkContract(t, err)
				checkContract(t, os.WriteFile(filepath.Join(c.root, "catalog", key+".json"), tampered, 0600))
			}
			pointer.Checksum = pointerChecksum(pointer)
			checkContract(t, os.Remove(filepath.Join(c.root, "current")))
			checkContract(t, writeSyncedJSON(filepath.Join(c.root, "current"), pointer))
			before, err := os.ReadFile(filepath.Join(c.root, "current"))
			checkContract(t, err)
			next, err := openCatalog(c.root, catalogOptions{})
			if next != nil {
				checkContract(t, next.Close())
			}
			kind := corruptPayload
			if name == "exhausted" {
				kind = resourceCap
			}
			wantKind(t, err, kind)
			want := map[string]string{"digest": "previous manifest digest mismatch", "witness": "previous publication witness is missing or ambiguous", "epoch": "publication epoch is out of order", "exhausted": "publication epoch exhausted"}[name]
			if !strings.Contains(err.Error(), want) || !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "rebuild derived data") {
				t.Fatalf("wrong fallback refusal: %v", err)
			}
			after, readErr := os.ReadFile(filepath.Join(c.root, "current"))
			checkContract(t, readErr)
			if string(before) != string(after) {
				t.Fatal("unproven fallback replaced current")
			}
		})
	}
}

func TestInterruptedFallbackRecoversInNewOwnerProcess(t *testing.T) {
	for _, point := range baseFaultPoints[7:] {
		t.Run(point, func(t *testing.T) {
			c := newCatalog(t)
			recoveryVector(t, c, "0")
			b := startBuild(t, c, requestFor(c, "R1", "R1"), "R1")
			sealed := publishBuild(t, c, b, changesFor(b.Version))
			root, suspect := c.root, c.pointer.Active
			checkContract(t, c.Close())
			checkContract(t, os.RemoveAll(filepath.Join(root, "objects", sealed.reference.Seal, "graph")))
			recoveryProcess(t, root, "fallback-interrupt", point)
			output := recoveryProcess(t, root, "fallback", suspect)
			if !strings.Contains(output, "derived data may be stale") {
				t.Fatal("recovered owner omitted freshness warning")
			}
		})
	}
}

func TestNativeSelectionRootsRefuseOutsideRecordedAllocation(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "selected", "V1"), "Selected")
	sealed := sealBuild(t, c, b)
	for _, kind := range []string{"graph", "ref", "route"} {
		t.Run(kind, func(t *testing.T) {
			m := emptyManifest()
			key := nativeCatalogKey(kind, "root")
			switch kind {
			case "graph":
				checkContract(t, nativeCatalogPut(&m, key, storage.DedicatedGraph{ActiveGenerationID: sealed.reference.Generation}))
			case "ref":
				checkContract(t, nativeCatalogPut(&m, key, storage.RefView{ActiveGenerationID: sealed.reference.Generation}))
			case "route":
				checkContract(t, nativeCatalogPut(&m, key, storage.CheckoutRoute{CommitGenerationID: sealed.reference.Generation, State: storage.RouteActive}))
			}
			err := c.validateRecoverySelection(m)
			wantKind(t, err, corruptPayload)
			if err.Error() != "store_pebble: recover selection //: corrupt/missing payload: selected generation is outside the recorded allocation" {
				t.Fatal("wrong allocation refusal", err)
			}
			m.SealedGenerations[sealed.reference.Generation] = sealed.reference
			checkContract(t, c.validateRecoverySelection(m))
		})
	}
}

func TestValidDigestMalformedManifestAndSealNeverFallback(t *testing.T) {
	for _, kind := range []string{"malformed-manifest", "unknown-seal-format"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, "initial", "V0"), "Before")
			publishBuild(t, c, b, changesFor(b.Version))
			b = startBuild(t, c, requestFor(c, "next", "V1"), "Next")
			candidate := publishBuild(t, c, b, changesFor(b.Version))
			root := c.root
			pointer := c.pointer
			m := cloneManifest(c.manifest)
			checkContract(t, c.Close())
			raw := []byte(`{"format":`)
			expected := corruptPayload
			if kind == "unknown-seal-format" {
				dir := filepath.Join(root, "objects", candidate.reference.Seal)
				var seal baseSeal
				_, err := readJSON(filepath.Join(dir, "seal.json"), &seal)
				checkContract(t, err)
				seal.Format--
				raw, err := json.Marshal(seal)
				checkContract(t, err)
				changed := candidate.reference
				changed.Seal = digest(raw)
				checkContract(t, os.WriteFile(filepath.Join(dir, "seal.json"), raw, 0600))
				checkContract(t, os.Rename(dir, filepath.Join(root, "objects", changed.Seal)))
				m.Versions[changed.Version.key()] = changed
				m.SealedGenerations[changed.Generation] = changed
				raw, err = marshalCatalogManifest(m)
				checkContract(t, err)
				// Record the intentionally malformed manifest under its genuine digest.
				pointer.Active = digest(raw)
				checkContract(t, os.WriteFile(filepath.Join(root, "catalog", pointer.Active+".json"), raw, 0600))
				expected = unsupported
			} else {
				pointer.Active = digest(raw)
				checkContract(t, os.WriteFile(filepath.Join(root, "catalog", pointer.Active+".json"), raw, 0600))
			}
			pointer.Checksum = pointerChecksum(pointer)
			checkContract(t, os.Remove(filepath.Join(root, "current")))
			checkContract(t, writeSyncedJSON(filepath.Join(root, "current"), pointer))
			before, err := os.ReadFile(filepath.Join(root, "current"))
			checkContract(t, err)
			opened, err := openCatalog(root, catalogOptions{})
			if opened != nil {
				checkContract(t, opened.Close())
			}
			wantKind(t, err, expected)
			after, err := os.ReadFile(filepath.Join(root, "current"))
			checkContract(t, err)
			if string(before) != string(after) {
				t.Fatal("malformed valid-digest record fell back")
			}
		})
	}
}
