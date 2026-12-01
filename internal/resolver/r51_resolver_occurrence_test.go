package resolver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type r51ResolverEvent struct {
	Type string `json:"type"`
	Producer string `json:"producer"`
	Op string `json:"op"`
	Data map[string]any `json:"data"`
}

func r51ResolverStart(t *testing.T, root, route string) string {
	t.Helper()
	journal := filepath.Join(root, "lineage.ndjson")
	h := strings.Repeat("1", 64)
	require.NoError(t, graph.R51Start(journal, graph.R51Header{Run: "fixture", Route: route,
		Native: "511e5b3c87bcdad2aebbc1df98d5ca69ceb01ec5", Corpus: "fixture", Profile: "test", Manifest: h, Observer: h, Selection: h},
		graph.R51Limits{Rows: 500, Bytes: 4<<20, RowBytes: 128<<10}))
	t.Cleanup(func() { if graph.R51Capturing() { _ = graph.R51Finish() } })
	return journal
}

func r51ResolverFinish(t *testing.T, journal string) []r51ResolverEvent {
	t.Helper()
	require.NoError(t, graph.R51Finish())
	data, err := os.ReadFile(journal)
	require.NoError(t, err)
	var events []r51ResolverEvent
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var event r51ResolverEvent
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		events = append(events, event)
	}
	require.GreaterOrEqual(t, len(events), 2)
	require.Equal(t, "header", events[0].Type)
	require.Equal(t, "footer", events[len(events)-1].Type)
	return events[1:len(events)-1]
}

func r51RunTokenFixture(t *testing.T, capture bool) ([]string, []r51ResolverEvent) {
	t.Helper()
	r := New(graph.New())
	source := &graph.Node{ID: "caller", Kind: graph.KindFunction, Name: "caller", FilePath: "repo/same/c.ts", RepoPrefix: "repo", Language: "typescript"}
	r.nodeByID = map[string]*graph.Node{"caller": source}
	scope, _ := resolverNameScope("repo", "typescript")
	nodes := []*graph.Node{
		{ID: "other", Name: "TOKEN", FilePath: "repo/else/a.ts", RepoPrefix: "repo", Kind: graph.KindVariable, Language: "typescript"},
		{ID: "winner", Name: "TOKEN", FilePath: "repo/same/b.ts", RepoPrefix: "repo", Kind: graph.KindVariable, Language: "typescript"},
		{ID: "suffix", Name: "TOKEN", FilePath: "repo/same/d.ts", RepoPrefix: "repo", Kind: graph.KindVariable, Language: "typescript"},
	}
	r.nodesByRepoLanguageName = map[resolverNameLookupScope]map[string][]*graph.Node{scope: {"TOKEN": nodes}}
	journal := ""
	if capture { journal = r51ResolverStart(t, t.TempDir(), "shadow") }
	var targets []string
	for i, candidates := range [][]*graph.Node{nodes, nodes[:1], nil} {
		r.nodesByRepoLanguageName[scope]["TOKEN"] = candidates
		edge := &graph.Edge{From: source.ID, To: "unresolved::TOKEN", Kind: graph.EdgeProvides, FilePath: source.FilePath, Line: 3+i}
		var stats ResolveStats
		r.resolveTokenRef(edge, "TOKEN", &stats, r51TokenOccurrence{Window: graph.R51Window(), Ordinal: i})
		targets = append(targets, edge.To)
	}
	if capture { return targets, r51ResolverFinish(t, journal) }
	return targets, nil
}

func r51ValidTokenElection(data map[string]any) bool {
	if data["closed"] != true || data["repo"] != "repo" || data["language_key"] != "family:web" { return false }
	rows, ok := data["candidates"].([]any)
	if !ok { return false }
	for i, item := range rows {
		row, ok := item.(map[string]any)
		if !ok || row["ordinal"] != float64(i) { return false }
		if row["examined"] != (float64(i) < data["examined_count"].(float64)) { return false }
	}
	return true
}

func TestR51ResolverTokenElection(t *testing.T) {
	off, _ := r51RunTokenFixture(t, false)
	on, events := r51RunTokenFixture(t, true)
	require.Equal(t, []string{"winner", "other", "unresolved::TOKEN"}, off)
	require.Equal(t, off, on)
	var elections []map[string]any
	for _, row := range events {
		if row.Producer == "resolver.token" && row.Op == "election" { elections = append(elections, row.Data) }
	}
	require.Len(t, elections, 3)
	for i, data := range elections {
		require.True(t, r51ValidTokenElection(data))
		require.Equal(t, []string{"first-same-dir", "first-fallback-after-exhaustion", "empty"}[i], data["stop"])
		require.Equal(t, []float64{2, 1, 0}[i], data["examined_count"])
		require.Equal(t, []float64{1, 0, -1}[i], data["selected_ordinal"])
		require.Equal(t, on[i], data["selected_to"])
	}
	rows := elections[0]["candidates"].([]any)
	require.Len(t, rows, 3)
	require.Equal(t, "suffix", rows[2].(map[string]any)["node"].(map[string]any)["id"])
	require.Equal(t, false, rows[2].(map[string]any)["examined"])
	// Offline replay over the surviving frozen suffix. No second lookup.
	callerDir := elections[0]["caller_dir"]
	var selected string
	for i, item := range rows {
		if i == 1 { continue }
		node := item.(map[string]any)["node"].(map[string]any)
		if filePathDir(node["file_path"].(string)) == callerDir { selected = node["id"].(string); break }
	}
	require.Equal(t, "suffix", selected)
	elections[0]["repo"] = "alien"
	require.False(t, r51ValidTokenElection(elections[0]))
	elections[0]["repo"] = "repo"
	delete(rows[2].(map[string]any), "ordinal")
	require.False(t, r51ValidTokenElection(elections[0]))
}

func r51RunCompactFixture(t *testing.T, route string, capture bool) (map[int]json.RawMessage, []r51ResolverEvent) {
	t.Helper()
	root := t.TempDir()
	var g graph.Store = graph.New()
	if route == "direct" {
		s, err := store_sqlite.Open(filepath.Join(root, "fixture.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, s.Close()) })
		g = s
	}
	for _, n := range []*graph.Node{
		{ID: "unique", Name: "unique", Kind: graph.KindFunction, FilePath: "src.go", StartLine: 11, Language: "go"},
		{ID: "ambig-f", Name: "ambig", Kind: graph.KindFunction, FilePath: "src.go", StartLine: 12, Language: "go"},
		{ID: "ambig-m", Name: "ambig", Kind: graph.KindMethod, FilePath: "src.go", StartLine: 13, Language: "go"},
		{ID: "alien", Name: "unique", Kind: graph.KindFunction, FilePath: "alien.go", StartLine: 14, Language: "go"},
		{ID: "caller", Name: "caller", Kind: graph.KindFunction, FilePath: "src.go", StartLine: 1, Language: "go"},
	} { g.AddNode(n) }
	for i, name := range []string{"unique", "ambig", "empty"} {
		e := fnValueCandidateEdge("caller", name, "src.go", i+2)
		if i == 1 { e.To = "repo::"+e.To }
		g.AddEdge(e)
	}
	var journal string
	if capture { journal = r51ResolverStart(t, root, route) }
	require.Equal(t, 2, ResolveFnValueCallbacks(g))
	var events []r51ResolverEvent
	if capture { events = r51ResolverFinish(t, journal) }
	landed := make(map[int]json.RawMessage)
	for _, e := range g.GetOutEdges("caller") {
		if e.Meta["via"] != fnValueRegistrationVia { continue }
		b, err := json.Marshal(graph.R51Edge(e))
		require.NoError(t, err)
		landed[e.Line] = b
	}
	return landed, events
}

func r51CompactProjectionMatch(probe, full r51ResolverEvent, route string) bool {
	if probe.Producer != "fn-value" || full.Producer != "fn-value."+route ||
		probe.Data["window"] != full.Data["window"] || probe.Data["ordinal"] != full.Data["ordinal"] { return false }
	p := probe.Data["node_projection"].(map[string]any)
	q := full.Data["projection"].(map[string]any)
	n := full.Data["node"].(map[string]any)
	return p["ID"] == q["ID"] && p["ID"] == n["id"] && p["Kind"] == q["Kind"] && p["Kind"] == n["kind"] &&
		p["Name"] == q["Name"] && p["Name"] == n["name"] && p["FilePath"] == q["FilePath"] && p["FilePath"] == n["file_path"]
}

func TestR51CompactCallbackOccurrence(t *testing.T) {
	for _, route := range []string{"shadow", "direct"} {
		t.Run(route, func(t *testing.T) {
			off, _ := r51RunCompactFixture(t, route, false)
			on, events := r51RunCompactFixture(t, route, true)
			require.Len(t, off, 2)
			require.Equal(t, off, on)
			var probes, full []r51ResolverEvent
			pairs := make(map[string]float64)
			var legacy, closed, scanKept, offers int
			var directScans, directInputs int
			for _, event := range events {
				d := event.Data
				switch event.Op {
				case "projection-candidate": probes = append(probes, event)
				case "projection-full": full = append(full, event)
				case "projection-closed": require.Equal(t, true, d["quiet"]); closed++
				case "projection-pair-closed":
					require.Equal(t, true, d["quiet"])
					require.Equal(t, true, d["witnessed"])
					require.Equal(t, "src.go", d["file"])
					pairs[d["name"].(string)] = d["count"].(float64)
				case "legacy-closed":
					require.Equal(t, "ambig", d["name"])
					require.Equal(t, true, d["quiet"])
					rows := d["candidates"].([]any)
					require.Equal(t, float64(len(rows)), float64(4))
					chosen := rows[int(d["examined_count"].(float64))-1].(map[string]any)["node"].(map[string]any)["id"]
					require.Equal(t, chosen, d["selected"])
					legacy++
				case "scan-kept": scanKept++
				case "candidate-offer": offers++
				case "placeholder-scan-closed": require.Equal(t, true, d["quiet"]); directScans++
				case "placeholder-input": require.Greater(t, d["physical_id"].(float64), float64(0)); directInputs++
				}
			}
			require.Equal(t, map[string]float64{"unique": 1, "ambig": 2, "empty": 0}, pairs)
			require.Len(t, probes, 3)
			require.Len(t, full, 3)
			require.Equal(t, 1, closed)
			require.Equal(t, 1, legacy)
			require.Equal(t, 3, scanKept)
			require.Equal(t, 2, offers)
			if route == "direct" { require.Equal(t, 2, directScans); require.Equal(t, 3, directInputs) }
			for i := range probes { require.True(t, r51CompactProjectionMatch(probes[i], full[i], route)) }
			bad := full[0]
			for _, key := range []string{"window", "ordinal"} {
				old := bad.Data[key]
				bad.Data[key] = float64(-1)
				require.False(t, r51CompactProjectionMatch(probes[0], bad, route))
				bad.Data[key] = old
			}
			bad.Data["projection"].(map[string]any)["FilePath"] = "alien.go"
			require.False(t, r51CompactProjectionMatch(probes[0], bad, route))
			require.False(t, r51CompactProjectionMatch(probes[0], full[0], "wrong-route"))
		})
	}
}
