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
	rebuildFilesRepo      = "repo"
	rebuildFilesWorkspace = "workspace-a"
)

type rebuildFilesFixture struct {
	*rebuildProfileFixture
	fileGraph store_pebble.StageTables
	finish    []store_pebble.StageTables
}

func stageRebuildFiles(t *testing.T, marker byte) *rebuildFilesFixture {
	t.Helper()
	ctx := t.Context()
	f := &rebuildProfileFixture{path: filepath.Join(t.TempDir(), "head"), profile: store_pebble.DefaultProfile, text: make(map[string]string)}
	f.reopen(t)
	builder, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "builder"), f.profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, builder.Close()) })
	files := []store_pebble.ManifestFile{
		{Path: "cafe\u0301.go", Language: "go", Kind: 'f'},
		{Path: "testdata/sample.go", Language: "go", Kind: 'f'},
		{Path: "link.go", Language: "go", Kind: 'l'},
	}
	node := func(name string, kind graph.NodeKind) *graph.Node {
		id := rebuildFilesRepo + "/" + name
		return &graph.Node{ID: id, FilePath: id, Name: name, Language: "go", Kind: kind, RepoPrefix: rebuildFilesRepo}
	}
	f.nodes = []*graph.Node{
		node("café.go", graph.KindFile),
		node("testdata/sample.go", graph.KindFixture),
		node("link.go", graph.KindFile),
	}
	if marker == 2 {
		files = append(files, store_pebble.ManifestFile{Path: "next.go", Language: "go", Kind: 'f'})
		f.nodes = append(f.nodes, node("next.go", graph.KindFile))
	}
	manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), files, store_pebble.Witness{
		Input: store_pebble.HeadDigest{marker}, Recipe: store_pebble.HeadDigest{1}, Stage: store_pebble.StageManifest, Profile: f.profile,
	}, rebuildTestIncarnation)
	require.NoError(t, err)
	f.publish(t, manifest)
	for _, n := range f.nodes {
		require.NoError(t, builder.AddParsedFile(rebuildFilesRepo, store_pebble.ParseFacts{
			EffectiveLanguage: "go", File: graph.FileMetaRow{FilePath: n.FilePath, NodeCount: 1}, Nodes: []*graph.Node{n},
		}))
	}
	stub := node("skipped.go", graph.KindFile)
	stub.Meta = map[string]any{"skip_reason": "size", "skipped_due_to_size": true}
	builder.AddNode(stub) // no manifest leaf or parse receipt, as for checked size skips
	f.nodes = append(f.nodes, stub)
	fileGraph, err := builder.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, manifest.Incarnation)
	require.NoError(t, err)
	base, err := builder.RetainFileGraph(ctx, fileGraph)
	require.NoError(t, err)
	require.NoError(t, builder.CheckRebuildIsolationCoverage(nil))
	relations, err := builder.PrepareRelations(ctx, t.TempDir(), base, nil)
	require.NoError(t, err)
	derived, err := store_pebble.PrepareDeferredDerived(t.TempDir(), relations)
	require.NoError(t, err)
	search, err := builder.PrepareSearch(ctx, t.TempDir(), derived.Witness, derived.Incarnation, func(*graph.Node) (string, bool) {
		return "", false
	})
	require.NoError(t, err)
	return &rebuildFilesFixture{rebuildProfileFixture: f, fileGraph: fileGraph, finish: []store_pebble.StageTables{relations, derived, search}}
}

func (f *rebuildFilesFixture) server(t *testing.T, provider func(*store_pebble.Snapshot) error) *Server {
	t.Helper()
	srv := rebuildFixtureServer(t, f.rebuildProfileFixture, nil)
	// rebuildFixtureServer omits four off-profile nodes in its profile
	// fixture. The manifest test supplies its own complete SQLite control.
	for _, n := range f.nodes {
		srv.graph.AddNode(n)
	}
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		snap := f.head.OpenSnapshot()
		if provider != nil {
			if err := provider(snap); err != nil {
				_ = snap.Close()
				return RebuildSnapshotPin{}, err
			}
		}
		return RebuildSnapshotPin{
			Snapshot: snap, Release: func() {},
			RepoPrefix: rebuildFilesRepo, WorkspaceID: rebuildFilesWorkspace,
		}, nil
	}
	return srv
}

func (f *rebuildFilesFixture) savedCounts(t *testing.T, files, nodes int) {
	t.Helper()
	snap := f.head.OpenSnapshot()
	defer func() { require.NoError(t, snap.Close()) }()
	var got []string
	require.NoError(t, snap.ManifestFiles(t.Context(), func(row store_pebble.ManifestFile) error {
		got = append(got, row.Path)
		return nil
	}))
	require.Len(t, got, files)
	require.Contains(t, got, "testdata/sample.go")
	require.NotContains(t, got, "skipped.go")
	require.Equal(t, nodes, snap.NodeCount())
	if nodes > 0 {
		got := 0
		for range snap.NodesByKind(graph.KindFile) {
			got++
		}
		require.Equal(t, nodes-1, got)
	}
	require.NoError(t, snap.ReadError())
}

func requireRebuildFiles(t *testing.T, reply map[string]any, ids []string, freshness map[string]any) {
	t.Helper()
	require.Equal(t, ids, rebuildResultIDs(t, reply, "files"))
	require.Equal(t, float64(len(ids)), reply["count"])
	require.Equal(t, freshness, reply["freshness"])
	require.Equal(t, map[string]any{"profile": "default"}, reply["index"])
}

func TestRebuildMCPFindFilesManifest(t *testing.T) {
	f := stageRebuildFiles(t, 1)
	f.savedCounts(t, 3, 0)
	srv := f.server(t, nil)
	args := map[string]any{"glob": "**/*.go", "repo": rebuildFilesRepo, "format": "json"}
	manifest := rebuildWireJSON(t, srv, "find_files", args, false)
	requireRebuildFiles(t, manifest, []string{"repo/café.go", "repo/link.go", "repo/testdata/sample.go"}, map[string]any{
		"stage": "manifest", "pending": []any{"file_graph", "relations", "contracts", "derived", "search"}, "complete": false,
	})
	const session = "rebuild-manifest-search"
	srv.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
	ctx := WithSessionID(t.Context(), session)
	alias := rebuildWireJSONContext(t, ctx, srv, "search", map[string]any{
		"operation": "files",
		"options":   map[string]any{"glob": "**/*.go", "repo": rebuildFilesRepo},
		"format":    "json",
	}, false)
	require.Equal(t, manifest, alias)
	require.Equal(t, []any{
		map[string]any{"path": "café.go", "repo": rebuildFilesRepo, "language": "go", "id": "repo/café.go"},
		map[string]any{"path": "link.go", "repo": rebuildFilesRepo, "language": "go", "id": "repo/link.go"},
		map[string]any{"path": "testdata/sample.go", "repo": rebuildFilesRepo, "language": "go", "id": "repo/testdata/sample.go"},
	}, manifest["files"])
	limited := rebuildWireJSON(t, srv, "find_files", map[string]any{"query": ".go", "limit": 1}, false)
	require.Equal(t, []string{"repo/café.go"}, rebuildResultIDs(t, limited, "files"))
	require.Equal(t, true, limited["truncated"])

	pinManifest := srv.pinRebuildSnapshot
	srv.pinRebuildSnapshot = func(ctx context.Context) (RebuildSnapshotPin, error) {
		pin, err := pinManifest(ctx)
		pin.RepoPrefix = ""
		return pin, err
	}
	unprefixed := rebuildWireJSON(t, srv, "find_files", map[string]any{"query": "café.go"}, false)
	require.Equal(t, []string{"café.go"}, rebuildResultIDs(t, unprefixed, "files"))
	require.NotContains(t, unprefixed["files"].([]any)[0], "repo")
	srv.pinRebuildSnapshot = pinManifest

	f.publish(t, f.fileGraph)
	f.savedCounts(t, 3, 4)
	reply := rebuildWireJSON(t, srv, "find_files", args, false)
	completeIDs := []string{"repo/café.go", "repo/link.go", "repo/skipped.go"}
	requireRebuildFiles(t, reply, completeIDs, map[string]any{
		"stage": "file_graph", "pending": []any{"relations", "contracts", "derived", "search"},
	})
	pin := srv.pinRebuildSnapshot
	srv.pinRebuildSnapshot = nil
	native := rebuildWireJSON(t, srv, "find_files", args, false)
	delete(reply, "freshness")
	delete(reply, "index")
	require.Equal(t, native, reply, "completed file membership and rows must match native")
	srv.pinRebuildSnapshot = pin
	for _, tables := range f.finish {
		f.publish(t, tables)
	}
	f.savedCounts(t, 3, 4)
	// The facade has a separate session. This is the default session's sixth read.
	requireRebuildFiles(t, rebuildWireJSON(t, srv, "find_files", args, false, true), completeIDs, map[string]any{
		"stage": "search", "pending": []any{},
	})
}

func TestRebuildMCPFindFilesStageAndPin(t *testing.T) {
	f := stageRebuildFiles(t, 1)
	next := stageRebuildFiles(t, 2)
	f.savedCounts(t, 3, 0)
	next.savedCounts(t, 4, 0)
	next.publish(t, next.fileGraph)
	var opened, released atomic.Int32
	srv := f.server(t, nil)
	srv.pinRebuildSnapshot = func(ctx context.Context) (RebuildSnapshotPin, error) {
		var snap *store_pebble.Snapshot
		switch opened.Add(1) {
		case 1:
			snap = f.head.OpenSnapshot()
			if _, err := f.head.PublishStage(ctx, f.fileGraph); err != nil {
				_ = snap.Close()
				return RebuildSnapshotPin{}, err
			}
		case 2:
			snap = f.head.OpenSnapshot()
		default:
			snap = next.head.OpenSnapshot()
		}
		return RebuildSnapshotPin{Snapshot: snap, Release: func() { released.Add(1) }, RepoPrefix: rebuildFilesRepo}, nil
	}
	args := map[string]any{"glob": "**/*.go"}
	old := rebuildWireJSON(t, srv, "find_files", args, false)
	requireRebuildFiles(t, old, []string{"repo/café.go", "repo/link.go", "repo/testdata/sample.go"}, map[string]any{
		"stage": "manifest", "pending": []any{"file_graph", "relations", "contracts", "derived", "search"}, "complete": false,
	})
	current := rebuildWireJSON(t, srv, "find_files", args, false)
	requireRebuildFiles(t, current, []string{"repo/café.go", "repo/link.go", "repo/skipped.go"}, map[string]any{
		"stage": "file_graph", "pending": []any{"relations", "contracts", "derived", "search"},
	})
	newest := rebuildWireJSON(t, srv, "find_files", args, false)
	requireRebuildFiles(t, newest, []string{"repo/café.go", "repo/link.go", "repo/next.go", "repo/skipped.go"}, map[string]any{
		"stage": "file_graph", "pending": []any{"relations", "contracts", "derived", "search"},
	})
	require.EqualValues(t, 3, opened.Load())
	require.EqualValues(t, 3, released.Load())
	f.savedCounts(t, 3, 4)
	next.reopen(t)
	next.savedCounts(t, 4, 5)
	require.Equal(t, newest, rebuildWireJSON(t, next.server(t, nil), "find_files", args, false))
}

func TestRebuildMCPFindFilesScopeAndRefusal(t *testing.T) {
	f := stageRebuildFiles(t, 1)
	f.savedCounts(t, 3, 0)
	var opens atomic.Int32
	srv := f.server(t, func(*store_pebble.Snapshot) error {
		opens.Add(1)
		return nil
	})
	// A native sibling is never a fallback for a selector outside this pin.
	srv.graph.AddNode(&graph.Node{ID: "other/café.go", FilePath: "other/café.go", Kind: graph.KindFile, RepoPrefix: "other"})
	require.Equal(t, 5, srv.graph.Stats().TotalNodes)
	wrong := rebuildWireJSON(t, srv, "find_files", map[string]any{"glob": "*.go", "repo": "other"}, false)
	require.Equal(t, float64(0), wrong["count"])
	require.Empty(t, rebuildResultIDs(t, wrong, "files"))
	wrongWorkspace := rebuildWireJSON(t, srv, "find_files", map[string]any{
		"glob": "*.go", "repo": rebuildFilesRepo, "workspace": "workspace-b",
	}, false)
	require.Empty(t, rebuildResultIDs(t, wrongWorkspace, "files"))
	pathLimited := rebuildWireJSON(t, srv, "find_files", map[string]any{
		"query": "sm.go", "fuzzy": true, "path": "testdata,./testdata", "repo": rebuildFilesRepo, "workspace": rebuildFilesWorkspace,
	}, false)
	require.Equal(t, []string{"repo/testdata/sample.go"}, rebuildResultIDs(t, pathLimited, "files"))
	refusal := rebuildWireJSON(t, srv, "find_files", map[string]any{
		"glob": strings.Repeat("a", maxGlobBytes+1), "format": "gcx",
	}, true)
	require.Equal(t, string(ErrCodeInvalidArgument), refusal["error_code"])
	require.Contains(t, refusal["message"], "`glob` is too large")
	require.NotContains(t, refusal, "files")
	f.savedCounts(t, 3, 0)
	require.EqualValues(t, 4, opens.Load())

	t.Run("project", func(t *testing.T) {
		srv := f.server(t, nil)
		pin := srv.pinRebuildSnapshot
		srv.pinRebuildSnapshot = func(ctx context.Context) (RebuildSnapshotPin, error) {
			owner, err := pin(ctx)
			owner.ProjectID = "project-a"
			return owner, err
		}
		args := map[string]any{"query": "sample.go", "repo": rebuildFilesRepo, "workspace": rebuildFilesWorkspace, "project": "project-a"}
		matching := rebuildWireJSON(t, srv, "find_files", args, false)
		require.Equal(t, []string{"repo/testdata/sample.go"}, rebuildResultIDs(t, matching, "files"))
		args["project"] = "project-b"
		mismatch := rebuildWireJSON(t, srv, "find_files", args, false)
		require.Empty(t, rebuildResultIDs(t, mismatch, "files"))
	})

	empty := &rebuildProfileFixture{path: filepath.Join(t.TempDir(), "empty"), profile: store_pebble.DefaultProfile}
	empty.reopen(t)
	res := rebuildWireJSON(t, (&rebuildFilesFixture{rebuildProfileFixture: empty}).server(t, nil), "find_files", map[string]any{"glob": "*.go"}, true)
	require.Equal(t, "not_published", res["error_code"])
	require.NotContains(t, res, "freshness")
	require.NotContains(t, res, "files")
}
