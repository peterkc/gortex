package resolver

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestW3R53ProductCandidateObservation(t *testing.T) {
	const file = "bench/fixtures/di/nestjs/src/auth/auth.service.ts"
	const issue = file + "::AuthService.issueToken"
	const validate = file + "::AuthService.validate"
	const oldTo = "unresolved::*.findOne"
	start := func(t *testing.T) *store_pebble.W3R53ProductGuardTrace {
		t.Helper()
		trace, err := store_pebble.W3R53StartProductGuardTrace()
		require.NoError(t, err)
		t.Cleanup(trace.Close)
		return trace
	}
	t.Run("ordered operands and closure", func(t *testing.T) {
		trace := start(t)
		var f rebuildGuardFixture
		f.node(file, file, "typescript", "", graph.KindFile, "auth.service.ts")
		f.node(issue, file, "typescript", "", graph.KindMethod, "issueToken")
		f.node(validate, "detached/no-file.ts", "typescript", "", graph.KindMethod, "validate")
		const imported = "service/users.ts"
		f.node(imported, imported, "typescript", "", graph.KindFile, "users.ts")
		f.edge(file, imported, file, graph.EdgeImports, 2)
		near := f.node("z-near", imported, "typescript", "", graph.KindMethod, "findOne")
		far := f.node("a-far", "outside/far.ts", "typescript", "", graph.KindMethod, "findOne")
		local := f.node("local", file, "typescript", "", graph.KindMethod, "local")
		f.job(issue, local.ID, file, oldTo, graph.EdgeCalls, 17)
		f.job(issue, far.ID, file, oldTo, graph.EdgeCalls, 17)
		f.job(validate, far.ID, file, oldTo, graph.EdgeCalls, 9)
		b := rebuildFnPointerBuild(t)
		b.AddBatch(f.nodes, f.edges)
		frontier := rebuildLinkFrontier{view: b.RebuildView()}
		site := graph.Edge{From: issue, To: oldTo, FilePath: file, Kind: graph.EdgeCalls, Line: 17,
			Meta: map[string]any{"receiver_type": "Missing", "member_call": true}}
		for _, excluded := range []graph.Edge{
			{From: issue, To: oldTo, FilePath: file, Kind: graph.EdgeCalls, Line: 9},
			{From: issue, To: oldTo, FilePath: file, Kind: graph.EdgeReferences, Line: 17},
			{From: issue, To: oldTo, FilePath: "other/" + file, Kind: graph.EdgeCalls, Line: 17},
			{From: issue, To: oldTo, FilePath: file, Kind: graph.EdgeCalls, Line: 18},
		} {
			require.Nil(t, trace.Candidate(graph.EdgeIdentityFor(&excluded), "unexpected", nil))
		}
		q, err := prepareRebuildMember(t.Context(), &frontier, &site, "findOne")
		require.NoError(t, err)
		// Supply an ordered stream to the real reducer. The repeated far row
		// must remain visible even though the direct-import group excludes it.
		for _, n := range []*graph.Node{far, near, far} {
			require.NoError(t, q.consider(n))
		}
		require.NoError(t, q.finishRow())
		require.Equal(t, near.ID, site.To)

		guard := newRebuildCrossPackageGuard(t.TempDir(), 1<<20)
		t.Cleanup(func() { require.NoError(t, guard.Close()) })
		require.NoError(t, guard.Append(t.Context(), f.moves))
		_, err = guard.Apply(t.Context(), b, false, nil)
		require.NoError(t, err)
		data, err := trace.Candidates()
		require.NoError(t, err)
		var rows []struct {
			Stage   string         `json:"stage"`
			Attempt int            `json:"attempt"`
			Key     []any          `json:"key"`
			Facts   map[string]any `json:"facts"`
		}
		require.NoError(t, json.Unmarshal(data, &rows))
		var ordered []any
		var selection, endpoint, closureEndpoint map[string]any
		closure := make(map[int][]string)
		callerByAttempt := make(map[int]string)
		for _, row := range rows {
			switch row.Stage {
			case "member_candidate":
				ordered = append(ordered, row.Facts["id"], row.Facts["direct_directory_member"])
			case "member_finish":
				selection = row.Facts
			case "direct_import_endpoint":
				endpoint = row.Facts
			case "guard_closure_import_endpoint":
				closureEndpoint = row.Facts
			case "guard_lookup":
				require.Len(t, row.Key, 5)
				callerByAttempt[row.Attempt] = row.Key[0].(string) + " " + row.Key[2].(string)
			case "guard_closure_caller":
				value, ok := row.Facts["found"].(bool)
				require.True(t, ok)
				if value {
					closure[row.Attempt] = append(closure[row.Attempt], "found")
				} else {
					closure[row.Attempt] = append(closure[row.Attempt], "missing")
				}
			case "guard_closure_reachable":
				require.Equal(t, false, row.Facts["reachable"])
				require.Equal(t, "outside", row.Facts["target_directory"])
				closure[row.Attempt] = append(closure[row.Attempt], "false")
			}
		}
		require.Equal(t, []any{far.ID, false, near.ID, true, far.ID, false}, ordered)
		require.Equal(t, map[string]any{"branch": "locality_first_method", "to": near.ID, "origin": graph.OriginTextMatched}, selection)
		require.Equal(t, map[string]any{"source_file": file, "target_file": imported, "placement": "found"}, endpoint)
		require.Equal(t, map[string]any{"source_file": file, "target_file": imported}, closureEndpoint)
		require.Len(t, callerByAttempt, 3)
		actual := make(map[string][]string)
		for i, caller := range callerByAttempt {
			actual[caller] = closure[i]
		}
		require.Equal(t, map[string][]string{issue + " local": nil, issue + " a-far": {"found", "false"}, validate + " a-far": {"missing"}}, actual)
	})
	t.Run("capture limit", func(t *testing.T) {
		trace := start(t)
		key := graph.EdgeIdentity{From: issue, To: oldTo, FilePath: file, Kind: graph.EdgeCalls, Line: 17}
		trace.Candidate(key, "oversized", map[string]any{"value": strings.Repeat("x", 16<<10)})
		data, err := trace.Candidates()
		require.ErrorContains(t, err, "byte limit exceeded")
		require.Nil(t, data)
		legacy, err := trace.Finish()
		require.NoError(t, err)
		require.Equal(t, "[]", string(legacy))
	})
}
