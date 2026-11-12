//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/zzet/gortex/internal/storage"
)

// Exact ref-view seams of indexer.CheckoutCatalog and reconcile.Catalog.
// The rest of those catalog interfaces is deliberately not exposed yet.
var _ interface {
	GetOrCreateRefView(context.Context, storage.RefView) (storage.RefView, error)
	GetRefView(context.Context, string) (storage.RefView, bool, error)
	ListRefViews(context.Context, string) ([]storage.RefView, error)
	UpdateRefViewDesire(context.Context, storage.UpdateRefViewDesireRequest) error
	ClaimRefViewBuild(context.Context, storage.RefViewBuild, int64) (storage.RefViewBuild, error)
	TouchRefViewBuild(context.Context, string, string, int64) error
	InFlightRefViewBuild(context.Context, storage.RefViewBuildKey, int64) (storage.RefViewBuild, bool, error)
	CompleteRefViewBuild(context.Context, storage.CompleteRefViewBuildRequest) error
	FailRefView(context.Context, storage.FailRefViewRequest) error
	TouchRefViewSelection(context.Context, storage.TouchRefViewSelectionRequest) error
	AdoptRefViewGeneration(context.Context, storage.AdoptRefViewGenerationRequest) error
	DeleteRefView(context.Context, string) error
} = (*catalog)(nil)

func nativeRef(t *testing.T, c *catalog, id string) storage.RefView {
	t.Helper()
	v := storage.RefView{RefViewID: id, GraphID: "graph-R", SelectorKind: "git_ref", SelectorValue: "refs/heads/" + id, EnrichmentProfile: "structural", State: storage.RefViewPending, ExactView: true}
	got, err := c.GetOrCreateRefView(t.Context(), v)
	checkContract(t, err)
	return got
}
func nativeRefBuild(v storage.RefView, id string) storage.RefViewBuild {
	return storage.RefViewBuild{BuildID: id, RefViewID: v.RefViewID, DesiredRef: v.DesiredRef, DesiredCommit: v.DesiredCommit, DesiredTree: v.DesiredTree, BuildFingerprint: "recipe", BuildToken: "token-" + id, EnrichmentProfile: "structural", CapturedRouteEpoch: v.RouteEpoch, State: storage.ViewGenerationBuilding, CreatedAt: 10, LastProgress: 20}
}
func nativeRefBuildKey(b storage.RefViewBuild) storage.RefViewBuildKey {
	return storage.RefViewBuildKey{RefViewID: b.RefViewID, DesiredTree: b.DesiredTree, BaseGenerationID: b.BaseGenerationID, BuildFingerprint: b.BuildFingerprint}
}
func readRef(t *testing.T, c *catalog, id string) storage.RefView {
	t.Helper()
	v, found, err := c.GetRefView(t.Context(), id)
	checkContract(t, err)
	if !found {
		t.Fatal("missing ref", id)
	}
	return v
}
func readRefBuild(t *testing.T, c *catalog, id string) storage.RefViewBuild {
	t.Helper()
	b, found, err := nativeCatalogGet[storage.RefViewBuild](t.Context(), c, nativeCatalogKey("ref-build", id))
	checkContract(t, err)
	if !found {
		t.Fatal("missing build", id)
	}
	return b
}
func nativeRefGeneration(t *testing.T, c *catalog) int64 {
	t.Helper()
	b := startBuild(t, c, requestFor(c, "ref-payload", "ref-version"), "Payload")
	publishBuild(t, c, b, changesFor(b.Version))
	return b.Store.(*store).ViewGeneration()
}
func refAdoption(v storage.RefView, b storage.RefViewBuild, id int64) storage.AdoptRefViewGenerationRequest {
	return storage.AdoptRefViewGenerationRequest{RefViewID: v.RefViewID, ExpectedRouteEpoch: v.RouteEpoch, ExpectedDesiredTree: v.DesiredTree, ExpectedDesiredBuildFingerprint: v.DesiredBuildFingerprint, BuildID: b.BuildID, BuildToken: b.BuildToken, LastProgress: 50, GenerationID: id, ActiveRef: "refs/heads/main", ActiveCommit: "commit", ActiveTree: "tree", ActiveBuildFingerprint: "recipe", ExactView: true, LastResolved: 51, LastSelected: 52}
}
func TestRefViewsPreserveStoredIdentityAndSelectorTuples(t *testing.T) {
	c := newCatalog(t)
	nativeCatalogFixture(t, c)
	v := nativeRef(t, c, "z/字")
	original := v
	// ID conflict returns the existing row, not the supplied replacement.
	input := v
	input.SelectorValue = "different"
	input.DesiredTree = "new"
	input.RouteEpoch = 8
	input.ActiveGenerationID = 999
	before, files := c.pointer, fileNames(t, c.root)
	got, err := c.GetOrCreateRefView(t.Context(), input)
	checkContract(t, err)
	if got != original {
		t.Fatalf("reset stored view: %+v", got)
	}
	nativeUnchanged(t, c, before, files)
	duplicate := v
	duplicate.RefViewID = "other"
	if _, err := c.GetOrCreateRefView(t.Context(), duplicate); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	} else {
		var refusal *lifecycleError
		if !errors.As(err, &refusal) || refusal.Kind != invalidInput {
			t.Fatal("selector conflict is invalid input, not store corruption", err)
		}
	}
	nativeUnchanged(t, c, before, files)
	for _, field := range []string{"graph", "kind", "value", "profile"} {
		distinct := v
		distinct.RefViewID = field
		switch field {
		case "graph":
			distinct.GraphID = "other/graph"
		case "kind":
			distinct.SelectorKind = "tree"
		case "value":
			distinct.SelectorValue = "other/value"
		case "profile":
			distinct.EnrichmentProfile = "other/profile"
		}
		if _, err := c.GetOrCreateRefView(t.Context(), distinct); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := c.ListRefViews(t.Context(), "graph-R")
	checkContract(t, err)
	ids := []string{}
	for _, row := range rows {
		ids = append(ids, row.RefViewID)
	}
	if !reflect.DeepEqual(ids, []string{"kind", "profile", "value", "z/字"}) {
		t.Fatal(ids)
	}
	rows[0].LastError = "caller"
	if readRef(t, c, "kind").LastError != "" {
		t.Fatal("aliased row")
	}
	if got, found, err := c.GetRefView(t.Context(), "missing"); err != nil || found || got != (storage.RefView{}) {
		t.Fatal(got, found, err)
	}
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	if readRef(t, reopened, v.RefViewID) != original {
		t.Fatal("restart changed view")
	}
}
func TestRefViewDesireEpochTracksOnlyTreeAndRecipe(t *testing.T) {
	c := newCatalog(t)
	v := nativeRef(t, c, "main")
	req := storage.UpdateRefViewDesireRequest{RefViewID: v.RefViewID, DesiredRef: "branch", DesiredCommit: "commit", DesiredTree: "tree", DesiredBuildFingerprint: "recipe", State: storage.RefViewBuilding, LastResolved: 30, LastSelected: 31}
	checkContract(t, c.UpdateRefViewDesire(t.Context(), req))
	v = readRef(t, c, v.RefViewID)
	if v.RouteEpoch != 1 || v.DesiredRef != "branch" || v.DesiredCommit != "commit" || v.DesiredTree != "tree" || v.DesiredBuildFingerprint != "recipe" || v.State != storage.RefViewBuilding || v.LastResolved != 30 || v.LastSelected != 31 {
		t.Fatal(v)
	}
	before, files := c.pointer, fileNames(t, c.root)
	checkContract(t, c.UpdateRefViewDesire(t.Context(), req))
	nativeUnchanged(t, c, before, files)
	checkContract(t, c.FailRefView(t.Context(), storage.FailRefViewRequest{RefViewID: v.RefViewID, ExpectedRouteEpoch: 1, LastError: "failed"}))
	req.DesiredCommit = "same-tree-new-commit"
	req.LastSelected = 32
	checkContract(t, c.UpdateRefViewDesire(t.Context(), req))
	if v = readRef(t, c, v.RefViewID); v.RouteEpoch != 1 || v.LastError != "" || v.DesiredCommit != req.DesiredCommit {
		t.Fatal(v)
	}
	req.DesiredTree = "tree-2"
	checkContract(t, c.UpdateRefViewDesire(t.Context(), req))
	req.DesiredBuildFingerprint = "recipe-2"
	checkContract(t, c.UpdateRefViewDesire(t.Context(), req))
	if readRef(t, c, v.RefViewID).RouteEpoch != 3 {
		t.Fatal("desire epoch")
	}
}
func TestRefBuildClaimsCoalesceAndReclaimAtomically(t *testing.T) {
	c := newCatalog(t)
	v := nativeRef(t, c, "main")
	first := nativeRefBuild(v, "first")
	got, err := c.ClaimRefViewBuild(t.Context(), first, 0)
	checkContract(t, err)
	if got != first {
		t.Fatal(got)
	}
	before, files := c.pointer, fileNames(t, c.root)
	follower := nativeRefBuild(v, "second")
	for _, cutoff := range []int64{-1, 0, 20} {
		got, err := c.ClaimRefViewBuild(t.Context(), follower, cutoff)
		if !errors.Is(err, storage.ErrRefViewBuildInFlight) || got != first {
			t.Fatal(got, err)
		}
		nativeUnchanged(t, c, before, files)
	}
	for _, cutoff := range []int64{0, 20, 21} {
		got, found, err := c.InFlightRefViewBuild(t.Context(), nativeRefBuildKey(first), cutoff)
		if err != nil || got != first || found != (cutoff <= 20) {
			t.Fatal(got, found, err)
		}
	}
	// A replacement reusing a token must not commit the abandoned failure.
	bad := follower
	bad.BuildToken = first.BuildToken
	if _, err := c.ClaimRefViewBuild(t.Context(), bad, 21); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	} else {
		var refusal *lifecycleError
		if !errors.As(err, &refusal) || refusal.Kind != invalidInput {
			t.Fatal("claim collision is invalid input, not store corruption", err)
		}
	}
	nativeUnchanged(t, c, before, files)
	if readRefBuild(t, c, first.BuildID) != first {
		t.Fatal("failed old claim on rejected reclaim")
	}
	bad = follower
	bad.BuildID = first.BuildID
	if _, err := c.ClaimRefViewBuild(t.Context(), bad, 21); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	} else {
		var refusal *lifecycleError
		if !errors.As(err, &refusal) || refusal.Kind != invalidInput {
			t.Fatal("claim collision is invalid input, not store corruption", err)
		}
	}
	nativeUnchanged(t, c, before, files)
	got, err = c.ClaimRefViewBuild(t.Context(), follower, 21)
	checkContract(t, err)
	if got != follower {
		t.Fatal(got)
	}
	old := readRefBuild(t, c, first.BuildID)
	if old.State != storage.ViewGenerationFailed || old.LastProgress != follower.LastProgress || old.Error != nativeAbandonedRefBuild {
		t.Fatal(old)
	}
	if got, found, err := c.InFlightRefViewBuild(t.Context(), nativeRefBuildKey(first), 0); err != nil || !found || got != follower {
		t.Fatal(got, found, err)
	}
	for _, field := range []string{"view", "tree", "base", "fingerprint"} {
		b := nativeRefBuild(v, field)
		switch field {
		case "view":
			b.RefViewID = nativeRef(t, c, "other").RefViewID
		case "tree":
			b.DesiredTree = "other"
		case "base":
			b.BaseGenerationID = 77
		case "fingerprint":
			b.BuildFingerprint = "other"
		}
		if got, err := c.ClaimRefViewBuild(t.Context(), b, 0); err != nil || got != b {
			t.Fatal(got, err)
		}
	}
	bad = nativeRefBuild(v, "first")
	bad.DesiredTree = "unused"
	if _, err := c.ClaimRefViewBuild(t.Context(), bad, 0); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	bad = nativeRefBuild(v, "new")
	bad.DesiredTree = "unused"
	bad.BuildToken = first.BuildToken
	if _, err := c.ClaimRefViewBuild(t.Context(), bad, 0); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
}
func TestRefBuildConcurrentClaimHasOneWinner(t *testing.T) {
	c := newCatalog(t)
	v := nativeRef(t, c, "main")
	const n = 6
	rows := make([]storage.RefViewBuild, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { rows[i], errs[i] = c.ClaimRefViewBuild(t.Context(), nativeRefBuild(v, fmt.Sprint(i)), 0) })
	}
	wg.Wait()
	wins := 0
	for i, err := range errs {
		if err == nil {
			wins++
		} else if !errors.Is(err, storage.ErrRefViewBuildInFlight) {
			t.Fatal(err)
		}
		if rows[i] != rows[0] {
			t.Fatal("claims disagree")
		}
	}
	if wins != 1 {
		t.Fatal(wins)
	}
}
func TestRefBuildProgressAndCompletionKeepOwnership(t *testing.T) {
	c := newCatalog(t)
	v := nativeRef(t, c, "main")
	b := nativeRefBuild(v, "build")
	_, err := c.ClaimRefViewBuild(t.Context(), b, 0)
	checkContract(t, err)
	for _, token := range []string{"wrong", b.BuildToken} {
		before, files := c.pointer, fileNames(t, c.root)
		err := c.TouchRefViewBuild(t.Context(), b.BuildID, token, 40)
		if token == "wrong" {
			if !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal(err)
			}
			nativeUnchanged(t, c, before, files)
		} else {
			checkContract(t, err)
		}
	}
	if readRefBuild(t, c, b.BuildID).LastProgress != 40 {
		t.Fatal("heartbeat lost")
	}
	req := storage.CompleteRefViewBuildRequest{BuildID: b.BuildID, BuildToken: b.BuildToken, State: storage.ViewGenerationFailed, GenerationID: 99, LastProgress: 50, Error: "failure"}
	bad := req
	bad.BuildToken = "wrong"
	before, files := c.pointer, fileNames(t, c.root)
	if err := c.CompleteRefViewBuild(t.Context(), bad); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	checkContract(t, c.CompleteRefViewBuild(t.Context(), req))
	row := readRefBuild(t, c, b.BuildID)
	if row.State != req.State || row.GenerationID != 99 || row.LastProgress != 50 || row.Error != "failure" {
		t.Fatal(row)
	}
	if _, found, err := c.InFlightRefViewBuild(t.Context(), nativeRefBuildKey(b), 0); err != nil || found {
		t.Fatal(found, err)
	}
	before, files = c.pointer, fileNames(t, c.root)
	if err := c.TouchRefViewBuild(t.Context(), b.BuildID, b.BuildToken, 60); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	if err := c.CompleteRefViewBuild(t.Context(), req); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
}
func TestRefViewAdoptionAndMetadataPreservePayload(t *testing.T) {
	c := newCatalog(t)
	id := nativeRefGeneration(t, c)
	v := nativeRef(t, c, "main")
	b := nativeRefBuild(v, "build")
	_, err := c.ClaimRefViewBuild(t.Context(), b, 0)
	checkContract(t, err)
	req := refAdoption(v, b, id)
	checkContract(t, c.AdoptRefViewGeneration(t.Context(), req))
	v = readRef(t, c, v.RefViewID)
	want := storage.RefView{RefViewID: v.RefViewID, GraphID: "graph-R", SelectorKind: "git_ref", SelectorValue: "refs/heads/main", EnrichmentProfile: "structural", ActiveGenerationID: id, ActiveRef: req.ActiveRef, ActiveCommit: req.ActiveCommit, ActiveTree: req.ActiveTree, ActiveBuildFingerprint: req.ActiveBuildFingerprint, RouteEpoch: 1, State: storage.RefViewReady, ExactView: true, LastResolved: 51, LastSelected: 52}
	if v != want {
		t.Fatal(v, want)
	}
	closed := readRefBuild(t, c, b.BuildID)
	b.State = storage.ViewGenerationReady
	b.GenerationID = id
	b.LastProgress = 50
	if closed != b {
		t.Fatal(closed, b)
	}
	checkContract(t, c.TouchRefViewSelection(t.Context(), storage.TouchRefViewSelectionRequest{RefViewID: v.RefViewID, ExpectedRouteEpoch: 1, ActiveRef: "alias", ActiveCommit: "new-commit", LastResolved: 60, LastSelected: 61}))
	want.ActiveRef = "alias"
	want.ActiveCommit = "new-commit"
	want.LastResolved = 60
	want.LastSelected = 61
	if readRef(t, c, v.RefViewID) != want {
		t.Fatal("selection changed payload")
	}
	checkContract(t, c.FailRefView(t.Context(), storage.FailRefViewRequest{RefViewID: v.RefViewID, ExpectedRouteEpoch: 1, LastError: "resolution", LastResolved: 70}))
	want.State = storage.RefViewFailed
	want.LastError = "resolution"
	want.LastResolved = 70
	if readRef(t, c, v.RefViewID) != want {
		t.Fatal("failure changed payload")
	}
	// Unnamed adoption leaves unrelated work open.
	other := nativeRefBuild(v, "other")
	_, err = c.ClaimRefViewBuild(t.Context(), other, 0)
	checkContract(t, err)
	req = refAdoption(want, storage.RefViewBuild{}, id)
	checkContract(t, c.AdoptRefViewGeneration(t.Context(), req))
	if readRefBuild(t, c, other.BuildID) != other {
		t.Fatal("unnamed adoption closed attempt")
	}
	root := c.root
	last := readRef(t, c, v.RefViewID)
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	if readRef(t, reopened, v.RefViewID) != last || readRefBuild(t, reopened, b.BuildID) != b {
		t.Fatal("restart lost adoption")
	}
}
func TestRefViewStaleAdoptionsChangeNeitherRecord(t *testing.T) {
	for _, field := range []string{"epoch", "tree", "fingerprint", "token", "finished", "missing-generation", "retiring", "generation-graph", "ref-graph"} {
		t.Run(field, func(t *testing.T) {
			c := newCatalog(t)
			_, _, g := nativeCatalogFixture(t, c)
			id := nativeRefGeneration(t, c)
			v := nativeRef(t, c, "main")
			b := nativeRefBuild(v, "build")
			_, err := c.ClaimRefViewBuild(t.Context(), b, 0)
			checkContract(t, err)
			req := refAdoption(v, b, id)
			wantErr := storage.ErrCatalogStaleGuard
			switch field {
			case "epoch":
				req.ExpectedRouteEpoch++
			case "tree":
				req.ExpectedDesiredTree = "wrong"
			case "fingerprint":
				req.ExpectedDesiredBuildFingerprint = "wrong"
			case "token":
				req.BuildToken = "wrong"
			case "finished":
				checkContract(t, c.CompleteRefViewBuild(t.Context(), storage.CompleteRefViewBuildRequest{BuildID: b.BuildID, BuildToken: b.BuildToken, State: storage.ViewGenerationFailed}))
			case "missing-generation":
				req.GenerationID = 999
				wantErr = storage.ErrCatalogNotFound
			case "retiring":
				c.manifest.CleanupFences[c.manifest.SealedGenerations[id].Version.key()] = "fence"
				wantErr = storage.ErrCatalogGenerationRetiring
			case "ref-graph":
				g.State = storage.DedicatedGraphClosing
				checkContract(t, c.UpsertDedicatedGraph(t.Context(), g))
				wantErr = storage.ErrCatalogGraphClosing
			case "generation-graph":
				payload := storage.PayloadGenerationRequest{OwnerKind: "test", GraphID: g.GraphID, GenerationKind: "dedicated"}
				id, _, err = c.primary.BeginPayloadGenerationStore(t.Context(), payload)
				checkContract(t, err)
				req.GenerationID = id
				g.State = storage.DedicatedGraphClosing
				checkContract(t, c.UpsertDedicatedGraph(t.Context(), g)) // move ref to an uncatalogued graph to isolate generation admission
				v.GraphID = "uncatalogued"
				checkContract(t, nativeCatalogPut(&c.manifest, nativeCatalogKey("ref", v.RefViewID), v))
				wantErr = storage.ErrCatalogGraphClosing
			}
			before, files := c.pointer, fileNames(t, c.root)
			oldV, oldB := readRef(t, c, v.RefViewID), readRefBuild(t, c, b.BuildID)
			if err := c.AdoptRefViewGeneration(t.Context(), req); !errors.Is(err, wantErr) {
				t.Fatal(err)
			}
			nativeUnchanged(t, c, before, files)
			if readRef(t, c, v.RefViewID) != oldV || readRefBuild(t, c, b.BuildID) != oldB {
				t.Fatal("partial adoption")
			}
		})
	}
}
func TestRefViewDeletionCascadesOnlyItsBuilds(t *testing.T) {
	c := newCatalog(t)
	id := nativeRefGeneration(t, c)
	v := nativeRef(t, c, "main")
	b := nativeRefBuild(v, "build")
	_, err := c.ClaimRefViewBuild(t.Context(), b, 0)
	checkContract(t, err)
	other := nativeRef(t, c, "other")
	ob := nativeRefBuild(other, "other")
	_, err = c.ClaimRefViewBuild(t.Context(), ob, 0)
	checkContract(t, err)
	checkContract(t, c.AdoptRefViewGeneration(t.Context(), refAdoption(v, b, id)))
	active := nativeRefBuild(v, "active")
	_, err = c.ClaimRefViewBuild(t.Context(), active, 0)
	checkContract(t, err)
	checkContract(t, c.DeleteRefView(t.Context(), v.RefViewID))
	for _, key := range []string{nativeCatalogKey("ref", v.RefViewID), nativeRefSelector(v), nativeCatalogKey("ref-build", b.BuildID), nativeCatalogKey("ref-token", b.BuildToken), nativeCatalogKey("ref-build", active.BuildID), nativeCatalogKey("ref-token", active.BuildToken), nativeRefSlot(active)} {
		if _, found := c.manifest.Records[key]; found {
			t.Fatal("dangling record", key)
		}
	}
	if readRef(t, c, other.RefViewID) != other || readRefBuild(t, c, ob.BuildID) != ob || c.primary.AtGenerationStore(id).GetNode("R:a") == nil {
		t.Fatal("deleted foreign record or payload")
	}
	before, files := c.pointer, fileNames(t, c.root)
	if err := c.DeleteRefView(t.Context(), v.RefViewID); !errors.Is(err, storage.ErrCatalogNotFound) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	if got := nativeRef(t, c, v.RefViewID); got != v {
		t.Fatal(got)
	}
	_, err = c.ClaimRefViewBuild(t.Context(), nativeRefBuild(v, b.BuildID), 0)
	checkContract(t, err)
}
func TestRefViewClosingAllowsOnlyExistingProgressAndMetadata(t *testing.T) {
	c := newCatalog(t)
	_, _, g := nativeCatalogFixture(t, c)
	v := nativeRef(t, c, "main")
	b := nativeRefBuild(v, "build")
	_, err := c.ClaimRefViewBuild(t.Context(), b, 0)
	checkContract(t, err)
	g.State = storage.DedicatedGraphClosing
	checkContract(t, c.UpsertDedicatedGraph(t.Context(), g))
	before, files := c.pointer, fileNames(t, c.root)
	if _, err := c.GetOrCreateRefView(t.Context(), v); !errors.Is(err, storage.ErrCatalogGraphClosing) {
		t.Fatal(err)
	}
	if err := c.UpdateRefViewDesire(t.Context(), storage.UpdateRefViewDesireRequest{RefViewID: v.RefViewID, State: storage.RefViewBuilding}); !errors.Is(err, storage.ErrCatalogGraphClosing) {
		t.Fatal(err)
	}
	if _, err := c.ClaimRefViewBuild(t.Context(), nativeRefBuild(v, "new"), 0); !errors.Is(err, storage.ErrCatalogGraphClosing) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	checkContract(t, c.TouchRefViewBuild(t.Context(), b.BuildID, b.BuildToken, 30))
	checkContract(t, c.CompleteRefViewBuild(t.Context(), storage.CompleteRefViewBuildRequest{BuildID: b.BuildID, BuildToken: b.BuildToken, State: storage.ViewGenerationFailed}))
	checkContract(t, c.TouchRefViewSelection(t.Context(), storage.TouchRefViewSelectionRequest{RefViewID: v.RefViewID}))
	checkContract(t, c.FailRefView(t.Context(), storage.FailRefViewRequest{RefViewID: v.RefViewID, LastError: "closing"}))
}
func TestRefViewInvalidAndStaleRequestsLeaveNoFiles(t *testing.T) {
	c := newCatalog(t)
	v := nativeRef(t, c, "main")
	b := nativeRefBuild(v, "build")
	_, err := c.ClaimRefViewBuild(t.Context(), b, 0)
	checkContract(t, err)
	invalid := []struct {
		name string
		call func() error
	}{
		{"view-shape", func() error {
			bad := v
			bad.SelectorKind = ""
			_, err := c.GetOrCreateRefView(t.Context(), bad)
			return err
		}},
		{"view-state", func() error {
			bad := v
			bad.State = "bad"
			_, err := c.GetOrCreateRefView(t.Context(), bad)
			return err
		}},
		{"view-utf8", func() error {
			bad := v
			bad.LastError = "\xff"
			_, err := c.GetOrCreateRefView(t.Context(), bad)
			return err
		}},
		{"desire-id", func() error {
			return c.UpdateRefViewDesire(t.Context(), storage.UpdateRefViewDesireRequest{State: storage.RefViewPending})
		}},
		{"desire-state", func() error {
			return c.UpdateRefViewDesire(t.Context(), storage.UpdateRefViewDesireRequest{RefViewID: v.RefViewID, State: "bad"})
		}},
		{"build-id", func() error {
			bad := b
			bad.BuildID = ""
			_, err := c.ClaimRefViewBuild(t.Context(), bad, 0)
			return err
		}},
		{"build-state", func() error {
			bad := b
			bad.State = "bad"
			_, err := c.ClaimRefViewBuild(t.Context(), bad, 0)
			return err
		}},
		{"build-terminal", func() error {
			bad := b
			bad.State = storage.ViewGenerationReady
			_, err := c.ClaimRefViewBuild(t.Context(), bad, 0)
			return err
		}},
		{"build-utf8", func() error {
			bad := b
			bad.Error = "\xff"
			_, err := c.ClaimRefViewBuild(t.Context(), bad, 0)
			return err
		}},
		{"touch-token", func() error { return c.TouchRefViewBuild(t.Context(), b.BuildID, "", 0) }},
		{"complete-token", func() error {
			return c.CompleteRefViewBuild(t.Context(), storage.CompleteRefViewBuildRequest{BuildID: b.BuildID, State: storage.ViewGenerationFailed})
		}},
		{"complete-state", func() error {
			return c.CompleteRefViewBuild(t.Context(), storage.CompleteRefViewBuildRequest{BuildID: b.BuildID, BuildToken: b.BuildToken, State: "bad"})
		}},
		{"complete-building", func() error {
			return c.CompleteRefViewBuild(t.Context(), storage.CompleteRefViewBuildRequest{BuildID: b.BuildID, BuildToken: b.BuildToken, State: storage.ViewGenerationBuilding})
		}},
		{"adopt-id", func() error {
			return c.AdoptRefViewGeneration(t.Context(), storage.AdoptRefViewGenerationRequest{GenerationID: 1})
		}},
		{"adopt-generation", func() error {
			return c.AdoptRefViewGeneration(t.Context(), storage.AdoptRefViewGenerationRequest{RefViewID: v.RefViewID})
		}},
		{"adopt-token", func() error {
			return c.AdoptRefViewGeneration(t.Context(), storage.AdoptRefViewGenerationRequest{RefViewID: v.RefViewID, GenerationID: 1, BuildID: b.BuildID})
		}},
		{"selection-id", func() error { return c.TouchRefViewSelection(t.Context(), storage.TouchRefViewSelectionRequest{}) }},
		{"fail-id", func() error { return c.FailRefView(t.Context(), storage.FailRefViewRequest{}) }},
		{"delete-id", func() error { return c.DeleteRefView(t.Context(), "") }},
	}
	before, files := c.pointer, fileNames(t, c.root)
	for _, test := range invalid {
		t.Run(test.name, func(t *testing.T) {
			if err := test.call(); !errors.Is(err, storage.ErrCatalogInvalidValue) {
				t.Fatal(err)
			}
			nativeUnchanged(t, c, before, files)
		})
	}
	for _, id := range []string{v.RefViewID, "missing"} {
		epoch := int64(999)
		if err := c.FailRefView(t.Context(), storage.FailRefViewRequest{RefViewID: id, ExpectedRouteEpoch: epoch}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
			t.Fatal(err)
		}
		if err := c.TouchRefViewSelection(t.Context(), storage.TouchRefViewSelectionRequest{RefViewID: id, ExpectedRouteEpoch: epoch}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
			t.Fatal(err)
		}
	}
	if err := c.UpdateRefViewDesire(t.Context(), storage.UpdateRefViewDesireRequest{RefViewID: "missing", State: storage.RefViewPending}); !errors.Is(err, storage.ErrCatalogNotFound) {
		t.Fatal(err)
	}
	missing := b
	missing.RefViewID = "missing"
	if _, err := c.ClaimRefViewBuild(t.Context(), missing, 0); !errors.Is(err, storage.ErrCatalogNotFound) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.GetOrCreateRefView(cancelled, v); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, _, err := c.GetRefView(cancelled, v.RefViewID); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := c.ListRefViews(cancelled, v.GraphID); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, _, err := c.InFlightRefViewBuild(cancelled, nativeRefBuildKey(b), 0); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
}
func TestRefViewEpochExhaustionRefusesWithoutClosingBuild(t *testing.T) {
	c := newCatalog(t)
	id := nativeRefGeneration(t, c)
	v := storage.RefView{RefViewID: "max", GraphID: "g", SelectorKind: "k", SelectorValue: "v", EnrichmentProfile: "p", State: storage.RefViewPending, RouteEpoch: math.MaxInt64}
	_, err := c.GetOrCreateRefView(t.Context(), v)
	checkContract(t, err)
	b := nativeRefBuild(v, "build")
	_, err = c.ClaimRefViewBuild(t.Context(), b, 0)
	checkContract(t, err)
	before, files := c.pointer, fileNames(t, c.root)
	if err := c.UpdateRefViewDesire(t.Context(), storage.UpdateRefViewDesireRequest{RefViewID: v.RefViewID, State: storage.RefViewBuilding, DesiredTree: "new"}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	if err := c.AdoptRefViewGeneration(t.Context(), refAdoption(v, b, id)); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	if readRefBuild(t, c, b.BuildID) != b {
		t.Fatal("closed build on exhaustion")
	}
}
func TestRefViewAdoptionFaultsRecoverBothRecords(t *testing.T) {
	for _, point := range baseFaultPoints[7:] {
		t.Run(point, func(t *testing.T) {
			c := newCatalog(t)
			id := nativeRefGeneration(t, c)
			v := nativeRef(t, c, "main")
			b := nativeRefBuild(v, "build")
			_, err := c.ClaimRefViewBuild(t.Context(), b, 0)
			checkContract(t, err)
			c.opts.faultHook = func(name string) error {
				if name == point {
					return errors.New("stop")
				}
				return nil
			}
			if err := c.AdoptRefViewGeneration(t.Context(), refAdoption(v, b, id)); err == nil {
				t.Fatal("fault was not reached")
			}
			c.opts.faultHook = nil
			root := c.root
			checkContract(t, c.Close())
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			got, build := readRef(t, reopened, v.RefViewID), readRefBuild(t, reopened, b.BuildID)
			if point == "pointer_replace" || point == "pointer_parent_sync" {
				if got.ActiveGenerationID != id || got.RouteEpoch != 1 || build.State != storage.ViewGenerationReady || build.GenerationID != id {
					t.Fatal(got, build)
				}
			} else if got != v || build != b {
				t.Fatal("partial precommit", got, build)
			}
		})
	}
}
func TestRefViewManifestRejectsBrokenIndexesAndRecords(t *testing.T) {
	c := newCatalog(t)
	v := nativeRef(t, c, "main")
	b := nativeRefBuild(v, "build")
	_, err := c.ClaimRefViewBuild(t.Context(), b, 0)
	checkContract(t, err)
	for _, which := range []string{"selector", "token", "slot", "orphan-slot", "key", "missing-ref", "duplicate-selector", "duplicate-token", "duplicate-slot", "bad-view", "bad-build"} {
		t.Run(which, func(t *testing.T) {
			m := cloneManifest(c.manifest)
			switch which {
			case "selector":
				delete(m.Records, nativeRefSelector(v))
			case "token":
				delete(m.Records, nativeCatalogKey("ref-token", b.BuildToken))
			case "slot":
				delete(m.Records, nativeRefSlot(b))
			case "orphan-slot":
				checkContract(t, nativeCatalogPut(&m, nativeCatalogKey("ref-slot", "extra"), b.BuildID))
			case "key":
				m.Records[nativeCatalogKey("ref", "wrong")] = m.Records[nativeCatalogKey("ref", v.RefViewID)]
				delete(m.Records, nativeCatalogKey("ref", v.RefViewID))
			case "missing-ref":
				delete(m.Records, nativeCatalogKey("ref", v.RefViewID))
			case "duplicate-selector":
				other := v
				other.RefViewID = "other"
				checkContract(t, nativeCatalogPut(&m, nativeCatalogKey("ref", other.RefViewID), other))
			case "duplicate-token":
				other := b
				other.BuildID = "other"
				other.DesiredTree = "other"
				checkContract(t, nativeCatalogPut(&m, nativeCatalogKey("ref-build", other.BuildID), other))
			case "duplicate-slot":
				other := b
				other.BuildID = "other"
				other.BuildToken = "other"
				checkContract(t, nativeCatalogPut(&m, nativeCatalogKey("ref-build", other.BuildID), other))
			case "bad-view":
				v.State = "bad"
				checkContract(t, nativeCatalogPut(&m, nativeCatalogKey("ref", v.RefViewID), v))
			case "bad-build":
				b.State = "bad"
				checkContract(t, nativeCatalogPut(&m, nativeCatalogKey("ref-build", b.BuildID), b))
			}
			err := validateManifest(m)
			if err == nil {
				t.Fatal("invalid native ref manifest accepted")
			}
			if (which == "duplicate-selector" || which == "duplicate-token" || which == "duplicate-slot") && !errors.Is(err, storage.ErrCatalogInvalidValue) {
				t.Fatal("duplicate constraint was not identified", err)
			}
		})
	}
}

func TestRefViewInitialGenerationAdmissionAndRetainedGraphFence(t *testing.T) {
	c := newCatalog(t)
	_, _, g := nativeCatalogFixture(t, c)
	v := storage.RefView{RefViewID: "main", GraphID: "uncatalogued", SelectorKind: "ref", SelectorValue: "main", EnrichmentProfile: "p", State: storage.RefViewReady, ActiveGenerationID: 999}
	before, files := c.pointer, fileNames(t, c.root)
	if _, err := c.GetOrCreateRefView(t.Context(), v); !errors.Is(err, storage.ErrCatalogNotFound) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	r := storage.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GenerationKind: "dedicated", GraphID: g.GraphID, TreeOID: "tree"}
	id, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), r)
	checkContract(t, err)
	// Native begin's building generation is a real reference, not an absent seal.
	v.ActiveGenerationID = id
	_, err = c.GetOrCreateRefView(t.Context(), v)
	checkContract(t, err)
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 10))
	root := c.root
	operation := c.generations[id].record.Request.Operation
	checkContract(t, c.Close())
	checkContract(t, os.Remove(filepath.Join(root, "builds", digest([]byte(operation)), "attempt.json")))
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	g.State = storage.DedicatedGraphClosing
	checkContract(t, reopened.UpsertDedicatedGraph(t.Context(), g))
	next := v
	next.RefViewID = "next"
	next.SelectorValue = "next"
	before, files = reopened.pointer, fileNames(t, reopened.root)
	if _, err := reopened.GetOrCreateRefView(t.Context(), next); !errors.Is(err, storage.ErrCatalogGraphClosing) {
		t.Fatal(err)
	}
	nativeUnchanged(t, reopened, before, files)
}

func TestRefBuildDisabledCutoffKeepsNegativeProgressLive(t *testing.T) {
	c := newCatalog(t)
	v := nativeRef(t, c, "main")
	b := nativeRefBuild(v, "old")
	b.LastProgress = -3
	_, err := c.ClaimRefViewBuild(t.Context(), b, 0)
	checkContract(t, err)
	for _, cutoff := range []int64{-1, 0} {
		before, files := c.pointer, fileNames(t, c.root)
		got, err := c.ClaimRefViewBuild(t.Context(), nativeRefBuild(v, "new"), cutoff)
		if !errors.Is(err, storage.ErrRefViewBuildInFlight) || got != b {
			t.Fatal(got, err)
		}
		got, found, err := c.InFlightRefViewBuild(t.Context(), nativeRefBuildKey(b), cutoff)
		if err != nil || !found || got != b {
			t.Fatal(got, found, err)
		}
		nativeUnchanged(t, c, before, files)
	}
}
