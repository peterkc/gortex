package store_pebble

import (
	"context"
	"encoding/json"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

type carriedContractReceipt struct {
	row     graph.ContractBoundaryReceipt
	members [][2]string
}

func (s *store) captureContractReceiptSources(ctx context.Context, sources []graph.ContractBoundaryReceiptSource) ([]carriedContractReceipt, error) {
	if !s.fullBase || s.catalog == nil || s.ViewGeneration() <= 0 {
		return nil, storage.ErrCatalogInvalidValue
	}
	if len(sources) > contractWorkLimit {
		return nil, errContractReceiptLimit
	}
	out := make([]carriedContractReceipt, 0, len(sources))
	seen := map[string]bool{}
	for _, source := range sources {
		if source.GenerationID < 0 || source.GenerationID == s.ViewGeneration() {
			return nil, storage.ErrCatalogInvalidValue
		}
		capture, err := normalizeContractReceipt(source.Receipt)
		if err != nil {
			return nil, err
		}
		handle, err := s.contractReadyGeneration(source.GenerationID)
		if err != nil {
			return nil, err
		}
		var carried carriedContractReceipt
		err = handle.readContext(ctx, func(r baseRows) error {
			row, err := contractReceipt(r, capture.RepoPrefix, capture.CheckoutID, capture.FilePath)
			if err != nil {
				return err
			}
			if row == nil {
				return storage.ErrCatalogStaleGuard
			}
			equal, err := contractValuesEqual(capture, *row)
			if err != nil {
				return err
			}
			if !equal {
				return storage.ErrCatalogStaleGuard
			}
			carried.row = *row
			return scanSidecars[bool](r, sidecarKey(contractReceiptOwnerNS, row.RepoPrefix, row.CheckoutID, row.FilePath), func(parts []string, present bool) (bool, error) {
				if len(parts) != 5 || !present {
					return false, invalid("invalid carried receipt membership")
				}
				carried.members = append(carried.members, [2]string{parts[3], parts[4]})
				return true, ctx.Err()
			})
		})
		if err != nil {
			return nil, err
		}
		oldActor := carried.row.CheckoutID
		retag := func(row *graph.ContractBoundaryReceipt) {
			row.CheckoutID = source.TargetCheckoutID
			row.Carried = true
			row.CarriedFromGeneration = source.GenerationID
			row.CarriedFromCheckoutID = oldActor
		}
		retag(&carried.row)
		if carried.row.Previous != nil {
			previous := *carried.row.Previous
			retag(&previous)
			carried.row.Previous = &previous
		}
		key := string(sidecarKey(contractReceiptNS, carried.row.RepoPrefix, carried.row.CheckoutID, carried.row.FilePath))
		if seen[key] {
			return nil, storage.ErrCatalogInvalidValue
		}
		seen[key] = true
		out = append(out, carried)
	}
	return out, nil
}
func carryContractReceipts(w *baseWrite, sources []carriedContractReceipt) error {
	for _, source := range sources {
		row := source.row
		key := sidecarKey(contractReceiptNS, row.RepoPrefix, row.CheckoutID, row.FilePath)
		old, err := w.get(key)
		if err != nil {
			return err
		}
		if old != nil {
			return &rejectedWrite{storage.ErrCatalogStaleGuard}
		}
		raw, err := json.Marshal(row)
		if err != nil {
			return err
		}
		if len(raw) > 4*contractReceiptPayloadLimit {
			return &rejectedWrite{errContractReceiptLimit}
		}
		if err = w.b.Set(key, raw, nil); err != nil {
			return err
		}
		stamp := storage.ContractBoundaryReceiptStamp{FilePath: row.FilePath, Fingerprint: row.Fingerprint, SourceFingerprint: row.SourceFingerprint, Accepted: row.Accepted}
		if err = putSidecar(w, sidecarKey(contractReceiptStampNS, row.RepoPrefix, row.CheckoutID, row.FilePath), stamp); err != nil {
			return err
		}
		for _, member := range source.members {
			if err = putSidecar(w, sidecarKey(contractReceiptOwnerNS, row.RepoPrefix, row.CheckoutID, row.FilePath, member[0], member[1]), true); err != nil {
				return err
			}
			if err = putSidecar(w, sidecarKey(contractReceiptKeyNS, member[0], member[1], row.RepoPrefix, row.CheckoutID, row.FilePath), true); err != nil {
				return err
			}
		}
	}
	return nil
}
func (s *store) SetContractBoundaryReceiptsWithSourcesContext(ctx context.Context, rows []graph.ContractBoundaryReceipt, sources []graph.ContractBoundaryReceiptSource) error {
	return s.writeContractSources(ctx, rows, sources, nil)
}
func (s *store) SetContractInputStateWithWorkReceiptsAndSourcesContext(ctx context.Context, expected *graph.ContractInputState, next graph.ContractInputState, work []graph.ContractWork, rows []graph.ContractBoundaryReceipt, sources []graph.ContractBoundaryReceiptSource) error {
	next.Accepted = true
	if err := validateContractInputWrite(expected, next, work, rows); err != nil {
		return err
	}
	for _, source := range sources {
		if source.Receipt.RepoPrefix != next.RepoPrefix || source.TargetCheckoutID != next.CheckoutID {
			return storage.ErrCatalogInvalidValue
		}
	}
	return s.writeContractSources(ctx, rows, sources, func(w *baseWrite) error { return setContractInput(w, expected, next, work) })
}
func (s *store) writeContractSources(ctx context.Context, rows []graph.ContractBoundaryReceipt, sources []graph.ContractBoundaryReceiptSource, finish func(*baseWrite) error) error {
	if err := contextError(ctx, "carry contract receipts", versionRef{}); err != nil {
		return err
	}
	if err := validateContractReceipts(rows); err != nil {
		return err
	}
	s.identity.writeMu.Lock()
	defer s.identity.writeMu.Unlock()
	carried, err := s.captureContractReceiptSources(ctx, sources)
	if err != nil {
		return err
	}
	observed := make([]graph.ContractBoundaryReceipt, 0, len(rows)+len(carried))
	observed = append(observed, rows...)
	for _, source := range carried {
		observed = append(observed, source.row)
	}
	return s.writeLocked(s.contractBatch(ctx, observed, contractCoreWindowKept, func(w *baseWrite) error {
		if err := carryContractReceipts(w, carried); err != nil {
			return err
		}
		if err := setContractReceipts(w, rows); err != nil {
			return err
		}
		if finish != nil {
			return finish(w)
		}
		return nil
	}))
}
