//go:build darwin || linux

package store_pebble

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestSealCopiesDenseGraphAcrossUnsyncedChunks(t *testing.T) {
	c := newCatalog(t)
	b, err := c.Begin(context.Background(), requestFor(c, "chunks", "V1"))
	if err != nil {
		t.Fatal(err)
	}
	nodes := make([]*graph.Node, 0, 130)
	contributions := make([]edgeContribution, 0, 258)
	for i := 129; i >= 0; i-- {
		id := fmt.Sprintf("node-%03d", i)
		nodes = append(nodes, &graph.Node{ID: id, Name: id, Kind: graph.KindFunction})
		if i > 0 {
			e := &graph.Edge{From: id, To: "node-000", Kind: graph.EdgeCalls, Line: i}
			contributions = append(contributions, edgeContribution{e, "one"}, edgeContribution{e, "two"})
		}
	}
	if err = b.Store.(*store).AddBatchChecked(nodes, nil); err != nil {
		t.Fatal(err)
	}
	if err = b.Store.(*store).addCanonicalEdges(contributions); err != nil {
		t.Fatal(err)
	}
	candidate := sealBuild(t, c, b)
	p, err := c.Prepare(context.Background(), candidate, changesFor(b.Version))
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Publish(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	pin := mustPin(t, c)
	if pin.Reader.NodeCount() != 130 || pin.Reader.EdgeCount() != 129 {
		t.Fatal("chunk or tail lost")
	}
	r := baseRows{pin.Reader.(*store).db}
	for i := 0; i < 130; i++ {
		local, err := r.local(logicalKey(fmt.Sprintf("node-%03d", i)))
		if err != nil || local != uint64(i+1) {
			t.Fatalf("node slot=%d err=%v", local, err)
		}
	}
	if err = r.scan([]byte{'E'}, func(key, _ []byte) (bool, error) {
		eid, err := keyWord(key, 0)
		if err != nil {
			return false, err
		}
		owners, err := r.owners(eid)
		if len(owners) != 2 {
			t.Errorf("edge %d owners=%v", eid, owners)
		}
		return err == nil, err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestValidatedSealIsReusedUntilNextIncarnation(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "validate-once", "V1"), "One")
	candidate := sealBuild(t, c, b)
	if _, err := c.Prepare(context.Background(), candidate, changesFor(b.Version)); err != nil {
		t.Fatal(err)
	}
	sealPath := filepath.Join(c.root, "objects", candidate.reference.Seal, "seal.json")
	if err := os.Chmod(sealPath, 0000); err != nil {
		t.Skipf("permission fixture unavailable: %v", err)
	}
	defer func() {
		if err := os.Chmod(sealPath, 0600); err != nil {
			t.Error(err)
		}
	}()
	f, err := os.Open(sealPath)
	if err == nil {
		_ = f.Close()
		t.Skip("permission fixture cannot deny reads for this user")
	}
	if _, err = c.Prepare(context.Background(), candidate, changesFor(b.Version)); err != nil {
		t.Fatalf("second Prepare reread a validated seal: %v", err)
	}
	if err = os.Chmod(sealPath, 0600); err != nil {
		t.Fatal(err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(sealPath, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	fresh, err := openCatalog(c.root, catalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := fresh.Close(); err != nil {
			t.Error(err)
		}
	}()
	wantKind(t, fresh.validateSeal(candidate.reference), corruptPayload)
}
