package store_pebble

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/storage"
)

const maxViewGenerationListing = 512
const maxReusableViewGenerationCandidates = 16

func nativeGenerationState(state storage.ViewGenerationState) error {
	switch state {
	case storage.ViewGenerationBuilding, storage.ViewGenerationReady, storage.ViewGenerationSuperseded, storage.ViewGenerationFailed, storage.ViewGenerationRetiring:
		return nil
	default:
		return nativeCatalogInvalid("invalid generation state")
	}
}

// Caller holds c.mu. Private attempts may not yet have a manifest row; a
// persisted label always wins over that attempt's initial building label.
func (c *catalog) generationRows() ([]storage.ViewGeneration, error) {
	rows := map[int64]storage.ViewGeneration{}
	for id, entry := range c.generations {
		if r := entry.record.Request.Inputs.PayloadRequest; r != nil {
			g := generationFromRequest(id, *r)
			if _, ready := c.manifest.SealedGenerations[id]; ready {
				g.State = storage.ViewGenerationReady
			} else if entry.attempt != nil && entry.attempt.state.Load() == failed {
				g.State = storage.ViewGenerationFailed
			}
			rows[id] = g
		}
	}
	for key := range c.manifest.Records {
		if !strings.HasPrefix(key, nativeCatalogPrefix+"generation/") {
			continue
		}
		g, _, err := nativeCatalogRead[storage.ViewGeneration](c.manifest, key)
		if err != nil {
			return nil, err
		}
		if entry := c.generations[g.GenerationID]; g.State == storage.ViewGenerationBuilding && entry != nil && entry.attempt != nil && entry.attempt.state.Load() == failed {
			g.State = storage.ViewGenerationFailed
		}
		rows[g.GenerationID] = g
	}
	out := make([]storage.ViewGeneration, 0, len(rows))
	for _, g := range rows {
		out = append(out, g)
	}
	slices.SortFunc(out, func(a, b storage.ViewGeneration) int { return cmp.Compare(b.GenerationID, a.GenerationID) })
	return out, nil
}

func (c *catalog) ListViewGenerations(ctx context.Context, f storage.ViewGenerationFilter) ([]storage.ViewGeneration, error) {
	if f.Limit < 0 || f.BeforeGenerationID < 0 || f.GraphID != "" && f.MissingGraph {
		return nil, nativeCatalogInvalid("invalid generation filter")
	}
	for _, state := range f.States {
		if err := nativeGenerationState(state); err != nil {
			return nil, err
		}
	}
	if err := contextError(ctx, "list view generations", versionRef{}); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check("list view generations"); err != nil {
		return nil, err
	}
	rows, err := c.generationRows()
	if err != nil {
		return nil, err
	}
	limit := f.Limit
	if limit == 0 || limit > maxViewGenerationListing {
		limit = maxViewGenerationListing
	}
	var out []storage.ViewGeneration
	for _, g := range rows {
		if f.GraphID != "" && g.GraphID != f.GraphID || f.CheckoutID != "" && g.CheckoutID != f.CheckoutID || f.OwnerKind != "" && g.OwnerKind != f.OwnerKind || f.BeforeGenerationID > 0 && g.GenerationID >= f.BeforeGenerationID || len(f.States) > 0 && !slices.Contains(f.States, g.State) {
			continue
		}
		if f.MissingGraph {
			if g.GraphID == "" {
				continue
			}
			if _, found := c.manifest.Records[nativeCatalogKey("graph", g.GraphID)]; found {
				continue
			}
		}
		out = append(out, g)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

func (c *catalog) SetViewGenerationState(ctx context.Context, id int64, next storage.ViewGenerationState, expected ...storage.ViewGenerationState) error {
	if id <= 0 {
		return nativeCatalogInvalid("positive generation required")
	}
	if err := nativeGenerationState(next); err != nil {
		return err
	}
	for _, state := range expected {
		if err := nativeGenerationState(state); err != nil {
			return err
		}
	}
	// Retirement owns reference checks and the durable admission fence. A
	// lifecycle label alone cannot provide either protection.
	if next == storage.ViewGenerationRetiring {
		return notBuiltFeature("retire", "SetViewGenerationState")
	}
	return c.changeRecords(ctx, "set view generation state", func(m *catalogManifest) error {
		g, found, err := nativeCatalogRead[storage.ViewGeneration](*m, nativeGenerationKey(id))
		if err != nil {
			return err
		}
		entry := c.generations[id]
		if !found {
			if entry == nil || entry.record.Request.Inputs.PayloadRequest == nil {
				return nativeCatalogStale("generation missing")
			}
			g = generationFromRequest(id, *entry.record.Request.Inputs.PayloadRequest)
			if _, ready := m.SealedGenerations[id]; ready {
				g.State = storage.ViewGenerationReady
			}
		}
		if g.State == storage.ViewGenerationBuilding && entry != nil && entry.attempt != nil && entry.attempt.state.Load() == failed {
			g.State = storage.ViewGenerationFailed
		}
		if len(expected) > 0 && !slices.Contains(expected, g.State) {
			return nativeCatalogStale("generation state changed")
		}
		g.State = next
		m.GenerationHighWater = c.generationHighWater
		return nativeCatalogPut(m, nativeGenerationKey(id), g)
	})
}

func sameGenerationBuild(a, b storage.ViewGeneration) bool {
	return a.OwnerKind == b.OwnerKind && a.GraphID == b.GraphID && a.GenerationKind == b.GenerationKind && a.LayerID == b.LayerID && a.CheckoutID == b.CheckoutID && a.BaseGenerationID == b.BaseGenerationID && a.LowerViewFingerprint == b.LowerViewFingerprint && a.TreeOID == b.TreeOID && a.ProvenanceCommitOID == b.ProvenanceCommitOID && a.ConfigHash == b.ConfigHash && a.ExtractorVersions == b.ExtractorVersions && a.ResolverVersion == b.ResolverVersion && a.DependencyRevision == b.DependencyRevision
}

func (c *catalog) FindReusableViewGenerations(ctx context.Context, identity storage.ViewGeneration, limit int) ([]storage.ViewGeneration, error) {
	if identity.LayerID == "" || limit < 0 {
		return nil, nativeCatalogInvalid("named layer and nonnegative limit required")
	}
	if limit == 0 || limit > maxReusableViewGenerationCandidates {
		limit = maxReusableViewGenerationCandidates
	}
	if err := contextError(ctx, "find reusable generations", versionRef{}); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check("find reusable generations"); err != nil {
		return nil, err
	}
	rows, err := c.generationRows()
	if err != nil {
		return nil, err
	}
	var out []storage.ViewGeneration
	for _, g := range rows {
		if (g.State == storage.ViewGenerationReady || g.State == storage.ViewGenerationSuperseded) && sameGenerationBuild(g, identity) {
			out = append(out, g)
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

func (s *store) GenerationsWithStaleDerivation(ctx context.Context, pass string, version int) ([]storage.StaleDerivationGeneration, error) {
	if pass == "" || version < 1 {
		return nil, fmt.Errorf("%w: pass %q version %d", storage.ErrDerivationStampInvalid, pass, version)
	}
	if s.IsNilGenerationHandle() || s.catalog == nil {
		return nil, nativeCatalogInvalid("native catalog required")
	}
	if err := contextError(ctx, "stale derivations", versionRef{}); err != nil {
		return nil, err
	}
	c := s.catalog
	c.mu.Lock()
	if err := c.check("stale derivations"); err != nil {
		c.mu.Unlock()
		return nil, err
	}
	rows, err := c.generationRows()
	abandoned := make(map[int64]bool)
	for _, g := range rows {
		entry := c.generations[g.GenerationID]
		abandoned[g.GenerationID] = g.State == storage.ViewGenerationBuilding && (entry == nil || entry.attempt == nil && entry.reference.Generation == 0)
	}
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	var out []storage.StaleDerivationGeneration
	for i := len(rows) - 1; i >= 0; i-- {
		g := rows[i]
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// An abandoned private payload is not borrowed or adopted to inspect a
		// stamp. Consumers skip Building by state or use only its ID. Zero is a
		// conservative unknown stamp, not exact parity with private SQLite bytes.
		if abandoned[g.GenerationID] {
			out = append(out, storage.StaleDerivationGeneration{GenerationID: g.GenerationID, State: g.State, Version: 0})
			continue
		}
		if g.State != storage.ViewGenerationBuilding && g.State != storage.ViewGenerationReady && g.State != storage.ViewGenerationSuperseded {
			continue
		}
		handle, err := s.generationStore(g.GenerationID)
		if err != nil {
			return nil, err
		}
		if handle == nil {
			return nil, storage.ErrCatalogNotFound
		}
		stamps, err := handle.DerivationStamps(ctx)
		if err != nil {
			return nil, err
		}
		if stamps[pass] < version {
			out = append(out, storage.StaleDerivationGeneration{GenerationID: g.GenerationID, State: g.State, Version: stamps[pass]})
		}
	}
	return out, nil
}

// The record map is immutable after selection. Its atomic reference lets the
// actual payload write check the committed label without reversing the catalog
// and payload mutex order. Recovery installs the same selected record set.
func (c *catalog) installGenerationRecords() {
	records := c.manifest.Records
	c.generationRecords.Store(&records)
}
func (c *catalog) checkGenerationLabel(b *buildAttempt) error {
	records := c.generationRecords.Load()
	if records == nil {
		return nil
	}
	g, found, err := nativeCatalogRead[storage.ViewGeneration](catalogManifest{Records: *records}, nativeGenerationKey(b.record.Generation))
	if err != nil {
		return err
	}
	if found && g.State != storage.ViewGenerationBuilding {
		return fail(staleOwner, "write", b.record.Request.Inputs.Version, storage.ErrPayloadGenerationSealed)
	}
	return nil
}
