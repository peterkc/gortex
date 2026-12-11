package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/exporter"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

const (
	exportBuiltinID     = "repo::builtin::go::len"
	exportBuiltinFilled = `CREATE (:Builtin:GortexNode {id: 'repo::builtin::go::len', name: 'len', language: 'go', repo_prefix: 'repo', workspace_id: 'shared-ws', project_id: 'backend', builtin: true, builtin_kind: 'func'});`
	exportBuiltinEmpty  = `CREATE (:Builtin:GortexNode {id: 'repo::builtin::go::len', name: 'len', language: 'go', repo_prefix: 'repo', builtin: true, builtin_kind: 'func'});`
	exportRiderSingle   = `// freshness: {"index":{"profile":"default"},"pending":["derived","search"],"stage":"contracts"}`
	exportRiderMulti    = `// freshness: {"complete":false,"coverage":"cross-repository links not included (deferred to b4)","index":{"profile":"default"},"pending":["derived","search"],"stage":"contracts"}`
)

func stageRebuildBuiltinExport(t *testing.T, retarget, keepBuiltin bool) (*rebuildProfileFixture, *graph.Graph) {
	t.Helper()
	ctx := t.Context()
	const file = "repo/main.go"
	const profile = store_pebble.DefaultProfile
	f := &rebuildProfileFixture{path: filepath.Join(t.TempDir(), "head"), profile: profile}
	f.reopen(t)
	worker, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "build"), profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, worker.Close()) })
	caller := &graph.Node{ID: file + "::main", Name: "main", Kind: graph.KindFunction, FilePath: file, Language: "go",
		RepoPrefix: "repo", WorkspaceID: "shared-ws", ProjectID: "backend", StartLine: 1}
	fileNode := &graph.Node{ID: file, Name: "main.go", Kind: graph.KindFile, FilePath: file, Language: "go", RepoPrefix: "repo",
		Meta: map[string]any{store_pebble.RebuildGoBuiltinScopeReceiptMeta: "main"}}
	call := &graph.Edge{From: caller.ID, To: "unresolved::len", Kind: graph.EdgeCalls, FilePath: file, Line: 2,
		Origin: graph.OriginASTInferred, Meta: map[string]any{"keep": "other data"}}
	call.SetBuiltinReceiverHint(graph.BuiltinReceiverHint{Language: "go", Form: "unbound", Name: "len"})
	nodes := []*graph.Node{caller, fileNode}
	calls := []*graph.Edge{call}
	const targetID = file + "::helper"
	if retarget {
		nodes = append(nodes, &graph.Node{ID: targetID, Name: "helper", Kind: graph.KindFunction,
			FilePath: file, Language: "go", RepoPrefix: "repo", StartLine: 5})
	}
	if keepBuiltin {
		second := *call
		second.Line = 3
		calls = append(calls, &second)
	}
	require.NoError(t, worker.AddParsedFile("repo", store_pebble.ParseFacts{
		EffectiveLanguage: "go",
		File:              graph.FileMetaRow{FilePath: file, NodeCount: len(nodes)},
		Nodes:             nodes,
		Edges:             calls,
	}))
	manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), []store_pebble.ManifestFile{{Path: file, Kind: 'f', Language: "go"}}, store_pebble.Witness{
		Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2}, Stage: store_pebble.StageManifest,
		Profile: profile, PlatformCatalogRevision: graph.PlatformCatalogRevision,
	}, rebuildTestIncarnation)
	require.NoError(t, err)
	f.publish(t, manifest)
	files, err := worker.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, manifest.Incarnation)
	require.NoError(t, err)
	base, err := worker.RetainFileGraph(ctx, files)
	require.NoError(t, err)
	f.publish(t, files)
	require.NoError(t, worker.RebuildGoBuiltins(ctx, true, 1, func(e *graph.Edge, _ func(string) (*graph.Node, error)) (string, error) {
		if e.To == "unresolved::len" && e.Kind == graph.EdgeCalls {
			return exportBuiltinID, nil
		}
		return "", nil
	}))
	var native *graph.Graph
	if retarget {
		// Both graphs move the same attributed Call. The Native fixture starts
		// with matched relationship metadata and a materialized builtin node.
		resolved := *call
		resolved.To = targetID
		move := []graph.EdgeReindex{{Edge: &resolved, OldTo: exportBuiltinID}}
		require.NoError(t, worker.ApplyLinkReindexes(ctx, move))

		native = graph.New()
		for _, n := range nodes {
			row := *n
			if n == fileNode {
				row.Meta = nil // The package-scope receipt is private to Pebble.
			}
			native.AddNode(&row)
		}
		for _, e := range calls {
			row := *e
			row.To = exportBuiltinID
			row.Meta = maps.Clone(e.Meta)
			row.Meta[graph.MetaLinkStatus] = string(graph.LinkStatusPlatform)
			native.AddEdge(&row)
		}
		native.AddNode(&graph.Node{ID: exportBuiltinID, Name: "len", Kind: graph.KindBuiltin,
			Language: "go", RepoPrefix: "repo", WorkspaceID: "shared-ws", ProjectID: "backend",
			Meta: map[string]any{"builtin": true, "builtin_kind": "func"}})
		native.ReindexEdges(move)
	}
	extractor := func(string) string { return "go" }
	require.NoError(t, worker.SettleRebuildPlatformCalls(ctx, extractor))
	require.NoError(t, worker.CheckRebuildIsolationCoverage(nil))
	f.outlineRelations, err = worker.PrepareRelations(ctx, t.TempDir(), base, extractor)
	require.NoError(t, err)
	relations, err := worker.RetainRelations(ctx, base, f.outlineRelations)
	require.NoError(t, err)
	f.outlineContracts, err = worker.PrepareContracts(ctx, t.TempDir(), relations, func(func(store_pebble.RebuildContractBatch, error) bool) {}, store_pebble.ContractCoverage{})
	require.NoError(t, err)
	return f, native
}

func TestRebuildMCPExportCypherWire(t *testing.T) {
	f, _ := stageRebuildBuiltinExport(t, false, false)
	f.publish(t, f.outlineRelations)
	f.publish(t, f.outlineContracts)
	srv := rebuildFixtureServer(t, f, nil)
	srv.graph.AddNode(&graph.Node{ID: "native-only", Name: "NativeOnly", Kind: graph.KindFunction})
	bindRebuildCountFixture(srv, f, "")
	got := rebuildWireText(t, callToolFrame(t, srv, t.Context(), "export_graph", nil), false)
	header, body, ok := strings.Cut(got, "\n")
	require.True(t, ok)
	require.Equal(t, exportRiderSingle, header)
	require.Equal(t, 1, strings.Count(got, "// freshness:"))
	require.Contains(t, body, exportBuiltinFilled+"\n")
	require.Contains(t, body, `CREATE (a)-[:CALLS {`)
	require.Contains(t, body, `keep: 'other data', link_status: 'platform'`)
	require.NotContains(t, body, "native-only")
	args := map[string]any{"format": "CyPhEr", "no_synthetic": true}
	require.Equal(t, got, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "export_graph", args), false))
	srv.multiIndexer = newSharedWorkspaceServer(t, true).srv.multiIndexer
	bindRebuildCountFixture(srv, f, "shared-ws")
	require.Equal(t, exportRiderMulti+"\n"+body, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "export_graph", nil), false))
	require.Equal(t, exportRiderMulti+"\n", rebuildWireText(t, callToolFrame(t, srv, t.Context(), "export_graph", map[string]any{"repo": "other"}), false))
	args = map[string]any{"format": "graphml"}
	graphml := rebuildWireText(t, callToolFrame(t, srv, t.Context(), "export_graph", args), false)
	require.Contains(t, graphml, "native-only")
	require.NotContains(t, graphml, "// freshness:")
	path := filepath.Join(t.TempDir(), "native.cypher")
	written := rebuildWireJSON(t, srv, "export_graph", map[string]any{"output_path": path}, false)
	require.Equal(t, path, written["output_path"])
	fileBody, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(fileBody), "native-only")
	require.NotContains(t, string(fileBody), "// freshness:")
	// output_dir alone is a native Cypher request, even though only Mermaid writes there.
	outDir := filepath.Join(t.TempDir(), "cypher")
	dirBody := rebuildWireText(t, callToolFrame(t, srv, t.Context(), "export_graph", map[string]any{"output_dir": outDir}), false)
	require.Contains(t, dirBody, "native-only")
	require.NotContains(t, dirBody, "// freshness:")
	_, err = os.Stat(outDir)
	require.True(t, os.IsNotExist(err))
	srv.pinRebuildSnapshot = nil
	native := rebuildWireText(t, callToolFrame(t, srv, t.Context(), "export_graph", nil), false)
	require.True(t, strings.HasPrefix(native, "CREATE "))
	require.Contains(t, native, "native-only")
}

func TestRebuildMCPExportCypherRetargetedBuiltin(t *testing.T) {
	t.Setenv("GORTEX_GRAPH_SHARDS", "1")
	const realCall = `MATCH (a:GortexNode {id: 'repo/main.go::main'}), (b:GortexNode {id: 'repo/main.go::helper'}) CREATE (a)-[:CALLS {origin: 'ast_inferred', file_path: 'repo/main.go', line: 2, keep: 'other data', platform_receiver_form: 'unbound', platform_receiver_language: 'go', platform_receiver_name: 'len'}]->(b);`
	const builtinCall = `MATCH (a:GortexNode {id: 'repo/main.go::main'}), (b:GortexNode {id: 'repo::builtin::go::len'}) CREATE (a)-[:CALLS {origin: 'ast_inferred', file_path: 'repo/main.go', line: 3, keep: 'other data', link_status: 'platform', platform_receiver_form: 'unbound', platform_receiver_language: 'go', platform_receiver_name: 'len'}]->(b);`
	for _, tc := range []struct {
		name        string
		keepBuiltin bool
	}{
		{"last_call_retargeted", false},
		{"another_call_survives", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, native := stageRebuildBuiltinExport(t, true, tc.keepBuiltin)
			f.publish(t, f.outlineRelations)
			f.publish(t, f.outlineContracts)
			pinned := rebuildFixtureServer(t, f, nil)
			bindRebuildCountFixture(pinned, f, "")
			nativeSrv := serverForGraph(t, native)

			for _, tool := range []string{"export_graph", "edit"} {
				t.Run(tool, func(t *testing.T) {
					ctx := t.Context()
					args := map[string]any{"format": "cypher"}
					if tool == "edit" {
						ctx = WithSessionID(ctx, t.Name())
						pinned.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
						nativeSrv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
						args = map[string]any{"operation": "export_graph", "arguments": args}
					}
					nativeFrame := callToolFrame(t, nativeSrv, ctx, tool, args)
					pinnedFrame := callToolFrame(t, pinned, ctx, tool, args)
					t.Logf("unmodified Native reply: %s", nativeFrame)
					t.Logf("unmodified pinned reply: %s", pinnedFrame)
					nativeBody := rebuildWireText(t, nativeFrame, false)
					got := rebuildWireText(t, pinnedFrame, false)
					header, pinnedBody, ok := strings.Cut(got, "\n")
					require.True(t, ok)
					require.Equal(t, exportRiderSingle, header)
					require.NotContains(t, pinnedBody, "// freshness:")
					require.NotContains(t, nativeBody, "// freshness:")

					countLine := func(lines []string, want string) int {
						n := 0
						for _, line := range lines {
							if line == want {
								n++
							}
						}
						return n
					}
					nativeLines := strings.SplitAfter(nativeBody, "\n")
					pinnedLines := strings.SplitAfter(pinnedBody, "\n")
					const builtinNode = exportBuiltinFilled + "\n"
					require.Equal(t, 1, countLine(nativeLines, builtinNode), "Native keeps one attributed builtin node")
					require.Equal(t, 1, countLine(pinnedLines, realCall+"\n"), "the retargeted Call must reach the real function")
					omitted := []string{}
					want := nativeBody
					if tc.keepBuiltin {
						require.Equal(t, 1, countLine(pinnedLines, builtinNode), "the surviving Call must retain the exact builtin node")
						require.Equal(t, 1, countLine(pinnedLines, builtinCall+"\n"), "the other builtin Call must survive unchanged")
					} else {
						require.NotContains(t, pinnedBody, exportBuiltinID)
						// D168 allows removing only the exact orphan node line. Both
						// sides have checked attribution, so D163 needs no ID change.
						i := slices.Index(nativeLines, builtinNode)
						want = strings.Join(slices.Delete(nativeLines, i, i+1), "")
						omitted = append(omitted, exportBuiltinID)
					}
					t.Logf("omitted builtin IDs: %q", omitted)
					require.Equal(t, want, pinnedBody, "all other Cypher bytes must match Native")
				})
			}
		})
	}
}

func TestRebuildMCPExportCypherCheckpointOneBytes(t *testing.T) {
	f := stageRebuildArchitecture(t, false, false, "")
	f.publish(t, f.outlineRelations)
	f.publish(t, f.outlineContracts)
	srv := rebuildFixtureServer(t, f, nil)
	bindRebuildCountFixture(srv, f, "")

	// Checkpoint 1 (623370d08467): the two functions and their checked call.
	const want = exportRiderSingle + "\n" + `CREATE (:Function:GortexNode {id: 'repo/main.go::helper', name: 'helper', file_path: 'repo/main.go', start_line: 3, language: 'go', repo_prefix: 'repo'});
CREATE (:Function:GortexNode {id: 'repo/main.go::main', name: 'main', file_path: 'repo/main.go', start_line: 1, language: 'go', repo_prefix: 'repo'});
MATCH (a:GortexNode {id: 'repo/main.go::main'}), (b:GortexNode {id: 'repo/main.go::helper'}) CREATE (a)-[:CALLS {origin: 'ast_inferred', file_path: 'repo/main.go', line: 2}]->(b);
`
	args := map[string]any{"kinds": "function"}
	require.Equal(t, want, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "export_graph", args), false))
}

func TestRebuildMCPExportCypherProof(t *testing.T) {
	for _, tc := range []struct {
		name, omission string
		mixed          bool
	}{
		{"normal", "", false},
		{"mixed", "", true},
		{"omitted", "repo", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stageRebuildArchitecture(t, tc.mixed, false, tc.omission)
			srv := rebuildFixtureServer(t, f, nil)
			bindRebuildCountFixture(srv, f, "")
			obj := rebuildWireJSON(t, srv, "export_graph", nil, true)
			require.Equal(t, "stage_pending", obj["error_code"])
			require.Equal(t, map[string]any{"need": "relations", "published": "file_graph"}, obj["data"])
			f.publish(t, f.outlineRelations)
			if tc.mixed {
				require.Equal(t, rebuildCountMixed, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "export_graph", nil), true))
				return
			}
			obj = rebuildWireJSON(t, srv, "export_graph", nil, true)
			require.Equal(t, "stage_pending", obj["error_code"])
			require.Equal(t, map[string]any{"need": "contracts", "published": "relations"}, obj["data"])
			if tc.omission != "" {
				f.publish(t, f.outlineContracts)
				require.Equal(t, rebuildCountOmission, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "export_graph", nil), true))
			}
		})
	}
}

func TestRebuildMCPExportCypherFacade(t *testing.T) {
	f := stageRebuildArchitecture(t, false, false, "")
	f.publish(t, f.outlineRelations)
	f.publish(t, f.outlineContracts)
	srv := rebuildFixtureServer(t, f, nil)
	bindRebuildCountFixture(srv, f, "")
	want := rebuildWireText(t, callToolFrame(t, srv, t.Context(), "export_graph", nil), false)
	ctx := WithSessionID(t.Context(), "cypher-facade")
	srv.NoteSessionToolPolicy("cypher-facade", FacadeSurfaceVersion, "hide")
	args := map[string]any{"operation": "export_graph", "arguments": map[string]any{"format": "cypher"}}
	require.Equal(t, want, rebuildWireText(t, callToolFrame(t, srv, ctx, "edit", args), false))
	res, err := srv.handleSetPlanningMode(ctx, makeReq("set_planning_mode", map[string]any{"mode": "planning"}))
	require.NoError(t, err)
	require.False(t, res.IsError)
	var pins atomic.Int32
	pin := srv.pinRebuildSnapshot
	srv.pinRebuildSnapshot = func(ctx context.Context) (RebuildSnapshotPin, error) {
		pins.Add(1)
		return pin(ctx)
	}
	outputPath := filepath.Join(t.TempDir(), "blocked.cypher")
	fileArgs := map[string]any{"operation": "export_graph", "arguments": map[string]any{"format": "cypher", "output_path": outputPath}}
	// The daemon leaves a blocked call unmarked. Cover both an inline read
	// and a file write at the HandleMessage boundary it uses.
	for _, deniedArgs := range []map[string]any{args, fileArgs} {
		frame := callToolFrame(t, srv, ctx, "edit", deniedArgs)
		var reply struct {
			Error  struct{ Code int } `json:"error"`
			Result json.RawMessage    `json:"result"`
		}
		require.NoError(t, json.Unmarshal([]byte(frame), &reply))
		require.Equal(t, -32602, reply.Error.Code, frame)
		require.Empty(t, reply.Result, frame)
	}
	require.False(t, srv.IsToolEnabledForSession(ctx, "edit"))
	_, err = os.Stat(outputPath)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Zero(t, pins.Load())

	// Wrapper-level coverage only: the daemon would not mark this call.
	wrapperBlocked := rebuildWireJSONContext(t, WithAuthorizedToolCall(ctx, "edit"), srv, "edit", args, true)
	require.Equal(t, string(ErrCodeToolBlockedByMode), wrapperBlocked["error_code"])
	require.NotContains(t, wrapperBlocked, "freshness")
}

func TestRebuildExportBuiltinBoundary(t *testing.T) {
	const path = "repo/main.go"
	const detached = "repo/unresolved::site"
	caller := &graph.Node{ID: path + "::main", Kind: graph.KindFunction, FilePath: path, Language: "go", RepoPrefix: "repo",
		WorkspaceID: "shared-ws", ProjectID: "backend"}
	file := &graph.Node{ID: path, Kind: graph.KindFile, FilePath: path, Language: "go", RepoPrefix: "repo",
		WorkspaceID: "shared-ws", ProjectID: "backend"}
	edge := func(from, file string, kind graph.EdgeKind) *graph.Edge {
		return &graph.Edge{From: from, To: exportBuiltinID, FilePath: file, Kind: kind}
	}
	exact := *caller
	exact.ID += "#exact"
	exact.WorkspaceID, exact.ProjectID = "exact-ws", "exact-project"
	wantExact := strings.ReplaceAll(strings.ReplaceAll(exportBuiltinFilled, "shared-ws", "exact-ws"), "backend", "exact-project")
	without := edge(detached, "repo/absent.go", graph.EdgeCalls)
	with := edge(caller.ID, path, graph.EdgeCalls)
	for _, tc := range []struct {
		name  string
		edges []*graph.Edge
		want  string
	}{
		{"boundary_first", []*graph.Edge{with, without}, exportBuiltinFilled},
		{"boundary_last", []*graph.Edge{without, with}, exportBuiltinFilled},
		{"without_boundary", []*graph.Edge{without}, exportBuiltinEmpty},
		{"enclosing", []*graph.Edge{edge(caller.ID+"#binding", path, graph.EdgeCalls)}, exportBuiltinFilled},
		{"exact_over_enclosing", []*graph.Edge{edge(exact.ID, path, graph.EdgeCalls)}, wantExact},
		{"recording_file", []*graph.Edge{edge(detached, path, graph.EdgeCalls)}, exportBuiltinFilled},
		{"spelled_repo_conflict", []*graph.Edge{edge("other/unresolved::site", path, graph.EdgeCalls), without}, exportBuiltinEmpty},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			g := rebuildExportGraph("repo", []*graph.Node{caller, file, &exact}, tc.edges)
			_, err := exporter.WriteCypher(&out, g, exporter.Options{})
			require.NoError(t, err)
			lines := strings.Split(out.String(), "\n")
			i := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, "CREATE (:Builtin:GortexNode") })
			require.GreaterOrEqual(t, i, 0)
			require.Equal(t, tc.want, lines[i])
		})
	}
}

func TestRebuildExportStoredEdgeScope(t *testing.T) {
	const path = "repo/main.go"
	nodes := []*graph.Node{
		{ID: "caller", Kind: graph.KindFunction, FilePath: path, RepoPrefix: "repo"},
		{ID: "helper", Kind: graph.KindFunction, FilePath: path, RepoPrefix: "repo"},
	}
	meta := map[string]any{graph.MetaLinkStatus: "stored", "keep": "yes"}
	kept := &graph.Edge{From: "caller", To: exportBuiltinID, Kind: graph.EdgeCalls, Meta: meta}
	ordinary := &graph.Edge{From: "caller", To: "helper", Kind: graph.EdgeCalls, Meta: meta}
	ref := &graph.Edge{From: "helper", To: exportBuiltinID, Kind: graph.EdgeReferences, Meta: meta}
	noStatus := &graph.Edge{From: "helper", To: exportBuiltinID, Kind: graph.EdgeCalls}
	foreign := &graph.Edge{From: "caller", To: "sibling::builtin::go::len", Kind: graph.EdgeCalls, Meta: meta}
	flagged := &graph.Edge{From: "caller", To: "helper", Kind: graph.EdgeCalls, CrossRepo: true, Line: 41}
	foreignKind := &graph.Edge{From: "caller", To: "helper", Kind: graph.EdgeCrossRepoCalls}
	g := rebuildExportGraph("repo", nodes, []*graph.Edge{kept, ordinary, ref, noStatus, foreign, flagged, foreignKind})
	var out bytes.Buffer
	_, err := exporter.WriteCypher(&out, g, exporter.Options{})
	require.NoError(t, err)
	body := out.String()
	require.Equal(t, 1, strings.Count(body, "link_status:"))
	require.Contains(t, body, "keep: 'yes', link_status: 'stored'")
	require.Equal(t, 3, strings.Count(body, "keep: 'yes'"))
	require.NotContains(t, body, "sibling::")
	require.NotContains(t, body, "cross_repo:")
	require.NotContains(t, body, "CROSS_REPO_CALLS")
	require.Equal(t, "stored", ordinary.Meta[graph.MetaLinkStatus])
}
