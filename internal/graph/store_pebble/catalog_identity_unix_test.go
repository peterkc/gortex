//go:build darwin || linux

package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/storage"
)

// Exact existing consumer signatures. This is a prerequisite subset, not
// CheckoutCatalog conformance or a BackendCatalog exposure.
var _ interface {
	GetRepositoryFamily(context.Context, string) (storage.RepositoryFamily, bool, error)
	ListRepositoryFamilies(context.Context) ([]storage.RepositoryFamily, error)
	UpsertRepositoryFamily(context.Context, storage.RepositoryFamily) error
	AllocateCheckout(context.Context, storage.Checkout) error
	GetCheckout(context.Context, string) (storage.Checkout, bool, error)
	ListCheckouts(context.Context, string) ([]storage.Checkout, error)
	GetDedicatedGraph(context.Context, string) (storage.DedicatedGraph, bool, error)
	GetDedicatedGraphByOwner(context.Context, string) (storage.DedicatedGraph, bool, error)
	ListDedicatedGraphs(context.Context, string) ([]storage.DedicatedGraph, error)
	UpsertDedicatedGraph(context.Context, storage.DedicatedGraph) error
	SetPrimaryDedicatedGraph(context.Context, storage.SetPrimaryDedicatedGraphRequest) error
	AcquireDedicatedBaseAuthority(context.Context, storage.AcquireDedicatedBaseAuthorityRequest) (storage.DedicatedBaseAuthority, error)
	RecordDedicatedBaseDesire(context.Context, storage.RecordDedicatedBaseDesireRequest) (storage.DedicatedBaseDesire, error)
	DedicatedBasePublication(context.Context, string) (storage.DedicatedBasePublication, bool, error)
} = (*catalog)(nil)

// internal/indexer.configuredRepositoryStore's complete method set.
var _ interface {
	GetDedicatedGraph(context.Context, string) (storage.DedicatedGraph, bool, error)
	DedicatedBasePublication(context.Context, string) (storage.DedicatedBasePublication, bool, error)
	GetCheckout(context.Context, string) (storage.Checkout, bool, error)
} = (*store)(nil)

func nativeCatalogFixture(t *testing.T, c *catalog) (storage.RepositoryFamily, storage.Checkout, storage.DedicatedGraph) {
	t.Helper()
	f := storage.RepositoryFamily{FamilyID: "family-R", CommonDirIdentity: "common-R", DisplayRemote: "remote", State: "present", PrimaryEpoch: 0, CreatedAt: 12, LastSeen: 15}
	checkout := storage.Checkout{CheckoutID: "checkout-R", Incarnation: "inc-R", FamilyID: f.FamilyID, RootPath: "/R", GitDir: "/R/.git", AdminName: "main", State: storage.CheckoutStateReady, DesiredMode: storage.CheckoutModeDedicated, EffectiveMode: storage.CheckoutModeDedicated, HeadRef: "refs/heads/main", HeadCommit: "commit-1", HeadTree: "tree-1", LastSeen: 15}
	g := storage.DedicatedGraph{GraphID: "graph-R", OwnerCheckoutID: checkout.CheckoutID, RepoPrefix: "R", FamilyID: f.FamilyID, State: storage.DedicatedGraphReady, IsPrimaryBase: true}
	if err := c.UpsertRepositoryFamily(context.Background(), f); err != nil {
		t.Fatal(err)
	}
	if err := c.AllocateCheckout(context.Background(), checkout); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertDedicatedGraph(context.Background(), g); err != nil {
		t.Fatal(err)
	}
	return f, checkout, g
}
func nativeAuthority(t *testing.T, c *catalog, g storage.DedicatedGraph, checkout storage.Checkout) storage.DedicatedBaseAuthority {
	t.Helper()
	a, err := c.AcquireDedicatedBaseAuthority(context.Background(), storage.AcquireDedicatedBaseAuthorityRequest{GraphID: g.GraphID, Owner: storage.DedicatedBaseOwner{CheckoutID: checkout.CheckoutID, Incarnation: checkout.Incarnation}, Token: "owner-token"})
	if err != nil {
		t.Fatal(err)
	}
	return a
}
func nativeUnchanged(t *testing.T, c *catalog, before currentPointer, files []string) {
	t.Helper()
	if !reflect.DeepEqual(c.pointer, before) || !reflect.DeepEqual(fileNames(t, c.root), files) {
		t.Fatal("rejected or unchanged transition changed pointer/files")
	}
	if c.primary.Err() != nil {
		t.Fatalf("catalog rejection poisoned primary: %v", c.primary.Err())
	}
}

func TestNativeCatalogIdentityRecordsRoundTripAndNoOp(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	f, checkout, g := nativeCatalogFixture(t, c)
	second := f
	second.FamilyID = "family-S"
	second.CommonDirIdentity = "common-S"
	if err := c.UpsertRepositoryFamily(ctx, second); err != nil {
		t.Fatal(err)
	}
	checkout2 := checkout
	checkout2.CheckoutID = "checkout-second"
	checkout2.AdminName = "a/字"
	checkout2.Locked = true
	checkout2.Prunable = true
	checkout2.LastError = "detail"
	checkout2.RemovalEvidence = "evidence"
	checkout2.LastAccessible = 4
	checkout2.UnavailableSince = 5
	checkout2.AvailabilityDeadline = 6
	checkout2.RemovalDetectedAt = 7
	checkout2.RemovalDeadline = 8
	if err := c.AllocateCheckout(ctx, checkout2); err != nil {
		t.Fatal(err)
	}
	f.DisplayRemote = "changed remote"
	f.CommonDirIdentity = "changed-common"
	f.LastSeen = 20
	if err := c.UpsertRepositoryFamily(ctx, f); err != nil {
		t.Fatal(err)
	}
	before, files := c.pointer, fileNames(t, c.root)
	if err := c.UpsertRepositoryFamily(ctx, f); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertDedicatedGraph(ctx, g); err != nil {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	root := c.root
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openCatalog(root, catalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	})
	families, err := reopened.ListRepositoryFamilies(ctx)
	if err != nil || !reflect.DeepEqual(families, []storage.RepositoryFamily{f, second}) {
		t.Fatalf("families=%+v err=%v", families, err)
	}
	checkouts, err := reopened.ListCheckouts(ctx, f.FamilyID)
	if err != nil || !reflect.DeepEqual(checkouts, []storage.Checkout{checkout2, checkout}) {
		t.Fatalf("checkouts=%+v err=%v", checkouts, err)
	}
	rows, err := reopened.ListDedicatedGraphs(ctx, f.FamilyID)
	if err != nil || !reflect.DeepEqual(rows, []storage.DedicatedGraph{g}) {
		t.Fatalf("graphs=%+v err=%v", rows, err)
	}
	got, found, err := reopened.GetDedicatedGraphByOwner(ctx, checkout.CheckoutID)
	if err != nil || !found || got != g {
		t.Fatalf("owner graph=%+v %v %v", got, found, err)
	}
	gotFamily, found, err := reopened.GetRepositoryFamily(ctx, f.FamilyID)
	if err != nil || !found || gotFamily != f {
		t.Fatal(gotFamily, found, err)
	}
	gotCheckout, found, err := reopened.primary.AtGenerationStore(0).(*store).GetCheckout(ctx, checkout2.CheckoutID)
	if err != nil || !found || gotCheckout != checkout2 {
		t.Fatal(gotCheckout, found, err)
	}
	if _, found, err := reopened.GetDedicatedGraph(ctx, "absent"); err != nil || found {
		t.Fatal(found, err)
	}
	if rows, err := reopened.ListCheckouts(ctx, second.FamilyID); err != nil || rows != nil {
		t.Fatal(rows, err)
	}
	if rows, err := reopened.ListDedicatedGraphs(ctx, second.FamilyID); err != nil || rows != nil {
		t.Fatal(rows, err)
	}
	if _, found, err := reopened.GetDedicatedGraphByOwner(ctx, "absent"); err != nil || found {
		t.Fatal(found, err)
	}
}

func TestNativeCatalogAllocationAndBindingRefusalsAreAtomic(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	f, checkout, g := nativeCatalogFixture(t, c)
	tests := []struct {
		name     string
		call     func() error
		sentinel error
	}{
		{"family collision", func() error { other := f; other.FamilyID = "other"; return c.UpsertRepositoryFamily(ctx, other) }, storage.ErrCatalogInvalidValue},
		{"allocation replay", func() error { return c.AllocateCheckout(ctx, checkout) }, storage.ErrCatalogStaleGuard},
		{"admin incarnation", func() error {
			other := checkout
			other.CheckoutID = "new-id"
			other.Incarnation = "new-inc"
			return c.AllocateCheckout(ctx, other)
		}, storage.ErrCatalogStaleGuard},
		{"unknown family", func() error {
			other := checkout
			other.CheckoutID = "other"
			other.FamilyID = "missing"
			return c.AllocateCheckout(ctx, other)
		}, storage.ErrCatalogInvalidValue},
		{"prefix collision", func() error {
			other := g
			other.GraphID = "other"
			other.OwnerCheckoutID = ""
			other.IsPrimaryBase = false
			return c.UpsertDedicatedGraph(ctx, other)
		}, storage.ErrCatalogInvalidValue},
		{"owner collision", func() error {
			other := g
			other.GraphID = "other"
			other.RepoPrefix = "S"
			other.IsPrimaryBase = false
			return c.UpsertDedicatedGraph(ctx, other)
		}, storage.ErrCatalogInvalidValue},
		{"primary collision", func() error {
			other := g
			other.GraphID = "other"
			other.RepoPrefix = "S"
			other.OwnerCheckoutID = ""
			return c.UpsertDedicatedGraph(ctx, other)
		}, storage.ErrCatalogInvalidValue},
		{"graph missing family", func() error { other := g; other.FamilyID = "missing"; return c.UpsertDedicatedGraph(ctx, other) }, storage.ErrCatalogInvalidValue},
		{"graph missing owner", func() error { other := g; other.OwnerCheckoutID = "missing"; return c.UpsertDedicatedGraph(ctx, other) }, storage.ErrCatalogInvalidValue},
		{"graph missing generation", func() error { other := g; other.ActiveGenerationID = 999; return c.UpsertDedicatedGraph(ctx, other) }, storage.ErrCatalogNotFound},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			before, files := c.pointer, fileNames(t, c.root)
			if err := test.call(); !errors.Is(err, test.sentinel) {
				t.Fatalf("err=%v", err)
			}
			nativeUnchanged(t, c, before, files)
		})
	}
}

func TestNativeCatalogConcurrentAllocationHasOneWinner(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	f, _, _ := nativeCatalogFixture(t, c)
	checkout := storage.Checkout{FamilyID: f.FamilyID, AdminName: "parallel", State: storage.CheckoutStateReady, DesiredMode: storage.CheckoutModeAutomatic, EffectiveMode: storage.CheckoutModeAutomatic}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, id := range []string{"a", "b"} {
		go func() {
			<-start
			row := checkout
			row.CheckoutID = id
			row.Incarnation = id
			results <- c.AllocateCheckout(ctx, row)
		}()
	}
	close(start)
	deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	wins, refusals := 0, 0
	for range 2 {
		var err error
		select {
		case err = <-results:
		case <-deadline.Done():
			t.Fatal("allocation did not complete")
		}
		if err == nil {
			wins++
		} else if errors.Is(err, storage.ErrCatalogStaleGuard) {
			refusals++
		} else {
			t.Fatal(err)
		}
	}
	if wins != 1 || refusals != 1 {
		t.Fatal(wins, refusals)
	}
	rows, err := c.ListCheckouts(ctx, f.FamilyID)
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
}

func TestNativeCatalogPrimaryMoveCommitsWholeFamily(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	f, _, g := nativeCatalogFixture(t, c)
	second := g
	second.GraphID = "graph-S"
	second.OwnerCheckoutID = ""
	second.RepoPrefix = "S"
	second.IsPrimaryBase = false
	if err := c.UpsertDedicatedGraph(ctx, second); err != nil {
		t.Fatal(err)
	}
	req := storage.SetPrimaryDedicatedGraphRequest{FamilyID: f.FamilyID, GraphID: second.GraphID, ExpectedPrimaryEpoch: 0, LastSeen: 42}
	if err := c.SetPrimaryDedicatedGraph(ctx, req); err != nil {
		t.Fatal(err)
	}
	actual, _, err := c.GetRepositoryFamily(ctx, f.FamilyID)
	if err != nil || actual.PrimaryEpoch != 1 || actual.LastSeen != 42 {
		t.Fatal(actual, err)
	}
	old, _, err := c.GetDedicatedGraph(ctx, g.GraphID)
	if err != nil || old.IsPrimaryBase {
		t.Fatal(old, err)
	}
	selected, _, err := c.GetDedicatedGraph(ctx, second.GraphID)
	if err != nil || !selected.IsPrimaryBase {
		t.Fatal(selected, err)
	}
	for _, bad := range []storage.SetPrimaryDedicatedGraphRequest{req, {FamilyID: f.FamilyID, GraphID: "missing", ExpectedPrimaryEpoch: 1}, {FamilyID: "wrong-family", GraphID: second.GraphID, ExpectedPrimaryEpoch: 0}} {
		before, files := c.pointer, fileNames(t, c.root)
		if err := c.SetPrimaryDedicatedGraph(ctx, bad); err == nil {
			t.Fatal("accepted invalid primary move")
		}
		nativeUnchanged(t, c, before, files)
	}
}

func TestNativeDedicatedAuthorityDesireReplayAndRestart(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	_, checkout, g := nativeCatalogFixture(t, c)
	b, err := c.Begin(ctx, requestFor(c, "before-authority", "old"))
	if err != nil {
		t.Fatal(err)
	}
	a := nativeAuthority(t, c, g, checkout)
	if a.GenerationFloor != b.attempt.record.Generation || a.Epoch != 1 || a.GraphID != g.GraphID || a.Owner.Incarnation != checkout.Incarnation {
		t.Fatal(a)
	}
	identity := storage.DedicatedBaseIdentity{TreeOID: "tree-2", ConfigHash: "cfg", ExtractorVersions: "extractor", ResolverVersion: "resolver", DependencyRevision: "dependencies"}
	desire, err := c.RecordDedicatedBaseDesire(ctx, storage.RecordDedicatedBaseDesireRequest{Authority: a, Identity: identity})
	if err != nil || desire.Epoch != 1 || desire.Identity != identity {
		t.Fatal(desire, err)
	}
	before, files := c.pointer, fileNames(t, c.root)
	repeated, err := c.AcquireDedicatedBaseAuthority(ctx, storage.AcquireDedicatedBaseAuthorityRequest{GraphID: g.GraphID, Owner: a.Owner, Token: a.Token, ExpectedEpoch: 999, ExpectedToken: "obsolete"})
	if err != nil || repeated != a {
		t.Fatal(repeated, err)
	}
	repeatedDesire, err := c.RecordDedicatedBaseDesire(ctx, storage.RecordDedicatedBaseDesireRequest{Authority: a, ExpectedDesiredEpoch: 1, Identity: identity})
	if err != nil || repeatedDesire != desire {
		t.Fatal(repeatedDesire, err)
	}
	nativeUnchanged(t, c, before, files)
	next, err := c.AcquireDedicatedBaseAuthority(ctx, storage.AcquireDedicatedBaseAuthorityRequest{GraphID: g.GraphID, Owner: a.Owner, Token: "next-token", ExpectedEpoch: a.Epoch, ExpectedToken: a.Token})
	if err != nil || next.Epoch != 2 || next.GenerationFloor != a.GenerationFloor {
		t.Fatal(next, err)
	}
	current, found, err := c.primary.DedicatedBasePublication(ctx, g.GraphID)
	if err != nil || !found || current.Desire.Authority != next || current.Desire.Identity != identity || current.AttemptState != "idle" || current.Claim.GenerationID != 0 {
		t.Fatal(current, found, err)
	}
	identity.TreeOID = "tree-3"
	identity.DependencyRevision = "new-dependency"
	changed, err := c.RecordDedicatedBaseDesire(ctx, storage.RecordDedicatedBaseDesireRequest{Authority: next, ExpectedDesiredEpoch: 1, Identity: identity})
	if err != nil || changed.Epoch != 2 {
		t.Fatal(changed, err)
	}
	root := c.root
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openCatalog(root, catalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	})
	got, found, err := reopened.DedicatedBasePublication(ctx, g.GraphID)
	if err != nil || !found || got.Desire != changed {
		t.Fatal(got, found, err)
	}
	if got, found, err := reopened.DedicatedBasePublication(ctx, "unknown"); err != nil || found || got != (storage.DedicatedBasePublication{}) {
		t.Fatal(got, found, err)
	}
}

func TestNativeDedicatedAuthorityAndDesireStaleGuards(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	_, checkout, g := nativeCatalogFixture(t, c)
	a := nativeAuthority(t, c, g, checkout)
	identity := storage.DedicatedBaseIdentity{TreeOID: "tree", ConfigHash: "config", ExtractorVersions: "extractor", ResolverVersion: "resolver"}
	for _, change := range []func(*storage.AcquireDedicatedBaseAuthorityRequest){func(r *storage.AcquireDedicatedBaseAuthorityRequest) { r.ExpectedEpoch = 0 }, func(r *storage.AcquireDedicatedBaseAuthorityRequest) { r.ExpectedToken = "wrong" }, func(r *storage.AcquireDedicatedBaseAuthorityRequest) { r.Owner.Incarnation = "wrong" }, func(r *storage.AcquireDedicatedBaseAuthorityRequest) { r.GraphID = "missing" }} {
		req := storage.AcquireDedicatedBaseAuthorityRequest{GraphID: g.GraphID, Owner: a.Owner, ExpectedEpoch: 1, ExpectedToken: a.Token, Token: "new"}
		change(&req)
		before, files := c.pointer, fileNames(t, c.root)
		if _, err := c.AcquireDedicatedBaseAuthority(ctx, req); !errors.Is(err, storage.ErrCatalogStaleGuard) {
			t.Fatal(err)
		}
		nativeUnchanged(t, c, before, files)
	}
	for _, change := range []func(*storage.RecordDedicatedBaseDesireRequest){func(r *storage.RecordDedicatedBaseDesireRequest) { r.ExpectedDesiredEpoch = 1 }, func(r *storage.RecordDedicatedBaseDesireRequest) { r.Authority.Token = "wrong" }, func(r *storage.RecordDedicatedBaseDesireRequest) { r.Authority.RepoPrefix = "wrong" }, func(r *storage.RecordDedicatedBaseDesireRequest) { r.Authority.FamilyID = "wrong" }} {
		req := storage.RecordDedicatedBaseDesireRequest{Authority: a, Identity: identity}
		change(&req)
		before, files := c.pointer, fileNames(t, c.root)
		if _, err := c.RecordDedicatedBaseDesire(ctx, req); !errors.Is(err, storage.ErrCatalogStaleGuard) {
			t.Fatal(err)
		}
		nativeUnchanged(t, c, before, files)
	}
	before, files := c.pointer, fileNames(t, c.root)
	if _, err := c.RecordDedicatedBaseDesire(ctx, storage.RecordDedicatedBaseDesireRequest{Authority: a, Identity: storage.DedicatedBaseIdentity{TreeOID: "tree"}}); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
}

func TestNativeDedicatedOwnerMustRemainSteady(t *testing.T) {
	changes := []struct {
		name   string
		change func(*storage.Checkout, *storage.DedicatedGraph)
	}{
		{"state", func(c *storage.Checkout, _ *storage.DedicatedGraph) { c.State = storage.CheckoutStateUnavailable }},
		{"desired", func(c *storage.Checkout, _ *storage.DedicatedGraph) { c.DesiredMode = storage.CheckoutModeAutomatic }},
		{"effective", func(c *storage.Checkout, _ *storage.DedicatedGraph) { c.EffectiveMode = storage.CheckoutModeAutomatic }},
		{"transition", func(c *storage.Checkout, _ *storage.DedicatedGraph) { c.ActiveIntentTransitionID = "in-flight" }},
		{"incarnation", func(c *storage.Checkout, _ *storage.DedicatedGraph) { c.Incarnation = "new" }},
		{"family", func(c *storage.Checkout, _ *storage.DedicatedGraph) { c.FamilyID = "other" }},
		{"graph state", func(_ *storage.Checkout, g *storage.DedicatedGraph) { g.State = "unavailable" }},
	}
	for _, test := range changes {
		t.Run(test.name, func(t *testing.T) {
			c := newCatalog(t)
			ctx := context.Background()
			_, checkout, g := nativeCatalogFixture(t, c)
			a := nativeAuthority(t, c, g, checkout)
			test.change(&checkout, &g)
			// Later checkout transition APIs are not part of this checkpoint. Inject
			// their resulting stored scalar rows to isolate every owner guard.
			if err := nativeCatalogPut(&c.manifest, nativeCatalogKey("checkout", checkout.CheckoutID), checkout); err != nil {
				t.Fatal(err)
			}
			if err := nativeCatalogPut(&c.manifest, nativeCatalogKey("graph", g.GraphID), g); err != nil {
				t.Fatal(err)
			}
			before, files := c.pointer, fileNames(t, c.root)
			if _, err := c.AcquireDedicatedBaseAuthority(ctx, storage.AcquireDedicatedBaseAuthorityRequest{GraphID: g.GraphID, Owner: a.Owner, Token: a.Token}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal(err)
			}
			if _, err := c.RecordDedicatedBaseDesire(ctx, storage.RecordDedicatedBaseDesireRequest{Authority: a, Identity: storage.DedicatedBaseIdentity{TreeOID: "t", ConfigHash: "c", ExtractorVersions: "e", ResolverVersion: "r"}}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal(err)
			}
			nativeUnchanged(t, c, before, files)
		})
	}
}

func TestNativeDedicatedIdentityUpsertCannotTakePublicationAuthority(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	_, checkout, g := nativeCatalogFixture(t, c)
	a := nativeAuthority(t, c, g, checkout)
	before, files := c.pointer, fileNames(t, c.root)
	changed := g
	changed.ActiveGenerationID = 999
	if err := c.UpsertDedicatedGraph(ctx, changed); err != nil {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	for _, change := range []func(*storage.DedicatedGraph){func(g *storage.DedicatedGraph) { g.OwnerCheckoutID = "" }, func(g *storage.DedicatedGraph) { g.FamilyID = "other" }, func(g *storage.DedicatedGraph) { g.RepoPrefix = "S" }} {
		changed := g
		change(&changed)
		if err := c.UpsertDedicatedGraph(ctx, changed); !errors.Is(err, storage.ErrCatalogStaleGuard) {
			t.Fatal(err)
		}
		nativeUnchanged(t, c, before, files)
	}
	g.State = storage.DedicatedGraphClosing
	if err := c.UpsertDedicatedGraph(ctx, g); err != nil {
		t.Fatal(err)
	}
	before, files = c.pointer, fileNames(t, c.root)
	g.State = storage.DedicatedGraphReady
	if err := c.UpsertDedicatedGraph(ctx, g); !errors.Is(err, storage.ErrCatalogGraphClosing) {
		t.Fatal(err)
	}
	if err := c.SetPrimaryDedicatedGraph(ctx, storage.SetPrimaryDedicatedGraphRequest{FamilyID: g.FamilyID, GraphID: g.GraphID}); !errors.Is(err, storage.ErrCatalogGraphClosing) {
		t.Fatal(err)
	}
	if _, err := c.AcquireDedicatedBaseAuthority(ctx, storage.AcquireDedicatedBaseAuthorityRequest{GraphID: g.GraphID, Owner: a.Owner, Token: a.Token}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
}

func TestNativeCatalogRecordAndEpochExhaustionRefuse(t *testing.T) {
	for _, which := range []string{"record", "catalog", "authority", "desire", "primary"} {
		t.Run(which, func(t *testing.T) {
			c := newCatalog(t)
			ctx := context.Background()
			f, checkout, g := nativeCatalogFixture(t, c)
			a := nativeAuthority(t, c, g, checkout)
			switch which {
			case "record":
				key := nativeCatalogKey("family", f.FamilyID)
				r := c.manifest.Records[key]
				r.Revision = math.MaxUint64
				c.manifest.Records[key] = r
			case "catalog":
				c.manifest.Epoch = math.MaxUint64
			case "authority":
				p, _, err := c.DedicatedBasePublication(ctx, g.GraphID)
				if err != nil {
					t.Fatal(err)
				}
				p.Desire.Authority.Epoch = math.MaxInt64
				p.Claim.Desire = p.Desire
				if err := nativeCatalogPut(&c.manifest, nativeCatalogKey("publication", g.GraphID), p); err != nil {
					t.Fatal(err)
				}
				a = p.Desire.Authority
			case "desire":
				p, _, err := c.DedicatedBasePublication(ctx, g.GraphID)
				if err != nil {
					t.Fatal(err)
				}
				p.Desire.Epoch = math.MaxInt64
				p.Desire.Identity = storage.DedicatedBaseIdentity{TreeOID: "t", ConfigHash: "c", ExtractorVersions: "e", ResolverVersion: "r"}
				p.Claim.Desire = p.Desire
				if err := nativeCatalogPut(&c.manifest, nativeCatalogKey("publication", g.GraphID), p); err != nil {
					t.Fatal(err)
				}
			case "primary":
				f.PrimaryEpoch = math.MaxInt64
				if err := nativeCatalogPut(&c.manifest, nativeCatalogKey("family", f.FamilyID), f); err != nil {
					t.Fatal(err)
				}
			}
			before, files := c.pointer, fileNames(t, c.root)
			var err error
			switch which {
			case "record", "catalog":
				f.LastSeen++
				err = c.UpsertRepositoryFamily(ctx, f)
			case "authority":
				_, err = c.AcquireDedicatedBaseAuthority(ctx, storage.AcquireDedicatedBaseAuthorityRequest{GraphID: g.GraphID, Owner: a.Owner, ExpectedEpoch: a.Epoch, ExpectedToken: a.Token, Token: "new"})
			case "desire":
				_, err = c.RecordDedicatedBaseDesire(ctx, storage.RecordDedicatedBaseDesireRequest{Authority: a, ExpectedDesiredEpoch: math.MaxInt64, Identity: storage.DedicatedBaseIdentity{TreeOID: "new", ConfigHash: "c", ExtractorVersions: "e", ResolverVersion: "r"}})
			case "primary":
				err = c.SetPrimaryDedicatedGraph(ctx, storage.SetPrimaryDedicatedGraphRequest{FamilyID: f.FamilyID, GraphID: g.GraphID, ExpectedPrimaryEpoch: math.MaxInt64})
			}
			if which == "record" || which == "catalog" {
				wantKind(t, err, resourceCap)
			} else if !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatalf("exhausted counter error=%v", err)
			}
			nativeUnchanged(t, c, before, files)
		})
	}
}

func TestNativeCatalogTransitionFaultsRecoverWholeRecords(t *testing.T) {
	for _, point := range baseFaultPoints[7:] {
		t.Run(point, func(t *testing.T) {
			c := newCatalog(t)
			ctx := context.Background()
			f, _, g := nativeCatalogFixture(t, c)
			next := g
			next.GraphID = "second"
			next.OwnerCheckoutID = ""
			next.RepoPrefix = "S"
			next.IsPrimaryBase = false
			if err := c.UpsertDedicatedGraph(ctx, next); err != nil {
				t.Fatal(err)
			}
			stopped := false
			c.opts.faultHook = func(got string) error {
				if got == point {
					stopped = true
					return errors.New("stop catalog transition")
				}
				if stopped {
					t.Error("ran a later durable step")
				}
				return nil
			}
			err := c.SetPrimaryDedicatedGraph(ctx, storage.SetPrimaryDedicatedGraphRequest{FamilyID: f.FamilyID, GraphID: next.GraphID, ExpectedPrimaryEpoch: 0, LastSeen: 43})
			if err == nil || !stopped {
				t.Fatal(err, stopped)
			}
			root := c.root
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := openCatalog(root, catalogOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := reopened.Close(); err != nil {
					t.Error(err)
				}
			}()
			got, _, err := reopened.GetRepositoryFamily(ctx, f.FamilyID)
			if err != nil {
				t.Fatal(err)
			}
			old, _, err := reopened.GetDedicatedGraph(ctx, g.GraphID)
			if err != nil {
				t.Fatal(err)
			}
			fresh, _, err := reopened.GetDedicatedGraph(ctx, next.GraphID)
			if err != nil {
				t.Fatal(err)
			}
			if point == "pointer_replace" || point == "pointer_parent_sync" {
				if got.PrimaryEpoch != 1 || got.LastSeen != 43 || old.IsPrimaryBase || !fresh.IsPrimaryBase {
					t.Fatal("mixed new primary", got, old, fresh)
				}
			} else if got != f || old != g || fresh != next {
				t.Fatal("mixed old primary", got, old, fresh)
			}
		})
	}
}

func TestNativeCatalogCorruptRowsAndIndexesRefuse(t *testing.T) {
	c := newCatalog(t)
	_, checkout, g := nativeCatalogFixture(t, c)
	nativeAuthority(t, c, g, checkout)
	mutations := []struct {
		name   string
		change func(*catalogManifest)
	}{
		{"missing index", func(m *catalogManifest) { delete(m.Records, nativeCatalogKey("prefix", g.RepoPrefix)) }},
		{"wrong index", func(m *catalogManifest) {
			if err := nativeCatalogPut(m, nativeCatalogKey("owner", checkout.CheckoutID), "wrong"); err != nil {
				t.Fatal(err)
			}
		}},
		{"dangling index", func(m *catalogManifest) {
			if err := nativeCatalogPut(m, nativeCatalogKey("owner", "unknown"), g.GraphID); err != nil {
				t.Fatal(err)
			}
		}},
		{"key identity", func(m *catalogManifest) {
			key := nativeCatalogKey("graph", g.GraphID)
			m.Records[nativeCatalogKey("graph", "wrong")] = m.Records[key]
			delete(m.Records, key)
		}},
		{"fingerprint", func(m *catalogManifest) {
			key := nativeCatalogKey("graph", g.GraphID)
			r := m.Records[key]
			r.Fingerprint = "wrong"
			m.Records[key] = r
		}},
		{"unknown kind", func(m *catalogManifest) {
			if err := nativeCatalogPut(m, nativeCatalogKey("future", "row"), "value"); err != nil {
				t.Fatal(err)
			}
		}},
		{"missing family", func(m *catalogManifest) { delete(m.Records, nativeCatalogKey("family", g.FamilyID)) }},
		{"missing checkout", func(m *catalogManifest) { delete(m.Records, nativeCatalogKey("checkout", checkout.CheckoutID)) }},
		{"bad graph schema", func(m *catalogManifest) {
			if err := nativeCatalogPut(m, nativeCatalogKey("graph", g.GraphID), map[string]any{"unknown": "field"}); err != nil {
				t.Fatal(err)
			}
		}},
		{"bad publication", func(m *catalogManifest) {
			p, _, err := nativeCatalogRead[storage.DedicatedBasePublication](*m, nativeCatalogKey("publication", g.GraphID))
			if err != nil {
				t.Fatal(err)
			}
			p.Claim.GenerationID = 1
			if err := nativeCatalogPut(m, nativeCatalogKey("publication", g.GraphID), p); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, test := range mutations {
		t.Run(test.name, func(t *testing.T) {
			m := cloneManifest(c.manifest)
			test.change(&m)
			err := validateManifest(m)
			if err == nil {
				t.Fatal("accepted corrupt native catalog")
			}
			wantKind(t, err, corruptPayload)
		})
	}
	key := nativeCatalogKey("family", "aaa")
	if err := nativeCatalogPut(&c.manifest, key, map[string]any{"unknown": "field"}); err != nil {
		t.Fatal(err)
	}
	if rows, err := c.ListRepositoryFamilies(context.Background()); err == nil || rows != nil {
		t.Fatal("returned partial family list", rows, err)
	}
}

func TestNativeCatalogReservedRowsCannotBeWrittenByGraphPublication(t *testing.T) {
	c := newCatalog(t)
	f, _, _ := nativeCatalogFixture(t, c)
	key := nativeCatalogKey("family", f.FamilyID)
	request := requestFor(c, "reserved-record", "v1")
	record := c.manifest.Records[key]
	request.Expected.Records[key] = recordGuard{Revision: record.Revision, Fingerprint: record.Fingerprint}
	b := startBuild(t, c, request, "new")
	candidate := sealBuild(t, c, b)
	f.LastSeen = 999
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	record.Revision++
	record.Value = raw
	record.Fingerprint = digest(raw)
	before, files := c.pointer, fileNames(t, c.root)
	_, err = c.Prepare(context.Background(), candidate, publicationChanges{Routes: map[string]versionRef{}, Records: map[string]catalogRecord{key: record}})
	if !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
}

func TestNativeCatalogInputAndAdmissionRefusals(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	f, checkout, g := nativeCatalogFixture(t, c)
	invalid := []func() error{
		func() error { bad := f; bad.FamilyID = ""; return c.UpsertRepositoryFamily(ctx, bad) },
		func() error {
			bad := f
			bad.DisplayRemote = string([]byte{0xff})
			return c.UpsertRepositoryFamily(ctx, bad)
		},
		func() error {
			bad := checkout
			bad.CheckoutID = "new"
			bad.AdminName = ""
			return c.AllocateCheckout(ctx, bad)
		},
		func() error { bad := checkout; bad.State = "bad"; return c.AllocateCheckout(ctx, bad) },
		func() error { bad := checkout; bad.DesiredMode = "bad"; return c.AllocateCheckout(ctx, bad) },
		func() error { bad := checkout; bad.EffectiveMode = "bad"; return c.AllocateCheckout(ctx, bad) },
		func() error { bad := g; bad.RepoPrefix = ""; return c.UpsertDedicatedGraph(ctx, bad) },
		func() error {
			_, err := c.AcquireDedicatedBaseAuthority(ctx, storage.AcquireDedicatedBaseAuthorityRequest{})
			return err
		},
		func() error {
			_, err := c.AcquireDedicatedBaseAuthority(ctx, storage.AcquireDedicatedBaseAuthorityRequest{GraphID: g.GraphID, Owner: storage.DedicatedBaseOwner{CheckoutID: checkout.CheckoutID, Incarnation: checkout.Incarnation}, Token: "token", ExpectedEpoch: -1})
			return err
		},
	}
	for _, call := range invalid {
		before, files := c.pointer, fileNames(t, c.root)
		if err := call(); !errors.Is(err, storage.ErrCatalogInvalidValue) {
			t.Fatal(err)
		}
		nativeUnchanged(t, c, before, files)
	}
	//nolint:staticcheck // nil context is an intentional public-boundary refusal.
	if _, _, err := c.GetCheckout(nil, checkout.CheckoutID); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := c.UpsertRepositoryFamily(canceled, f); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if rows, err := c.ListDedicatedGraphs(canceled, f.FamilyID); !errors.Is(err, context.Canceled) || rows != nil {
		t.Fatal(rows, err)
	}
	c.uncertain = true
	if _, _, err := c.GetCheckout(ctx, checkout.CheckoutID); err == nil {
		t.Fatal("read uncertain catalog")
	}
	c.uncertain = false
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertRepositoryFamily(ctx, f); err == nil {
		t.Fatal("wrote closed catalog")
	}
	if _, _, err := c.GetDedicatedGraph(ctx, g.GraphID); err == nil {
		t.Fatal("read closed catalog")
	}
	var absent *store
	if _, _, err := absent.DedicatedBasePublication(ctx, g.GraphID); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
}

func TestNativeCatalogTupleKeysAndTornTemporaryFiles(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	a := storage.RepositoryFamily{FamilyID: "a/b", CommonDirIdentity: "common/a/b", State: "present"}
	b := storage.RepositoryFamily{FamilyID: "a", CommonDirIdentity: "common/a", State: "present"}
	for _, family := range []storage.RepositoryFamily{a, b} {
		if err := c.UpsertRepositoryFamily(ctx, family); err != nil {
			t.Fatal(err)
		}
	}
	if nativeCatalogKey("admin", "a/b", "c") == nativeCatalogKey("admin", "a", "b/c") {
		t.Fatal("tuple key alias")
	}
	for i, family := range []storage.RepositoryFamily{a, b} {
		row := storage.Checkout{CheckoutID: []string{"字/one", "字/two"}[i], Incarnation: "inc", FamilyID: family.FamilyID, AdminName: "../same", State: storage.CheckoutStateReady, DesiredMode: storage.CheckoutModeAutomatic, EffectiveMode: storage.CheckoutModeAutomatic}
		if err := c.AllocateCheckout(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	root := c.root
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "catalog", ".manifest-torn"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".pointer-torn"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	reopened, err := openCatalog(root, catalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	}()
	families, err := reopened.ListRepositoryFamilies(ctx)
	if err != nil || len(families) != 2 {
		t.Fatal(families, err)
	}
	for _, family := range []storage.RepositoryFamily{a, b} {
		rows, err := reopened.ListCheckouts(ctx, family.FamilyID)
		if err != nil || len(rows) != 1 || !strings.HasPrefix(rows[0].CheckoutID, "字/") {
			t.Fatal(rows, err)
		}
	}
}

func TestNativeCatalogIdentityUpdatesRemoveOnlyOldIndexes(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	f, checkout, g := nativeCatalogFixture(t, c)
	f.CommonDirIdentity = "new-common"
	if err := c.UpsertRepositoryFamily(ctx, f); err != nil {
		t.Fatal(err)
	}
	otherFamily := f
	otherFamily.FamilyID = "other-family"
	otherFamily.CommonDirIdentity = "common-R"
	if err := c.UpsertRepositoryFamily(ctx, otherFamily); err != nil {
		t.Fatal(err)
	}
	second := checkout
	second.CheckoutID = "second"
	second.Incarnation = "second"
	second.AdminName = "second"
	if err := c.AllocateCheckout(ctx, second); err != nil {
		t.Fatal(err)
	}
	g.OwnerCheckoutID = second.CheckoutID
	g.RepoPrefix = "new-prefix"
	g.IsPrimaryBase = false
	if err := c.UpsertDedicatedGraph(ctx, g); err != nil {
		t.Fatal(err)
	}
	if _, found, err := c.GetDedicatedGraphByOwner(ctx, checkout.CheckoutID); err != nil || found {
		t.Fatal(found, err)
	}
	byOwner, found, err := c.GetDedicatedGraphByOwner(ctx, second.CheckoutID)
	if err != nil || !found || byOwner != g {
		t.Fatal(byOwner, found, err)
	}
	oldBinding := g
	oldBinding.GraphID = "old-binding"
	oldBinding.OwnerCheckoutID = checkout.CheckoutID
	oldBinding.RepoPrefix = "R"
	oldBinding.IsPrimaryBase = true
	if err := c.UpsertDedicatedGraph(ctx, oldBinding); err != nil {
		t.Fatal(err)
	}
	b, err := c.Begin(ctx, requestFor(c, "active-reference", "v"))
	if err != nil {
		t.Fatal(err)
	}
	g.ActiveGenerationID = b.attempt.record.Generation
	if err := c.UpsertDedicatedGraph(ctx, g); err != nil {
		t.Fatal(err)
	}
	c.manifest.CleanupFences[b.attempt.record.Request.Inputs.Version.key()] = "fenced"
	before, files := c.pointer, fileNames(t, c.root)
	if err := c.UpsertDedicatedGraph(ctx, g); err != nil {
		t.Fatal("unchanged graph must not re-admit its fenced active pointer", err)
	}
	nativeUnchanged(t, c, before, files)
}

func TestNativeDedicatedAuthorityAbsentAndStoredOwnerRefuse(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	_, checkout, g := nativeCatalogFixture(t, c)
	request := storage.AcquireDedicatedBaseAuthorityRequest{GraphID: g.GraphID, Owner: storage.DedicatedBaseOwner{CheckoutID: checkout.CheckoutID, Incarnation: checkout.Incarnation}, Token: "token", ExpectedEpoch: 1}
	before, files := c.pointer, fileNames(t, c.root)
	if _, err := c.AcquireDedicatedBaseAuthority(ctx, request); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	request.ExpectedEpoch = 0
	request.ExpectedToken = "unexpected"
	if _, err := c.AcquireDedicatedBaseAuthority(ctx, request); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	a := nativeAuthority(t, c, g, checkout)
	p, _, err := c.DedicatedBasePublication(ctx, g.GraphID)
	if err != nil {
		t.Fatal(err)
	}
	p.Desire.Authority.Owner.Incarnation = "old-incarnation"
	p.Claim.Desire = p.Desire
	if err := nativeCatalogPut(&c.manifest, nativeCatalogKey("publication", g.GraphID), p); err != nil {
		t.Fatal(err)
	}
	if _, err := c.AcquireDedicatedBaseAuthority(ctx, storage.AcquireDedicatedBaseAuthorityRequest{GraphID: g.GraphID, Owner: a.Owner, Token: a.Token}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
}

func TestNativeCatalogRetainedGenerationFenceNeedsNoAttemptRecord(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	_, _, g := nativeCatalogFixture(t, c)
	build := startBuild(t, c, requestFor(c, "retained-active", "ready"), "Ready")
	id := build.attempt.record.Generation
	checkContract(t, c.primary.PublishPayloadGeneration(ctx, id, 1))
	root := c.root
	checkContract(t, c.Close())
	nativeFixtureAuxiliary(t, root, catalogPebbleChange{Key: "a/attempt/" + digest([]byte(build.Operation)), Delete: true})
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	if reopened.generations[id].record.Generation != 0 {
		t.Fatal("fixture retained private identity")
	}
	reference := reopened.manifest.SealedGenerations[id]
	reopened.manifest.CleanupFences[reference.Version.key()] = "retiring"
	before, files := reopened.pointer, fileNames(t, root)
	g.ActiveGenerationID = id
	if err := reopened.UpsertDedicatedGraph(ctx, g); !errors.Is(err, storage.ErrCatalogGenerationRetiring) {
		t.Fatal("retained generation lost its fence", err)
	}
	nativeUnchanged(t, reopened, before, files)
}
