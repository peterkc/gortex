//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestInitialPointerCrashKeepsCurrentAtomic(t *testing.T) {
	for _, torn := range []string{"", "{\"format\":"} {
		root := filepath.Join(t.TempDir(), "store")
		stopped := errors.New("initial pointer write stopped")
		var orphan string
		c, err := openCatalog(root, catalogOptions{faultHook: func(point string) error {
			if point != "pointer_write" {
				return nil
			}
			if _, err := os.Stat(filepath.Join(root, "current")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("current visible before rename: %v", err)
			}
			names, err := filepath.Glob(filepath.Join(root, ".pointer-initialize-*"))
			if err != nil || len(names) != 1 {
				t.Fatalf("temporary pointer: %v %v", names, err)
			}
			orphan = names[0]
			if err := os.WriteFile(orphan, []byte(torn), 0600); err != nil {
				t.Fatal(err)
			}
			return stopped
		}})
		if c != nil || !errors.Is(err, stopped) {
			t.Fatalf("initial stop=%v %v", c, err)
		}
		c, err = openCatalog(root, catalogOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var pointer currentPointer
		_, readErr := readJSON(filepath.Join(root, "current"), &pointer)
		if readErr != nil || pointer.Format != catalogFormat || pointer.Active != "" || pointer.Checksum != pointerChecksum(pointer) {
			t.Fatal("incomplete current after recovery", pointer, readErr)
		}
		raw, err := os.ReadFile(orphan)
		if err != nil || string(raw) != torn {
			t.Fatal("initial recovery changed orphan bytes", err)
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	for _, point := range []string{"pointer_sync", "pointer_replace", "pointer_parent_sync"} {
		t.Run(point, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "store")
			stop := errors.New("stop")
			c, err := openCatalog(root, catalogOptions{faultHook: func(got string) error {
				if got == point {
					return stop
				}
				return nil
			}})
			if c != nil || !errors.Is(err, stop) {
				t.Fatalf("point did not stop: %v %v", c, err)
			}
			c, err = openCatalog(root, catalogOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if c.pointer.Active != "" || c.pointer.Checksum != pointerChecksum(c.pointer) {
				t.Fatal("recovery lost empty publication")
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type sealStopContext struct {
	context.Context
	stop error
}

func (c *sealStopContext) Err() error { return c.stop }

func TestSealCancellationDoesNotRecordWriteFailure(t *testing.T) {
	for _, stop := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(stop.Error(), func(t *testing.T) {
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, "cancel-seal", "v1"), "A")
			ctx := &sealStopContext{Context: context.Background()}
			c.opts.faultHook = func(point string) error {
				if point == "payload_write" {
					ctx.stop = stop
				}
				return nil
			}
			_, err := c.Seal(ctx, b)
			if !errors.Is(err, stop) {
				t.Fatalf("seal cancellation=%v", err)
			}
			failure := filepath.Join(c.root, "builds", digest([]byte(b.Operation)), "failure.json")
			if _, err := os.Stat(failure); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("cancellation wrote failure marker", err)
			}
			if b.Store.(*store).Err() != nil || c.pointer.Active != "" {
				t.Fatal("cancellation became a failed write or publication")
			}
		})
	}
}

func TestSealFailureRechecksRevokedClaim(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "revoke-seal", "v1"), "A")
	c.opts.faultHook = func(point string) error {
		if point == "payload_write" {
			b.attempt.claim.Store(nil)
			names, err := filepath.Glob(filepath.Join(c.root, "objects", ".inventory-*", "graph"))
			if err != nil || len(names) != 1 {
				t.Fatal(names, err)
			}
			if err := os.RemoveAll(names[0]); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}
	_, err := c.Seal(context.Background(), b)
	var typed *lifecycleError
	if !errors.As(err, &typed) {
		t.Fatal("seal did not report failure", err)
	}
	failure := filepath.Join(c.root, "builds", digest([]byte(b.Operation)), "failure.json")
	if _, err := os.Stat(failure); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("revoked owner wrote failure marker", err)
	}
}

func TestCloneCorpusRowsMoveRepositories(t *testing.T) {
	for _, replace := range []bool{false, true} {
		c := newCatalog(t)
		b := startBuild(t, c, requestFor(c, "clone-move", "v1"), "A")
		s := b.Store.(*store)
		row := graph.CloneCorpusRow{NodeID: "R:a", Shingles: []uint64{1, 2}, TokenCount: 12, Signature: "old", Finalized: true}
		if err := s.BulkSetCloneCorpus("R", []graph.CloneCorpusRow{row}); err != nil {
			t.Fatal(err)
		}
		row.Signature = "new"
		var err error
		if replace {
			err = s.ReplaceCloneCorpus("S", []graph.CloneCorpusRow{row})
		} else {
			err = s.BulkSetCloneCorpus("S", []graph.CloneCorpusRow{row})
		}
		if err != nil {
			t.Fatal(err)
		}
		if rows, err := s.CloneCorpusPage("R", "", 10); err != nil || len(rows) != 0 {
			t.Fatal("old repo retains row", rows, err)
		}
		if err := s.ResetCloneCorpus("R"); err != nil {
			t.Fatal(err)
		}
		if err := s.ReplaceCloneCorpus("R", nil); err != nil {
			t.Fatal(err)
		}
		row.RepoPrefix = "S"
		if rows, err := s.CloneCorpusPage("S", "", 10); err != nil || !reflect.DeepEqual(rows, []graph.CloneCorpusRow{row}) {
			t.Fatal("old cleanup changed new owner", rows, err)
		}
		publishBuild(t, c, b, changesFor(b.Version))
		pin := mustPin(t, c)
		owner, found, err := sidecarValue[string](baseRows{pin.Reader.(*store).db}, sidecarKey(cloneOwnerNS, row.NodeID))
		if err != nil || !found || owner != "S" {
			t.Fatal("seal lost clone owner", owner, found, err)
		}
	}
}

func TestIncomingAdjacencySortsKindsBeforeInsertionOrder(t *testing.T) {
	s := newBase(t)
	first := &graph.Edge{From: "first", To: "target", Kind: graph.EdgeImports, Line: 90}
	second := &graph.Edge{From: "second", To: "target", Kind: graph.EdgeCalls, Line: 80}
	third := &graph.Edge{From: "third", To: "target", Kind: graph.EdgeImports, Line: 1}
	s.AddBatch(nil, []*graph.Edge{first, second, third})
	want := []*graph.Edge{second, first, third}
	if got := s.GetInEdges("target"); !reflect.DeepEqual(got, want) {
		t.Fatalf("incoming=%+v want=%+v", got, want)
	}
	if got := s.GetInEdgesByNodeIDs([]string{"target"})["target"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("batched incoming=%+v want=%+v", got, want)
	}
}
