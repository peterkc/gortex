package rerank

import (
	"maps"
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

	// Then no adjacency reads are added and rank, score, and all four signals match exactly.
	if reader.outReads != 1 || reader.inReads != 1 {
		t.Errorf("summary mode issued adjacency batch reads: %d out, %d in total", reader.outReads, reader.inReads)
	}
	if len(stream) != len(native) || len(native) != len(ids) {
		t.Fatalf("stream and Native lengths = %d and %d; want %d", len(stream), len(native), len(ids))
	}
	for i, want := range native {
		got := stream[i]
		if len(want.Signals) != 4 {
			t.Errorf("Native %s signals = %v; want all four signals", want.Node.ID, want.Signals)
		}
		if got.Node.ID != want.Node.ID || got.Score != want.Score || !maps.Equal(got.Signals, want.Signals) {
			t.Errorf("rank %d: stream %s = %v, %v; Native %s = %v, %v", i, got.Node.ID, got.Score, got.Signals, want.Node.ID, want.Score, want.Signals)
		}
		if want.Node.ID == "a" {
			if v := want.Signals[SignalMinHash]; v != 0.18000000000000002 {
				t.Errorf("Native MinHash for a = %v; want the ordered mean of .1, .1, .2, .2, .3", v)
			}
			if v := want.Signals[SignalProvenance]; !floatNear(v, 7.0/15.0, 1e-12) {
				t.Errorf("Native provenance for a = %v; want 7/15 from [1, .6, .6]", v)
			}
		}
		if want.Node.ID == "empty" {
			if want.Score != 0 {
				t.Errorf("empty candidate score = %v; want 0", want.Score)
			}
			for name, v := range want.Signals {
				if v != 0 {
					t.Errorf("empty candidate %s = %v; want 0", name, v)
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
