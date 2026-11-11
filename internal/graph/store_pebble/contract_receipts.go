package store_pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

const contractReceiptPayloadLimit = 8 << 20
const contractReceiptKeyLimit = 4096

var errContractReceiptLimit = fail(resourceCap, "contract receipts", versionRef{}, errors.New("contract boundary receipt limit exceeded"))
var _ graph.ContractBoundaryReceiptReader = (*store)(nil)

func normalizeContractReceipt(row graph.ContractBoundaryReceipt) (graph.ContractBoundaryReceipt, error) {
	if row.FilePath == "" || row.Version == "" || row.Fingerprint == "" || row.SourceFingerprint == "" {
		return row, fmt.Errorf("%w: incomplete contract boundary receipt", storage.ErrCatalogInvalidValue)
	}
	if len(row.Payload) > contractReceiptPayloadLimit || len(row.LookupKeys)+len(row.ProducedKeys) > contractReceiptKeyLimit {
		return row, errContractReceiptLimit
	}
	row.Payload = bytes.Clone(row.Payload)
	for _, keys := range []*[]string{&row.LookupKeys, &row.ProducedKeys} {
		*keys = slices.Clone(*keys)
		slices.Sort(*keys)
		*keys = slices.Compact(*keys)
		for _, key := range *keys {
			if key == "" || len(key) > 8192 {
				return row, storage.ErrCatalogInvalidValue
			}
		}
	}
	return row, nil
}
func validateContractReceipts(rows []graph.ContractBoundaryReceipt) error {
	if len(rows) > contractWorkLimit {
		return errContractReceiptLimit
	}
	seen := map[string]bool{}
	for _, row := range rows {
		if _, err := normalizeContractReceipt(row); err != nil {
			return err
		}
		key := string(sidecarKey(contractReceiptNS, row.RepoPrefix, row.CheckoutID, row.FilePath))
		if seen[key] {
			return storage.ErrCatalogInvalidValue
		}
		seen[key] = true
	}
	return nil
}
func contractReceipt(r baseRows, repo, actor, file string) (*graph.ContractBoundaryReceipt, error) {
	raw, err := r.get(sidecarKey(contractReceiptNS, repo, actor, file))
	if err != nil || raw == nil {
		return nil, err
	}
	if len(raw) > 4*contractReceiptPayloadLimit {
		return nil, errContractReceiptLimit
	}
	var row graph.ContractBoundaryReceipt
	if err = json.Unmarshal(raw, &row); err != nil {
		return nil, err
	}
	if row.RepoPrefix != repo || row.CheckoutID != actor || row.FilePath != file {
		return nil, invalid("contract receipt identity mismatch")
	}
	normalized, err := normalizeContractReceipt(row)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(row.LookupKeys, normalized.LookupKeys) || !slices.Equal(row.ProducedKeys, normalized.ProducedKeys) {
		return nil, invalid("noncanonical contract receipt keys")
	}
	if row.Previous != nil {
		previous := row.Previous
		if previous.Previous != nil || !previous.Accepted || previous.RepoPrefix != repo || previous.CheckoutID != actor || previous.FilePath != file {
			return nil, invalid("contract predecessor identity mismatch")
		}
		if _, err = normalizeContractReceipt(*previous); err != nil {
			return nil, err
		}
	}
	return &row, nil
}
func contractBaseline(r baseRows, repo, actor string) (*graph.ContractBoundaryReceiptBaseline, error) {
	row, found, err := sidecarValue[graph.ContractBoundaryReceiptBaseline](r, sidecarKey(contractBaselineNS, repo, actor))
	if err != nil || !found {
		return nil, err
	}
	if row.RepoPrefix != repo || row.CheckoutID != actor || row.Version == "" || row.Fingerprint == "" {
		return nil, invalid("contract baseline identity mismatch")
	}
	return &row, nil
}
func (s *store) ContractBoundaryReceiptContext(ctx context.Context, repo, actor, file string) (out *graph.ContractBoundaryReceipt, known bool, err error) {
	err = s.readContext(ctx, func(r baseRows) error {
		var e error
		out, e = contractReceipt(r, repo, actor, file)
		if e != nil {
			return e
		}
		known = out != nil
		if !known {
			baseline, e := contractBaseline(r, repo, actor)
			known = baseline != nil
			return e
		}
		return nil
	})
	if err != nil {
		out = nil
		known = false
	}
	return
}
func (s *store) ContractBoundaryReceiptForVersionContext(ctx context.Context, repo, actor, file, version string) (out *graph.ContractBoundaryReceipt, known bool, err error) {
	if version == "" {
		return nil, false, storage.ErrCatalogInvalidValue
	}
	err = s.readContext(ctx, func(r baseRows) error {
		var e error
		out, e = contractReceipt(r, repo, actor, file)
		if e != nil {
			return e
		}
		if out != nil {
			if out.Version == version {
				known = true
			} else {
				out = nil
			}
			return nil
		}
		baseline, e := contractBaseline(r, repo, actor)
		known = baseline != nil && baseline.Version == version
		return e
	})
	if err != nil {
		out = nil
		known = false
	}
	return
}
func (s *store) ContractBoundaryReceiptBaselineContext(ctx context.Context, repo, actor string) (out *graph.ContractBoundaryReceiptBaseline, err error) {
	err = s.readContext(ctx, func(r baseRows) error { var e error; out, e = contractBaseline(r, repo, actor); return e })
	if err != nil {
		out = nil
	}
	return
}
func (s *store) SetContractBoundaryReceiptBaselineContext(ctx context.Context, row graph.ContractBoundaryReceiptBaseline) error {
	if row.Version == "" || row.Fingerprint == "" {
		return storage.ErrCatalogInvalidValue
	}
	return s.contractWrite(ctx, nil, contractCoreWindowKept, func(w *baseWrite) error {
		return putSidecar(w, sidecarKey(contractBaselineNS, row.RepoPrefix, row.CheckoutID), row)
	})
}
func clearContractReceiptKeys(w *baseWrite, repo, actor, file string) error {
	return scanSidecars[bool](w.baseRows, sidecarKey(contractReceiptOwnerNS, repo, actor, file), func(parts []string, _ bool) (bool, error) {
		if len(parts) != 5 {
			return false, invalid("invalid contract receipt membership")
		}
		if err := w.b.Delete(sidecarKey(contractReceiptKeyNS, parts[3], parts[4], repo, actor, file), nil); err != nil {
			return false, err
		}
		return true, w.b.Delete(sidecarKey(contractReceiptOwnerNS, parts...), nil)
	})
}
func setContractReceipts(w *baseWrite, rows []graph.ContractBoundaryReceipt) error {
	if err := validateContractReceipts(rows); err != nil {
		return err
	}
	for _, input := range rows {
		row, err := normalizeContractReceipt(input)
		if err != nil {
			return err
		}
		old, err := contractReceipt(w.baseRows, row.RepoPrefix, row.CheckoutID, row.FilePath)
		if err != nil {
			return err
		}
		row.Previous = nil
		if old != nil {
			if old.Accepted {
				old.Previous = nil
				row.Previous = old
			} else {
				row.Previous = old.Previous
			}
		}
		if row.Accepted {
			row.Previous = nil
			if err = clearContractReceiptKeys(w, row.RepoPrefix, row.CheckoutID, row.FilePath); err != nil {
				return err
			}
		}
		raw, err := json.Marshal(row)
		if err != nil {
			return err
		}
		if len(raw) > 4*contractReceiptPayloadLimit {
			return &rejectedWrite{errContractReceiptLimit}
		}
		if err = w.b.Set(sidecarKey(contractReceiptNS, row.RepoPrefix, row.CheckoutID, row.FilePath), raw, nil); err != nil {
			return err
		}
		stamp := storage.ContractBoundaryReceiptStamp{FilePath: row.FilePath, Fingerprint: row.Fingerprint, SourceFingerprint: row.SourceFingerprint, Accepted: row.Accepted}
		if err = putSidecar(w, sidecarKey(contractReceiptStampNS, row.RepoPrefix, row.CheckoutID, row.FilePath), stamp); err != nil {
			return err
		}
		for _, group := range []struct {
			kind string
			keys []string
		}{{"lookup", row.LookupKeys}, {"produced", row.ProducedKeys}} {
			for _, key := range group.keys {
				if err = putSidecar(w, sidecarKey(contractReceiptKeyNS, group.kind, key, row.RepoPrefix, row.CheckoutID, row.FilePath), true); err != nil {
					return err
				}
				if err = putSidecar(w, sidecarKey(contractReceiptOwnerNS, row.RepoPrefix, row.CheckoutID, row.FilePath, group.kind, key), true); err != nil {
					return err
				}
			}
		}
		count, keyBytes, unknown := 0, 0, 0
		err = scanSidecars[bool](w.baseRows, sidecarKey(contractReceiptOwnerNS, row.RepoPrefix, row.CheckoutID, row.FilePath), func(parts []string, _ bool) (bool, error) {
			if len(parts) != 5 {
				return false, invalid("invalid contract receipt membership")
			}
			count++
			keyBytes += len(parts[0]) + len(parts[1]) + len(parts[2]) + len(parts[4])
			if parts[3] == "lookup" && parts[4] == graph.ContractBoundaryUnknownMembershipKey {
				unknown++
			}
			if unknown > 1 || count-unknown > contractReceiptKeyLimit || count > contractReceiptKeyLimit+1 || keyBytes > 4*contractReceiptPayloadLimit {
				return false, &rejectedWrite{errContractReceiptLimit}
			}
			return true, nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
func (s *store) SetContractBoundaryReceiptsContext(ctx context.Context, rows []graph.ContractBoundaryReceipt) error {
	if err := validateContractReceipts(rows); err != nil {
		return err
	}
	for _, row := range rows {
		if !s.fullBase && row.Accepted {
			return fmt.Errorf("%w: primary receipt needs staged acceptance", storage.ErrCatalogInvalidValue)
		}
	}
	return s.contractWrite(ctx, rows, contractCoreWindowOpened, func(w *baseWrite) error { return setContractReceipts(w, rows) })
}
func acceptContractReceipts(w *baseWrite, expected []graph.ContractBoundaryReceipt) error {
	if err := validateContractReceipts(expected); err != nil {
		return err
	}
	accepted := make([]graph.ContractBoundaryReceipt, 0, len(expected))
	for _, capture := range expected {
		row, err := contractReceipt(w.baseRows, capture.RepoPrefix, capture.CheckoutID, capture.FilePath)
		if err != nil {
			return err
		}
		if row == nil {
			return storage.ErrCatalogStaleGuard
		}
		normalized, err := normalizeContractReceipt(capture)
		if err != nil {
			return err
		}
		normalized.Previous = row.Previous
		equal, err := contractValuesEqual(normalized, *row)
		if err != nil {
			return err
		}
		if row.Accepted || capture.Accepted || !equal {
			return storage.ErrCatalogStaleGuard
		}
		row.Accepted = true
		accepted = append(accepted, *row)
	}
	return setContractReceipts(w, accepted)
}
func (s *store) AcceptContractBoundaryReceiptsContext(ctx context.Context, expected []graph.ContractBoundaryReceipt) error {
	if err := validateContractReceipts(expected); err != nil {
		return err
	}
	return s.contractWrite(ctx, expected, contractCoreWindowClosed, func(w *baseWrite) error { return acceptContractReceipts(w, expected) })
}
func (s *store) ContractBoundaryReceiptsForPathsContext(ctx context.Context, repo, actor string, paths []string) (out map[string]*graph.ContractBoundaryReceipt, err error) {
	if len(paths) > 64 {
		return nil, errContractReceiptLimit
	}
	out = make(map[string]*graph.ContractBoundaryReceipt, len(paths))
	for _, path := range paths {
		if path == "" {
			return nil, storage.ErrCatalogInvalidValue
		}
		out[path] = nil
	}
	err = s.readContext(ctx, func(r baseRows) error {
		total := 0
		for path := range out {
			row, e := contractReceipt(r, repo, actor, path)
			if e != nil {
				return e
			}
			out[path] = row
			if row != nil {
				raw, e := json.Marshal(row)
				if e != nil {
					return e
				}
				total += len(raw)
				if total > 4*contractReceiptPayloadLimit {
					return errContractReceiptLimit
				}
			}
		}
		return nil
	})
	if err != nil {
		out = nil
	}
	return
}
func (s *store) ContractBoundaryReceiptsForLookupKeysContext(ctx context.Context, keys []string, limit int) ([]graph.ContractBoundaryReceipt, error) {
	return s.contractReceiptsForKeys(ctx, "lookup", keys, limit)
}
func (s *store) ContractBoundaryReceiptsForProducedKeysContext(ctx context.Context, keys []string, limit int) ([]graph.ContractBoundaryReceipt, error) {
	return s.contractReceiptsForKeys(ctx, "produced", keys, limit)
}
func (s *store) contractReceiptsForKeys(ctx context.Context, kind string, keys []string, limit int) (out []graph.ContractBoundaryReceipt, err error) {
	keys = slices.Clone(keys)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	ordinary := len(keys)
	if kind == "lookup" && slices.Contains(keys, graph.ContractBoundaryUnknownMembershipKey) {
		ordinary--
	}
	if ordinary > contractReceiptKeyLimit || len(keys) > contractReceiptKeyLimit+1 {
		return nil, errContractReceiptLimit
	}
	for _, key := range keys {
		if key == "" || len(key) > 8192 {
			return nil, storage.ErrCatalogInvalidValue
		}
	}
	if limit <= 0 || limit > contractWorkLimit {
		limit = contractWorkLimit
	}
	err = s.readContext(ctx, func(r baseRows) error {
		seen := map[string]bool{}
		total := 0
		for _, key := range keys {
			err := scanSidecars[bool](r, sidecarKey(contractReceiptKeyNS, kind, key), func(parts []string, present bool) (bool, error) {
				if len(parts) != 5 || !present {
					return false, invalid("invalid contract key reference")
				}
				owner := string(sidecarKey(contractReceiptNS, parts[2:]...))
				if seen[owner] {
					return true, nil
				}
				row, e := contractReceipt(r, parts[2], parts[3], parts[4])
				if e != nil {
					return false, e
				}
				if row == nil {
					return false, invalid("dangling contract key reference")
				}
				raw, e := json.Marshal(row)
				if e != nil {
					return false, e
				}
				total += len(raw)
				if len(out) >= limit || total > 4*contractReceiptPayloadLimit {
					return false, errContractReceiptLimit
				}
				seen[owner] = true
				out = append(out, *row)
				return true, ctx.Err()
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		out = nil
	}
	return
}
func (s *store) ContractBoundaryReceiptStampsContext(ctx context.Context, repo, actor string, paths []string) (out map[string]storage.ContractBoundaryReceiptStamp, err error) {
	out = map[string]storage.ContractBoundaryReceiptStamp{}
	err = s.readContext(ctx, func(r baseRows) error {
		if paths != nil {
			for _, path := range paths {
				row, found, e := sidecarValue[storage.ContractBoundaryReceiptStamp](r, sidecarKey(contractReceiptStampNS, repo, actor, path))
				if e != nil {
					return e
				}
				if found {
					if row.FilePath != path {
						return invalid("contract stamp path mismatch")
					}
					out[path] = row
				}
			}
			return nil
		}
		return scanSidecars[storage.ContractBoundaryReceiptStamp](r, sidecarKey(contractReceiptStampNS, repo, actor), func(parts []string, row storage.ContractBoundaryReceiptStamp) (bool, error) {
			if len(parts) != 3 || row.FilePath != parts[2] {
				return false, invalid("contract stamp path mismatch")
			}
			out[row.FilePath] = row
			return true, ctx.Err()
		})
	})
	if err != nil {
		out = nil
	}
	return
}
