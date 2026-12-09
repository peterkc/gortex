package resolver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildJSTSDirectoryFieldWithhold(t *testing.T) {
	for _, kind := range []graph.EdgeKind{graph.EdgeReads, graph.EdgeWrites} {
		t.Run(string(kind), func(t *testing.T) {
			const caller, library = "src/use.ts", "src/lib.ts"
			const pending = "unresolved::*.size"
			candidate := rebuildWithholdNode(library+"::Foreign.size", "size", library, "typescript", graph.KindField)
			candidate.Meta = map[string]any{"receiver": "Foreign"}
			method := rebuildWithholdNode(library+"::Foreign.sizeMethod", "size", library, "typescript", graph.KindMethod)
			method.Meta = candidate.Meta
			wrong := &graph.Edge{From: caller, To: pending, Kind: kind, FilePath: caller, Line: 2, Meta: map[string]any{"receiver_type": "Missing"}}
			owned := &graph.Edge{From: caller, To: pending, Kind: kind, FilePath: caller, Line: 3, Meta: map[string]any{"receiver_type": "Foreign"}}
			facts := []store_pebble.ParseFacts{
				rebuildWithholdFile(caller, "typescript", nil, wrong, owned),
				rebuildWithholdFile(library, "typescript", []*graph.Node{candidate, method}),
			}
			checkRebuildWithhold(t, facts, []rebuildWithholdSite{{caller, 2, pending, kind}, {caller, 3, candidate.ID, kind}}, kind == graph.EdgeWrites)
		})
	}
}

func TestRebuildJSTSOffFileCallableWithhold(t *testing.T) {
	for _, tc := range []struct {
		name, lang, caller, candidateFile, id, want string
		decl                                        graph.NodeKind
		kind                                        graph.EdgeKind
	}{
		{"sibling", "typescript", "src/use.ts", "src/lib.ts", "src/lib.ts::Other.work", "unresolved::work", graph.KindMethod, graph.EdgeCalls},
		{"sibling_arg", "javascript", "src/use.js", "src/lib.js", "src/lib.js::Other.work", "unresolved::work", graph.KindMethod, graph.EdgeArgOf},
		{"remote_singleton", "typescript", "src/use.ts", "remote/lib.ts", "remote/lib.ts::work@3", "unresolved::work", graph.KindFunction, graph.EdgeCalls},
		{"go_sibling", "go", "src/use.go", "src/lib.go", "src/lib.go::work", "src/lib.go::work", graph.KindFunction, graph.EdgeCalls},
		{"go_remote", "go", "src/use.go", "remote/lib.go", "remote/lib.go::work", "remote/lib.go::work", graph.KindFunction, graph.EdgeCalls},
		{"host_template", "vue", "src/use.vue", "src/lib.ts", "src/lib.ts::Other.work", "src/lib.ts::Other.work", graph.KindMethod, graph.EdgeCalls},
	} {
		t.Run(tc.name, func(t *testing.T) {
			language := tc.lang
			if tc.name == "host_template" {
				require.True(t, isJSTSPath(tc.caller), "import classification admits Vue hosts")
				// The host path does not tell us whether this occurrence is script or template.
				language = "typescript"
			}
			n := rebuildWithholdNode(tc.id, "work", tc.candidateFile, language, tc.decl)
			nodes := []*graph.Node{n}
			if tc.name == "sibling" {
				nodes = append(nodes, rebuildWithholdNode("src/lib.ts::Second.work", "work", tc.candidateFile, tc.lang, tc.decl))
			}
			e := &graph.Edge{From: tc.caller, To: "unresolved::work", Kind: tc.kind, FilePath: tc.caller, Line: 2}
			facts := []store_pebble.ParseFacts{
				rebuildWithholdFile(tc.caller, tc.lang, nil, e),
				rebuildWithholdFile(tc.candidateFile, language, nodes),
			}
			checkRebuildWithhold(t, facts, []rebuildWithholdSite{{tc.caller, 2, tc.want, tc.kind}}, false)
		})
	}
}

func TestRebuildJSTSOffFileCallableNeedsBinding(t *testing.T) {
	const caller = "src/use.ts"
	for _, tc := range []struct{ name, source, want string }{
		{"script", "work();", "unresolved::work"},
		{"unbound_module", "export {};\nwork();", "unresolved::work"},
		{"named_import", "import { work } from './lib';\nwork();", "src/lib.ts::work"},
		{"aliased_barrel", "import { publicWork as work } from './barrel';\nwork();", "src/lib.ts::work"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts := []store_pebble.ParseFacts{
				rebuildWithholdTSFacts(t, caller, tc.source),
				rebuildWithholdTSFacts(t, "src/lib.ts", `export function work() {}`),
			}
			if tc.name == "aliased_barrel" {
				facts = append(facts, rebuildWithholdTSFacts(t, "src/barrel.ts", `export { work as publicWork } from './lib';`))
			}
			checkRebuildWithhold(t, facts, []rebuildWithholdSite{{caller, strings.Count(tc.source, "\n") + 1, tc.want, graph.EdgeCalls}}, false)
		})
	}
}

// Known limit: extensionless "a/b/index" can bind to the directory even when a sibling index.ts provides the name; distinguishing them requires module evidence.
func TestRebuildJSTSExternNeedsFullPath(t *testing.T) {
	const caller, module = "src/use.ts", "example.test/sdk/pkg"
	const looseFile, fullFile = "a/wrong/pkg/api.ts", "z/example.test/sdk/pkg/api.ts"
	for _, tc := range []struct {
		name, module, targetFile string
		files                    []string
	}{
		{"loose_only", module, "", []string{looseFile}},
		{"loose_only_stdlib_like", "sdk/pkg", "", []string{looseFile}},
		{"later_full_path", module, fullFile, []string{looseFile, fullFile}},
		{"full_path", module, fullFile, []string{fullFile}},
		{"true_miss", module, "", nil},
		{"file_specifier_not_directory", "a/b/index.js", "", []string{"root/a/b/index.js/api.ts"}},
		{"tied_suffix", "a/b", "", []string{"first/a/b/api.ts", "second/a/b/api.ts"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := tc.module + "::Send"
			e := rebuildExternTestEdge(caller, caller, spec, 2)
			want := e.To
			if tc.targetFile != "" {
				want = tc.targetFile + "::Send"
			}
			facts := []store_pebble.ParseFacts{rebuildWithholdFile(caller, "typescript", nil, e)}
			for _, file := range tc.files {
				facts = append(facts, rebuildWithholdFile(file, "typescript", []*graph.Node{
					rebuildWithholdNode(file+"::Send", "Send", file, "typescript", graph.KindFunction),
				}))
			}
			// Own the terminal so an incorrect miss can be observed at both cuts.
			facts[0].Nodes = append(facts[0].Nodes, rebuildWithholdNode("dep::"+spec, "sdk.Send", caller, "typescript", graph.KindFunction))
			facts[0].File.NodeCount++
			checkRebuildWithhold(t, facts, []rebuildWithholdSite{{caller, 2, want, graph.EdgeCalls}}, tc.targetFile == "")
		})
	}
}

func TestRebuildJSTSExternEscapedSpecifierStaysPending(t *testing.T) {
	const caller, module = "src/use.ts", `a/b/\x69ndex`
	const decoded, decoy, foreignFile = "a/b/index.ts", "r/" + module + "/index.ts", module + "/more.ts"
	const pending = "unresolved::extern::" + module + "::Send"
	source := rebuildWithholdTSFacts(t, caller, `import * as api from "a/b/\x69ndex";
api.Send();`)
	for _, n := range source.Nodes {
		n.RepoPrefix, n.WorkspaceID = "repo", "workspace"
	}
	for _, e := range source.Edges {
		if e.Kind == graph.EdgeCalls {
			require.Equal(t, pending, e.To)
			require.Equal(t, []string{"ordinary", "", "", ""}, e.Meta[graph.RebuildJSTSCallMeta])
		}
	}
	foreign := rebuildExternTestNode("a-other:"+foreignFile+"::Send", "Send", foreignFile, "a-other", "other-workspace", "typescript", graph.KindFunction)
	facts := []store_pebble.ParseFacts{
		source,
		rebuildWithholdFile(decoded, "typescript", []*graph.Node{rebuildWithholdNode(decoded+"::Send", "Send", decoded, "typescript", graph.KindFunction)}),
		rebuildWithholdFile(decoy, "typescript", []*graph.Node{rebuildWithholdNode("repo:"+decoy+"::Send", "Send", decoy, "typescript", graph.KindFunction)}),
		rebuildEventFacts(foreignFile, "typescript", []*graph.Node{
			rebuildExternTestNode(foreignFile, foreignFile, foreignFile, "a-other", "other-workspace", "typescript", graph.KindFile), foreign,
		}),
	}
	checkRebuildWithhold(t, facts, []rebuildWithholdSite{{caller, 2, pending, graph.EdgeCalls}}, true)
}

func TestRebuildJSTSExternCountsOnlyEligibleEndpoints(t *testing.T) {
	const caller, spec = "src/use.ts", "a/b::Send"
	const localFile, foreignFile = "r/a/b/api.ts", "a/b/more.ts"
	local := rebuildWithholdNode("repo:"+localFile+"::Send", "Send", localFile, "typescript", graph.KindFunction)
	for _, tc := range []struct {
		name, repo, workspace string
		wantPending           bool
	}{
		{"foreign_workspace_after_local", "z-other", "other-workspace", false},
		{"foreign_workspace_before_local", "a-other", "other-workspace", false},
		{"shared_workspace_tie", "z-other", "workspace", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			foreign := rebuildExternTestNode(tc.repo+":"+foreignFile+"::Send", "Send", foreignFile, tc.repo, tc.workspace, "typescript", graph.KindFunction)
			e := rebuildExternTestEdge(caller, caller, spec, 2)
			want := local.ID
			if tc.wantPending {
				want = e.To
			}
			facts := []store_pebble.ParseFacts{
				rebuildWithholdFile(caller, "typescript", nil, e),
				rebuildWithholdFile(localFile, "typescript", []*graph.Node{local}),
				rebuildEventFacts(foreignFile, "typescript", []*graph.Node{
					rebuildExternTestNode(foreignFile, foreignFile, foreignFile, tc.repo, tc.workspace, "typescript", graph.KindFile), foreign,
				}),
			}
			checkRebuildWithhold(t, facts, []rebuildWithholdSite{{caller, 2, want, graph.EdgeCalls}}, tc.wantPending)
		})
	}
}

func TestRebuildJSTSExternStillRefusesCrossWorkspace(t *testing.T) {
	const caller, spec = "src/use.ts", "other/pkg::Send"
	ctx, b, opts := frontierFixture(t, 0)
	src := rebuildWithholdNode(caller, caller, caller, "typescript", graph.KindFile)
	foreign := rebuildExternTestNode("other/pkg/api.ts::Send", "Send", "other/pkg/api.ts", "other", "other-workspace", "typescript", graph.KindFunction)
	e := rebuildExternTestEdge(caller, caller, spec, 2)
	b.AddBatch([]*graph.Node{src, foreign}, []*graph.Edge{e})
	want := rebuildFnPointerSaved(t, b)
	require.NoError(t, runRebuildLinkFrontier(ctx, b, opts, nil, func(f *rebuildLinkFrontier, page []*graph.Edge) error {
		require.Len(t, page, 1)
		direct := cloneFrameworkEdge(page[0])
		err := resolveRebuildExtern(ctx, f, direct, spec)
		require.ErrorIs(t, err, errRebuildMainRule)
		require.ErrorContains(t, err, "cross-workspace dependency eligibility")
		require.Equal(t, page[0], direct)
		moves, err := reduceRebuildMainPage(ctx, f, page)
		require.ErrorIs(t, err, errRebuildMainRule)
		require.ErrorContains(t, err, "cross-workspace dependency eligibility")
		require.Empty(t, moves)
		return nil
	}))
	require.Equal(t, want, rebuildFnPointerSaved(t, b))
}

func rebuildWithholdNode(id, name, file, language string, kind graph.NodeKind) *graph.Node {
	return rebuildExternTestNode(id, name, file, "repo", "workspace", language, kind)
}

func rebuildWithholdFile(file, language string, nodes []*graph.Node, edges ...*graph.Edge) store_pebble.ParseFacts {
	return rebuildEventFacts(file, language, append([]*graph.Node{rebuildWithholdNode(file, file, file, language, graph.KindFile)}, nodes...), edges...)
}
