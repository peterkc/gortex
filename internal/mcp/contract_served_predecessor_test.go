package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
)

// Given a predecessor cohort whose owner moved since, when the served
// predecessor is opened, then it is refused with ErrContractProjectionStale
// and its cohort and leases are released; the unchecked open still succeeds.
// With the owner present it opens with the registry already loaded.
func TestOpenServedPredecessorBindingRefusesMovedOwner(t *testing.T) {
	for _, present := range []bool{false, true} {
		t.Run(map[bool]string{false: "moved", true: "present"}[present], func(t *testing.T) {
			f, proof := predecessorWithOwner(t, present)
			releases := 0
			fake := &contractRuntimeFake{t: t}
			fake.acquire = func(_ context.Context, _ indexer.ContractActor) (*indexer.ContractPublishedCohort, func(), error) {
				return proof, func() { releases++ }, nil
			}
			f.srv.SetContractAnalysisRuntime(fake.runtime())
			repos := []string{"b", "repo"}
			actor := indexer.NewContractActor("", repos)
			binding, _, err := f.srv.openServedPredecessorBinding(t.Context(), nil, "", repos, actor, 0)
			if present {
				require.NoError(t, err)
				defer binding.close()
				require.True(t, binding.registryDone)
				require.NoError(t, binding.registryErr)
				require.NotEmpty(t, binding.registry.All())
				return
			}
			require.ErrorIs(t, err, graph.ErrContractProjectionStale)
			require.Nil(t, binding)
			require.Equal(t, 1, releases)
			for _, target := range proof.Targets {
				require.False(t, f.srv.materializer.Leases.InUse(target.PayloadGeneration))
			}
			unchecked, _, err := f.srv.openContractPredecessorBinding(t.Context(), nil, "", repos, actor)
			require.NoError(t, err, "the unchecked open keeps today's behavior")
			unchecked.close()
		})
	}
}
