package store_pebble

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestW3K3PublicationRead(t *testing.T) {
	ctx := t.Context()
	worker, head, files, _, _, _, _ := relationsStageFixture(t, FullProfile)
	relations, err := worker.PrepareRelations(ctx, t.TempDir(), files, nil)
	require.NoError(t, err)
	base, err := worker.RetainRelations(ctx, files, relations)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, relations)
	require.NoError(t, err)
	old := stageRead(t, head)
	_, err = old.W3K3PublicationCoverage(ctx)
	require.ErrorContains(t, err, "exact checked held census")
	before, err := old.W3K3PinnedWitness()
	require.NoError(t, err)
	_, err = W3K3PublicationRead(ctx, old, old, before)
	require.ErrorContains(t, err, "terminal witness")
	contract := testContractRow()
	stage, err := worker.PrepareContracts(ctx, t.TempDir(), base,
		contractBatches(RebuildContractBatch{Nodes: []*graph.Node{contract}}), ContractCoverage{})
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, stage)
	require.NoError(t, err)
	derived, err := PrepareDeferredDerived(t.TempDir(), stage)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, derived)
	require.NoError(t, err)
	docs, err := worker.PrepareSearch(ctx, t.TempDir(), derived.Witness, derived.Incarnation, func(*graph.Node) (string, bool) {
		return "", false
	})
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, docs)
	require.NoError(t, err)
	current := stageRead(t, head)
	_, err = W3K3PublicationRead(ctx, current, current, before)
	require.ErrorContains(t, err, "pinned Relations witness changed")
	row, err := W3K3PublicationRead(ctx, old, current, before)
	require.NoError(t, err)
	require.Equal(t, row["old_before"], row["old_after"])
	require.Equal(t, map[string]string{"requested": "Contracts", "available": "Relations", "kind": "ErrStagePending"}, row["old_pending"])
	require.Equal(t, map[string]any{"state": "built", "rows": [][3]any{{"N", contract.ID, contract}}}, row["contracts"])
	hits := row["search"].(map[string]any)["rows"].([][3]any)
	require.Len(t, hits, 5)
	for _, query := range hits {
		require.Equal(t, [][2]any{}, query[2])
	}
}
