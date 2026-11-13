package store_pebble

import (
	"context"
	"strings"

	"github.com/zzet/gortex/internal/storage"
)

func deleteNativeCheckout(m *catalogManifest, row storage.Checkout) error {
	if _, found := m.Records[nativeCatalogKey("route", row.CheckoutID)]; found {
		return nativeCatalogInvalid("checkout still has a route")
	}
	if _, found := m.Records[nativeCatalogKey("owner", row.CheckoutID)]; found {
		return nativeCatalogInvalid("checkout still owns a dedicated graph")
	}
	intents, err := nativeTrackingIntents(*m, row.CheckoutID)
	if err != nil {
		return err
	}
	for _, i := range intents {
		catalogDeleteRecord(m, nativeCatalogKey("intent", i.IntentID))
		catalogDeleteRecord(m, nativeIntentSource(i))
	}
	tr, found, err := nativeCatalogRead[storage.IntentTransition](*m, nativeCatalogKey("transition", row.CheckoutID))
	if err != nil {
		return err
	}
	if found {
		catalogDeleteRecord(m, nativeCatalogKey("transition", row.CheckoutID))
		catalogDeleteRecord(m, nativeCatalogKey("transition-id", tr.TransitionID))
	}
	catalogDeleteRecord(m, nativeCatalogKey("path-evidence", row.CheckoutID))
	catalogDeleteRecord(m, nativeCatalogKey("checkout", row.CheckoutID))
	catalogDeleteRecord(m, nativeCatalogKey("admin", row.FamilyID, row.AdminName))
	return changeNativeCheckoutRoot(m, row.CheckoutID, row.RootPath, false)
}

func (c *catalog) DeleteCheckout(ctx context.Context, id string) error {
	if err := nativeCatalogIDs(id); err != nil {
		return err
	}
	return c.changeRecords(ctx, "delete checkout", func(m *catalogManifest) error {
		row, found, err := nativeCatalogRead[storage.Checkout](*m, nativeCatalogKey("checkout", id))
		if err != nil {
			return err
		}
		if !found {
			return storage.ErrCatalogNotFound
		}
		return deleteNativeCheckout(m, row)
	})
}
func (c *catalog) DeleteAutomaticCheckout(ctx context.Context, id, incarnation string) error {
	if err := nativeCatalogIDs(id, incarnation); err != nil {
		return err
	}
	return c.changeRecords(ctx, "delete automatic checkout", func(m *catalogManifest) error {
		row, found, err := nativeCatalogRead[storage.Checkout](*m, nativeCatalogKey("checkout", id))
		if err != nil {
			return err
		}
		if !found {
			return storage.ErrCatalogNotFound
		}
		if row.Incarnation != incarnation {
			return nativeCatalogStale("checkout incarnation changed")
		}
		intents, err := nativeTrackingIntents(*m, id)
		if err != nil {
			return err
		}
		for _, i := range intents {
			if i.Active {
				return nativeCatalogStale("checkout has active tracking intent")
			}
		}
		if _, found := m.Records[nativeCatalogKey("owner", id)]; found {
			return nativeCatalogStale("checkout acquired a dedicated graph")
		}
		return deleteNativeCheckout(m, row)
	})
}

func deleteNativeDedicatedGraph(m *catalogManifest, g storage.DedicatedGraph) {
	catalogDeleteRecord(m, nativeCatalogKey("graph", g.GraphID))
	catalogDeleteRecord(m, nativeCatalogKey("publication", g.GraphID))
	catalogDeleteRecord(m, nativeCatalogKey("prefix", g.RepoPrefix))
	if g.OwnerCheckoutID != "" {
		catalogDeleteRecord(m, nativeCatalogKey("owner", g.OwnerCheckoutID))
	}
	if g.IsPrimaryBase {
		catalogDeleteRecord(m, nativeCatalogKey("primary", g.FamilyID))
	}
}
func (c *catalog) DeleteDedicatedGraph(ctx context.Context, id string) error {
	if err := nativeCatalogIDs(id); err != nil {
		return err
	}
	err := c.changeRecords(ctx, "delete dedicated graph", func(m *catalogManifest) error {
		g, found, err := nativeCatalogRead[storage.DedicatedGraph](*m, nativeCatalogKey("graph", id))
		if err != nil {
			return err
		}
		if !found {
			return storage.ErrCatalogNotFound
		}
		deleteNativeDedicatedGraph(m, g)
		return nil
	})
	if err == nil {
		storage.EmitGenerationReferencesReleased(storage.GenerationReferenceRelease{Any: true})
	}
	return err
}
func (c *catalog) DeleteUnpublishedDedicatedGraph(ctx context.Context, expected storage.DedicatedGraph) error {
	err := c.changeRecords(ctx, "delete unpublished dedicated graph", func(m *catalogManifest) error {
		g, found, err := nativeCatalogRead[storage.DedicatedGraph](*m, nativeCatalogKey("graph", expected.GraphID))
		if err != nil {
			return err
		}
		if !found || g != expected {
			return nativeCatalogStale("unpublished graph identity changed")
		}
		if _, guarded := m.Records[nativeCatalogKey("publication", g.GraphID)]; guarded {
			return nativeCatalogStale("graph acquired publication authority")
		}
		deleteNativeDedicatedGraph(m, g)
		return nil
	})
	if err == nil && expected.ActiveGenerationID > 0 {
		storage.EmitGenerationReferencesReleased(storage.GenerationReferenceRelease{Released: []int64{expected.ActiveGenerationID}})
	}
	return err
}
func (c *catalog) DeleteRepositoryFamily(ctx context.Context, id string) error {
	if err := nativeCatalogIDs(id); err != nil {
		return err
	}
	return c.changeRecords(ctx, "delete repository family", func(m *catalogManifest) error {
		f, found, err := nativeCatalogRead[storage.RepositoryFamily](*m, nativeCatalogKey("family", id))
		if err != nil {
			return err
		}
		if !found {
			return storage.ErrCatalogNotFound
		}
		for key := range m.Records {
			if strings.HasPrefix(key, nativeCatalogPrefix+"checkout/") {
				row, _, err := nativeCatalogRead[storage.Checkout](*m, key)
				if err != nil {
					return err
				}
				if row.FamilyID == id {
					return nativeCatalogInvalid("family still has checkouts")
				}
			}
			if strings.HasPrefix(key, nativeCatalogPrefix+"graph/") {
				row, _, err := nativeCatalogRead[storage.DedicatedGraph](*m, key)
				if err != nil {
					return err
				}
				if row.FamilyID == id {
					return nativeCatalogInvalid("family still has dedicated graphs")
				}
			}
		}
		catalogDeleteRecord(m, nativeCatalogKey("family", id))
		catalogDeleteRecord(m, nativeCatalogKey("common", f.CommonDirIdentity))
		return nil
	})
}
