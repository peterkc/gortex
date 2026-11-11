package store_pebble

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

// This authority belongs to one preparation, not the physical generation.
// Ordinary borrowed/managed derivations deliberately do not copy it.
type contractPublicationSource struct {
	expected  graph.ContractInputState
	witnesses []graph.ContractInputWitness
}

func (s *store) CaptureContractPublicationSourceStore(ctx context.Context, expected graph.ContractInputState, witnesses []graph.ContractInputWitness) (graph.Store, error) {
	if err := contextError(ctx, "capture contract source", versionRef{}); err != nil {
		return nil, err
	}
	if s.IsNilGenerationHandle() || s.catalog == nil {
		return nil, storage.ErrCatalogInvalidValue
	}
	s.identity.writeMu.Lock()
	defer s.identity.writeMu.Unlock()
	if err := s.validateContractSelection(ctx, expected, witnesses); err != nil {
		if errors.Is(err, storage.ErrCatalogStaleGuard) {
			return nil, fmt.Errorf("%w: publication capture: %w", graph.ErrContractProjectionStale, err)
		}
		return nil, err
	}
	return &store{baseCore: s.baseCore, borrowed: true, contractSource: &contractPublicationSource{expected: expected, witnesses: slices.Clone(witnesses)}}, nil
}

// Full bases have exactly one positive selected source. Sparse parent chains
// remain the delta action's job; a sibling is never an implicit ancestor.
func (s *store) validateContractSelection(ctx context.Context, expected graph.ContractInputState, witnesses []graph.ContractInputWitness) error {
	if err := validateContractWitnessShape(witnesses); err != nil {
		return err
	}
	logical, err := graph.ComposeContractInputState(expected.RepoPrefix, expected.CheckoutID, witnesses)
	if err != nil {
		return err
	}
	if !expected.Accepted || logical != expected {
		return storage.ErrCatalogStaleGuard
	}
	covered := s.ViewGeneration() == 0
	for _, witness := range witnesses {
		if witness.GenerationID > 0 && witness.GenerationID != s.ViewGeneration() {
			return storage.ErrCatalogStaleGuard
		}
		if witness.GenerationID == s.ViewGeneration() && witness.State.RepoPrefix == expected.RepoPrefix {
			covered = true
		}
	}
	if !covered {
		return storage.ErrCatalogStaleGuard
	}
	return s.validateContractWitnesses(ctx, witnesses)
}

func validateContractWitnessShape(witnesses []graph.ContractInputWitness) error {
	if len(witnesses) == 0 || len(witnesses) > 1024 {
		return graph.ErrContractInputVector
	}
	type slot struct {
		generation  int64
		repo, actor string
	}
	seen := make(map[slot]bool, len(witnesses))
	for _, witness := range witnesses {
		key := slot{witness.GenerationID, witness.State.RepoPrefix, witness.State.CheckoutID}
		if key.generation < 0 || seen[key] {
			return graph.ErrContractInputVector
		}
		seen[key] = true
		if witness.Found {
			if err := validateContractInput(witness.State); err != nil {
				return err
			}
		} else if witness.State != (graph.ContractInputState{RepoPrefix: key.repo, CheckoutID: key.actor}) {
			return graph.ErrContractInputVector
		}
	}
	return nil
}

// Caller holds the store-wide native write gate. All exact physical rows,
// including absence and companion repositories, are compared without mixing writes.
func (s *store) validateContractWitnesses(ctx context.Context, witnesses []graph.ContractInputWitness) error {
	for _, witness := range witnesses {
		handle, err := s.contractReadyGeneration(witness.GenerationID)
		if err != nil {
			return err
		}
		actual, found, err := handle.ContractInputStateContext(ctx, witness.State.RepoPrefix, witness.State.CheckoutID)
		if err != nil {
			return err
		}
		if found != witness.Found || actual != witness.State {
			return storage.ErrCatalogStaleGuard
		}
	}
	return nil
}
func (s *store) contractReadyGeneration(id int64) (*store, error) {
	c := s.catalog
	if c == nil {
		return nil, storage.ErrCatalogInvalidValue
	}
	c.mu.Lock()
	if err := c.check("contract source"); err != nil {
		c.mu.Unlock()
		return nil, err
	}
	_, ready := c.manifest.SealedGenerations[id]
	c.mu.Unlock()
	if id < 0 || id > 0 && !ready {
		return nil, storage.ErrCatalogStaleGuard
	}
	handle, err := s.generationStore(id)
	if err != nil {
		return nil, err
	}
	if handle == nil {
		return nil, storage.ErrCatalogStaleGuard
	}
	return handle, nil
}

func (s *store) CapturePayloadInputWitness(ctx context.Context, ids []int64) (*storage.PayloadInputWitness, error) {
	if err := contextError(ctx, "capture payload inputs", versionRef{}); err != nil {
		return nil, err
	}
	if s.IsNilGenerationHandle() || s.catalog == nil || len(ids) == 0 {
		return nil, storage.ErrCatalogInvalidValue
	}
	ids = slices.Clone(ids)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	s.identity.writeMu.Lock()
	defer s.identity.writeMu.Unlock()
	rows := make([]storage.PayloadInputWitnessRevision, 0, len(ids))
	for _, id := range ids {
		handle, err := s.contractReadyGeneration(id)
		if err != nil {
			return nil, err
		}
		state := ""
		if id > 0 {
			state = "ready"
		}
		// One conservative physical clock includes every owned input namespace.
		rows = append(rows, storage.NewPayloadInputWitnessRevision(id, handle.generation.revision.Load(), 0, 0, state))
	}
	return storage.NewPayloadInputWitness(s.identity.id, 0, rows), nil
}
func (s *store) validateProjectionWitness(ctx context.Context, witness *storage.PayloadInputWitness, inputs []graph.ContractInputWitness) error {
	if witness == nil {
		return nil
	} // legacy callers have no projection-clock claim
	if !witness.MatchesSource(s.identity.id) || witness.AdminRevision() != 0 {
		return storage.ErrPayloadInputChanged
	}
	selected := make(map[int64]bool)
	for _, input := range inputs {
		selected[input.GenerationID] = true
	}
	if len(selected) != witness.RevisionCount() {
		return storage.ErrPayloadInputChanged
	}
	for i := 0; i < witness.RevisionCount(); i++ {
		id, revision, constants, bindings, state := witness.Revision(i).Values()
		if !selected[id] {
			return storage.ErrPayloadInputChanged
		}
		handle, err := s.contractReadyGeneration(id)
		if err != nil {
			return err
		}
		actualState := ""
		if id > 0 {
			actualState = "ready"
		}
		if state != actualState || revision != handle.generation.revision.Load() || constants != 0 || bindings != 0 {
			return storage.ErrPayloadInputChanged
		}
	}
	return ctx.Err()
}
