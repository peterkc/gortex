//go:build darwin || linux

package store_pebble

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestValidateBaseRefusesInvalidRows(t *testing.T) {
	for _, name := range []string{"node-gap", "node-duplicate", "node-mapping", "edge-gap", "edge-duplicate", "node-count", "edge-count", "revision"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "base")
			s, err := openBase(path)
			if err != nil {
				t.Fatal(err)
			}
			var edges []*graph.Edge
			if strings.HasPrefix(name, "edge") {
				edges = []*graph.Edge{{From: "a", To: "b", Kind: graph.EdgeCalls}}
			}
			s.AddBatch([]*graph.Node{{ID: "a"}, {ID: "b"}}, edges)
			err = s.write(func(w *baseWrite) error {
				switch name {
				case "node-gap", "node-duplicate":
					raw, err := w.get(numberKey('N', 1))
					if err != nil {
						return err
					}
					if name == "node-gap" {
						if err = w.b.Delete(numberKey('N', 1), nil); err != nil {
							return err
						}
						if err = w.b.Set(logicalKey("a"), localBytes(3), nil); err != nil {
							return err
						}
					} else {
						if err = w.b.Set([]byte{'g', 'n'}, localBytes(3), nil); err != nil {
							return err
						}
					}
					return w.b.Set(numberKey('N', 3), raw, nil)
				case "node-mapping":
					return w.b.Set(logicalKey("a"), localBytes(2), nil)
				case "edge-gap", "edge-duplicate":
					raw, err := w.get(numberKey('E', 1))
					if err != nil {
						return err
					}
					if name == "edge-gap" {
						e, err := w.edge(1)
						if err != nil {
							return err
						}
						key, err := w.edgeKey(e)
						if err != nil {
							return err
						}
						if err = w.b.Delete(numberKey('E', 1), nil); err != nil {
							return err
						}
						if err = w.b.Set(key, localBytes(2), nil); err != nil {
							return err
						}
					} else {
						if err = w.b.Set([]byte{'g', 'e'}, localBytes(2), nil); err != nil {
							return err
						}
					}
					return w.b.Set(numberKey('E', 2), raw, nil)
				case "node-count":
					return w.b.Set([]byte{'g', 'n'}, localBytes(7), nil)
				case "edge-count":
					return w.b.Set([]byte{'g', 'e'}, localBytes(7), nil)
				case "revision":
					return w.b.Set([]byte{'V'}, localBytes(baseRevision+1), nil)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			if _, _, err = validateBase(context.Background(), path); err == nil {
				t.Fatal("invalid base accepted")
			}
		})
	}
}

func TestRebuildDenseRefusesInvalidSource(t *testing.T) {
	for _, name := range []string{"logical-mismatch", "missing-node", "short-local", "node-count", "edge-count", "missing-owner", "cross-version"} {
		t.Run(name, func(t *testing.T) {
			s := newBase(t)
			s.AddBatch([]*graph.Node{{ID: "a"}, {ID: "b"}}, []*graph.Edge{{From: "a", To: "b", Kind: graph.EdgeCalls}})
			if err := s.write(func(w *baseWrite) error {
				switch name {
				case "logical-mismatch":
					if err := w.b.Set([]byte{'g', 'n'}, localBytes(1), nil); err != nil {
						return err
					}
					return w.b.Set(logicalKey("a"), localBytes(2), nil)
				case "missing-node":
					return w.b.Set(logicalKey("ghost"), localBytes(9), nil)
				case "short-local":
					return w.b.Set(logicalKey("ghost"), []byte{1}, nil)
				case "node-count":
					return w.b.Set([]byte{'g', 'n'}, localBytes(7), nil)
				case "edge-count":
					return w.b.Set([]byte{'g', 'e'}, localBytes(7), nil)
				case "missing-owner":
					return w.b.Set(numberKey('W', 1, 999), localBytes(999), nil)
				case "cross-version":
					e, err := w.edge(1)
					if err != nil {
						return err
					}
					e.CrossRepo = true
					raw, err := encodeEdge(e, 1, 2, w.intern)
					if err != nil {
						return err
					}
					return w.b.Set(numberKey('E', 1), raw, nil)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			destination, err := openBase(filepath.Join(t.TempDir(), "destination"))
			if err != nil {
				t.Fatal(err)
			}
			// A refused copy can retain the same failure in its private writer.
			t.Cleanup(func() { _ = destination.Close() })
			if err := rebuildDense(context.Background(), baseRows{s.db}, destination); err == nil {
				t.Fatal("invalid rebuild source accepted")
			}
		})
	}
}

func TestFirstMapRefusesChangedPayloadWithoutRetainingPin(t *testing.T) {
	for _, truncate := range []bool{false, true} {
		t.Run(map[bool]string{false: "byte-change", true: "truncation"}[truncate], func(t *testing.T) {
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, "map", "V1"), "One")
			candidate := publishBuild(t, c, b, changesFor(b.Version))
			var seal baseSeal
			dir := filepath.Join(c.root, "objects", candidate.reference.Seal)
			if _, err := readJSON(filepath.Join(dir, "seal.json"), &seal); err != nil {
				t.Fatal(err)
			}
			var target string
			for _, file := range seal.Files {
				if strings.Contains(file.Path, "OPTIONS-") {
					target = filepath.Join(dir, filepath.FromSlash(file.Path))
					break
				}
			}
			if target == "" {
				t.Fatal("missing OPTIONS inventory fixture")
			}
			raw, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			if truncate {
				raw = raw[:len(raw)-1]
			} else {
				raw = append(raw, '\n')
			}
			if err = os.WriteFile(target, raw, 0600); err != nil {
				t.Fatal(err)
			}
			// Exercise the uncached first-map boundary. A production incarnation
			// starts with this empty validation history; validated files are immutable.
			clear(c.validatedSeals)
			if pin, err := c.Open(context.Background(), "checkout-A"); err == nil {
				_ = pin.Release()
				t.Fatal("changed payload mapped")
			} else {
				wantKind(t, err, corruptPayload)
			}
			if len(c.mapped) != 0 || c.pins[candidate.reference.Seal] != 0 {
				t.Fatal("refused map retained a resource")
			}
		})
	}
}

// rewriteTestSeal gives a boundary fixture a new immutable identity. It does
// not publish or alter contract-suite fixtures.
func rewriteTestSeal(t *testing.T, c *catalog, reference sealedReference, change func(*baseSeal)) sealedReference {
	t.Helper()
	oldDir := filepath.Join(c.root, "objects", reference.Seal)
	var seal baseSeal
	if _, err := readJSON(filepath.Join(oldDir, "seal.json"), &seal); err != nil {
		t.Fatal(err)
	}
	change(&seal)
	raw, err := json.Marshal(seal)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(oldDir, "seal.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	reference.Seal = digest(raw)
	if err = os.Rename(oldDir, filepath.Join(c.root, "objects", reference.Seal)); err != nil {
		t.Fatal(err)
	}
	return reference
}

func TestFirstMapRefusesUnsupportedSealAndBaseFormats(t *testing.T) {
	for _, base := range []bool{false, true} {
		t.Run(map[bool]string{false: "seal", true: "base"}[base], func(t *testing.T) {
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, "format", "V1"), "One")
			candidate := publishBuild(t, c, b, changesFor(b.Version))
			if base {
				dir := filepath.Join(c.root, "objects", candidate.reference.Seal, "graph")
				s, err := openBase(dir)
				if err != nil {
					t.Fatal(err)
				}
				if err = s.db.Set([]byte{'V'}, localBytes(baseRevision+1), nil); err != nil {
					t.Fatal(err)
				}
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			reference := rewriteTestSeal(t, c, candidate.reference, func(seal *baseSeal) {
				if base {
					seal.BaseRevision = baseRevision + 1
				} else {
					seal.Format = catalogFormat + 1
				}
			})
			c.manifest.Versions[b.Version.key()] = reference
			if pin, err := c.Open(context.Background(), "checkout-A"); err == nil {
				_ = pin.Release()
				t.Fatal("unsupported format mapped")
			} else {
				wantKind(t, err, unsupported)
			}
			if len(c.mapped) != 0 || c.pins[reference.Seal] != 0 {
				t.Fatal("format refusal retained a resource")
			}
		})
	}
}

func TestRecoveryRefusesManifestDigestAndWitnessMismatch(t *testing.T) {
	for _, witness := range []bool{false, true} {
		t.Run(map[bool]string{false: "digest", true: "witness"}[witness], func(t *testing.T) {
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, "recover", "V1"), "One")
			publishBuild(t, c, b, changesFor(b.Version))
			header := c.native.header
			checkContract(t, c.Close())
			change := catalogPebbleChange{Key: "h"}
			if witness {
				rows := nativeFixtureState(t, c.root)
				var outcome catalogPebbleOutcome
				checkContract(t, json.Unmarshal(rows["d/"+header.Result], &outcome))
				var selected operationWitness
				checkContract(t, json.Unmarshal(outcome.Value, &selected))
				selected.Operation = "unknown"
				raw, err := json.Marshal(selected)
				checkContract(t, err)
				outcome.Value = raw
				change.Key = "d/" + header.Result
				change.Value, err = json.Marshal(outcome)
				checkContract(t, err)
			} else {
				header.BeforeDigest = "wrong"
				var err error
				change.Value, err = json.Marshal(header)
				checkContract(t, err)
			}
			nativeFixtureRaw(t, c.root, change)
			fresh, err := openCatalog(c.root, catalogOptions{})
			if fresh != nil {
				checkContract(t, fresh.Close())
			}
			wantKind(t, err, corruptPayload)
		})
	}
}

func TestFirstMapValidatesGraphRowsAndSealedCounts(t *testing.T) {
	for _, name := range []string{"row-count", "revision", "sealed-count"} {
		t.Run(name, func(t *testing.T) {
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, "row-map", "V1"), "One")
			candidate := publishBuild(t, c, b, changesFor(b.Version))
			dir := filepath.Join(c.root, "objects", candidate.reference.Seal)
			if name != "sealed-count" {
				payload, err := openBase(filepath.Join(dir, "graph"))
				if err != nil {
					t.Fatal(err)
				}
				key, value := []byte{'g', 'n'}, uint64(7)
				if name == "revision" {
					key, value = []byte{'V'}, baseRevision+1
				}
				if err = payload.db.Set(key, localBytes(value), nil); err != nil {
					t.Fatal(err)
				}
				if err = payload.Close(); err != nil {
					t.Fatal(err)
				}
			}
			reference := rewriteTestSeal(t, c, candidate.reference, func(seal *baseSeal) {
				if name == "sealed-count" {
					seal.Nodes++
				} else {
					files, err := payloadInventory(dir)
					if err != nil {
						t.Fatal(err)
					}
					seal.Files = files
				}
			})
			c.manifest.Versions[b.Version.key()] = reference
			if pin, err := c.Open(context.Background(), "checkout-A"); err == nil {
				_ = pin.Release()
				t.Fatal("invalid graph rows or seal counts mapped")
			} else {
				wantKind(t, err, corruptPayload)
			}
			if len(c.mapped) != 0 || c.pins[reference.Seal] != 0 {
				t.Fatal("invalid graph map retained resources")
			}
		})
	}
}
