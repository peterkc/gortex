//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"math"
	"reflect"
	"sync"
	"testing"

	"github.com/zzet/gortex/internal/storage"
)

// The six exact route methods on indexer.CheckoutCatalog/reconcile.Catalog.
var _ interface {
	GetCheckoutRoute(context.Context, string) (storage.CheckoutRoute, bool, error)
	GetCheckoutRoutes(context.Context, []string) (map[string]storage.CheckoutRoute, error)
	UpsertCheckoutRoute(context.Context, storage.CheckoutRoute) error
	FlipCheckoutRoute(context.Context, storage.FlipCheckoutRouteRequest) error
	FlipCheckoutRouteSlot(context.Context, storage.FlipCheckoutRouteSlotRequest) error
	DeleteCheckoutRoute(context.Context, string) error
} = (*catalog)(nil)

// Complete existing mcp.checkoutRouteReader seam, on the native store too.
var _ interface {
	GetCheckoutRoute(context.Context, string) (storage.CheckoutRoute, bool, error)
} = (*store)(nil)

func nativeRoute(t *testing.T, c *catalog, id int64) storage.CheckoutRoute {
	t.Helper()
	_, checkout, g := nativeCatalogFixture(t, c)
	r := storage.CheckoutRoute{CheckoutID: checkout.CheckoutID, GraphID: g.GraphID, CommitGenerationID: id, RouteEpoch: 4, State: storage.RouteActive}
	checkContract(t, c.UpsertCheckoutRoute(t.Context(), r))
	return r
}
func readRoute(t *testing.T, c *catalog, id string) storage.CheckoutRoute {
	t.Helper()
	r, found, err := c.GetCheckoutRoute(t.Context(), id)
	checkContract(t, err)
	if !found {
		t.Fatal("missing route", id)
	}
	return r
}
func TestCheckoutRoutesReadInstallRestartAndDelete(t *testing.T) {
	c := newCatalog(t)
	id := nativeRefGeneration(t, c)
	r := nativeRoute(t, c, id)
	got, found, err := c.primary.GetCheckoutRoute(t.Context(), r.CheckoutID)
	if err != nil || !found || got != r {
		t.Fatal(got, found, err)
	}
	before, files := c.pointer, fileNames(t, c.root)
	checkContract(t, c.UpsertCheckoutRoute(t.Context(), r))
	nativeUnchanged(t, c, before, files)
	ids := make([]string, 1100)
	for i := range ids {
		ids[i] = r.CheckoutID
	}
	ids[0] = ""
	ids[100] = "missing"
	rows, err := c.GetCheckoutRoutes(t.Context(), ids)
	checkContract(t, err)
	if !reflect.DeepEqual(rows, map[string]storage.CheckoutRoute{r.CheckoutID: r}) {
		t.Fatal(rows)
	}
	delete(rows, r.CheckoutID)
	if readRoute(t, c, r.CheckoutID) != r {
		t.Fatal("aliased map")
	}
	empty, err := c.GetCheckoutRoutes(t.Context(), nil)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatal(empty, err)
	}
	if got, found, err := c.GetCheckoutRoute(t.Context(), "missing"); err != nil || found || got != (storage.CheckoutRoute{}) {
		t.Fatal(got, found, err)
	}
	// A different checkout can share a payload without sharing its route record.
	checkout, _, err := c.GetCheckout(t.Context(), r.CheckoutID)
	checkContract(t, err)
	checkout.CheckoutID = "other"
	checkout.AdminName = "other"
	checkContract(t, c.AllocateCheckout(t.Context(), checkout))
	other := r
	other.CheckoutID = checkout.CheckoutID
	other.DirtyGenerationID = id
	checkContract(t, c.UpsertCheckoutRoute(t.Context(), other))
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	if readRoute(t, reopened, r.CheckoutID) != r || readRoute(t, reopened, other.CheckoutID) != other {
		t.Fatal("restart changed route")
	}
	checkContract(t, reopened.DeleteCheckoutRoute(t.Context(), r.CheckoutID))
	if readRoute(t, reopened, other.CheckoutID) != other || reopened.primary.AtGenerationStore(id).GetNode("R:a") == nil {
		t.Fatal("deleted shared record or payload")
	}
	before, files = reopened.pointer, fileNames(t, reopened.root)
	if err := reopened.DeleteCheckoutRoute(t.Context(), r.CheckoutID); !errors.Is(err, storage.ErrCatalogNotFound) {
		t.Fatal(err)
	}
	nativeUnchanged(t, reopened, before, files)
	checkContract(t, reopened.UpsertCheckoutRoute(t.Context(), r))
}
func TestCheckoutRouteFlipsPreserveOtherSlotAndEpoch(t *testing.T) {
	c := newCatalog(t)
	id := nativeRefGeneration(t, c)
	r := nativeRoute(t, c, id)
	req := storage.FlipCheckoutRouteRequest{CheckoutID: r.CheckoutID, ExpectedRouteEpoch: r.RouteEpoch, GraphID: "other-graph", DirtyGenerationID: id, State: storage.RoutePending}
	checkContract(t, c.FlipCheckoutRoute(t.Context(), req))
	r.GraphID = req.GraphID
	r.CommitGenerationID = 0
	r.DirtyGenerationID = id
	r.State = req.State
	r.RouteEpoch++
	if readRoute(t, c, r.CheckoutID) != r {
		t.Fatal("whole flip", readRoute(t, c, r.CheckoutID))
	}
	before, files := c.pointer, fileNames(t, c.root)
	if err := c.FlipCheckoutRoute(t.Context(), req); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	for _, slot := range []storage.RouteSlot{storage.RouteSlotCommit, storage.RouteSlotDirty, storage.RouteSlotCommit} {
		value := id
		if slot == storage.RouteSlotDirty {
			value = 0
		}
		checkContract(t, c.FlipCheckoutRouteSlot(t.Context(), storage.FlipCheckoutRouteSlotRequest{CheckoutID: r.CheckoutID, ExpectedRouteEpoch: r.RouteEpoch, Slot: slot, GenerationID: value, State: storage.RouteActive}))
		r.RouteEpoch++
		r.State = storage.RouteActive
		if slot == storage.RouteSlotCommit {
			r.CommitGenerationID = value
		} else {
			r.DirtyGenerationID = value
		}
		if readRoute(t, c, r.CheckoutID) != r {
			t.Fatal("slot changed sibling", slot, readRoute(t, c, r.CheckoutID), r)
		}
	}
	before, files = c.pointer, fileNames(t, c.root)
	if err := c.FlipCheckoutRouteSlot(t.Context(), storage.FlipCheckoutRouteSlotRequest{CheckoutID: r.CheckoutID, ExpectedRouteEpoch: r.RouteEpoch - 1, Slot: storage.RouteSlotDirty, State: storage.RouteRetired}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
}
func TestCheckoutRouteConcurrentFlipsChooseOneCompleteWinner(t *testing.T) {
	c := newCatalog(t)
	id := nativeRefGeneration(t, c)
	r := nativeRoute(t, c, id)
	requests := []storage.FlipCheckoutRouteRequest{{CheckoutID: r.CheckoutID, ExpectedRouteEpoch: r.RouteEpoch, GraphID: "winner-a", CommitGenerationID: id, State: storage.RouteActive}, {CheckoutID: r.CheckoutID, ExpectedRouteEpoch: r.RouteEpoch, GraphID: "winner-b", DirtyGenerationID: id, State: storage.RoutePending}}
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() { errs[i] = c.FlipCheckoutRoute(t.Context(), requests[i]) })
	}
	wg.Wait()
	wins := 0
	for i, err := range errs {
		if err == nil {
			wins++
			want := storage.CheckoutRoute{CheckoutID: r.CheckoutID, GraphID: requests[i].GraphID, CommitGenerationID: requests[i].CommitGenerationID, DirtyGenerationID: requests[i].DirtyGenerationID, RouteEpoch: r.RouteEpoch + 1, State: requests[i].State}
			if readRoute(t, c, r.CheckoutID) != want {
				t.Fatal("mixed winner")
			}
		} else if !errors.Is(err, storage.ErrCatalogStaleGuard) {
			t.Fatal(err)
		}
	}
	if wins != 1 {
		t.Fatal(wins)
	}
}
func TestCheckoutRouteRejectsUnadmittedGraphAndGenerations(t *testing.T) {
	for _, kind := range []string{"upsert", "upsert-commit", "flip", "flip-commit", "slot", "slot-commit"} {
		for _, why := range []string{"graph", "missing", "retiring"} {
			t.Run(kind+"-"+why, func(t *testing.T) {
				c := newCatalog(t)
				id := nativeRefGeneration(t, c)
				r := nativeRoute(t, c, 0)
				next := id
				target := r.GraphID
				want := storage.ErrCatalogGraphClosing
				switch why {
				case "graph":
					g, _, err := c.GetDedicatedGraph(t.Context(), r.GraphID)
					checkContract(t, err)
					g.State = storage.DedicatedGraphClosing
					checkContract(t, c.UpsertDedicatedGraph(t.Context(), g))
					next = 0
				case "missing":
					next = 999
					want = storage.ErrCatalogNotFound
				case "retiring":
					c.manifest.CleanupFences[c.manifest.SealedGenerations[id].Version.key()] = "fence"
					want = storage.ErrCatalogGenerationRetiring
				}
				before, files := c.pointer, fileNames(t, c.root)
				var err error
				switch kind {
				case "upsert", "upsert-commit":
					r.DirtyGenerationID = next
					if kind == "upsert-commit" {
						r.CommitGenerationID, r.DirtyGenerationID = next, 0
					}
					err = c.UpsertCheckoutRoute(t.Context(), r)
				case "flip", "flip-commit":
					req := storage.FlipCheckoutRouteRequest{CheckoutID: r.CheckoutID, GraphID: target, ExpectedRouteEpoch: r.RouteEpoch, DirtyGenerationID: next, State: storage.RouteActive}
					if kind == "flip-commit" {
						req.CommitGenerationID, req.DirtyGenerationID = next, 0
					}
					err = c.FlipCheckoutRoute(t.Context(), req)
				case "slot", "slot-commit":
					slot := storage.RouteSlotDirty
					if kind == "slot-commit" {
						slot = storage.RouteSlotCommit
					}
					err = c.FlipCheckoutRouteSlot(t.Context(), storage.FlipCheckoutRouteSlotRequest{CheckoutID: r.CheckoutID, ExpectedRouteEpoch: r.RouteEpoch, Slot: slot, GenerationID: next, State: storage.RouteActive})
				}
				if !errors.Is(err, want) {
					t.Fatal(err)
				}
				nativeUnchanged(t, c, before, files)
			})
		}
	}
}
func TestCheckoutRouteInvalidMissingAndExhaustedRequestsLeaveNoFiles(t *testing.T) {
	c := newCatalog(t)
	r := nativeRoute(t, c, 0)
	before, files := c.pointer, fileNames(t, c.root)
	for _, bad := range []storage.CheckoutRoute{{GraphID: "g", State: storage.RoutePending}, {CheckoutID: r.CheckoutID, State: storage.RoutePending}, {CheckoutID: r.CheckoutID, GraphID: r.GraphID, State: "bad"}, {CheckoutID: "missing", GraphID: r.GraphID, State: storage.RoutePending}} {
		if err := c.UpsertCheckoutRoute(t.Context(), bad); !errors.Is(err, storage.ErrCatalogInvalidValue) {
			t.Fatal(err)
		}
		nativeUnchanged(t, c, before, files)
	}
	if err := c.FlipCheckoutRoute(t.Context(), storage.FlipCheckoutRouteRequest{CheckoutID: r.CheckoutID, State: storage.RouteActive}); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	for _, bad := range []storage.FlipCheckoutRouteSlotRequest{{Slot: storage.RouteSlotCommit, State: storage.RouteActive}, {CheckoutID: r.CheckoutID, Slot: "bad", State: storage.RouteActive}, {CheckoutID: r.CheckoutID, Slot: storage.RouteSlotDirty, State: "bad"}} {
		if err := c.FlipCheckoutRouteSlot(t.Context(), bad); !errors.Is(err, storage.ErrCatalogInvalidValue) {
			t.Fatal(err)
		}
	}
	if err := c.DeleteCheckoutRoute(t.Context(), ""); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	if err := c.FlipCheckoutRoute(t.Context(), storage.FlipCheckoutRouteRequest{CheckoutID: "missing", GraphID: r.GraphID, State: storage.RouteActive}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	if err := c.FlipCheckoutRouteSlot(t.Context(), storage.FlipCheckoutRouteSlotRequest{CheckoutID: "missing", Slot: storage.RouteSlotDirty, State: storage.RouteActive}); !errors.Is(err, storage.ErrCatalogNotFound) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := c.GetCheckoutRoute(cancelled, r.CheckoutID); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := c.GetCheckoutRoutes(cancelled, []string{r.CheckoutID}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := c.UpsertCheckoutRoute(cancelled, r); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	r.RouteEpoch = math.MaxInt64
	checkContract(t, c.UpsertCheckoutRoute(t.Context(), r))
	before, files = c.pointer, fileNames(t, c.root)
	if err := c.FlipCheckoutRoute(t.Context(), storage.FlipCheckoutRouteRequest{CheckoutID: r.CheckoutID, ExpectedRouteEpoch: r.RouteEpoch, GraphID: r.GraphID, State: storage.RouteActive}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	if err := c.FlipCheckoutRouteSlot(t.Context(), storage.FlipCheckoutRouteSlotRequest{CheckoutID: r.CheckoutID, ExpectedRouteEpoch: r.RouteEpoch, Slot: storage.RouteSlotDirty, State: storage.RouteActive}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	var absent *store
	if _, _, err := absent.GetCheckoutRoute(t.Context(), r.CheckoutID); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	standalone := newBase(t)
	if _, _, err := standalone.GetCheckoutRoute(t.Context(), r.CheckoutID); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
}
func TestCheckoutRouteFlipFaultsRecoverWholeRoute(t *testing.T) {
	for _, point := range baseFaultPoints[7:] {
		t.Run(point, func(t *testing.T) {
			c := newCatalog(t)
			id := nativeRefGeneration(t, c)
			r := nativeRoute(t, c, id)
			req := storage.FlipCheckoutRouteRequest{CheckoutID: r.CheckoutID, ExpectedRouteEpoch: r.RouteEpoch, GraphID: "new-graph", DirtyGenerationID: id, State: storage.RoutePending}
			c.opts.faultHook = func(name string) error {
				if name == point {
					return errors.New("stop")
				}
				return nil
			}
			if err := c.FlipCheckoutRoute(t.Context(), req); err == nil {
				t.Fatal("fault not reached")
			}
			c.opts.faultHook = nil
			root := c.root
			checkContract(t, c.Close())
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			want := r
			if point == "pointer_replace" || point == "pointer_parent_sync" {
				want.GraphID = req.GraphID
				want.CommitGenerationID = 0
				want.DirtyGenerationID = id
				want.RouteEpoch++
				want.State = req.State
			}
			if readRoute(t, reopened, r.CheckoutID) != want {
				t.Fatal("partial route", readRoute(t, reopened, r.CheckoutID), want)
			}
		})
	}
}
func TestRouteReferenceReleaseFindsOnlyLostPositiveIDs(t *testing.T) {
	cases := []struct {
		old, next storage.CheckoutRoute
		want      []int64
	}{
		{storage.CheckoutRoute{}, storage.CheckoutRoute{}, nil},
		{storage.CheckoutRoute{CommitGenerationID: -1}, storage.CheckoutRoute{}, nil},
		{storage.CheckoutRoute{CommitGenerationID: 1, DirtyGenerationID: 1}, storage.CheckoutRoute{}, []int64{1}},
		{storage.CheckoutRoute{CommitGenerationID: 1, DirtyGenerationID: 2}, storage.CheckoutRoute{CommitGenerationID: 2, DirtyGenerationID: 1}, nil},
		{storage.CheckoutRoute{CommitGenerationID: 1, DirtyGenerationID: 2}, storage.CheckoutRoute{CommitGenerationID: 3, DirtyGenerationID: 2}, []int64{1}},
		{storage.CheckoutRoute{CommitGenerationID: 1, DirtyGenerationID: 2}, storage.CheckoutRoute{}, []int64{1, 2}},
	}
	for _, test := range cases {
		if got := nativeReleasedRoutes(test.old, test.next); !reflect.DeepEqual(got, test.want) {
			t.Fatal(got, test.want)
		}
	}
}
func TestCheckoutRouteManifestRejectsBrokenIdentityAndParent(t *testing.T) {
	c := newCatalog(t)
	r := nativeRoute(t, c, 0)
	for _, which := range []string{"identity", "parent", "state"} {
		t.Run(which, func(t *testing.T) {
			m := cloneManifest(c.manifest)
			switch which {
			case "identity":
				m.Records[nativeCatalogKey("route", "wrong")] = m.Records[nativeCatalogKey("route", r.CheckoutID)]
				delete(m.Records, nativeCatalogKey("route", r.CheckoutID))
			case "parent":
				delete(m.Records, nativeCatalogKey("checkout", r.CheckoutID))
			case "state":
				bad := r
				bad.State = "bad"
				checkContract(t, nativeCatalogPut(&m, nativeCatalogKey("route", r.CheckoutID), bad))
			}
			if err := validateManifest(m); err == nil {
				t.Fatal("bad route accepted")
			}
		})
	}
}
