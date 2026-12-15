package mcp

import (
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestNativeMarkerLocalizeFinalCustody(t *testing.T) {
	s, byRepo := relationMarkerFixture(t)
	aCaller, aTarget := byRepo["a"][0], byRepo["a"][1]
	bCaller, bTarget := byRepo["b"][0], byRepo["b"][1]

	type page struct {
		localizationExploreEnvelope
		Truncated bool `json:"_truncated_by_budget"`
	}
	read := func(t *testing.T, req mcplib.CallToolRequest, selected bool, chooseCap func(string, page) int) (string, page) {
		t.Helper()
		s.hasRebuildSearchSelection = func() bool { return selected }
		ctx, pending := captureNativeMarkerReply(WithSessionID(t.Context(), t.Name()), "explore")
		res, err := s.handleExplore(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.False(t, res.IsError, "%+v", res.Content)
		res = decorateResultWithFreshness(res, map[string]any{"state": "pending"})
		body, ok := singleTextContent(res)
		require.True(t, ok)
		var projected page
		require.NoError(t, json.Unmarshal([]byte(body), &projected))
		req.GetArguments()["max_bytes"] = chooseCap(body, projected)
		final := pending.finish(ctx, fitToolFreshnessBudget(ctx, req, res))
		text, ok := singleTextContent(final)
		require.True(t, ok)
		require.False(t, final.IsError, "%s", text)
		var fitted page
		require.NoError(t, json.Unmarshal([]byte(text), &fitted))
		return text, fitted
	}
	const marker = `,"index_backend":"native"}`
	check := func(t *testing.T, task string, maxSymbols int, capFor func(string, page) int, assertPage func(page), marked bool) {
		t.Helper()
		request := func() mcplib.CallToolRequest {
			return mcplib.CallToolRequest{Params: mcplib.CallToolParams{Name: "explore", Arguments: map[string]any{
				"task": task, "localize": true, "repo": "*", "max_symbols": maxSymbols,
			}}}
		}
		var limit int
		off, fitted := read(t, request(), false, func(body string, before page) int {
			limit = capFor(body, before)
			return limit
		})
		assertPage(fitted)
		on, _ := read(t, request(), true, func(string, page) int { return limit })
		want := off
		if marked {
			want = off[:len(off)-1] + marker
		}
		require.Equal(t, want, on, "final Localize body must change by exactly the marker when A survives")
	}

	trimEvidence := func(t *testing.T, body string, count int) int {
		t.Helper()
		var fields map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &fields))
		fields["evidence"] = []any{}
		fields["_max_returned_evidence"] = 0
		fields["_original_count_evidence"] = count
		fields["_truncated_by_budget"] = true
		bound, err := json.Marshal(fields)
		require.NoError(t, err)
		return len(bound)
	}
	t.Run("file_and_symbol_without_evidence_row", func(t *testing.T) {
		check(t, "Target", 2, func(body string, before page) int {
			require.ElementsMatch(t, []string{aTarget.ID, bTarget.ID}, before.Symbols, "%s", body)
			require.Len(t, before.Evidence, 2, "%s", body)
			return trimEvidence(t, body, 2)
		}, func(fitted page) {
			require.True(t, fitted.Truncated)
			require.ElementsMatch(t, []string{aTarget.ID, bTarget.ID}, fitted.Symbols)
			require.ElementsMatch(t, []string{aTarget.FilePath, bTarget.FilePath}, fitted.Files)
			require.Empty(t, fitted.Evidence)
		}, true)
	})

	uncut := func(string, page) int { return 0 }
	t.Run("b_only", func(t *testing.T) {
		check(t, bTarget.ID, 1, uncut, func(fitted page) {
			require.Equal(t, []string{bTarget.ID}, fitted.Symbols)
			require.Equal(t, []string{bTarget.FilePath}, fitted.Files)
			require.Equal(t, []string{bTarget.ID}, localizationEvidenceIDs(fitted.Evidence))
			require.Equal(t, []string{bCaller.ID}, fitted.Evidence[0].Callers)
			require.Empty(t, fitted.Evidence[0].Callees)
		}, false)
	})

	// The symbols and receipts come from the real fixture index. Add cross-repo
	// edges so each A endpoint can be visible only through B's evidence row.
	addEdge := s.graph.(interface{ AddEdge(*graph.Edge) }).AddEdge
	addEdge(&graph.Edge{From: aCaller.ID, To: bTarget.ID, Kind: graph.EdgeCalls, FilePath: aCaller.FilePath, Line: aCaller.StartLine})
	addEdge(&graph.Edge{From: bCaller.ID, To: aTarget.ID, Kind: graph.EdgeCalls, FilePath: bCaller.FilePath, Line: bCaller.StartLine})
	t.Run("caller_only", func(t *testing.T) {
		check(t, bTarget.ID, 1, uncut, func(fitted page) {
			require.Equal(t, []string{bTarget.ID}, fitted.Symbols)
			require.Equal(t, []string{bTarget.FilePath}, fitted.Files)
			require.Equal(t, []string{bTarget.ID}, localizationEvidenceIDs(fitted.Evidence))
			require.ElementsMatch(t, []string{aCaller.ID, bCaller.ID}, fitted.Evidence[0].Callers)
			require.Empty(t, fitted.Evidence[0].Callees)
		}, true)
	})
	t.Run("callee_only", func(t *testing.T) {
		check(t, bCaller.ID, 1, uncut, func(fitted page) {
			require.Equal(t, []string{bCaller.ID, bTarget.ID}, fitted.Symbols)
			require.Equal(t, []string{bCaller.FilePath, bTarget.FilePath}, fitted.Files)
			require.Equal(t, fitted.Symbols, localizationEvidenceIDs(fitted.Evidence))
			require.ElementsMatch(t, []string{aTarget.ID, bTarget.ID}, fitted.Evidence[0].Callees)
			require.Empty(t, fitted.Evidence[0].Callers)
		}, true)
	})
	t.Run("a_caller_dropped_by_fit", func(t *testing.T) {
		check(t, bTarget.ID, 1, func(body string, before page) int {
			require.Len(t, before.Evidence, 1)
			require.Contains(t, before.Evidence[0].Callers, aCaller.ID)
			return trimEvidence(t, body, 1)
		}, func(fitted page) {
			require.True(t, fitted.Truncated)
			require.Equal(t, []string{bTarget.ID}, fitted.Symbols)
			require.Equal(t, []string{bTarget.FilePath}, fitted.Files)
			require.Empty(t, fitted.Evidence)
		}, false)
	})
	t.Run("caller_list_larger_than_printed_limit", func(t *testing.T) {
		for _, name := range []string{"RelayOne", "RelayTwo"} {
			caller := *bCaller
			caller.ID = caller.FilePath + "::" + name
			caller.Name = name
			s.graph.AddNode(&caller)
			addEdge(&graph.Edge{From: caller.ID, To: aTarget.ID, Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: caller.StartLine})
		}
		// Declaration edges are incoming too, but only call edges are callers.
		var callers []string
		for _, edge := range s.graph.GetInEdges(aTarget.ID) {
			if edge.Kind == graph.EdgeCalls {
				callers = append(callers, edge.From)
			}
		}
		require.Len(t, callers, 4)
		require.NotPanics(t, func() {
			check(t, aTarget.ID, 1, uncut, func(fitted page) {
				require.Equal(t, []string{aTarget.ID}, localizationEvidenceIDs(fitted.Evidence))
				require.Len(t, fitted.Evidence[0].Callers, 3)
			}, true)
		}, "Localize must stop matching callers when the printed list is exhausted")
	})

}

func TestNativeMarkerLocalizeSingleSurvivingSection(t *testing.T) {
	s, byRepo := relationMarkerFixture(t)
	a, b := byRepo["a"][1], byRepo["b"][1]
	for _, keep := range []string{"files", "symbols", "evidence"} {
		t.Run(keep, func(t *testing.T) {
			ctx, pending := captureNativeMarkerReply(WithSessionID(t.Context(), t.Name()), "explore")
			req := mcplib.CallToolRequest{Params: mcplib.CallToolParams{Name: "explore", Arguments: map[string]any{
				"task": "Target", "localize": true, "repo": "*", "max_symbols": 2,
			}}}
			res, err := s.handleExplore(ctx, req)
			require.NoError(t, err)
			require.False(t, res.IsError)
			body, ok := singleTextContent(res)
			require.True(t, ok)
			var original nativeLocalizationProjection
			require.NoError(t, json.Unmarshal([]byte(body), &original))
			require.Equal(t, []string{a.ID, b.ID}, original.Symbols)
			require.Equal(t, []string{a.FilePath, b.FilePath}, original.Files)
			require.Equal(t, original.Symbols, localizationEvidenceIDs(original.Evidence))

			// The live formatter starts with aligned lists. Isolate each final
			// projection before applying the real freshness fit to cut its tail.
			res = decorateResultWithFreshness(res, map[string]any{"state": "pending"})
			body, ok = singleTextContent(res)
			require.True(t, ok)
			var fields map[string]any
			require.NoError(t, json.Unmarshal([]byte(body), &fields))
			for _, key := range []string{"files", "symbols"} {
				if key != keep {
					delete(fields, key)
				}
			}
			rows := fields["evidence"].([]any)
			if keep == "evidence" {
				// Neighbor votes cannot stand in for the evidence ID in this arm.
				for _, row := range rows {
					evidence := row.(map[string]any)
					delete(evidence, "callers")
					delete(evidence, "callees")
				}
			}
			input, err := json.Marshal(fields)
			require.NoError(t, err)
			evidenceCount := 0
			if keep == "evidence" {
				evidenceCount = 1
			}
			fields["evidence"] = rows[:evidenceCount]
			fields["_max_returned_evidence"] = evidenceCount
			fields["_original_count_evidence"] = len(rows)
			fields["_truncated_by_budget"] = true
			wantFit, err := json.Marshal(fields)
			require.NoError(t, err)
			require.Greater(t, len(input), len(wantFit), "the cap must actually cut a row")
			req.GetArguments()["max_bytes"] = len(wantFit)
			fitted := fitToolFreshnessBudget(ctx, req, rebuildTextResult(res, string(input)))
			require.False(t, fitted.IsError)
			plain, ok := singleTextContent(fitted)
			require.True(t, ok)
			require.Equal(t, string(wantFit), plain)
			marked, ok := singleTextContent(pending.finish(ctx, fitted))
			require.True(t, ok)
			require.Equal(t, plain[:len(plain)-1]+`,"index_backend":"native"}`, marked, "the sole surviving A section must vote")
		})
	}
}
