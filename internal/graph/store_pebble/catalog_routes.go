package store_pebble

import (
	"context"
	"math"

	"github.com/zzet/gortex/internal/storage"
)

func validateNativeRoute(r storage.CheckoutRoute) error {
	if err := nativeCatalogIDs(r.CheckoutID, r.GraphID); err != nil {
		return err
	}
	return validateNativeRouteState(r.State)
}
func validateNativeRouteState(state storage.RouteState) error {
	switch state {
	case storage.RoutePending, storage.RouteActive, storage.RouteRetired:
		return nil
	default:
		return nativeCatalogInvalid("invalid checkout route state")
	}
}
func (c *catalog) GetCheckoutRoute(ctx context.Context, id string) (storage.CheckoutRoute, bool, error) {
	return nativeCatalogGet[storage.CheckoutRoute](ctx, c, nativeCatalogKey("route", id))
}
func (s *store) GetCheckoutRoute(ctx context.Context, id string) (storage.CheckoutRoute, bool, error) {
	if s.IsNilGenerationHandle() || s.catalog == nil {
		return storage.CheckoutRoute{}, false, nativeCatalogInvalid("native catalog required")
	}
	return s.catalog.GetCheckoutRoute(ctx, id)
}
func (c *catalog) GetCheckoutRoutes(ctx context.Context, ids []string) (map[string]storage.CheckoutRoute, error) {
	if err := contextError(ctx, "checkout routes", versionRef{}); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check("checkout routes"); err != nil {
		return nil, err
	}
	out := make(map[string]storage.CheckoutRoute)
	for i, id := range ids {
		if i%512 == 0 {
			if err := contextError(ctx, "checkout routes", versionRef{}); err != nil {
				return nil, err
			}
		}
		if _, found := out[id]; found {
			continue
		}
		row, found, err := nativeCatalogRead[storage.CheckoutRoute](c.manifest, nativeCatalogKey("route", id))
		if err != nil {
			return nil, err
		}
		if found {
			out[id] = row
		}
	}
	return out, nil
}
func nativeRouteAtEpoch(m catalogManifest, id string, epoch int64) (storage.CheckoutRoute, error) {
	r, found, err := nativeCatalogRead[storage.CheckoutRoute](m, nativeCatalogKey("route", id))
	if err != nil {
		return r, err
	}
	if !found || r.RouteEpoch != epoch || r.RouteEpoch == math.MaxInt64 {
		return r, nativeCatalogStale("checkout route epoch changed or exhausted")
	}
	return r, nil
}
func nativeReleasedRoutes(previous storage.CheckoutRoute, next storage.CheckoutRoute) []int64 {
	var released []int64
	for _, id := range []int64{previous.CommitGenerationID, previous.DirtyGenerationID} {
		if id > 0 && id != next.CommitGenerationID && id != next.DirtyGenerationID && (len(released) == 0 || released[0] != id) {
			released = append(released, id)
		}
	}
	return released
}
func (c *catalog) UpsertCheckoutRoute(ctx context.Context, r storage.CheckoutRoute) error {
	if err := validateNativeRoute(r); err != nil {
		return err
	}
	var previous storage.CheckoutRoute
	err := c.changeRecords(ctx, "upsert checkout route", func(m *catalogManifest) error {
		if err := nativeGraphAdmission(*m, r.GraphID); err != nil {
			return err
		}
		var err error
		previous, _, err = nativeCatalogRead[storage.CheckoutRoute](*m, nativeCatalogKey("route", r.CheckoutID))
		if err != nil {
			return err
		}
		if _, found := m.Records[nativeCatalogKey("checkout", r.CheckoutID)]; !found {
			return nativeCatalogInvalid("route checkout missing")
		}
		if err := c.nativeGenerationAdmission(*m, r.CommitGenerationID); err != nil {
			return err
		}
		if err := c.nativeGenerationAdmission(*m, r.DirtyGenerationID); err != nil {
			return err
		}
		return nativeCatalogPut(m, nativeCatalogKey("route", r.CheckoutID), r)
	})
	if err == nil {
		if released := nativeReleasedRoutes(previous, r); len(released) > 0 {
			storage.EmitGenerationReferencesReleased(storage.GenerationReferenceRelease{Released: released})
		}
	}
	return err
}
func (c *catalog) FlipCheckoutRoute(ctx context.Context, req storage.FlipCheckoutRouteRequest) error {
	r := storage.CheckoutRoute{CheckoutID: req.CheckoutID, GraphID: req.GraphID, CommitGenerationID: req.CommitGenerationID, DirtyGenerationID: req.DirtyGenerationID, State: req.State}
	if err := validateNativeRoute(r); err != nil {
		return err
	}
	var previous storage.CheckoutRoute
	err := c.changeRecords(ctx, "flip checkout route", func(m *catalogManifest) error {
		if err := nativeGraphAdmission(*m, r.GraphID); err != nil {
			return err
		}
		var err error
		previous, err = nativeRouteAtEpoch(*m, r.CheckoutID, req.ExpectedRouteEpoch)
		if err != nil {
			return err
		}
		if err := c.nativeGenerationAdmission(*m, r.CommitGenerationID); err != nil {
			return err
		}
		if err := c.nativeGenerationAdmission(*m, r.DirtyGenerationID); err != nil {
			return err
		}
		r.RouteEpoch = previous.RouteEpoch + 1
		return nativeCatalogPut(m, nativeCatalogKey("route", r.CheckoutID), r)
	})
	if err == nil {
		if released := nativeReleasedRoutes(previous, r); len(released) > 0 {
			storage.EmitGenerationReferencesReleased(storage.GenerationReferenceRelease{Released: released})
		}
	}
	return err
}
func (c *catalog) FlipCheckoutRouteSlot(ctx context.Context, req storage.FlipCheckoutRouteSlotRequest) error {
	if err := nativeCatalogIDs(req.CheckoutID); err != nil {
		return err
	}
	if req.Slot != storage.RouteSlotCommit && req.Slot != storage.RouteSlotDirty {
		return nativeCatalogInvalid("invalid route slot")
	}
	if err := validateNativeRouteState(req.State); err != nil {
		return err
	}
	return c.changeRecords(ctx, "flip checkout route slot", func(m *catalogManifest) error {
		r, found, err := nativeCatalogRead[storage.CheckoutRoute](*m, nativeCatalogKey("route", req.CheckoutID))
		if err != nil {
			return err
		}
		if !found {
			return storage.ErrCatalogNotFound
		}
		if err := nativeGraphAdmission(*m, r.GraphID); err != nil {
			return err
		}
		r, err = nativeRouteAtEpoch(*m, req.CheckoutID, req.ExpectedRouteEpoch)
		if err != nil {
			return err
		}
		if err := c.nativeGenerationAdmission(*m, req.GenerationID); err != nil {
			return err
		}
		if req.Slot == storage.RouteSlotCommit {
			r.CommitGenerationID = req.GenerationID
		} else {
			r.DirtyGenerationID = req.GenerationID
		}
		r.RouteEpoch++
		r.State = req.State
		return nativeCatalogPut(m, nativeCatalogKey("route", r.CheckoutID), r)
	})
}
func (c *catalog) DeleteCheckoutRoute(ctx context.Context, id string) error {
	if err := nativeCatalogIDs(id); err != nil {
		return err
	}
	err := c.changeRecords(ctx, "delete checkout route", func(m *catalogManifest) error {
		key := nativeCatalogKey("route", id)
		if _, found := m.Records[key]; !found {
			return storage.ErrCatalogNotFound
		}
		catalogDeleteRecord(m, key)
		return nil
	})
	if err == nil {
		storage.EmitGenerationReferencesReleased(storage.GenerationReferenceRelease{Any: true})
	}
	return err
}
