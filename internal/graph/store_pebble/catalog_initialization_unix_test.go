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
	aliases := []string{"pointer_write", "pointer_sync", "pointer_replace", "pointer_parent_sync"}
	for index, point := range aliases {
		t.Run(point, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "store")
			stopped := errors.New("initial native alias stopped")
			var seen []string
			c, err := openCatalog(root, catalogOptions{faultHook: func(got string) error {
				seen = append(seen, got)
				if got == point {
					return stopped
				}
				return nil
			}})
			if c != nil || !errors.Is(err, stopped) {
				t.Fatal("initial alias did not stop open", c, err)
			}
			if !reflect.DeepEqual(seen, aliases[:index+1]) {
				t.Fatal("initial aliases changed order", seen)
			}
			c, err = openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, c.Close()) }()
			if c.pointer.Active != "" || c.manifest.Epoch != 0 || c.pointer.Checksum != pointerChecksum(c.pointer) {
				t.Fatal("reopen lost the complete empty selection")
			}
			build, err := c.Begin(t.Context(), requestFor(c, "after-init-stop", "one"))
			checkContract(t, err)
			if build == nil || build.Store == nil || build.attempt.record.Generation != 1 {
				t.Fatal("reopened E0 is not usable")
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
			var failure buildFailure
			if _, err := c.readMetadata("failure", digest([]byte(b.Operation)), &failure); !errors.Is(err, os.ErrNotExist) {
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
	var failure buildFailure
	if _, err := c.readMetadata("failure", digest([]byte(b.Operation)), &failure); !errors.Is(err, os.ErrNotExist) {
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
