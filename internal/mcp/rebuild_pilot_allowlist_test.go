package mcp

import (
	"context"
	"encoding/json"
	"maps"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildMVPPilotRegistryAllowlist(t *testing.T) {
	for _, profile := range []store_pebble.Profile{store_pebble.DefaultProfile, store_pebble.FullProfile} {
		t.Run(string(profile), func(t *testing.T) { testRebuildMVPPilotRegistryAllowlist(t, profile) })
	}
}

func testRebuildMVPPilotRegistryAllowlist(t *testing.T, profile store_pebble.Profile) {
	t.Helper()
	f := stageRebuildProfile(t, profile, 1, store_pebble.StageSearch, nil)
	srv := rebuildFixtureServer(t, f, nil)
	wantHead, _ := readPilotPublicationSidecar(t, f.path)
	srv.pinRebuildAllowsPilot = true
	var opens, releases atomic.Int32
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		opens.Add(1)
		return (RebuildSnapshotPin{
			Snapshot: f.head.OpenSnapshotWithPublicationID(), RepoPrefix: "repo",
			Release: func() { releases.Add(1) },
		}).WithPilotAdmission(), nil
	}

	// Enumerate registrations, not a sampled list of requests. Only the exact
	// supported public operations are exempt from the generic refusal check.
	// Reused facade names also have a legacy call shape.
	type rejectedCall struct {
		label, tool, message string
		args                 map[string]any
		facade               bool
	}
	const denied = "not served on the pilot pin"
	calls := []rejectedCall{{
		label: "explore.unknown_mode", tool: "explore", message: denied, facade: true,
		args: map[string]any{"operation": "future_mode", "task": "ctx path"},
	}}
	names := srv.registeredToolNames()
	require.Contains(t, names, "smart_context")
	require.Contains(t, names, "explore")
	for _, name := range names {
		if isFacadeToolName(name) {
			ops := srv.capabilityOperations(name)
			if len(ops) == 0 {
				calls = append(calls, rejectedCall{label: name, tool: name, message: denied, facade: true})
			}
			for _, spec := range ops {
				label := name + "." + spec.Operation
				switch label {
				case "search.symbols", "read.summary", "relations.callers", "relations.usages", "trace.path":
					continue
				}
				args := map[string]any{"operation": spec.Operation}
				message := denied
				if name == "analyze" {
					args = map[string]any{"arguments": map[string]any{"kind": spec.Operation}}
				}
				switch label {
				case "read.source":
					args["target"] = map[string]any{"symbol": "seed"}
					message = "get_symbol_source on the pilot pin"
				case "explore.task", "explore.localize":
					// A symbol-shaped task without the Search capability selects
					// the declaration mode, even at the Search stage.
					args["task"] = "SEED"
					args["options"] = map[string]any{requiredCapabilitiesArgName: []string{"graph.incoming_edges"}}
				case "explore.context":
					args["arguments"] = map[string]any{"task": "seed"}
					args["options"] = map[string]any{requiredCapabilitiesArgName: []string{"search.symbols"}}
				}
				calls = append(calls, rejectedCall{label, name, message, args, true})
			}
			if _, available := srv.facades.legacy(name); isDedicatedFacadeTool(name) || !available {
				continue
			}
		}
		switch name {
		case "search_symbols", "get_callers", "find_usages", "get_file_summary", "trace_path":
			continue
		case "get_symbol", "get_symbol_source":
			calls = append(calls, rejectedCall{name, name, name + " on the pilot pin", map[string]any{"id": "seed"}, false})
		case "smart_context", "explore":
			calls = append(calls, rejectedCall{name, name, denied, map[string]any{"task": "SEED"}, false})
		default:
			calls = append(calls, rejectedCall{label: name, tool: name, message: denied})
		}
	}

	for _, mode := range []string{"fresh", "held"} {
		t.Run(mode, func(t *testing.T) {
			var held *rebuildRead
			if mode == "held" {
				opener := srv.pinRebuildSnapshot
				srv.pinRebuildSnapshot = nil // A borrowed pin needs no opener.
				t.Cleanup(func() { srv.pinRebuildSnapshot = opener })
				snap := f.head.OpenSnapshotWithPublicationID()
				t.Cleanup(func() { require.NoError(t, snap.Close()) })
				witness, _, err := snap.PublicationWithID()
				require.NoError(t, err)
				held = &rebuildRead{snapshot: snap, witness: witness, headID: wantHead,
					checkout: (RebuildSnapshotPin{Snapshot: snap, RepoPrefix: "repo"}).WithPilotAdmission(),
				}
			}
			callContext := func(t *testing.T, facade bool) context.Context {
				t.Helper()
				ctx := WithSessionID(t.Context(), t.Name())
				if facade {
					srv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
				}
				if held != nil {
					ctx = context.WithValue(ctx, rebuildReadKey{}, held)
				}
				return ctx
			}
			before := opens.Load()
			for _, c := range calls {
				t.Run(c.label, func(t *testing.T) {
					// Never dispatch a real mutation even if this guard regresses.
					var entered atomic.Bool
					spy := func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						entered.Store(true)
						return mcp.NewToolResultText("unexpected dispatch"), nil
					}
					handler := srv.wrapToolHandler(spy)
					if c.facade {
						handler = srv.wrapControlToolHandler(spy)
					}
					res, err := handler(callContext(t, c.facade), makeReq(c.tool, maps.Clone(c.args)))
					require.NoError(t, err)
					require.False(t, entered.Load(), "refusal must precede handler dispatch")
					require.NotNil(t, res)
					text := toolResultText(res)
					require.True(t, res.IsError, text)
					var body map[string]any
					require.NoError(t, json.Unmarshal([]byte(text), &body), text)
					requirePilotAllowlistRefusal(t, body, c.message, wantHead)
				})
			}
			// Use the real tools/call entry point for the direct legacy route
			// and its facade sibling. The generated rows above also spy on dispatch.
			t.Run("smart_context_wire", func(t *testing.T) {
				body := rebuildWireJSONContext(t, callContext(t, false), srv, "smart_context", map[string]any{"task": "seed"}, true)
				requirePilotAllowlistRefusal(t, body, denied, wantHead)
			})
			t.Run("explore_context_wire", func(t *testing.T) {
				args := map[string]any{"operation": "context", "arguments": map[string]any{"task": "seed"}}
				body := rebuildWireJSONContext(t, callContext(t, true), srv, "explore", args, true)
				requirePilotAllowlistRefusal(t, body, denied, wantHead)
			})
			if held != nil {
				require.Equal(t, before, opens.Load(), "a held pin must not open a new lease")
			} else {
				require.Equal(t, int32(len(calls)+2), opens.Load()-before)
			}
			require.Equal(t, opens.Load(), releases.Load())
		})
	}
}

func requirePilotAllowlistRefusal(t *testing.T, body map[string]any, message, head string) {
	t.Helper()
	require.Equal(t, "unsupported", body["error_code"])
	require.Contains(t, body["message"], message)
	require.Equal(t, map[string]any{"stage": "search", "pending": []any{}, "head_id": head}, body["freshness"])
}

func TestRebuildMVPPilotRankedExploreAllowlist(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageSearch, nil)
	srv := rebuildFixtureServer(t, f, nil)
	wantHead, _ := readPilotPublicationSidecar(t, f.path)
	srv.pinRebuildAllowsPilot = true
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return (RebuildSnapshotPin{Snapshot: f.head.OpenSnapshotWithPublicationID(), RepoPrefix: "repo"}).WithPilotAdmission(), nil
	}

	t.Run("task_implicit_rank", func(t *testing.T) {
		srv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
		ctx := WithSessionID(t.Context(), t.Name())
		args := map[string]any{"operation": "task", "task": "ctx path"}
		body := rebuildWireText(t, callToolFrame(t, srv, ctx, "explore", args), false)
		require.Contains(t, body, "RANKED LEXICAL LOCALIZATION")
		require.Contains(t, body, "id: seed")
		require.Contains(t, body, "head_id="+wantHead)
	})
	t.Run("localize_nested_rank_capability", func(t *testing.T) {
		srv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
		ctx := WithSessionID(t.Context(), t.Name())
		args := map[string]any{
			"operation": "localize", "task": "SEED",
			"options": map[string]any{requiredCapabilitiesArgName: []string{"search.symbols"}},
		}
		body := rebuildWireJSONContext(t, ctx, srv, "explore", args, false)
		require.Equal(t, "ranked_lexical", body["scope"], "nested Search must admit the symbol-shaped task")
		require.Empty(t, rebuildResultIDs(t, body, "evidence"), "SEED is a ranked lexical miss in this fixture")
		require.Equal(t, map[string]any{"stage": "search", "pending": []any{}, "complete": false, "head_id": wantHead}, body["freshness"])
	})
}

func TestRebuildMVPPilotRefusalPrecedence(t *testing.T) {
	for _, profile := range []store_pebble.Profile{store_pebble.DefaultProfile, store_pebble.FullProfile} {
		t.Run(string(profile), func(t *testing.T) { testRebuildMVPPilotRefusalPrecedence(t, profile) })
	}
}

func testRebuildMVPPilotRefusalPrecedence(t *testing.T, profile store_pebble.Profile) {
	t.Helper()
	f := stageRebuildProfile(t, profile, 1, store_pebble.StageRelations, nil)
	srv := rebuildFixtureServer(t, f, nil)
	srv.pinRebuildAllowsPilot = true
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return (RebuildSnapshotPin{Snapshot: f.head.OpenSnapshotWithPublicationID(), RepoPrefix: "repo"}).WithPilotAdmission(), nil
	}

	t.Run("non_daily_walk", func(t *testing.T) {
		body := rebuildWireJSONContext(t, t.Context(), srv, "walk_graph", map[string]any{
			"id": "seed", "format": "json", requiredCapabilitiesArgName: []string{"graph.contracts"},
		}, true)
		require.Equal(t, "unsupported", body["error_code"])
		require.Contains(t, body["message"], "walk_graph not served on the pilot pin")
	})

	for _, tc := range []struct {
		name string
		caps []string
		code string
	}{
		{"declaration_only", []string{"graph.contracts"}, "unsupported"},
		{"ranked", []string{"search.symbols", "graph.contracts"}, "stage_pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
			ctx := WithSessionID(t.Context(), t.Name())
			body := rebuildWireJSONContext(t, ctx, srv, "explore", map[string]any{
				"operation": "task", "task": "SEED",
				"options": map[string]any{requiredCapabilitiesArgName: tc.caps},
			}, true)
			require.Equal(t, tc.code, body["error_code"])
			if tc.code == "unsupported" {
				require.Contains(t, body["message"], "explore not served on the pilot pin")
			} else {
				require.Equal(t, map[string]any{"need": "contracts", "published": "relations"}, body["data"])
			}
		})
	}
}
