package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeMarkerImplicitParentScope(t *testing.T) {
	f := newSwitchFixture(t)
	addMarkerFixtures(t, f)
	f.configure(t, false, false)
	d := startFirstSearchDaemon(t, f.root, f.root, "marker-implicit-parent")
	d.awaitLog(t, `"msg":"daemon: warmup step complete","step":"workspace_backfill_after_derived"`)
	cursorArgs := map[string]any{"operation": "symbols", "query": "MarkerTwin", "assist": "off", "expand": "off", "format": "json", "limit": 1}
	session := markerSession(t, d, f.root)
	_, first := markerRawCall(t, session, "search", cursorArgs)
	var page struct {
		Next string `json:"next_cursor"`
	}
	require.NoError(t, json.Unmarshal([]byte(first), &page))
	require.NotEmpty(t, page.Next)
	cursorArgs["cursor"] = page.Next
	markerRawCall(t, session, "search", cursorArgs)
	f.configure(t, true, false)
	require.True(t, f.reload(t).OK)
	worker, _ := f.awaitWorker(t)
	releaseSwitchWorker(t, worker)
	d.awaitLog(t, "daemon: checked rebuild route ready")
	requireFirstSearchRow(t, markerSession(t, d, f.a), map[string]any{"operation": "symbols", "query": firstSearchNeedle, "assist": "off", "format": "json"}, f.a, f.checkedHead(t), firstSearchAttribution{"a", "a"})
	require.NoError(t, session.Conn.SetDeadline(time.Now().Add(time.Second)))
	t.Run("cursor_generation", func(t *testing.T) {
		wire, body := markerCallWithError(t, session, "search", cursorArgs, true)
		var result struct{ IsError bool }
		require.NoError(t, json.Unmarshal(wire, &result))
		assert.True(t, result.IsError, "a Native continuation from before selection must be stale")
		assert.Contains(t, body, "search cursor query, scope, or view changed")
	})
	for _, tc := range []struct {
		tool, op  string
		formats   []string
		args      func(letter string) map[string]any
		evidence  string
		repoScope bool
	}{
		{"search", "symbols", []string{"json", "compact", "gcx", "toon"}, func(letter string) map[string]any {
			return map[string]any{"query": "Marker" + letter + "Only", "assist": "off", "expand": "off", "limit": 4}
		}, "Only", true},
		{"relations", "callers", []string{"json", "compact", "gcx", "toon", "mermaid", "dot"}, func(letter string) map[string]any {
			return map[string]any{"id": strings.ToLower(letter) + "/marker.go::Marker" + letter + "Only", "depth": 1}
		}, "Call", true},
		{"relations", "usages", []string{"json", "compact", "gcx", "toon", "mermaid", "dot"}, func(letter string) map[string]any {
			return map[string]any{"id": strings.ToLower(letter) + "/marker.go::Marker" + letter + "Only"}
		}, "Call", true},
		{"explore", "task", []string{"text"}, func(letter string) map[string]any {
			return map[string]any{"task": "Locate Marker" + letter + "Only", "max_symbols": 1, "token_budget": 1600}
		}, "Only", false},
		{"explore", "localize", []string{"json"}, func(letter string) map[string]any {
			return map[string]any{"task": "Locate Marker" + letter + "Only", "max_symbols": 1, "token_budget": 1600}
		}, "Only", false},
	} {
		for _, format := range tc.formats {
			t.Run(tc.tool+"/"+tc.op+"/"+format, func(t *testing.T) {
				for _, letter := range []string{"A", "B"} {
					t.Run(letter, func(t *testing.T) {
						args := tc.args(letter)
						args["operation"], args["format"] = tc.op, format
						if format == "compact" {
							args["format"], args["compact"] = "json", true
						}
						wire, body := markerRawCall(t, markerSession(t, d, f.root), tc.tool, args)
						require.Contains(t, body, "Marker"+letter+tc.evidence)
						require.NotContains(t, string(wire), `"head_id"`)
						if tc.repoScope {
							require.Contains(t, string(wire), `"scope_applied":"repos:2"`)
						}
						if letter == "B" {
							require.NotContains(t, body, "MarkerA")
							require.NotContains(t, string(wire), "index_backend")
							return
						}
						switch format {
						case "json":
							var object struct {
								Backend string `json:"index_backend"`
							}
							require.NoError(t, json.Unmarshal([]byte(body), &object))
							require.Equal(t, "native", object.Backend)
						case "gcx":
							header, _, _ := strings.Cut(body, "\n")
							require.Contains(t, header, " index_backend=native")
						case "mermaid":
							require.True(t, strings.HasPrefix(body, "%% index_backend: native\n"))
						case "dot":
							require.True(t, strings.HasPrefix(body, "// index_backend: native\n"))
						default:
							require.True(t, strings.HasPrefix(body, "index_backend: native\n"))
						}
					})
				}
			})
		}
	}
	t.Run("explicit_comma", func(t *testing.T) {
		args := map[string]any{"operation": "symbols", "query": "MarkerTwin", "assist": "off", "format": "json", "repo": "a,b"}
		wire, body := markerCallWithError(t, markerSession(t, d, f.root), "search", args, true)
		var result struct{ IsError bool }
		require.NoError(t, json.Unmarshal(wire, &result))
		require.True(t, result.IsError)
		require.NotContains(t, string(wire), `"head_id"`)
		require.NotContains(t, string(wire), `"scope_applied":"repos:2"`)
		require.Contains(t, body, `repo/project/ref filter resolves to nothing inside the active workspace "a", "b"`)
	})
	d.stop(t)
}
