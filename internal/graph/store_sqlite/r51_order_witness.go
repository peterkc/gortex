package store_sqlite

import (
	"context"
	"fmt"

	"github.com/zzet/gortex/internal/graph"
)

// R51OrderAccess records the named fixture query's plan and current physical
// IDs. Call it outside the producer cursor, on the fixture's own SQLite store.
func (s *Store) R51OrderAccess(ctx context.Context, scan string, feed []*graph.Edge, ids []string) (any, error) {
	var query string
	var args []any
	switch scan {
	case "raw-references", "raw-calls", "raw-emits":
		kind := graph.EdgeReferences
		switch scan {
		case "raw-calls":
			kind = graph.EdgeCalls
		case "raw-emits":
			kind = graph.EdgeEmits
		}
		query = baseEdgesByKindSQL
		args = []any{string(kind), s.viewGen}
	case "census-references":
		query = `SELECT from_id, to_id, file_path, line, meta
FROM edges INDEXED BY edges_by_kind
WHERE kind = ? AND view_gen = ?
ORDER BY id`
		args = []any{string(graph.EdgeReferences), s.viewGen}
	case "setstate-adjacency":
		query = `SELECT ` + lookupEdgeCols + ` FROM edges WHERE from_id IN (` + inPlaceholders(len(ids)) + `) AND view_gen = ?`
		args = append(toAnyArgs(ids), s.viewGen)
	default:
		return nil, fmt.Errorf("unknown R51 order fixture scan %q", scan)
	}
	rows, err := s.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			return nil, err
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	physical := make([]int64, 0, len(feed))
	for _, e := range feed {
		var id int64
		err := s.db.QueryRowContext(ctx, `SELECT id FROM edges
WHERE from_id = ? AND to_id = ? AND kind = ? AND file_path = ? AND line = ? AND view_gen = ?`,
			e.From, e.To, string(e.Kind), e.FilePath, e.Line, s.viewGen).Scan(&id)
		if err != nil {
			return nil, err
		}
		physical = append(physical, id)
	}
	return map[string]any{"sql": query, "args": args, "steps": plan, "rowids": physical}, nil
}
