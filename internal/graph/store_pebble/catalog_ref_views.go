package store_pebble

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/storage"
	"github.com/zzet/gortex/internal/viewmetrics"
)

func nativeRefSelector(v storage.RefView) string {
	return nativeCatalogKey("ref-selector", v.GraphID, v.SelectorKind, v.SelectorValue, v.EnrichmentProfile)
}
func nativeRefSlot(b storage.RefViewBuild) string {
	return nativeCatalogKey("ref-slot", b.RefViewID, b.DesiredTree, strconv.FormatInt(b.BaseGenerationID, 10), b.BuildFingerprint)
}
func validateNativeRefState(state storage.RefViewState) error {
	switch state {
	case storage.RefViewPending, storage.RefViewBuilding, storage.RefViewReady, storage.RefViewStale, storage.RefViewFailed:
		return nil
	default:
		return nativeCatalogInvalid("invalid ref view state")
	}
}
func validateNativeBuildState(state storage.ViewGenerationState) error {
	switch state {
	case storage.ViewGenerationBuilding, storage.ViewGenerationReady, storage.ViewGenerationSuperseded, storage.ViewGenerationRetiring, storage.ViewGenerationFailed:
		return nil
	default:
		return nativeCatalogInvalid("invalid ref build state")
	}
}
func validateNativeRefView(v storage.RefView) error {
	if err := nativeCatalogIDs(v.RefViewID, v.GraphID, v.SelectorKind, v.SelectorValue, v.EnrichmentProfile); err != nil {
		return err
	}
	if err := nativeCatalogText(v.DesiredRef, v.DesiredCommit, v.DesiredTree, v.ActiveRef, v.ActiveCommit, v.ActiveTree, v.DesiredBuildFingerprint, v.ActiveBuildFingerprint, v.LastError); err != nil {
		return err
	}
	return validateNativeRefState(v.State)
}
func validateNativeRefBuild(b storage.RefViewBuild) error {
	if err := nativeCatalogIDs(b.BuildID, b.RefViewID, b.BuildFingerprint, b.BuildToken); err != nil {
		return err
	}
	if err := nativeCatalogText(b.DesiredRef, b.DesiredCommit, b.DesiredTree, b.EnrichmentProfile, b.Error); err != nil {
		return err
	}
	return validateNativeBuildState(b.State)
}
func nativeGraphAdmission(m catalogManifest, graphID string) error {
	g, _, err := nativeCatalogRead[storage.DedicatedGraph](m, nativeCatalogKey("graph", graphID))
	if err != nil {
		return err
	}
	if g.State == storage.DedicatedGraphClosing {
		return storage.ErrCatalogGraphClosing
	}
	return nil
}
func nativeRefAdmission(m catalogManifest, id string) (storage.RefView, error) {
	v, found, err := nativeCatalogRead[storage.RefView](m, nativeCatalogKey("ref", id))
	if err != nil {
		return v, err
	}
	if !found {
		return v, fmt.Errorf("%w: ref view %s", storage.ErrCatalogNotFound, id)
	}
	return v, nativeGraphAdmission(m, v.GraphID)
}

// Admission is checked under changeRecords' publication exclusion. Physical
// attempts can precede their mutable generation row, as on the native begin path.
func (c *catalog) nativeGenerationAdmission(m catalogManifest, id int64) error {
	if id == 0 {
		return nil
	}
	entry := c.generations[id]
	if entry == nil {
		return fmt.Errorf("%w: generation %d", storage.ErrCatalogNotFound, id)
	}
	version := entry.record.Request.Inputs.Version
	graphID := ""
	if req := entry.record.Request.Inputs.PayloadRequest; req != nil {
		graphID = req.GraphID
	}
	g, found, err := nativeCatalogRead[storage.ViewGeneration](m, nativeGenerationKey(id))
	if err != nil {
		return err
	}
	if found {
		graphID = g.GraphID
	}
	if ref, ready := m.SealedGenerations[id]; ready {
		version = ref.Version
	}
	if m.CleanupFences[version.key()] != "" {
		return storage.ErrCatalogGenerationRetiring
	}
	return nativeGraphAdmission(m, graphID)
}
func (c *catalog) GetRefView(ctx context.Context, id string) (storage.RefView, bool, error) {
	return nativeCatalogGet[storage.RefView](ctx, c, nativeCatalogKey("ref", id))
}
func (c *catalog) ListRefViews(ctx context.Context, graphID string) ([]storage.RefView, error) {
	rows, err := nativeCatalogList[storage.RefView](ctx, c, "ref")
	if err != nil {
		return nil, err
	}
	var out []storage.RefView
	for _, v := range rows {
		if v.GraphID == graphID {
			out = append(out, v)
		}
	}
	return out, nil
}
func (c *catalog) GetOrCreateRefView(ctx context.Context, view storage.RefView) (storage.RefView, error) {
	if err := validateNativeRefView(view); err != nil {
		return storage.RefView{}, err
	}
	var out storage.RefView
	err := c.changeRecords(ctx, "get or create ref view", func(m *catalogManifest) error {
		if err := nativeGraphAdmission(*m, view.GraphID); err != nil {
			return err
		}
		stored, found, err := nativeCatalogRead[storage.RefView](*m, nativeCatalogKey("ref", view.RefViewID))
		if err != nil {
			return err
		}
		if found {
			out = stored
			return nil
		}
		if _, found := m.Records[nativeRefSelector(view)]; found {
			return nativeCatalogInvalid("selector is held by another ref view")
		}
		if err := c.nativeGenerationAdmission(*m, view.ActiveGenerationID); err != nil {
			return err
		}
		if err := nativeCatalogPut(m, nativeRefSelector(view), view.RefViewID); err != nil {
			return err
		}
		out = view
		return nativeCatalogPut(m, nativeCatalogKey("ref", view.RefViewID), view)
	})
	if err != nil {
		return storage.RefView{}, err
	}
	return out, nil
}
func (c *catalog) UpdateRefViewDesire(ctx context.Context, req storage.UpdateRefViewDesireRequest) error {
	if err := nativeCatalogText(req.DesiredRef, req.DesiredCommit, req.DesiredTree, req.DesiredBuildFingerprint); err != nil {
		return err
	}
	if err := nativeCatalogIDs(req.RefViewID); err != nil {
		return err
	}
	if err := validateNativeRefState(req.State); err != nil {
		return err
	}
	return c.changeRecords(ctx, "update ref view desire", func(m *catalogManifest) error {
		v, err := nativeRefAdmission(*m, req.RefViewID)
		if err != nil {
			return err
		}
		if v.DesiredTree != req.DesiredTree || v.DesiredBuildFingerprint != req.DesiredBuildFingerprint {
			if v.RouteEpoch == math.MaxInt64 {
				return nativeCatalogStale("ref view epoch exhausted")
			}
			v.RouteEpoch++
		}
		v.DesiredRef, v.DesiredCommit, v.DesiredTree, v.DesiredBuildFingerprint = req.DesiredRef, req.DesiredCommit, req.DesiredTree, req.DesiredBuildFingerprint
		v.State, v.LastResolved, v.LastSelected, v.LastError = req.State, req.LastResolved, req.LastSelected, ""
		return nativeCatalogPut(m, nativeCatalogKey("ref", v.RefViewID), v)
	})
}
func nativeOwnedRefBuild(m catalogManifest, id, token string) (storage.RefViewBuild, error) {
	b, found, err := nativeCatalogRead[storage.RefViewBuild](m, nativeCatalogKey("ref-build", id))
	if err != nil {
		return b, err
	}
	if !found || b.BuildToken != token || b.State != storage.ViewGenerationBuilding {
		return b, nativeCatalogStale("ref build token or state changed")
	}
	return b, nil
}
func nativePutRefBuild(m *catalogManifest, b storage.RefViewBuild) error {
	if b.State != storage.ViewGenerationBuilding {
		catalogDeleteRecord(m, nativeRefSlot(b))
	}
	return nativeCatalogPut(m, nativeCatalogKey("ref-build", b.BuildID), b)
}

const nativeAbandonedRefBuild = "abandoned: the worker holding this claim stopped reporting progress"

func (c *catalog) ClaimRefViewBuild(ctx context.Context, build storage.RefViewBuild, abandonedBefore int64) (storage.RefViewBuild, error) {
	if err := validateNativeRefBuild(build); err != nil {
		return storage.RefViewBuild{}, err
	}
	if build.State != storage.ViewGenerationBuilding {
		return storage.RefViewBuild{}, nativeCatalogInvalid("claim must be building")
	}
	var inFlight storage.RefViewBuild
	var coalesced, reclaimed bool
	err := c.changeRecords(ctx, "claim ref view build", func(m *catalogManifest) error {
		if _, err := nativeRefAdmission(*m, build.RefViewID); err != nil {
			return err
		}
		slot := nativeRefSlot(build)
		id, found, err := nativeCatalogRead[string](*m, slot)
		if err != nil {
			return err
		}
		if found {
			inFlight, _, err = nativeCatalogRead[storage.RefViewBuild](*m, nativeCatalogKey("ref-build", id))
			if err != nil {
				return err
			}
			if abandonedBefore <= 0 || inFlight.LastProgress >= abandonedBefore {
				coalesced = true
				return nil
			}
			inFlight.State, inFlight.LastProgress, inFlight.Error = storage.ViewGenerationFailed, build.LastProgress, nativeAbandonedRefBuild
			if err := nativePutRefBuild(m, inFlight); err != nil {
				return err
			}
			reclaimed = true
		}
		if _, exists := m.Records[nativeCatalogKey("ref-build", build.BuildID)]; exists {
			return nativeCatalogInvalid("ref build id already owned")
		}
		if _, exists := m.Records[nativeCatalogKey("ref-token", build.BuildToken)]; exists {
			return nativeCatalogInvalid("ref build token already owned")
		}
		if err := nativeCatalogPut(m, nativeCatalogKey("ref-token", build.BuildToken), build.BuildID); err != nil {
			return err
		}
		if err := nativeCatalogPut(m, slot, build.BuildID); err != nil {
			return err
		}
		return nativeCatalogPut(m, nativeCatalogKey("ref-build", build.BuildID), build)
	})
	if err != nil {
		return storage.RefViewBuild{}, err
	}
	if reclaimed {
		viewmetrics.Count(viewmetrics.RefViewSelectionTotal, viewmetrics.RefViewReclaimed)
	}
	if coalesced {
		return inFlight, fmt.Errorf("%w: ref view %s at tree %s", storage.ErrRefViewBuildInFlight, build.RefViewID, build.DesiredTree)
	}
	return build, nil
}
func (c *catalog) InFlightRefViewBuild(ctx context.Context, key storage.RefViewBuildKey, aliveAfter int64) (storage.RefViewBuild, bool, error) {
	if err := contextError(ctx, "in flight ref build", versionRef{}); err != nil {
		return storage.RefViewBuild{}, false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check("in flight ref build"); err != nil {
		return storage.RefViewBuild{}, false, err
	}
	id, found, err := nativeCatalogRead[string](c.manifest, nativeRefSlot(storage.RefViewBuild{RefViewID: key.RefViewID, DesiredTree: key.DesiredTree, BaseGenerationID: key.BaseGenerationID, BuildFingerprint: key.BuildFingerprint}))
	if err != nil || !found {
		return storage.RefViewBuild{}, false, err
	}
	b, found, err := nativeCatalogRead[storage.RefViewBuild](c.manifest, nativeCatalogKey("ref-build", id))
	if err != nil {
		return storage.RefViewBuild{}, false, err
	}
	return b, found && (aliveAfter <= 0 || b.LastProgress >= aliveAfter), nil
}
func (c *catalog) TouchRefViewBuild(ctx context.Context, buildID, token string, progress int64) error {
	if err := nativeCatalogIDs(buildID, token); err != nil {
		return err
	}
	return c.changeRecords(ctx, "touch ref view build", func(m *catalogManifest) error {
		b, err := nativeOwnedRefBuild(*m, buildID, token)
		if err != nil {
			return err
		}
		b.LastProgress = progress
		return nativePutRefBuild(m, b)
	})
}
func (c *catalog) CompleteRefViewBuild(ctx context.Context, req storage.CompleteRefViewBuildRequest) error {
	if err := nativeCatalogText(req.Error); err != nil {
		return err
	}
	if err := nativeCatalogIDs(req.BuildID, req.BuildToken); err != nil {
		return err
	}
	if err := validateNativeBuildState(req.State); err != nil {
		return err
	}
	if req.State == storage.ViewGenerationBuilding {
		return nativeCatalogInvalid("completing build into building state")
	}
	return c.changeRecords(ctx, "complete ref view build", func(m *catalogManifest) error {
		b, err := nativeOwnedRefBuild(*m, req.BuildID, req.BuildToken)
		if err != nil {
			return err
		}
		b.State, b.GenerationID, b.LastProgress, b.Error = req.State, req.GenerationID, req.LastProgress, req.Error
		return nativePutRefBuild(m, b)
	})
}
func nativeRefAtEpoch(m catalogManifest, id string, epoch int64) (storage.RefView, error) {
	v, found, err := nativeCatalogRead[storage.RefView](m, nativeCatalogKey("ref", id))
	if err != nil {
		return v, err
	}
	if !found || v.RouteEpoch != epoch {
		return v, nativeCatalogStale("ref view epoch changed")
	}
	return v, nil
}
func (c *catalog) AdoptRefViewGeneration(ctx context.Context, req storage.AdoptRefViewGenerationRequest) error {
	if err := nativeCatalogText(req.BuildID, req.BuildToken, req.ExpectedDesiredTree, req.ExpectedDesiredBuildFingerprint, req.ActiveRef, req.ActiveCommit, req.ActiveTree, req.ActiveBuildFingerprint); err != nil {
		return err
	}
	if err := nativeCatalogIDs(req.RefViewID); err != nil {
		return err
	}
	if req.GenerationID <= 0 {
		return nativeCatalogInvalid("ref adoption requires positive generation")
	}
	if req.BuildID != "" {
		if err := nativeCatalogIDs(req.BuildToken); err != nil {
			return err
		}
	}
	err := c.changeRecords(ctx, "adopt ref view generation", func(m *catalogManifest) error {
		if _, err := nativeRefAdmission(*m, req.RefViewID); err != nil {
			return err
		}
		if req.BuildID != "" {
			b, err := nativeOwnedRefBuild(*m, req.BuildID, req.BuildToken)
			if err != nil {
				return err
			}
			b.State, b.GenerationID, b.LastProgress, b.Error = storage.ViewGenerationReady, req.GenerationID, req.LastProgress, ""
			if err := nativePutRefBuild(m, b); err != nil {
				return err
			}
		}
		v, err := nativeRefAtEpoch(*m, req.RefViewID, req.ExpectedRouteEpoch)
		if err != nil {
			return err
		}
		if v.DesiredTree != req.ExpectedDesiredTree || v.DesiredBuildFingerprint != req.ExpectedDesiredBuildFingerprint || v.RouteEpoch == math.MaxInt64 {
			return nativeCatalogStale("ref view desire changed or epoch exhausted")
		}
		if err := c.nativeGenerationAdmission(*m, req.GenerationID); err != nil {
			return err
		}
		v.ActiveGenerationID, v.ActiveRef, v.ActiveCommit, v.ActiveTree, v.ActiveBuildFingerprint = req.GenerationID, req.ActiveRef, req.ActiveCommit, req.ActiveTree, req.ActiveBuildFingerprint
		v.State, v.ExactView, v.LastResolved, v.LastSelected, v.LastError = storage.RefViewReady, req.ExactView, req.LastResolved, req.LastSelected, ""
		v.RouteEpoch++
		return nativeCatalogPut(m, nativeCatalogKey("ref", v.RefViewID), v)
	})
	if err == nil {
		storage.EmitGenerationReferencesReleased(storage.GenerationReferenceRelease{Any: true})
	}
	return err
}
func (c *catalog) TouchRefViewSelection(ctx context.Context, req storage.TouchRefViewSelectionRequest) error {
	if err := nativeCatalogText(req.ActiveRef, req.ActiveCommit); err != nil {
		return err
	}
	if err := nativeCatalogIDs(req.RefViewID); err != nil {
		return err
	}
	return c.changeRecords(ctx, "touch ref view selection", func(m *catalogManifest) error {
		v, err := nativeRefAtEpoch(*m, req.RefViewID, req.ExpectedRouteEpoch)
		if err != nil {
			return err
		}
		v.ActiveRef, v.ActiveCommit, v.LastResolved, v.LastSelected = req.ActiveRef, req.ActiveCommit, req.LastResolved, req.LastSelected
		return nativeCatalogPut(m, nativeCatalogKey("ref", v.RefViewID), v)
	})
}
func (c *catalog) FailRefView(ctx context.Context, req storage.FailRefViewRequest) error {
	if err := nativeCatalogText(req.LastError); err != nil {
		return err
	}
	if err := nativeCatalogIDs(req.RefViewID); err != nil {
		return err
	}
	return c.changeRecords(ctx, "fail ref view", func(m *catalogManifest) error {
		v, err := nativeRefAtEpoch(*m, req.RefViewID, req.ExpectedRouteEpoch)
		if err != nil {
			return err
		}
		v.State, v.LastError, v.LastResolved = storage.RefViewFailed, req.LastError, req.LastResolved
		return nativeCatalogPut(m, nativeCatalogKey("ref", v.RefViewID), v)
	})
}
func (c *catalog) DeleteRefView(ctx context.Context, id string) error {
	if err := nativeCatalogIDs(id); err != nil {
		return err
	}
	err := c.changeRecords(ctx, "delete ref view", func(m *catalogManifest) error {
		v, found, err := nativeCatalogRead[storage.RefView](*m, nativeCatalogKey("ref", id))
		if err != nil {
			return err
		}
		if !found {
			return storage.ErrCatalogNotFound
		}
		for key := range m.Records {
			if !strings.HasPrefix(key, nativeCatalogPrefix+"ref-build/") {
				continue
			}
			b, _, err := nativeCatalogRead[storage.RefViewBuild](*m, key)
			if err != nil {
				return err
			}
			if b.RefViewID == id {
				catalogDeleteRecord(m, key)
				catalogDeleteRecord(m, nativeCatalogKey("ref-token", b.BuildToken))
				if b.State == storage.ViewGenerationBuilding {
					catalogDeleteRecord(m, nativeRefSlot(b))
				}
			}
		}
		catalogDeleteRecord(m, nativeCatalogKey("ref", id))
		catalogDeleteRecord(m, nativeRefSelector(v))
		return nil
	})
	if err == nil {
		storage.EmitGenerationReferencesReleased(storage.GenerationReferenceRelease{Any: true})
	}
	return err
}
