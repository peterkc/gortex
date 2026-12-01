package resolver

import (
	"cmp"
	"encoding/binary"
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
			var first int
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
					// This fixture emits exactly one wrapper addition. Read its
					// exact final row, not the input name size or SST length.
					var emitted []*graph.Edge
					for _, edge := range edges {
						if edge.From == caller && edge.To == handler && edge.Kind == graph.EdgeCalls && edge.FilePath == file && edge.Line == 20 {
							emitted = append(emitted, edge)
						}
					}
					require.Len(t, emitted, 1)
					charged := r51TemporalFixtureCharge(t, emitted[0])
					expectedRuns := 0
					if tc.spill {
						require.Greater(t, charged, high)
						require.Positive(t, stats.SpillBytes)
						expectedRuns = 1
						if spillAt == 1 {
							first = charged
						} else {
							require.Equal(t, first, charged)
						}
					} else {
						require.Less(t, charged, spillAt)
						require.Zero(t, stats.SpillBytes)
					}
					t.Logf("R51_FR47 stage=temporal fixture=%s threshold=%d offers=1 charged=%d expected_runs=%d physical=%d parity=complete", tc.name, spillAt, charged, expectedRuns, stats.SpillBytes)
				})
			}
		})
	}
}

// EncodeParseFacts writes the same encodeEdge bytes as QueueAdd, padded only
// by the unsigned length prefix. The 0 -> 1 edge count keeps its width.
func r51TemporalFixtureCharge(t *testing.T, edge *graph.Edge) int {
	t.Helper()
	facts := store_pebble.ParseFacts{File: graph.FileMetaRow{FilePath: edge.FilePath}}
	empty, err := store_pebble.EncodeParseFacts(facts)
	require.NoError(t, err)
	facts.Edges = []*graph.Edge{edge}
	withEdge, err := store_pebble.EncodeParseFacts(facts)
	require.NoError(t, err)
	delta := len(withEdge) - len(empty)
	var length [binary.MaxVarintLen64]byte
	for prefix := 1; prefix <= len(length) && prefix < delta; prefix++ {
		row := delta - prefix
		if binary.PutUvarint(length[:], uint64(row)) == prefix {
			return 11 + row // 'a' column key (3) plus big-endian ordinal (8)
		}
	}
	t.Fatal("Temporal fixture has no valid encoded edge length")
	return 0
}
