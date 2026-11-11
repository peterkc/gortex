//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestEdgePersistenceSealAndSealedWriteRefusal(t *testing.T) {
	c, err := openCatalog(filepath.Join(t.TempDir(), "store"), catalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); !errors.Is(err, storage.ErrPayloadGenerationSealed) {
			t.Error("close did not retain sealed refusal", err)
		}
	})
	b := startBuild(t, c, requestFor(c, "persist-edge", "v1"), "A")
	s := b.Store.(*store)
	e := s.GetOutEdges("R:a")[0]
	e.Confidence = .42
	s.PersistEdgeAttributes(e)
	publishBuild(t, c, b, changesFor(b.Version))
	if got := mustPin(t, c).Reader.GetOutEdges("R:a")[0]; got.Confidence != .42 {
		t.Fatal("seal dropped persisted confidence")
	}
	for _, operation := range []func(){func() { s.PersistEdgeAttributes(e) }, func() { s.PersistEdgeAttributesBatch([]*graph.Edge{e}) }, func() { s.PersistEdgeTerminalStamps([]*graph.Edge{e}) }} {
		func() {
			defer func() {
				if recover() == nil {
					t.Error("sealed persistence succeeded")
				}
			}()
			operation()
		}()
	}
	if err := s.Err(); err == nil {
		t.Fatal("void refusal not retained")
	}
	if got := mustPin(t, c).Reader.GetOutEdges("R:a")[0]; got.Confidence != .42 {
		t.Fatal("sealed refusal changed mapped graph")
	}
	// The failed sealed handle is not eligible to seal again.
	if _, err := c.Seal(context.Background(), b); err == nil {
		t.Fatal("failed sealed handle resealed")
	}
}
