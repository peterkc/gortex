//go:build darwin || linux

package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestFreshCatalogPublicationFaultsRecoverEmptyOrComplete(t *testing.T) {
	for index, stop := range baseFaultPoints {
		t.Run(stop, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "store")
			c, err := openCatalog(root, catalogOptions{})
			if err != nil {
				t.Fatal(err)
			}
			c.opts.faultHook = func(point string) error {
				if point == stop {
					return errors.New("injected stop")
				}
				return nil
			}
			b := startBuild(t, c, requestFor(c, "first", "V1"), "First")
			candidate, err := c.Seal(context.Background(), b)
			if err == nil {
				var p storage.PreparedPayloadPublication
				p, err = c.Prepare(context.Background(), candidate, changesFor(b.Version))
				if err == nil {
					err = p.Publish(context.Background(), 1)
				}
			}
			if err == nil {
				t.Fatal("fault did not stop publication")
			}
			if err = c.Close(); err != nil {
				t.Fatal(err)
			}
			c, err = openCatalog(root, catalogOptions{})
			if err != nil {
				t.Fatalf("fresh recovery failed: %v", err)
			}
			defer func() {
				if err := c.Close(); err != nil {
					t.Error(err)
				}
			}()
			if index < 13 {
				if c.pointer.Active != "" || len(c.manifest.Versions) != 0 || len(c.manifest.Routes) != 0 {
					t.Fatal("orphan became active")
				}
				if pin, err := c.Open(context.Background(), "checkout-A"); err == nil {
					_ = pin.Release()
					t.Fatal("empty E0 served a private candidate")
				}
			} else {
				pin, err := c.Open(context.Background(), "checkout-A")
				if err != nil {
					t.Fatal(err)
				}
				if pin.Version != b.Version || pin.Reader.GetNode("R:a").Name != "First" {
					t.Fatal("recovery selected incomplete E1")
				}
				if err = pin.Release(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestClosedBuildAccessCannotWriteFailureForNewOwner(t *testing.T) {
	for _, read := range []bool{true, false} {
		t.Run(fmt.Sprintf("read=%t", read), func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "store")
			c, err := openCatalog(root, catalogOptions{})
			if err != nil {
				t.Fatal(err)
			}
			req := requestFor(c, "old", "V1")
			b := startBuild(t, c, req, "Old")
			if err = c.Close(); err != nil {
				t.Fatal(err)
			}
			next, err := openCatalog(root, catalogOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := next.Close(); err != nil {
					t.Error(err)
				}
			}()
			func() {
				defer func() {
					if recover() == nil {
						t.Error("closed access did not refuse")
					}
				}()
				if read {
					b.Store.GetNode("R:a")
				} else {
					b.Store.AddNode(&graph.Node{ID: "late"})
				}
			}()
			failurePath := filepath.Join(root, "builds", digest([]byte(req.Operation)), "failure.json")
			if _, err = os.Stat(failurePath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stale handle wrote durable failure: %v", err)
			}
			if _, err = next.Begin(context.Background(), req); err == nil {
				t.Fatal("dead attempt was adopted")
			} else {
				wantKind(t, err, staleOwner)
			}
		})
	}
}

func TestRepositoryPublicationPreservesOtherRoutes(t *testing.T) {
	c := newCatalog(t)
	r := startBuild(t, c, requestFor(c, "R0", "R0"), "R-before")
	publishBuild(t, c, r, changesFor(r.Version))
	reqS := requestFor(c, "S0", "S0")
	reqS.Inputs.Version.Repository = "repository-S"
	reqS.Inputs.Version.View = "checkout-S"
	s := startBuild(t, c, reqS, "S")
	publishBuild(t, c, s, publicationChanges{Routes: map[string]versionRef{"checkout-S": s.Version}, Records: map[string]catalogRecord{}})
	oldS, err := c.Open(context.Background(), "checkout-S")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := oldS.Release(); err != nil {
			t.Error(err)
		}
	}()
	r1 := startBuild(t, c, requestFor(c, "R1", "R1"), "R-after")
	publishBuild(t, c, r1, changesFor(r1.Version))
	for route, version := range map[string]versionRef{"checkout-A": r1.Version, "checkout-S": s.Version} {
		pin, err := c.Open(context.Background(), route)
		if err != nil {
			t.Fatalf("route %s: %v", route, err)
		}
		if pin.Version != version {
			t.Errorf("route %s selected %+v", route, pin.Version)
		}
		if err = pin.Release(); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Recover(context.Background()); err != nil {
		t.Fatalf("recovery with a pinned other repository: %v", err)
	}
	if oldS.Reader.GetNode("R:a").Name != "S" {
		t.Fatal("other repository pin changed")
	}
}

func TestSealFailureIsDurableAndRemovesTemporaryInventory(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	c, err := openCatalog(root, catalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	req := requestFor(c, "invalid-seal", "V1")
	b := startBuild(t, c, req, "Invalid")
	if err = b.attempt.payload.db.Set([]byte{sidecarPrefix, 255}, []byte("bad"), nil); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Seal(context.Background(), b); err == nil {
		t.Fatal("invalid private namespace sealed")
	}
	var failure buildFailure
	if _, err = readJSON(filepath.Join(root, "builds", digest([]byte(req.Operation)), "failure.json"), &failure); err != nil || failure.InputDigest != b.attempt.record.InputDigest {
		t.Fatalf("failed seal not durable: %+v %v", failure, err)
	}
	entries, err := os.ReadDir(filepath.Join(root, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".inventory-") {
			t.Fatal("failed seal retained temporary inventory")
		}
	}
	if _, err = c.Begin(context.Background(), req); !errors.Is(err, storage.ErrPayloadGenerationIncomplete) {
		t.Fatalf("failed attempt did not refuse Begin: %v", err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	c, err = openCatalog(root, catalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	}()
	if _, err = c.Begin(context.Background(), req); !errors.Is(err, storage.ErrPayloadGenerationIncomplete) {
		t.Fatalf("restart lost failed seal: %v", err)
	}
}

func TestCatalogCreationRefusesUnsyncableParent(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "parent")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0300); err != nil {
		t.Skipf("permission fixture unavailable: %v", err)
	}
	defer func() {
		if err := os.Chmod(parent, 0700); err != nil {
			t.Error(err)
		}
	}()
	f, err := os.Open(parent)
	if err == nil {
		_ = f.Close()
		t.Skip("permission fixture cannot deny directory read for this user")
	}
	c, err := openCatalog(filepath.Join(parent, "store"), catalogOptions{})
	if err == nil {
		_ = c.Close()
		t.Fatal("root creation ignored parent sync failure")
	}
	wantKind(t, err, ioFailure)
}

func TestEmptyCurrentPointerRefusesChangedWitness(t *testing.T) {
	c := newCatalog(t)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	pointer := c.pointer
	pointer.Witness.Operation = "not-an-empty-publication"
	// Keep the old empty-state checksum so this is not a valid pointer.
	raw, err := json.Marshal(pointer)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(c.root, "current"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	fresh, err := openCatalog(c.root, catalogOptions{})
	if err == nil {
		_ = fresh.Close()
		t.Fatal("changed empty-state witness accepted")
	}
	wantKind(t, err, corruptPayload)
}
