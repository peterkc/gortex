// This file is installed only in the disposable R51 native evidence overlay.
package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/graph"
)

const (
	r51MaxStatementKeys = 2 * jsonbIngestEdgeRows
	r51MaxReadBytes = 16 << 20
)

type r51SQLiteWriter struct {
	producer string
	window, batch uint64
	generation int64
	statements int
	ordinals []int
	targetOrdinals map[sqliteReindexKey]int
	drain bool
	drainOffered, drainRows int
	failed bool
}

type r51StoredEdge struct {
	id, generation int64
	row sqliteReindexRow
}

type r51WriteOffer struct {
	ordinal int
	key sqliteReindexKey
	row sqliteReindexRow
	logical *graph.Edge
}

func newR51SQLiteWriter(producer string, batch uint64, generation int64) *r51SQLiteWriter {
	window := graph.R51Window()
	if window == 0 {
		return nil
	}
	return &r51SQLiteWriter{producer: producer, window: window, batch: batch, generation: generation}
}

func (w *r51SQLiteWriter) active() bool { return w != nil && !w.failed }

func (w *r51SQLiteWriter) fail(err error) {
	if w.active() {
		w.failed = true
		graph.R51Abort(fmt.Errorf("R51 %s window %d: %w", w.producer, w.window, err))
	}
}

func (w *r51SQLiteWriter) event(op string, data map[string]any) {
	graph.R51Observe(w.producer, op, func() map[string]any {
		data["window"], data["batch"], data["view_gen"] = w.window, w.batch, w.generation
		return data
	})
}

func (w *r51SQLiteWriter) commit() {
	if w.active() && w.drain && w.drainRows != w.drainOffered {
		w.fail(fmt.Errorf("drain reconciles %d of %d slots", w.drainRows, w.drainOffered))
	}
	if w.active() {
		data := map[string]any{"statements": w.statements}
		if w.producer == "sqlite.add-batch" {
			data["drain"] = w.drain
		}
		w.event("write-committed", data)
	}
}

// The snapshot is a diagnostic read of the existing transaction. Use the
// ordinary exact-key query shape, but just this read projects the row IDs.
func (w *r51SQLiteWriter) exact(ctx context.Context, tx *sql.Tx, offers []r51WriteOffer) map[sqliteReindexKey]r51StoredEdge {
	if !w.active() || len(offers) == 0 {
		return nil
	}
	if len(offers) > r51MaxStatementKeys/2 {
		w.fail(fmt.Errorf("too many statement offers: %d", len(offers)))
		return nil
	}
	keys := make([]sqliteReindexKey, 0, len(offers))
	seen := make(map[sqliteReindexKey]bool, len(offers))
	for _, offer := range offers {
		for _, key := range [2]sqliteReindexKey{offer.key, offer.row.key} {
			if key == (sqliteReindexKey{}) || seen[key] {
				continue
			}
			seen[key] = true
			keys = append(keys, key)
		}
	}
	rows := make(map[sqliteReindexKey]r51StoredEdge, len(keys))
	budget := r51MaxReadBytes
	// Reduce only this diagnostic read's bound on a variable-limit error.
	for start, limit := 0, exactEdgeRemoveChunkSize; start < len(keys); {
		end := minInt(start+limit, len(keys))
		args := make([]any, 0, 5*(end-start)+1)
		for _, key := range keys[start:end] {
			args = append(args, key.fromID, key.toID, key.kind, key.filePath, key.line)
		}
		if sqliteBoundArgsBytes(args) > sqliteBatchMaxBoundBytes && end-start > 1 {
			limit = (end-start)/2
			continue
		}
		args = append(args, w.generation)
		query := strings.Replace(sqliteReindexRowsSQL(end-start), "SELECT e.from_id", "SELECT e.id, e.view_gen, e.from_id", 1)
		err := w.read(ctx, tx, rows, &budget, query, args...)
		if tooManySQLVariables(err) && end-start > 1 {
			limit = (end-start)/2
			continue
		}
		if err != nil {
			w.fail(err)
			return nil
		}
		start = end
	}
	return rows
}

func (w *r51SQLiteWriter) read(ctx context.Context, tx *sql.Tx, out map[sqliteReindexKey]r51StoredEdge, budget *int, query string, args ...any) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if len(out) == r51MaxStatementKeys {
			return fmt.Errorf("SQLite witness read row limit")
		}
		var stored r51StoredEdge
		r := &stored.row
		k := &r.key
		if err := rows.Scan(&stored.id, &stored.generation, &k.fromID, &k.toID, &k.kind, &k.filePath, &k.line,
			&r.confidence, &r.confidenceLabel, &r.origin, &r.tier, &r.crossRepo, &r.meta,
			&r.resolveTerminal, &r.resolveTerminalReason, &r.semanticSource); err != nil {
			return err
		}
		if stored.id <= 0 || stored.generation != w.generation || out[*k].id != 0 || !r51SQLiteTextExact(*r) {
			return fmt.Errorf("SQLite witness row has ambiguous identity or text")
		}
		*budget -= resolvedConversionRowEstimate(sqliteReindexMutation{oldKey: *k, newRow: *r}) + 64
		if *budget < 0 {
			return fmt.Errorf("SQLite witness read byte limit")
		}
		out[*k] = stored
	}
	return rows.Err()
}

func r51SQLiteTextExact(row sqliteReindexRow) bool {
	for _, s := range []string{row.key.fromID, row.key.toID, row.key.kind, row.key.filePath,
		row.confidenceLabel, row.origin, row.tier, row.resolveTerminalReason.String, row.semanticSource.String} {
		if !utf8.ValidString(s) {
			return false
		}
	}
	return true
}

func r51EqualSQLiteValue(a, b sqliteReindexRow) bool {
	return math.Float64bits(a.confidence) == math.Float64bits(b.confidence) && equalSQLiteReindexRows(a, b)
}

func r51SQLiteStored(s r51StoredEdge) any {
	if s.id == 0 {
		return nil
	}
	return map[string]any{"id": s.id, "view_gen": s.generation, "value": r51SQLiteValue(s.row, true)}
}

// statement reconciles the actual RowsAffected, not an aggregate transaction
// delta. Row events remain tentative unless this exact window commits.
func (w *r51SQLiteWriter) statement(kind, transport string, offers []r51WriteOffer, before, after map[sqliteReindexKey]r51StoredEdge, affected int64) {
	if !w.active() {
		return
	}
	w.statements++
	w.event("statement", map[string]any{"stmt": w.statements, "kind": kind, "transport": transport, "rows_affected": affected, "offers": len(offers)})
	seen := make(map[sqliteReindexKey]bool, len(offers))
	changed := make(map[sqliteReindexKey]bool, len(offers))
	var applied int64
	for i, offer := range offers {
		oldKey, newKey := offer.key, offer.row.key
		var old, result, stationary r51StoredEdge
		outcome := "ignored"
		switch kind {
		case "insert":
			old, result = before[newKey], after[newKey]
			if old.id == 0 && !seen[newKey] {
				if result.id == 0 || !r51EqualSQLiteValue(result.row, offer.row) {
					w.fail(fmt.Errorf("insert lacks a unique first offered row"))
					return
				}
				outcome = "inserted"
				changed[newKey] = true
				applied++
			}
			seen[newKey] = true
		case "delete":
			old, result = before[oldKey], after[oldKey]
			if old.id != 0 && !seen[oldKey] && result.id == 0 {
				outcome = "deleted"
				changed[oldKey] = true
				applied++
			} else if old.id == 0 {
				outcome = "absent"
			}
			seen[oldKey] = true
		case "target-update":
			old, result, stationary = before[oldKey], after[newKey], before[newKey]
			if old.id != 0 && stationary.id == 0 {
				want := old.row
				want.key = newKey
				if result.id != old.id || after[oldKey].id != 0 || !r51EqualSQLiteValue(result.row, want) {
					w.fail(fmt.Errorf("target update lost the source row identity or payload"))
					return
				}
				outcome = "updated"
				changed[oldKey], changed[newKey] = true, true
				applied++
			} else if old.id == 0 {
				outcome = "absent"
			}
		case "update":
			old, result, stationary = before[oldKey], after[newKey], before[newKey]
			if old.id != 0 && result.id == old.id && stationary.id == 0 && after[oldKey].id == 0 && r51EqualSQLiteValue(result.row, offer.row) {
				outcome = "updated"
				changed[oldKey], changed[newKey] = true, true
				applied++
			} else if old.id == 0 {
				outcome = "absent"
			}
		}
		if !r51SQLiteTextExact(offer.row) || !r51SQLiteTextExact(sqliteReindexRow{key: oldKey}) {
			w.fail(fmt.Errorf("statement input text is not byte-exact"))
			return
		}
		var encoded any
		if kind != "delete" && kind != "target-update" {
			encoded = r51SQLiteValue(offer.row, true)
		}
		data := map[string]any{"stmt": w.statements, "statement_ordinal": i, "ordinal": offer.ordinal, "outcome": outcome,
			"old_key": r51SQLiteKey(oldKey), "encoded_offer": encoded, "logical_offer": graph.R51Edge(offer.logical),
			"before": r51SQLiteStored(old), "after": r51SQLiteStored(result), "stationary": r51SQLiteStored(stationary)}
		if kind == "target-update" {
			data["new_key"] = r51SQLiteKey(newKey)
		}
		w.event("statement-row", data)
		if w.drain {
			if kind != "insert" || outcome != "inserted" {
				w.fail(fmt.Errorf("drain slot %d did not materialize a new physical row", offer.ordinal))
				return
			}
			w.drainRows++
		}
	}
	for key, row := range before {
		if !changed[key] {
			other := after[key]
			if row.id != other.id || !r51EqualSQLiteValue(row.row, other.row) {
				w.fail(fmt.Errorf("unattributed statement preimage change"))
				return
			}
		}
	}
	for key := range after {
		if !changed[key] && before[key].id == 0 {
			w.fail(fmt.Errorf("unattributed statement postimage change"))
			return
		}
	}
	if applied != affected {
		w.fail(fmt.Errorf("statement reconciles %d of %d affected rows", applied, affected))
	}
}

// Read args produced by the native encoder, not a second metadata encoding.
func r51SQLiteBoundOffer(args []any, ordinal int, edge *graph.Edge) r51WriteOffer {
	row := sqliteReindexRow{
		key: sqliteReindexKey{args[1].(string), args[2].(string), args[3].(string), args[4].(string), args[5].(int)},
		confidence: args[6].(float64), confidenceLabel: args[7].(string), origin: args[8].(string), tier: args[9].(string),
		crossRepo: args[10].(int64), meta: args[11].([]byte), resolveTerminal: args[12].(sql.NullBool),
		resolveTerminalReason: args[13].(sql.NullString), semanticSource: args[14].(sql.NullString),
	}
	return r51WriteOffer{ordinal: ordinal, row: row, logical: edge}
}

func (w *r51SQLiteWriter) insertOffers(rows []sqliteReindexRow) []r51WriteOffer {
	if !w.active() {
		return nil
	}
	offers := make([]r51WriteOffer, len(rows))
	for i, row := range rows {
		offers[i] = r51WriteOffer{ordinal: row.r51Ordinal, row: row, logical: row.receiptEdge}
	}
	return offers
}

func (w *r51SQLiteWriter) deleteOffers(keys []sqliteReindexKey) []r51WriteOffer {
	if !w.active() {
		return nil
	}
	offers := make([]r51WriteOffer, len(keys))
	for i, key := range keys {
		ordinal := -1
		if w.targetOrdinals != nil {
			var found bool
			ordinal, found = w.targetOrdinals[key]
			if !found {
				w.fail(fmt.Errorf("target repair delete has no original offer"))
				return nil
			}
		}
		offers[i] = r51WriteOffer{ordinal: ordinal, key: key}
	}
	return offers
}

func r51OptionalWriter(writers []*r51SQLiteWriter) *r51SQLiteWriter {
	if len(writers) == 0 {
		return nil
	}
	return writers[0]
}

func (w *r51SQLiteWriter) batchOffers(offered, kept []*graph.Edge) {
	if w.drain {
		w.drainOffered = len(offered)
	}
	if len(offered) != len(kept) {
		w.ordinals = make([]int, 0, len(kept))
	}
	for i, edge := range offered {
		structural := edge != nil && graph.StructuralEdgeTargetInvalid(edge.Kind, edge.To)
		if !structural && w.ordinals != nil {
			w.ordinals = append(w.ordinals, i)
		}
		if structural || edge == nil || graph.IsProxyID(edge.From) || graph.IsProxyID(edge.To) {
			w.event("refused", map[string]any{"ordinal": i, "offer": graph.R51Edge(edge)})
			if w.drain {
				w.fail(fmt.Errorf("drain slot %d was refused by SQLite", i))
				return
			}
		}
	}
}

func (w *r51SQLiteWriter) ordinal(pos int) int {
	if w.ordinals != nil {
		return w.ordinals[pos]
	}
	return pos
}

func (w *r51SQLiteWriter) scoped(ctx context.Context, tx *sql.Tx, sources, kinds any) map[sqliteReindexKey]r51StoredEdge {
	if !w.active() {
		return nil
	}
	rows := make(map[sqliteReindexKey]r51StoredEdge)
	budget := r51MaxReadBytes
	err := w.read(ctx, tx, rows, &budget, `SELECT e.id, e.view_gen, e.from_id, e.to_id, e.kind, e.file_path, e.line,
		e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo,
		e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source
	FROM edges AS e
	WHERE from_id IN (SELECT CAST(value AS TEXT) FROM json_each(?))
	  AND kind IN (SELECT CAST(value AS TEXT) FROM json_each(?))
	  AND view_gen = ?`, sources, kinds, w.generation)
	if err != nil {
		w.fail(err)
		return nil
	}
	return rows
}
