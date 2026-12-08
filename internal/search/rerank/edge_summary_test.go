package rerank

import (
	"math"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// Only the batched reads are supported. Any per-ID fallback fails the test.
type edgeSummaryTestReader struct {
	graph.Reader
	out, in           map[string][]*graph.Edge
	outReads, inReads int
}

func (r *edgeSummaryTestReader) GetOutEdgesByNodeIDs([]string) map[string][]*graph.Edge {
	r.outReads++
	return r.out
}

func (r *edgeSummaryTestReader) GetInEdgesByNodeIDs([]string) map[string][]*graph.Edge {
	r.inReads++
	return r.in
}

func TestEdgeSummariesMatchNativeLists(t *testing.T) {
	// Given candidate and non-candidate endpoints, duplicate weights, and a
	// self-edge that appears on both sides. For a, adding incoming similarities
	// first would change the mean by one ULP.
	ids := []string{"a", "b", "c", "empty"}
	reader := &edgeSummaryTestReader{
		out: make(map[string][]*graph.Edge),
		in:  make(map[string][]*graph.Edge),
	}
	for _, id := range ids {
		reader.out[id], reader.in[id] = nil, nil
	}
	for _, e := range []*graph.Edge{
		{From: "a", To: "b", Kind: graph.EdgeSimilarTo, Confidence: 0.9, Meta: map[string]any{"similarity": 0.1}},
		{From: "a", To: "c", Kind: graph.EdgeSimilarTo, Confidence: 0.1},
		{From: "a", To: "a", Kind: graph.EdgeSimilarTo, Confidence: 0.2},
		{From: "b", To: "a", Kind: graph.EdgeSimilarTo, Confidence: 0.3},
		{From: "outside", To: "a", Kind: graph.EdgeSimilarTo, Confidence: 0.9},
		{From: "a", To: "outside", Kind: graph.EdgeSimilarTo, Confidence: 0.9},
		{From: "c", To: "b", Kind: graph.EdgeSimilarTo},
		{From: "x", To: "a", Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved},
		{From: "y", To: "a", Kind: graph.EdgeReferences, Origin: graph.OriginLSPDispatch},
		{From: "z", To: "a", Kind: graph.EdgeCalls, Origin: graph.OriginLSPDispatch},
		{From: "x", To: "a", Kind: graph.EdgeContains, Origin: graph.OriginTextMatched},
		{From: "a", To: "b", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
	} {
		if _, candidate := reader.out[e.From]; candidate {
			reader.out[e.From] = append(reader.out[e.From], e)
		}
		if _, candidate := reader.in[e.To]; candidate {
			reader.in[e.To] = append(reader.in[e.To], e)
		}
	}
	summaries := make(map[string]EdgeSummary, len(ids))
	for _, id := range ids {
		var summary EdgeSummary
		for _, e := range reader.out[id] {
			_, peer := reader.in[e.To]
			summary.AddOut(e, peer)
		}
		for _, e := range reader.in[id] {
			_, peer := reader.out[e.From]
			summary.AddIn(e, peer)
		}
		if summary.InDegree != len(reader.in[id]) || summary.OutDegree != len(reader.out[id]) {
			t.Errorf("%s degrees = %d in, %d out; want %d in, %d out", id, summary.InDegree, summary.OutDegree, len(reader.in[id]), len(reader.out[id]))
		}
		if summary != (EdgeSummary{}) {
			summaries[id] = summary // An absent ID represents the empty candidate.
		}
	}

	// When Native ranks the adjacency lists and streaming ranks their summaries.
	pipeline := New([]Signal{FanInSignal{}, FanOutSignal{}, MinHashSignal{}, ProvenanceSignal{}}, DefaultWeights())
	rank := func(ctx *Context) []*Candidate {
		cands := make([]*Candidate, 0, len(ids))
		for i, id := range ids {
			cands = append(cands, candidateFor(&graph.Node{ID: id}, i, -1))
		}
		return pipeline.Rerank("a", cands, ctx)
	}
	native := rank(&Context{Graph: reader}) // Nil EdgeSummaries keeps the Native path.
	if reader.outReads != 1 || reader.inReads != 1 {
		t.Fatalf("Native batch reads = %d out, %d in; want one of each", reader.outReads, reader.inReads)
	}
	stream := rank(&Context{Graph: reader, EdgeBatches: reader, EdgeSummaries: summaries})

	// Then no adjacency reads are added and both paths preserve the Native ranking.
	if reader.outReads != 1 || reader.inReads != 1 {
		t.Errorf("summary mode issued adjacency batch reads: %d out, %d in total", reader.outReads, reader.inReads)
	}

	// Literal outputs from the fixture and BASE Native formulas (abecb840).
	// b has two exact score encodings: fusing the fan-out multiply-add rounds one ULP lower.
	signals := [...]string{SignalFanIn, SignalFanOut, SignalMinHash, SignalProvenance}
	want := [...]struct {
		id        string
		scoreBits []uint64
		signals   [4]float64 // In the order above.
	}{
		{
			id:        "a",
			scoreBits: []uint64{0x3fed916872b020c6},
			signals:   [4]float64{1, 1, 0x1.70a3d70a3d70bp-3, 0x1.ddddddddddde0p-2},
		},
		{
			id:        "b",
			scoreBits: []uint64{0x3fe13223bf67ec96, 0x3fe13223bf67ec95},
			signals:   [4]float64{0x1.5555555555556p-1, 0x1.8c23246dc0a9fp-2, 0x1.999999999999ap-3, 0},
		},
		{
			id:        "c",
			scoreBits: []uint64{0x3fd3abf5934aba72},
			signals:   [4]float64{0x1.5555555555556p-2, 0x1.8c23246dc0a9fp-2, 0x1.999999999999ap-4, 0},
		},
		{id: "empty", scoreBits: []uint64{0}},
	}
	if len(stream) != len(want) || len(native) != len(want) {
		t.Fatalf("stream and Native lengths = %d and %d; want %d", len(stream), len(native), len(want))
	}
	for i, w := range want {
		if math.Float64bits(native[i].Score) != math.Float64bits(stream[i].Score) {
			t.Errorf("rank %d: stream score = %x; Native score = %x", i, stream[i].Score, native[i].Score)
		}
		for _, path := range []struct {
			name string
			got  *Candidate
		}{
			{"Native", native[i]},
			{"stream", stream[i]},
		} {
			got := path.got
			if got.Node.ID != w.id {
				t.Errorf("%s rank %d = %s; want %s", path.name, i, got.Node.ID, w.id)
				continue
			}
			if scoreBits := math.Float64bits(got.Score); !slices.Contains(w.scoreBits, scoreBits) {
				t.Errorf("%s %s score bits = %#x; want one of %#x", path.name, w.id, scoreBits, w.scoreBits)
			}
			if len(got.Signals) != len(signals) {
				t.Errorf("%s %s signals = %v; want all four signals", path.name, w.id, got.Signals)
			}
			for j, name := range signals {
				v, ok := got.Signals[name]
				if !ok || math.Float64bits(v) != math.Float64bits(w.signals[j]) {
					t.Errorf("%s %s %s = %x (present: %t); want %x", path.name, w.id, name, v, ok, w.signals[j])
				}
			}
		}
	}
}

func TestEdgeSummariesSkipReadsForEmptyMap(t *testing.T) {
	// Given an authoritative empty map and a graph whose edges cannot be read.
	g := struct{ graph.Reader }{}
	ctx := &Context{Graph: g, EdgeBatches: g, EdgeSummaries: map[string]EdgeSummary{}}
	a := &Candidate{Node: &graph.Node{ID: "a"}}
	b := &Candidate{Node: &graph.Node{ID: "b"}}

	// When prepared and scored, then the empty map prevents both batch and
	// per-ID reads, and all four signals contribute zero.
	ctx.Prepare([]*Candidate{a, b})
	for _, s := range []Signal{FanInSignal{}, FanOutSignal{}, MinHashSignal{}, ProvenanceSignal{}} {
		if got := s.Contribute("a", a, ctx); got != 0 {
			t.Errorf("%s with no summarized edges = %v; want 0", s.Name(), got)
		}
	}
}

func TestEdgeSummarySignalsWithoutGraph(t *testing.T) {
	// Given nonzero summary scores and no Graph, when scoring, then all four
	// graph signals contribute zero.
	a := &Candidate{Node: &graph.Node{ID: "a"}}
	b := &Candidate{Node: &graph.Node{ID: "b"}}
	var summary EdgeSummary
	summary.AddOut(&graph.Edge{From: "a", To: "b", Kind: graph.EdgeSimilarTo, Confidence: 0.5}, true)
	summary.AddIn(&graph.Edge{From: "b", To: "a", Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved}, true)
	ctx := &Context{EdgeSummaries: map[string]EdgeSummary{"a": summary}}
	ctx.Prepare([]*Candidate{a, b})
	for _, s := range []Signal{FanInSignal{}, FanOutSignal{}, MinHashSignal{}, ProvenanceSignal{}} {
		if got := s.Contribute("a", a, ctx); got != 0 {
			t.Errorf("%s without a graph = %v; want 0", s.Name(), got)
		}
	}
}
