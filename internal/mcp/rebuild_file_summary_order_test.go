package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser/languages"
)

func summaryOrderSQLite(t *testing.T, facts store_pebble.ParseFacts) *store_sqlite.Store {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "summary.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.AddBatchCheckedContext(t.Context(), facts.Nodes, facts.Edges))
	return store
}

func summaryOrderPayload(t *testing.T, srv *Server, file string) map[string]json.RawMessage {
	t.Helper()
	return usageWirePayload(t, srv, t.Context(), "get_file_summary", map[string]any{
		"path": file, "format": "json", "max_bytes": 0,
	}, 0)
}

func summaryOrderPinPayload(t *testing.T, facts store_pebble.ParseFacts) map[string]json.RawMessage {
	t.Helper()
	f := publishMVPUsageFixture(t, facts, store_pebble.FullProfile)
	got := summaryOrderPayload(t, usageWirePilotServer(t, f), facts.File.FilePath)
	usageWireStripRider(t, got, f)
	delete(got, "etag")
	return got
}

// The reducer reads both directions for each node before moving to the next
// node. Choose early sources for the outgoing case and early targets for
// the incoming case so the opposite scan cannot hide a wrong batch order.
func TestRebuildMVPFileSummarySQLiteOrder(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	type site struct {
		from, to string
		kind     graph.EdgeKind
		line     int
	}
	for _, tc := range []struct {
		name  string
		nodes []string
		rows  []site
	}{
		{
			name: "outgoing", nodes: []string{"z", "a", "Entry", "y"},
			rows: []site{
				{"Entry", "z", graph.EdgeCalls, 2},
				{"Entry", "y", graph.EdgeCalls, 5},
				{"Entry", "a", graph.EdgeReferences, 5},
			},
		},
		{
			name: "incoming", nodes: []string{"z", "v", "B", "w", "A"},
			rows: []site{
				{"w", "A", graph.EdgeCalls, 4}, // Lower D61 hash than z -> A.
				{"z", "A", graph.EdgeCalls, 5},
				{"v", "A", graph.EdgeReferences, 5},
				{"z", "B", graph.EdgeCalls, 6},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := "repo/order-" + tc.name + ".ts"
			id := func(name string) string { return file + "::" + name }
			facts := store_pebble.ParseFacts{EffectiveLanguage: "typescript", File: graph.FileMetaRow{FilePath: file, NodeCount: len(tc.nodes)}}
			for _, name := range tc.nodes {
				facts.Nodes = append(facts.Nodes, &graph.Node{ID: id(name), Name: name, Kind: graph.KindFunction, FilePath: file,
					RepoPrefix: "repo", Language: "typescript", StartLine: 1})
			}
			// Align insert order with line/kind for outgoing and kind/hash
			// within each incoming target. Native SQL has no ORDER BY here:
			// the unwrapped fresh SQLite reply below checks its actual order.
			var wantRows []summaryOrderRow
			for _, row := range tc.rows {
				facts.Edges = append(facts.Edges, &graph.Edge{From: id(row.from), To: id(row.to), Kind: row.kind, Line: row.line,
					FilePath: file, Origin: graph.OriginASTResolved, Confidence: 1})
				wantRows = append(wantRows, summaryOrderRow{id(row.from), id(row.to), row.kind, row.line})
			}
			native := summaryOrderPayload(t, serverForGraph(t, summaryOrderSQLite(t, facts)), file)
			delete(native, "etag")
			require.Equal(t, wantRows, summaryOrderRows(t, native), "fresh SQLite control order")
			got := summaryOrderPinPayload(t, facts)
			require.Equal(t, wantRows, summaryOrderRows(t, got), "pinned order must not sort by the opposite endpoint ID first")
			require.Equal(t, native, got, "wire fields must match byte-for-byte outside the pin rider and ETag")
		})
	}
}

type summaryOrderRow struct {
	From string         `json:"from"`
	To   string         `json:"to"`
	Kind graph.EdgeKind `json:"kind"`
	Line int            `json:"line"`
}

func summaryOrderRows(t *testing.T, body map[string]json.RawMessage) []summaryOrderRow {
	t.Helper()
	var rows []summaryOrderRow
	require.NoError(t, json.Unmarshal(body["edges"], &rows))
	return rows
}

// Force only the outgoing row order, inside the real SQLite read scope. This
// oracle uses the independently encoded persisted ID already used by usages
// tests, not the pin or any file-summary ordering code.
type summaryOrderForcedNative struct{ *store_sqlite.Store }

func (s summaryOrderForcedNative) WithFileEditingContextReader(ctx context.Context, fn func(context.Context, graph.FileEditingContextRows) error) error {
	return s.Store.WithFileEditingContextReader(ctx, func(ctx context.Context, rows graph.FileEditingContextRows) error {
		return fn(ctx, summaryOrderForcedRows{rows})
	})
}

type summaryOrderForcedRows struct{ graph.FileEditingContextRows }

func (r summaryOrderForcedRows) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	rows := r.FileEditingContextRows.GetOutEdgesByNodeIDs(ids)
	for _, batch := range rows {
		// The fixture has exactly one line and kind per source batch.
		slices.SortFunc(batch, func(a, b *graph.Edge) int {
			return bytes.Compare(usageWirePersistedID(a), usageWirePersistedID(b))
		})
	}
	return rows
}

func TestRebuildMVPFileSummaryD61SummaryRowOrder(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	for _, tc := range []struct {
		name, file, src string
		caller          string
		targets         [2]string
		kind            graph.EdgeKind
		origin          string
	}{
		{
			name: "calls", file: "repo/summary-order-calls.ts", caller: "Run", targets: [2]string{"a", "b"},
			kind: graph.EdgeCalls, origin: graph.OriginASTResolved,
			src: `function a() {}
function b() {}

function Run() {
  a(); b();
}
`,
		},
		{
			name: "jsx", file: "repo/order-jsx.tsx", caller: "App", targets: [2]string{"B", "Z"},
			kind: graph.EdgeRendersChild, origin: graph.OriginASTInferred,
			src: `function B() { return null; }
function Z() { return null; }

function App() {
  return <><B/><Z/></>;
}
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := languages.NewTypeScriptExtractor().Extract(tc.file, []byte(tc.src))
			require.NoError(t, err)
			id := func(name string) string { return tc.file + "::" + name }
			facts := store_pebble.ParseFacts{EffectiveLanguage: "typescript", File: graph.FileMetaRow{FilePath: tc.file}}
			for _, node := range parsed.Nodes {
				if node.ID == id(tc.caller) || node.ID == id(tc.targets[0]) || node.ID == id(tc.targets[1]) {
					node.RepoPrefix = "repo"
					facts.Nodes = append(facts.Nodes, node)
				}
			}
			require.Len(t, facts.Nodes, 3)
			facts.File.NodeCount = len(facts.Nodes)
			// Bind only the two selected parsed sites to their declarations.
			// Run/App precede both targets by ID, so their outgoing batch
			// is visible before either target's incoming batch.
			var parsedRows, sqliteOrder []summaryOrderRow
			for _, name := range tc.targets {
				sqliteOrder = append(sqliteOrder, summaryOrderRow{id(tc.caller), id(name), tc.kind, 5})
			}
			for _, edge := range parsed.Edges {
				if edge.Kind != tc.kind || edge.From != id(tc.caller) {
					continue
				}
				for _, name := range tc.targets {
					if edge.To != "unresolved::"+name {
						continue
					}
					resolved := *edge
					resolved.To, resolved.Origin, resolved.Confidence = id(name), tc.origin, 1
					facts.Edges = append(facts.Edges, &resolved)
					parsedRows = append(parsedRows, summaryOrderRow{resolved.From, resolved.To, resolved.Kind, resolved.Line})
				}
			}
			if tc.kind == graph.EdgeRendersChild {
				// JSX emits through a Go map; feed one concrete B,Z emission
				// to SQLite regardless of which order this parse picked.
				require.ElementsMatch(t, sqliteOrder, parsedRows)
				if facts.Edges[0].To != sqliteOrder[0].To {
					facts.Edges[0], facts.Edges[1] = facts.Edges[1], facts.Edges[0]
				}
			} else {
				require.Equal(t, sqliteOrder, parsedRows, "ordinary calls are emitted in source order")
			}
			store := summaryOrderSQLite(t, facts)
			native := summaryOrderPayload(t, serverForGraph(t, store), tc.file)
			forced := summaryOrderPayload(t, serverForGraph(t, summaryOrderForcedNative{store}), tc.file)
			got := summaryOrderPinPayload(t, facts)
			delete(native, "etag")
			delete(forced, "etag")

			require.Equal(t, sqliteOrder, summaryOrderRows(t, native), "concrete SQLite emission order")
			require.Equal(t, []summaryOrderRow{sqliteOrder[1], sqliteOrder[0]}, summaryOrderRows(t, got), "D61 summary row order")
			require.Equal(t, forced, got, "the forced D61 Native reply matches byte-for-byte")
			var nativeRows, pinnedRows []json.RawMessage
			require.NoError(t, json.Unmarshal(native["edges"], &nativeRows))
			require.NoError(t, json.Unmarshal(got["edges"], &pinnedRows))
			require.NotEqual(t, native["edges"], got["edges"], "distinct wire row order, not a first-winner change")
			require.ElementsMatch(t, nativeRows, pinnedRows, "same complete rendered rows")
			delete(native, "edges")
			delete(got, "edges")
			require.Equal(t, native, got, "only D61 summary row order differs after removing the pin rider and ETag")
		})
	}
}
