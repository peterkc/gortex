package indexer

import (
	"context"
	"os"
	"runtime/metrics"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestRebuildD160Emitter(t *testing.T) {
	witness := store_pebble.Witness{Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2}, Profile: store_pebble.FullProfile}
	core, logs := observer.New(zap.InfoLevel)

	t.Setenv("GORTEX_REBUILD_D160", "")
	ctx := context.WithValue(t.Context(), struct{ name string }{"sentinel"}, true)
	require.Same(t, ctx, withRebuildD160(ctx, witness), "off must not install an observer or alter context")
	require.Empty(t, logs.All())

	t.Setenv("GORTEX_REBUILD_D160", "1")
	ctx = withRebuildD160(ctx, witness)
	e := rebuildD160FromContext(ctx)
	require.NotNil(t, e)
	e.core = core
	e.part3 = func() rebuildD160Charge { return rebuildD160Charge{Used: 10, Peak: 17, Cap: 128} }
	e.sample(rebuildD160Part3Overlap, nil)
	cut := store_pebble.ContractsSealCut{Name: "exit", UsedBytes: 5, PeakBytes: 64, CapBytes: 128, Receipt: &store_pebble.ContractsSealReceipt{}}
	e.read = func([]metrics.Sample) {} // KindBad, not a uint64 zero measurement.
	e.sample("part4-exit", &cut)

	rows := logs.FilterMessage("rebuild D160 heap cut").All()
	require.Len(t, rows, 2)
	valid := rows[0].ContextMap()
	require.Equal(t, "part3-registry-router-view-overlap", valid["cut"])
	require.Equal(t, uint64(1), valid["seq"])
	require.EqualValues(t, os.Getpid(), valid["worker_pid"])
	require.Equal(t, "0100000000000000000000000000000000000000000000000000000000000000", valid["witness_input"])
	require.Equal(t, "0200000000000000000000000000000000000000000000000000000000000000", valid["witness_recipe"])
	require.Equal(t, string(witness.Profile), valid["profile"])
	require.Positive(t, valid["heap_objects_bytes"])
	require.NotContains(t, valid, "sample_error")
	require.NotContains(t, valid["stages"], "part4")

	invalid := rows[1].ContextMap()
	require.Equal(t, "part4-exit", invalid["cut"])
	require.Equal(t, uint64(2), invalid["seq"])
	require.Equal(t, "invalid_metric_kind", invalid["sample_error"])
	require.NotContains(t, invalid, "heap_objects_bytes")
	require.Contains(t, invalid["stages"], "part3")
	require.Contains(t, invalid["stages"], "part4")
	require.Contains(t, invalid, "contracts_sst")
}
