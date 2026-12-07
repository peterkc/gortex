package indexer

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime/metrics"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestRebuildMemoryRefusalKeepsPriorHead(t *testing.T) {
	ctx := t.Context()
	const file = "sample.go"
	body := []byte("package p\nfunc Work() {}\n")
	build := func(ctx context.Context, id string, earlyBytes uint64, send func(store_pebble.StageTables) error) error {
		root, src := rebuildInputFixture(t)
		lease := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, file), body, 0o600))
		input, _, err := readRebuildInput(ctx, src, file, "go", 1024)
		require.NoError(t, err)
		inputs := []rebuildInput{input}
		inputRoot, err := rebuildInputRoot(inputs)
		require.NoError(t, err)
		raw, err := hex.DecodeString(inputRoot)
		require.NoError(t, err)
		sidecar, err := writeRebuildInputSidecar(ctx, lease, func(emit func(rebuildSidecarRow) error) error {
			if err := emit(rebuildSidecarRow{Kind: rebuildNamespaceRegularFact, Path: []byte(file)}); err != nil {
				return err
			}
			if err := emit(rebuildSidecarRow{Kind: rebuildNamespaceCloseExactFact, Path: []byte(".")}); err != nil {
				return err
			}
			return emit(rebuildGoManifestSidecarRow(rebuildGoManifest{Path: "go.mod"}))
		})
		require.NoError(t, err)
		cfg := config.Default().Index
		off := false
		cfg.Coverage.Modules.Enabled, cfg.Coverage.Clones.Enabled = &off, &off
		cfg.FrameworkSynthesizers = &[]string{}
		req := rebuildBuildRequest{
			Root: root, ParseDir: t.TempDir(), ParseLimit: 1 << 20, Incarnation: rebuildTestIncarnation,
			BaseRecipe: store_pebble.HeadDigest{1}, ProvidersOff: true, Recipes: map[string]rebuildDigest{"go": {1}},
			Policy: freezeRebuildParsePolicy(root, cfg), Bounds: rebuildTransformBounds{CaptureBytes: 1024, FileBytes: 1024},
			Witness: store_pebble.Witness{
				Stage: store_pebble.StageManifest, Profile: store_pebble.FullProfile, Input: store_pebble.HeadDigest(raw),
				FrozenInputs: store_pebble.HeadDigest(sidecar), PlatformCatalogRevision: graph.PlatformCatalogRevision,
			},
		}
		req.Witness.Recipe = req.projectRecipe(cfg.Coverage.ClonesThreshold())
		idx := New(graph.New(), parser.NewRegistry(), cfg, zap.NewNop())
		t.Cleanup(idx.Close)
		idx.SetRootPath(root)
		idx.installRebuildParsePolicy(req.Policy)
		base, facts, err := idx.extractPreparedRebuildFileWithContractFacts(ctx, file, languages.NewGoExtractor(), body, body)
		require.NoError(t, err)
		facts.Records = append(facts.Records, contracts.Contract{
			ID: id, Type: contracts.ContractEnv, Role: contracts.RoleConsumer, FilePath: file,
			Meta: map[string]any{"var": id[5:]},
		})
		payload, err := store_pebble.EncodeContractParseFacts(base, facts)
		require.NoError(t, err)
		store := rebuildParseStore{dir: req.ParseDir, limit: req.ParseLimit}
		require.NoError(t, store.write(input.parseKey(idx.rebuildExtractorRecipe(req.Recipes["go"], input)), payload))
		require.NoError(t, writeRebuildBuildRequest(ctx, lease, req, cfg, inputs))
		return buildRebuildStages(ctx, earlyBytes, lease, zap.NewNop(), store_pebble.OpenBuild, rebuildTestLinkOptions(t), send)
	}
	open := func() *store_pebble.Head {
		head, err := store_pebble.OpenHead(t.TempDir(), rebuildTestIncarnation, store_pebble.FullProfile)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, head.Close()) })
		return head
	}
	save := func(head *store_pebble.Head, id string) []byte {
		snap := head.OpenSnapshot()
		defer func() { require.NoError(t, snap.Close()) }()
		var ids []string
		for n := range snap.NodesByKind(graph.KindContract) {
			ids = append(ids, n.ID)
		}
		require.Equal(t, []string{id}, ids, "read the saved Contract node, not just the stage offer")
		n := snap.GetNode(id)
		require.NotNil(t, n)
		require.Equal(t, file, n.FilePath)
		data, err := json.Marshal(n)
		require.NoError(t, err)
		return data
	}
	prior := open()
	publish := func(head *store_pebble.Head) func(store_pebble.StageTables) error {
		return func(tables store_pebble.StageTables) error {
			_, err := head.PublishStage(ctx, tables)
			return err
		}
	}
	require.NoError(t, build(ctx, "env::PRIOR", rebuildEarlyInventoryBytes, publish(prior)))
	want, wantLocal, err := prior.ReconcilePublication(nil)
	require.NoError(t, err)
	require.Equal(t, store_pebble.StageSearch, want.Stage)
	priorBytes := save(prior, "env::PRIOR")

	positive := open()
	observed, emitter, logs := watchRebuildEarlyBudget(t, ctx)
	var sealBorrowed bool
	observed = store_pebble.WithContractsSealObserver(observed, func(c store_pebble.ContractsSealCut) {
		if c.Name == "exit" {
			require.NotNil(t, emitter.part3)
			part3 := emitter.part3()
			// A one-record survivor holds one map and vector, not the registry.
			const idBytes = 128 + 8*34 + len("env::REPLACEMENT") + len(file) + 2*16 + 16
			require.EqualValues(t, idBytes, part3.Used)
			require.Less(t, part3.Used, part3.Peak)
			sealBorrowed = true
		}
	})
	var contractsOffered bool
	require.NoError(t, build(observed, "env::REPLACEMENT", rebuildEarlyInventoryBytes, func(tables store_pebble.StageTables) error {
		if tables.Witness.Stage == store_pebble.StageContracts {
			require.Nil(t, emitter.part3, "release before offering Contracts")
			assertEarlyBudgetExit(t, logs, true)
			contractsOffered = true
		}
		return publish(positive)(tables)
	}))
	require.True(t, contractsOffered)
	require.True(t, sealBorrowed)
	require.NotEqual(t, priorBytes, save(positive, "env::REPLACEMENT"))
	assertEarlyBudgetExit(t, logs, true)
	require.Nil(t, emitter.part3)

	candidate := open()
	var offered []store_pebble.Stage
	refusedCtx, _, refusedLogs := watchRebuildEarlyBudget(t, ctx)
	err = build(refusedCtx, "env::REPLACEMENT", 1, func(tables store_pebble.StageTables) error {
		offered = append(offered, tables.Witness.Stage)
		return publish(candidate)(tables)
	})
	require.ErrorIs(t, err, errRebuildContractIDs)
	require.Equal(t, []store_pebble.Stage{store_pebble.StageManifest, store_pebble.StageFileGraph}, offered)
	var reply, acks bytes.Buffer
	require.NoError(t, writeRebuildBuildReply(&reply, buildRefusal(err)))
	err = receiveRebuildStages(ctx, t.TempDir(), rebuildBuildRequest{}, &reply, &acks,
		func(context.Context, store_pebble.StageTables) error {
			t.Fatal("the early limit refusal must not publish a stage")
			return nil
		})
	require.ErrorIs(t, err, errRebuildContractIDs)
	require.Empty(t, acks.Bytes())
	assertEarlyBudgetExit(t, refusedLogs, false)

	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cancelCtx, cancelledEmitter, cancelledLogs := watchRebuildEarlyBudget(t, cancelCtx)
	offered = nil
	err = build(cancelCtx, "env::REPLACEMENT", rebuildEarlyInventoryBytes, func(tables store_pebble.StageTables) error {
		offered = append(offered, tables.Witness.Stage)
		if tables.Witness.Stage == store_pebble.StageRelations {
			require.NotNil(t, cancelledEmitter.part3)
			require.Positive(t, cancelledEmitter.part3().Used)
			cancel()
			return cancelCtx.Err()
		}
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []store_pebble.Stage{store_pebble.StageManifest, store_pebble.StageFileGraph, store_pebble.StageRelations}, offered)
	assertEarlyBudgetExit(t, cancelledLogs, true)
	got, gotLocal, err := prior.ReconcilePublication(nil)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, wantLocal, gotLocal)
	require.Equal(t, priorBytes, save(prior, "env::PRIOR"))
}

func watchRebuildEarlyBudget(t *testing.T, ctx context.Context) (context.Context, *rebuildD160Emitter, *observer.ObservedLogs) {
	t.Helper()
	t.Setenv("GORTEX_REBUILD_D160", "")
	core, logs := observer.New(zap.InfoLevel)
	e := &rebuildD160Emitter{core: core, read: metrics.Read}
	return context.WithValue(ctx, rebuildD160Key{}, e), e, logs
}

func assertEarlyBudgetExit(t *testing.T, logs *observer.ObservedLogs, reachedOverlap bool) {
	t.Helper()
	rows := logs.FilterMessage("rebuild D160 heap cut").All()
	wantCuts := []string{rebuildD160Part3Entry}
	if reachedOverlap {
		wantCuts = append(wantCuts, rebuildD160Part3Overlap)
	}
	wantCuts = append(wantCuts, rebuildD160Part3Exit)
	require.Len(t, rows, len(wantCuts))
	var peak uint64
	for i, row := range rows {
		fields := row.ContextMap()
		require.Equal(t, wantCuts[i], fields["cut"])
		require.NotContains(t, fields, "sst_live")
		stages, ok := fields["stages"].(map[string]rebuildD160Charge)
		require.True(t, ok)
		part3, ok := stages["part3"]
		require.True(t, ok)
		switch wantCuts[i] {
		case rebuildD160Part3Entry:
			require.Zero(t, part3.Used)
		case rebuildD160Part3Overlap:
			require.Positive(t, part3.Used)
			require.GreaterOrEqual(t, part3.Peak, part3.Used)
			peak = part3.Peak
		case rebuildD160Part3Exit:
			require.Zero(t, part3.Used)
			require.Equal(t, peak, part3.Peak)
			var count uint64
			if reachedOverlap {
				count = 1
			}
			require.Equal(t, count, fields["part3_contracts"])
		}
	}
}
