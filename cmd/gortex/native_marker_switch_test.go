//go:build linux || darwin

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/daemon"
)

func markerRawCall(t *testing.T, c *daemon.Client, tool string, args map[string]any) (json.RawMessage, string) {
	t.Helper()
	return markerCallWithError(t, c, tool, args, false)
}

func markerCallWithError(t *testing.T, c *daemon.Client, tool string, args map[string]any, allowToolError bool) (json.RawMessage, string) {
	t.Helper()
	const id = 3
	frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
	require.NoError(t, err)
	require.NoError(t, c.WriteMCPFrame(frame))
	for {
		raw, err := c.ReadMCPFrame()
		require.NoError(t, err)
		var reply struct {
			ID     int
			Result json.RawMessage
			Error  json.RawMessage
		}
		require.NoError(t, json.Unmarshal(raw, &reply), "%s", raw)
		if reply.ID != id {
			continue
		}
		require.Empty(t, reply.Error, "%s", raw)
		var result struct {
			IsError bool
			Content []struct{ Text string }
		}
		require.NoError(t, json.Unmarshal(reply.Result, &result), "%s", raw)
		if !allowToolError {
			require.False(t, result.IsError, "%s", reply.Result)
		}
		require.NotEmpty(t, result.Content, "%s", reply.Result)
		return reply.Result, result.Content[0].Text
	}
}

func markerSession(t *testing.T, d *firstSearchDaemon, cwd string) *daemon.Client {
	t.Helper()
	bound := *d
	bound.cwd = cwd
	c := bound.session(t)
	_, text := markerRawCall(t, c, "change", map[string]any{"operation": "overlay_state"})
	var overlay struct {
		Count *int
		Files json.RawMessage
	}
	require.NoError(t, json.Unmarshal([]byte(text), &overlay))
	require.NotNil(t, overlay.Count)
	require.Zero(t, *overlay.Count)
	require.JSONEq(t, "[]", string(overlay.Files))
	return c
}

func addMarkerFixtures(t *testing.T, f switchFixture) {
	t.Helper()
	for _, repo := range []struct{ path, name, token string }{
		{f.a, "a", "qvornexalfa"}, {f.b, "b", "dzurkipbeta"},
	} {
		letter := strings.ToUpper(repo.name)
		source := fmt.Sprintf("package %s\n\nfunc MarkerTwin() {}\nfunc Marker%sOnly() {}\nfunc Marker%sCall() { Marker%sOnly() }\n// %s\n", repo.name, letter, letter, letter, repo.token)
		require.NoError(t, os.WriteFile(filepath.Join(repo.path, "marker.go"), []byte(source), 0600))
		firstSearchGit(t, repo.path, "add", "marker.go")
		firstSearchGit(t, repo.path, "commit", "-q", "-m", "marker rows")
	}
}

func TestNativeMarkerUsesActiveSelection(t *testing.T) {
	a, b := "/checkout/a", "/checkout/b"
	routes := daemonRebuildRoutes{
		selected: map[string]*daemonRebuildRoute{},
		retained: map[string]*daemonRebuildRoute{a: {}},
	}
	require.False(t, routes.hasSelection())
	require.False(t, routes.isSelected(a))
	routes.selected[b] = &daemonRebuildRoute{}
	require.True(t, routes.hasSelection())
	require.True(t, routes.isSelected(b))
	require.False(t, routes.isSelected(a))
}

func testNativeMarkerPacking(t *testing.T) {
	f := newSwitchFixture(t)
	addMarkerFixtures(t, f)
	for _, repo := range []struct{ path, name string }{{f.a, "a"}, {f.b, "b"}} {
		var source strings.Builder
		fmt.Fprintf(&source, "package %s\n\n", repo.name)
		for i := 0; i < 4; i++ {
			fmt.Fprintf(&source, "func PressureWitness%c() int {\n v := 0\n", 'A'+i)
			for j := 0; j < 38; j++ {
				fmt.Fprintf(&source, " v += %07d\n", j+1)
			}
			fmt.Fprintf(&source, " return v // packed_%s_%c\n}\n\n", repo.name, 'a'+i)
		}
		require.NoError(t, os.WriteFile(filepath.Join(repo.path, "pressure.go"), []byte(source.String()), 0600))
		firstSearchGit(t, repo.path, "add", "pressure.go")
		firstSearchGit(t, repo.path, "commit", "-q", "-m", "packing witnesses")
	}
	f.configure(t, false, false)
	d := startFirstSearchDaemon(t, f.root, f.root, "marker-packing")
	d.awaitLog(t, `"msg":"daemon: warmup step complete","step":"workspace_backfill_after_derived"`)
	type packingArm struct {
		operation, task string
		symbols, budget int
		marker, witness string
	}
	arms := []packingArm{
		{"task", "Locate PressureWitnessA", 2, 1362, "index_backend: native\n", "packed_a_a"},
		{"localize", "Locate PressureWitness", 6, 1143, `,"index_backend":"native"`, "packed_b_a"},
	}
	read := func(t *testing.T, arm packingArm, budget int) string {
		t.Helper()
		c := markerSession(t, d, f.root)
		_, body := markerRawCall(t, c, "explore", map[string]any{
			"operation": arm.operation, "task": arm.task, "repo": "*", "max_symbols": arm.symbols,
			"token_budget": budget, "format": "json",
		})
		require.NoError(t, c.Close())
		return body
	}
	base := make(map[string]string, len(arms))
	for _, arm := range arms {
		base[arm.operation] = read(t, arm, arm.budget)
		require.Contains(t, base[arm.operation], arm.witness)
		require.NotContains(t, base[arm.operation], "index_backend")
		require.NotContains(t, read(t, arm, arm.budget-1), arm.witness, "the ordinary packer must be sensitive at this boundary")
	}
	f.configure(t, true, false)
	require.True(t, f.reload(t).OK)
	worker, _ := f.awaitWorker(t)
	releaseSwitchWorker(t, worker)
	d.awaitLog(t, "daemon: checked rebuild route ready")
	for _, arm := range arms {
		t.Run(arm.operation, func(t *testing.T) {
			body := read(t, arm, arm.budget)
			require.Contains(t, body, arm.witness)
			require.Equal(t, 1, strings.Count(body, arm.marker))
			require.Equal(t, base[arm.operation], strings.Replace(body, arm.marker, "", 1))
		})
	}
	d.stop(t)
}

func testNativeMarkerSwitch(t *testing.T) {
	f := newSwitchFixture(t)
	addMarkerFixtures(t, f)
	f.configure(t, false, false)
	d := startFirstSearchDaemon(t, f.root, f.root, "marker")
	d.awaitLog(t, `"msg":"daemon: warmup step complete","step":"workspace_backfill_after_derived"`)
	searchArgs := func(query string) map[string]any {
		return map[string]any{"operation": "symbols", "query": query, "assist": "off", "expand": "off", "query_class": "symbol", "format": "json", "limit": 20}
	}
	broad := searchArgs("MarkerTwin")
	broad["repo"] = "*"
	call := func(t *testing.T, cwd string, args map[string]any) (map[string]any, map[string]any, string) {
		t.Helper()
		c := markerSession(t, d, cwd)
		wire, body := markerRawCall(t, c, "search", args)
		var result, obj map[string]any
		require.NoError(t, json.Unmarshal(wire, &result))
		require.NoError(t, json.Unmarshal([]byte(body), &obj))
		return result, obj, body
	}
	twins := func(t *testing.T, present bool) string {
		t.Helper()
		result, obj, body := call(t, f.root, broad)
		meta := result["_meta"].(map[string]any)
		require.Equal(t, "workspace", meta["scope_applied"])
		require.NotContains(t, meta, "freshness", "expected the ordinary Native route")
		rows := obj["results"].([]any)
		require.Len(t, rows, 2)
		require.ElementsMatch(t, []string{"a/marker.go::MarkerTwin", "b/marker.go::MarkerTwin"}, []string{
			rows[0].(map[string]any)["id"].(string), rows[1].(map[string]any)["id"].(string),
		})
		if !present {
			require.NotContains(t, body, `"index_backend"`)
			return body
		}
		require.Equal(t, 1, strings.Count(body, `"index_backend"`))
		require.Equal(t, "native", obj["index_backend"])
		if strings.Contains(body, `,"index_backend":"native"`) {
			return strings.Replace(body, `,"index_backend":"native"`, "", 1)
		}
		return strings.Replace(body, `"index_backend":"native",`, "", 1)
	}
	enable := func(t *testing.T, publication int) {
		t.Helper()
		f.configure(t, true, false)
		require.True(t, f.reload(t).OK)
		if publication == 1 {
			worker, _ := f.awaitWorker(t)
			releaseSwitchWorker(t, worker)
		}
		require.Eventually(t, func() bool {
			return strings.Count(d.logs(), "daemon: checked rebuild route ready") >= publication
		}, 15*time.Second, 10*time.Millisecond, "checked route did not become ready again")
		if publication != 1 {
			requireFirstSearchRow(t, markerSession(t, d, f.a), map[string]any{
				"operation": "symbols", "query": firstSearchNeedle, "assist": "off", "format": "json",
			}, f.a, f.checkedHead(t), firstSearchAttribution{"a", "a"})
		}
	}
	formats := []string{"compact", "gcx", "toon"}
	readFormat := func(t *testing.T, format string) string {
		t.Helper()
		args := searchArgs("MarkerTwin")
		args["repo"], args["format"] = "*", format
		if format == "compact" {
			args["format"], args["compact"] = "json", true
		}
		_, body := markerRawCall(t, markerSession(t, d, f.root), "search", args)
		return body
	}
	baseline := twins(t, false)
	broadB := searchArgs("MarkerBOnly")
	broadB["repo"] = "*"
	_, _, baselineB := call(t, f.root, broadB)
	baseFormats := make(map[string]string, len(formats))
	for _, format := range formats {
		baseFormats[format] = readFormat(t, format)
	}

	type relationArm struct {
		name, operation, format, marker string
		compact, grouped                bool
	}
	var relations []relationArm
	for _, op := range []string{"callers", "usages"} {
		for _, format := range []string{"json", "compact", "gcx", "toon", "mermaid", "dot"} {
			marker := map[string]string{"json": `"index_backend":"native"`, "compact": "index_backend: native\n", "gcx": " index_backend=native", "toon": "index_backend: native\n", "mermaid": "%% index_backend: native\n", "dot": "// index_backend: native\n"}[format]
			arm := relationArm{name: op + "/" + format, operation: op, format: format, marker: marker}
			if format == "compact" {
				arm.format, arm.compact = "json", true
			}
			relations = append(relations, arm)
		}
	}
	for _, format := range []string{"json", "compact", "gcx", "toon", "mermaid", "dot"} {
		arm := relationArm{name: "usages/grouped_" + format, operation: "usages", format: format, marker: `"index_backend":"native"`, grouped: true}
		if format == "compact" {
			arm.format, arm.compact = "json", true
		}
		if format == "gcx" || format == "toon" {
			arm.marker = "index_backend: native\n"
		}
		relations = append(relations, arm)
	}
	relation := func(t *testing.T, arm relationArm, repo string, overrides ...map[string]any) (json.RawMessage, string) {
		t.Helper()
		args := map[string]any{"operation": arm.operation, "repo": "*", "id": repo + "/marker.go::Marker" + strings.ToUpper(repo) + "Only", "format": arm.format, "limit": 20}
		if arm.operation == "callers" {
			args["depth"] = 1
		}
		if arm.compact {
			args["compact"] = true
		}
		if arm.grouped {
			args["group_by"] = "file"
		}
		for _, options := range overrides {
			for k, v := range options {
				args[k] = v
			}
		}
		// At this deliberately impossible cap, Native GCX can return its
		// existing freshness refusal instead of a rowless section.
		return markerCallWithError(t, markerSession(t, d, f.root), "relations", args, args["max_bytes"] == 1)
	}
	baseRelations := map[string]string{}
	for _, arm := range relations {
		_, body := relation(t, arm, "a")
		baseRelations[arm.name] = body
	}
	baseCuts, baseExact := map[string]string{}, map[string]string{}
	var relationSparse = map[string]string{}
	for _, arm := range relations {
		_, baseExact[arm.name] = relation(t, arm, "a", map[string]any{"max_bytes": len(baseRelations[arm.name])})
		_, baseCuts[arm.name] = relation(t, arm, "a", map[string]any{"max_bytes": 1})
		if arm.name == "callers/json" || arm.name == "usages/json" {
			_, relationSparse[arm.name] = relation(t, arm, "a", map[string]any{"fields": "id"})
		}
	}
	exploreArgs := func(operation, task string) map[string]any {
		return map[string]any{"operation": operation, "task": task, "repo": "*", "max_symbols": 2, "token_budget": 1600, "format": "json"}
	}
	exploreBody := func(t *testing.T, operation string) string {
		t.Helper()
		c := markerSession(t, d, f.root)
		_, body := markerRawCall(t, c, "explore", exploreArgs(operation, "Locate MarkerTwin"))
		if operation == "localize" {
			require.NoError(t, c.Close())
			// Terminal localization must not mask the next request.
			_, sentinel, _ := call(t, f.root, broad)
			require.Len(t, sentinel["results"], 2)
			require.NotContains(t, sentinel, "completion")
		}
		return body
	}
	exploreBase, localizeBase := exploreBody(t, "task"), exploreBody(t, "localize")
	summary := func(t *testing.T, format, tag string) (json.RawMessage, string) {
		t.Helper()
		args := map[string]any{"operation": "summary", "path": filepath.Join(f.a, "marker.go"), "format": format, "max_bytes": 4096}
		if tag != "" {
			args["if_none_match"] = tag
		}
		return markerRawCall(t, markerSession(t, d, f.a), "read", args)
	}
	summaryTag := func(t *testing.T, body string) string {
		t.Helper()
		if strings.HasPrefix(body, "{") {
			var obj struct {
				Tag string `json:"etag"`
			}
			require.NoError(t, json.Unmarshal([]byte(body), &obj))
			require.NotEmpty(t, obj.Tag)
			return obj.Tag
		}
		if header, _, _ := strings.Cut(body, "\n"); strings.HasPrefix(header, "GCX1 ") {
			for _, field := range strings.Fields(header) {
				if tag, ok := strings.CutPrefix(field, "etag="); ok {
					return tag
				}
			}
		}
		for row := range strings.SplitSeq(body, "\n") {
			if tag, ok := strings.CutPrefix(row, "etag: "); ok {
				return tag
			}
		}
		t.Fatalf("summary did not return a structural validator: %s", body)
		return ""
	}
	oldSummaryTags := make(map[string]string, 3)
	for _, format := range []string{"json", "gcx", "toon"} {
		wire, body := summary(t, format, "")
		require.NotContains(t, string(wire), "index_backend")
		require.Contains(t, body, "MarkerAOnly")
		oldSummaryTags[format] = summaryTag(t, body)
	}
	warm := markerSession(t, d, f.root)
	pageArgs := searchArgs("MarkerTwin")
	pageArgs["repo"], pageArgs["limit"] = "*", 1
	newCursor := func(t *testing.T) string {
		t.Helper()
		require.NoError(t, warm.Conn.SetDeadline(time.Now().Add(time.Second)))
		_, body := markerRawCall(t, warm, "search", pageArgs)
		var page struct {
			Next string `json:"next_cursor"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &page))
		require.NotEmpty(t, page.Next)
		return page.Next
	}
	continuePage := func(t *testing.T, cursor string, refused bool) json.RawMessage {
		t.Helper()
		args := searchArgs("MarkerTwin")
		args["repo"], args["limit"], args["cursor"] = "*", 1, cursor
		require.NoError(t, warm.Conn.SetDeadline(time.Now().Add(time.Second)))
		wire, body := markerCallWithError(t, warm, "search", args, refused)
		if refused {
			var result struct{ IsError bool }
			require.NoError(t, json.Unmarshal(wire, &result))
			require.True(t, result.IsError)
			require.Contains(t, body, "search cursor query, scope, or view changed")
			require.NotContains(t, body, `"index_backend"`)
			require.NotContains(t, body, `"results"`)
		}
		return wire
	}
	offCursor := newCursor(t)
	require.Equal(t, continuePage(t, offCursor, false), continuePage(t, offCursor, false))
	{
		b := markerSession(t, d, f.b)
		args := searchArgs("Marker")
		args["repo"], args["limit"] = "b", 1
		_, first := markerRawCall(t, b, "search", args)
		var initial struct {
			Next string `json:"next_cursor"`
		}
		require.NoError(t, json.Unmarshal([]byte(first), &initial))
		require.NotEmpty(t, initial.Next)
		args["cursor"] = initial.Next
		before, text := markerRawCall(t, b, "search", args)
		require.Contains(t, text, `"repo_prefix":"b"`)
		require.NotContains(t, text, "index_backend")
		enable(t, 1)
		require.NoError(t, b.Conn.SetDeadline(time.Now().Add(time.Second)))
		after, _ := markerRawCall(t, b, "search", args)
		require.Equal(t, string(before), string(after))
	}

	t.Run("explore", func(t *testing.T) {
		body := exploreBody(t, "task")
		require.Contains(t, body, "id: a/marker.go::MarkerTwin")
		require.True(t, strings.HasPrefix(body, "index_backend: native\n"))
		require.Equal(t, exploreBase, strings.TrimPrefix(body, "index_backend: native\n"))
	})
	t.Run("localize", func(t *testing.T) {
		body := exploreBody(t, "localize")
		var envelope struct {
			Backend  string `json:"index_backend"`
			Evidence []struct{ ID string }
		}
		require.NoError(t, json.Unmarshal([]byte(body), &envelope))
		require.Contains(t, body, `"id":"a/marker.go::MarkerTwin"`)
		require.NotEmpty(t, envelope.Evidence)
		require.Equal(t, "native", envelope.Backend)
		require.Equal(t, 1, strings.Count(body, `"index_backend"`))
		require.Equal(t, localizeBase, strings.Replace(body, `,"index_backend":"native"`, "", 1))
	})

	t.Run("relations", func(t *testing.T) {
		for _, arm := range relations {
			t.Run(arm.name, func(t *testing.T) {
				result, body := relation(t, arm, "a")
				var obj struct {
					Meta map[string]any `json:"_meta"`
				}
				require.NoError(t, json.Unmarshal(result, &obj))
				require.Equal(t, "workspace", obj.Meta["scope_applied"])
				require.NotContains(t, obj.Meta, "freshness")
				require.Contains(t, body, "MarkerACall")
				require.Equal(t, 1, strings.Count(body, "index_backend"), "%s", body)
				if arm.marker == `"index_backend":"native"` {
					var payload map[string]any
					require.NoError(t, json.Unmarshal([]byte(body), &payload))
					require.Equal(t, "native", payload["index_backend"])
					if strings.Contains(body, arm.marker+",") {
						body = strings.Replace(body, arm.marker+",", "", 1)
					} else {
						body = strings.Replace(body, ","+arm.marker, "", 1)
					}
				} else if arm.marker == " index_backend=native" {
					header, _, _ := strings.Cut(body, "\n")
					require.Contains(t, header, arm.marker)
					body = strings.Replace(body, arm.marker, "", 1)
				} else {
					require.True(t, strings.HasPrefix(body, arm.marker))
					body = strings.TrimPrefix(body, arm.marker)
				}
				require.Equal(t, baseRelations[arm.name], body)
				_, bBody := relation(t, arm, "b")
				require.Contains(t, bBody, "MarkerBCall")
				require.NotContains(t, bBody, "index_backend")
			})
		}
	})

	t.Run("relation_budgets", func(t *testing.T) {
		for _, arm := range relations {
			t.Run(arm.name, func(t *testing.T) {
				// The real Native fit comes first. For grouped TOON the cap
				// applies to the intermediate JSON rather than TOON itself.
				_, exact := relation(t, arm, "a", map[string]any{"max_bytes": len(baseRelations[arm.name])})
				baseline := baseExact[arm.name]
				if strings.Contains(baseline, "MarkerA") {
					require.Equal(t, 1, strings.Count(exact, "index_backend"))
					marker := arm.marker
					if marker == `"index_backend":"native"` {
						marker = "," + marker
					}
					require.Equal(t, baseline, strings.Replace(exact, marker, "", 1))
				} else {
					require.Equal(t, baseline, exact)
				}
				_, cut := relation(t, arm, "a", map[string]any{"max_bytes": 1})
				if strings.Contains(baseCuts[arm.name], "MarkerA") {
					// Callers GCX only trims the final section, not its node
					// table. Very small JSON caps can return an uncut shell.
					require.Contains(t, cut, "index_backend")
				} else {
					require.Equal(t, baseCuts[arm.name], cut)
					require.NotContains(t, cut, "index_backend")
				}
				if sparse, present := relationSparse[arm.name]; present {
					_, after := relation(t, arm, "a", map[string]any{"fields": "id"})
					require.Contains(t, sparse, `"id":"a/marker.go::MarkerACall"`)
					require.NotContains(t, sparse, `"absolute_file_path"`)
					require.Equal(t, sparse, strings.Replace(after, `,"index_backend":"native"`, "", 1))
					require.Contains(t, after, `"index_backend":"native"`)
				}
			})
		}
	})
	t.Run("symbol_formats", func(t *testing.T) {
		for _, format := range formats {
			t.Run(format, func(t *testing.T) {
				body := readFormat(t, format)
				require.Equal(t, 1, strings.Count(body, "index_backend"))
				if format == "gcx" {
					header, _, _ := strings.Cut(body, "\n")
					require.Contains(t, header, "index_backend=native")
					require.Equal(t, baseFormats[format], strings.Replace(body, " index_backend=native", "", 1))
				} else {
					require.True(t, strings.HasPrefix(body, "index_backend: native\n"))
					require.Equal(t, baseFormats[format], strings.TrimPrefix(body, "index_backend: native\n"))
				}
			})
		}
	})
	fixtureOwner := t
	t.Run("enable_disable", func(t *testing.T) {
		require.Equal(t, baseline, twins(t, true))
		continuePage(t, offCursor, true)
		warm = markerSession(t, d, f.root)
		onCursor := newCursor(t)
		require.Equal(t, continuePage(t, onCursor, false), continuePage(t, onCursor, false))
		f.configure(t, false, false)
		require.True(t, f.reload(t).OK)
		require.Equal(t, baseline, twins(t, false))
		continuePage(t, onCursor, true)
		warm = markerSession(t, d, f.root)
		disabledCursor := newCursor(t)
		require.Equal(t, continuePage(t, disabledCursor, false), continuePage(t, disabledCursor, false))
		enable(t, 2)
		require.Equal(t, baseline, twins(t, true))
		continuePage(t, disabledCursor, true)
		head := f.checkedHead(t)
		d.stop(t)
		d = startFirstSearchDaemon(fixtureOwner, f.root, f.root, "marker-restarted")
		d.awaitLog(t, `"msg":"daemon: warmup step complete","step":"workspace_backfill_after_derived"`)
		d.awaitLog(t, "daemon: checked rebuild route ready")
		require.Equal(t, head, f.checkedHead(t))
		require.Equal(t, baseline, twins(t, true))
	})
	for _, arm := range []struct {
		name, cwd, repo, query, applied string
		present                         bool
	}{
		{"literal_producer_a", f.root, "a", "qvornexalfa", "workspace:a", true},
		{"literal_producer_b", f.b, "b", "dzurkipbeta", "repo:b", false},
	} {
		t.Run(arm.name, func(t *testing.T) {
			args := searchArgs(arm.query)
			if arm.repo == "a" {
				args["workspace"] = "a"
			}
			result, obj, body := call(t, arm.cwd, args)
			meta := result["_meta"].(map[string]any)
			require.Equal(t, arm.applied, meta["scope_applied"])
			require.NotContains(t, meta, "freshness")
			require.Equal(t, float64(0), obj["total"])
			require.Empty(t, obj["results"])
			require.NotContains(t, obj, "decomposed")
			section := obj["content_matches"].(map[string]any)
			matches := section["matches"].([]any)
			require.Len(t, matches, 1)
			require.Equal(t, map[string]any{"line": float64(6), "path": arm.repo + "/marker.go", "text": "// " + arm.query}, matches[0])
			if arm.present {
				require.Equal(t, 1, strings.Count(body, `"index_backend"`))
				require.Equal(t, "native", obj["index_backend"])
			} else {
				require.NotContains(t, body, `"index_backend"`)
			}
		})
	}
	t.Run("b_only_broad", func(t *testing.T) {
		result, obj, body := call(t, f.root, broadB)
		meta := result["_meta"].(map[string]any)
		require.Equal(t, "workspace", meta["scope_applied"])
		require.NotContains(t, meta, "freshness")
		rows := obj["results"].([]any)
		require.Len(t, rows, 1)
		require.Equal(t, "b/marker.go::MarkerBOnly", rows[0].(map[string]any)["id"])
		require.NotContains(t, body, `"index_backend"`)
		require.Equal(t, baselineB, body)
	})
	t.Run("scoped_absence", func(t *testing.T) {
		for _, arm := range []struct{ cwd, name, repo string }{
			{f.a, "MarkerAOnly", "a"}, {f.b, "MarkerBOnly", "b"},
		} {
			args := searchArgs(arm.name)
			if arm.repo == "b" {
				args["repo"] = "b"
			}
			_, obj, body := call(t, arm.cwd, args)
			rows := obj["results"].([]any)
			require.Len(t, rows, 1)
			require.Equal(t, arm.repo+"/marker.go::"+arm.name, rows[0].(map[string]any)["id"])
			if arm.repo == "a" {
				requireFirstSearchRiders(t, obj, f.checkedHead(t))
			} else {
				require.NotContains(t, obj, "freshness")
			}
			require.NotContains(t, body, `"index_backend"`)
		}
	})

	for _, operation := range []string{"summary", "trace"} {
		t.Run(operation+"_absence", func(t *testing.T) {
			formats := []string{"json", "gcx", "toon"}
			if operation == "summary" {
				formats = append(formats, "compact")
			}
			read := func(t *testing.T, repo, format string) (json.RawMessage, string) {
				t.Helper()
				root := filepath.Join(f.root, repo)
				args := map[string]any{"format": format}
				tool := "read"
				if operation == "summary" {
					args["operation"], args["path"] = "summary", filepath.Join(root, "marker.go")
					if format == "compact" {
						args["format"], args["compact"] = "json", true
					}
				} else {
					tool, args["operation"] = "trace", "path"
					letter := strings.ToUpper(repo)
					args["source_id"] = repo + "/marker.go::Marker" + letter + "Call"
					args["sink_id"] = repo + "/marker.go::Marker" + letter + "Only"
					args["max_depth"], args["k"], args["include_references"] = 2, 1, false
				}
				return markerRawCall(t, markerSession(t, d, root), tool, args)
			}
			for _, format := range formats {
				t.Run(format, func(t *testing.T) {
					wire, body := read(t, "b", format)
					require.NotContains(t, string(wire), "index_backend")
					require.NotContains(t, body, "head_id")
					require.Contains(t, body, "MarkerBCall")
					require.Contains(t, body, "MarkerBOnly")
					require.NotContains(t, body, "MarkerA")
					if operation == "trace" && format == "json" {
						var path struct {
							Found bool
							Paths []struct {
								Nodes  []string
								Length int
							}
						}
						require.NoError(t, json.Unmarshal([]byte(body), &path))
						require.True(t, path.Found)
						require.Len(t, path.Paths, 1)
						require.Equal(t, []string{"b/marker.go::MarkerBCall", "b/marker.go::MarkerBOnly"}, path.Paths[0].Nodes)
						require.Equal(t, 1, path.Paths[0].Length)
					}
				})
			}
			t.Run("selected_full", func(t *testing.T) {
				_, probe := read(t, "a", "json")
				var check struct {
					Freshness struct {
						Head string `json:"head_id"`
					}
					Index struct{ Profile string }
				}
				require.NoError(t, json.Unmarshal([]byte(probe), &check))
				if check.Freshness.Head == "" {
					t.Skip("checked non-search route not present on this head; no selected Full evidence")
				}
				head := f.checkedHead(t)
				require.Equal(t, head, check.Freshness.Head)
				require.Equal(t, "full", check.Index.Profile)
				for _, format := range formats {
					t.Run(format, func(t *testing.T) {
						wire, body := read(t, "a", format)
						require.Contains(t, body, head)
						require.NotContains(t, string(wire), "index_backend")
						require.Contains(t, body, "MarkerACall")
						require.Contains(t, body, "MarkerAOnly")
					})
				}
			})
		})
	}

	t.Run("summary_conditional", func(t *testing.T) {
		_, probe := summary(t, "json", "")
		var checked struct {
			Freshness struct {
				Head string `json:"head_id"`
			}
			Index struct{ Profile string }
		}
		require.NoError(t, json.Unmarshal([]byte(probe), &checked))
		if checked.Freshness.Head == "" {
			t.Skip("conditional Full summary requires the checked non-search route; Native is not evidence")
		}
		head := f.checkedHead(t)
		require.Equal(t, head, checked.Freshness.Head)
		require.Equal(t, "full", checked.Index.Profile)
		for _, format := range []string{"json", "gcx", "toon"} {
			t.Run(format, func(t *testing.T) {
				wire, full := summary(t, format, oldSummaryTags[format])
				require.Contains(t, full, head)
				require.Contains(t, full, "MarkerAOnly")
				require.NotContains(t, string(wire), "index_backend")
				tag := summaryTag(t, full)
				require.NotEqual(t, oldSummaryTags[format], tag)
				wire, hit := summary(t, format, tag)
				var short struct {
					NotModified bool   `json:"not_modified"`
					Tag         string `json:"etag"`
					Nodes       json.RawMessage
					Freshness   struct {
						Head string `json:"head_id"`
					}
				}
				require.NoError(t, json.Unmarshal([]byte(hit), &short))
				require.True(t, short.NotModified)
				require.Equal(t, tag, short.Tag)
				require.Equal(t, head, short.Freshness.Head)
				require.Empty(t, short.Nodes)
				require.NotContains(t, string(wire), "index_backend")
			})
		}
	})

	t.Run("cursor_pages", func(t *testing.T) {
		c := markerSession(t, d, f.root)
		request := func(cursor string) map[string]any {
			args := searchArgs("MarkerTwin")
			args["repo"], args["limit"] = "*", 1
			if cursor != "" {
				args["cursor"] = cursor
			}
			return args
		}
		readPage := func(cursor string) (string, string, json.RawMessage) {
			t.Helper()
			res, body := markerRawCall(t, c, "search", request(cursor))
			var page struct {
				Results []struct{ ID string }
				Next    string `json:"next_cursor"`
				Backend string `json:"index_backend"`
			}
			require.NoError(t, json.Unmarshal([]byte(body), &page))
			require.Len(t, page.Results, 1)
			id := page.Results[0].ID
			if strings.HasPrefix(id, "a/") {
				require.Equal(t, "native", page.Backend)
			} else {
				require.Empty(t, page.Backend)
			}
			return id, page.Next, res
		}
		first, next, _ := readPage("")
		require.NotEmpty(t, next)
		second, _, page := readPage(next)
		replayed, _, wire := readPage(next)
		require.Equal(t, second, replayed)
		require.Equal(t, page, wire)
		require.ElementsMatch(t, []string{"a/marker.go::MarkerTwin", "b/marker.go::MarkerTwin"}, []string{first, second})
		legacy, _, _ := readPage("eyJvZmZzZXQiOjF9")
		require.Equal(t, second, legacy)
	})

	d.stop(t)
}
