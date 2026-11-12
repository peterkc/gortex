//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

// Exact existing indexer.CheckoutCatalog subset, not whole-catalog conformance.
var _ interface {
	ClaimDedicatedBaseBuild(context.Context, storage.ClaimDedicatedBaseBuildRequest) (storage.DedicatedBaseBuildClaim, error)
	FailDedicatedBaseBuild(context.Context, storage.FailDedicatedBaseBuildRequest) error
	AdoptDedicatedBaseGeneration(context.Context, storage.AdoptDedicatedBaseGenerationRequest) (storage.DedicatedBaseAdoption, error)
	ObserveDedicatedBaseAdoptions(func(storage.DedicatedBaseAdoptionEvent)) func()
	GetViewGeneration(context.Context, int64) (storage.ViewGeneration, bool, error)
} = (*catalog)(nil)
var _ interface {
	ViewGenerationRecord(context.Context, int64) (storage.ViewGeneration, bool, error)
} = (*store)(nil)

func nativeDesire(t *testing.T, c *catalog) storage.DedicatedBaseDesire {
	t.Helper()
	_, owner, g := nativeCatalogFixture(t, c)
	a := nativeAuthority(t, c, g, owner)
	d, err := c.RecordDedicatedBaseDesire(context.Background(), storage.RecordDedicatedBaseDesireRequest{Authority: a, Identity: storage.DedicatedBaseIdentity{TreeOID: "tree-a", ConfigHash: "config", ExtractorVersions: "extractors", ResolverVersion: "resolver", DependencyRevision: "deps"}})
	if err != nil {
		t.Fatal(err)
	}
	return d
}
func nativeDedicatedClaim(t *testing.T, c *catalog, d storage.DedicatedBaseDesire, token string, active int64) storage.DedicatedBaseBuildClaim {
	t.Helper()
	claim, err := c.ClaimDedicatedBaseBuild(context.Background(), storage.ClaimDedicatedBaseBuildRequest{Desire: d, AttemptToken: token, ExpectedActiveGenerationID: active, LayerID: "layer/字", LowerViewFingerprint: "lower", ProvenanceCommitOID: "commit-a", CreatedAt: 20})
	if err != nil {
		t.Fatal(err)
	}
	return claim
}
func nativePublishClaim(t *testing.T, c *catalog, claim storage.DedicatedBaseBuildClaim) {
	t.Helper()
	s, err := c.primary.AtManagedGenerationStore(claim.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	s.AddNode(&graph.Node{ID: "R:a", RepoPrefix: "R", Name: "a", FilePath: "R/a.go", Kind: graph.KindFunction})
	if err := c.primary.PublishPayloadGeneration(context.Background(), claim.GenerationID, 30); err != nil {
		t.Fatal(err)
	}
}
func nativeAdoptClaim(t *testing.T, c *catalog, claim storage.DedicatedBaseBuildClaim) storage.DedicatedBaseAdoption {
	t.Helper()
	out, err := c.AdoptDedicatedBaseGeneration(context.Background(), storage.AdoptDedicatedBaseGenerationRequest{Claim: claim})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
func TestDedicatedNativeClaimPublishAdoptAndIdleRestart(t *testing.T) {
	ctx := context.Background()
	c := newCatalog(t)
	d := nativeDesire(t, c)
	claim := nativeDedicatedClaim(t, c, d, "first", 0)
	if claim.Status != "allocated" || claim.GenerationID <= d.Authority.GenerationFloor {
		t.Fatal(claim)
	}
	follower := nativeDedicatedClaim(t, c, d, "follower", 0)
	if follower.Status != "building" || follower.AttemptToken != claim.AttemptToken || follower.GenerationID != claim.GenerationID {
		t.Fatal(follower)
	}
	before, files := c.pointer, fileNames(t, c.root)
	validated, err := c.ClaimDedicatedBaseBuild(ctx, storage.ClaimDedicatedBaseBuildRequest{Desire: d, AttemptToken: claim.AttemptToken, ExistingGenerationID: claim.GenerationID})
	if err != nil || validated.Status != "building" {
		t.Fatalf("validated=%+v err=%v", validated, err)
	}
	nativeUnchanged(t, c, before, files)
	nativePublishClaim(t, c, claim)
	ready := nativeDedicatedClaim(t, c, d, "unused", 0)
	if ready.Status != "ready" || ready.GenerationID != claim.GenerationID {
		t.Fatal(ready)
	}
	out := nativeAdoptClaim(t, c, ready)
	if out.GenerationID != claim.GenerationID || out.PreviousGenerationID != 0 || out.AlreadyAdopted || !out.HeadAdvanced || out.TreeOID != "tree-a" || out.CommitOID != "commit-a" {
		t.Fatal(out)
	}
	row, found, err := c.GetCheckout(ctx, d.Authority.Owner.CheckoutID)
	if err != nil || !found || row.HeadTree != "tree-a" || row.HeadCommit != "commit-a" || row.LastSeen != 20 {
		t.Fatalf("%+v %v", row, err)
	}
	before, files = c.pointer, fileNames(t, c.root)
	for range 3 {
		replay := nativeDedicatedClaim(t, c, d, "ignored", claim.GenerationID)
		if !replay.AlreadyAdopted || replay.AttemptToken != claim.AttemptToken {
			t.Fatal(replay)
		}
		adopted := nativeAdoptClaim(t, c, replay)
		if !adopted.AlreadyAdopted || adopted.TreeOID != "" || adopted.HeadAdvanced {
			t.Fatal(adopted)
		}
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
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	}()
	before, files = reopened.pointer, fileNames(t, reopened.root)
	replay := nativeDedicatedClaim(t, reopened, d, "restart", claim.GenerationID)
	if !nativeAdoptClaim(t, reopened, replay).AlreadyAdopted {
		t.Fatal("restart lost adoption")
	}
	nativeUnchanged(t, reopened, before, files)
	if got := reopened.primary.AtGenerationStore(claim.GenerationID).GetNode("R:a"); got == nil || got.Name != "a" {
		t.Fatal(got)
	}
}
func TestDedicatedNativeConcurrentClaimHasOnePhysicalWriter(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	const count = 6
	claims := make([]storage.DedicatedBaseBuildClaim, count)
	errs := make([]error, count)
	var wg sync.WaitGroup
	for i := range count {
		wg.Go(func() {
			claims[i], errs[i] = c.ClaimDedicatedBaseBuild(context.Background(), storage.ClaimDedicatedBaseBuildRequest{Desire: d, AttemptToken: fmt.Sprint(i)})
		})
	}
	wg.Wait()
	allocated := 0
	for i, claim := range claims {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if claim.GenerationID != claims[0].GenerationID || claim.AttemptToken != claims[0].AttemptToken {
			t.Fatal(claims)
		}
		if claim.Status == "allocated" {
			allocated++
		}
	}
	if allocated != 1 || c.generationHighWater != 1 {
		t.Fatalf("allocated=%d high=%d", allocated, c.generationHighWater)
	}
}
func TestDedicatedNativeDesireABAReusesAndRelabelsFullRoots(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	firstIdentity := d.Identity
	a := nativeDedicatedClaim(t, c, d, "a", 0)
	nativePublishClaim(t, c, a)
	nativeAdoptClaim(t, c, a)
	changed := d.Identity
	changed.TreeOID = "tree-b"
	var err error
	d, err = c.RecordDedicatedBaseDesire(context.Background(), storage.RecordDedicatedBaseDesireRequest{Authority: d.Authority, ExpectedDesiredEpoch: d.Epoch, Identity: changed})
	if err != nil {
		t.Fatal(err)
	}
	b := nativeDedicatedClaim(t, c, d, "b", a.GenerationID)
	nativePublishClaim(t, c, b)
	out := nativeAdoptClaim(t, c, b)
	if !out.PreviousSuperseded || out.AdoptedRestored {
		t.Fatal(out)
	}
	d, err = c.RecordDedicatedBaseDesire(context.Background(), storage.RecordDedicatedBaseDesireRequest{Authority: d.Authority, ExpectedDesiredEpoch: d.Epoch, Identity: firstIdentity})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.AdoptDedicatedBaseGeneration(context.Background(), storage.AdoptDedicatedBaseGenerationRequest{Claim: a}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	reuse := nativeDedicatedClaim(t, c, d, "a-again", b.GenerationID)
	if reuse.Status != "ready" || reuse.GenerationID != a.GenerationID || reuse.ExpectedActiveGenerationID != b.GenerationID {
		t.Fatal(reuse)
	}
	out = nativeAdoptClaim(t, c, reuse)
	if !out.PreviousSuperseded || !out.AdoptedRestored {
		t.Fatal(out)
	}
	ga, _, err := c.GetViewGeneration(context.Background(), a.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	gb, _, err := c.GetViewGeneration(context.Background(), b.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	if ga.State != storage.ViewGenerationReady || gb.State != storage.ViewGenerationSuperseded {
		t.Fatalf("a=%+v b=%+v", ga, gb)
	}
	// Reuse ignores the caller's later provenance commit, preserving the built point.
	if out.CommitOID != "commit-a" {
		t.Fatal(out)
	}
}
func TestDedicatedNativePolicyFloorAndFenceRefuseReuse(t *testing.T) {
	for _, field := range []string{"config", "extractors", "resolver", "dependency", "floor", "fence", "foreign"} {
		t.Run(field, func(t *testing.T) {
			c := newCatalog(t)
			d := nativeDesire(t, c)
			first := nativeDedicatedClaim(t, c, d, "a", 0)
			nativePublishClaim(t, c, first)
			identity := d.Identity
			switch field {
			case "config":
				identity.ConfigHash = "new"
			case "extractors":
				identity.ExtractorVersions = "new"
			case "resolver":
				identity.ResolverVersion = "new"
			case "dependency":
				identity.DependencyRevision = "new"
			default:
				identity.TreeOID = "tree-b"
			}
			next, err := c.RecordDedicatedBaseDesire(context.Background(), storage.RecordDedicatedBaseDesireRequest{Authority: d.Authority, ExpectedDesiredEpoch: d.Epoch, Identity: identity})
			if err != nil {
				t.Fatal(err)
			}
			if field == "floor" {
				next.Authority.GenerationFloor = first.GenerationID
				c.manifest.Records[nativeCatalogKey("publication", d.Authority.GraphID)] = catalogRecord{}
				m := cloneManifest(c.manifest)
				delete(m.Records, nativeCatalogKey("publication", d.Authority.GraphID))
				if err := nativeCatalogPut(&m, nativeCatalogKey("publication", d.Authority.GraphID), nativeIdlePublication(next)); err != nil {
					t.Fatal(err)
				}
				c.manifest = m
			}
			if field == "fence" {
				c.manifest.CleanupFences[c.manifest.SealedGenerations[first.GenerationID].Version.key()] = "fenced"
			}
			if field == "foreign" {
				g, _, err := nativeCatalogRead[storage.ViewGeneration](c.manifest, nativeGenerationKey(first.GenerationID))
				if err != nil {
					t.Fatal(err)
				}
				g.CheckoutID = "foreign"
				if err := nativeCatalogPut(&c.manifest, nativeGenerationKey(first.GenerationID), g); err != nil {
					t.Fatal(err)
				}
			}
			if field == "floor" || field == "fence" || field == "foreign" {
				next.Identity = d.Identity
				if err := nativeCatalogPut(&c.manifest, nativeCatalogKey("publication", d.Authority.GraphID), nativeIdlePublication(next)); err != nil {
					t.Fatal(err)
				}
			}
			got := nativeDedicatedClaim(t, c, next, "new", 0)
			if got.GenerationID == first.GenerationID || got.Status != "allocated" {
				t.Fatal(got)
			}
		})
	}
}
func TestDedicatedNativeFailureReplayAndFreshToken(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	claim := nativeDedicatedClaim(t, c, d, "a", 0)
	req := storage.FailDedicatedBaseBuildRequest{Claim: claim, Error: strings.Repeat("x", 2048)}
	if err := c.FailDedicatedBaseBuild(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	before, files := c.pointer, fileNames(t, c.root)
	if err := c.FailDedicatedBaseBuild(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	p, _, err := c.DedicatedBasePublication(context.Background(), d.Authority.GraphID)
	if err != nil || p.AttemptState != "failed" || len(p.Error) != 1024 {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := c.ClaimDedicatedBaseBuild(context.Background(), storage.ClaimDedicatedBaseBuildRequest{Desire: d, AttemptToken: claim.AttemptToken}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	next := nativeDedicatedClaim(t, c, d, "fresh", 0)
	if next.GenerationID == claim.GenerationID {
		t.Fatal(next)
	}
	nativePublishClaim(t, c, next)
	nativeAdoptClaim(t, c, next)
	if err := c.FailDedicatedBaseBuild(context.Background(), storage.FailDedicatedBaseBuildRequest{Claim: next}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
}
func TestDedicatedNativeClaimRefusalsDoNotChangeCatalog(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	claim := nativeDedicatedClaim(t, c, d, "a", 0)
	base := storage.ClaimDedicatedBaseBuildRequest{Desire: d, AttemptToken: claim.AttemptToken, ExistingGenerationID: claim.GenerationID}
	cases := []struct {
		name   string
		change func(*storage.ClaimDedicatedBaseBuildRequest)
		want   error
	}{
		{"token", func(r *storage.ClaimDedicatedBaseBuildRequest) { r.AttemptToken = "wrong" }, storage.ErrCatalogStaleGuard},
		{"existing", func(r *storage.ClaimDedicatedBaseBuildRequest) { r.ExistingGenerationID++ }, storage.ErrCatalogStaleGuard},
		{"active", func(r *storage.ClaimDedicatedBaseBuildRequest) { r.ExpectedActiveGenerationID++ }, storage.ErrCatalogStaleGuard},
		{"desire", func(r *storage.ClaimDedicatedBaseBuildRequest) { r.Desire.Epoch++ }, storage.ErrCatalogStaleGuard},
		{"incarnation", func(r *storage.ClaimDedicatedBaseBuildRequest) { r.Desire.Authority.Owner.Incarnation = "other" }, storage.ErrCatalogStaleGuard},
		{"namespace", func(r *storage.ClaimDedicatedBaseBuildRequest) { r.Desire.Authority.RepoPrefix = "other" }, storage.ErrCatalogStaleGuard},
		{"negative", func(r *storage.ClaimDedicatedBaseBuildRequest) { r.ExistingGenerationID = -1 }, storage.ErrCatalogInvalidValue},
		{"empty", func(r *storage.ClaimDedicatedBaseBuildRequest) { r.AttemptToken = "" }, storage.ErrCatalogInvalidValue},
		{"utf8", func(r *storage.ClaimDedicatedBaseBuildRequest) { r.LayerID = "\xff" }, storage.ErrCatalogInvalidValue},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before, files := c.pointer, fileNames(t, c.root)
			r := base
			tc.change(&r)
			if _, err := c.ClaimDedicatedBaseBuild(context.Background(), r); !errors.Is(err, tc.want) {
				t.Fatal(err)
			}
			nativeUnchanged(t, c, before, files)
		})
	}
	if _, err := c.AdoptDedicatedBaseGeneration(context.Background(), storage.AdoptDedicatedBaseGenerationRequest{Claim: claim}); !errors.Is(err, storage.ErrDedicatedBaseCandidate) {
		t.Fatal(err)
	}
	if err := c.FailDedicatedBaseBuild(context.Background(), storage.FailDedicatedBaseBuildRequest{Claim: storage.DedicatedBaseBuildClaim{Desire: d}}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before, files := c.pointer, fileNames(t, c.root)
	if _, err := c.ClaimDedicatedBaseBuild(ctx, base); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := c.AdoptDedicatedBaseGeneration(ctx, storage.AdoptDedicatedBaseGenerationRequest{Claim: claim}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := c.FailDedicatedBaseBuild(ctx, storage.FailDedicatedBaseBuildRequest{Claim: claim}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
}
func TestDedicatedNativePriorWriterIsNotTransferred(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	claim := nativeDedicatedClaim(t, c, d, "a", 0)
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
	before, files := reopened.pointer, fileNames(t, root)
	got, err := reopened.ClaimDedicatedBaseBuild(context.Background(), storage.ClaimDedicatedBaseBuildRequest{Desire: d, AttemptToken: "follower"})
	var lifecycle *lifecycleError
	if err == nil || !errors.As(err, &lifecycle) || lifecycle.Kind != staleOwner || !strings.Contains(err.Error(), "explicit recovery/adoption") || got.GenerationID != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	nativeUnchanged(t, reopened, before, files)
	if reopened.primary.AtGenerationStore(claim.GenerationID) != nil {
		t.Fatal("abandoned writer transferred")
	}
}
func TestDedicatedNativeAdoptionObserversReadCommittedState(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	claim := nativeDedicatedClaim(t, c, d, "a", 0)
	nativePublishClaim(t, c, claim)
	var events []storage.DedicatedBaseAdoptionEvent
	release := c.ObserveDedicatedBaseAdoptions(func(e storage.DedicatedBaseAdoptionEvent) {
		g, found, err := c.GetDedicatedGraph(context.Background(), e.GraphID)
		if err != nil || !found || g.ActiveGenerationID != e.Adoption.GenerationID {
			t.Errorf("uncommitted event %+v %v", g, err)
		}
		events = append(events, e)
	})
	other := newCatalog(t)
	defer other.ObserveDedicatedBaseAdoptions(func(storage.DedicatedBaseAdoptionEvent) { t.Error("foreign event") })()
	nativeAdoptClaim(t, c, claim)
	nativeAdoptClaim(t, c, claim)
	if len(events) != 2 || !events[0].Advanced() || !events[1].Adoption.AlreadyAdopted || events[0].Owner != d.Authority.Owner || events[0].RepoPrefix != "R" {
		t.Fatal(events)
	}
	release()
	release()
	nativeAdoptClaim(t, c, claim)
	if len(events) != 2 {
		t.Fatal(events)
	}
}
func TestDedicatedNativeAdoptionKeepsNewerCheckoutObservation(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	// The predecessor observation is later than this captured build clock.
	checkout, _, err := c.GetCheckout(context.Background(), d.Authority.Owner.CheckoutID)
	if err != nil {
		t.Fatal(err)
	}
	checkout.LastSeen = 50
	if err := c.changeRecords(context.Background(), "test newer observation", func(m *catalogManifest) error {
		return nativeCatalogPut(m, nativeCatalogKey("checkout", checkout.CheckoutID), checkout)
	}); err != nil {
		t.Fatal(err)
	}
	claim := nativeDedicatedClaim(t, c, d, "a", 0)
	nativePublishClaim(t, c, claim)
	if nativeAdoptClaim(t, c, claim).HeadAdvanced {
		t.Fatal("rewound checkout head")
	}
	got, _, err := c.GetCheckout(context.Background(), checkout.CheckoutID)
	if err != nil || got != checkout {
		t.Fatalf("%+v %v", got, err)
	}
}
func TestNativeGenerationObservationMatchesCapturedPayload(t *testing.T) {
	c := newCatalog(t)
	req := fullPayloadRequest()
	req.LayerID = "observed"
	id, _, err := c.primary.BeginPayloadGenerationStore(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	got, found, err := c.primary.ViewGenerationRecord(context.Background(), id)
	if err != nil || !found || got != generationFromRequest(id, req) {
		t.Fatalf("%+v %v", got, err)
	}
	if err := c.primary.PublishPayloadGeneration(context.Background(), id, 44); err != nil {
		t.Fatal(err)
	}
	expected := generationFromRequest(id, req)
	expected.State, expected.PublishedAt = storage.ViewGenerationReady, 44
	got, found, err = c.primary.ViewGenerationRecord(context.Background(), id)
	if err != nil || !found || got != expected {
		t.Fatalf("%+v %v", got, err)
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
	got, found, err = reopened.GetViewGeneration(context.Background(), id)
	if err != nil || !found || got != expected {
		t.Fatalf("%+v %v", got, err)
	}
	if _, found, err := reopened.GetViewGeneration(context.Background(), 999); err != nil || found {
		t.Fatalf("unknown=%v %v", found, err)
	}
}
func TestDedicatedNativeAdoptionFaultsRecoverWholeTransition(t *testing.T) {
	for _, point := range []string{"manifest_write", "manifest_sync", "manifest_rename", "catalog_dir_sync", "pointer_write", "pointer_sync", "pointer_replace", "pointer_parent_sync"} {
		t.Run(point, func(t *testing.T) {
			c := newCatalog(t)
			d := nativeDesire(t, c)
			claim := nativeDedicatedClaim(t, c, d, "a", 0)
			nativePublishClaim(t, c, claim)
			before := cloneManifest(c.manifest)
			root := c.root
			c.opts.faultHook = func(name string) error {
				if name == point {
					return errors.New("stop")
				}
				return nil
			}
			if _, err := c.AdoptDedicatedBaseGeneration(context.Background(), storage.AdoptDedicatedBaseGenerationRequest{Claim: claim}); err == nil {
				t.Fatal("fault ignored")
			}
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
			p, _, err := reopened.DedicatedBasePublication(context.Background(), d.Authority.GraphID)
			if err != nil {
				t.Fatal(err)
			}
			g, _, err := reopened.GetDedicatedGraph(context.Background(), d.Authority.GraphID)
			if err != nil {
				t.Fatal(err)
			}
			owner, _, err := reopened.GetCheckout(context.Background(), d.Authority.Owner.CheckoutID)
			if err != nil {
				t.Fatal(err)
			}
			if point == "pointer_replace" || point == "pointer_parent_sync" {
				if p.AttemptState != "adopted" || g.ActiveGenerationID != claim.GenerationID || owner.HeadTree != "tree-a" {
					t.Fatalf("mixed: %+v %+v %+v", p, g, owner)
				}
			} else if !reflect.DeepEqual(reopened.manifest.Records, before.Records) {
				t.Fatal("precommit records changed")
			}
		})
	}
}
func TestDedicatedNativeStoredClaimAndGenerationRefusals(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	claim := nativeDedicatedClaim(t, c, d, "a", 0)
	for _, change := range []func(*catalogManifest){
		func(m *catalogManifest) { delete(m.Records, nativeGenerationKey(claim.GenerationID)) },
		func(m *catalogManifest) {
			p, _, err := nativeCatalogRead[storage.DedicatedBasePublication](*m, nativeCatalogKey("publication", d.Authority.GraphID))
			if err != nil {
				t.Fatal(err)
			}
			p.Claim.Status = "ready"
			if err := nativeCatalogPut(m, nativeCatalogKey("publication", d.Authority.GraphID), p); err != nil {
				t.Fatal(err)
			}
		},
		func(m *catalogManifest) {
			g, _, err := nativeCatalogRead[storage.ViewGeneration](*m, nativeGenerationKey(claim.GenerationID))
			if err != nil {
				t.Fatal(err)
			}
			g.TreeOID = "wrong"
			if err := nativeCatalogPut(m, nativeGenerationKey(g.GenerationID), g); err != nil {
				t.Fatal(err)
			}
		},
	} {
		m := cloneManifest(c.manifest)
		change(&m)
		if err := validateManifest(m); err == nil {
			t.Fatal("accepted broken association")
		}
	}
	nativePublishClaim(t, c, claim)
	// A fresh owner cannot adopt bytes whose first-map seal is missing.
	root := c.root
	reference := c.manifest.SealedGenerations[claim.GenerationID]
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "objects", reference.Seal, "seal.json")); err != nil {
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
	before, files := reopened.pointer, fileNames(t, root)
	if _, err := reopened.AdoptDedicatedBaseGeneration(context.Background(), storage.AdoptDedicatedBaseGenerationRequest{Claim: claim}); err == nil {
		t.Fatal("adopted missing seal")
	}
	nativeUnchanged(t, reopened, before, files)
}

func TestDedicatedNativeEndedPhysicalClaimCanRetryAfterRestart(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprint(restart), func(t *testing.T) {
			c := newCatalog(t)
			d := nativeDesire(t, c)
			claim := nativeDedicatedClaim(t, c, d, "a", 0)
			entry := c.generations[claim.GenerationID]
			if err := c.recordBuildFailure(entry.attempt); err != nil {
				t.Fatal(err)
			}
			entry.attempt.state.Store(failed)
			root := c.root
			if restart {
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
				var err error
				c, err = openCatalog(root, catalogOptions{})
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := c.Close(); err != nil {
						t.Error(err)
					}
				}()
			}
			before := c.generationHighWater
			retry := nativeDedicatedClaim(t, c, d, "retry", 0)
			if retry.Status != "allocated" || retry.GenerationID <= before {
				t.Fatal(retry)
			}
			old, _, err := c.GetViewGeneration(context.Background(), claim.GenerationID)
			if err != nil || old.State != storage.ViewGenerationFailed {
				t.Fatalf("%+v %v", old, err)
			}
		})
	}
}
func TestDedicatedNativeFullRootAndPhysicalIdentityRefusals(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	if _, err := c.ClaimDedicatedBaseBuild(context.Background(), storage.ClaimDedicatedBaseBuildRequest{Desire: d, AttemptToken: "delta", BaseGenerationID: 1}); !errors.Is(err, errNotBuilt) || !strings.Contains(err.Error(), "delta") {
		t.Fatal(err)
	}
	claim := nativeDedicatedClaim(t, c, d, "a", 0)
	before, files := c.pointer, fileNames(t, c.root)
	// Altering a catalog identity cannot make a different native attempt its writer.
	entry := c.generations[claim.GenerationID]
	original := entry.record.Request.Inputs.PayloadRequest
	changed := *original
	changed.LayerID = "different"
	entry.record.Request.Inputs.PayloadRequest = &changed
	if _, err := c.ClaimDedicatedBaseBuild(context.Background(), storage.ClaimDedicatedBaseBuildRequest{Desire: d, AttemptToken: "follower"}); !errors.Is(err, storage.ErrDedicatedBaseCandidate) {
		t.Fatal(err)
	}
	entry.record.Request.Inputs.PayloadRequest = original
	nativeUnchanged(t, c, before, files)
	nativePublishClaim(t, c, claim)
	wrong := claim
	wrong.LayerID = "different"
	if _, err := c.AdoptDedicatedBaseGeneration(context.Background(), storage.AdoptDedicatedBaseGenerationRequest{Claim: wrong}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, c.pointer, fileNames(t, c.root))
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ClaimDedicatedBaseBuild(context.Background(), storage.ClaimDedicatedBaseBuildRequest{Desire: d, AttemptToken: "closed"}); err == nil {
		t.Fatal("closed claim")
	}
	if _, err := c.AdoptDedicatedBaseGeneration(context.Background(), storage.AdoptDedicatedBaseGenerationRequest{Claim: claim}); err == nil {
		t.Fatal("closed adoption")
	}
	if err := c.FailDedicatedBaseBuild(context.Background(), storage.FailDedicatedBaseBuildRequest{Claim: claim}); err == nil {
		t.Fatal("closed failure")
	}
}
func TestDedicatedNativeClaimInterruptedBeforePointerReusesAttempt(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	c.opts.faultHook = func(name string) error {
		if name == "manifest_write" {
			return errors.New("stop")
		}
		return nil
	}
	req := storage.ClaimDedicatedBaseBuildRequest{Desire: d, AttemptToken: "a", CreatedAt: 20}
	if _, err := c.ClaimDedicatedBaseBuild(context.Background(), req); err == nil {
		t.Fatal("fault ignored")
	}
	c.opts.faultHook = nil
	req.CreatedAt = 21
	got, err := c.ClaimDedicatedBaseBuild(context.Background(), req)
	if err != nil || got.GenerationID != 1 || c.generationHighWater != 1 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestDedicatedNativeAdoptionStalePointerChangesNothing(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	claim := nativeDedicatedClaim(t, c, d, "a", 0)
	nativePublishClaim(t, c, claim)
	g, _, err := nativeCatalogRead[storage.DedicatedGraph](c.manifest, nativeCatalogKey("graph", d.Authority.GraphID))
	if err != nil {
		t.Fatal(err)
	}
	g.ActiveGenerationID = 999
	if err := nativeCatalogPut(&c.manifest, nativeCatalogKey("graph", g.GraphID), g); err != nil {
		t.Fatal(err)
	}
	before, files := c.pointer, fileNames(t, c.root)
	records := cloneManifest(c.manifest).Records
	if _, err := c.AdoptDedicatedBaseGeneration(context.Background(), storage.AdoptDedicatedBaseGenerationRequest{Claim: claim}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	if !reflect.DeepEqual(records, c.manifest.Records) {
		t.Fatal("stale adoption changed records")
	}
}
func TestDedicatedNativeFailureTruncationKeepsValidUTF8(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	claim := nativeDedicatedClaim(t, c, d, "a", 0)
	if err := c.FailDedicatedBaseBuild(context.Background(), storage.FailDedicatedBaseBuildRequest{Claim: claim, Error: strings.Repeat("字", 400)}); err != nil {
		t.Fatal(err)
	}
	p, _, err := c.DedicatedBasePublication(context.Background(), d.Authority.GraphID)
	if err != nil || len(p.Error) != 1023 {
		t.Fatalf("error length=%d err=%v", len(p.Error), err)
	}
}
