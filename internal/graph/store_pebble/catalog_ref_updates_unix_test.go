//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/storage"
)

func TestRefViewUpdateTextRefusalsLeaveAllRecordsUnchanged(t *testing.T) {
	c := newCatalog(t)
	nativeCatalogFixture(t, c)
	id := nativeRefGeneration(t, c)
	v := nativeRef(t, c, "text")
	b := nativeRefBuild(v, "build")
	_, err := c.ClaimRefViewBuild(t.Context(), b, 0)
	checkContract(t, err)
	bad := string([]byte{255})
	cases := []struct {
		name string
		call func() error
	}{
		{"desire", func() error {
			return c.UpdateRefViewDesire(t.Context(), storage.UpdateRefViewDesireRequest{RefViewID: v.RefViewID, State: storage.RefViewPending, DesiredTree: bad})
		}},
		{"adopt", func() error {
			req := refAdoption(v, b, id)
			req.ActiveCommit = bad
			return c.AdoptRefViewGeneration(t.Context(), req)
		}},
		{"selection", func() error {
			return c.TouchRefViewSelection(t.Context(), storage.TouchRefViewSelectionRequest{RefViewID: v.RefViewID, ExpectedRouteEpoch: v.RouteEpoch, ActiveRef: bad})
		}},
		{"fail", func() error {
			return c.FailRefView(t.Context(), storage.FailRefViewRequest{RefViewID: v.RefViewID, ExpectedRouteEpoch: v.RouteEpoch, LastError: bad})
		}},
		{"complete", func() error {
			return c.CompleteRefViewBuild(t.Context(), storage.CompleteRefViewBuildRequest{BuildID: b.BuildID, BuildToken: b.BuildToken, State: storage.ViewGenerationFailed, Error: bad})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before, files := c.pointer, fileNames(t, c.root)
			if err := tc.call(); !errors.Is(err, storage.ErrCatalogInvalidValue) {
				t.Fatal(err)
			}
			nativeUnchanged(t, c, before, files)
			if readRef(t, c, v.RefViewID) != v || readRefBuild(t, c, b.BuildID) != b {
				t.Fatal("invalid text changed stored values")
			}
		})
	}
}
func TestCatalogReferenceAnnouncementsFollowCommittedChanges(t *testing.T) {
	c := newCatalog(t)
	nativeCatalogFixture(t, c)
	first := startBuild(t, c, requestFor(c, "notice-1", "V1"), "one")
	publishBuild(t, c, first, changesFor(first.Version))
	id1 := first.Store.(*store).ViewGeneration()
	second := startBuild(t, c, requestFor(c, "notice-2", "V2"), "two")
	publishBuild(t, c, second, changesFor(second.Version))
	id2 := second.Store.(*store).ViewGeneration()
	route := storage.CheckoutRoute{CheckoutID: "checkout-R", GraphID: "graph-R", CommitGenerationID: id1, DirtyGenerationID: id1, State: storage.RouteActive, RouteEpoch: 5}
	checkContract(t, c.UpsertCheckoutRoute(t.Context(), route))
	var notices []storage.GenerationReferenceRelease
	storage.OnGenerationReferencesReleased(func(notice storage.GenerationReferenceRelease) {
		// A bounded probe proves the callback is outside catalog exclusion. A bad
		// implementation can finish unwinding rather than hanging test cleanup.
		done := make(chan error, 1)
		go func() { _, _, err := c.GetCheckoutRoute(context.Background(), route.CheckoutID); done <- err }()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(2 * time.Second):
			t.Error("observer could not read committed catalog")
		}
		notices = append(notices, notice)
	})
	t.Cleanup(func() { storage.OnGenerationReferencesReleased(nil) })
	expect := func(want []storage.GenerationReferenceRelease) {
		t.Helper()
		if !reflect.DeepEqual(notices, want) {
			t.Fatalf("notices %+v want %+v", notices, want)
		}
		notices = nil
	}
	route.CommitGenerationID, route.DirtyGenerationID = id2, id2
	checkContract(t, c.UpsertCheckoutRoute(t.Context(), route))
	expect([]storage.GenerationReferenceRelease{{Released: []int64{id1}}})
	checkContract(t, c.UpsertCheckoutRoute(t.Context(), route))
	expect(nil)
	flip := storage.FlipCheckoutRouteRequest{CheckoutID: route.CheckoutID, GraphID: route.GraphID, ExpectedRouteEpoch: route.RouteEpoch, CommitGenerationID: id1, State: storage.RouteActive}
	checkContract(t, c.FlipCheckoutRoute(t.Context(), flip))
	expect([]storage.GenerationReferenceRelease{{Released: []int64{id2}}})
	if err := c.FlipCheckoutRoute(t.Context(), flip); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	expect(nil)
	route.CommitGenerationID = 999999
	if err := c.UpsertCheckoutRoute(t.Context(), route); !errors.Is(err, storage.ErrCatalogNotFound) {
		t.Fatal(err)
	}
	expect(nil)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.DeleteCheckoutRoute(cancelled, route.CheckoutID); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	expect(nil)
	checkContract(t, c.DeleteCheckoutRoute(t.Context(), route.CheckoutID))
	expect([]storage.GenerationReferenceRelease{{Any: true}})
	if err := c.DeleteCheckoutRoute(t.Context(), route.CheckoutID); !errors.Is(err, storage.ErrCatalogNotFound) {
		t.Fatal(err)
	}
	expect(nil)
	v := nativeRef(t, c, "notice")
	req := refAdoption(v, storage.RefViewBuild{}, id1)
	checkContract(t, c.AdoptRefViewGeneration(t.Context(), req))
	expect([]storage.GenerationReferenceRelease{{Any: true}})
	if err := c.AdoptRefViewGeneration(t.Context(), req); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	expect(nil)
	checkContract(t, c.DeleteRefView(t.Context(), v.RefViewID))
	expect([]storage.GenerationReferenceRelease{{Any: true}})
	if err := c.DeleteRefView(t.Context(), v.RefViewID); !errors.Is(err, storage.ErrCatalogNotFound) {
		t.Fatal(err)
	}
	expect(nil)
	route.CommitGenerationID = id1
	checkContract(t, c.UpsertCheckoutRoute(t.Context(), route))
	expect(nil)
	c.opts.faultHook = func(point string) error {
		if point == "pointer_replace" {
			return errors.New("stop")
		}
		return nil
	}
	route.CommitGenerationID = id2
	if err := c.UpsertCheckoutRoute(t.Context(), route); err == nil {
		t.Fatal("fault ignored")
	}
	expect(nil)
}
