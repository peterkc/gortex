//go:build darwin || linux

package store_pebble

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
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
			for key := range m.Versions {
				m.changed("version/" + key)
			}
			m.Versions = map[string]sealedReference{r.Version.key(): rr.reference, s.Version.key(): sr.reference}
			for key := range m.Versions {
				m.changed("version/" + key)
			}
			m.SealedGenerations[rr.reference.Generation] = rr.reference
			m.changedGeneration(rr.reference.Generation)
			m.Routes = map[string]versionRef{"checkout-A": r.Version, "checkout-S": s.Version}
			for key := range m.Routes {
				m.changed("route/" + key)
			}
			w := operationWitness{Operation: "cohort", InputDigest: rr.reference.InputDigest, PublicationDigest: rr.reference.InputDigest, Epoch: m.Epoch, Predecessor: m.Predecessor, Versions: map[string]versionRef{r.Version.key(): r.Version, s.Version.key(): s.Version}}
			retainOperationWitness(&m, w)
			checkContract(t, validateManifest(m))
			checkContract(t, c.commitManifest(t.Context(), m, w, versionRef{}))
			suspect, root := c.pointer.Active, c.root
			checkContract(t, c.Close())
			if kind == "missing-graph" {
				checkContract(t, os.RemoveAll(filepath.Join(root, "objects", rr.reference.Seal, "graph")))
			} else {
				header := c.native.header
				change := catalogPebbleChange{Key: "h"}
				switch kind {
				case "missing-manifest":
					change.Delete = true
				case "digest-mismatch":
					header.BeforeDigest = strings.Repeat("0", 64)
				case "torn-manifest":
					change.Value = []byte(`{"format":`)
				case "wrong-format":
					header.Format++
				}
				if !change.Delete && change.Value == nil {
					var err error
					change.Value, err = json.Marshal(header)
					checkContract(t, err)
				}
				nativeFixtureRaw(t, root, change)
				before := nativeFixtureState(t, root)
				opened, err := openCatalog(root, catalogOptions{})
				if opened != nil {
					checkContract(t, opened.Close())
				}
				expected := corruptPayload
				if kind == "wrong-format" {
					expected = unsupported
				}
				wantKind(t, err, expected)
				if !reflect.DeepEqual(before, nativeFixtureState(t, root)) {
					t.Fatal("native metadata failure triggered fallback or reset")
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
	before := nativeFixtureState(t, root)
	opened, err := openCatalog(root, catalogOptions{})
	if opened != nil {
		checkContract(t, opened.Close())
	}
	wantKind(t, err, corruptPayload)
	if !reflect.DeepEqual(before, nativeFixtureState(t, root)) {
		t.Fatal("incomplete fallback changed native selection")
	}
}

func TestFallbackManifestWitnessAndDigestRefusals(t *testing.T) {
	for _, name := range []string{"digest", "witness", "epoch", "exhausted"} {
		t.Run(name, func(t *testing.T) {
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, "one", "V0"), "Before")
			publishBuild(t, c, b, changesFor(b.Version))
			b = startBuild(t, c, requestFor(c, "two", "V1"), "After")
			candidate := publishBuild(t, c, b, changesFor(b.Version))
			header := c.native.header
			witness := c.pointer.Witness
			root := c.root
			checkContract(t, c.Close())
			checkContract(t, os.RemoveAll(filepath.Join(root, "objects", candidate.reference.Seal, "graph")))
			var changes []catalogPebbleChange
			switch name {
			case "digest":
				header.BeforeDigest = strings.Repeat("0", 64)
			case "witness":
				changes = append(changes, catalogPebbleChange{Key: "d/" + header.PreviousResult, Delete: true})
			case "epoch":
				header.Previous = header.Epoch
			case "exhausted":
				header.Epoch = math.MaxUint64
				witness.Epoch = math.MaxUint64
				raw, err := json.Marshal(witness)
				checkContract(t, err)
				rows := nativeFixtureState(t, root)
				var outcome catalogPebbleOutcome
				checkContract(t, json.Unmarshal(rows["d/"+header.Result], &outcome))
				outcome.Epoch, outcome.Value = math.MaxUint64, raw
				changes = append(changes, catalogPebbleChange{Key: "d/witness/" + witness.Operation, Value: raw})
				raw, err = json.Marshal(outcome)
				checkContract(t, err)
				changes = append(changes, catalogPebbleChange{Key: "d/" + header.Result, Value: raw})
			}
			raw, err := json.Marshal(header)
			checkContract(t, err)
			changes = append(changes, catalogPebbleChange{Key: "h", Value: raw})
			nativeFixtureRaw(t, root, changes...)
			before := nativeFixtureState(t, root)
			next, err := openCatalog(root, catalogOptions{})
			if next != nil {
				checkContract(t, next.Close())
			}
			expected := corruptPayload
			if name == "exhausted" {
				expected = resourceCap
			}
			wantKind(t, err, expected)
			want := map[string]string{"digest": "invalid native predecessor digest or epoch", "witness": "native publication result is missing", "epoch": "invalid native predecessor digest or epoch", "exhausted": "publication epoch exhausted"}[name]
			if !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "rebuild derived data") {
				t.Fatal("wrong native predecessor refusal", err)
			}
			if !reflect.DeepEqual(before, nativeFixtureState(t, root)) {
				t.Fatal("unproven predecessor changed native selection")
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
			checkContract(t, c.Close())
			expected := corruptPayload
			if kind == "malformed-manifest" {
				nativeFixtureRaw(t, root, catalogPebbleChange{Key: "d/catalog/scalars", Value: []byte(`{"format":`)})
			} else {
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
				raw, err = json.Marshal(changed)
				checkContract(t, err)
				nativeFixtureRaw(t, root, catalogPebbleChange{Key: "d/version/" + changed.Version.key(), Value: raw}, catalogPebbleChange{Key: "d/generation/" + fmt.Sprint(changed.Generation), Value: raw})
				expected = unsupported
			}
			before := nativeFixtureState(t, root)
			opened, err := openCatalog(root, catalogOptions{})
			if opened != nil {
				checkContract(t, opened.Close())
			}
			wantKind(t, err, expected)
			if !reflect.DeepEqual(before, nativeFixtureState(t, root)) {
				t.Fatal("malformed native metadata or unsupported sealed bytes fell back")
			}
		})
	}
}
