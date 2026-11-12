package store_pebble

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/storage"
)

func validateNativeIntentKind(kind storage.IntentSourceKind) error {
	switch kind {
	case storage.IntentSourceCLITrack, storage.IntentSourceMCPTrack, storage.IntentSourceManualConfig, storage.IntentSourceProjectMembership:
		return nil
	default:
		return nativeCatalogInvalid("invalid intent source kind")
	}
}
func validateNativeTrackingIntent(i storage.TrackingIntent) error {
	if err := nativeCatalogIDs(i.IntentID, i.CheckoutID, i.SourceLocator); err != nil {
		return err
	}
	if err := validateNativeIntentKind(i.SourceKind); err != nil {
		return err
	}
	return nativeCatalogText(i.LastError)
}
func nativeIntentSource(i storage.TrackingIntent) string {
	return nativeCatalogKey("intent-source", i.CheckoutID, string(i.SourceKind), i.SourceLocator)
}
func putNativeTrackingIntent(m *catalogManifest, i storage.TrackingIntent) error {
	if _, found := m.Records[nativeCatalogKey("checkout", i.CheckoutID)]; !found {
		return nativeCatalogInvalid("tracking intent checkout missing")
	}
	id, found, err := nativeCatalogRead[string](*m, nativeIntentSource(i))
	if err != nil {
		return err
	}
	if found {
		old, _, err := nativeCatalogRead[storage.TrackingIntent](*m, nativeCatalogKey("intent", id))
		if err != nil {
			return err
		}
		old.Active, old.RevokedAt, old.LastError = i.Active, i.RevokedAt, i.LastError
		return nativeCatalogPut(m, nativeCatalogKey("intent", id), old)
	}
	if _, found := m.Records[nativeCatalogKey("intent", i.IntentID)]; found {
		return nativeCatalogInvalid("tracking intent id already owned")
	}
	if err := nativeCatalogPut(m, nativeIntentSource(i), i.IntentID); err != nil {
		return err
	}
	return nativeCatalogPut(m, nativeCatalogKey("intent", i.IntentID), i)
}
func (c *catalog) UpsertTrackingIntent(ctx context.Context, i storage.TrackingIntent) error {
	if err := validateNativeTrackingIntent(i); err != nil {
		return err
	}
	return c.changeRecords(ctx, "upsert tracking intent", func(m *catalogManifest) error { return putNativeTrackingIntent(m, i) })
}
func nativeTrackingIntents(m catalogManifest, checkout string) ([]storage.TrackingIntent, error) {
	var out []storage.TrackingIntent
	prefix := nativeCatalogKey("intent-source", checkout) + "/"
	for key := range m.Records {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		id, _, err := nativeCatalogRead[string](m, key)
		if err != nil {
			return nil, err
		}
		row, _, err := nativeCatalogRead[storage.TrackingIntent](m, nativeCatalogKey("intent", id))
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	slices.SortFunc(out, func(a, b storage.TrackingIntent) int {
		return cmp.Or(cmp.Compare(a.SourceKind, b.SourceKind), cmp.Compare(a.SourceLocator, b.SourceLocator))
	})
	return out, nil
}
func (c *catalog) ListTrackingIntents(ctx context.Context, checkout string) ([]storage.TrackingIntent, error) {
	if err := contextError(ctx, "list tracking intents", versionRef{}); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check("list tracking intents"); err != nil {
		return nil, err
	}
	return nativeTrackingIntents(c.manifest, checkout)
}
func nativeIntentPreflight(m catalogManifest, checkout string, revocable []storage.IntentSourceKind) (candidates, blocked []storage.TrackingIntent, err error) {
	rows, err := nativeTrackingIntents(m, checkout)
	if err != nil {
		return nil, nil, err
	}
	for _, row := range rows {
		if !row.Active {
			continue
		}
		if slices.Contains(revocable, row.SourceKind) {
			candidates = append(candidates, row)
		} else {
			blocked = append(blocked, row)
		}
	}
	return candidates, blocked, nil
}
func revokeNativeIntents(m *catalogManifest, candidates []storage.TrackingIntent, at int64) ([]storage.TrackingIntent, error) {
	out := slices.Clone(candidates)
	for i := range out {
		out[i].Active, out[i].RevokedAt = false, at
		if err := nativeCatalogPut(m, nativeCatalogKey("intent", out[i].IntentID), out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}
func validateNativeRevocation(checkout string, kinds []storage.IntentSourceKind) error {
	if err := nativeCatalogIDs(checkout); err != nil {
		return err
	}
	for _, kind := range kinds {
		if err := validateNativeIntentKind(kind); err != nil {
			return err
		}
	}
	return nil
}
func (c *catalog) RevokeTrackingIntents(ctx context.Context, checkout string, at int64, kinds []storage.IntentSourceKind) (revoked, blocked []storage.TrackingIntent, err error) {
	if err := validateNativeRevocation(checkout, kinds); err != nil {
		return nil, nil, err
	}
	err = c.changeRecords(ctx, "revoke tracking intents", func(m *catalogManifest) error {
		candidates, held, err := nativeIntentPreflight(*m, checkout, kinds)
		if err != nil {
			return err
		}
		blocked = held
		if len(blocked) != 0 {
			return nil
		}
		revoked, err = revokeNativeIntents(m, candidates, at)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return revoked, blocked, nil
}

func validateNativeTransitionState(state storage.IntentTransitionState) error {
	switch state {
	case storage.IntentTransitionPending, storage.IntentTransitionRunning, storage.IntentTransitionFailed:
		return nil
	default:
		return nativeCatalogInvalid("invalid intent transition state")
	}
}
func validateNativeIntentTransition(t storage.IntentTransition) error {
	if err := nativeCatalogIDs(t.TransitionID, t.CheckoutID, t.Cause); err != nil {
		return err
	}
	if err := validateNativeTransitionState(t.State); err != nil {
		return err
	}
	for _, mode := range []storage.CheckoutMode{t.PriorDesiredMode, t.PriorEffectiveMode, t.RequestedMode} {
		if mode != "" && mode != storage.CheckoutModeDedicated && mode != storage.CheckoutModeAutomatic {
			return nativeCatalogInvalid("invalid transition mode")
		}
	}
	switch t.PriorCheckoutState {
	case "", storage.CheckoutStateReady, storage.CheckoutStateAvailabilityGrace, storage.CheckoutStateRemovalGrace, storage.CheckoutStateUnavailable, storage.CheckoutStateReconciling, storage.CheckoutStateDemoting, storage.CheckoutStateForgetting, storage.CheckoutStatePrimaryClosureRetiring:
	default:
		return nativeCatalogInvalid("invalid prior checkout state")
	}
	return nativeCatalogText(t.SourceSnapshotHash, t.LastError)
}
func insertNativeIntentTransition(m *catalogManifest, row storage.Checkout, t storage.IntentTransition) error {
	if _, found := m.Records[nativeCatalogKey("transition-id", t.TransitionID)]; found {
		return nativeCatalogInvalid("transition id already owned")
	}
	row.ActiveIntentTransitionID = t.TransitionID
	if err := nativeCatalogPut(m, nativeCatalogKey("checkout", row.CheckoutID), row); err != nil {
		return err
	}
	if err := nativeCatalogPut(m, nativeCatalogKey("transition-id", t.TransitionID), row.CheckoutID); err != nil {
		return err
	}
	return nativeCatalogPut(m, nativeCatalogKey("transition", row.CheckoutID), t)
}
func (c *catalog) BeginIntentTransition(ctx context.Context, t storage.IntentTransition) error {
	if err := validateNativeIntentTransition(t); err != nil {
		return err
	}
	return c.changeRecords(ctx, "begin intent transition", func(m *catalogManifest) error {
		if _, found := m.Records[nativeCatalogKey("transition", t.CheckoutID)]; found {
			return storage.ErrCatalogIntentTransitionActive
		}
		row, found, err := nativeCatalogRead[storage.Checkout](*m, nativeCatalogKey("checkout", t.CheckoutID))
		if err != nil {
			return err
		}
		if !found {
			return storage.ErrCatalogNotFound
		}
		return insertNativeIntentTransition(m, row, t)
	})
}
func (c *catalog) BeginIntentTransitionWithTrackingIntent(ctx context.Context, req storage.BeginIntentTransitionRequest) (storage.IntentTransition, bool, error) {
	if err := validateNativeIntentTransition(req.Transition); err != nil {
		return storage.IntentTransition{}, false, err
	}
	if err := nativeCatalogIDs(req.Incarnation); err != nil {
		return storage.IntentTransition{}, false, err
	}
	if req.TrackingIntent != nil {
		if err := validateNativeTrackingIntent(*req.TrackingIntent); err != nil {
			return storage.IntentTransition{}, false, err
		}
		if req.TrackingIntent.CheckoutID != req.Transition.CheckoutID {
			return storage.IntentTransition{}, false, nativeCatalogInvalid("transition and intent checkouts differ")
		}
	}
	standing := req.Transition
	adopted := false
	err := c.changeRecords(ctx, "begin transition with tracking intent", func(m *catalogManifest) error {
		row, err := nativeCheckoutGuard(*m, req.Transition.CheckoutID, req.Incarnation)
		if err != nil {
			return err
		}
		existing, found, err := nativeCatalogRead[storage.IntentTransition](*m, nativeCatalogKey("transition", row.CheckoutID))
		if err != nil {
			return err
		}
		if found {
			if existing.Cause != req.Transition.Cause || existing.RequestedMode != req.Transition.RequestedMode {
				return nativeCatalogStale("incompatible intent transition")
			}
			standing, adopted = existing, true
		} else {
			if row.State != req.Transition.PriorCheckoutState || row.DesiredMode != req.Transition.PriorDesiredMode || row.EffectiveMode != req.Transition.PriorEffectiveMode || row.ActiveIntentTransitionID != "" {
				return nativeCatalogStale("checkout changed before transition admission")
			}
			if err := insertNativeIntentTransition(m, row, req.Transition); err != nil {
				return err
			}
		}
		if req.TrackingIntent != nil {
			return putNativeTrackingIntent(m, *req.TrackingIntent)
		}
		return nil
	})
	if err != nil {
		return storage.IntentTransition{}, false, err
	}
	return standing, adopted, nil
}
func (c *catalog) GetIntentTransition(ctx context.Context, checkout string) (storage.IntentTransition, bool, error) {
	return nativeCatalogGet[storage.IntentTransition](ctx, c, nativeCatalogKey("transition", checkout))
}
func (c *catalog) ListIntentTransitions(ctx context.Context) ([]storage.IntentTransition, error) {
	rows, err := nativeCatalogList[storage.IntentTransition](ctx, c, "transition")
	if err != nil {
		return nil, err
	}
	slices.SortFunc(rows, func(a, b storage.IntentTransition) int {
		return cmp.Or(cmp.Compare(a.CreatedAt, b.CreatedAt), cmp.Compare(a.TransitionID, b.TransitionID))
	})
	return rows, nil
}
func (c *catalog) UpdateIntentTransitionProgress(ctx context.Context, checkout, id string, state storage.IntentTransitionState, detail string, at int64) error {
	if err := nativeCatalogIDs(checkout, id); err != nil {
		return err
	}
	if err := validateNativeTransitionState(state); err != nil {
		return err
	}
	if err := nativeCatalogText(detail); err != nil {
		return err
	}
	return c.changeRecords(ctx, "update intent transition progress", func(m *catalogManifest) error {
		t, found, err := nativeCatalogRead[storage.IntentTransition](*m, nativeCatalogKey("transition", checkout))
		if err != nil {
			return err
		}
		if !found || t.TransitionID != id {
			return nativeCatalogStale("intent transition changed")
		}
		t.State, t.LastError, t.LastProgress = state, detail, at
		return nativeCatalogPut(m, nativeCatalogKey("transition", checkout), t)
	})
}
func (c *catalog) CompleteIntentTransition(ctx context.Context, checkout, id string) error {
	if err := nativeCatalogIDs(checkout, id); err != nil {
		return err
	}
	return c.changeRecords(ctx, "complete intent transition", func(m *catalogManifest) error {
		t, found, err := nativeCatalogRead[storage.IntentTransition](*m, nativeCatalogKey("transition", checkout))
		if err != nil {
			return err
		}
		if !found || t.TransitionID != id {
			return nativeCatalogStale("intent transition changed")
		}
		delete(m.Records, nativeCatalogKey("transition", checkout))
		delete(m.Records, nativeCatalogKey("transition-id", id))
		row, _, err := nativeCatalogRead[storage.Checkout](*m, nativeCatalogKey("checkout", checkout))
		if err != nil {
			return err
		}
		if row.ActiveIntentTransitionID == id {
			row.ActiveIntentTransitionID = ""
			return nativeCatalogPut(m, nativeCatalogKey("checkout", checkout), row)
		}
		return nil
	})
}

func nativeOwnedNonPrimary(m catalogManifest, checkout, family, expected string) error {
	id, _, err := nativeCatalogRead[string](m, nativeCatalogKey("owner", checkout))
	if err != nil {
		return err
	}
	g, found, err := nativeCatalogRead[storage.DedicatedGraph](m, nativeCatalogKey("graph", id))
	if err != nil {
		return err
	}
	if !found || g.FamilyID != family {
		if expected == "" {
			return nil
		}
		return nativeCatalogStale("checkout no longer owns expected graph")
	}
	if g.GraphID != expected || g.IsPrimaryBase {
		return nativeCatalogStale("checkout graph ownership moved")
	}
	return nil
}
func nativeDemotionPrimary(m catalogManifest, family, graph, checkout, required string, epoch int64) error {
	g, found, err := nativeCatalogRead[storage.DedicatedGraph](m, nativeCatalogKey("graph", graph))
	if err != nil {
		return err
	}
	if !found || g.FamilyID != family {
		return nativeCatalogStale("primary graph missing or family changed")
	}
	f, _, err := nativeCatalogRead[storage.RepositoryFamily](m, nativeCatalogKey("family", family))
	if err != nil {
		return err
	}
	if !g.IsPrimaryBase || f.PrimaryEpoch != epoch {
		return nativeCatalogStale("primary graph or epoch moved")
	}
	if g.OwnerCheckoutID == checkout || g.State != required {
		return nativeCatalogStale("primary cannot serve checkout")
	}
	return nil
}
func nativeNoActiveIntents(m catalogManifest, checkout string) error {
	rows, err := nativeTrackingIntents(m, checkout)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.Active {
			return nativeCatalogStale("checkout gained an active tracking intent")
		}
	}
	return nil
}
func (c *catalog) AuthorizeUntrack(ctx context.Context, req storage.AuthorizeUntrackRequest) (storage.AuthorizeUntrackResult, error) {
	switch req.Plan {
	case storage.UntrackAuthorizationForget, storage.UntrackAuthorizationPrimaryClosure:
		return storage.AuthorizeUntrackResult{}, notBuiltFeature("cleanup", "AuthorizeUntrack")
	case storage.UntrackAuthorizationDemote:
		if req.OwnedGraphID != "" {
			return storage.AuthorizeUntrackResult{}, notBuiltFeature("cleanup", "AuthorizeUntrack")
		}
	default:
		return storage.AuthorizeUntrackResult{}, nativeCatalogInvalid("invalid untrack plan")
	}
	if err := nativeCatalogIDs(req.CheckoutID, req.Incarnation, req.FamilyID, req.PrimaryGraphID, req.RequiredPrimaryState); err != nil {
		return storage.AuthorizeUntrackResult{}, err
	}
	if err := nativeCatalogText(req.OwnedGraphID); err != nil {
		return storage.AuthorizeUntrackResult{}, err
	}
	if err := validateNativeRevocation(req.CheckoutID, req.RevocableKinds); err != nil {
		return storage.AuthorizeUntrackResult{}, err
	}
	if req.Cleanup != nil || req.Transition == nil {
		return storage.AuthorizeUntrackResult{}, nativeCatalogInvalid("demotion needs a transition and no cleanup")
	}
	if err := validateNativeIntentTransition(*req.Transition); err != nil {
		return storage.AuthorizeUntrackResult{}, err
	}
	if req.Transition.CheckoutID != req.CheckoutID || req.Transition.RequestedMode != storage.CheckoutModeAutomatic {
		return storage.AuthorizeUntrackResult{}, nativeCatalogInvalid("demotion transition does not match checkout")
	}
	var out storage.AuthorizeUntrackResult
	err := c.changeRecords(ctx, "authorize untrack", func(m *catalogManifest) error {
		row, err := nativeCheckoutGuard(*m, req.CheckoutID, req.Incarnation)
		if err != nil {
			return err
		}
		if row.FamilyID != req.FamilyID {
			return nativeCatalogStale("checkout family moved")
		}
		if err := nativeOwnedNonPrimary(*m, req.CheckoutID, req.FamilyID, req.OwnedGraphID); err != nil {
			return err
		}
		if err := nativeDemotionPrimary(*m, req.FamilyID, req.PrimaryGraphID, req.CheckoutID, req.RequiredPrimaryState, req.ExpectedPrimaryEpoch); err != nil {
			return err
		}
		standing, found, err := nativeCatalogRead[storage.IntentTransition](*m, nativeCatalogKey("transition", req.CheckoutID))
		if err != nil {
			return err
		}
		if found {
			if standing.Cause != req.Transition.Cause || standing.RequestedMode != req.Transition.RequestedMode {
				return storage.ErrCatalogIntentTransitionActive
			}
			if err := nativeNoActiveIntents(*m, req.CheckoutID); err != nil {
				return err
			}
			out.Transition, out.Existing = &standing, true
			return nil
		}
		if row.State != storage.CheckoutStateReady || row.DesiredMode != storage.CheckoutModeDedicated || row.EffectiveMode != storage.CheckoutModeDedicated || row.ActiveIntentTransitionID != "" {
			return nativeCatalogStale("checkout is not a free ready dedicated checkout")
		}
		candidates, blocked, err := nativeIntentPreflight(*m, req.CheckoutID, req.RevocableKinds)
		if err != nil {
			return err
		}
		if len(blocked) != 0 {
			out.Blocked = blocked
			return nil
		}
		out.Revoked, err = revokeNativeIntents(m, candidates, req.RevokedAt)
		if err != nil {
			return err
		}
		if err := insertNativeIntentTransition(m, row, *req.Transition); err != nil {
			return err
		}
		transition := *req.Transition
		out.Transition = &transition
		return nil
	})
	if err != nil {
		return storage.AuthorizeUntrackResult{}, err
	}
	return out, nil
}
func (c *catalog) CommitAuthorizedDemotion(ctx context.Context, req storage.CommitAuthorizedDemotionRequest) error {
	if req.Cleanup != nil {
		return notBuiltFeature("cleanup", "CommitAuthorizedDemotion")
	}
	if err := nativeCatalogIDs(req.CheckoutID, req.Incarnation, req.FamilyID, req.TransitionID, req.PrimaryGraphID, req.RequiredPrimaryState); err != nil {
		return err
	}
	if err := nativeCatalogText(req.OwnedGraphID); err != nil {
		return err
	}
	return c.changeRecords(ctx, "commit authorized demotion", func(m *catalogManifest) error {
		row, err := nativeCheckoutGuard(*m, req.CheckoutID, req.Incarnation)
		if err != nil {
			return err
		}
		if row.FamilyID != req.FamilyID || row.ActiveIntentTransitionID != req.TransitionID {
			return nativeCatalogStale("demotion authorization moved")
		}
		transition, found, err := nativeCatalogRead[storage.IntentTransition](*m, nativeCatalogKey("transition", req.CheckoutID))
		if err != nil {
			return err
		}
		if !found || transition.TransitionID != req.TransitionID || transition.RequestedMode != storage.CheckoutModeAutomatic {
			return nativeCatalogStale("demotion transition changed")
		}
		if err := nativeOwnedNonPrimary(*m, req.CheckoutID, req.FamilyID, req.OwnedGraphID); err != nil {
			return err
		}
		if err := nativeDemotionPrimary(*m, req.FamilyID, req.PrimaryGraphID, req.CheckoutID, req.RequiredPrimaryState, req.ExpectedPrimaryEpoch); err != nil {
			return err
		}
		if err := nativeNoActiveIntents(*m, req.CheckoutID); err != nil {
			return err
		}
		row.State, row.DesiredMode, row.EffectiveMode = req.State, storage.CheckoutModeAutomatic, storage.CheckoutModeAutomatic
		row.LastSeen, row.LastError = req.LastSeen, ""
		if err := validateNativeCheckout(row); err != nil {
			return err
		}
		return nativeCatalogPut(m, nativeCatalogKey("checkout", req.CheckoutID), row)
	})
}
