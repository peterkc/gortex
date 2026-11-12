package store_pebble

import (
	"context"
	"fmt"
	"strconv"

	"github.com/zzet/gortex/internal/storage"
)

func nativeGenerationKey(id int64) string {
	return nativeCatalogKey("generation", strconv.FormatInt(id, 10))
}

func generationFromRequest(id int64, r storage.PayloadGenerationRequest) storage.ViewGeneration {
	return storage.ViewGeneration{GenerationID: id, OwnerKind: r.OwnerKind, GraphID: r.GraphID, CheckoutID: r.CheckoutID,
		GenerationKind: r.GenerationKind, LayerID: r.LayerID, BaseGenerationID: r.BaseGenerationID, LowerViewFingerprint: r.LowerViewFingerprint,
		TreeOID: r.TreeOID, ProvenanceCommitOID: r.ProvenanceCommitOID, ConfigHash: r.ConfigHash, ExtractorVersions: r.ExtractorVersions,
		ResolverVersion: r.ResolverVersion, DependencyRevision: r.DependencyRevision, CreatedAt: r.CreatedAt, State: storage.ViewGenerationBuilding}
}

func validateNativeGeneration(m catalogManifest, g storage.ViewGeneration) error {
	if g.GenerationID <= 0 || g.GenerationID > m.GenerationHighWater || g.BaseGenerationID != 0 {
		return nativeCatalogInvalid("invalid full-base generation identity")
	}
	if err := nativeCatalogIDs(g.OwnerKind, g.GenerationKind); err != nil {
		return err
	}
	if err := nativeCatalogText(g.GraphID, g.CheckoutID, g.LayerID, g.LowerViewFingerprint, g.TreeOID, g.ProvenanceCommitOID, g.ConfigHash, g.ExtractorVersions, g.ResolverVersion, g.DependencyRevision, g.Completeness, g.Error); err != nil {
		return err
	}
	switch g.State {
	case storage.ViewGenerationBuilding, storage.ViewGenerationFailed:
	case storage.ViewGenerationReady, storage.ViewGenerationSuperseded:
		if _, found := m.SealedGenerations[g.GenerationID]; !found {
			return nativeCatalogInvalid("ready generation has no durable payload")
		}
	default:
		return nativeCatalogInvalid("invalid native generation state")
	}
	return nil
}

// The native record stores mutable lifecycle labels, not graph bodies. Physical
// publication installs the ready label in the same manifest as its sealed locator.
func recordNativeGenerationPublication(m *catalogManifest, b *buildAttempt, publishedAt int64) error {
	r := b.record.Request.Inputs.PayloadRequest
	if r == nil {
		return nil
	}
	g, found, err := nativeCatalogRead[storage.ViewGeneration](*m, nativeGenerationKey(b.record.Generation))
	if err != nil {
		return err
	}
	if !found {
		g = generationFromRequest(b.record.Generation, *r)
	}
	if g.State != storage.ViewGenerationBuilding {
		return nativeCatalogStale("generation no longer building")
	}
	g.State, g.PublishedAt = storage.ViewGenerationReady, publishedAt
	return nativeCatalogPut(m, nativeGenerationKey(g.GenerationID), g)
}

func (c *catalog) GetViewGeneration(ctx context.Context, id int64) (storage.ViewGeneration, bool, error) {
	if err := contextError(ctx, "view generation", versionRef{}); err != nil {
		return storage.ViewGeneration{}, false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check("view generation"); err != nil {
		return storage.ViewGeneration{}, false, err
	}
	g, found, err := nativeCatalogRead[storage.ViewGeneration](c.manifest, nativeGenerationKey(id))
	if err != nil {
		return storage.ViewGeneration{}, false, err
	}
	entry := c.generations[id]
	if found {
		if g.State == storage.ViewGenerationBuilding && entry != nil && entry.attempt != nil && entry.attempt.state.Load() == failed {
			g.State = storage.ViewGenerationFailed
		}
		return g, true, nil
	}
	if entry == nil || entry.record.Request.Inputs.PayloadRequest == nil {
		return storage.ViewGeneration{}, false, nil
	}
	g = generationFromRequest(id, *entry.record.Request.Inputs.PayloadRequest)
	if _, ready := c.manifest.SealedGenerations[id]; ready {
		g.State = storage.ViewGenerationReady
		g.PublishedAt = c.manifest.Operations[entry.record.Request.Operation].PublishedAt
		return g, true, nil
	}
	if entry.attempt != nil && entry.attempt.state.Load() == failed {
		g.State = storage.ViewGenerationFailed
	}
	return g, true, nil
}
func (s *store) ViewGenerationRecord(ctx context.Context, id int64) (storage.ViewGeneration, bool, error) {
	if s.IsNilGenerationHandle() || s.catalog == nil {
		return storage.ViewGeneration{}, false, nativeCatalogInvalid("native catalog required")
	}
	return s.catalog.GetViewGeneration(ctx, id)
}

func dedicatedCandidate(reason string) error {
	return fmt.Errorf("%w: %s", storage.ErrDedicatedBaseCandidate, reason)
}

// All supported candidates are full roots. Delta ancestry keeps its typed
// refusal at claim admission until the delta action implements composition.
func nativeDedicatedCandidate(m catalogManifest, d storage.DedicatedBaseDesire, id int64, allowBuilding bool) (storage.ViewGeneration, error) {
	g, found, err := nativeCatalogRead[storage.ViewGeneration](m, nativeGenerationKey(id))
	if err != nil {
		return storage.ViewGeneration{}, err
	}
	if !found || id <= d.Authority.GenerationFloor || g.OwnerKind != "dedicated_graph" || g.GenerationKind != "dedicated" ||
		g.GraphID != d.Authority.GraphID || g.CheckoutID != d.Authority.Owner.CheckoutID || g.BaseGenerationID != 0 ||
		g.TreeOID == "" || g.TreeOID != d.Identity.TreeOID || g.ConfigHash != d.Identity.ConfigHash ||
		g.ExtractorVersions != d.Identity.ExtractorVersions || g.ResolverVersion != d.Identity.ResolverVersion || g.DependencyRevision != d.Identity.DependencyRevision {
		return storage.ViewGeneration{}, dedicatedCandidate("generation ownership or input identity mismatch")
	}
	eligible := g.State == storage.ViewGenerationReady || g.State == storage.ViewGenerationSuperseded || allowBuilding && g.State == storage.ViewGenerationBuilding
	if !eligible {
		return storage.ViewGeneration{}, dedicatedCandidate("generation is not eligible")
	}
	if ref, ready := m.SealedGenerations[id]; ready {
		if m.CleanupFences[ref.Version.key()] != "" {
			return storage.ViewGeneration{}, dedicatedCandidate("generation is fenced")
		}
	} else if !allowBuilding || g.State != storage.ViewGenerationBuilding {
		return storage.ViewGeneration{}, dedicatedCandidate("generation has no durable publication")
	}
	return g, nil
}

func (c *catalog) validateDedicatedPhysical(m catalogManifest, g storage.ViewGeneration) error {
	entry := c.generations[g.GenerationID]
	if entry == nil {
		return dedicatedCandidate("native generation missing")
	}
	if entry.record.Generation > 0 {
		r := entry.record.Request.Inputs.PayloadRequest
		if r == nil {
			return dedicatedCandidate("native generation has no payload identity")
		}
		expected := generationFromRequest(g.GenerationID, *r)
		expected.State, expected.PublishedAt = g.State, g.PublishedAt
		if expected != g {
			return dedicatedCandidate("native request disagrees with catalog generation")
		}
	}
	if ref, ready := m.SealedGenerations[g.GenerationID]; ready && entry.reference.Generation > 0 && entry.reference != ref {
		return dedicatedCandidate("native sealed locator mismatch")
	}
	return nil
}
