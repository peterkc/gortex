package resolver

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestR53NativeGuardTraceKeepsMultiplicityAndFrozenCandidates(t *testing.T) {
	const (
		path        = "bench/fixtures/di/nestjs/src/auth/auth.service.ts"
		from        = path + "::AuthService.validateUser"
		placeholder = "unresolved::*.findOne"
		keep        = path + "::UsersService.findOne"
		revert      = "elsewhere/users.ts::UsersService.findOne"
		skip        = path + "::AuthService.validate"
		ambiguous   = "synthetic::UsersService.findOne"
	)
	g := graph.New()
	for id, file := range map[string]string{from: path, keep: path, revert: "elsewhere/users.ts", skip: path, ambiguous: ""} {
		g.AddNode(&graph.Node{ID: id, FilePath: file, Kind: graph.KindMethod, Language: "typescript"})
	}
	job := func(to string, line int, origin string) reindexJob {
		e := &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, FilePath: path, Line: line,
			Confidence: 0.625, Origin: origin, Meta: map[string]any{"resolution": "name_only", "slot": 7}}
		g.AddEdge(e)
		return reindexJob{edge: e, oldTo: placeholder, oldKind: graph.EdgeCalls, newTo: to,
			kind: graph.EdgeCalls, confidence: 0.625, origin: origin}
	}
	k := job(keep, 17, graph.OriginTextMatched)
	r := job(revert, 17, graph.OriginTextMatched)
	s := job(skip, 9, graph.OriginASTResolved)
	a := job(ambiguous, 9, graph.OriginTextMatched)

	trace, err := graph.R53StartNativeGuardTrace()
	require.NoError(t, err)
	defer trace.Close()
	spool, err := newResolveGuardSpool()
	require.NoError(t, err)
	defer spool.close()
	require.NoError(t, spool.appendJobs([][]reindexJob{{k, k, r, s, a}}))
	records, done, err := spool.nextPage(resolvePendingPageRows)
	require.NoError(t, err)
	require.True(t, done)
	jobs := guardJobsFromRecords(g, records)
	require.Len(t, jobs, 4)
	closure := map[string]map[string]struct{}{path: {filePathDir(path): {}}}
	require.Equal(t, 1, New(g).guardCrossPackageCallEdges(jobs, closure))
	require.Equal(t, keep, k.edge.To)
	require.Equal(t, placeholder, r.edge.To)
	require.Equal(t, true, r.edge.Meta["guard_reverted"])
	require.Equal(t, skip, s.edge.To)
	require.Equal(t, ambiguous, a.edge.To)
	k.edge.Meta["slot"] = 99

	data, err := trace.Finish()
	require.NoError(t, err)
	var got struct {
		Schema string `json:"schema"`
		Rows   []struct {
			Stage     string          `json:"stage"`
			Decision  string          `json:"decision"`
			Reason    string          `json:"reason"`
			OldTo     string          `json:"old_to"`
			OldKind   graph.EdgeKind  `json:"old_kind"`
			NewTo     string          `json:"new_to"`
			Candidate json.RawMessage `json:"candidate"`
		} `json:"rows"`
	}
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, "w3-r53-native-guard-trace/v1", got.Schema)
	want := []struct {
		stage, decision, reason, to string
		line                        int
		origin                      string
	}{
		{"spool", "queued", "guard_candidate_job_accepted", keep, 17, "text_matched"},
		{"spool", "queued", "guard_candidate_job_accepted", keep, 17, "text_matched"},
		{"spool", "queued", "guard_candidate_job_accepted", revert, 17, "text_matched"},
		{"spool", "not_checked", "guard_candidate_job_rejected", skip, 9, "ast_resolved"},
		{"spool", "queued", "guard_candidate_job_accepted", ambiguous, 9, "text_matched"},
		{"guard", "keep", "same_directory", keep, 17, "text_matched"},
		{"guard", "keep", "same_directory", keep, 17, "text_matched"},
		{"guard", "revert", "not_import_reachable_no_exception", revert, 17, "text_matched"},
		{"guard", "indeterminate", "target_file_missing", ambiguous, 9, "text_matched"},
	}
	require.Len(t, got.Rows, len(want))
	for i, row := range got.Rows {
		w := want[i]
		require.Equal(t, w.stage, row.Stage)
		require.Equal(t, w.decision, row.Decision)
		require.Equal(t, w.reason, row.Reason)
		require.Equal(t, placeholder, row.OldTo)
		require.Equal(t, w.to, row.NewTo)
		if w.stage == "spool" {
			require.Equal(t, graph.EdgeCalls, row.OldKind)
		} else {
			require.Empty(t, row.OldKind) // Old kind is not on the production spool record.
		}
		var candidate struct {
			From           string          `json:"from"`
			To             string          `json:"to"`
			Kind           graph.EdgeKind  `json:"kind"`
			File           string          `json:"file_path"`
			Line           int             `json:"line"`
			Origin         string          `json:"origin"`
			ConfidenceBits uint64          `json:"confidence_bits"`
			Meta           json.RawMessage `json:"meta"`
		}
		require.NoError(t, json.Unmarshal(row.Candidate, &candidate))
		require.Equal(t, from, candidate.From)
		require.Equal(t, w.to, candidate.To)
		require.Equal(t, graph.EdgeCalls, candidate.Kind)
		require.Equal(t, path, candidate.File)
		require.Equal(t, w.line, candidate.Line)
		require.Equal(t, w.origin, candidate.Origin)
		require.Equal(t, uint64(0x3fe4000000000000), candidate.ConfidenceBits)
		require.JSONEq(t, `["","map[string]interface {}",{"resolution":["","string","name_only"],"slot":["","int",7]}]`, string(candidate.Meta))
	}
}
