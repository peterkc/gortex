package store_pebble

import (
	"context"
	"math"

	"github.com/zzet/gortex/internal/storage"
)

func validateNativeDedicatedPublication(m catalogManifest, p storage.DedicatedBasePublication) error {
	a := p.Desire.Authority
	if err := nativeCatalogIDs(a.GraphID, a.Owner.CheckoutID, a.Owner.Incarnation, a.RepoPrefix, a.FamilyID, a.Token); err != nil {
		return err
	}
	if a.Epoch < 1 || a.GenerationFloor < 0 || a.GenerationFloor > m.GenerationHighWater || p.Desire.Epoch < 0 {
		return nativeCatalogInvalid("invalid dedicated publication epochs or generation floor")
	}
	g, found, err := nativeCatalogRead[storage.DedicatedGraph](m, nativeCatalogKey("graph", a.GraphID))
	if err != nil {
		return err
	}
	if !found || g.OwnerCheckoutID != a.Owner.CheckoutID || g.RepoPrefix != a.RepoPrefix || g.FamilyID != a.FamilyID {
		return nativeCatalogInvalid("dedicated publication graph identity mismatch")
	}
	if p.Desire.Epoch > 0 {
		if err := validateNativeDedicatedIdentity(p.Desire.Identity); err != nil {
			return err
		}
	} else if p.Desire.Identity != (storage.DedicatedBaseIdentity{}) {
		return nativeCatalogInvalid("identity without dedicated desire")
	}
	if p.AttemptState == "idle" {
		if p.Error != "" || p.Claim != (storage.DedicatedBaseBuildClaim{Desire: p.Desire, Status: "idle"}) {
			return nativeCatalogInvalid("invalid idle dedicated publication")
		}
		return nil
	}
	claim := p.Claim
	if claim.Desire != p.Desire || p.Desire.Epoch <= 0 || claim.GenerationID <= a.GenerationFloor || claim.BaseGenerationID != 0 || claim.ExpectedActiveGenerationID < 0 {
		return nativeCatalogInvalid("invalid dedicated claim identity")
	}
	if err := nativeCatalogIDs(claim.AttemptToken); err != nil {
		return err
	}
	if err := nativeCatalogText(claim.LayerID, claim.LowerViewFingerprint, p.Error); err != nil {
		return err
	}
	if len(p.Error) > 1024 {
		return nativeCatalogInvalid("dedicated error exceeds bound")
	}
	expected := nativePublicationClaim(p)
	if claim.Status != expected.Status || claim.AlreadyAdopted != expected.AlreadyAdopted {
		return nativeCatalogInvalid("dedicated claim status mismatch")
	}
	switch p.AttemptState {
	case "building", "ready", "adopted", "failed":
	default:
		return nativeCatalogInvalid("invalid dedicated attempt state")
	}
	if p.AttemptState != "failed" && p.Error != "" {
		return nativeCatalogInvalid("error on live dedicated claim")
	}
	generation, found, err := nativeCatalogRead[storage.ViewGeneration](m, nativeGenerationKey(claim.GenerationID))
	if err != nil {
		return err
	}
	if !found || generation.OwnerKind != "dedicated_graph" || generation.GenerationKind != "dedicated" || generation.GraphID != a.GraphID || generation.CheckoutID != a.Owner.CheckoutID || generation.TreeOID != p.Desire.Identity.TreeOID || generation.ConfigHash != p.Desire.Identity.ConfigHash || generation.ExtractorVersions != p.Desire.Identity.ExtractorVersions || generation.ResolverVersion != p.Desire.Identity.ResolverVersion || generation.DependencyRevision != p.Desire.Identity.DependencyRevision || generation.BaseGenerationID != claim.BaseGenerationID || generation.LayerID != claim.LayerID || generation.LowerViewFingerprint != claim.LowerViewFingerprint {
		return nativeCatalogInvalid("dedicated claim generation mismatch")
	}
	if (p.AttemptState == "ready" || p.AttemptState == "adopted") && generation.State != storage.ViewGenerationReady && generation.State != storage.ViewGenerationSuperseded {
		return nativeCatalogInvalid("dedicated claim has no ready generation")
	}
	return nil
}
func validateNativeDedicatedIdentity(i storage.DedicatedBaseIdentity) error {
	if err := nativeCatalogIDs(i.TreeOID, i.ConfigHash, i.ExtractorVersions, i.ResolverVersion); err != nil {
		return err
	}
	return nativeCatalogText(i.DependencyRevision)
}

// A steady dedicated owner is checked again at every authority/desire effect.
// Neither a payload request label nor a full-base flag grants this authority.
func nativeDedicatedOwner(m catalogManifest, graphID string, owner storage.DedicatedBaseOwner) (storage.DedicatedGraph, error) {
	g, found, err := nativeCatalogRead[storage.DedicatedGraph](m, nativeCatalogKey("graph", graphID))
	if err != nil {
		return storage.DedicatedGraph{}, err
	}
	if !found {
		return storage.DedicatedGraph{}, nativeCatalogStale("dedicated owner missing")
	}
	checkout, found, err := nativeCatalogRead[storage.Checkout](m, nativeCatalogKey("checkout", g.OwnerCheckoutID))
	if err != nil {
		return storage.DedicatedGraph{}, err
	}
	if !found || checkout.FamilyID != g.FamilyID || g.OwnerCheckoutID != owner.CheckoutID || checkout.Incarnation != owner.Incarnation || g.State != storage.DedicatedGraphReady || checkout.State != storage.CheckoutStateReady || checkout.DesiredMode != storage.CheckoutModeDedicated || checkout.EffectiveMode != storage.CheckoutModeDedicated || checkout.ActiveIntentTransitionID != "" {
		return storage.DedicatedGraph{}, nativeCatalogStale("owner unavailable or not steady dedicated")
	}
	return g, nil
}
func nativeIdlePublication(d storage.DedicatedBaseDesire) storage.DedicatedBasePublication {
	return storage.DedicatedBasePublication{Desire: d, Claim: storage.DedicatedBaseBuildClaim{Desire: d, Status: "idle"}, AttemptState: "idle"}
}
func (c *catalog) DedicatedBasePublication(ctx context.Context, graphID string) (storage.DedicatedBasePublication, bool, error) {
	return nativeCatalogGet[storage.DedicatedBasePublication](ctx, c, nativeCatalogKey("publication", graphID))
}
func (s *store) DedicatedBasePublication(ctx context.Context, graphID string) (storage.DedicatedBasePublication, bool, error) {
	if s.IsNilGenerationHandle() || s.catalog == nil {
		return storage.DedicatedBasePublication{}, false, nativeCatalogInvalid("native catalog required")
	}
	return s.catalog.DedicatedBasePublication(ctx, graphID)
}
func (c *catalog) AcquireDedicatedBaseAuthority(ctx context.Context, req storage.AcquireDedicatedBaseAuthorityRequest) (storage.DedicatedBaseAuthority, error) {
	if err := nativeCatalogIDs(req.GraphID, req.Owner.CheckoutID, req.Owner.Incarnation, req.Token); err != nil {
		return storage.DedicatedBaseAuthority{}, err
	}
	if err := nativeCatalogText(req.ExpectedToken); err != nil {
		return storage.DedicatedBaseAuthority{}, err
	}
	if req.ExpectedEpoch < 0 {
		return storage.DedicatedBaseAuthority{}, nativeCatalogInvalid("negative expected authority epoch")
	}
	var out storage.DedicatedBaseAuthority
	err := c.changeRecords(ctx, "acquire dedicated authority", func(m *catalogManifest) error {
		g, err := nativeDedicatedOwner(*m, req.GraphID, req.Owner)
		if err != nil {
			return err
		}
		key := nativeCatalogKey("publication", req.GraphID)
		p, found, err := nativeCatalogRead[storage.DedicatedBasePublication](*m, key)
		if err != nil {
			return err
		}
		if !found {
			if req.ExpectedEpoch != 0 || req.ExpectedToken != "" {
				return nativeCatalogStale("authority absent")
			}
			out = storage.DedicatedBaseAuthority{GraphID: g.GraphID, Owner: req.Owner, RepoPrefix: g.RepoPrefix, FamilyID: g.FamilyID, GenerationFloor: c.generationHighWater, Epoch: 1, Token: req.Token}
			return nativeCatalogPut(m, key, nativeIdlePublication(storage.DedicatedBaseDesire{Authority: out}))
		}
		a := p.Desire.Authority
		if a.Owner != req.Owner || a.RepoPrefix != g.RepoPrefix || a.FamilyID != g.FamilyID {
			return nativeCatalogStale("authority owner, namespace or family changed")
		}
		if a.Token == req.Token {
			out = a
			return nil
		}
		if a.Epoch != req.ExpectedEpoch || a.Token != req.ExpectedToken || a.Epoch == math.MaxInt64 {
			return nativeCatalogStale("authority changed or exhausted")
		}
		out = a
		out.Epoch++
		out.Token = req.Token
		p.Desire.Authority = out
		return nativeCatalogPut(m, key, nativeIdlePublication(p.Desire))
	})
	if err != nil {
		return storage.DedicatedBaseAuthority{}, err
	}
	return out, nil
}

// The caller supplies ordering for source observations; this is the guarded
// record effect, not a filesystem observer.
func (c *catalog) RecordDedicatedBaseDesire(ctx context.Context, req storage.RecordDedicatedBaseDesireRequest) (storage.DedicatedBaseDesire, error) {
	if err := validateNativeDedicatedIdentity(req.Identity); err != nil {
		return storage.DedicatedBaseDesire{}, err
	}
	var out storage.DedicatedBaseDesire
	err := c.changeRecords(ctx, "record dedicated desire", func(m *catalogManifest) error {
		g, err := nativeDedicatedOwner(*m, req.Authority.GraphID, req.Authority.Owner)
		if err != nil {
			return err
		}
		if g.RepoPrefix != req.Authority.RepoPrefix || g.FamilyID != req.Authority.FamilyID {
			return nativeCatalogStale("graph namespace or family changed")
		}
		key := nativeCatalogKey("publication", g.GraphID)
		p, found, err := nativeCatalogRead[storage.DedicatedBasePublication](*m, key)
		if err != nil {
			return err
		}
		if !found || p.Desire.Authority != req.Authority || p.Desire.Epoch != req.ExpectedDesiredEpoch {
			return nativeCatalogStale("desire fence changed")
		}
		out = p.Desire
		if out.Epoch > 0 && out.Identity == req.Identity {
			return nil
		}
		if out.Epoch == math.MaxInt64 {
			return nativeCatalogStale("desire epoch exhausted")
		}
		out.Epoch++
		out.Identity = req.Identity
		return nativeCatalogPut(m, key, nativeIdlePublication(out))
	})
	if err != nil {
		return storage.DedicatedBaseDesire{}, err
	}
	return out, nil
}

func (s *store) GetDedicatedGraph(ctx context.Context, graphID string) (storage.DedicatedGraph, bool, error) {
	if s.IsNilGenerationHandle() || s.catalog == nil {
		return storage.DedicatedGraph{}, false, nativeCatalogInvalid("native catalog required")
	}
	return s.catalog.GetDedicatedGraph(ctx, graphID)
}
func (s *store) GetCheckout(ctx context.Context, checkoutID string) (storage.Checkout, bool, error) {
	if s.IsNilGenerationHandle() || s.catalog == nil {
		return storage.Checkout{}, false, nativeCatalogInvalid("native catalog required")
	}
	return s.catalog.GetCheckout(ctx, checkoutID)
}
