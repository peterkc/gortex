package store_pebble

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

// RestartContractFullRootCensusContext resets only the receipt evidence of a
// live, unpublished dedicated full root. Old work remains owed. The input CAS,
// new work and evidence reset share one native payload batch.
func (s *store) RestartContractFullRootCensusContext(ctx context.Context, expected, next graph.ContractInputState, work []graph.ContractWork) error {
	if ctx == nil || s.IsNilGenerationHandle() || s.catalog == nil || s.ViewGeneration() <= 0 ||
		!expected.Accepted || !next.Accepted || expected.CheckoutID == "" || expected.InputVersion != next.InputVersion {
		return storage.ErrCatalogInvalidValue
	}
	if err := validateContractInput(expected); err != nil {
		return err
	}
	if err := validateContractInputWrite(&expected, next, work, nil); err != nil {
		return err
	}
	if err := contextError(ctx, "restart contract census", versionRef{}); err != nil {
		return err
	}
	// Catalog transitions and payload writes use this same order. Holding both
	// excludes claim replacement and recovery until the payload effect commits.
	s.identity.writeMu.Lock()
	defer s.identity.writeMu.Unlock()
	c := s.catalog
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check("restart contract census"); err != nil {
		return err
	}
	id := s.ViewGeneration()
	g, found, err := nativeCatalogRead[storage.ViewGeneration](c.manifest, nativeGenerationKey(id))
	if err != nil {
		return err
	}
	if !found || g.State != storage.ViewGenerationBuilding ||
		g.CheckoutID != expected.CheckoutID || g.LayerID != "" || g.LowerViewFingerprint != "" {
		return nativeCatalogStale("census requires an unpublished dedicated full root")
	}
	p, found, err := nativeCatalogRead[storage.DedicatedBasePublication](c.manifest, nativeCatalogKey("publication", g.GraphID))
	if err != nil {
		return err
	}
	if !found || p.AttemptState != "building" || p.Claim.GenerationID != id || p.Desire.Authority.RepoPrefix != expected.RepoPrefix {
		return nativeCatalogStale("census dedicated claim changed")
	}
	if _, _, err := nativeCurrentPublication(c.manifest, p.Desire); err != nil {
		return err
	}
	if _, err := c.validateNativeClaimCandidate(c.manifest, p.Claim, true); err != nil {
		return err
	}
	return s.writeLocked(s.contractBatch(ctx, nil, contractCoreWindowKept, func(w *baseWrite) error {
		if err := setContractInput(w, &expected, next, work); err != nil {
			return err
		}
		if err := scanSidecars[graph.ContractBoundaryReceipt](w.baseRows, sidecarKey(contractReceiptNS, expected.RepoPrefix, expected.CheckoutID), func(parts []string, row graph.ContractBoundaryReceipt) (bool, error) {
			if len(parts) != 3 || row.RepoPrefix != expected.RepoPrefix || row.CheckoutID != expected.CheckoutID || row.FilePath != parts[2] {
				return false, invalid("contract receipt identity mismatch")
			}
			return true, clearContractReceiptKeys(w, row.RepoPrefix, row.CheckoutID, row.FilePath)
		}); err != nil {
			return err
		}
		for _, ns := range []byte{contractReceiptNS, contractReceiptStampNS, contractBaselineNS} {
			if err := deleteSidecarPrefix(w, sidecarKey(ns, expected.RepoPrefix, expected.CheckoutID)); err != nil {
				return err
			}
		}
		return nil
	}))
}
