package mcp

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

const (
	wantArchitectureFile      = `{"contracts":{"by_role":{},"by_type":{},"by_workspace":{},"total":0},"cross_repo":[],"entry_points":[{"fan_out":1,"file_path":"repo/main.go","id":"repo/main.go::main","name":"main"}],"freshness":{"pending":["derived","search"],"stage":"contracts"},"hierarchy":{"edge_count":0,"edges":[],"leaf_count":2,"level":"file","node_count":1,"nodes":[{"id":"file:repo/main.go","label":"main.go","leaf_count":2}],"self_loops":{"file:repo/main.go":1}},"index":{"profile":"default"},"sections":{"communities":"unsupported","contracts":"available","hierarchy":"available","hotspots":"unsupported","processes":"unsupported","relations":"available","summary":"available"},"summary":{"languages":[{"name":"go","nodes":3}],"primary_language":"go","total_edges":1,"total_nodes":3,"total_nodes_unscoped":3}}`
	wantArchitectureMulti     = `{"contracts":{"by_role":{},"by_type":{},"by_workspace":{},"total":0},"entry_points":[{"fan_out":1,"file_path":"repo/main.go","id":"repo/main.go::main","name":"main"}],"freshness":{"complete":false,"coverage":"cross-repository links not included (deferred to b4)","pending":["derived","search"],"stage":"contracts"},"hierarchy":{"edge_count":0,"edges":[],"leaf_count":2,"level":"file","node_count":1,"nodes":[{"id":"file:repo/main.go","label":"main.go","leaf_count":2}],"self_loops":{"file:repo/main.go":1}},"index":{"profile":"default"},"sections":{"communities":"unsupported","contracts":"available","hierarchy":"available","hotspots":"unsupported","processes":"unsupported","relations":"available","summary":"available"},"summary":{"languages":[{"name":"go","nodes":3}],"primary_language":"go","total_edges":1,"total_nodes":3,"total_nodes_unscoped":3}}`
	wantArchitectureMixed     = `{"contracts":{"by_role":{},"by_type":{},"by_workspace":{},"total":0},"freshness":{"complete":false,"coverage":"links not available for python; cross-repository links not included (deferred to b4)","pending":["derived","search"],"stage":"contracts"},"index":{"profile":"default"},"sections":{"communities":"unsupported","contracts":"available","hierarchy":"links_not_available","hotspots":"unsupported","processes":"unsupported","relations":"links_not_available","summary":"available"},"summary":{"languages":[{"name":"go","nodes":3},{"name":"python","nodes":2}],"primary_language":"go","total_nodes":5,"total_nodes_unscoped":5}}`
	wantArchitectureOmission  = `{"freshness":{"complete":false,"coverage":"contract coverage is incomplete in the requested scope","pending":["derived","search"],"stage":"contracts"},"index":{"profile":"default"},"sections":{"communities":"unsupported","contracts":"contract_coverage_incomplete","hierarchy":"contract_coverage_incomplete","hotspots":"unsupported","processes":"unsupported","relations":"contract_coverage_incomplete","summary":"available"},"summary":{"languages":[{"name":"go","nodes":3}],"primary_language":"go","total_nodes":3,"total_nodes_unscoped":3}}`
	wantArchitectureRequired  = `{"error_code":"contract_coverage_incomplete","freshness":{"complete":false,"coverage":"contract coverage is incomplete in the requested scope","pending":["derived","search"],"stage":"contracts"},"message":"contract coverage is incomplete in the requested scope"}`
	wantArchitectureSymbol    = `{"contracts":{"by_role":{},"by_type":{},"by_workspace":{},"total":0},"cross_repo":[],"entry_points":[{"fan_out":1,"file_path":"repo/main.go","id":"repo/main.go::main","name":"main"}],"freshness":{"pending":["derived","search"],"stage":"contracts"},"hierarchy":{"edge_count":1,"edges":[{"from":"repo/main.go::main","to":"repo/main.go::helper","weight":1}],"leaf_count":2,"level":"symbol","node_count":2,"nodes":[{"id":"repo/main.go::helper","label":"helper","leaf_count":1},{"id":"repo/main.go::main","label":"main","leaf_count":1}],"self_loops":null},"index":{"profile":"default"},"sections":{"communities":"unsupported","contracts":"available","hierarchy":"available","hotspots":"unsupported","processes":"unsupported","relations":"available","summary":"available"},"summary":{"languages":[{"name":"go","nodes":3}],"primary_language":"go","total_edges":1,"total_nodes":3,"total_nodes_unscoped":3}}`
	wantArchitectureService   = `{"contracts":{"by_role":{},"by_type":{},"by_workspace":{},"total":0},"cross_repo":[],"entry_points":[{"fan_out":1,"file_path":"repo/main.go","id":"repo/main.go::main","name":"main"}],"freshness":{"pending":["derived","search"],"stage":"contracts"},"index":{"profile":"default"},"sections":{"communities":"unsupported","contracts":"available","hierarchy":"unsupported","hotspots":"unsupported","processes":"unsupported","relations":"available","summary":"available"},"summary":{"languages":[{"name":"go","nodes":3}],"primary_language":"go","total_edges":1,"total_nodes":3,"total_nodes_unscoped":3}}`
	wantArchitectureFileGraph = `{"freshness":{"complete":false,"pending":["relations","contracts","derived","search"],"stage":"file_graph"},"index":{"profile":"default"},"sections":{"communities":"unsupported","contracts":"pending","hierarchy":"pending","hotspots":"unsupported","processes":"unsupported","relations":"pending","summary":"available"},"summary":{"languages":[{"name":"go","nodes":3}],"primary_language":"go","total_nodes":3,"total_nodes_unscoped":3}}`
)

// Stage the three-node Addendum 9 graph with the real cold writer. The
// optional second file distinguishes package/system weights and path scope.
func stageRebuildArchitecture(t *testing.T, mixed, extra bool, omittedRepo string) *rebuildProfileFixture {
	t.Helper()
	return stageRebuildArchitectureWithSource(t, mixed, extra, omittedRepo, "")
}

func stageRebuildArchitectureWithSource(t *testing.T, mixed, extra bool, omittedRepo, nodeFreeSource string) *rebuildProfileFixture {
	t.Helper()
	ctx := t.Context()
	const file = "repo/main.go"
	profile := store_pebble.DefaultProfile
	if nodeFreeSource != "" {
		profile = store_pebble.FullProfile // ArgOf is deferred in the default profile.
	}
	f := &rebuildProfileFixture{path: filepath.Join(t.TempDir(), "head"), profile: profile}
	f.reopen(t)
	worker, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "build"), profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, worker.Close()) })
	var manifestFiles []store_pebble.ManifestFile
	addFile := func(repo, path, language string, nodes []*graph.Node, edges []*graph.Edge) {
		t.Helper()
		for _, n := range nodes {
			n.RepoPrefix, n.FilePath, n.Language = repo, path, language
		}
		require.NoError(t, worker.AddParsedFile(repo, store_pebble.ParseFacts{
			EffectiveLanguage: language,
			File:              graph.FileMetaRow{FilePath: path, NodeCount: len(nodes)},
			Nodes:             nodes,
			Edges:             edges,
		}))
		manifestFiles = append(manifestFiles, store_pebble.ManifestFile{Path: path, Kind: 'f', Language: language})
	}
	const main, helper = file + "::main", file + "::helper"
	addFile("repo", file, "go", []*graph.Node{
		{ID: file, Name: "main.go", Kind: graph.KindFile},
		{ID: main, Name: "main", Kind: graph.KindFunction, StartLine: 1},
		{ID: helper, Name: "helper", Kind: graph.KindFunction, StartLine: 3},
	}, []*graph.Edge{
		{From: main, To: helper, Kind: graph.EdgeCalls, FilePath: file, Line: 2, Origin: graph.OriginASTInferred},
		{From: file, To: main, Kind: graph.EdgeDefines, FilePath: file, Line: 1},
		{From: file, To: helper, Kind: graph.EdgeDefines, FilePath: file, Line: 3},
	})
	var deferred []string
	if mixed {
		const py = "repo/raw.py"
		addFile("repo", py, "python", []*graph.Node{
			{ID: py, Name: "raw.py", Kind: graph.KindFile},
			{ID: py + "::raw", Name: "raw", Kind: graph.KindFunction, StartLine: 1},
		}, nil)
		deferred = []string{"python"}
	}
	const other = "repo/pkg/extra.go"
	if extra {
		addFile("repo", other, "go", []*graph.Node{
			{ID: other + "::target", Name: "target", Kind: graph.KindFunction, StartLine: 1},
		}, nil)
		// A foreign node is present in the saved snapshot, not just the native graph.
		addFile("sibling", "sibling/main.go", "go", []*graph.Node{
			{ID: "sibling/main.go::other", Name: "other", Kind: graph.KindFunction, StartLine: 1},
		}, nil)
		for _, from := range []string{main, helper} {
			worker.AddEdge(&graph.Edge{From: from, To: other + "::target", Kind: graph.EdgeCalls, FilePath: file, Line: 4, Origin: graph.OriginASTInferred})
		}
	}
	const siblingFile = "sibling/raw.go"
	if omittedRepo == "sibling" {
		addFile("sibling", siblingFile, "go", []*graph.Node{
			{ID: siblingFile, Name: "raw.go", Kind: graph.KindFile},
		}, nil)
	}
	manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), manifestFiles, store_pebble.Witness{
		Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2}, Stage: store_pebble.StageManifest, Profile: profile,
	}, rebuildTestIncarnation)
	require.NoError(t, err)
	f.publish(t, manifest)
	files, err := worker.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, manifest.Incarnation)
	require.NoError(t, err)
	base, err := worker.RetainFileGraph(ctx, files)
	require.NoError(t, err)
	f.publish(t, files)
	require.NoError(t, worker.CheckRebuildIsolationCoverage(deferred))
	var extractorOf func(string) string
	if nodeFreeSource != "" {
		worker.AddEdge(&graph.Edge{From: nodeFreeSource, To: main, Kind: graph.EdgeArgOf,
			FilePath: file, Line: 2, Origin: graph.OriginASTInferred, Meta: map[string]any{"arg_position": int64(0)}})
		extractorOf = func(path string) string {
			if path == file {
				return "go"
			}
			return ""
		}
	}
	f.outlineRelations, err = worker.PrepareRelations(ctx, t.TempDir(), base, extractorOf)
	require.NoError(t, err)
	relations, err := worker.RetainRelations(ctx, base, f.outlineRelations)
	require.NoError(t, err)
	var batch store_pebble.RebuildContractBatch
	if extra {
		// An actual persisted record, not the native registry and not a node count.
		batch.Nodes = []*graph.Node{{
			ID: "env::SCOPED", Name: "SCOPED", Kind: graph.KindContract, Language: "contract",
			RepoPrefix: "repo", WorkspaceID: "saved-workspace", FilePath: other,
			Meta: map[string]any{"type": "env", "role": "consumer", "contract_meta": map[string]any{"var": "SCOPED"}},
		}}
	}
	if omittedRepo != "" {
		path := file
		if omittedRepo == "sibling" {
			path = siblingFile
		}
		batch.Omitted = []store_pebble.RebuildContractOmission{{
			RepoPrefix: omittedRepo, FilePath: path, Type: contracts.ContractHTTP,
			ID: "http::GET::/omitted", RecordKey: store_pebble.HeadDigest{1},
		}}
	}
	f.outlineContracts, err = worker.PrepareContracts(ctx, t.TempDir(), relations, func(yield func(store_pebble.RebuildContractBatch, error) bool) {
		yield(batch, nil)
	}, store_pebble.ContractCoverage{OmittedRecords: uint64(len(batch.Omitted))})
	require.NoError(t, err)
	return f
}

func TestRebuildMCPArchitectureWire(t *testing.T) {
	// Given checked empty Contracts and a divergent native graph, every
	// supported or unsupported tier describes the same leased graph only.
	f := stageRebuildArchitecture(t, false, false, "")
	f.publish(t, f.outlineRelations)
	f.publish(t, f.outlineContracts)
	f.counts(t, 3, 1)
	srv := rebuildFixtureServer(t, f, nil)
	srv.graph.AddNode(&graph.Node{ID: "native", Name: "Native", Kind: graph.KindFunction, Language: "rust"})
	bindRebuildCountFixture(srv, f, "")
	require.Equal(t, wantArchitectureFile, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "get_architecture", map[string]any{"resolution": "file"}), false))
	require.Equal(t, wantArchitectureSymbol, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "get_architecture", map[string]any{"resolution": " SYMBOL "}), false))
	require.Equal(t, wantArchitectureService, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "get_architecture", map[string]any{"resolution": "service"}), false))
	obj := rebuildWireJSON(t, srv, "get_architecture", map[string]any{"required_capabilities": []string{"graph.contracts"}}, false)
	require.NotContains(t, obj, "hierarchy")
	require.NotContains(t, obj["sections"], "hierarchy")
	require.Equal(t, "available", obj["sections"].(map[string]any)["contracts"])
	args := map[string]any{"kind": "architecture", "arguments": map[string]any{"resolution": "file", "required_capabilities": []string{"graph.contracts"}}}
	require.Equal(t, wantArchitectureFile, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "analyze", args), false))
	bad := rebuildWireJSON(t, srv, "get_architecture", map[string]any{"resolution": " ODD ", "format": "toon"}, true)
	require.Equal(t, "invalid_argument", bad["error_code"])
	require.Equal(t, "get_architecture: unknown resolution odd (expected: symbol, file, package, service, system)", bad["message"])

	srv.multiIndexer = newSharedWorkspaceServer(t, true).srv.multiIndexer
	bindRebuildCountFixture(srv, f, "shared-ws")
	require.Equal(t, wantArchitectureMulti, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "get_architecture", map[string]any{"resolution": "file"}), false))
	// With the pin removed, native still has no section map or pin rider.
	srv.pinRebuildSnapshot = nil
	obj = rebuildWireJSON(t, srv, "get_architecture", nil, false)
	require.NotContains(t, obj, "sections")
	require.Equal(t, float64(1), obj["summary"].(map[string]any)["total_nodes"])
}

func TestRebuildMCPArchitectureStages(t *testing.T) {
	args := map[string]any{"resolution": "file"}
	empty := &rebuildProfileFixture{path: filepath.Join(t.TempDir(), "head"), profile: store_pebble.DefaultProfile}
	empty.reopen(t)
	srv := rebuildFixtureServer(t, empty, nil)
	bindRebuildCountFixture(srv, empty, "")
	require.Equal(t, `{"error_code":"not_published","message":"no head has been published"}`, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "get_architecture", args), true))

	manifest := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageManifest, nil)
	bindRebuildCountFixture(srv, manifest, "")
	obj := rebuildWireJSON(t, srv, "get_architecture", args, true)
	require.Equal(t, "stage_pending", obj["error_code"])
	require.Equal(t, map[string]any{"need": "file_graph", "published": "manifest"}, obj["data"])

	f := stageRebuildArchitecture(t, false, false, "")
	bindRebuildCountFixture(srv, f, "")
	require.Equal(t, wantArchitectureFileGraph, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "get_architecture", args), false))
	f.publish(t, f.outlineRelations)
	obj = rebuildWireJSON(t, srv, "get_architecture", args, false)
	require.Equal(t, "pending", obj["sections"].(map[string]any)["relations"])
	require.NotContains(t, obj, "contracts")
	require.NotContains(t, obj, "hierarchy")
	require.NotContains(t, obj["summary"], "total_edges")
	required := map[string]any{"required_capabilities": []string{"graph.contracts"}, "format": "toon"}
	obj = rebuildWireJSON(t, srv, "get_architecture", required, true)
	require.Equal(t, "stage_pending", obj["error_code"])
	require.Equal(t, map[string]any{"need": "contracts", "published": "relations"}, obj["data"])
	f.publish(t, f.outlineContracts)
	require.Equal(t, wantArchitectureFile, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "get_architecture", args), false))

	legacy := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageSearch, nil)
	bindRebuildCountFixture(srv, legacy, "")
	obj = rebuildWireJSON(t, srv, "get_architecture", args, false)
	require.Equal(t, "pending", obj["sections"].(map[string]any)["contracts"])
	require.NotContains(t, obj, "contracts")
}

func TestRebuildMCPArchitectureCoverage(t *testing.T) {
	for _, tc := range []struct {
		name, omission, workspace, want string
		mixed                           bool
	}{
		{"mixed", "", "shared-ws", wantArchitectureMixed, true},
		{"leased_omission", "repo", "", wantArchitectureOmission, false},
		{"outside_omission", "sibling", "", wantArchitectureFile, false},
		{"mixed_and_omission", "repo", "shared-ws", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stageRebuildArchitecture(t, tc.mixed, false, tc.omission)
			f.publish(t, f.outlineRelations)
			srv := rebuildFixtureServer(t, f, nil)
			if tc.workspace != "" {
				srv.multiIndexer = newSharedWorkspaceServer(t, true).srv.multiIndexer
			}
			bindRebuildCountFixture(srv, f, tc.workspace)
			args := map[string]any{"resolution": "file"}
			if tc.name == "mixed" {
				obj := rebuildWireJSON(t, srv, "get_architecture", args, false)
				sections := obj["sections"].(map[string]any)
				require.Equal(t, "links_not_available", sections["relations"])
				require.Equal(t, "pending", sections["contracts"])
				require.NotContains(t, obj, "contracts")
			}
			f.publish(t, f.outlineContracts)
			if tc.want != "" {
				require.Equal(t, tc.want, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "get_architecture", args), false))
			} else {
				obj := rebuildWireJSON(t, srv, "get_architecture", args, false)
				sections := obj["sections"].(map[string]any)
				require.Equal(t, "links_not_available", sections["relations"])
				require.Equal(t, "links_not_available", sections["hierarchy"])
				require.Equal(t, "contract_coverage_incomplete", sections["contracts"])
				require.Equal(t, "links not available for python; contract coverage is incomplete in the requested scope; cross-repository links not included (deferred to b4)", obj["freshness"].(map[string]any)["coverage"])
				obj = rebuildWireJSON(t, srv, "get_architecture", map[string]any{"resolution": "service"}, false)
				require.Equal(t, "unsupported", obj["sections"].(map[string]any)["hierarchy"])
				require.NotContains(t, obj, "hierarchy")
			}
			if tc.omission == "repo" {
				required := map[string]any{"resolution": "file", "required_capabilities": []string{"graph.contracts"}, "format": "toon"}
				require.Equal(t, wantArchitectureRequired, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "get_architecture", required), true))
			}
		})
	}
}

func TestRebuildMCPArchitecturePathAndOwner(t *testing.T) {
	f := stageRebuildArchitecture(t, false, true, "")
	f.publish(t, f.outlineRelations)
	f.publish(t, f.outlineContracts)
	f.counts(t, 6, 3)
	srv := rebuildFixtureServer(t, f, nil)
	bindRebuildCountFixture(srv, f, "")
	obj := rebuildWireJSON(t, srv, "get_architecture", map[string]any{"resolution": "package"}, false)
	wantRegistry := `{"by_role":{"consumer":1},"by_type":{"env":1},"by_workspace":{"saved-workspace":1},"total":1}`
	require.Equal(t, float64(5), obj["summary"].(map[string]any)["total_nodes_unscoped"])
	require.Equal(t, []any{map[string]any{"from": "package:repo", "to": "package:repo/pkg", "weight": float64(2)}}, obj["hierarchy"].(map[string]any)["edges"])
	require.Equal(t, map[string]any{"package:repo": float64(1)}, obj["hierarchy"].(map[string]any)["self_loops"])
	obj = rebuildWireJSON(t, srv, "get_architecture", map[string]any{"resolution": "system"}, false)
	require.Equal(t, []any{map[string]any{"id": "system:repo", "label": "repo", "leaf_count": float64(3)}}, obj["hierarchy"].(map[string]any)["nodes"])
	require.Equal(t, map[string]any{"system:repo": float64(3)}, obj["hierarchy"].(map[string]any)["self_loops"])

	obj = rebuildWireJSON(t, srv, "get_architecture", map[string]any{"path_prefix": "repo/main.go", "resolution": "file"}, false)
	summary := obj["summary"].(map[string]any)
	require.Equal(t, float64(3), summary["total_nodes"])
	require.Equal(t, float64(5), summary["total_nodes_unscoped"])
	require.Equal(t, float64(1), summary["total_edges"])
	require.Equal(t, []any{map[string]any{"id": "file:repo/main.go", "label": "main.go", "leaf_count": float64(2)}}, obj["hierarchy"].(map[string]any)["nodes"])
	require.Equal(t, map[string]any{"file:repo/main.go": float64(1)}, obj["hierarchy"].(map[string]any)["self_loops"])
	require.Equal(t, []any{map[string]any{"id": "repo/main.go::main", "name": "main", "file_path": "repo/main.go", "fan_out": float64(2)}}, obj["entry_points"])
	registry, err := json.Marshal(obj["contracts"])
	require.NoError(t, err)
	require.JSONEq(t, wantRegistry, string(registry))

	t.Setenv(toolArgGuardEnv, "warn")
	admits := outlineBoundContext(srv, "architecture-owner", "", map[string]bool{"repo": true})
	args := map[string]any{"resolution": "symbol", "format": "json"}
	admitted := rebuildWireText(t, callToolFrame(t, srv, admits, "get_architecture", args), false)
	var selected map[string]any
	require.NoError(t, json.Unmarshal([]byte(admitted), &selected))
	require.Equal(t, float64(5), selected["summary"].(map[string]any)["total_nodes_unscoped"])
	require.Equal(t, float64(1), selected["contracts"].(map[string]any)["total"])

	args["repo"], args["project"], args["workspace"] = "sibling", "elsewhere", "elsewhere"
	frame := callToolFrame(t, srv, admits, "get_architecture", args)
	var narrowed struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal([]byte(frame), &narrowed))
	require.Len(t, narrowed.Result.Content, 2, frame) // RED and restore-request-narrowing mutant
	require.False(t, narrowed.Result.IsError, frame)
	require.Equal(t, admitted, narrowed.Result.Content[0].Text)
	require.Contains(t, narrowed.Result.Content[1].Text, "_ignored_options: project, repo, workspace — not options of get_architecture")

	disjoint := outlineBoundContext(srv, "architecture-disjoint", "", map[string]bool{"sibling": true})
	obj = rebuildWireJSONContext(t, disjoint, srv, "get_architecture", map[string]any{"resolution": "symbol"}, false)
	require.Equal(t, float64(0), obj["summary"].(map[string]any)["total_nodes_unscoped"]) // mutant: no session admission
	require.Equal(t, float64(0), obj["hierarchy"].(map[string]any)["leaf_count"])
	require.Equal(t, float64(0), obj["contracts"].(map[string]any)["total"])
}

func TestRebuildMCPArchitectureNodeFreeSource(t *testing.T) {
	source := graph.UnresolvedNameCandidateIDsForName("Field", "")[0]
	f := stageRebuildArchitectureWithSource(t, false, false, "", source)
	f.publish(t, f.outlineRelations)
	f.publish(t, f.outlineContracts)
	f.counts(t, 3, 4) // Calls, two retained Defines, and the node-free ArgOf.
	srv := rebuildFixtureServer(t, f, nil)
	bindRebuildCountFixture(srv, f, "")

	obj := rebuildWireJSON(t, srv, "get_architecture", nil, false)
	require.Equal(t, float64(4), obj["summary"].(map[string]any)["total_edges"]) // mutant: drop node-free in-edges
	ctx := outlineBoundContext(srv, "architecture-node-free-bound", "", map[string]bool{"repo": true})
	obj = rebuildWireJSONContext(t, ctx, srv, "get_architecture", nil, false)
	summary := obj["summary"].(map[string]any)
	require.Equal(t, float64(3), summary["total_nodes_unscoped"])
	require.Equal(t, float64(3), summary["total_edges"]) // mutant: bound whole lease
}

func TestRebuildMCPArchitectureMatches(t *testing.T) {
	// This fixture publishes a real Contracts-stage match from seed to tail.
	// Relations alone cannot supply the same rollup or edge total.
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 8, store_pebble.StageFileGraph, nil)
	f.publish(t, f.outlineRelations)
	f.publish(t, f.outlineContracts)
	srv := rebuildFixtureServer(t, f, nil)
	bindRebuildCountFixture(srv, f, "")
	obj := rebuildWireJSON(t, srv, "get_architecture", map[string]any{"resolution": "symbol"}, false)
	require.Equal(t, float64(5), obj["summary"].(map[string]any)["total_edges"])
	require.Contains(t, obj["hierarchy"].(map[string]any)["edges"], map[string]any{"from": "seed", "to": "tail", "weight": float64(1)})
}
