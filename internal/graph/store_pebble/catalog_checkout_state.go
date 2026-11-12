package store_pebble

import (
	"cmp"
	"context"
	"fmt"
	"reflect"
	"slices"

	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/storage"
)

// Both fixed-policy indexes survive a host case-policy change without rewriting
// checkout roots. Values are sorted checkout IDs; paths remain lexical only.
func nativeCheckoutRootKey(root string, folded bool) string {
	kind := "root-exact"
	if folded {
		kind = "root-folded"
	}
	return nativeCatalogKey(kind, pathkey.IdentityKeyForCase(root, folded))
}

func changeNativeCheckoutRoot(m *catalogManifest, checkoutID, root string, add bool) error {
	for _, folded := range []bool{false, true} {
		key := nativeCheckoutRootKey(root, folded)
		ids, _, err := nativeCatalogRead[[]string](*m, key)
		if err != nil {
			return err
		}
		ids = slices.DeleteFunc(ids, func(id string) bool { return id == checkoutID })
		if add {
			ids = append(ids, checkoutID)
		}
		if len(ids) == 0 {
			delete(m.Records, key)
			continue
		}
		slices.Sort(ids)
		if err := nativeCatalogPut(m, key, ids); err != nil {
			return err
		}
	}
	return nil
}

func (c *catalog) CheckoutsByRootPaths(ctx context.Context, roots []string) ([]storage.Checkout, error) {
	if len(roots) == 0 {
		return nil, nil
	}
	if err := contextError(ctx, "checkouts by root", versionRef{}); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check("checkouts by root"); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []storage.Checkout
	for i, root := range roots {
		if i%256 == 0 {
			if err := contextError(ctx, "checkouts by root", versionRef{}); err != nil {
				return nil, err
			}
		}
		ids, _, err := nativeCatalogRead[[]string](c.manifest, nativeCheckoutRootKey(root, pathkey.CaseInsensitivePaths))
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if seen[id] {
				continue
			}
			row, _, err := nativeCatalogRead[storage.Checkout](c.manifest, nativeCatalogKey("checkout", id))
			if err != nil {
				return nil, err
			}
			seen[id] = true
			out = append(out, row)
		}
	}
	slices.SortFunc(out, func(a, b storage.Checkout) int {
		return cmp.Or(cmp.Compare(a.FamilyID, b.FamilyID), cmp.Compare(a.AdminName, b.AdminName), cmp.Compare(a.Incarnation, b.Incarnation))
	})
	return out, nil
}

func validateNativePathEvidence(e storage.CheckoutPathEvidence) error {
	if err := nativeCatalogIDs(e.CheckoutID); err != nil {
		return err
	}
	return nativeCatalogText(e.RootPathIdentity, e.RootVolumeKind, e.RootVolumeToken, e.NearestExistingAncestorPath, e.AncestorVolumeKind, e.AncestorVolumeToken, e.CommonDirVolumeKind, e.CommonDirVolumeToken)
}
func (c *catalog) GetCheckoutPathEvidence(ctx context.Context, id string) (storage.CheckoutPathEvidence, bool, error) {
	return nativeCatalogGet[storage.CheckoutPathEvidence](ctx, c, nativeCatalogKey("path-evidence", id))
}
func (c *catalog) UpsertCheckoutPathEvidence(ctx context.Context, e storage.CheckoutPathEvidence) error {
	if err := validateNativePathEvidence(e); err != nil {
		return err
	}
	return c.changeRecords(ctx, "upsert checkout path evidence", func(m *catalogManifest) error {
		if _, found := m.Records[nativeCatalogKey("checkout", e.CheckoutID)]; !found {
			return nativeCatalogInvalid("path evidence checkout missing")
		}
		return nativeCatalogPut(m, nativeCatalogKey("path-evidence", e.CheckoutID), e)
	})
}
func nativeCheckoutGuard(m catalogManifest, id, incarnation string) (storage.Checkout, error) {
	row, found, err := nativeCatalogRead[storage.Checkout](m, nativeCatalogKey("checkout", id))
	if err != nil {
		return storage.Checkout{}, err
	}
	if !found || row.Incarnation != incarnation {
		return storage.Checkout{}, nativeCatalogStale("checkout incarnation changed")
	}
	return row, nil
}
func (c *catalog) UpdateCheckoutState(ctx context.Context, req storage.UpdateCheckoutStateRequest) error {
	if err := nativeCatalogIDs(req.CheckoutID, req.Incarnation); err != nil {
		return err
	}
	return c.changeRecords(ctx, "update checkout state", func(m *catalogManifest) error {
		row, err := nativeCheckoutGuard(*m, req.CheckoutID, req.Incarnation)
		if err != nil {
			return err
		}
		row.State, row.DesiredMode, row.EffectiveMode = req.State, req.DesiredMode, req.EffectiveMode
		row.LastSeen, row.LastError = req.LastSeen, req.LastError
		if err := validateNativeCheckout(row); err != nil {
			return err
		}
		return nativeCatalogPut(m, nativeCatalogKey("checkout", row.CheckoutID), row)
	})
}
func (c *catalog) UpdateCheckoutRecoveryState(ctx context.Context, id, incarnation string, expected, next storage.CheckoutState, detail string, now int64) error {
	return c.changeRecords(ctx, "update checkout recovery", func(m *catalogManifest) error {
		row, err := nativeCheckoutGuard(*m, id, incarnation)
		if err != nil {
			return err
		}
		if row.State != expected || row.ActiveIntentTransitionID != "" {
			return nativeCatalogStale("checkout recovery state or transition changed")
		}
		row.State, row.LastError, row.LastSeen = next, detail, max(row.LastSeen, now)
		if err := validateNativeCheckout(row); err != nil {
			return err
		}
		return nativeCatalogPut(m, nativeCatalogKey("checkout", id), row)
	})
}

// Observation fences are process-local, like SQLite's ledger. The durable
// checkout clock and adopted generation seed them after restart. c.mu owns them.
type nativeObservationKey struct{ checkout, incarnation string }
type nativeObservationFence struct {
	floor, stored, refused, headEpoch int64
	behind                            int
	position                          uint64
}
type nativeCheckoutObservations struct {
	next   uint64
	fences map[nativeObservationKey]*nativeObservationFence
}

func nativeAdoptedHeadEpoch(m catalogManifest, row storage.Checkout) (int64, error) {
	if row.HeadTree == "" {
		return 0, nil
	}
	graphID, _, err := nativeCatalogRead[string](m, nativeCatalogKey("owner", row.CheckoutID))
	if err != nil {
		return 0, err
	}
	graph, _, err := nativeCatalogRead[storage.DedicatedGraph](m, nativeCatalogKey("graph", graphID))
	if err != nil {
		return 0, err
	}
	generation, _, err := nativeCatalogRead[storage.ViewGeneration](m, nativeGenerationKey(graph.ActiveGenerationID))
	if err != nil {
		return 0, err
	}
	if generation.TreeOID != row.HeadTree {
		return 0, nil
	}
	return generation.CreatedAt, nil
}

func (l *nativeCheckoutObservations) admit(m catalogManifest, row storage.Checkout, req storage.UpdateCheckoutObservationRequest) (bool, error) {
	if l.fences == nil {
		l.fences = map[nativeObservationKey]*nativeObservationFence{}
	}
	key := nativeObservationKey{row.CheckoutID, row.Incarnation}
	fence, known := l.fences[key]
	if !known || row.LastSeen > fence.stored {
		epoch, err := nativeAdoptedHeadEpoch(m, row)
		if err != nil {
			return false, err
		}
		if !known {
			fence = &nativeObservationFence{}
			l.fences[key] = fence
		}
		fence.floor, fence.behind, fence.refused = row.LastSeen, 0, 0
		fence.headEpoch = max(fence.headEpoch, epoch)
	}
	fence.stored = row.LastSeen
	headStated := req.HeadRef != row.HeadRef || req.HeadCommit != row.HeadCommit || req.HeadTree != row.HeadTree
	headAdmitted := !headStated || fence.headEpoch == 0 || req.LastSeen == 0 || req.LastSeen >= fence.headEpoch
	if req.LastSeen != 0 && req.LastSeen < fence.floor && !(fence.behind >= 2 && req.LastSeen >= fence.refused) {
		fence.behind++
		if fence.refused == 0 || req.LastSeen < fence.refused {
			fence.refused = req.LastSeen
		}
		return false, fmt.Errorf("%w: checkout %s sample at clock %d is behind clock %d", storage.ErrCatalogObservationFenced, row.CheckoutID, req.LastSeen, fence.floor)
	}
	if req.LastSeen != 0 {
		fence.floor, fence.behind, fence.refused = req.LastSeen, 0, 0
	}
	if headAdmitted && headStated {
		fence.headEpoch = 0
	}
	l.next++
	fence.position = l.next
	if len(l.fences) > 4096 {
		cut := l.next - 2048
		for old, entry := range l.fences {
			if entry.position < cut {
				delete(l.fences, old)
			}
		}
	}
	return headAdmitted, nil
}

func (c *catalog) UpdateCheckoutObservation(ctx context.Context, req storage.UpdateCheckoutObservationRequest) error {
	if err := nativeCatalogIDs(req.CheckoutID, req.Incarnation); err != nil {
		return err
	}
	return c.changeRecords(ctx, "update checkout observation", func(m *catalogManifest) error {
		row, err := nativeCheckoutGuard(*m, req.CheckoutID, req.Incarnation)
		if err != nil {
			return err
		}
		next := row
		next.State, next.RootPath, next.GitDir, next.Locked, next.Prunable = req.State, req.RootPath, req.GitDir, req.Locked, req.Prunable
		next.LastAccessible, next.UnavailableSince, next.AvailabilityDeadline = req.LastAccessible, req.UnavailableSince, req.AvailabilityDeadline
		next.RemovalDetectedAt, next.RemovalDeadline, next.RemovalEvidence = req.RemovalDetectedAt, req.RemovalDeadline, req.RemovalEvidence
		next.LastSeen, next.LastError = max(row.LastSeen, req.LastSeen), req.LastError
		next.HeadRef, next.HeadCommit, next.HeadTree = req.HeadRef, req.HeadCommit, req.HeadTree
		if err := validateNativeCheckout(next); err != nil {
			return err
		}
		admitted, err := c.observations.admit(*m, row, req)
		if err != nil {
			return err
		}
		if !admitted {
			next.HeadRef, next.HeadCommit, next.HeadTree = row.HeadRef, row.HeadCommit, row.HeadTree
			fence := c.observations.fences[nativeObservationKey{row.CheckoutID, row.Incarnation}]
			trace := fmt.Sprintf("head-write-refused: sample at clock %d kept the head published at clock %d (tree %q)", req.LastSeen, fence.headEpoch, row.HeadTree)
			if next.LastError == "" {
				next.LastError = trace
			} else {
				next.LastError += "; " + trace
			}
		}
		if row.RootPath != next.RootPath {
			if err := changeNativeCheckoutRoot(m, row.CheckoutID, row.RootPath, false); err != nil {
				return err
			}
			if err := changeNativeCheckoutRoot(m, row.CheckoutID, next.RootPath, true); err != nil {
				return err
			}
		}
		return nativeCatalogPut(m, nativeCatalogKey("checkout", row.CheckoutID), next)
	})
}

func validateNativeCheckoutRoots(m catalogManifest, roots map[string][]string) error {
	for key, expected := range roots {
		slices.Sort(expected)
		actual, found, err := nativeCatalogRead[[]string](m, key)
		if err != nil {
			return err
		}
		if !found || !reflect.DeepEqual(actual, expected) {
			return nativeCatalogInvalid("checkout root index mismatch")
		}
	}
	return nil
}
