package resolver

import (
	"cmp"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// Run only in the R51 disposable witness overlay. This is a selected reducer
// control, not the D26 corpus arm or a per-worker memory limit.
func TestR51FR47TemporalWrapperSpill(t *testing.T) {
	const file = "wf/r51.go"
	const wrapper, caller, handler = file + "::Wrap", file + "::Use", file + "::Charge"
	const high = 1 << 20
	for _, tc := range []struct {
		name string
		wrapperName string
		thresholds []int
		spill bool
	}{
		{"paired", strings.Repeat("W", high), []int{1, high}, true},
		{"below", "Wrap", []int{high}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seed := rebuildTemporalOracleStub(file, wrapper, "activityName")
			seed.Meta["temporal_name_param"] = "activityName"
			facts := rebuildEventFacts(file, "go", []*graph.Node{
				{ID: wrapper, Name: tc.wrapperName, Kind: graph.KindFunction, Language: "go", FilePath: file},
				rebuildTemporalOracleWrapperParam(file, wrapper, 0),
				{ID: caller, Name: "Use", Kind: graph.KindFunction, Language: "go", FilePath: file},
				{ID: handler, Name: "Charge", Kind: graph.KindFunction, Language: "go", FilePath: file,
					Meta: map[string]any{"signature": "func Charge(ctx context.Context) error"}},
			}, seed, &graph.Edge{From: caller, To: wrapper, Kind: graph.EdgeCalls, FilePath: file, Line: 20,
				Meta: map[string]any{"arg_names": []string{"Charge"}}})
			selection, err := NewFrameworkSynthesizerSelection([]string{SynthTemporalStub})
			require.NoError(t, err)
			native := openRebuildTemporalOracle(t, facts)
			require.NoError(t, RunFrameworkSynthesizersWithSelection(native, selection).Err)
			wantEdges := native.AllEdges()
			var final []*graph.Edge
			for _, e := range wantEdges {
				if e.From == caller && e.To == handler && e.Kind == graph.EdgeCalls && e.FilePath == file && e.Line == 20 {
					final = append(final, e)
				}
			}
			require.Len(t, final, 1)
			require.Equal(t, tc.wrapperName, final[0].Meta["temporal_via_wrapper"])
			edgeOrder := func(a, b *graph.Edge) int {
				return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.To, b.To),
					cmp.Compare(a.FilePath, b.FilePath), cmp.Compare(a.Line, b.Line))
			}
			nodeOrder := func(a, b *graph.Node) int { return cmp.Compare(a.ID, b.ID) }
			wantNodes := native.AllNodes()
			slices.SortFunc(wantEdges, edgeOrder)
			slices.SortFunc(wantNodes, nodeOrder)
			var first uint64
			for _, spillAt := range tc.thresholds {
				t.Run(fmt.Sprint(spillAt), func(t *testing.T) {
					ctx := t.Context()
					b, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "working"), store_pebble.FullProfile)
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, b.Close()) })
					require.NoError(t, b.AddParsedFile("", facts))
					frozen, err := FreezeRebuildFrameworkSelection(ctx, b.RebuildView(), selection)
					require.NoError(t, err)
					require.True(t, frozen.allows(SynthTemporalStub))
					stats, err := RunRebuildTemporal(ctx, b, func(yield func(store_pebble.ParseFacts, error) bool) {
						yield(facts, nil)
					}, frozen, spillAt)
					require.NoError(t, err)
					require.EqualValues(t, 1, stats.Wrappers)
					require.EqualValues(t, 1, stats.Moves)
					require.Equal(t, 2, stats.WrapperRounds)
					require.False(t, stats.WrapperCapped)
					require.EqualValues(t, 1, stats.R51Offers)
					require.Positive(t, stats.R51OfferBytes)
					if tc.spill {
						require.Greater(t, stats.R51OfferBytes, uint64(high))
						require.Equal(t, 1, stats.R51Runs)
						require.Positive(t, stats.SpillBytes)
						if spillAt == 1 {
							first = stats.R51OfferBytes
						} else {
							require.Equal(t, first, stats.R51OfferBytes)
						}
					} else {
						require.Less(t, stats.R51OfferBytes, uint64(high))
						require.Zero(t, stats.R51Runs)
						require.Zero(t, stats.SpillBytes)
					}
					var edges []*graph.Edge
					require.NoError(t, b.RebuildView().VisitEdges(ctx, func(e *graph.Edge) error {
						edges = append(edges, e)
						return nil
					}))
					var nodes []*graph.Node
					require.NoError(t, b.RebuildView().VisitNodes(ctx, func(n *graph.Node) error {
						nodes = append(nodes, n)
						return nil
					}))
					slices.SortFunc(edges, edgeOrder)
					slices.SortFunc(nodes, nodeOrder)
					require.Equal(t, wantEdges, edges)
					require.Equal(t, wantNodes, nodes)
					t.Logf("R51_FR47 stage=temporal fixture=%s threshold=%d offers=%d charged=%d runs=%d physical=%d parity=complete", tc.name, spillAt, stats.R51Offers, stats.R51OfferBytes, stats.R51Runs, stats.SpillBytes)
				})
			}
		})
	}
}
