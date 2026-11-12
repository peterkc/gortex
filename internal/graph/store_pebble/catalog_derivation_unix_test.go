//go:build darwin || linux

package store_pebble

import (
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/storage"
	"path/filepath"
	"reflect"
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

func TestAbandonedBuildingDerivationIsListedWithoutBorrowAndSkippedByCorrection(t *testing.T) {
	c := newCatalog(t)
	id, s := copyDestination(t, c, "abandoned")
	checkContract(t, s.WriteDerivationStamps(t.Context(), map[string]int{"pass": 7}))
	root := c.root
	checkContract(t, c.Close())
	opened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, opened.Close()) }()
	rows, err := opened.primary.GenerationsWithStaleDerivation(t.Context(), "pass", 8)
	checkContract(t, err)
	if !reflect.DeepEqual(rows, []storage.StaleDerivationGeneration{{GenerationID: id, State: storage.ViewGenerationBuilding, Version: 0}}) {
		t.Fatal(rows)
	}
	sqlitePath := filepath.Join(t.TempDir(), "s.sqlite")
	ss, err := store_sqlite.Open(sqlitePath)
	checkContract(t, err)
	sid, sh, err := ss.BeginPayloadGenerationStore(t.Context(), fullPayloadRequest())
	checkContract(t, err)
	checkContract(t, sh.(*store_sqlite.Store).WriteDerivationStamps(t.Context(), map[string]int{"pass": 7}))
	checkContract(t, ss.Close())
	ss, err = store_sqlite.Open(sqlitePath)
	checkContract(t, err)
	defer func() { checkContract(t, ss.Close()) }()
	exact, err := ss.GenerationsWithStaleDerivation(t.Context(), "pass", 8)
	checkContract(t, err)
	if len(exact) != 1 || exact[0].Version != 7 {
		t.Fatal(exact)
	} // Explicitly retained parity difference.
	for _, fixture := range []struct {
		name    string
		store   graph.Store
		catalog indexer.CheckoutCatalog
		id      int64
	}{{"pebble", opened.primary, opened, id}, {"sqlite", ss, ss.Catalog(), sid}} {
		t.Run(fixture.name, func(t *testing.T) {
			lifecycle, err := indexer.NewCheckoutLifecycle(indexer.CheckoutLifecycleConfig{Graph: fixture.store, Catalog: fixture.catalog, MultiIndexer: &indexer.MultiIndexer{}})
			checkContract(t, err)
			defer func() { checkContract(t, lifecycle.Close()) }()
			lifecycle.DeferPrewarmsUntilCorrected(t.Context())
			// The consumer exposes no deferral diagnostic. Inspect only its scalar and
			// map membership, without unsafe access or changing the consumer API.
			deferral := reflect.ValueOf(lifecycle).Elem().FieldByName("prewarmDeferral")
			if !deferral.FieldByName("active").Bool() || !deferral.FieldByName("stale").MapIndex(reflect.ValueOf(fixture.id)).IsValid() {
				t.Fatal("building ID not deferred")
			}
			report, err := lifecycle.CorrectStaleDerivations(t.Context())
			checkContract(t, err)
			if report.Stale != 2 || report.Skipped != 2 || report.Corrected != 0 {
				t.Fatal(report)
			}
		})
	}
}
