package rerank

import "github.com/zzet/gortex/internal/graph"

// EdgeSummary reduces one candidate's admitted edges without retaining them.
// Its zero value represents a candidate with no edges. Add non-nil edges
// in native list order, outgoing before incoming, to preserve the order of
// floating-point additions.
type EdgeSummary struct {
	InDegree  int
	OutDegree int

	similarityTotal float64
	similarityCount float64
	provenanceTotal float64
	provenanceCount int
}

// AddOut reduces an outgoing edge. The caller must admit the edge before
// adding it. peerCandidate reports whether e.To is in the candidate batch.
func (s *EdgeSummary) AddOut(e *graph.Edge, peerCandidate bool) {
	s.OutDegree++
	if peerCandidate && e.Kind == graph.EdgeSimilarTo {
		s.addSimilarity(e)
	}
}

// AddIn reduces an incoming edge. The caller must admit the edge before
// adding it. peerCandidate reports whether e.From is in the candidate batch.
func (s *EdgeSummary) AddIn(e *graph.Edge, peerCandidate bool) {
	s.InDegree++
	if peerCandidate && e.Kind == graph.EdgeSimilarTo {
		s.addSimilarity(e)
	}
	s.addProvenance(e)
}
