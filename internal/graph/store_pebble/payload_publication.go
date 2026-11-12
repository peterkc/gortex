package store_pebble

import (
	"context"
	"errors"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

// Preparation owns no seal or publication permission. The native attempt and
// every input guard are checked again when Publish performs the effect.
type preparedGenerationPublication struct {
	owner      *catalog
	generation int64
}

var _ storage.PreparedPayloadPublication = (*preparedGenerationPublication)(nil)

func (s *store) PreparePayloadGenerationPublicationHandle(ctx context.Context, id int64) (storage.PreparedPayloadPublication, error) {
	if err := contextError(ctx, "prepare payload generation", versionRef{}); err != nil {
		return nil, err
	}
	if s.IsNilGenerationHandle() || s.catalog == nil || id <= 0 {
		return nil, storage.ErrCatalogInvalidValue
	}
	c := s.catalog
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check("prepare payload generation"); err != nil {
		return nil, err
	}
	if c.generations[id] == nil {
		return nil, storage.ErrCatalogNotFound
	}
	return &preparedGenerationPublication{owner: c, generation: id}, nil
}

func (s *store) PublishPayloadGeneration(ctx context.Context, id, publishedAt int64) error {
	p, err := s.PreparePayloadGenerationPublicationHandle(ctx, id)
	if err != nil {
		return err
	}
	return p.Publish(ctx, publishedAt)
}

func (s *store) PublishPayloadGenerationWithInputWitness(ctx context.Context, id, publishedAt int64, witness *storage.PayloadInputWitness) error {
	if witness == nil {
		return storage.ErrPayloadInputChanged
	}
	p, err := s.PreparePayloadGenerationPublicationHandle(ctx, id)
	if err != nil {
		return err
	}
	return p.(*preparedGenerationPublication).publish(ctx, publishedAt, witness)
}

func (p *preparedGenerationPublication) Publish(ctx context.Context, publishedAt int64) error {
	return p.publish(ctx, publishedAt, nil)
}

func (p *preparedGenerationPublication) publish(ctx context.Context, publishedAt int64, witness *storage.PayloadInputWitness) error {
	if err := contextError(ctx, "publish payload generation", versionRef{}); err != nil {
		return err
	}
	if p == nil || p.owner == nil || p.generation <= 0 || publishedAt < 0 {
		return storage.ErrCatalogInvalidValue
	}
	c := p.owner
	c.mu.Lock()
	if err := c.check("publish payload generation"); err != nil {
		c.mu.Unlock()
		return err
	}
	// A committed native generation is the durable result, even after restart
	// or a later change to the input captured by its original publication.
	if _, ready := c.manifest.SealedGenerations[p.generation]; ready {
		c.mu.Unlock()
		return nil
	}
	g := c.generations[p.generation]
	if g == nil {
		c.mu.Unlock()
		return storage.ErrCatalogNotFound
	}
	b := g.attempt
	if b == nil {
		c.mu.Unlock()
		return fail(staleOwner, "publish payload generation", g.record.Request.Inputs.Version, storage.ErrCatalogStaleGuard)
	}
	if err := c.checkClaim(b); err != nil {
		c.mu.Unlock()
		return err
	}
	candidate := b.result
	c.mu.Unlock()
	if candidate == nil {
		// A still-running producer is not failed storage. Refuse before S so the
		// producer can finish, while S still validates every required completion.
		err := b.payload.checkedRead(ctx, func(r baseRows) error { return b.payload.validateEffectiveProducers(r, nil) })
		if err != nil {
			return err
		}
		candidate, err = c.Seal(ctx, &baseBuild{Version: b.record.Request.Inputs.Version, Operation: b.record.Request.Operation, Store: b.payload, attempt: b})
		if err != nil {
			return err
		}
	}
	publication, err := c.prepare(ctx, candidate, publicationChanges{Routes: map[string]versionRef{}, Records: map[string]catalogRecord{}}, physicalPublication)
	if err != nil {
		return err
	}
	publication.(*preparedBasePublication).inputWitness = witness
	return publication.Publish(ctx, publishedAt)
}

// Caller holds the same owner gate as payload writes and the pointer effect.
func (s *store) validatePayloadWitness(ctx context.Context, witness *storage.PayloadInputWitness) error {
	if witness == nil {
		return nil
	}
	if witness.RevisionCount() == 0 {
		return storage.ErrPayloadInputChanged
	}
	inputs := make([]graph.ContractInputWitness, witness.RevisionCount())
	for i := range inputs {
		inputs[i].GenerationID = witness.Revision(i).GenerationID()
	}
	err := s.validateProjectionWitness(ctx, witness, inputs)
	if errors.Is(err, storage.ErrCatalogStaleGuard) {
		return errors.Join(storage.ErrPayloadInputChanged, err)
	}
	return err
}

func validateSettledProducers(r baseRows) error {
	return scanSidecars(r, sidecarKey(producerNS), func(_ []string, row storage.ProducerCompleteness) (bool, error) {
		if row.State == storage.ProducerStateBuilding {
			return false, storage.ErrPayloadGenerationIncomplete
		}
		return true, nil
	})
}
