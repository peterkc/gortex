package store_pebble

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"

	"github.com/zzet/gortex/internal/storage"
)

func validateNativeFamily(f storage.RepositoryFamily) error {
	if err := nativeCatalogIDs(f.FamilyID, f.CommonDirIdentity, f.State); err != nil {
		return err
	}
	return nativeCatalogText(f.DisplayRemote)
}
func validateNativeCheckout(c storage.Checkout) error {
	if err := nativeCatalogIDs(c.CheckoutID, c.Incarnation, c.FamilyID); err != nil {
		return err
	}
	switch c.State {
	case storage.CheckoutStateReady, storage.CheckoutStateAvailabilityGrace, storage.CheckoutStateRemovalGrace, storage.CheckoutStateUnavailable, storage.CheckoutStateReconciling, storage.CheckoutStateDemoting, storage.CheckoutStateForgetting, storage.CheckoutStatePrimaryClosureRetiring:
	default:
		return nativeCatalogInvalid("invalid checkout state")
	}
	if c.DesiredMode != storage.CheckoutModeDedicated && c.DesiredMode != storage.CheckoutModeAutomatic {
		return nativeCatalogInvalid("invalid desired mode")
	}
	if c.EffectiveMode != storage.CheckoutModeDedicated && c.EffectiveMode != storage.CheckoutModeAutomatic {
		return nativeCatalogInvalid("invalid effective mode")
	}
	return nativeCatalogText(c.RootPath, c.GitDir, c.AdminName, c.HeadRef, c.HeadCommit, c.HeadTree, c.RemovalEvidence, c.ActiveIntentTransitionID, c.LastError)
}
func validateNativeDedicatedGraph(g storage.DedicatedGraph) error {
	if err := nativeCatalogIDs(g.GraphID, g.RepoPrefix, g.FamilyID, g.State); err != nil {
		return err
	}
	return nativeCatalogText(g.OwnerCheckoutID)
}

func (c *catalog) GetRepositoryFamily(ctx context.Context, id string) (storage.RepositoryFamily, bool, error) {
	return nativeCatalogGet[storage.RepositoryFamily](ctx, c, nativeCatalogKey("family", id))
}
func (c *catalog) ListRepositoryFamilies(ctx context.Context) ([]storage.RepositoryFamily, error) {
	return nativeCatalogList[storage.RepositoryFamily](ctx, c, "family")
}
func (c *catalog) UpsertRepositoryFamily(ctx context.Context, f storage.RepositoryFamily) error {
	if err := validateNativeFamily(f); err != nil {
		return err
	}
	return c.changeRecords(ctx, "upsert repository family", func(m *catalogManifest) error {
		index := nativeCatalogKey("common", f.CommonDirIdentity)
		owner, found, err := nativeCatalogRead[string](*m, index)
		if err != nil {
			return err
		}
		if found && owner != f.FamilyID {
			return nativeCatalogInvalid("common directory identity already belongs to another family")
		}
		old, exists, err := nativeCatalogRead[storage.RepositoryFamily](*m, nativeCatalogKey("family", f.FamilyID))
		if err != nil {
			return err
		}
		if exists && old.CommonDirIdentity != f.CommonDirIdentity {
			catalogDeleteRecord(m, nativeCatalogKey("common", old.CommonDirIdentity))
		}
		if err := nativeCatalogPut(m, index, f.FamilyID); err != nil {
			return err
		}
		return nativeCatalogPut(m, nativeCatalogKey("family", f.FamilyID), f)
	})
}
func (c *catalog) GetCheckout(ctx context.Context, id string) (storage.Checkout, bool, error) {
	return nativeCatalogGet[storage.Checkout](ctx, c, nativeCatalogKey("checkout", id))
}
func (c *catalog) ListCheckouts(ctx context.Context, family string) ([]storage.Checkout, error) {
	rows, err := nativeCatalogList[storage.Checkout](ctx, c, "checkout")
	if err != nil {
		return nil, err
	}
	var out []storage.Checkout
	for _, row := range rows {
		if row.FamilyID == family {
			out = append(out, row)
		}
	}
	slices.SortFunc(out, func(a, b storage.Checkout) int {
		return cmp.Or(cmp.Compare(a.AdminName, b.AdminName), cmp.Compare(a.Incarnation, b.Incarnation))
	})
	return out, nil
}
func (c *catalog) AllocateCheckout(ctx context.Context, checkout storage.Checkout) error {
	if err := validateNativeCheckout(checkout); err != nil {
		return err
	}
	if err := nativeCatalogIDs(checkout.AdminName); err != nil {
		return err
	}
	return c.changeRecords(ctx, "allocate checkout", func(m *catalogManifest) error {
		if _, found := m.Records[nativeCatalogKey("family", checkout.FamilyID)]; !found {
			return nativeCatalogInvalid("checkout family missing")
		}
		key := nativeCatalogKey("checkout", checkout.CheckoutID)
		if _, found := m.Records[key]; found {
			return nativeCatalogStale("checkout identity already allocated")
		}
		index := nativeCatalogKey("admin", checkout.FamilyID, checkout.AdminName)
		if _, found := m.Records[index]; found {
			return nativeCatalogStale("administrative name already allocated")
		}
		if err := nativeCatalogPut(m, index, checkout.CheckoutID); err != nil {
			return err
		}
		if err := changeNativeCheckoutRoot(m, checkout.CheckoutID, checkout.RootPath, true); err != nil {
			return err
		}
		return nativeCatalogPut(m, key, checkout)
	})
}

func (c *catalog) GetDedicatedGraph(ctx context.Context, id string) (storage.DedicatedGraph, bool, error) {
	return nativeCatalogGet[storage.DedicatedGraph](ctx, c, nativeCatalogKey("graph", id))
}
func (c *catalog) GetDedicatedGraphByOwner(ctx context.Context, owner string) (storage.DedicatedGraph, bool, error) {
	if err := nativeCatalogIDs(owner); err != nil {
		return storage.DedicatedGraph{}, false, err
	}
	if err := contextError(ctx, "graph by owner", versionRef{}); err != nil {
		return storage.DedicatedGraph{}, false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check("graph by owner"); err != nil {
		return storage.DedicatedGraph{}, false, err
	}
	id, found, err := nativeCatalogRead[string](c.manifest, nativeCatalogKey("owner", owner))
	if err != nil || !found {
		return storage.DedicatedGraph{}, false, err
	}
	return nativeCatalogRead[storage.DedicatedGraph](c.manifest, nativeCatalogKey("graph", id))
}
func (c *catalog) ListDedicatedGraphs(ctx context.Context, family string) ([]storage.DedicatedGraph, error) {
	rows, err := nativeCatalogList[storage.DedicatedGraph](ctx, c, "graph")
	if err != nil {
		return nil, err
	}
	var out []storage.DedicatedGraph
	for _, row := range rows {
		if row.FamilyID == family {
			out = append(out, row)
		}
	}
	return out, nil
}
func (c *catalog) UpsertDedicatedGraph(ctx context.Context, g storage.DedicatedGraph) error {
	if err := validateNativeDedicatedGraph(g); err != nil {
		return err
	}
	return c.changeRecords(ctx, "upsert dedicated graph", func(m *catalogManifest) error {
		key := nativeCatalogKey("graph", g.GraphID)
		old, exists, err := nativeCatalogRead[storage.DedicatedGraph](*m, key)
		if err != nil {
			return err
		}
		if exists && old.State == storage.DedicatedGraphClosing {
			return fmt.Errorf("%w: graph %s", storage.ErrCatalogGraphClosing, g.GraphID)
		}
		if _, guarded := m.Records[nativeCatalogKey("publication", g.GraphID)]; guarded {
			if g.OwnerCheckoutID != old.OwnerCheckoutID || g.RepoPrefix != old.RepoPrefix || g.FamilyID != old.FamilyID {
				return nativeCatalogStale("publication owns graph identity")
			}
			g.ActiveGenerationID = old.ActiveGenerationID
		}
		if exists && g == old {
			return nil
		}
		if _, found := m.Records[nativeCatalogKey("family", g.FamilyID)]; !found {
			return nativeCatalogInvalid("graph family missing")
		}
		if g.OwnerCheckoutID != "" {
			if _, found := m.Records[nativeCatalogKey("checkout", g.OwnerCheckoutID)]; !found {
				return nativeCatalogInvalid("graph owner missing")
			}
		}
		if g.ActiveGenerationID > 0 && (!exists || g.ActiveGenerationID != old.ActiveGenerationID) {
			entry := c.generations[g.ActiveGenerationID]
			if entry == nil {
				return fmt.Errorf("%w: generation %d", storage.ErrCatalogNotFound, g.ActiveGenerationID)
			}
			version := entry.record.Request.Inputs.Version
			if reference, ready := m.SealedGenerations[g.ActiveGenerationID]; ready {
				version = reference.Version
			}
			if m.CleanupFences[version.key()] != "" {
				return storage.ErrCatalogGenerationRetiring
			}
		}
		indexes := map[string]string{nativeCatalogKey("prefix", g.RepoPrefix): g.GraphID}
		if g.OwnerCheckoutID != "" {
			indexes[nativeCatalogKey("owner", g.OwnerCheckoutID)] = g.GraphID
		}
		if g.IsPrimaryBase {
			indexes[nativeCatalogKey("primary", g.FamilyID)] = g.GraphID
		}
		for index := range indexes {
			owner, found, err := nativeCatalogRead[string](*m, index)
			if err != nil {
				return err
			}
			if found && owner != g.GraphID {
				return nativeCatalogInvalid("dedicated graph binding already owned")
			}
		}
		if exists {
			if old.RepoPrefix != g.RepoPrefix {
				catalogDeleteRecord(m, nativeCatalogKey("prefix", old.RepoPrefix))
			}
			if old.OwnerCheckoutID != "" && old.OwnerCheckoutID != g.OwnerCheckoutID {
				catalogDeleteRecord(m, nativeCatalogKey("owner", old.OwnerCheckoutID))
			}
			if old.IsPrimaryBase && (!g.IsPrimaryBase || old.FamilyID != g.FamilyID) {
				catalogDeleteRecord(m, nativeCatalogKey("primary", old.FamilyID))
			}
		}
		for index, value := range indexes {
			if err := nativeCatalogPut(m, index, value); err != nil {
				return err
			}
		}
		return nativeCatalogPut(m, key, g)
	})
}

func (c *catalog) SetPrimaryDedicatedGraph(ctx context.Context, req storage.SetPrimaryDedicatedGraphRequest) error {
	if err := nativeCatalogIDs(req.FamilyID, req.GraphID); err != nil {
		return err
	}
	return c.changeRecords(ctx, "set primary graph", func(m *catalogManifest) error {
		g, found, err := nativeCatalogRead[storage.DedicatedGraph](*m, nativeCatalogKey("graph", req.GraphID))
		if err != nil {
			return err
		}
		graphFound := found
		if g.State == storage.DedicatedGraphClosing {
			return storage.ErrCatalogGraphClosing
		}
		f, found, err := nativeCatalogRead[storage.RepositoryFamily](*m, nativeCatalogKey("family", req.FamilyID))
		if err != nil {
			return err
		}
		if !found || f.PrimaryEpoch != req.ExpectedPrimaryEpoch || f.PrimaryEpoch == math.MaxInt64 {
			return nativeCatalogStale("family primary epoch changed or exhausted")
		}
		if !graphFound || g.FamilyID != req.FamilyID {
			return storage.ErrCatalogNotFound
		}
		previous, exists, err := nativeCatalogRead[string](*m, nativeCatalogKey("primary", req.FamilyID))
		if err != nil {
			return err
		}
		if exists && previous != g.GraphID {
			old, _, err := nativeCatalogRead[storage.DedicatedGraph](*m, nativeCatalogKey("graph", previous))
			if err != nil {
				return err
			}
			old.IsPrimaryBase = false
			if err := nativeCatalogPut(m, nativeCatalogKey("graph", previous), old); err != nil {
				return err
			}
		}
		f.PrimaryEpoch++
		f.LastSeen = req.LastSeen
		g.IsPrimaryBase = true
		if err := nativeCatalogPut(m, nativeCatalogKey("family", f.FamilyID), f); err != nil {
			return err
		}
		if err := nativeCatalogPut(m, nativeCatalogKey("graph", g.GraphID), g); err != nil {
			return err
		}
		return nativeCatalogPut(m, nativeCatalogKey("primary", f.FamilyID), g.GraphID)
	})
}
