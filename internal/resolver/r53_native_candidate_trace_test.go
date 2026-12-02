package resolver

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestR53NativeCandidateTrace(t *testing.T) {
	const path = "bench/fixtures/di/nestjs/src/auth/auth.service.ts"
	const placeholder = "unresolved::*.findOne"
	g := graph.New()
	r := New(g)
	caller := &graph.Node{ID: path+"::AuthService.issueToken", Name: "issueToken", FilePath: path, Kind: graph.KindMethod, Language: "typescript"}
	control := &graph.Node{ID: path+"::AuthService.validate", Name: "validate", FilePath: path, Kind: graph.KindMethod, Language: "typescript"}
	other := &graph.Node{ID: "angular/users.ts::UsersService.findOne", Name: "findOne", FilePath: "angular/users.ts", Kind: graph.KindMethod, Language: "typescript", Meta: map[string]any{"receiver": "UsersService"}}
	winner := &graph.Node{ID: "nest/users.ts::UsersService.findOne", Name: "findOne", FilePath: "nest/users.ts", Kind: graph.KindMethod, Language: "typescript", Meta: map[string]any{"receiver": "UsersService"}}
	for _, n := range []*graph.Node{caller, control, other, winner} {
		g.AddNode(n)
	}
	r.nodeByID = map[string]*graph.Node{caller.ID: caller, control.ID: control, other.ID: other, winner.ID: winner}
	scope, _ := resolverNameScope("", "typescript")
	r.nodesByRepoLanguageName = map[resolverNameLookupScope]map[string][]*graph.Node{scope: {"findOne": {other, winner, winner}}}
	r.reachableDirsByFile = map[string]map[string]struct{}{path: {"nest": {}}}
	trace, err := graph.R53StartNativeCandidateTrace()
	require.NoError(t, err)
	defer trace.Close()
	_, err = graph.R53StartNativeCandidateTrace()
	require.Error(t, err)
	call := func(from string, line int) *graph.Edge {
		e := &graph.Edge{From: from, FilePath: path, Line: line, Kind: graph.EdgeCalls, To: placeholder, Meta: map[string]any{"receiver_type": "UsersService"}}
		var stats ResolveStats
		r.resolveMethodCall(e, "findOne", &stats)
		require.Equal(t, 1, stats.Resolved)
		return e
	}
	selected := call(caller.ID, 17)
	require.Equal(t, winner.ID, selected.To)
	require.Equal(t, graph.OriginTextMatched, selected.Origin)
	// The same raw list, but no reachable method: the real filter passes all
	// candidates through. Exact receiver uniqueness fails; first method wins.
	r.reachableDirsByFile[path] = map[string]struct{}{"unrelated": {}}
	baseline := call(control.ID, 9)
	require.Equal(t, other.ID, baseline.To)
	_ = call(caller.ID, 9) // Same path/line but wrong caller, excluded.
	g.AddEdge(selected)
	g.AddEdge(baseline)
	jobs := []reindexJob{
		{edge: selected, oldTo: placeholder, oldKind: graph.EdgeCalls, newTo: selected.To, kind: graph.EdgeCalls, origin: selected.Origin},
		{edge: baseline, oldTo: placeholder, oldKind: graph.EdgeCalls, newTo: baseline.To, kind: graph.EdgeCalls, origin: baseline.Origin},
	}
	closure := map[string]map[string]struct{}{path: {"nest": {}}}
	require.Equal(t, 1, r.guardCrossPackageCallEdges(jobs, closure))
	require.Equal(t, winner.ID, selected.To)
	require.Equal(t, placeholder, baseline.To)
	// The serialized operand must not follow later mutations of the live slice/node.
	winner.ID = "changed-after-observation"
	data, err := trace.Finish()
	require.NoError(t, err)
	var got struct {
		Schema string `json:"schema"`
		Rows []struct {
			Site struct { Line int `json:"line"`; From string `json:"from"` } `json:"site"`
			Attempt int `json:"attempt"`
			Event string `json:"event"`
			Operands json.RawMessage `json:"operands"`
		} `json:"rows"`
	}
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, "w3-r53-native-candidate-trace/v1", got.Schema)
	rows := func(event string, line int) []json.RawMessage {
		out := []json.RawMessage{}
		for _, row := range got.Rows {
			if row.Event == event && row.Site.Line == line {
				out = append(out, row.Operands)
			}
		}
		return out
	}
	check := func(event string, line int, expected string) {
		t.Helper()
		items := rows(event, line)
		require.Len(t, items, 1, event)
		require.JSONEq(t, expected, string(items[0]))
	}
	for _, line := range []int{9, 17} {
		check("raw_candidates", line, `["angular/users.ts::UsersService.findOne","nest/users.ts::UsersService.findOne","nest/users.ts::UsersService.findOne"]`)
		check("pick", line, `"locality_first_method"`)
		check("typed_exact_unique", line, `{"result":false,"inputs":null}`)
	}
	check("reachability_filtered", 17, `["nest/users.ts::UsersService.findOne","nest/users.ts::UsersService.findOne"]`)
	check("reachability_filtered", 9, `["angular/users.ts::UsersService.findOne","nest/users.ts::UsersService.findOne","nest/users.ts::UsersService.findOne"]`)
	check("reachability_empty_fallback", 17, `{"result":false,"inputs":null}`)
	check("reachability_empty_fallback", 9, `{"result":true,"inputs":null}`)
	check("method_end", 17, `["nest/users.ts::UsersService.findOne","text_matched","calls"]`)
	check("method_end", 9, `["angular/users.ts::UsersService.findOne","text_matched","calls"]`)
	check("guard_closure_member", 17, `["nest/users.ts::UsersService.findOne","nest",true]`)
	check("guard_closure_member", 9, `["angular/users.ts::UsersService.findOne","angular",false]`)
	require.Empty(t, rows("guard_lone_member_keep", 17)) // skipped, not false
	check("guard_lone_member_keep", 9, `["angular/users.ts::UsersService.findOne",false]`)
	for _, row := range got.Rows {
		if row.Attempt != 0 {
			if row.Site.Line == 17 {
				require.Equal(t, caller.ID, row.Site.From)
				require.Equal(t, 1, row.Attempt)
			} else {
				require.Equal(t, control.ID, row.Site.From)
				require.Equal(t, 2, row.Attempt)
			}
		}
	}
	_, err = trace.Finish()
	require.Error(t, err)

	t.Run("fail_closed", func(t *testing.T) {
		missing, err := graph.R53StartNativeCandidateTrace()
		require.NoError(t, err)
		defer missing.Close()
		data, err := missing.Finish()
		require.ErrorContains(t, err, "missing completed method")
		require.Nil(t, data)

		for _, tc := range []struct {
			name    string
			count   int
			payload string
			wantErr string
		}{
			// Two completed methods plus 1023 small rows exceed only the row limit.
			{"row_limit", 1023, "", "row limit exceeded"},
			// Sixteen 8 KiB payloads exceed the total byte limit, not the per-row limit.
			{"byte_limit", 15, strings.Repeat("x", 8<<10), "byte limit exceeded"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				overflow, err := graph.R53StartNativeCandidateTrace()
				require.NoError(t, err)
				defer overflow.Close()
				// Complete both methods so a missed limit cannot fail for missing observations.
				for _, edge := range []*graph.Edge{
					{From: control.ID, FilePath: path, Line: 9, Kind: graph.EdgeCalls},
					{From: caller.ID, FilePath: path, Line: 17, Kind: graph.EdgeCalls},
				} {
					probe := graph.R53BeginNativeCandidate(edge)
					require.NotNil(t, probe)
					probe.Record("method_end", nil)
				}
				for i := 0; i < tc.count; i++ {
					graph.R53NativeCandidateFile(path, "test", tc.payload)
				}
				data, err := overflow.Finish()
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, data)
			})
		}
	})
}
