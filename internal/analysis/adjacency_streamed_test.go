package analysis

import (
	"bytes"
	"encoding/binary"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/graph"
)

func TestStreamedAdjacencyD61Cutoff(t *testing.T) {
	const capEdges = 16_384
	// On Go 1.27.3 the native (from, to, kind) sort moves the only
	// weight-1 hub -> b row (index 1) to the last slot. D61 keeps it by line.
	rows := make([]*graph.Edge, capEdges+1)
	for i := range rows {
		row := &graph.Edge{From: "hub", To: "b", Kind: graph.EdgeCalls, FilePath: "hub.go", Line: i, Origin: graph.OriginTextMatched}
		if i == 1 || i == 8193 || i == capEdges {
			row.Origin = graph.OriginASTResolved
		}
		if i == 8193 || i == capEdges {
			row.To = "a"
		}
		rows[i] = row
	}
	fixture := newD61AdjacencyFixture([]string{"a", "b", "hub"}, rows)
	roots := []string{"hub"}
	native, nativeStats := BuildBoundedAdjacencySnapshot(fixture, roots, 1, 3, capEdges)
	control, controlStats := buildBoundedAdjacencySnapshot(fixture, roots, 1, 3, capEdges, fixture.tieLess)
	streamed := fixture.streamed(t, roots, 1, 3, capEdges)
	assertD61ExactSnapshot(t, streamed, control)

	wantStats := BoundedAdjacencyStats{NodeCount: 3, EdgeCount: capEdges, Depth: 1, NodeBatches: 2, EdgeBatches: 1, Truncated: true}
	if nativeStats != wantStats || controlStats != wantStats {
		t.Fatalf("cutoff stats: native=%+v control=%+v want=%+v", nativeStats, controlStats, wantStats)
	}
	// Frozen abecb840 CSR, plus the same BASE builder with the D61 tie rule.
	// Only the order and membership inside hub -> b can differ here.
	wantNative := AdjacencySnapshot{
		ids: []string{"a", "b", "hub"}, index: map[string]int{"a": 0, "b": 1, "hub": 2},
		offsets:   []int32{0, 0, 0, capEdges},
		neighbors: slices.Concat([]int32{0, 0}, slices.Repeat([]int32{1}, capEdges-2)),
		weights:   slices.Concat([]float64{1, 1}, slices.Repeat([]float64{0.5}, capEdges-2)),
		outWeight: []float64{0, 0, 8193}, pkgRoots: map[string]uint64{"": 0xd3a1c81a41db466e},
	}
	wantD61 := wantNative
	wantD61.weights = slices.Concat([]float64{1, 1, 0.5, 1}, slices.Repeat([]float64{0.5}, capEdges-4))
	wantD61.outWeight = []float64{0, 0, 8193.5}
	wantD61.pkgRoots = map[string]uint64{"": 0x8dc8fdfc69a035de}
	assertD61ExactSnapshot(t, native, &wantNative)
	assertD61ExactSnapshot(t, control, &wantD61)
	assertD61ExactSnapshot(t, streamed, &wantD61)
	if !slices.Equal(native.ids, streamed.ids) || !slices.Equal(native.offsets, streamed.offsets) || !slices.Equal(native.neighbors, streamed.neighbors) {
		t.Fatal("D61 changed nodes or edge multiplicity outside the tied cutoff group")
	}
	// Both a edges survive. The only weighted membership change is one b row.
	assertD61Links(t, "native", native, "hub", map[d61Link]int{{"a", 1}: 2, {"b", 0.5}: capEdges - 2})
	assertD61Links(t, "streamed", streamed, "hub", map[d61Link]int{{"a", 1}: 2, {"b", 0.5}: capEdges - 3, {"b", 1}: 1})
	t.Log("D61 straddling hub -> b: Native 16,382 × 0.5 = 8,191; Product 16,381 × 0.5 + 1 × 1 = 8,191.5; each retains 16,384 total rows")
	if nativeDenom, streamedDenom := native.outWeight[native.index["hub"]], streamed.outWeight[streamed.index["hub"]]; nativeDenom != 8193 || streamedDenom != 8193.5 {
		t.Fatalf("hub transition denominators: native=%g, streamed=%g; want 8193, 8193.5", nativeDenom, streamedDenom)
	}
}

func TestStreamedAdjacencyD61EqualLineReversal(t *testing.T) {
	// The two equal-line rows differ only by origin, hence by digest and
	// weight. At the cap those distinct weights reveal the actual survivor.
	rows := []*graph.Edge{
		{From: "hub", To: "a", Kind: graph.EdgeCalls, FilePath: "body\x00.go", Line: 7, Origin: graph.OriginTextMatched},
		{From: "hub", To: "a", Kind: graph.EdgeCalls, FilePath: "body\x00.go", Line: -1, Origin: graph.OriginLSPResolved},
		{From: "hub", To: "a", Kind: graph.EdgeCalls, FilePath: "body\x00.go", Line: 7, Origin: graph.OriginASTResolved},
	}
	ids, roots := []string{"a", "hub"}, []string{"hub"}
	fixture := newD61AdjacencyFixture(ids, rows)
	control, _ := buildBoundedAdjacencySnapshot(fixture, roots, 1, 2, 2, fixture.tieLess)
	winner := rows[0]
	if fixture.tieLess(rows[2], winner) {
		winner = rows[2]
	}
	forward := fixture.streamed(t, roots, 1, 2, 2)
	assertD61Links(t, "forward", forward, "hub", map[d61Link]int{{"a", 0.6}: 1, {"a", graph.ProvenanceWeight(winner)}: 1})
	assertD61ExactSnapshot(t, forward, control)

	reversedRows := slices.Clone(rows)
	slices.Reverse(reversedRows)
	reversed := newD61AdjacencyFixture(ids, reversedRows).streamed(t, roots, 1, 2, 2)
	assertD61ExactSnapshot(t, reversed, forward)
}

func TestStreamedAdjacencyD61BelowCap(t *testing.T) {
	rows := []*graph.Edge{
		{From: "hub", To: "a", Kind: graph.EdgeCalls, Line: 4, Origin: graph.OriginTextMatched},
		{From: "hub", To: "a", Kind: graph.EdgeCalls, Line: 1, Origin: graph.OriginASTResolved},
		{From: "hub", To: "a", Kind: graph.EdgeCalls, Line: 3, Origin: graph.OriginLSPResolved},
		{From: "hub", To: "a", Kind: graph.EdgeCalls, Line: 2, Origin: graph.OriginASTInferred},
		{From: "hub", To: "b", Kind: graph.EdgeReferences, Line: 7, Origin: graph.OriginLSPResolved},
	}
	fixture := newD61AdjacencyFixture([]string{"a", "b", "hub"}, rows)
	roots := []string{"hub"}
	native, nativeStats := BuildBoundedAdjacencySnapshot(fixture, roots, 2, 10, 16_384)
	control, controlStats := buildBoundedAdjacencySnapshot(fixture, roots, 2, 10, 16_384, fixture.tieLess)
	streamed := fixture.streamed(t, roots, 2, 10, 16_384)
	wantStats := BoundedAdjacencyStats{NodeCount: 3, EdgeCount: len(rows), Depth: 2, NodeBatches: 2, EdgeBatches: 2}
	if nativeStats != wantStats || controlStats != wantStats {
		t.Fatalf("below-cap stats: native=%+v control=%+v want=%+v", nativeStats, controlStats, wantStats)
	}

	// Check actual weight multiplicities, not just total count or rank. A
	// streamed implementation that flattens or discards one weight fails here.
	wantLinks := map[d61Link]int{{"a", 0.5}: 1, {"a", 1}: 1, {"a", 0.6}: 1, {"a", 0.8}: 1, {"b", 0.6}: 1}
	assertD61Links(t, "streamed", streamed, "hub", wantLinks)
	assertD61ExactSnapshot(t, streamed, control)
	assertD61Links(t, "native", native, "hub", wantLinks)
	// BASE preserves encounter order for these five short-sort rows.
	// With the D61 comparator, hub -> a is ordered by the four lines instead.
	wantNative := AdjacencySnapshot{
		ids: []string{"a", "b", "hub"}, index: map[string]int{"a": 0, "b": 1, "hub": 2},
		offsets: []int32{0, 0, 0, 5}, neighbors: []int32{0, 0, 0, 0, 1},
		weights: []float64{0.5, 1, 0.6, 0.8, 0.6}, outWeight: []float64{0, 0, 0x1.c000000000001p+1},
		pkgRoots: map[string]uint64{"": 0x13373ff8d704ea07},
	}
	wantD61 := wantNative
	wantD61.weights = []float64{1, 0.8, 0.6, 0.5, 0.6}
	wantD61.outWeight = []float64{0, 0, 3.5}
	wantD61.pkgRoots = map[string]uint64{"": 0xd1f4bc6d8d2d19bf}
	assertD61ExactSnapshot(t, native, &wantNative)
	assertD61ExactSnapshot(t, control, &wantD61)
	assertD61ExactSnapshot(t, streamed, &wantD61)

	// Native need not agree on the addition order within the a tie. Bound
	// both independently against 35/10 total weight and exact transition
	// masses 29/35 and 6/35, not against each other's rounded sums.
	eps := math.Nextafter(1, 2) - 1
	for _, path := range []struct {
		name string
		snap *AdjacencySnapshot
	}{{"native", native}, {"streamed", streamed}} {
		from := path.snap.index["hub"]
		denom := path.snap.outWeight[from]
		if delta := math.Abs(denom - 3.5); !(delta <= float64(len(rows))*eps*3.5) {
			t.Fatalf("%s hub transition denominator: got %.17g, want 3.5 within rounding", path.name, denom)
		}
		mass := make(map[string]float64, 2)
		for i := path.snap.offsets[from]; i < path.snap.offsets[from+1]; i++ {
			mass[path.snap.ids[path.snap.neighbors[i]]] += path.snap.weights[i] / denom
		}
		for to, want := range map[string]float64{"a": 29.0 / 35, "b": 6.0 / 35} {
			if delta := math.Abs(mass[to] - want); !(delta <= 2*float64(len(rows))*eps) {
				t.Errorf("%s hub -> %s transition mass: got %.17g, want %.17g within rounding", path.name, to, mass[to], want)
			}
		}
	}
}

func TestStreamedAdjacencyD61FirstHopNodeCap(t *testing.T) {
	fixture := newD61AdjacencyFixture([]string{"a", "b", "hub"}, []*graph.Edge{
		{From: "hub", To: "b", Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved},
		{From: "hub", To: "0-missing", Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved},
		{From: "hub", To: "a", Kind: graph.EdgeReferences, Origin: graph.OriginASTInferred},
		{From: "a", To: "hub", Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved},
	})
	roots := []string{"hub"}
	native, stats := BuildBoundedAdjacencySnapshot(fixture, roots, 1, 2, 10)
	streamed := fixture.streamed(t, roots, 1, 2, 10)
	want := AdjacencySnapshot{
		ids: []string{"a", "hub"}, index: map[string]int{"a": 0, "hub": 1},
		offsets: []int32{0, 0, 1}, neighbors: []int32{0}, weights: []float64{0.8},
		outWeight: []float64{0, 0.8}, pkgRoots: map[string]uint64{"": 0x9c3d330245cf1dbe},
	}
	assertD61ExactSnapshot(t, native, &want)
	assertD61ExactSnapshot(t, streamed, &want)
	if !stats.Truncated || !slices.Equal(streamed.ids, []string{"a", "hub"}) || streamed.EdgeCount() != 1 {
		t.Fatalf("first-hop node cap: ids=%v edges=%d native stats=%+v", streamed.ids, streamed.EdgeCount(), stats)
	}
	assertD61Links(t, "streamed", streamed, "hub", map[d61Link]int{{"a", 0.8}: 1})
}

// The native reader must see the fixture's exact candidate order, with no
// backend sorting or coalescing before the native bounded walk.
type d61AdjacencyFixture struct {
	graph.Reader
	nodes      map[string]*graph.Node
	out        map[string][]*graph.Edge
	identities map[*graph.Edge][16]byte
}

func newD61AdjacencyFixture(ids []string, rows []*graph.Edge) *d61AdjacencyFixture {
	fixture := &d61AdjacencyFixture{
		nodes:      make(map[string]*graph.Node, len(ids)),
		out:        make(map[string][]*graph.Edge),
		identities: make(map[*graph.Edge][16]byte, len(rows)),
	}
	for _, id := range ids {
		fixture.nodes[id] = &graph.Node{ID: id, Kind: graph.KindFunction}
	}
	for _, row := range rows {
		fixture.out[row.From] = append(fixture.out[row.From], row)
		fixture.identities[row] = d61FixtureIdentity(row)
	}
	return fixture
}

func (f *d61AdjacencyFixture) GetNodesByIDs(ids []string) map[string]*graph.Node {
	nodes := make(map[string]*graph.Node, len(ids))
	for _, id := range ids {
		if node := f.nodes[id]; node != nil {
			nodes[id] = node
		}
	}
	return nodes
}

func (f *d61AdjacencyFixture) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	out := make(map[string][]*graph.Edge, len(ids))
	for _, id := range ids {
		out[id] = f.out[id]
	}
	return out
}

// Encode the six identity fields without calling the storage implementation.
func d61FixtureIdentity(row *graph.Edge) [16]byte {
	escape := func(s string) string { return strings.ReplaceAll(s, "\x00", "\x00\xff") + "\x00\x00" }
	data := []byte(escape(row.From) + escape(string(row.Kind)) + escape(row.To) + escape(row.FilePath))
	data = binary.BigEndian.AppendUint64(data, uint64(int64(row.Line))^(1<<63))
	hash := blake3.Sum256(append(data, escape(row.Origin)...))
	return [16]byte(hash[:16])
}

func (f *d61AdjacencyFixture) tieLess(a, b *graph.Edge) bool {
	if a.Line != b.Line {
		return a.Line < b.Line
	}
	ha, hb := f.identities[a], f.identities[b]
	return bytes.Compare(ha[:], hb[:]) < 0
}

func (f *d61AdjacencyFixture) streamed(t *testing.T, roots []string, depth, maxNodes, maxEdges int) *AdjacencySnapshot {
	t.Helper()
	snap, err := BuildStreamedAdjacencySnapshot(roots, depth, maxNodes, maxEdges,
		func(id string) (bool, error) { return f.nodes[id] != nil, nil },
		func(from string, yield func(StreamedAdjacencyEdge) error) error {
			for _, row := range f.out[from] {
				if err := yield(StreamedAdjacencyEdge{
					To: row.To, Kind: row.Kind, Weight: graph.ProvenanceWeight(row), Line: row.Line, Identity: f.identities[row],
				}); err != nil {
					return err
				}
			}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func assertD61ExactSnapshot(t *testing.T, got, want *AdjacencySnapshot) {
	t.Helper()
	if !slices.Equal(got.ids, want.ids) || !slices.Equal(got.offsets, want.offsets) || !slices.Equal(got.neighbors, want.neighbors) {
		t.Fatalf("CSR shape differs: got ids=%v offsets=%v, want ids=%v offsets=%v", got.ids, got.offsets, want.ids, want.offsets)
	}
	if len(got.weights) != len(want.weights) {
		t.Fatalf("CSR weight count=%d, want %d", len(got.weights), len(want.weights))
	}
	for i, w := range want.weights {
		if got.weights[i] != w {
			t.Fatalf("CSR weight[%d]=%g, want %g", i, got.weights[i], w)
		}
	}
	if !slices.Equal(got.outWeight, want.outWeight) || !reflect.DeepEqual(got.index, want.index) || !reflect.DeepEqual(got.pkgRoots, want.pkgRoots) {
		t.Fatalf("CSR totals, dense index, or package roots differ: got totals=%v, want %v", got.outWeight, want.outWeight)
	}
}

type d61Link struct {
	to     string
	weight float64
}

func assertD61Links(t *testing.T, path string, snap *AdjacencySnapshot, source string, want map[d61Link]int) {
	t.Helper()
	from, ok := snap.index[source]
	if !ok {
		t.Fatalf("%s: missing source %q", path, source)
	}
	got := make(map[d61Link]int)
	for i := snap.offsets[from]; i < snap.offsets[from+1]; i++ {
		got[d61Link{snap.ids[snap.neighbors[i]], snap.weights[i]}]++
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: outgoing (target, weight) counts for %s = %v, want %v", path, source, got, want)
	}
}
