package store_pebble

import (
	"context"
	"sync"

	"github.com/zzet/gortex/internal/storage"
)

type payloadBuildFlightState struct {
	done chan struct{}
	err  error
}

type payloadBuildFlight struct {
	owner      *catalog
	generation int64
	state      *payloadBuildFlightState
	leader     bool
	once       sync.Once
}

var _ storage.PayloadBuildFlightHandle = (*payloadBuildFlight)(nil)

func (s *store) JoinPayloadBuildFlightHandle(ctx context.Context, id int64, _ bool) (storage.PayloadBuildFlightHandle, bool, bool, error) {
	if err := contextError(ctx, "join payload build", versionRef{}); err != nil {
		return nil, false, false, err
	}
	if s.IsNilGenerationHandle() || s.catalog == nil || id <= 0 {
		return nil, false, false, storage.ErrCatalogInvalidValue
	}
	c := s.catalog
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check("join payload build"); err != nil {
		return nil, false, false, err
	}
	if state := c.flights[id]; state != nil {
		return &payloadBuildFlight{owner: c, generation: id, state: state}, false, false, nil
	}
	if _, ready := c.manifest.SealedGenerations[id]; ready {
		return nil, false, true, nil
	}
	g := c.generations[id]
	if g == nil {
		return nil, false, false, storage.ErrCatalogNotFound
	}
	if g.attempt == nil {
		return nil, false, false, fail(staleOwner, "join payload build", g.record.Request.Inputs.Version, storage.ErrCatalogStaleGuard)
	}
	if err := c.checkClaim(g.attempt); err != nil {
		return nil, false, false, err
	}
	if state := g.attempt.state.Load(); state != building && state != sealed {
		return nil, false, false, storage.ErrPayloadGenerationIncomplete
	}
	state := &payloadBuildFlightState{done: make(chan struct{})}
	if c.flights == nil {
		c.flights = make(map[int64]*payloadBuildFlightState)
	}
	c.flights[id] = state
	return &payloadBuildFlight{owner: c, generation: id, state: state, leader: true}, true, false, nil
}

func (f *payloadBuildFlight) Wait(ctx context.Context) error {
	if err := contextError(ctx, "wait payload build", versionRef{}); err != nil {
		return err
	}
	if f == nil || f.state == nil {
		return storage.ErrCatalogInvalidValue
	}
	select {
	case <-f.state.done:
		return f.state.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *payloadBuildFlight) Complete(err error) {
	if f == nil || f.owner == nil || f.state == nil || !f.leader {
		return
	}
	f.once.Do(func() {
		f.owner.mu.Lock()
		defer f.owner.mu.Unlock()
		f.state.err = err
		close(f.state.done)
		delete(f.owner.flights, f.generation)
	})
}

func (s *store) PayloadBuildFlightActive(id int64) bool {
	if s.IsNilGenerationHandle() || s.catalog == nil || id <= 0 {
		return false
	}
	s.catalog.mu.Lock()
	defer s.catalog.mu.Unlock()
	return s.catalog.flights[id] != nil
}
