//go:build linux || darwin

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/daemon"
)

func testSelectedReads(t *testing.T) {
	f := newSwitchFixture(t)
	for _, fixture := range []struct{ repo, source string }{
		{f.a, "export function ExpansionTarget() { return 1 }\nexport function ExpansionCaller() { return ExpansionTarget() }\n"},
		{f.b, "export function ExpansionNeighbor() { return 2 }\nexport function ExpansionNeighborCaller() { return ExpansionNeighbor() }\n"},
	} {
		require.NoError(t, os.WriteFile(filepath.Join(fixture.repo, "probe.ts"), []byte(fixture.source), 0o600))
		firstSearchGit(t, fixture.repo, "add", "probe.ts")
		firstSearchGit(t, fixture.repo, "commit", "-q", "-m", "relation fixture")
	}
	for name, body := range map[string]string{
		"barrel.ts": `export { ExpansionTarget } from "./probe"` + "\n",
		"consumer.ts": `import { ExpansionTarget } from "./barrel"` + "\n" +
			`export function ExpansionDelegate() { return ExpansionTarget() }` + "\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(f.a, name), []byte(body), 0o600))
	}
	firstSearchGit(t, f.a, "add", "barrel.ts", "consumer.ts")
	firstSearchGit(t, f.a, "commit", "-q", "-m", "re-export fixture")
	f.configure(t, false, false)
	d := startFirstSearchDaemon(t, f.root, f.a, "checked-reads")
	d.awaitLog(t, `"msg":"daemon: warmup step complete","step":"workspace_backfill_after_derived"`)
	parent := *d
	parent.cwd = f.root
	traceArgs := func(source, sink string) map[string]any {
		return map[string]any{"operation": "path", "source_id": source, "sink_id": sink, "format": "json"}
	}
	traceA := traceArgs("a/probe.ts::ExpansionCaller", "a/probe.ts::ExpansionTarget")
	traceB := traceArgs("b/probe.ts::ExpansionNeighborCaller", "b/probe.ts::ExpansionNeighbor")
	nativeTraceB, _ := markerRawCall(t, parent.session(t), "trace", traceB)
	nativeRankedRows := regexp.MustCompile(`(?m)^(?:[0-9]+\. .*  ·  id: .*|   \^ callers: .*|   v calls:   .*)$`)
	var nativeTaskRows []string
	for _, mode := range []string{"task", "localize"} {
		wire, nativeBody := markerRawCall(t, d.session(t), "explore", map[string]any{"operation": mode, "task": "ExpansionTarget"})
		fmt.Printf("unmodified Native %s: %s\n", mode, wire)
		if mode == "task" {
			nativeTaskRows = nativeRankedRows.FindAllString(nativeBody, -1)
			require.Len(t, nativeTaskRows, 3)
		}
	}
	f.configure(t, true, false)
	require.True(t, f.reload(t).OK)
	worker, _ := f.awaitWorker(t)
	t.Run("trace_unpublished", func(t *testing.T) {
		requireToolRefusal(t, parent.session(t), "trace", traceA, "not_published")
	})
	releaseSwitchWorker(t, worker)
	d.awaitLog(t, "daemon: checked rebuild route ready")
	client := d.session(t)
	t.Run("callers", func(t *testing.T) {
		wire, body := markerRawCall(t, client, "relations", map[string]any{
			"operation": "callers", "id": "a/probe.ts::ExpansionTarget", "format": "json", "depth": 1,
		})
		var got map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &got), "%s", body)
		requireFirstSearchRiders(t, got, f.checkedHead(t))
		require.NotContains(t, string(wire), "index_backend")
		require.Contains(t, body, `"from":"a/probe.ts::ExpansionCaller"`)
		require.Contains(t, body, `"to":"a/probe.ts::ExpansionTarget"`)
		require.NotContains(t, body, "ExpansionNeighbor")
	})
	t.Run("usages", func(t *testing.T) {
		wire, body := markerRawCall(t, client, "relations", map[string]any{
			"operation": "usages", "id": "a/probe.ts::ExpansionTarget", "format": "json",
		})
		var got map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &got), "%s", body)
		requireFirstSearchRiders(t, got, f.checkedHead(t))
		require.NotContains(t, string(wire), "index_backend")
		require.Contains(t, body, `"from":"a/probe.ts::ExpansionCaller"`)
		require.Contains(t, body, `"to":"a/probe.ts::ExpansionTarget"`)
	})
	t.Run("file_summary", func(t *testing.T) {
		parent := *d
		parent.cwd = f.root
		wire, body := markerRawCall(t, parent.session(t), "read", map[string]any{
			"operation": "summary", "path": filepath.Join(f.a, "probe.ts"), "format": "json",
		})
		var got map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &got), "%s", body)
		requireFirstSearchRiders(t, got, f.checkedHead(t))
		require.NotContains(t, string(wire), "index_backend")
		require.Contains(t, body, `"id":"a/probe.ts::ExpansionTarget"`)
		require.Contains(t, body, `"id":"a/probe.ts::ExpansionCaller"`)
	})
	t.Run("trace", func(t *testing.T) {
		wire, body := markerRawCall(t, parent.session(t), "trace", traceA)
		var got map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &got), "%s", body)
		requireFirstSearchRiders(t, got, f.checkedHead(t))
		require.NotContains(t, string(wire), "index_backend")
		require.Equal(t, true, got["found"], "%s", body)
		require.Contains(t, body, `"nodes":["a/probe.ts::ExpansionCaller","a/probe.ts::ExpansionTarget"]`)
	})
	t.Run("trace_mixed", func(t *testing.T) {
		for _, args := range []map[string]any{
			traceArgs("a/probe.ts::ExpansionCaller", "b/probe.ts::ExpansionNeighbor"),
			traceArgs("b/probe.ts::ExpansionNeighborCaller", "a/probe.ts::ExpansionTarget"),
		} {
			requireToolRefusal(t, parent.session(t), "trace", args, "mixed_repositories")
		}
	})
	t.Run("trace_native_b", func(t *testing.T) {
		wire, body := markerRawCall(t, parent.session(t), "trace", traceB)
		require.NotContains(t, body, "index_backend")
		require.JSONEq(t, string(nativeTraceB), string(wire))
	})
	t.Run("trace_missing", func(t *testing.T) {
		_, body := markerRawCall(t, parent.session(t), "trace", traceArgs("a/probe.ts::NoSuchCaller", "a/probe.ts::ExpansionTarget"))
		require.Contains(t, body, `"reason":"src_not_found"`)
		require.Contains(t, body, f.checkedHead(t))
	})
	for _, mode := range []string{"task", "localize"} {
		name := mode
		if mode == "task" {
			name = "explore_task"
		}
		t.Run(name, func(t *testing.T) {
			wire, body := markerRawCall(t, d.session(t), "explore", map[string]any{
				"operation": mode, "task": "ExpansionTarget", "options": map[string]any{"required_capabilities": []string{"search.symbols"}},
			})
			fmt.Printf("checked Full %s: %s\n", mode, wire)
			require.Contains(t, body, f.checkedHead(t), "%s", body)
			require.Contains(t, body, "a/probe.ts::ExpansionTarget", "%s", body)
			require.NotContains(t, string(wire), "index_backend")
			if mode == "task" {
				require.Contains(t, body, "RANKED LEXICAL LOCALIZATION")
				require.Equal(t, nativeTaskRows, nativeRankedRows.FindAllString(body, -1))
			} else {
				assertSelectedRankedLocalize(t, f.checkedHead(t), wire, body)
			}
		})
	}
	t.Run("trace_moved", func(t *testing.T) {
		firstSearchGit(t, f.a, "branch", "alternate")
		firstSearchGit(t, f.a, "symbolic-ref", "HEAD", "refs/heads/alternate")
		requireToolRefusal(t, parent.session(t), "trace", traceA, "stale_base")
	})
	d.stop(t)
}

func requireToolRefusal(t *testing.T, c *daemon.Client, tool string, args map[string]any, code string) {
	t.Helper()
	wire, body := markerCallWithError(t, c, tool, args, true)
	require.Contains(t, string(wire), `"isError":true`, "%s", wire)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &got), "%s", body)
	require.Equal(t, code, got["error_code"], "%s", body)
	require.NotContains(t, got, "paths")
	require.NotContains(t, got, "found")
}

// The ranked rows come from the task alias's independently checked Native
// list. The saved declarations supply their exact spellings and line ranges.
// Localize does not use Native's later answer-draft or refinement packing.
func assertSelectedRankedLocalize(t *testing.T, head string, wire []byte, body string) {
	t.Helper()
	const completion = `{"state":"localized","scope":"localization","required_action":"continue_task","instruction":"These matches are ranked over saved lexical symbol evidence in this scope. No source body or full relationship result is claimed. Continue the task.","allowed_tool_calls":0,"contract_version":2,"enforceable":false}`
	want := fmt.Sprintf(`{"completion":%s,"evidence":[{"callers":["a/consumer.ts::ExpansionDelegate","a/probe.ts::ExpansionCaller"],"end_line":1,"file":"a/probe.ts","id":"a/probe.ts::ExpansionTarget","kind":"function","line":1,"name":"ExpansionTarget","qual_name":"probe.ExpansionTarget","rank":1,"signature":"export function ExpansionTarget()"},{"end_line":1,"file":"a/barrel.ts","id":"a/barrel.ts::ExpansionTarget","kind":"variable","line":1,"name":"ExpansionTarget","qual_name":"barrel.ExpansionTarget","rank":2,"signature":"variable ExpansionTarget"}],"files":["a/probe.ts","a/barrel.ts"],"freshness":{"complete":false,"head_id":%q,"pending":[],"stage":"search"},"index":{"profile":"full"},"scope":"ranked_lexical","symbols":["a/probe.ts::ExpansionTarget","a/barrel.ts::ExpansionTarget"],"terminal":false}`, completion, head)
	require.JSONEq(t, want, body)
	wantWire := fmt.Sprintf(`{"_meta":{"gortex/localization":{"version":1,"fallback_format":"{file}:{line} — {id} ({signature})","evidence":null,"contract":{"completion":%s,"terminal":false}},"gortex_facade":{"canonical_tool":"explore","facade":"explore","operation":"localize","surface_version":"facade-v1"}},"content":[{"type":"text","text":%q}]}`, completion, body)
	require.JSONEq(t, wantWire, string(wire))
}
