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

const contractWorkLimit = 32768

var errContractWorkLimit = fail(resourceCap, "contract work", versionRef{}, errors.New("contract work read limit exceeded"))

var (
	_ graph.ContractInputStateReader       = (*store)(nil)
	_ graph.ContractInputStateCohortReader = (*store)(nil)
	_ graph.ContractWorkReader             = (*store)(nil)
	_ graph.PendingContractWorkReader      = (*store)(nil)
	_ graph.ContractStateStore             = (*store)(nil)
)

// A semantic refusal aborts an indexed batch without turning an ordinary CAS
// conflict into a durable private-write failure. Native I/O failures still do.
type rejectedWrite struct{ error }

func (e *rejectedWrite) Unwrap() error { return e.error }

func (s *store) contractWrite(ctx context.Context, rows []graph.ContractBoundaryReceipt, window contractCoreWindow, visit func(*baseWrite) error) error {
	if err := contextError(ctx, "write contracts", versionRef{}); err != nil {
		return err
	}
	return s.write(s.contractBatch(ctx, rows, window, visit))
}
func (s *store) contractBatch(ctx context.Context, rows []graph.ContractBoundaryReceipt, window contractCoreWindow, visit func(*baseWrite) error) func(*baseWrite) error {
	return func(w *baseWrite) error {
		w.finishWrite = s.beginContractReceiptWrites(rows, window)
		err := visit(w)
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			if errors.Is(err, storage.ErrCatalogStaleGuard) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return &rejectedWrite{err}
			}
			return err
		}
		return nil
	}
}
func validateContractInput(state graph.ContractInputState) error {
	if state.InputVersion == "" || state.InputFingerprint == "" {
		return fmt.Errorf("%w: empty contract input identity", storage.ErrCatalogInvalidValue)
	}
	return nil
}
func sameContractInput(a, b graph.ContractInputState) bool {
	return a.RepoPrefix == b.RepoPrefix && a.CheckoutID == b.CheckoutID && a.InputVersion == b.InputVersion && a.InputFingerprint == b.InputFingerprint
}
func contractInput(r baseRows, repo, actor string) (graph.ContractInputState, bool, error) {
	state, found, err := sidecarValue[graph.ContractInputState](r, sidecarKey(contractInputNS, repo, actor))
	if !found {
		state = graph.ContractInputState{RepoPrefix: repo, CheckoutID: actor}
	}
	if err == nil && found {
		err = validateContractInput(state)
		if err == nil && (state.RepoPrefix != repo || state.CheckoutID != actor) {
			err = invalid("contract input namespace mismatch")
		}
	}
	return state, found, err
}
func (s *store) ContractInputStateContext(ctx context.Context, repo, actor string) (state graph.ContractInputState, found bool, err error) {
	err = s.readContext(ctx, func(r baseRows) error { state, found, err = contractInput(r, repo, actor); return err })
	if err != nil {
		state = graph.ContractInputState{}
		found = false
	}
	return
}
func (s *store) ContractInputStatesForRepoContext(ctx context.Context, repo string) (out []graph.ContractInputState, err error) {
	err = s.readContext(ctx, func(r baseRows) error {
		return scanSidecars[graph.ContractInputState](r, sidecarKey(contractInputNS, repo), func(parts []string, row graph.ContractInputState) (bool, error) {
			if len(parts) != 2 || row.RepoPrefix != repo || row.CheckoutID != parts[1] {
				return false, invalid("contract input namespace mismatch")
			}
			if err := validateContractInput(row); err != nil {
				return false, err
			}
			out = append(out, row)
			if len(out) > contractWorkLimit {
				return false, errContractWorkLimit
			}
			return true, ctx.Err()
		})
	})
	if err != nil {
		out = nil
	}
	return
}
func validateContractWork(work []graph.ContractWork) error {
	if len(work) > contractWorkLimit {
		return errContractWorkLimit
	}
	seen := make(map[string]bool, len(work))
	for _, row := range work {
		if row.Token == "" || row.OriginGeneration < 0 || row.FilePath == "" || row.InputVersion == "" || row.InputFingerprint == "" || seen[row.Token] || (row.State != graph.ContractWorkPending && row.State != graph.ContractWorkComplete) {
			return fmt.Errorf("%w: invalid contract work row", storage.ErrCatalogInvalidValue)
		}
		seen[row.Token] = true
	}
	return nil
}
func setContractWork(w *baseWrite, work []graph.ContractWork) error {
	if err := validateContractWork(work); err != nil {
		return err
	}
	for _, row := range work {
		key := sidecarKey(contractWorkNS, row.Token)
		old, found, err := sidecarValue[graph.ContractWork](w.baseRows, key)
		if err != nil {
			return err
		}
		if found {
			next := row
			next.State = old.State
			equal, err := contractValuesEqual(next, old)
			if err != nil {
				return err
			}
			if !equal || old.State == graph.ContractWorkComplete && row.State != graph.ContractWorkComplete {
				return &rejectedWrite{fmt.Errorf("%w: contract work token identity changed or acknowledgment withdrawn", storage.ErrCatalogInvalidValue)}
			}
		}
		if err = putSidecar(w, key, row); err != nil {
			return err
		}
		if err = putSidecar(w, sidecarKey(contractWorkScopeNS, row.RepoPrefix, row.CheckoutID, row.Token), row.Token); err != nil {
			return err
		}
	}
	return nil
}
func (s *store) SetContractWork(ctx context.Context, work []graph.ContractWork) error {
	if err := validateContractWork(work); err != nil {
		return err
	}
	return s.contractWrite(ctx, nil, contractCoreWindowKept, func(w *baseWrite) error { return setContractWork(w, work) })
}
func (s *store) ContractWorkContext(ctx context.Context) (out []graph.ContractWork, err error) {
	err = s.readContext(ctx, func(r baseRows) error {
		return scanSidecars[graph.ContractWork](r, sidecarKey(contractWorkNS), func(parts []string, row graph.ContractWork) (bool, error) {
			if len(parts) != 1 || parts[0] != row.Token {
				return false, invalid("contract work identity mismatch")
			}
			if err := validateContractWork([]graph.ContractWork{row}); err != nil {
				return false, err
			}
			out = append(out, row)
			if len(out) > contractWorkLimit {
				return false, errContractWorkLimit
			}
			return true, ctx.Err()
		})
	})
	if err != nil {
		out = nil
	}
	return
}
func (s *store) ContractWorkForScopeContext(ctx context.Context, repo, actor string) ([]graph.ContractWork, error) {
	return s.contractWorkForScope(ctx, repo, actor, "")
}
func (s *store) PendingContractWorkForScopeContext(ctx context.Context, repo, actor string) ([]graph.ContractWork, error) {
	return s.contractWorkForScope(ctx, repo, actor, graph.ContractWorkPending)
}
func (s *store) contractWorkForScope(ctx context.Context, repo, actor string, state graph.ContractWorkState) (out []graph.ContractWork, err error) {
	err = s.readContext(ctx, func(r baseRows) error {
		return scanSidecars[string](r, sidecarKey(contractWorkScopeNS, repo, actor), func(parts []string, token string) (bool, error) {
			if len(parts) != 3 || parts[2] != token {
				return false, invalid("contract work reference mismatch")
			}
			row, found, e := sidecarValue[graph.ContractWork](r, sidecarKey(contractWorkNS, token))
			if e != nil {
				return false, e
			}
			if !found || row.Token != token || row.RepoPrefix != repo || row.CheckoutID != actor {
				return false, invalid("dangling contract work reference")
			}
			if e = validateContractWork([]graph.ContractWork{row}); e != nil {
				return false, e
			}
			if state != "" && row.State != state {
				return true, ctx.Err()
			}
			out = append(out, row)
			if len(out) > contractWorkLimit {
				return false, errContractWorkLimit
			}
			return true, ctx.Err()
		})
	})
	if err != nil {
		out = nil
	}
	return
}
func setContractInput(w *baseWrite, expected *graph.ContractInputState, next graph.ContractInputState, work []graph.ContractWork) error {
	old, found, err := contractInput(w.baseRows, next.RepoPrefix, next.CheckoutID)
	if err != nil {
		return err
	}
	if expected == nil {
		if found {
			return storage.ErrCatalogStaleGuard
		}
	} else if !found || old.Accepted != expected.Accepted || !sameContractInput(old, *expected) {
		return storage.ErrCatalogStaleGuard
	}
	next.PreviousInputVersion, next.PreviousInputFingerprint = old.PreviousInputVersion, old.PreviousInputFingerprint
	if history := w.publishedInputs; found && history != nil && (*history)[contractLogicalKey(old)] {
		next.PreviousInputVersion, next.PreviousInputFingerprint = old.InputVersion, old.InputFingerprint
	}
	if err = setContractWork(w, work); err != nil {
		return err
	}
	return putSidecar(w, sidecarKey(contractInputNS, next.RepoPrefix, next.CheckoutID), next)
}
func validateContractInputWrite(expected *graph.ContractInputState, next graph.ContractInputState, work []graph.ContractWork, receipts []graph.ContractBoundaryReceipt) error {
	if err := validateContractInput(next); err != nil {
		return err
	}
	if expected != nil && (expected.RepoPrefix != next.RepoPrefix || expected.CheckoutID != next.CheckoutID) {
		return storage.ErrCatalogInvalidValue
	}
	if err := validateContractWork(work); err != nil {
		return err
	}
	for _, row := range work {
		if row.RepoPrefix != next.RepoPrefix || row.CheckoutID != next.CheckoutID || row.State != graph.ContractWorkPending {
			return storage.ErrCatalogInvalidValue
		}
	}
	for _, row := range receipts {
		if row.RepoPrefix != next.RepoPrefix || row.CheckoutID != next.CheckoutID || row.Accepted != next.Accepted {
			return storage.ErrCatalogInvalidValue
		}
	}
	if err := validateContractReceipts(receipts); err != nil {
		return err
	}
	return nil
}
func (s *store) setContractInputs(ctx context.Context, expected *graph.ContractInputState, next graph.ContractInputState, work []graph.ContractWork, receipts []graph.ContractBoundaryReceipt) error {
	if err := validateContractInputWrite(expected, next, work, receipts); err != nil {
		return err
	}
	window := contractCoreWindowKept
	if !next.Accepted {
		window = contractCoreWindowOpened
	}
	return s.contractWrite(ctx, receipts, window, func(w *baseWrite) error {
		if err := setContractInput(w, expected, next, work); err != nil {
			return err
		}
		return setContractReceipts(w, receipts)
	})
}
func (s *store) SetContractInputStateWithWorkContext(ctx context.Context, expected *graph.ContractInputState, next graph.ContractInputState, work []graph.ContractWork) error {
	if !s.fullBase {
		return storage.ErrCatalogInvalidValue
	}
	next.Accepted = true
	return s.setContractInputs(ctx, expected, next, work, nil)
}
func (s *store) SetContractInputStateWithWorkAndReceiptsContext(ctx context.Context, expected *graph.ContractInputState, next graph.ContractInputState, work []graph.ContractWork, receipts []graph.ContractBoundaryReceipt) error {
	if !s.fullBase {
		return storage.ErrCatalogInvalidValue
	}
	next.Accepted = true
	return s.setContractInputs(ctx, expected, next, work, receipts)
}
func (s *store) BeginContractInputMutationContext(ctx context.Context, expected *graph.ContractInputState, next graph.ContractInputState, work []graph.ContractWork) error {
	return s.BeginContractInputMutationWithReceiptsContext(ctx, expected, next, work, nil)
}
func (s *store) BeginContractInputMutationWithReceiptsContext(ctx context.Context, expected *graph.ContractInputState, next graph.ContractInputState, work []graph.ContractWork, receipts []graph.ContractBoundaryReceipt) error {
	if s.fullBase {
		return storage.ErrCatalogInvalidValue
	}
	next.Accepted = false
	return s.setContractInputs(ctx, expected, next, work, receipts)
}
func acceptContractInput(w *baseWrite, expected graph.ContractInputState) error {
	old, found, err := contractInput(w.baseRows, expected.RepoPrefix, expected.CheckoutID)
	if err != nil {
		return err
	}
	if !found || old.Accepted || !sameContractInput(old, expected) {
		return storage.ErrCatalogStaleGuard
	}
	old.Accepted = true
	return putSidecar(w, sidecarKey(contractInputNS, old.RepoPrefix, old.CheckoutID), old)
}
func (s *store) AcceptContractInputMutationWithReceiptsContext(ctx context.Context, expected graph.ContractInputState, receipts []graph.ContractBoundaryReceipt) error {
	if s.fullBase {
		return storage.ErrCatalogInvalidValue
	}
	if err := validateContractInput(expected); err != nil {
		return err
	}
	for _, row := range receipts {
		if row.RepoPrefix != expected.RepoPrefix || row.CheckoutID != expected.CheckoutID {
			return storage.ErrCatalogInvalidValue
		}
	}
	if err := validateContractReceipts(receipts); err != nil {
		return err
	}
	return s.contractWrite(ctx, receipts, contractCoreWindowClosed, func(w *baseWrite) error {
		if err := acceptContractReceipts(w, receipts); err != nil {
			return err
		}
		return acceptContractInput(w, expected)
	})
}
func (s *store) AcceptContractInputMutationWithBaselineContext(ctx context.Context, expected graph.ContractInputState, baseline graph.ContractBoundaryReceiptBaseline) error {
	if s.fullBase || expected.Accepted || baseline.RepoPrefix != expected.RepoPrefix || baseline.CheckoutID != expected.CheckoutID || baseline.Version == "" || baseline.Fingerprint == "" {
		return storage.ErrCatalogInvalidValue
	}
	if err := validateContractInput(expected); err != nil {
		return err
	}
	return s.contractWrite(ctx, nil, contractCoreWindowKept, func(w *baseWrite) error {
		if err := acceptContractInput(w, expected); err != nil {
			return err
		}
		return putSidecar(w, sidecarKey(contractBaselineNS, baseline.RepoPrefix, baseline.CheckoutID), baseline)
	})
}
func (s *store) SetContractState(state graph.ContractState) error {
	return s.write(func(w *baseWrite) error { return putSidecar(w, sidecarKey(contractStateNS, state.RepoPrefix), state) })
}
func (s *store) GetContractState(repo string) (graph.ContractState, bool, error) {
	return s.GetContractStateContext(context.Background(), repo)
}
func (s *store) GetContractStateContext(ctx context.Context, repo string) (state graph.ContractState, found bool, err error) {
	state.RepoPrefix = repo
	err = s.readContext(ctx, func(r baseRows) error {
		var e error
		state, found, e = sidecarValue[graph.ContractState](r, sidecarKey(contractStateNS, repo))
		if !found {
			state.RepoPrefix = repo
		} else if e == nil && state.RepoPrefix != repo {
			return invalid("contract state namespace mismatch")
		}
		return e
	})
	if err != nil {
		state = graph.ContractState{}
		found = false
	}
	return
}
func validateSealedContractInputs(r baseRows, expected []graph.ContractInputState) error {
	var states []graph.ContractInputState
	err := scanSidecars[graph.ContractInputState](r, sidecarKey(contractInputNS), func(_ []string, row graph.ContractInputState) (bool, error) {
		if !row.Accepted {
			return false, fmt.Errorf("%w: contract inputs pending", storage.ErrPayloadGenerationIncomplete)
		}
		states = append(states, row)
		if len(states) > contractWorkLimit {
			return false, errContractWorkLimit
		}
		return true, nil
	})
	if err != nil {
		return err
	}
	if expected != nil && !slices.Equal(states, expected) {
		return fmt.Errorf("%w: captured contract inputs changed", storage.ErrPayloadInputChanged)
	}
	return nil
}

func contractValuesEqual(a, b any) (bool, error) {
	left, err := json.Marshal(a)
	if err != nil {
		return false, err
	}
	right, err := json.Marshal(b)
	return bytes.Equal(left, right), err
}
