package resolver

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestW3R53ProductGuardTraceBranches(t *testing.T) {
	const file = "bench/fixtures/di/nestjs/src/auth/auth.service.ts"
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("W3_OUT", t.TempDir())
	t.Setenv("W3_PRODUCT_CHILD", "1")
	var f rebuildGuardFixture
	f.node(file, file, "typescript", "", graph.KindFile, "auth.service.ts")
	f.node("caller", file, "typescript", "", graph.KindMethod, "caller")
	imported := "users/users.service.ts"
	f.node(imported, imported, "typescript", "", graph.KindFile, "users.service.ts")
	f.edge(file, imported, file, graph.EdgeImports, 1)
	f.node("keep", imported, "typescript", "", graph.KindMethod, "keep")
	f.node("drop", "outside/target.ts", "typescript", "", graph.KindMethod, "drop")
	f.job("caller", "keep", file, "unresolved::keep", graph.EdgeCalls, 9)
	f.moves = append(f.moves, f.moves[len(f.moves)-1]) // real repeated guard verdicts
	drop := f.job("caller", "drop", file, "unresolved::drop", graph.EdgeCalls, 17)
	drop.Meta["typed"] = int64(7)
	stationary := f.edge("caller", "unresolved::collide", file, graph.EdgeCalls, 9)
	stationary.Meta = map[string]any{"payload": "stationary wins"}
	f.job("caller", "drop", file, stationary.To, graph.EdgeCalls, 9)
	f.job("caller", "missing-target", file, "unresolved::missing", graph.EdgeCalls, 17)
	f.job("caller", "keep", file, "unresolved::excluded", graph.EdgeReferences, 17).Origin = graph.OriginASTResolved
	f.job("caller", "keep", file, "unresolved::outside", graph.EdgeCalls, 18)
	loser := f.job("caller", "drop", file, "unresolved::loser", graph.EdgeReferences, 9)
	winner := *loser
	winner.Meta = map[string]any{"resolution": "different live payload"}
	f.edges[len(f.edges)-1] = &winner

	b := rebuildFnPointerBuild(t)
	b.AddBatch(f.nodes, f.edges)
	g := newRebuildCrossPackageGuard(t.TempDir(), 1)
	defer func() { require.NoError(t, g.Close()) }()
	trace, err := store_pebble.W3R53StartProductGuardTrace()
	require.NoError(t, err)
	defer trace.Close()
	require.NoError(t, g.Append(t.Context(), f.moves))
	stats, err := g.Apply(t.Context(), b, true, nil)
	require.NoError(t, err)
	require.Equal(t, 2, stats.Reverted, "includes the losing attempt")
	require.Equal(t, 6, stats.Matched, "global matches: two repeated keeps, two reverts, one missing-target match, and the line 18 live keep")
	require.NoError(t, b.W3ProductPrivate(t.Context(), "after-main", false))

	data, err := trace.Finish()
	require.NoError(t, err)
	type observedEdge struct {
		From string           `json:"from"`
		Kind string           `json:"kind"`
		To string             `json:"to"`
		File string           `json:"file_path"`
		Line int              `json:"line"`
		ConfidenceBits uint64 `json:"confidence_bits"`
		Meta json.RawMessage  `json:"meta"`
	}
	type row struct {
		Stage string           `json:"stage"`
		Decision string        `json:"decision"`
		Reason string          `json:"reason"`
		OldTo string           `json:"old_to"`
		NewTo string           `json:"new_to"`
		Candidate observedEdge `json:"candidate"`
		CandidateSHA256 string `json:"candidate_sha256"`
		ExpectedSHA256 string  `json:"expected_sha256"`
	}
	var rows []row
	require.NoError(t, json.Unmarshal(data, &rows))
	var spooled, evaluated, next []row
	for _, r := range rows {
		require.Equal(t, file, r.Candidate.File)
		require.Contains(t, []int{17, 9}, r.Candidate.Line)
		require.Len(t, r.CandidateSHA256, 64)
		switch r.Stage {
		case "spool":
			spooled = append(spooled, r)
		case "guard":
			require.Empty(t, next)
			evaluated = append(evaluated, r)
		case "after-main":
			next = append(next, r)
		default:
			t.Fatalf("unexpected stage %q", r.Stage)
		}
	}
	require.Len(t, spooled, 7)
	require.Equal(t, "not_checked", spooled[5].Decision)
	require.Equal(t, "guard_candidate_job_rejected", spooled[5].Reason)
	require.Equal(t, "unresolved::loser", spooled[6].OldTo)
	require.Equal(t, "queued", spooled[6].Decision)
	require.Len(t, evaluated, 5, "selected trace has five guard rows at lines 9 and 17")
	require.Equal(t, evaluated[0], evaluated[1], "repeat must not be folded into one keep")
	require.Equal(t, "keep", evaluated[0].Decision)
	require.Equal(t, "import_closure_contains_target", evaluated[0].Reason)
	require.Equal(t, "revert", evaluated[2].Decision)
	require.Equal(t, "not_import_reachable_no_exception", evaluated[2].Reason)
	require.Equal(t, "drop", evaluated[2].Candidate.To)
	require.Equal(t, math.Float64bits(0.6), evaluated[2].Candidate.ConfidenceBits)
	require.JSONEq(t, `{"resolution":"name","payload":"source bytes","typed":7}`, string(evaluated[2].Candidate.Meta))
	require.Equal(t, "revert", evaluated[3].Decision)
	require.Equal(t, "indeterminate", evaluated[4].Decision)
	require.Equal(t, "caller_file_or_target_missing", evaluated[4].Reason)
	require.Empty(t, evaluated[4].ExpectedSHA256)

	// Locate broadly by the exact next edge identity first, then compare its
	// actual persisted bytes. The stationary target matches only the identity.
	for i, guard := range evaluated[:4] {
		target := guard.NewTo
		if guard.Decision == "revert" {
			target = guard.OldTo
		}
		var matches []row
		for _, n := range next {
			if n.Candidate.From == guard.Candidate.From && n.Candidate.Kind == guard.Candidate.Kind &&
				n.Candidate.File == guard.Candidate.File && n.Candidate.Line == guard.Candidate.Line && n.Candidate.To == target {
				matches = append(matches, n)
			}
		}
		require.Len(t, matches, 1)
		actual := matches[0]
		if i == 3 {
			require.NotEqual(t, guard.ExpectedSHA256, actual.CandidateSHA256)
			require.JSONEq(t, `{"payload":"stationary wins"}`, string(actual.Candidate.Meta))
			continue
		}
		require.Equal(t, guard.ExpectedSHA256, actual.CandidateSHA256)
		if guard.Decision == "revert" {
			require.Zero(t, actual.Candidate.ConfidenceBits)
			require.JSONEq(t, `{"payload":"source bytes","typed":7,"guard_reverted":true}`, string(actual.Candidate.Meta))
		}
	}
}

func TestW3R53ProductGuardTraceBound(t *testing.T) {
	trace, err := store_pebble.W3R53StartProductGuardTrace()
	require.NoError(t, err)
	defer trace.Close()
	e := &graph.Edge{From: "source", To: "target", Kind: graph.EdgeCalls, Line: 17,
		FilePath: "bench/fixtures/di/nestjs/src/auth/auth.service.ts", Meta: map[string]any{"large": strings.Repeat("x", 16 << 10)}}
	trace.Record("spool", "queued", "guard_candidate_job_accepted", "unresolved::target", e.To, trace.Snapshot(e))
	data, err := trace.Finish()
	require.ErrorContains(t, err, "byte limit exceeded")
	require.Nil(t, data, "never present an incomplete capture as evidence")
}
