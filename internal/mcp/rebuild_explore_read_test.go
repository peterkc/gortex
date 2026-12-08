package mcp

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

const (
	rebuildExploreHit  = `{"completion":{"allowed_tool_calls":0,"contract_version":2,"enforceable":false,"instruction":"These are provisional source declaration matches. No ranked or relationship result is claimed. Continue the task.","required_action":"continue_task","scope":"localization","state":"localized"},"evidence":[{"file":"repo/src/a.go","id":"middle","kind":"function","line":2,"name":"middle","rank":1}],"files":["repo/src/a.go"],"freshness":{"complete":false,"pending":["relations","contracts","derived","search"],"stage":"file_graph"},"index":{"profile":"default"},"scope":"declarations","symbols":["middle"],"terminal":false}`
	rebuildExploreMiss = `{"completion":{"allowed_tool_calls":0,"contract_version":2,"enforceable":false,"instruction":"No matching source declarations in this scope. This is not a ranked or relationship result. Continue the task.","required_action":"continue_task","scope":"localization","state":"localized"},"evidence":[],"files":[],"freshness":{"complete":false,"pending":["relations","contracts","derived","search"],"stage":"file_graph"},"index":{"profile":"default"},"scope":"declarations","symbols":[],"terminal":false}`
)

func rebuildExploreText(t *testing.T, srv *Server, ctx context.Context, operation, task string, isError bool) string {
	t.Helper()
	return rebuildWireText(t, callToolFrame(t, srv, ctx, "explore", map[string]any{"operation": operation, "task": task}), isError)
}

func TestRebuildMCPExploreDeclarations(t *testing.T) {
	manifest := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageManifest, nil)
	manifest.counts(t, 0, 0)
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 5, store_pebble.StageFileGraph, nil)
	f.counts(t, 4, 0)
	srv := rebuildFixtureServer(t, f, nil)
	const nativeID = "repo/src/native.go::NativeOnly"
	srv.graph.AddNode(&graph.Node{ID: nativeID, Name: "NativeOnly", Kind: graph.KindFunction, FilePath: "repo/src/native.go", RepoPrefix: "repo", StartLine: 1})
	require.NoError(t, srv.graph.(interface{ UpsertSymbolFTS(string, string) error }).UpsertSymbolFTS(nativeID, "NativeOnly"))
	var opened, released atomic.Int32
	var head atomic.Pointer[rebuildProfileFixture]
	head.Store(manifest)
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		opened.Add(1)
		return RebuildSnapshotPin{Snapshot: head.Load().head.OpenSnapshot(), Release: func() { released.Add(1) }, RepoPrefix: "repo"}, nil
	}
	for _, op := range []string{"task", "localize"} {
		t.Run("manifest_"+op, func(t *testing.T) {
			got := rebuildExploreText(t, srv, t.Context(), op, "Middle", true)
			require.Contains(t, got, `"need":"file_graph"`)
		})
	}
	head.Store(f)
	srv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
	ctx := WithSessionID(t.Context(), t.Name())
	const taskHit = `stage=file_graph pending=["relations","contracts","derived","search"] complete=false index.profile=default
EXPLORE — Middle

DECLARATION-ONLY
These are provisional source declaration matches. No ranked or relationship result is claimed. Continue the task.

1. middle  function  ·  repo/src/a.go:2  ·  id: middle`
	const pending = `stage=file_graph pending=["relations","contracts","derived","search"] complete=false index.profile=default`
	require.Equal(t, taskHit, rebuildExploreText(t, srv, ctx, "task", "Middle", false))
	require.Equal(t, rebuildExploreHit, rebuildExploreText(t, srv, ctx, "localize", "Mid", false))
	require.Equal(t, rebuildExploreMiss, rebuildExploreText(t, srv, ctx, "localize", "how Middle works", false))
	const proseMiss = "EXPLORE — how request validation works\n\nDECLARATION-ONLY\nNo matching source declarations in this scope. This is not a ranked or relationship result. Continue the task."
	require.Equal(t, pending+"\n"+proseMiss, rebuildExploreText(t, srv, ctx, "task", "how request validation works", false))
	require.Equal(t, rebuildExploreMiss, rebuildExploreText(t, srv, ctx, "localize", "NativeOnly", false))
	require.EqualValues(t, 7, opened.Load())
	require.Equal(t, opened.Load(), released.Load())

	legacy := callToolFrame(t, srv, t.Context(), "explore", map[string]any{"task": "Middle", "path": "unrelated/path"})
	require.Equal(t, taskHit, rebuildWireText(t, legacy, false))

	full := stageRebuildProfile(t, store_pebble.FullProfile, 1, store_pebble.StageFileGraph, nil)
	full.counts(t, 7, 0)
	head.Store(full)
	got := rebuildExploreText(t, srv, t.Context(), "localize", "Local", false)
	require.Equal(t, strings.Replace(rebuildExploreMiss, `"profile":"default"`, `"profile":"full"`, 1), got)
}

func TestRebuildMCPExploreLeaseScope(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 3, store_pebble.StageFileGraph, nil)
	f.counts(t, 4, 0)
	const sibling = "sibling/src/b.go::Reachable"
	snap := f.head.OpenSnapshot()
	row, err := snap.GetNodeContext(t.Context(), sibling)
	closeErr := snap.Close()
	require.NoError(t, err)
	require.NoError(t, closeErr)
	require.NotNil(t, row)
	require.Equal(t, "sibling", row.RepoPrefix)
	srv := rebuildFixtureServer(t, f, nil)
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return RebuildSnapshotPin{Snapshot: f.head.OpenSnapshot(), Release: func() {}, RepoPrefix: "repo"}, nil
	}
	srv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
	ctx := WithSessionID(t.Context(), t.Name())
	require.Equal(t, rebuildExploreMiss, rebuildExploreText(t, srv, ctx, "localize", "Reachable", false))
	require.NotContains(t, rebuildExploreText(t, srv, ctx, "task", "Reachable", false), sibling)
	require.Equal(t, rebuildExploreHit, rebuildExploreText(t, srv, ctx, "localize", "Middle", false))
	wrong := outlineBoundContext(srv, "explore-wrong-owner", "", map[string]bool{"sibling": true})
	srv.NoteSessionToolPolicy("explore-wrong-owner", FacadeSurfaceVersion, "hide")
	require.Equal(t, rebuildExploreMiss, rebuildExploreText(t, srv, wrong, "localize", "Middle", false))

	shared := newSharedWorkspaceServer(t, true)
	srv.multiIndexer = shared.srv.multiIndexer
	got := rebuildWireJSONContext(t, ctx, srv, "explore", map[string]any{
		"operation": "localize", "task": "Middle", "path": filepath.Join(shared.repoB, "src"),
		"options": map[string]any{"repo": "repo"},
	}, false)
	require.Empty(t, got["evidence"], "facade path must select repo-b, overriding options.repo")
}

func TestRebuildMCPExploreStageRequirements(t *testing.T) {
	mixed := stageRebuildProfile(t, store_pebble.DefaultProfile, 5, store_pebble.StageFileGraph, []string{"python"})
	mixed.counts(t, 4, 0)
	srv := rebuildFixtureServer(t, mixed, nil)
	var opened, released atomic.Int32
	srv.pinRebuildSnapshot = func(ctx context.Context) (RebuildSnapshotPin, error) {
		snap := mixed.head.OpenSnapshot()
		if opened.Add(1) == 1 {
			if _, err := mixed.head.PublishStage(ctx, mixed.outlineRelations); err != nil {
				_ = snap.Close()
				return RebuildSnapshotPin{}, err
			}
		}
		return RebuildSnapshotPin{Snapshot: snap, Release: func() { released.Add(1) }, RepoPrefix: "repo"}, nil
	}
	srv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
	ctx := WithSessionID(t.Context(), t.Name())
	require.Equal(t, rebuildExploreHit, rebuildExploreText(t, srv, ctx, "localize", "Middle", false))
	mixed.counts(t, 4, 4)
	mixed.reopen(t)
	const mixedHit = `{"completion":{"allowed_tool_calls":0,"contract_version":2,"enforceable":false,"instruction":"These are provisional source declaration matches. No ranked or relationship result is claimed. Continue the task.","required_action":"continue_task","scope":"localization","state":"localized"},"evidence":[{"file":"repo/src/a.go","id":"middle","kind":"function","line":2,"name":"middle","rank":1}],"files":["repo/src/a.go"],"freshness":{"complete":false,"coverage":"links not available for python","pending":["contracts","derived","search"],"stage":"relations"},"index":{"profile":"default"},"scope":"declarations","symbols":["middle"],"terminal":false}`
	require.Equal(t, mixedHit, rebuildExploreText(t, srv, ctx, "localize", "Middle", false))
	require.Contains(t, rebuildExploreText(t, srv, ctx, "task", "Middle", false), `stage=relations pending=["contracts","derived","search"] complete=false links not available for python index.profile=default`)
	require.EqualValues(t, 3, released.Load())

	search := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageSearch, nil)
	search.counts(t, 3, 3)
	for _, op := range []string{"task", "localize"} {
		t.Run("rank_"+op, func(t *testing.T) {
			srv.pinRebuildSnapshot = rebuildFixturePin(mixed.pin)
			args := map[string]any{"operation": op, "task": "middle", requiredCapabilitiesArgName: []string{"search.symbols"}}
			got := rebuildWireText(t, callToolFrame(t, srv, ctx, "explore", args), true)
			require.Equal(t, `{"data":{"need":"search","published":"relations"},"error_code":"stage_pending","freshness":{"complete":false,"pending":["contracts","derived","search"],"stage":"relations"},"message":"stage search is pending (published through relations)"}`, got)
			srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
				return RebuildSnapshotPin{Snapshot: search.head.OpenSnapshot(), Release: func() {}, RepoPrefix: "repo"}, nil
			}
			got = rebuildWireText(t, callToolFrame(t, srv, ctx, "explore", args), false)
			require.Contains(t, got, "middle")
			require.Contains(t, got, "ranked")
		})
	}
	got := rebuildWireJSONContext(t, ctx, srv, "explore", map[string]any{
		"operation": "localize", "task": "Middle", "options": map[string]any{requiredCapabilitiesArgName: []string{"graph.contracts"}},
	}, true)
	require.Equal(t, "stage_pending", got["error_code"])
	require.Equal(t, "contracts", got["data"].(map[string]any)["need"])

	srv.pinRebuildSnapshot = rebuildFixturePin(mixed.pin)
	for _, args := range []map[string]any{
		{"operation": "task", "task": "Middle", "options": map[string]any{requiredCapabilitiesArgName: []string{"search.symbols"}}},
		{"task": "Middle", requiredCapabilitiesArgName: []string{"search.symbols"}},
	} {
		// An explicit operation uses the facade. Bare task args use the raw leaf.
		body := rebuildWireJSON(t, srv, "explore", args, true)
		require.Equal(t, "stage_pending", body["error_code"])
		require.Equal(t, "search", body["data"].(map[string]any)["need"])
	}
	// The two ranked successes make this the sixth successful read in ctx.
	miss := rebuildWireJSONContext(t, ctx, srv, "explore", map[string]any{"operation": "localize", "task": "MissingDecl"}, false, true)
	require.Empty(t, miss["evidence"])
	require.Equal(t, map[string]any{"stage": "relations", "pending": []any{"contracts", "derived", "search"}, "complete": false}, miss["freshness"])
}

func TestRebuildMCPExploreSavedSignature(t *testing.T) {
	f := stageRebuildProfileAtPath(t, store_pebble.DefaultProfile, 6, store_pebble.StageSearch, []string{"python"}, "z.go")
	f.counts(t, 3, 3)
	srv := rebuildFixtureServer(t, f, nil)
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return RebuildSnapshotPin{Snapshot: f.head.OpenSnapshot(), Release: func() {}, RepoPrefix: "repo"}, nil
	}
	srv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
	ctx := WithSessionID(t.Context(), t.Name())
	const taskHit = `stage=search pending=[] complete=false links not available for python index.profile=default
EXPLORE — Read

DECLARATION-ONLY
These are provisional source declaration matches. No ranked or relationship result is claimed. Continue the task.

1. Read  function  ·  z.go:1  ·  id: z.go::Read` + "\n```go\nfunc Read()\n```"
	const localizeHit = `{"completion":{"allowed_tool_calls":0,"contract_version":2,"enforceable":false,"instruction":"These are provisional source declaration matches. No ranked or relationship result is claimed. Continue the task.","required_action":"continue_task","scope":"localization","state":"localized"},"evidence":[{"file":"z.go","id":"z.go::Read","kind":"function","line":1,"name":"Read","rank":1,"signature":"func Read()"}],"files":["z.go"],"freshness":{"complete":false,"coverage":"links not available for python","pending":[],"stage":"search"},"index":{"profile":"default"},"scope":"declarations","symbols":["z.go::Read"],"terminal":false}`
	require.Equal(t, taskHit, rebuildExploreText(t, srv, ctx, "task", "Read", false))
	require.Equal(t, localizeHit, rebuildExploreText(t, srv, ctx, "localize", "Read", false))

	const prose = "how Read parses the token"
	for _, op := range []string{"task", "localize"} {
		got := rebuildExploreText(t, srv, ctx, op, prose, true)
		require.Equal(t, `{"data":{"languages":["python"]},"error_code":"links_not_available","freshness":{"complete":false,"coverage":"links not available for python","pending":[],"stage":"search"},"message":"links not available for python"}`, got)
	}
}

func TestRebuildMCPExploreDeclarationExclusions(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 7, store_pebble.StageFileGraph, nil)
	f.counts(t, 6, 0)
	snap := f.head.OpenSnapshot()
	defer func() { require.NoError(t, snap.Close()) }()
	matches, _, err := snap.FindFoldedNameCandidatesContext(t.Context(), "HiddenEvidence", 10, graph.NameSearchFilter{})
	require.NoError(t, err)
	var kinds []graph.NodeKind
	for _, match := range matches {
		kinds = append(kinds, match.Kind)
	}
	require.ElementsMatch(t, []graph.NodeKind{graph.KindContract, graph.KindContractBridge, graph.KindConfigKey}, kinds)
	srv := rebuildFixtureServer(t, f, nil)
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return RebuildSnapshotPin{Snapshot: f.head.OpenSnapshot(), Release: func() {}, RepoPrefix: "repo"}, nil
	}
	require.Equal(t, rebuildExploreMiss, rebuildExploreText(t, srv, t.Context(), "localize", "HiddenEvidence", false))
	// The indexed bare name is present, but qualified names are not an admitted shape.
	require.Equal(t, rebuildExploreHit, rebuildExploreText(t, srv, t.Context(), "localize", "Middle", false))
	for _, task := range []string{"pkg.Middle", "pkg::Middle"} {
		got := rebuildWireJSON(t, srv, "explore", map[string]any{"operation": "localize", "task": task}, true)
		require.Equal(t, "unsupported", got["error_code"])
	}
}
