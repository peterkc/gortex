//go:build darwin || linux

package store_pebble

import (
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/storage"
)

func TestUnsealedNativeSelectionReopensLikeSQLiteInNewProcess(t *testing.T) {
	c := newCatalog(t)
	family, checkout, graph := nativeCatalogFixture(t, c)
	req := fullPayloadRequest()
	id, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), req)
	checkContract(t, err)
	route := storage.CheckoutRoute{CheckoutID: checkout.CheckoutID, GraphID: graph.GraphID, CommitGenerationID: id, DirtyGenerationID: id, RouteEpoch: 3, State: storage.RouteActive}
	checkContract(t, c.UpsertCheckoutRoute(t.Context(), route))
	graph.ActiveGenerationID = id
	checkContract(t, c.UpsertDedicatedGraph(t.Context(), graph))
	root := c.root
	checkContract(t, c.Close())

	// SQLite is the expected value: a catalog reference is not a seal or a
	// transfer of the old process's writer authority.
	sqlPath := filepath.Join(t.TempDir(), "expected.sqlite")
	sql, err := store_sqlite.Open(sqlPath)
	checkContract(t, err)
	sc := sql.Catalog()
	checkContract(t, sc.UpsertRepositoryFamily(t.Context(), family))
	checkContract(t, sc.AllocateCheckout(t.Context(), checkout))
	graph.ActiveGenerationID = 0
	checkContract(t, sc.UpsertDedicatedGraph(t.Context(), graph))
	generation := generationFromRequest(0, req)
	sqlID, err := sc.CreateViewGeneration(t.Context(), generation)
	checkContract(t, err)
	if sqlID != id {
		t.Fatal("fresh backends allocated different first identities", sqlID, id)
	}
	checkContract(t, sc.UpsertCheckoutRoute(t.Context(), route))
	graph.ActiveGenerationID = sqlID
	checkContract(t, sc.UpsertDedicatedGraph(t.Context(), graph))
	checkContract(t, sql.Close())
	sql, err = store_sqlite.Open(sqlPath)
	checkContract(t, err)
	defer func() { checkContract(t, sql.Close()) }()
	got, found, err := sql.Catalog().GetCheckoutRoute(t.Context(), checkout.CheckoutID)
	checkContract(t, err)
	if !found || got != route {
		t.Fatal("SQLite changed the unsealed route", got)
	}
	recoveryProcess(t, root, "unsealed-selection", "")
}

func verifyUnsealedSelectionProcess(t *testing.T, c *catalog) {
	t.Helper()
	route, found, err := c.GetCheckoutRoute(t.Context(), "checkout-R")
	checkContract(t, err)
	want := storage.CheckoutRoute{CheckoutID: "checkout-R", GraphID: "graph-R", CommitGenerationID: 1, DirtyGenerationID: 1, RouteEpoch: 3, State: storage.RouteActive}
	if !found || route != want || c.pointer.Witness.RecoveredFrom != "" || len(c.manifest.SealedGenerations) != 0 {
		t.Fatal("restart changed, sealed or recovered the unsealed selection", route)
	}
	graph, found, err := c.GetDedicatedGraph(t.Context(), "graph-R")
	checkContract(t, err)
	if !found || graph.ActiveGenerationID != 1 {
		t.Fatal("restart changed graph selection", graph)
	}
	generation, found, err := c.GetViewGeneration(t.Context(), 1)
	checkContract(t, err)
	if !found || generation.State != storage.ViewGenerationBuilding {
		t.Fatal("restart changed building identity", generation)
	}
	if c.primary.AtGenerationStore(1) != nil {
		t.Fatal("catalog reference transferred abandoned writer authority")
	}
	// A later metadata transition must work, but may not publish the abandoned
	// mutable payload or turn it into an empty successful graph.
	checkContract(t, c.FlipCheckoutRouteSlot(t.Context(), storage.FlipCheckoutRouteSlotRequest{CheckoutID: route.CheckoutID, ExpectedRouteEpoch: route.RouteEpoch, Slot: storage.RouteSlotDirty, State: storage.RouteActive}))
}

func TestNativeUnsealedRootKindsDoNotRequireASealedPayload(t *testing.T) {
	c := newCatalog(t)
	for _, kind := range []string{"graph", "ref", "route"} {
		t.Run(kind, func(t *testing.T) {
			m := emptyManifest()
			m.GenerationHighWater = 7
			key := nativeCatalogKey(kind, "root")
			switch kind {
			case "graph":
				checkContract(t, nativeCatalogPut(&m, key, storage.DedicatedGraph{ActiveGenerationID: 7}))
			case "ref":
				checkContract(t, nativeCatalogPut(&m, key, storage.RefView{ActiveGenerationID: 7}))
			case "route":
				checkContract(t, nativeCatalogPut(&m, key, storage.CheckoutRoute{CommitGenerationID: 7, DirtyGenerationID: 7, State: storage.RouteActive}))
			}
			checkContract(t, c.validateRecoverySelection(m))
		})
	}
}
