package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/query"
)

// Read the offline publication ID and digest without the snapshot accessor
// used by the pilot. Callers have finished publishing before this read.
func readPilotPublicationSidecar(t *testing.T, headDir string) (id, digest string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(headDir, "publication-id"))
	require.NoError(t, err)
	lines := strings.Split(string(raw), "\n")
	require.Len(t, lines, 3)
	require.Regexp(t, `^[0-9a-f]{32}$`, lines[0])
	require.Regexp(t, `^[0-9a-f]{64}$`, lines[1])
	require.Empty(t, lines[2])
	return lines[0], lines[1]
}

func TestRebuildMVPPilotSymbolModesRefuse(t *testing.T) {
	for _, profile := range []store_pebble.Profile{store_pebble.DefaultProfile, store_pebble.FullProfile} {
		t.Run(string(profile), func(t *testing.T) { testRebuildMVPPilotSymbolModesRefuse(t, profile) })
	}
}

func testRebuildMVPPilotSymbolModesRefuse(t *testing.T, profile store_pebble.Profile) {
	t.Helper()
	f := stageRebuildProfile(t, profile, 1, store_pebble.StageSearch, nil)
	srv := rebuildFixtureServer(t, f, nil)
	wantHead, _ := readPilotPublicationSidecar(t, f.path)
	root := t.TempDir()
	opens, releases := 0, 0
	srv.pinRebuildAllowsPilot = true
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		opens++
		return (RebuildSnapshotPin{Snapshot: f.head.OpenSnapshotWithPublicationID(), Release: func() { releases++ }, RepoPrefix: "repo", CheckoutRoot: root}).WithPilotAdmission(), nil
	}
	tests := []struct {
		name, tool, leaf string
		args             map[string]any
	}{
		{"default", "get_symbol", "get_symbol", map[string]any{"id": "seed"}},
		{"brief", "get_symbol", "get_symbol", map[string]any{"id": "seed", "detail": "brief"}},
		{"full", "get_symbol", "get_symbol", map[string]any{"id": "seed", "detail": "full"}},
		{"compat", "read", "get_symbol", map[string]any{"operation": "symbol_metadata_compat", "target": map[string]any{"symbol": "seed"}}},
		{"source", "read", "get_symbol_source", map[string]any{"operation": "source", "target": map[string]any{"symbol": "seed"}}},
		{"raw_source", "get_symbol_source", "get_symbol_source", map[string]any{"id": "seed"}},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			ctx := WithSessionCWD(WithSessionID(t.Context(), "mvp-pilot-"+c.name), root)
			if c.tool == "read" {
				srv.NoteSessionToolPolicy("mvp-pilot-"+c.name, FacadeSurfaceVersion, "hide")
			}
			frame := callToolFrame(t, srv, ctx, c.tool, c.args)
			var reply struct {
				Result struct {
					IsError bool `json:"isError"`
				} `json:"result"`
			}
			require.NoError(t, json.Unmarshal([]byte(frame), &reply))
			require.True(t, reply.Result.IsError, "pilot symbol route must refuse: %s", frame)
			body := rebuildWireText(t, frame, true)
			var obj map[string]any
			require.NoError(t, json.Unmarshal([]byte(body), &obj))
			require.Equal(t, "unsupported", obj["error_code"])
			require.Contains(t, obj["message"], c.leaf+" on the pilot pin")
			require.NotContains(t, obj, "id")
			require.Equal(t, map[string]any{"stage": "search", "pending": []any{}, "head_id": wantHead}, obj["freshness"])
		})
	}
	require.Equal(t, len(tests), opens)
	require.Equal(t, opens, releases)

	// The owner still marks a selected route when it cannot open the pin.
	// Full metadata must not fall through to the independently seeded SQLite.
	srv.pinRebuildAllowsPilot = true
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return (RebuildSnapshotPin{}).WithPilotAdmission(), store_pebble.ErrNotPublished
	}
	frame := callToolFrame(t, srv, t.Context(), "get_symbol", map[string]any{"id": "seed", "detail": "full"})
	require.Contains(t, frame, `"isError":true`, "a failed selected pin must not reach Native")
	body := rebuildWireText(t, frame, true)
	var obj map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &obj))
	require.Equal(t, "not_published", obj["error_code"])
	require.NotContains(t, obj, "id")

	t.Run("compat_stays_hidden_without_mark", func(t *testing.T) {
		const sid = "mvp-pilot-compat-native"
		srv.NoteSessionToolPolicy(sid, FacadeSurfaceVersion, "hide")
		ctx := WithSessionID(t.Context(), sid)
		args := map[string]any{"operation": "symbol_metadata_compat", "target": map[string]any{"symbol": "seed"}}
		srv.pinRebuildSnapshot = nil
		want := rebuildWireText(t, callToolFrame(t, srv, ctx, "read", args), true)
		var refusal map[string]any
		require.NoError(t, json.Unmarshal([]byte(want), &refusal))
		require.Equal(t, "invalid_argument", refusal["error_code"])
		require.Contains(t, refusal["message"], "unknown read operation")
		require.NotContains(t, facadeCanonicalOperationNames("read"), "symbol_metadata_compat")
		srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
			return RebuildSnapshotPin{Snapshot: f.head.OpenSnapshot()}, nil
		}
		got := rebuildWireText(t, callToolFrame(t, srv, ctx, "read", args), true)
		require.JSONEq(t, want, got, "an unmarked snapshot must not enable the compatibility operation")
	})

	t.Run("compat_rejects_malformed_target", func(t *testing.T) {
		const sid = "mvp-pilot-compat-malformed"
		srv.NoteSessionToolPolicy(sid, FacadeSurfaceVersion, "hide")
		ctx := WithSessionID(t.Context(), sid)
		srv.pinRebuildAllowsPilot = true
		srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
			return (RebuildSnapshotPin{Snapshot: f.head.OpenSnapshotWithPublicationID()}).WithPilotAdmission(), nil
		}
		for _, c := range []struct {
			name    string
			target  map[string]any
			message string
		}{
			{"two_selectors", map[string]any{"symbol": "seed", "file": "main.go"}, "target must contain exactly one selector"},
			{"non_string_id", map[string]any{"symbol": 123}, "id is required"},
		} {
			t.Run(c.name, func(t *testing.T) {
				args := map[string]any{"operation": "symbol_metadata_compat", "target": c.target}
				refusal := rebuildWireJSONContext(t, ctx, srv, "read", args, true)
				require.Equal(t, "invalid_argument", refusal["error_code"])
				require.Contains(t, refusal["message"], c.message)
			})
		}
	})
}

func TestRebuildMVPPilotHeadFollowsLease(t *testing.T) {
	const file = "src/a.go"
	old := stageRebuildProfileAtPath(t, store_pebble.DefaultProfile, 1, store_pebble.StageManifest, nil, file)
	next := stageRebuildProfileAtPath(t, store_pebble.DefaultProfile, 1, store_pebble.StageManifest, nil, file)
	sidecar := filepath.Join(next.path, "publication-id")
	oldID, oldDigest := readPilotPublicationSidecar(t, old.path)
	nextID, nextDigest := readPilotPublicationSidecar(t, next.path)
	require.Equal(t, oldDigest, nextDigest, "independent publications have the same witness bytes")
	require.NotEqual(t, oldID, nextID, "publication identity is not content identity")

	srv := rebuildFixtureServer(t, old, nil)
	selected := old
	opens, releases := 0, 0
	srv.pinRebuildAllowsPilot = true
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		opens++
		snap := selected.head.OpenSnapshotWithPublicationID()
		// Switch the selected head before the first reply is rendered.
		selected = next
		return (RebuildSnapshotPin{Snapshot: snap, Release: func() { releases++ }, RepoPrefix: "repo"}).WithPilotAdmission(), nil
	}
	checkRefusal := func(t *testing.T, wantID string) {
		t.Helper()
		before := opens
		ctx := WithSessionID(t.Context(), t.Name())
		args := map[string]any{"query": "a.go", "format": "json", "max_bytes": 0}
		got := rebuildWireJSONContext(t, ctx, srv, "find_files", args, true)
		require.Equal(t, "unsupported", got["error_code"])
		require.Contains(t, got["message"], "find_files not served on the pilot pin")
		require.NotContains(t, got, "files")
		require.Equal(t, map[string]any{
			"stage": "manifest", "pending": []any{"file_graph", "relations", "contracts", "derived", "search"},
			"head_id": wantID,
		}, got["freshness"])
		require.Equal(t, before+1, opens, "each request opens one lease")
		require.Equal(t, opens, releases, "the request releases the selected lease")
	}
	checkRefusal(t, oldID)
	checkRefusal(t, nextID)

	// Change the sidecar only between requests; the checked witness remains valid.
	t.Run("legacy_without_sidecar", func(t *testing.T) {
		require.NoError(t, os.Remove(sidecar))
		checkRefusal(t, "unavailable")
	})
	t.Run("sidecar_for_different_witness", func(t *testing.T) {
		wrongDigest := strings.Repeat("a", 64)
		require.NotEqual(t, nextDigest, wrongDigest)
		require.NoError(t, os.WriteFile(sidecar, []byte(nextID+"\n"+wrongDigest+"\n"), 0o600))
		checkRefusal(t, "unavailable")
		refusal := rebuildWireJSON(t, srv, "get_symbol", map[string]any{"id": "seed"}, true)
		require.Equal(t, "unsupported", refusal["error_code"])
		require.Equal(t, map[string]any{
			"stage": "manifest", "pending": []any{"file_graph", "relations", "contracts", "derived", "search"},
			"head_id": "unavailable",
		}, refusal["freshness"])
	})
	t.Run("symlink_alias", func(t *testing.T) {
		alias := filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(next.path, alias); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		require.NoError(t, os.WriteFile(sidecar, []byte(nextID+"\n"+nextDigest+"\n"), 0o600))
		next.path = alias
		next.reopen(t)
		checkRefusal(t, nextID)
	})
}

func TestRebuildMVPPilotCursorReplaySameWitness(t *testing.T) {
	old := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageSearch, nil)
	next := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageSearch, nil)
	oldID, oldDigest := readPilotPublicationSidecar(t, old.path)
	nextID, nextDigest := readPilotPublicationSidecar(t, next.path)
	require.Equal(t, oldDigest, nextDigest)
	require.NotEqual(t, oldID, nextID)
	current, pilot := old, true
	srv := rebuildFixtureServer(t, old, nil)
	srv.pinRebuildAllowsPilot = true
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		pin := RebuildSnapshotPin{Snapshot: current.head.OpenSnapshotWithPublicationID()}
		if pilot {
			pin = pin.WithPilotAdmission()
		}
		return pin, nil
	}
	const tool = "search_symbols"
	const changedView = "search cursor query, scope, or view changed"
	const unavailable = "search cursor publication identity is unavailable"
	search := func(t *testing.T, ctx context.Context, cursor string) string {
		t.Helper()
		args := map[string]any{"query": "path", "assist": "off", "limit": 1, "format": "json"}
		if cursor != "" {
			args["cursor"] = cursor
		}
		return callToolFrame(t, srv, ctx, tool, args)
	}
	nextCursor := func(t *testing.T, frame string) string {
		t.Helper()
		var page struct {
			NextCursor string `json:"next_cursor"`
		}
		require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, frame, false)), &page))
		require.NotEmpty(t, page.NextCursor)
		return page.NextCursor
	}
	refuse := func(t *testing.T, frame, message string) {
		t.Helper()
		var body map[string]any
		require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, frame, true)), &body))
		require.Contains(t, body["message"], message)
		require.NotContains(t, body, "results")
	}

	ctx := WithSessionID(t.Context(), "scoped-pilot-replay")
	cursor := nextCursor(t, search(t, ctx, ""))
	second := rebuildWireText(t, search(t, ctx, cursor), false)
	require.Contains(t, second, `"head_id":"`+oldID+`"`)
	require.Equal(t, second, rebuildWireText(t, search(t, ctx, cursor), false), "same-token replay preserves the page bytes")
	current = next
	frame := search(t, ctx, cursor)
	require.NotContains(t, frame, oldID, "replaying the cursor must not return another publication's head_id (selected %s)", nextID)
	refuse(t, frame, changedView)

	t.Run("unmarked", func(t *testing.T) {
		current, pilot = old, false
		refuse(t, search(t, ctx, cursor), changedView) // marked to unmarked, on the same checkout and head

		unmarkedCtx := WithSessionID(t.Context(), t.Name())
		unmarkedCursor := nextCursor(t, search(t, unmarkedCtx, ""))
		unmarkedPage := rebuildWireText(t, search(t, unmarkedCtx, unmarkedCursor), false)
		require.NotContains(t, unmarkedPage, `"head_id"`)
		current = next
		require.Equal(t, unmarkedPage, rebuildWireText(t, search(t, unmarkedCtx, unmarkedCursor), false), "unmarked replay still follows witness identity")
		pilot = true
		refuse(t, search(t, unmarkedCtx, unmarkedCursor), changedView) // unmarked to marked
	})

	sidecar := filepath.Join(next.path, "publication-id")
	t.Run("missing_sidecar", func(t *testing.T) {
		require.NoError(t, os.Remove(sidecar))
		frame := search(t, ctx, cursor)
		refuse(t, frame, unavailable)
		require.NotContains(t, frame, oldID)

		unknownCtx := WithSessionID(t.Context(), t.Name())
		first := search(t, unknownCtx, "")
		require.Contains(t, first, `\"head_id\":\"unavailable\"`)
		unknownCursor := nextCursor(t, first)
		require.NotEqual(t, unknownCursor, nextCursor(t, search(t, unknownCtx, "")), "unproved first pages must not be deduplicated")
		refuse(t, search(t, unknownCtx, unknownCursor), unavailable)
	})
	t.Run("mismatched_sidecar", func(t *testing.T) {
		wrongDigest := strings.Repeat("a", 64)
		require.NotEqual(t, nextDigest, wrongDigest)
		require.NoError(t, os.WriteFile(sidecar, []byte(nextID+"\n"+wrongDigest+"\n"), 0o600))
		frame := search(t, ctx, cursor)
		refuse(t, frame, unavailable)
		require.NotContains(t, frame, oldID)
	})
}

func TestRebuildMVPScopesIntersectExactLease(t *testing.T) {
	r := &rebuildRead{checkout: RebuildSnapshotPin{RepoPrefix: "repo", WorkspaceID: "work", ProjectID: "nested"}}
	owner := query.QueryOptions{RepoAllow: map[string]bool{"repo": true}}
	aliasAndSibling := query.QueryOptions{RepoAllow: map[string]bool{"alias": true, "repo/sibling": true, "": true}}
	require.True(t, r.allowsScopes(owner, query.QueryOptions{WorkspaceID: "work", ProjectID: "nested"}, true))
	require.False(t, r.allowsScopes(aliasAndSibling, owner, true))
	require.False(t, r.allowsScopes(owner, aliasAndSibling, true), "a request cannot widen the bound session")
	require.False(t, r.allowsScopes(owner, query.QueryOptions{ProjectID: "elsewhere"}, true))
	require.True(t, r.allowsScopes(owner, aliasAndSibling, false))

	r.checkout.RepoPrefix = ""
	require.True(t, r.allowsScopes(aliasAndSibling, query.QueryOptions{}, false))
	require.False(t, r.allowsScopes(owner, query.QueryOptions{}, false))
}

func TestRebuildMVPPilotHeadFormats(t *testing.T) {
	head := strings.Repeat("a", 32)
	read := &rebuildRead{headID: head, witness: store_pebble.Witness{Stage: store_pebble.StageSearch, Profile: store_pebble.DefaultProfile}}
	for _, tc := range []struct{ name, format, in, want string }{
		{"compact", "text", "returned row\n", "stage=search pending=[] head_id=" + head + " index.profile=default\n"},
		{"gcx", "gcx", "GCX1 tool=find_files fields=path\nrow.ts\n", "head_id=" + head},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := makeReq("find_files", map[string]any{"max_bytes": 0, "format": tc.format})
			res := read.decorate(req, mcp.NewToolResultText(tc.in), true, false, "")
			require.Contains(t, toolResultText(res), tc.want, "text rider must use the same head identity as JSON")
		})
	}

	want := `{"_truncated_by_budget":true,"freshness":{"head_id":"` + head + `","pending":[],"stage":"search"},"index":{"profile":"default"}}`
	res := read.decorate(makeReq("find_files", map[string]any{"max_bytes": len(want), "format": "dot"}), mcp.NewToolResultText(strings.Repeat("row\n", 100)), true, false, "")
	require.Equal(t, want, toolResultText(res), "the minimal fallback keeps the pilot head identity")
}

func TestRebuildPilotRefusesStaleBase(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.FullProfile, 1, store_pebble.StageSearch, nil)
	srv := rebuildFixtureServer(t, f, nil)
	srv.pinRebuildAllowsPilot = true
	for _, tc := range []struct {
		name, tool string
		args       map[string]any
	}{
		{"search_symbols", "search_symbols", map[string]any{"query": "path", "limit": 1, "assist": "off"}},
		{"explore_task", "explore", map[string]any{"operation": "task", "task": "ctx path"}},
		{"explore_localize", "explore", map[string]any{"operation": "localize", "task": "ctx path"}},
		{"get_callers", "get_callers", map[string]any{"id": "tail"}},
		{"find_usages", "find_usages", map[string]any{"id": "tail"}},
		{"get_file_summary", "get_file_summary", map[string]any{"path": "repo/src/a.go"}},
		{"trace_path", "trace_path", map[string]any{"source_id": "seed", "sink_id": "tail"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithSessionID(t.Context(), t.Name())
			if tc.tool == "explore" {
				srv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
			}
			for _, fault := range []error{store_pebble.ErrStaleBase, fmt.Errorf("checked open: %w", store_pebble.ErrStaleBase)} {
				var opens atomic.Int32
				srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
					opens.Add(1)
					// The old head is readable. The fault, not an absent snapshot,
					// must stop it from reaching the handler.
					return (RebuildSnapshotPin{Snapshot: f.head.OpenSnapshotWithPublicationID(), RepoPrefix: "repo"}).WithPilotAdmission(), fault
				}
				var dispatched atomic.Bool
				handler := srv.wrapToolHandler(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					dispatched.Store(true)
					return mcp.NewToolResultText(strings.Repeat("wrong answer", minCapturedResponseBytes)), nil
				})
				_, err := handler(ctx, makeReq(tc.tool, maps.Clone(tc.args)))
				require.NoError(t, err)
				require.False(t, dispatched.Load(), "neither the Native nor the pinned leaf may run")
				got := rebuildWireJSONContext(t, ctx, srv, tc.tool, tc.args, true)
				require.Equal(t, map[string]any{"error_code": "stale_base", "message": fault.Error()}, got)
				require.EqualValues(t, 2, opens.Load(), "each call must check the selected pin")
				cache := srv.symbolPages(ctx)
				cache.mu.Lock()
				pages := len(cache.entries)
				cache.mu.Unlock()
				require.Zero(t, pages)
				require.Empty(t, srv.responseBufferFor(ctx).list())
			}
		})
	}
}

func TestRebuildPilotStalenessPrecedesSummaryValidator(t *testing.T) {
	srv := rebuildSummaryTestPilot(t)
	ctx := WithSessionID(t.Context(), t.Name())
	args := map[string]any{"path": summaryWirePath, "format": "json", "max_bytes": 0}
	const tool = "get_file_summary"
	warm := rebuildWireJSONContext(t, ctx, srv, tool, args, false)
	require.Regexp(t, `^summary-v1-[0-9a-f]{64}$`, warm["etag"])
	args["if_none_match"] = warm["etag"]
	hit := rebuildWireJSONContext(t, ctx, srv, tool, args, false)
	require.Equal(t, true, hit["not_modified"])

	fault := fmt.Errorf("recipe changed: %w", store_pebble.ErrStaleBase)
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return (RebuildSnapshotPin{}).WithPilotAdmission(), fault
	}
	refusal := rebuildWireJSONContext(t, ctx, srv, tool, args, true)
	require.Equal(t, map[string]any{"error_code": "stale_base", "message": fault.Error()}, refusal)
}

func TestRebuildPilotKeepsNonStaleRefusals(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.FullProfile, 1, store_pebble.StageSearch, nil)
	srv := rebuildFixtureServer(t, f, nil)
	srv.pinRebuildAllowsPilot = true
	for _, tc := range []struct {
		code string
		err  error
		data map[string]any
	}{
		{"read_error", io.ErrUnexpectedEOF, nil},
		{"stage_pending", &store_pebble.ErrStagePending{Need: store_pebble.StageSearch, Published: store_pebble.StageDerived}, map[string]any{"need": "search", "published": "derived"}},
		{"links_not_available", &store_pebble.ErrLinksNotAvailable{Languages: []string{"python"}}, map[string]any{"languages": []any{"python"}}},
		{"contract_coverage_incomplete", contracts.ErrContractCoverageIncomplete, nil},
		{"group_off", store_pebble.ErrGroupOff, nil},
		{"not_published", store_pebble.ErrNotPublished, nil},
		{"unsupported", errors.ErrUnsupported, nil},
	} {
		t.Run(tc.code, func(t *testing.T) {
			srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
				return (RebuildSnapshotPin{}).WithPilotAdmission(), tc.err
			}
			want := map[string]any{"error_code": tc.code, "message": tc.err.Error()}
			if tc.data != nil {
				want["data"] = tc.data
			}
			got := rebuildWireJSON(t, srv, "search_symbols", map[string]any{"query": "path", "assist": "off"}, true)
			require.Equal(t, want, got)
		})
	}
}

func TestRebuildPilotNoSelectionKeepsNativeBytes(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageSearch, nil)
	srv := rebuildFixtureServer(t, f, nil)
	for _, tc := range []struct {
		tool, contains string
		args           map[string]any
	}{
		{"walk_graph", `"seed"`, map[string]any{"id": "seed", "edge_kinds": "calls", "format": "json"}},
		{"export_graph", "CREATE ", nil},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			srv.pinRebuildSnapshot = nil
			want := callToolFrame(t, srv, WithSessionID(t.Context(), t.Name()+"-before"), tc.tool, tc.args)
			require.Contains(t, rebuildWireText(t, want, false), tc.contains)
			var checks atomic.Int32
			srv.pinRebuildAllowsPilot = true
			srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
				checks.Add(1)
				return RebuildSnapshotPin{}, nil
			}
			got := callToolFrame(t, srv, WithSessionID(t.Context(), t.Name()+"-after"), tc.tool, tc.args)
			require.Equal(t, want, got)
			require.EqualValues(t, 1, checks.Load(), "the opener explicitly selected Native")
		})
	}
}

func TestRebuildPilotMissingSnapshotRefusesWithoutDispatch(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageSearch, nil)
	srv := rebuildFixtureServer(t, f, nil)
	srv.pinRebuildAllowsPilot = true
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return (RebuildSnapshotPin{}).WithPilotAdmission(), nil
	}
	const name = "search_symbols"
	tool := srv.MCPServer().GetTool(name)
	require.NotNil(t, tool)
	var dispatched atomic.Bool
	srv.MCPServer().AddTool(tool.Tool, srv.wrapToolHandler(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		dispatched.Store(true)
		return mcp.NewToolResultText("unexpected leaf dispatch"), nil
	}))
	args := map[string]any{"query": "path", "assist": "off"}
	got := rebuildWireText(t, callToolFrame(t, srv, t.Context(), name, args), true)
	require.False(t, dispatched.Load())
	require.Equal(t, `{"error_code":"not_published","message":"no head has been published"}`, got)
}

func TestRebuildPilotExportChecksPinBeforeViewRefusal(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.FullProfile, 1, store_pebble.StageSearch, nil)
	srv := rebuildFixtureServer(t, f, nil)
	srv.pinRebuildAllowsPilot = true
	const name = "edit"
	tool := srv.MCPServer().GetTool(name)
	require.NotNil(t, tool)
	var dispatched atomic.Bool
	srv.MCPServer().AddTool(tool.Tool, srv.wrapControlToolHandler(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		dispatched.Store(true)
		return mcp.NewToolResultText("unexpected leaf dispatch"), nil
	}))
	wantHead, _ := readPilotPublicationSidecar(t, f.path)
	args := map[string]any{"operation": "export_graph", "arguments": map[string]any{"format": "cypher"}}
	for _, tc := range []struct {
		name    string
		pilot   bool
		openErr error
	}{
		{"marked_success", true, nil},
		{"marked_error", true, store_pebble.ErrStaleBase},
		{"fixture_success", false, nil},
		{"fixture_error", false, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithSessionID(t.Context(), t.Name())
			srv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
			ctx = withRequestView(ctx, &requestView{rider: &graphview.ViewRider{Exact: false}})
			dispatched.Store(false)
			srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
				var pin RebuildSnapshotPin
				if tc.openErr == nil {
					pin.Snapshot = f.head.OpenSnapshotWithPublicationID()
				}
				if tc.pilot {
					pin = pin.WithPilotAdmission()
				}
				return pin, tc.openErr
			}
			got := rebuildWireText(t, callToolFrame(t, srv, ctx, name, args), true)
			require.False(t, dispatched.Load())
			if !tc.pilot {
				require.Contains(t, got, string(graphview.CodeViewReadOnly))
				return
			}
			var body map[string]any
			require.NoError(t, json.Unmarshal([]byte(got), &body), got)
			if tc.openErr != nil {
				require.Equal(t, map[string]any{"error_code": "stale_base", "message": tc.openErr.Error()}, body)
				return
			}
			requirePilotAllowlistRefusal(t, body, "export_graph not served on the pilot pin", wantHead)
		})
	}
}

// Pause inside refusal rendering, after the handler has checked its context.
// This lets the client leave while the handler still owns the pin.
type blockedStaleRefusal struct {
	entered chan<- struct{}
	resume  <-chan struct{}
}

func (e blockedStaleRefusal) Error() string {
	close(e.entered)
	<-e.resume
	return "checked open: " + store_pebble.ErrStaleBase.Error()
}

func (blockedStaleRefusal) Unwrap() error { return store_pebble.ErrStaleBase }

func TestRebuildPilotStaleBaseDrainsAfterCancellation(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.FullProfile, 1, store_pebble.StageSearch, nil)
	srv := rebuildFixtureServer(t, f, nil)
	srv.pinRebuildAllowsPilot = true
	guard, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(guard)
	defer cancel()
	entered, resume := make(chan struct{}), make(chan struct{})
	released, done := make(chan error, 1), make(chan error, 1)
	head := f.head
	var opens, releases atomic.Int32
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		opens.Add(1)
		return (RebuildSnapshotPin{Snapshot: head.OpenSnapshotWithPublicationID(), Release: func() {
			if releases.Add(1) == 1 {
				// The snapshot must be closed before the owner drains the head.
				released <- head.Close()
			}
		}}).WithPilotAdmission(), blockedStaleRefusal{entered: entered, resume: resume}
	}
	defer func() {
		close(resume)
		if opens.Load() == 0 {
			return
		}
		select {
		case err := <-released:
			f.head = nil // Release closed the head.
			require.NoError(t, err)
			require.EqualValues(t, 1, releases.Load())
		case <-guard.Done():
			t.Error("the handler did not release its stale pin")
		}
	}()
	tool := srv.MCPServer().GetTool("search_symbols")
	require.NotNil(t, tool)
	go func() {
		_, err := tool.Handler(ctx, makeReq("search_symbols", map[string]any{"query": "path", "assist": "off"}))
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("the handler returned before rendering its stale refusal: %v", err)
	case <-guard.Done():
		t.Fatal("the handler did not start rendering its stale refusal")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-guard.Done():
		t.Fatal("the client did not receive cancellation")
	}
	require.EqualValues(t, 1, opens.Load())
	require.Zero(t, releases.Load(), "the client left while the handler was still rendering")
}
