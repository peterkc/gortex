package store_pebble_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/resolver"
)

func TestRebuildTemporalReducerStampsWrapperCustody(t *testing.T) {
	const (
		file     = "wf.go"
		wrapper  = file + "::run"
		caller   = file + "::Use"
		activity = file + "::Charge"
	)
	seed := &graph.Edge{
		From: wrapper, To: "unresolved::temporal::activity::name", Kind: graph.EdgeCalls, FilePath: file, Line: 10,
		Meta: map[string]any{
			"via":                 "temporal.stub",
			"temporal_kind":       "activity",
			"temporal_name":       "name",
			"temporal_name_param": "name",
		},
	}
	trigger := &graph.Edge{
		From: caller, To: wrapper, Kind: graph.EdgeCalls, FilePath: file, Line: 20,
		Meta: map[string]any{"callee": "run", "arg_names": []string{"Charge"}},
	}
	facts := store_pebble.ParseFacts{
		EffectiveLanguage: "go", File: graph.FileMetaRow{FilePath: file, NodeCount: 4},
		Nodes: []*graph.Node{
			{ID: caller, Name: "Use", Kind: graph.KindFunction, Language: "go", FilePath: file},
			{ID: wrapper, Name: "run", Kind: graph.KindFunction, Language: "go", FilePath: file},
			{ID: wrapper + "#param:name", Name: "name", Kind: graph.KindParam, Language: "go", FilePath: file,
				Meta: map[string]any{"position": 0}},
			{ID: activity, Name: "Charge", Kind: graph.KindFunction, Language: "go", FilePath: file,
				Meta: map[string]any{"signature": "func Charge(ctx context.Context) error"}},
		},
		Edges: []*graph.Edge{seed, trigger},
	}
	for _, tc := range []struct {
		name      string
		selected  bool
		withFacts bool
		threshold int
		decision  string
	}{
		{"not selected", false, true, 1 << 20, "not-selected"},
		{"selected without driver", true, false, 1 << 20, "inactive"},
		{"charged below threshold", true, true, 1 << 20, "active"},
		{"threshold crossing", true, true, 1, "active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "working"), store_pebble.FullProfile)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, b.Close()) })
			if tc.withFacts {
				require.NoError(t, b.AddParsedFile("", facts))
			}
			names := []string{}
			if tc.selected {
				names = append(names, resolver.SynthTemporalStub)
			}
			selection, err := resolver.NewFrameworkSynthesizerSelection(names)
			require.NoError(t, err)
			receipts := func(yield func(store_pebble.ParseFacts, error) bool) {
				if tc.withFacts {
					yield(facts, nil)
				}
			}
			stats, err := resolver.RunRebuildTemporal(t.Context(), b, receipts, selection, tc.threshold)
			require.NoError(t, err)
			require.Equal(t, tc.decision, string(stats.InputDecision))
			if tc.decision != "active" {
				require.Zero(t, stats.PeakAddChargeBytes)
				require.Zero(t, stats.SpillRuns)
				require.Zero(t, stats.SpillBytes)
				require.Zero(t, stats.Moves)
				return
			}
			require.Positive(t, stats.PeakAddChargeBytes)
			if tc.threshold == 1 {
				require.Positive(t, stats.SpillRuns)
				require.Positive(t, stats.SpillBytes)
			} else {
				require.Less(t, stats.PeakAddChargeBytes, uint64(tc.threshold))
				require.Zero(t, stats.SpillRuns)
				require.Zero(t, stats.SpillBytes)
			}
			require.EqualValues(t, 1, stats.Wrappers)
			require.EqualValues(t, 1, stats.Moves)
			output := &graph.Edge{From: caller, To: activity, Kind: graph.EdgeCalls, FilePath: file, Line: trigger.Line}
			store_pebble.RequireRebuildTemporalSyntheticCustody(t, b, output)
		})
	}
}

// An initially active malformed stub enters wrapper discovery but never
// reaches the post-executor dispatch. It is not an inactive-input proof.
func TestRebuildTemporalNoDispatch(t *testing.T) {
	const file = "wf.go"
	caller := &graph.Node{ID: file + "::run", Name: "run", Kind: graph.KindFunction, Language: "go", FilePath: file}
	facts := store_pebble.ParseFacts{
		EffectiveLanguage: "go", File: graph.FileMetaRow{FilePath: file, NodeCount: 1},
		Nodes: []*graph.Node{caller},
		Edges: []*graph.Edge{{From: caller.ID, To: "unresolved::temporal::activity::name", Kind: graph.EdgeCalls,
			FilePath: file, Line: 1, Meta: map[string]any{"via": "temporal.stub"}}},
	}
	b, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "working"), store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	require.NoError(t, b.AddParsedFile("", facts))
	selection, err := resolver.NewFrameworkSynthesizerSelection([]string{resolver.SynthTemporalStub})
	require.NoError(t, err)
	stats, err := resolver.RunRebuildTemporal(t.Context(), b, func(yield func(store_pebble.ParseFacts, error) bool) {
		yield(facts, nil)
	}, selection, 1<<20)
	require.NoError(t, err)
	require.Equal(t, store_pebble.RebuildTemporalNoDispatch, stats.InputDecision)
	require.Positive(t, stats.WrapperRounds)
	require.Zero(t, stats.PeakAddChargeBytes)
	require.Zero(t, stats.SpillRuns)
	require.Zero(t, stats.SpillBytes)
}
