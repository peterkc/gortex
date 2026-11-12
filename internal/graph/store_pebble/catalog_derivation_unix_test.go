//go:build darwin || linux

package store_pebble

import (
	"github.com/zzet/gortex/internal/graph"
	"runtime"
	"testing"
	"time"
)

func TestStaleDerivationMappingDoesNotBlockPayloadWrites(t *testing.T) {
	c := newCatalog(t)
	id, s := copyDestination(t, c, "ready")
	checkContract(t, s.WriteDerivationStamps(t.Context(), map[string]int{"pass": 1}))
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 20))
	root := c.root
	checkContract(t, c.Close())
	opened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, opened.Close()) }()
	opened.mapMu.Lock()
	mapped := make(chan error, 1)
	go func() { _, err := opened.primary.GenerationsWithStaleDerivation(t.Context(), "pass", 2); mapped <- err }()
	deadline := time.Now().Add(3 * time.Second)
	entered := false
	for time.Now().Before(deadline) {
		opened.mu.Lock()
		entered = len(opened.pins) > 0
		opened.mu.Unlock()
		if entered {
			break
		}
		runtime.Gosched()
	}
	written := make(chan error, 1)
	go func() {
		written <- opened.primary.AddBatchChecked([]*graph.Node{{ID: "R:writer", RepoPrefix: "R"}}, nil)
	}()
	blocked := false
	select {
	case err := <-written:
		checkContract(t, err)
	case <-time.After(3 * time.Second):
		blocked = true
	}
	opened.mapMu.Unlock()
	select {
	case err := <-mapped:
		checkContract(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("mapping did not finish")
	}
	if blocked {
		select {
		case err := <-written:
			checkContract(t, err)
		case <-time.After(3 * time.Second):
			t.Fatal("writer did not finish")
		}
	}
	if !entered || blocked {
		t.Fatal("payload writer waited for generation mapping", entered, blocked)
	}
}
