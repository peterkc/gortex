package store_sqlite

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestR51NativeWriteOccurrence(t *testing.T) {
	var baselineIDs []int64
	var baselineRows [][]*graph.Edge
	for _, capture := range []bool{false, true} {
		root := t.TempDir()
		var fault bool
		stop := errors.New("fixture rollback before commit")
		s, err := Open(filepath.Join(root, "graph.sqlite"), WithFaultHook(func(point FaultPoint) error {
			if fault && point == FaultPayloadWriteBeforeCommit {
				return stop
			}
			return nil
		}))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, s.Close()) })
		edge := func(from, to, origin string) *graph.Edge {
			return &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, FilePath: "fixture.go", Line: 7,
				Confidence: 0.5, Origin: origin, Meta: map[string]any{"tag": origin}}
		}
		old := edge("update", "unresolved::Old", "before")
		collision := edge("collide", "unresolved::Old", "delete-before")
		stationary := edge("collide", "destination", "stationary")
		rollback := edge("rollback", "unresolved::Old", "rollback-before")
		s.AddBatch(nil, []*graph.Edge{old, collision, stationary, rollback})
		id := func(e *graph.Edge) int64 {
			return reindexStoredEdgeID(t, s, sqliteReindexKey{e.From, e.To, string(e.Kind), e.FilePath, e.Line})
		}
		oldID, collisionID, stationaryID, rollbackID := id(old), id(collision), id(stationary), id(rollback)
		start := func(path string) {
			t.Helper()
			h := strings.Repeat("1", 64)
			require.NoError(t, graph.R51Start(path, graph.R51Header{Run: "fixture", Route: "direct",
				Native: "1a742a090f940dfcd9469f7bebda56352fc5edf3", Corpus: "fixture", Profile: "test",
				Manifest: h, Observer: h, Selection: h}, graph.R51Limits{Rows: 120, Bytes: 1 << 20, RowBytes: 16 << 10}))
			t.Cleanup(func() { if graph.R51Capturing() { _ = graph.R51Finish() } })
		}
		path := filepath.Join(root, "committed.ndjson")
		if capture {
			start(path)
		}
		moved := edge(old.From, "destination", "updated")
		repair := edge("missing", "destination", "repair-insert")
		stats, err := s.reindexEdgesSetOriented([]graph.EdgeReindex{
			{Edge: moved, OldTo: old.To},
			{Edge: edge(collision.From, stationary.To, "blocked"), OldTo: collision.To},
			{Edge: repair, OldTo: "unresolved::Missing"},
		})
		require.NoError(t, err)
		require.Equal(t, 1, stats.updatedRows)
		require.Equal(t, 1, stats.deletedRows)
		require.Equal(t, 1, stats.insertedRows)
		require.Equal(t, 3, stats.writeStatements())
		if capture {
			require.NoError(t, graph.R51Finish())
		}
		repairID := id(repair)
		require.Equal(t, oldID, id(moved))
		require.Equal(t, stationaryID, id(stationary))
		rollbackPath := filepath.Join(root, "rollback.ndjson")
		if capture {
			start(rollbackPath)
		}
		fault = true
		_, err = s.reindexEdgesSetOriented([]graph.EdgeReindex{{Edge: edge(rollback.From, "destination", "must-not-land"), OldTo: rollback.To}})
		require.ErrorIs(t, err, stop)
		fault = false
		if capture {
			require.ErrorContains(t, graph.R51Finish(), stop.Error())
		}
		require.Equal(t, rollbackID, id(rollback))
		ids := []int64{id(moved), id(stationary), repairID, id(rollback)}
		rows := [][]*graph.Edge{s.GetOutEdges(old.From), s.GetOutEdges(stationary.From), s.GetOutEdges(repair.From), s.GetOutEdges(rollback.From)}
		for _, group := range rows {
			require.Len(t, group, 1)
		}
		if !capture {
			baselineIDs, baselineRows = ids, rows
			continue
		}
		require.Equal(t, baselineIDs, ids)
		require.Equal(t, baselineRows, rows)
		checkR51StatementJournal(t, path, oldID, collisionID, stationaryID, repairID)
		data, err := os.ReadFile(rollbackPath)
		require.NoError(t, err)
		require.Contains(t, string(data), `"op":"statement-row"`)
		require.NotContains(t, string(data), `"op":"write-committed"`)
		require.NotContains(t, string(data), `"type":"footer"`)
	}
}

func checkR51StatementJournal(t *testing.T, path string, oldID, collisionID, stationaryID, repairID int64) {
	t.Helper()
	type stored struct {
		ID int64 `json:"id"`
		Value struct {
			Origin string `json:"origin"`
			Meta []byte `json:"meta_blob"`
		} `json:"value"`
	}
	type eventData struct {
		Window uint64 `json:"window"`
		Stmt int `json:"stmt"`
		Statements int `json:"statements"`
		Kind string `json:"kind"`
		Outcome string `json:"outcome"`
		Ordinal int `json:"ordinal"`
		RowsAffected int `json:"rows_affected"`
		Before *stored `json:"before"`
		After *stored `json:"after"`
		Stationary *stored `json:"stationary"`
	}
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var kinds []string
	var window uint64
	var committed bool
	var updates, deletes, inserts, blockedUpdates, ignoredRepair int
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var event struct {
			Producer string `json:"producer"`
			Op string `json:"op"`
			Data eventData `json:"data"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		if event.Producer != "sqlite.reindex-write" {
			continue
		}
		d := event.Data
		require.False(t, committed, "no statement may follow the commit marker")
		if window == 0 {
			window = d.Window
		}
		require.NotZero(t, window)
		require.Equal(t, window, d.Window)
		switch event.Op {
		case "statement":
			kinds = append(kinds, d.Kind)
			require.Equal(t, len(kinds), d.Stmt)
			require.Equal(t, 1, d.RowsAffected)
		case "statement-row":
			require.Equal(t, len(kinds), d.Stmt)
			switch d.Outcome {
			case "updated":
				updates++
				require.Equal(t, 1, d.Stmt)
				require.Zero(t, d.Ordinal)
				require.NotNil(t, d.Before)
				require.NotNil(t, d.After)
				require.Equal(t, oldID, d.Before.ID)
				require.Equal(t, oldID, d.After.ID)
				require.Equal(t, "before", d.Before.Value.Origin)
				require.Equal(t, "updated", d.After.Value.Origin)
				require.NotEmpty(t, d.Before.Value.Meta)
				require.NotEmpty(t, d.After.Value.Meta)
				require.NotEqual(t, d.Before.Value.Meta, d.After.Value.Meta)
			case "deleted":
				deletes++
				require.Equal(t, 2, d.Stmt)
				require.NotNil(t, d.Before)
				require.Equal(t, collisionID, d.Before.ID)
				require.Equal(t, "delete-before", d.Before.Value.Origin)
				require.Nil(t, d.After)
			case "inserted":
				inserts++
				require.Equal(t, 3, d.Stmt)
				require.Equal(t, 2, d.Ordinal)
				require.Nil(t, d.Before)
				require.NotNil(t, d.After)
				require.Equal(t, repairID, d.After.ID)
				require.Equal(t, "repair-insert", d.After.Value.Origin)
			case "ignored":
				if d.Stmt == 1 {
					blockedUpdates++
					require.Equal(t, 1, d.Ordinal)
					require.NotNil(t, d.Stationary)
					require.Equal(t, stationaryID, d.Stationary.ID)
					require.Equal(t, "stationary", d.Stationary.Value.Origin)
				}
				if d.Stmt == 3 && d.Ordinal == 0 {
					ignoredRepair++
					require.NotNil(t, d.Before)
					require.Equal(t, oldID, d.Before.ID)
					require.Equal(t, d.Before, d.After)
				}
			}
		case "write-committed":
			committed = true
			require.Equal(t, len(kinds), d.Statements)
		}
	}
	require.True(t, committed)
	require.Equal(t, []string{"update", "delete", "insert"}, kinds)
	require.Equal(t, []int{1, 1, 1, 1, 1}, []int{updates, deletes, inserts, blockedUpdates, ignoredRepair})
}

func TestR51NativeTargetOnlyWriteOccurrence(t *testing.T) {
	root := t.TempDir()
	var fault bool
	stop := errors.New("fixture compact target rollback")
	s, err := Open(filepath.Join(root, "graph.sqlite"), WithFaultHook(func(point FaultPoint) error {
		if fault && point == FaultPayloadWriteBeforeCommit { return stop }
		return nil
	}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	edge := func(from, to, origin string) *graph.Edge {
		return &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, FilePath: "fixture.go", Line: 7,
			Confidence: 0.625, ConfidenceLabel: "high", Origin: origin, Tier: "ast", CrossRepo: true,
			Meta: map[string]any{"payload": origin, "resolve_terminal": true,
				"resolve_terminal_reason": "known", "semantic_source": "lsp"}}
	}
	old := edge("moved", "unresolved::Old", "before")
	loser := edge("collision", "unresolved::Old", "loser")
	stationary := edge("collision", "destination", "incumbent")
	rollback := edge("rollback", "unresolved::Old", "rollback")
	missing := edge("missing", "unresolved::Missing", "missing")
	s.AddBatch(nil, []*graph.Edge{old, loser, stationary, rollback})
	id := func(e *graph.Edge) int64 {
		return reindexStoredEdgeID(t, s, sqliteReindexKey{e.From, e.To, string(e.Kind), e.FilePath, e.Line})
	}
	oldID, loserID, stationaryID, rollbackID := id(old), id(loser), id(stationary), id(rollback)
	job := func(e *graph.Edge) graph.UnresolvedEdgeTargetReindex {
		return graph.UnresolvedEdgeTargetReindex{Old: graph.EdgeIdentity{From: e.From, To: e.To, Kind: e.Kind, FilePath: e.FilePath, Line: e.Line}, NewTo: "destination"}
	}
	start := func(path string) {
		t.Helper()
		h := strings.Repeat("1", 64)
		require.NoError(t, graph.R51Start(path, graph.R51Header{Run: "fixture", Route: "direct",
			Native: "1a742a090f940dfcd9469f7bebda56352fc5edf3", Corpus: "fixture", Profile: "test", Manifest: h, Observer: h, Selection: h},
			graph.R51Limits{Rows: 120, Bytes: 1 << 20, RowBytes: 16 << 10}))
	}
	t.Cleanup(func() { if graph.R51Capturing() { _ = graph.R51Finish() } })
	path := filepath.Join(root, "committed-target.ndjson")
	start(path)
	stats, err := s.reindexUnresolvedEdgeTargetsOriented([]graph.UnresolvedEdgeTargetReindex{job(old), job(loser), job(missing)})
	require.NoError(t, err)
	require.Equal(t, 1, stats.updatedRows)
	require.Equal(t, 1, stats.deletedRows)
	require.Equal(t, 2, stats.writeStatements())
	require.NoError(t, graph.R51Finish())
	moved := *old
	moved.To = "destination"
	require.Equal(t, oldID, id(&moved))
	require.Equal(t, stationaryID, id(stationary))
	got := s.GetOutEdges(old.From)
	require.Len(t, got, 1)
	require.Equal(t, moved.To, got[0].To)
	require.Equal(t, old.Origin, got[0].Origin)
	require.Equal(t, old.Meta, got[0].Meta)
	got = s.GetOutEdges(loser.From)
	require.Len(t, got, 1)
	require.Equal(t, stationary.Origin, got[0].Origin)
	require.Equal(t, stationary.Meta, got[0].Meta)
	require.Empty(t, s.GetOutEdges(missing.From))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	type physical struct {
		ID int64 `json:"id"`
		Generation int64 `json:"view_gen"`
		Value map[string]json.RawMessage `json:"value"`
	}
	type row struct {
		Window uint64 `json:"window"`
		Stmt int `json:"stmt"`
		Ordinal int `json:"ordinal"`
		Outcome string `json:"outcome"`
		Kind string `json:"kind"`
		RowsAffected int `json:"rows_affected"`
		Statements int `json:"statements"`
		NewKey json.RawMessage `json:"new_key"`
		EncodedOffer json.RawMessage `json:"encoded_offer"`
		Before *physical `json:"before"`
		After *physical `json:"after"`
		Stationary *physical `json:"stationary"`
	}
	var updates, deletes, statements []row
	var committed bool
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var event struct { Producer string `json:"producer"`; Op string `json:"op"`; Data row `json:"data"` }
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		if event.Producer != "sqlite.reindex-write" { continue }
		require.False(t, committed)
		switch event.Op {
		case "statement": statements = append(statements, event.Data)
		case "statement-row":
			if event.Data.Stmt == 1 { updates = append(updates, event.Data) } else { deletes = append(deletes, event.Data) }
		case "write-committed":
			committed = true
			require.Equal(t, 2, event.Data.Statements)
			require.Equal(t, statements[0].Window, event.Data.Window)
		}
	}
	require.True(t, committed)
	require.Len(t, statements, 2)
	require.Equal(t, "target-update", statements[0].Kind)
	require.Equal(t, "delete", statements[1].Kind)
	require.Equal(t, 1, statements[0].RowsAffected)
	require.Equal(t, 1, statements[1].RowsAffected)
	require.Len(t, updates, 3)
	require.Len(t, deletes, 3)
	for i, r := range updates {
		require.Equal(t, i, r.Ordinal)
		require.Equal(t, statements[0].Window, r.Window)
		require.JSONEq(t, "null", string(r.EncodedOffer))
		require.NotEmpty(t, r.NewKey)
		require.Equal(t, i, deletes[i].Ordinal)
		require.Equal(t, r.Window, deletes[i].Window)
	}
	m := updates[0]
	require.Equal(t, "updated", m.Outcome)
	require.NotNil(t, m.Before)
	require.NotNil(t, m.After)
	require.Equal(t, oldID, m.Before.ID)
	require.Equal(t, oldID, m.After.ID)
	require.Equal(t, s.viewGen, m.After.Generation)
	require.JSONEq(t, `["moved","calls","destination","fixture.go",7]`, string(m.After.Value["key"]))
	require.JSONEq(t, string(m.NewKey), string(m.After.Value["key"]))
	delete(m.Before.Value, "key")
	delete(m.After.Value, "key")
	require.Equal(t, m.Before.Value, m.After.Value, "all physically stored payload columns must survive the target-only change")
	require.Equal(t, "ignored", updates[1].Outcome)
	require.Equal(t, loserID, updates[1].Before.ID)
	require.Equal(t, stationaryID, updates[1].Stationary.ID)
	require.Equal(t, updates[1].Stationary, updates[1].After)
	require.Equal(t, "absent", updates[2].Outcome)
	require.Nil(t, updates[2].Before)
	require.Equal(t, "deleted", deletes[1].Outcome)
	require.Equal(t, updates[1].Before, deletes[1].Before)
	require.Nil(t, deletes[1].After)
	require.Equal(t, "absent", deletes[0].Outcome)
	require.Equal(t, "absent", deletes[2].Outcome)

	rollbackPath := filepath.Join(root, "rollback-target.ndjson")
	start(rollbackPath)
	fault = true
	_, err = s.reindexUnresolvedEdgeTargetsOriented([]graph.UnresolvedEdgeTargetReindex{job(rollback)})
	fault = false
	require.ErrorIs(t, err, stop)
	require.ErrorContains(t, graph.R51Finish(), stop.Error())
	require.Equal(t, rollbackID, id(rollback))
	data, err = os.ReadFile(rollbackPath)
	require.NoError(t, err)
	require.Contains(t, string(data), `"kind":"target-update"`)
	require.NotContains(t, string(data), `"op":"write-committed"`)
	require.NotContains(t, string(data), `"type":"footer"`)
}
