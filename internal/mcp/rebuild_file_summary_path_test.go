package mcp

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildMVPFileSummaryPinnedPathIdentity(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	const outer = "repo/f.go::Outer"
	const inner = "repo/repo/f.go::Inner"
	f := publishSummaryPathFixture(t, []*graph.Node{
		{ID: outer, Name: "Outer", FilePath: "repo/f.go", RepoPrefix: "repo", Language: "go", Kind: graph.KindFunction, StartLine: 1},
		{ID: inner, Name: "Inner", FilePath: "repo/repo/f.go", RepoPrefix: "repo", Language: "go", Kind: graph.KindFunction, StartLine: 1},
	})
	srv := usageWirePilotServer(t, f)
	root := "/src"
	if filepath.Separator == '\\' {
		root = "C:/src"
	}
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return (RebuildSnapshotPin{
			Snapshot: f.head.OpenSnapshotWithPublicationID(), RepoPrefix: "repo", CheckoutRoot: root,
		}).WithPilotAdmission(), nil
	}

	type pathCase struct{ name, path, id string }
	cases := []pathCase{
		{"absolute checkout path", root + "/repo/f.go", inner},
		{"prefixed relative path", "repo/f.go", outer},
		{"bare relative path", "f.go", outer},
		{"normalized absolute path", root + "/./repo//sub/../f.go", inner},
		{"normalized prefixed path", "./repo//sub/../f.go", outer},
		{"sibling root", root + "-other/repo/f.go", ""},
		{"absolute escape", root + "/../repo/f.go", ""},
		{"relative escape", "../repo/f.go", ""},
		{"prefixed escape", "./repo/../f.go", ""},
		{"checkout root itself", root, ""},
		{"NUL", "repo/f.go\x00", ""},
	}
	if filepath.Separator == '\\' {
		cases = append(cases,
			pathCase{"Windows absolute separators", `C:\src\repo\f.go`, inner},
			pathCase{"Windows relative separators", `repo\f.go`, outer},
			pathCase{"different Windows drive", `D:\src\repo\f.go`, ""},
		)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// One session per case: a shared session adds the momentum note
			// on later reads, which is not what this test checks.
			ctx := WithSessionID(t.Context(), t.Name())
			got := rebuildWireJSONContext(t, ctx, srv, "get_file_summary", map[string]any{"path": tc.path, "format": "json", "max_bytes": 0}, false)
			require.Equal(t, map[string]any{"profile": "full"}, got["index"])
			if tc.id != "" {
				require.Equal(t, []string{tc.id}, rebuildResultIDs(t, got, "nodes"))
				return
			}
			require.Equal(t, string(ErrCodeFileNotIndexed), got["condition"])
			require.NotContains(t, got, "nodes")
			require.Contains(t, got, "data")
			require.Equal(t, tc.path, got["data"].(map[string]any)["path"], "invalid paths are not lowered to graph keys")
		})
	}
}

func TestRebuildMVPFileSummaryPinnedScopeDenialAndMiss(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	f := publishMVPUsageFixture(t, summaryWireFacts(), store_pebble.FullProfile)
	srv := usageWirePilotServer(t, f)
	const absent = "repo/missing.ts"
	args := map[string]any{"path": absent, "format": "json", "max_bytes": 0}
	miss := rebuildWireJSON(t, srv, "get_file_summary", args, false)
	require.Equal(t, string(ErrCodeFileNotIndexed), miss["condition"])
	require.NotContains(t, miss, "nodes")
	require.Equal(t, map[string]any{
		"path": absent, "indexed": false, "out_of_scope": false, "excluded": false, "unindexable": false,
	}, miss["data"])

	args["repo"] = "not-repo"
	denied := rebuildWireJSON(t, srv, "get_file_summary", args, false)
	require.Equal(t, string(ErrCodeFileNotIndexed), denied["condition"])
	require.NotContains(t, denied, "nodes")
	require.Equal(t, map[string]any{"path": absent, "out_of_scope": true}, denied["data"])
	require.Contains(t, denied["message"], "current repo/project/ref scope")
	require.NotContains(t, denied["message"], "is indexed")
}

func publishSummaryPathFixture(t *testing.T, nodes []*graph.Node) *rebuildProfileFixture {
	t.Helper()
	ctx := t.Context()
	f := &rebuildProfileFixture{path: filepath.Join(t.TempDir(), "head"), profile: store_pebble.FullProfile}
	f.reopen(t)
	worker, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "build"), f.profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, worker.Close()) })
	var manifestFiles []store_pebble.ManifestFile
	for _, n := range nodes {
		manifestFiles = append(manifestFiles, store_pebble.ManifestFile{Path: n.FilePath, Kind: 'f', Language: n.Language})
		require.NoError(t, worker.AddParsedFile(n.RepoPrefix, store_pebble.ParseFacts{
			EffectiveLanguage: n.Language, File: graph.FileMetaRow{FilePath: n.FilePath, NodeCount: 1}, Nodes: []*graph.Node{n},
		}))
	}
	manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), manifestFiles, store_pebble.Witness{
		Input: store_pebble.HeadDigest{29}, Recipe: store_pebble.HeadDigest{3}, Stage: store_pebble.StageManifest,
		Profile: f.profile, PlatformCatalogRevision: graph.PlatformCatalogRevision,
	}, rebuildTestIncarnation)
	require.NoError(t, err)
	f.publish(t, manifest)
	files, err := worker.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, manifest.Incarnation)
	require.NoError(t, err)
	base, err := worker.RetainFileGraph(ctx, files)
	require.NoError(t, err)
	f.publish(t, files)
	require.NoError(t, worker.CheckRebuildIsolationCoverage(nil))
	relations, err := worker.PrepareRelations(ctx, t.TempDir(), base, func(string) string { return "go" })
	require.NoError(t, err)
	retained, err := worker.RetainRelations(ctx, base, relations)
	require.NoError(t, err)
	f.publish(t, relations)
	contracts, err := worker.PrepareContracts(ctx, t.TempDir(), retained, func(func(store_pebble.RebuildContractBatch, error) bool) {}, store_pebble.ContractCoverage{})
	require.NoError(t, err)
	f.publish(t, contracts)
	return f
}
