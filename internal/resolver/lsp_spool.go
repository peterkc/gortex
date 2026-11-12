package resolver

import "github.com/zzet/gortex/internal/graph"

type lspSpoolRecord struct {
	key       deferredLSPWorkKey
	currentTo string
	carried   bool
	payload   persistedEdgeSnapshot
}

type deferredLSPSpoolIter struct {
	spool   *deferredLSPSpool
	start   *deferredLSPWorkKey
	after   *deferredLSPWorkKey
	wrapped bool
	done    bool
}

func (s *deferredLSPSpool) iterator(start *deferredLSPWorkKey) *deferredLSPSpoolIter {
	return &deferredLSPSpoolIter{spool: s, start: start}
}

// lspSpoolRevert names one guard-reverted edge whose spool verify-record
// must follow it back to the unresolved placeholder. Matching includes the
// abandoned bound target so only the record that observed that exact bind is
// refreshed — an exact refresh, not site-level reattachment, preserving the
// spool's precise liveness matching.
type lspSpoolRevert struct {
	edge       *graph.Edge // post-revert state, after both guard batches applied
	oldBoundTo string      // the abandoned resolved target the record observed
}

func lspEdgesFromRecords(store graph.Store, records []lspSpoolRecord, scope map[string]struct{}) ([]deferredLSPEdge, []deferredLSPWorkKey) {
	sites := make([]graph.EdgeSite, 0, len(records))
	for _, record := range records {
		sites = append(sites, graph.EdgeSite{From: record.key.from, Line: record.key.line, Kind: record.key.kind})
	}
	candidates := store.GetEdgeCandidates(nil, sites)
	edges := make([]deferredLSPEdge, 0, len(records))
	stale := make([]deferredLSPWorkKey, 0)
	for _, record := range records {
		var live *graph.Edge
		for _, edge := range candidates.Site(record.key.from, record.key.line, record.key.kind) {
			if record.payload.matches(edge) {
				live = edge
				break
			}
		}
		if live == nil {
			stale = append(stale, record.key)
			continue
		}
		if len(scope) > 0 && !edgeInResolveScope(live, scope) {
			continue
		}
		edges = append(edges, deferredLSPEdge{edge: live, target: record.key.target, carried: record.carried})
	}
	return edges, stale
}
