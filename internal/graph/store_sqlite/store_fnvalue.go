package store_sqlite

import (
	"iter"
	"fmt"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Compile-time assertion: *Store serves the fn-value placeholder scan.
var _ graph.FnValuePlaceholderScanner = (*Store)(nil)

// FnValuePlaceholderEdges implements graph.FnValuePlaceholderScanner: it yields
// only the fn-value gate's placeholder edges, the exact inverse of the
// fn-value exclusion EdgesWithUnresolvedTarget applies. The predicate is the
// SAME two-form filter the v2 migration's dedupeFnValuePlaceholderEdges uses:
// the bare `unresolved::fnvalue::` range rides edges_by_to(to_id) (the ':;'
// range end is ':'+1, one past the marker); the multi-repo COPY-rewrite infix
// form is caught by is_unresolved = 1 + LIKE. Full column set incl. meta — the
// gate reads Meta["via"] and the captured fn_value_name off each placeholder.
//
// The whole point is that the gate no longer has to scan the entire
// EdgeReferences kind (placeholders + every real reference) and Go-filter on
// every whole-graph synthesizer pass; it pulls the handful of placeholders
// straight off the index instead.
// The two forms run as SEPARATE queries: inside an OR, the planner's
// implication prover would not bind the partial edges_fnvalue_prefixed
// index to the infix arm and walked every unresolved edge instead
// (measured against a production store). Standalone, each arm rides its
// own index; the namespaces are disjoint (the bare form starts at the
// marker, the infix form requires a repo prefix before it), so no dedupe.
func (s *Store) FnValuePlaceholderEdges() iter.Seq[*graph.Edge] {
	return s.R51FnValuePlaceholderEdges(0)
}

func (s *Store) R51FnValuePlaceholderEdges(window uint64) iter.Seq[*graph.Edge] {
	return func(yield func(*graph.Edge) bool) {
		if window != 0 {
			s.writeMu.Lock()
			defer s.writeMu.Unlock()
		}
		generation, revision := s.viewGen, s.MutationRevision()
		ordinal := 0
		for scan, predicate := range []string{
			`to_id >= 'unresolved::fnvalue::' AND to_id < 'unresolved::fnvalue:;'`,
			`to_id LIKE '%::unresolved::fnvalue::%'`,
		} {
			query := `SELECT `+lookupEdgeCols+`
FROM edges
WHERE `+predicate+` AND view_gen = ?`
			var edges []*graph.Edge
			if window == 0 {
				edges = s.queryEdgesSQL(query, s.viewGen)
			} else {
				// Keep the exact native query and decoder, but surface a short
				// scan as incomplete instead of silently closing its domain.
				rows, err := s.db.Query(query, s.viewGen)
				if err != nil { graph.R51Abort(err); panicOnFatal(err); return }
				for rows.Next() {
					e, err := s.scanEdgeCursor(rows)
					if err != nil { graph.R51Abort(err); panicOnFatal(err); break }
					if e != nil { edges = append(edges, e) }
				}
				if err := rows.Err(); err != nil { graph.R51Abort(err); panicOnFatal(err) }
				if err := rows.Close(); err != nil { graph.R51Abort(err) }
			}
			for i, e := range edges {
				if window != 0 && i%128 == 0 {
					end := min(i+128, len(edges))
					s.r51FnValuePlaceholderIDs(window, generation, revision, scan, i, ordinal, edges[i:end])
				}
				ordinal++
				if !yield(e) { return }
			}
			if window != 0 { graph.R51Observe("fn-value.direct", "placeholder-scan-closed", func() map[string]any {
				return map[string]any{"window": window, "scan": scan, "count": len(edges), "generation": generation,
					"revision": revision, "quiet": s.viewGen == generation && s.MutationRevision() == revision}
			}) }
		}
	}
}

func (s *Store) r51FnValuePlaceholderIDs(window uint64, generation int64, revision uint64, scan, first, ordinal int, edges []*graph.Edge) {
	args := []any{generation}
	keys := make([]string, 0, len(edges))
	for _, e := range edges {
		keys = append(keys, "(?,?,?,?,?)")
		args = append(args, e.From, e.To, e.Kind, e.FilePath, e.Line)
	}
	rows, err := s.db.Query(`SELECT id, from_id, to_id, kind, file_path, line FROM edges WHERE view_gen = ? AND
(from_id,to_id,kind,file_path,line) IN (VALUES `+strings.Join(keys, ",")+`)`, args...)
	if err != nil { graph.R51Abort(err); return }
	ids := make(map[graph.EdgeIdentity]int64, len(edges))
	for rows.Next() {
		var id int64
		var key graph.EdgeIdentity
		if err := rows.Scan(&id, &key.From, &key.To, &key.Kind, &key.FilePath, &key.Line); err != nil { graph.R51Abort(err); break }
		if _, exists := ids[key]; exists { graph.R51Abort(fmt.Errorf("R51 duplicate placeholder identity")) }
		ids[key] = id
	}
	if err := rows.Err(); err != nil { graph.R51Abort(err) }
	if err := rows.Close(); err != nil { graph.R51Abort(err) }
	for i, e := range edges {
		id, found := ids[graph.EdgeIdentityFor(e)]
		if !found { graph.R51Abort(fmt.Errorf("R51 missing placeholder identity")); continue }
		graph.R51Observe("fn-value.direct", "placeholder-input", func() map[string]any {
			return map[string]any{"window": window, "generation": generation, "revision": revision, "scan": scan,
				"scan_ordinal": first+i, "ordinal": ordinal+i, "physical_id": id, "edge": graph.R51Edge(e)}
		})
	}
}
