package indexer

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime/metrics"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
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

// Exercise the actual Contracts observer and its production stderr encoder.
func TestRebuildD160ContractsJSON(t *testing.T) {
	w := store_pebble.Witness{Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2}, Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest}
	seal := func(t *testing.T) store_pebble.Witness {
		t.Helper()
		ctx := t.Context()
		b, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "working"), w.Profile)
		require.NoError(t, err)
		defer func() { require.NoError(t, b.Close()) }()
		file := store_pebble.ManifestFile{Path: "old.go", Language: "go", Size: 17, Kind: 'f', Content: store_pebble.HeadDigest{3}, Extractor: store_pebble.HeadDigest{4}}
		manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), []store_pebble.ManifestFile{file}, w, rebuildTestIncarnation)
		require.NoError(t, err)
		node := &graph.Node{ID: "old.go::Old", Name: "Old", Kind: graph.KindImport, FilePath: file.Path, Language: file.Language}
		require.NoError(t, b.AddParsedFile("", store_pebble.ParseFacts{Nodes: []*graph.Node{node},
			File: graph.FileMetaRow{FilePath: file.Path, Size: 17, ContentHash: "content", NodeCount: 1}}))
		files, err := b.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, rebuildTestIncarnation)
		require.NoError(t, err)
		fileBase, err := b.RetainFileGraph(ctx, files)
		require.NoError(t, err)
		changed := *node
		changed.Name = "Renamed"
		b.AddNode(&changed)
		relations, err := b.PrepareRelations(ctx, t.TempDir(), fileBase, nil)
		require.NoError(t, err)
		base, err := b.RetainRelations(ctx, fileBase, relations)
		require.NoError(t, err)
		ctx = withRebuildD160(ctx, w)
		if e := rebuildD160FromContext(ctx); e != nil {
			e.sample(rebuildD160Part2Overlap, nil)
			e.sample(rebuildD160Part3Overlap, nil)
		}
		stage, err := b.PrepareContracts(ctx, t.TempDir(), base, func(func(store_pebble.RebuildContractBatch, error) bool) {}, store_pebble.ContractCoverage{})
		require.NoError(t, err)
		return stage.Witness
	}

	var off store_pebble.Witness
	for _, enabled := range []bool{false, true} {
		name := "unset"
		if enabled {
			name = "enabled"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("GORTEX_REBUILD_D160", "")
			if enabled {
				t.Setenv("GORTEX_REBUILD_D160", "1")
			} else {
				require.NoError(t, os.Unsetenv("GORTEX_REBUILD_D160"))
			}
			stderr, err := os.CreateTemp(t.TempDir(), "stderr-")
			require.NoError(t, err)
			original := os.Stderr
			os.Stderr = stderr
			defer func() { os.Stderr = original }()
			t.Cleanup(func() { require.NoError(t, stderr.Close()) })
			witness := seal(t)
			_, err = stderr.Seek(0, io.SeekStart)
			require.NoError(t, err)
			dec := json.NewDecoder(stderr)
			if !enabled {
				off = witness
				var unexpected any
				require.ErrorIs(t, dec.Decode(&unexpected), io.EOF)
				return
			}
			require.Equal(t, off, witness)
			type charge struct {
				Used uint64 `json:"used_bytes"`
				Peak uint64 `json:"peak_bytes"`
				Cap  uint64 `json:"cap_bytes"`
			}
			type handles struct {
				Writers   uint64 `json:"writers"`
				Iterators uint64 `json:"iterators"`
			}
			var cuts []string
			for {
				var event struct {
					Message string                            `json:"msg"`
					Cut     string                            `json:"cut"`
					Seq     uint64                            `json:"seq"`
					PID     int                               `json:"worker_pid"`
					Stages  map[string]charge                 `json:"stages"`
					SSTLive json.RawMessage                   `json:"sst_live"`
					Decode  *store_pebble.ContractsSealDecode `json:"decode_live"`
					SST     map[string]map[string]uint64      `json:"contracts_sst"`
				}
				err := dec.Decode(&event)
				if err == io.EOF {
					break
				}
				require.NoError(t, err)
				require.Equal(t, "rebuild D160 heap cut", event.Message)
				require.Equal(t, uint64(len(cuts)+1), event.Seq)
				require.Equal(t, os.Getpid(), event.PID)
				cuts = append(cuts, event.Cut)
				if event.Cut == rebuildD160Part2Overlap || event.Cut == rebuildD160Part3Overlap {
					require.Nil(t, event.SSTLive)
					require.Nil(t, event.Decode)
					continue
				}
				require.NotEmpty(t, event.SSTLive, event.Cut)
				var live *handles
				require.NoError(t, json.Unmarshal(event.SSTLive, &live))
				require.NotNil(t, live, event.Cut)
				c, ok := event.Stages["part4"]
				require.True(t, ok, event.Cut)
				require.Positive(t, c.Cap)
				require.LessOrEqual(t, c.Used, c.Peak)
				if strings.HasPrefix(event.Cut, "part4-decode-overlap-") {
					require.NotNil(t, event.Decode, event.Cut)
					require.Positive(t, event.Decode.ChargedBytes)
					require.Positive(t, event.Decode.EncodedBytes)
					require.Positive(t, event.Decode.Scopes)
					require.LessOrEqual(t, event.Decode.ChargedBytes, c.Used)
				}
				switch event.Cut {
				case "part4-contracts-merge":
					require.Equal(t, uint64(2), live.Iterators, "retained streams before admitting the Gold iterators")
				case "part4-exit":
					require.Nil(t, event.Decode)
					require.Zero(t, c.Used)
					require.Zero(t, live.Writers)
					require.Zero(t, live.Iterators)
					require.Positive(t, event.SST["gold"]["max_raw_charge_bytes"])
					require.NotContains(t, event.SST["gold"], "max_raw_bytes")
				}
			}
			require.GreaterOrEqual(t, len(cuts), 4)
			require.Equal(t, []string{rebuildD160Part2Overlap, rebuildD160Part3Overlap, "part4-entry"}, cuts[:3])
			require.Contains(t, cuts, "part4-decode-overlap-collect-node")
			require.Contains(t, cuts, "part4-decode-overlap-gold-node")
			require.Contains(t, cuts, "part4-contracts-merge")
			require.Contains(t, cuts, "part4-contracts-refs-merge")
			require.Equal(t, "part4-exit", cuts[len(cuts)-1])
		})
	}
}
