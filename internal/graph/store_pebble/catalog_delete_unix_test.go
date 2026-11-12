//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/storage"
)

type deletionTestCatalog interface {
	intentTestCatalog
	DeleteAutomaticCheckout(context.Context, string, string) error
	DeleteCheckout(context.Context, string) error
	DeleteDedicatedGraph(context.Context, string) error
	DeleteRepositoryFamily(context.Context, string) error
	DeleteUnpublishedDedicatedGraph(context.Context, storage.DedicatedGraph) error
	UpsertCheckoutPathEvidence(context.Context, storage.CheckoutPathEvidence) error
	GetCheckoutPathEvidence(context.Context, string) (storage.CheckoutPathEvidence, bool, error)
	CheckoutsByRootPaths(context.Context, []string) ([]storage.Checkout, error)
	GetDedicatedGraph(context.Context, string) (storage.DedicatedGraph, bool, error)
	GetRepositoryFamily(context.Context, string) (storage.RepositoryFamily, bool, error)
	UpsertCheckoutRoute(context.Context, storage.CheckoutRoute) error
	DeleteCheckoutRoute(context.Context, string) error
	GetCheckoutRoute(context.Context, string) (storage.CheckoutRoute, bool, error)
	GetOrCreateRefView(context.Context, storage.RefView) (storage.RefView, error)
	GetRefView(context.Context, string) (storage.RefView, bool, error)
}

var _ deletionTestCatalog = (*catalog)(nil)
var _ deletionTestCatalog = (*store_sqlite.Catalog)(nil)

func deletionCatalogFor(t *testing.T, backend string) deletionTestCatalog {
	t.Helper()
	if backend == "sqlite" {
		s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
		checkContract(t, err)
		t.Cleanup(func() { checkContract(t, s.Close()) })
		return s.Catalog()
	}
	return newCatalog(t)
}
func deletionDependencies(t *testing.T, c deletionTestCatalog, row storage.Checkout) {
	t.Helper()
	i := intentRow("intent/字", row.CheckoutID, storage.IntentSourceCLITrack, "source/字")
	i.Active = false
	checkContract(t, c.UpsertTrackingIntent(t.Context(), i))
	checkContract(t, c.UpsertCheckoutPathEvidence(t.Context(), storage.CheckoutPathEvidence{CheckoutID: row.CheckoutID, RootPathIdentity: "root/字", SampledAt: 10}))
	checkContract(t, c.BeginIntentTransition(t.Context(), transitionRow(row, "transition/字")))
}
func assertDeletedCheckout(t *testing.T, c deletionTestCatalog, row storage.Checkout) {
	t.Helper()
	_, found, err := c.GetCheckout(t.Context(), row.CheckoutID)
	checkContract(t, err)
	if found {
		t.Fatal("checkout survived")
	}
	intents, err := c.ListTrackingIntents(t.Context(), row.CheckoutID)
	checkContract(t, err)
	if len(intents) != 0 {
		t.Fatal(intents)
	}
	_, found, err = c.GetCheckoutPathEvidence(t.Context(), row.CheckoutID)
	checkContract(t, err)
	if found {
		t.Fatal("evidence survived")
	}
	_, found, err = c.GetIntentTransition(t.Context(), row.CheckoutID)
	checkContract(t, err)
	if found {
		t.Fatal("transition survived")
	}
	roots, err := c.CheckoutsByRootPaths(t.Context(), []string{row.RootPath})
	checkContract(t, err)
	for _, r := range roots {
		if r.CheckoutID == row.CheckoutID {
			t.Fatal("root survived")
		}
	}
	if native, ok := c.(*catalog); ok {
		checkContract(t, validateNativeCatalog(native.manifest))
	}
}
func TestCheckoutDeletionsCascadeOnlyActualDependentsAndPermitNewIncarnation(t *testing.T) {
	for _, backend := range []string{"sqlite", "pebble"} {
		for _, automatic := range []bool{false, true} {
			t.Run(backend+map[bool]string{false: "/direct", true: "/automatic"}[automatic], func(t *testing.T) {
				c := deletionCatalogFor(t, backend)
				row := intentFixture(t, c)
				deletionDependencies(t, c, row)
				if automatic {
					checkContract(t, c.DeleteAutomaticCheckout(t.Context(), row.CheckoutID, row.Incarnation))
				} else {
					checkContract(t, c.DeleteCheckout(t.Context(), row.CheckoutID))
				}
				assertDeletedCheckout(t, c, row)
				if owner := intentCheckout(t, c, "owner"); owner.CheckoutID != "owner" {
					t.Fatal(owner)
				}
				row.Incarnation = "new-incarnation"
				row.ActiveIntentTransitionID = ""
				checkContract(t, c.AllocateCheckout(t.Context(), row))
				intents, err := c.ListTrackingIntents(t.Context(), row.CheckoutID)
				checkContract(t, err)
				if len(intents) != 0 {
					t.Fatal("revived intents", intents)
				}
				deletionDependencies(t, c, row)
			})
		}
	}
}
func TestDeletionRestrictionsMatchSQLiteAndPreserveCatalog(t *testing.T) {
	for _, backend := range []string{"sqlite", "pebble"} {
		t.Run(backend, func(t *testing.T) {
			c := deletionCatalogFor(t, backend)
			row := intentFixture(t, c)
			unchanged := func(call func() error, want error) {
				t.Helper()
				var p currentPointer
				var files []string
				native, ok := c.(*catalog)
				if ok {
					p, files = native.pointer, fileNames(t, native.root)
				}
				err := call()
				if err == nil || want != nil && !errors.Is(err, want) {
					t.Fatal(err, want)
				}
				if ok && want == nil {
					wantKind(t, err, invalidInput)
				}
				if got := intentCheckout(t, c, row.CheckoutID); got != row {
					t.Fatal(got, row)
				}
				if ok {
					nativeUnchanged(t, native, p, files)
				}
			}
			unchanged(func() error { return c.DeleteRepositoryFamily(t.Context(), row.FamilyID) }, nil)
			unchanged(func() error { return c.DeleteAutomaticCheckout(t.Context(), row.CheckoutID, "old-incarnation") }, storage.ErrCatalogStaleGuard)
			i := intentRow("active", row.CheckoutID, storage.IntentSourceCLITrack, "track")
			checkContract(t, c.UpsertTrackingIntent(t.Context(), i))
			unchanged(func() error { return c.DeleteAutomaticCheckout(t.Context(), row.CheckoutID, row.Incarnation) }, storage.ErrCatalogStaleGuard)
			i.Active = false
			checkContract(t, c.UpsertTrackingIntent(t.Context(), i))
			route := storage.CheckoutRoute{CheckoutID: row.CheckoutID, GraphID: "primary", State: storage.RouteActive}
			checkContract(t, c.UpsertCheckoutRoute(t.Context(), route))
			unchanged(func() error { return c.DeleteCheckout(t.Context(), row.CheckoutID) }, nil)
			unchanged(func() error { return c.DeleteAutomaticCheckout(t.Context(), row.CheckoutID, row.Incarnation) }, nil)
			checkContract(t, c.DeleteCheckoutRoute(t.Context(), row.CheckoutID))
			g := storage.DedicatedGraph{GraphID: "owned", OwnerCheckoutID: row.CheckoutID, RepoPrefix: "target", FamilyID: row.FamilyID, State: storage.DedicatedGraphReady}
			checkContract(t, c.UpsertDedicatedGraph(t.Context(), g))
			unchanged(func() error { return c.DeleteCheckout(t.Context(), row.CheckoutID) }, nil)
			unchanged(func() error { return c.DeleteAutomaticCheckout(t.Context(), row.CheckoutID, row.Incarnation) }, storage.ErrCatalogStaleGuard)
			checkContract(t, c.DeleteDedicatedGraph(t.Context(), g.GraphID))
			if native, ok := c.(*catalog); ok {
				checkContract(t, validateNativeCatalog(native.manifest))
			}
			checkContract(t, c.DeleteCheckout(t.Context(), row.CheckoutID))
		})
	}
}
func TestGraphAndFamilyDeletionKeepDetachedRowsAndReleaseUniqueSlots(t *testing.T) {
	for _, backend := range []string{"sqlite", "pebble"} {
		t.Run(backend, func(t *testing.T) {
			c := deletionCatalogFor(t, backend)
			row := intentFixture(t, c)
			g := storage.DedicatedGraph{GraphID: "owned", OwnerCheckoutID: row.CheckoutID, RepoPrefix: "target", FamilyID: row.FamilyID, IsPrimaryBase: false, State: storage.DedicatedGraphReady}
			checkContract(t, c.UpsertDedicatedGraph(t.Context(), g))
			v := storage.RefView{RefViewID: "keep-ref", GraphID: g.GraphID, SelectorKind: "git_ref", SelectorValue: "refs/heads/main", EnrichmentProfile: "structural", State: storage.RefViewPending, ExactView: true}
			v, err := c.GetOrCreateRefView(t.Context(), v)
			checkContract(t, err)
			route := storage.CheckoutRoute{CheckoutID: row.CheckoutID, GraphID: g.GraphID, State: storage.RouteActive}
			checkContract(t, c.UpsertCheckoutRoute(t.Context(), route))
			checkContract(t, c.DeleteDedicatedGraph(t.Context(), g.GraphID))
			_, found, err := c.GetDedicatedGraph(t.Context(), g.GraphID)
			checkContract(t, err)
			if found {
				t.Fatal("graph survived")
			}
			got, found, err := c.GetRefView(t.Context(), v.RefViewID)
			checkContract(t, err)
			if !found || got != v {
				t.Fatal(got, found)
			}
			gotRoute, found, err := c.GetCheckoutRoute(t.Context(), row.CheckoutID)
			checkContract(t, err)
			if !found || gotRoute != route {
				t.Fatal(gotRoute, found)
			}
			if native, ok := c.(*catalog); ok {
				checkContract(t, validateNativeCatalog(native.manifest))
			}
			g.GraphID = "reclaimed-graph-id"
			checkContract(t, c.UpsertDedicatedGraph(t.Context(), g))
			checkContract(t, c.DeleteUnpublishedDedicatedGraph(t.Context(), g))
			if native, ok := c.(*catalog); ok {
				checkContract(t, validateNativeCatalog(native.manifest))
			}
			f := storage.RepositoryFamily{FamilyID: "empty/字", CommonDirIdentity: "common/字", State: "present"}
			checkContract(t, c.UpsertRepositoryFamily(t.Context(), f))
			checkContract(t, c.DeleteRepositoryFamily(t.Context(), f.FamilyID))
			_, found, err = c.GetRepositoryFamily(t.Context(), f.FamilyID)
			checkContract(t, err)
			if found {
				t.Fatal("family survived")
			}
			if native, ok := c.(*catalog); ok {
				checkContract(t, validateNativeCatalog(native.manifest))
			}
			f.FamilyID = "new-family"
			checkContract(t, c.UpsertRepositoryFamily(t.Context(), f))
		})
	}
}
func TestGraphDeletionRemovesAuthorityButKeepsGenerationAndRefBuildHistory(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	claim := nativeDedicatedClaim(t, c, d, "keep-payload", 0)
	nativePublishClaim(t, c, claim)
	nativeAdoptClaim(t, c, claim)
	g, _, err := c.GetDedicatedGraph(t.Context(), d.Authority.GraphID)
	checkContract(t, err)
	v := nativeRef(t, c, "view")
	b := nativeRefBuild(v, "build")
	_, err = c.ClaimRefViewBuild(t.Context(), b, v.RouteEpoch)
	checkContract(t, err)
	checkContract(t, c.UpsertCheckoutRoute(t.Context(), storage.CheckoutRoute{CheckoutID: g.OwnerCheckoutID, GraphID: g.GraphID, CommitGenerationID: claim.GenerationID, State: storage.RouteActive}))
	before := c.manifest.Records[nativeGenerationKey(claim.GenerationID)]
	checkContract(t, c.DeleteDedicatedGraph(t.Context(), g.GraphID))
	if !reflect.DeepEqual(before, c.manifest.Records[nativeGenerationKey(claim.GenerationID)]) {
		t.Fatal("generation deleted/rewritten")
	}
	if _, found := c.manifest.Records[nativeCatalogKey("publication", g.GraphID)]; found {
		t.Fatal("authority survived")
	}
	if c.primary.AtGenerationStore(claim.GenerationID).GetNode("R:a") == nil {
		t.Fatal("payload erased")
	}
	if readRefBuild(t, c, b.BuildID) != b || readRef(t, c, v.RefViewID) != v {
		t.Fatal("detached ref history erased")
	}
	checkContract(t, validateNativeCatalog(c.manifest))
	roots, err := c.ListViewGenerations(t.Context(), storage.ViewGenerationFilter{MissingGraph: true})
	checkContract(t, err)
	if len(roots) != 1 || roots[0].GenerationID != claim.GenerationID {
		t.Fatal(roots)
	}
}
func TestUnpublishedGraphDeletionExactGuardRefusesAuthority(t *testing.T) {
	c := newCatalog(t)
	_, _, g := nativeCatalogFixture(t, c)
	before, files := c.pointer, fileNames(t, c.root)
	changed := g
	changed.RepoPrefix = "changed"
	for _, expected := range []storage.DedicatedGraph{changed, {GraphID: "missing"}} {
		if err := c.DeleteUnpublishedDedicatedGraph(t.Context(), expected); !errors.Is(err, storage.ErrCatalogStaleGuard) {
			t.Fatal(err)
		}
		nativeUnchanged(t, c, before, files)
	}
	owner := checkoutRow(t, c, g.OwnerCheckoutID)
	_ = nativeAuthority(t, c, g, owner)
	before, files = c.pointer, fileNames(t, c.root)
	if err := c.DeleteUnpublishedDedicatedGraph(t.Context(), g); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
}
func TestDeletionMissingInvalidAndCancellationRefuseWithoutWrites(t *testing.T) {
	c := newCatalog(t)
	row := intentFixture(t, c)
	before, files := c.pointer, fileNames(t, c.root)
	calls := []struct {
		call func() error
		want error
	}{
		{func() error { return c.DeleteCheckout(t.Context(), "") }, storage.ErrCatalogInvalidValue},
		{func() error { return c.DeleteAutomaticCheckout(t.Context(), row.CheckoutID, "") }, storage.ErrCatalogInvalidValue},
		{func() error { return c.DeleteDedicatedGraph(t.Context(), "") }, storage.ErrCatalogInvalidValue},
		{func() error { return c.DeleteRepositoryFamily(t.Context(), "") }, storage.ErrCatalogInvalidValue},
		{func() error { return c.DeleteCheckout(t.Context(), "missing") }, storage.ErrCatalogNotFound},
		{func() error { return c.DeleteAutomaticCheckout(t.Context(), "missing", "inc") }, storage.ErrCatalogNotFound},
		{func() error { return c.DeleteDedicatedGraph(t.Context(), "missing") }, storage.ErrCatalogNotFound},
		{func() error { return c.DeleteRepositoryFamily(t.Context(), "missing") }, storage.ErrCatalogNotFound},
	}
	for _, tc := range calls {
		if err := tc.call(); !errors.Is(err, tc.want) {
			t.Fatal(err, tc.want)
		}
		nativeUnchanged(t, c, before, files)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, call := range []func() error{func() error { return c.DeleteCheckout(ctx, row.CheckoutID) }, func() error { return c.DeleteAutomaticCheckout(ctx, row.CheckoutID, row.Incarnation) }, func() error { return c.DeleteDedicatedGraph(ctx, "primary") }, func() error { return c.DeleteRepositoryFamily(ctx, row.FamilyID) }, func() error { return c.DeleteUnpublishedDedicatedGraph(ctx, storage.DedicatedGraph{}) }} {
		if err := call(); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		nativeUnchanged(t, c, before, files)
	}
}
func TestCheckoutDeletionFaultsRecoverAllDependentsTogether(t *testing.T) {
	for _, point := range []string{"manifest_write", "manifest_sync", "manifest_rename", "catalog_dir_sync", "pointer_write", "pointer_sync", "pointer_replace", "pointer_parent_sync"} {
		t.Run(point, func(t *testing.T) {
			c := newCatalog(t)
			row := intentFixture(t, c)
			deletionDependencies(t, c, row)
			c.opts.faultHook = func(name string) error {
				if name == point {
					return errors.New("stop")
				}
				return nil
			}
			if err := c.DeleteCheckout(t.Context(), row.CheckoutID); err == nil {
				t.Fatal("fault ignored")
			}
			root := c.root
			checkContract(t, c.Close())
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			if point == "pointer_replace" || point == "pointer_parent_sync" {
				assertDeletedCheckout(t, reopened, row)
			} else {
				got, found, err := reopened.GetCheckout(t.Context(), row.CheckoutID)
				checkContract(t, err)
				row.ActiveIntentTransitionID = "transition/字"
				if !found || got != row {
					t.Fatal(got, found)
				}
				i, err := reopened.ListTrackingIntents(t.Context(), row.CheckoutID)
				checkContract(t, err)
				if len(i) != 1 {
					t.Fatal(i)
				}
				_, found, err = reopened.GetCheckoutPathEvidence(t.Context(), row.CheckoutID)
				checkContract(t, err)
				if !found {
					t.Fatal("evidence lost")
				}
				_, found, err = reopened.GetIntentTransition(t.Context(), row.CheckoutID)
				checkContract(t, err)
				if !found {
					t.Fatal("transition lost")
				}
			}
			checkContract(t, validateNativeCatalog(reopened.manifest))
		})
	}
}

func TestFamilyWithOnlyGraphStillRefusesDeletion(t *testing.T) {
	c := newCatalog(t)
	f := storage.RepositoryFamily{FamilyID: "family", CommonDirIdentity: "common", State: "present"}
	checkContract(t, c.UpsertRepositoryFamily(t.Context(), f))
	g := storage.DedicatedGraph{GraphID: "unowned", RepoPrefix: "prefix", FamilyID: f.FamilyID, State: storage.DedicatedGraphReady, IsPrimaryBase: true}
	checkContract(t, c.UpsertDedicatedGraph(t.Context(), g))
	before, files := c.pointer, fileNames(t, c.root)
	err := c.DeleteRepositoryFamily(t.Context(), f.FamilyID)
	wantKind(t, err, invalidInput)
	nativeUnchanged(t, c, before, files)
	checkContract(t, c.DeleteUnpublishedDedicatedGraph(t.Context(), g))
	checkContract(t, validateNativeCatalog(c.manifest))
	checkContract(t, c.DeleteRepositoryFamily(t.Context(), f.FamilyID))
	checkContract(t, validateNativeCatalog(c.manifest))
}

func TestFamilyWithOnlyCheckoutStillRefusesDeletion(t *testing.T) {
	c := newCatalog(t)
	f := storage.RepositoryFamily{FamilyID: "family", CommonDirIdentity: "common", State: "present"}
	checkContract(t, c.UpsertRepositoryFamily(t.Context(), f))
	row := storage.Checkout{CheckoutID: "checkout", Incarnation: "inc", FamilyID: f.FamilyID, AdminName: "main", State: storage.CheckoutStateReady, DesiredMode: storage.CheckoutModeAutomatic, EffectiveMode: storage.CheckoutModeAutomatic}
	checkContract(t, c.AllocateCheckout(t.Context(), row))
	before, files := c.pointer, fileNames(t, c.root)
	err := c.DeleteRepositoryFamily(t.Context(), f.FamilyID)
	wantKind(t, err, invalidInput)
	nativeUnchanged(t, c, before, files)
}
func TestGraphDeletionNoticesFollowOnlyCommittedEffects(t *testing.T) {
	c := newCatalog(t)
	_, _, g := nativeCatalogFixture(t, c)
	var notices []storage.GenerationReferenceRelease
	storage.OnGenerationReferencesReleased(func(n storage.GenerationReferenceRelease) { notices = append(notices, n) })
	t.Cleanup(func() { storage.OnGenerationReferencesReleased(nil) })
	if err := c.DeleteDedicatedGraph(t.Context(), "missing"); !errors.Is(err, storage.ErrCatalogNotFound) {
		t.Fatal(err)
	}
	changed := g
	changed.RepoPrefix = "wrong"
	if err := c.DeleteUnpublishedDedicatedGraph(t.Context(), changed); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	if len(notices) != 0 {
		t.Fatal(notices)
	}
	checkContract(t, c.DeleteDedicatedGraph(t.Context(), g.GraphID))
	if !reflect.DeepEqual(notices, []storage.GenerationReferenceRelease{{Any: true}}) {
		t.Fatal(notices)
	}
	notices = nil
	r := fullPayloadRequest()
	id, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), r)
	checkContract(t, err)
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 20))
	g.ActiveGenerationID = id
	checkContract(t, c.UpsertDedicatedGraph(t.Context(), g))
	checkContract(t, c.DeleteUnpublishedDedicatedGraph(t.Context(), g))
	if !reflect.DeepEqual(notices, []storage.GenerationReferenceRelease{{Released: []int64{id}}}) {
		t.Fatal(notices)
	}
	notices = nil
	checkContract(t, c.UpsertDedicatedGraph(t.Context(), g))
	c.opts.faultHook = func(name string) error {
		if name == "pointer_replace" {
			return errors.New("stop")
		}
		return nil
	}
	if err := c.DeleteDedicatedGraph(t.Context(), g.GraphID); err == nil {
		t.Fatal("fault ignored")
	}
	c.opts.faultHook = nil
	if len(notices) != 0 {
		t.Fatal("uncertain delete emitted", notices)
	}
}
