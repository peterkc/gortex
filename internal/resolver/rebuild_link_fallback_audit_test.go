package resolver

import (
	"encoding/binary"
	"encoding/hex"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

type rebuildFallbackCase struct {
	edge        *graph.Edge
	to, branch  string
	promoteRead bool
}

func checkRebuildFallbackAudit(t *testing.T, tier rebuildfallbackaudit.Tier, nodes []*graph.Node, evidence []*graph.Edge, cases []rebuildFallbackCase) {
	t.Helper()
	run := func() ([]graph.EdgeReindex, []*graph.Edge, store_pebble.Witness) {
		ctx, build, opts := frontierFixture(t, 0)
		var input []*graph.Edge
		for _, edge := range evidence {
			input = append(input, cloneFrameworkEdge(edge))
		}
		for _, tc := range cases {
			input = append(input, cloneFrameworkEdge(tc.edge))
		}
		// Supply real parse facts for the fixture declarations before the seal.
		var files []store_pebble.ManifestFile
		byFile := map[string][]*graph.Node{}
		for _, node := range nodes {
			byFile[node.FilePath] = append(byFile[node.FilePath], node)
		}
		for file, declarations := range byFile {
			node := declarations[0]
			require.NoError(t, build.AddParsedFile(node.RepoPrefix, store_pebble.ParseFacts{EffectiveLanguage: node.Language, File: graph.FileMetaRow{FilePath: file, NodeCount: len(declarations)}, Nodes: declarations}))
			files = append(files, store_pebble.ManifestFile{Path: file, Language: node.Language, Kind: 'f'})
		}
		build.AddBatch(nil, input)
		const incarnation = "0198abcd-0123-7abc-8def-0123456789ab"
		head, err := store_pebble.OpenHead(filepath.Join(t.TempDir(), "head"), incarnation, store_pebble.FullProfile)
		require.NoError(t, err)
		defer func() { require.NoError(t, head.Close()) }()
		manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), files, store_pebble.Witness{Stage: store_pebble.StageManifest, Profile: store_pebble.FullProfile, Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2}}, incarnation)
		require.NoError(t, err)
		_, err = head.PublishStage(ctx, manifest)
		require.NoError(t, err)
		fileGraph, err := build.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, incarnation)
		require.NoError(t, err)
		base, err := build.RetainFileGraph(ctx, fileGraph)
		require.NoError(t, err)
		_, err = head.PublishStage(ctx, fileGraph)
		require.NoError(t, err)
		selectSites := func(page []*graph.Edge) ([]*graph.Edge, error) {
			var sites []*graph.Edge
			for _, e := range page {
				if e.Kind != graph.EdgeImports {
					sites = append(sites, e)
				}
			}
			return sites, nil
		}
		var moves []graph.EdgeReindex
		require.NoError(t, runRebuildLinkFrontier(ctx, build, opts, selectSites, func(f *rebuildLinkFrontier, page []*graph.Edge) error {
			defer rebuildfallbackaudit.BeginEdges()()
			if err := prepareRebuildProvides(ctx, f, page); err != nil {
				return err
			}
			patch, err := reduceRebuildMainPage(ctx, f, page)
			if err != nil {
				return err
			}
			moves = append(moves, patch...)
			return build.ApplyLinkReindexes(ctx, patch)
		}))
		checkFrontierScratch(t, opts.ScratchParent)
		rows := rebuildFnPointerSaved(t, build)
		// The V4 imports are chooser-only evidence. They are intentionally
		// unresolved or unproved external endpoints, not publication candidates.
		require.Equal(t, len(evidence), build.RemoveEdgesExact(evidence))
		relations, err := build.PrepareRelations(ctx, t.TempDir(), base, nil)
		require.NoError(t, err)
		_, err = head.PublishStage(ctx, relations)
		require.NoError(t, err)
		snap := head.OpenSnapshot()
		defer func() { require.NoError(t, snap.Close()) }()
		var chosen []*graph.Edge
		for _, edge := range rows {
			if edge.Kind != graph.EdgeImports {
				chosen = append(chosen, edge)
			}
		}
		require.Len(t, chosen, len(cases))
		require.ElementsMatch(t, chosen, snap.AllEdges())
		require.NoError(t, snap.ReadError())
		return moves, rows, relations.Witness
	}

	require.False(t, rebuildfallbackaudit.Enabled())
	offMoves, offRows, offWitness := run()
	var got []rebuildfallbackaudit.Decision
	observer := rebuildfallbackaudit.StartExact(func(d rebuildfallbackaudit.Decision) { got = append(got, d) })
	defer observer.Stop()
	onMoves, onRows, onWitness := run()
	require.Equal(t, offWitness, onWitness, "owner-published family witness")
	for _, tier := range []rebuildfallbackaudit.Tier{rebuildfallbackaudit.V1, rebuildfallbackaudit.V2, rebuildfallbackaudit.V3, rebuildfallbackaudit.V4, rebuildfallbackaudit.V5, rebuildfallbackaudit.V6, rebuildfallbackaudit.V7, rebuildfallbackaudit.V8, rebuildfallbackaudit.V10} {
		rebuildfallbackaudit.Complete(tier)
	}
	rebuildfallbackaudit.Finish()
	marks, ok := observer.ExactRows()
	require.True(t, ok)
	report := observer.Stop()
	require.Equal(t, offMoves, onMoves, "complete chooser output")
	require.Equal(t, offRows, onRows, "complete saved rows")
	require.Len(t, onRows, len(evidence)+len(cases))

	var want []rebuildfallbackaudit.Decision
	for _, tc := range cases {
		e := tc.edge
		kind := e.Kind
		if tc.promoteRead {
			kind = graph.EdgeReferences
		}
		row := rebuildFnPointerSavedAt(t, onRows, kind, e.From, e.Line)
		require.Equal(t, tc.to, row.To, "site %s:%d", e.FilePath, e.Line)
		if tc.branch != "" {
			before := rebuildfallbackaudit.EdgeSite{From: e.From, Kind: string(e.Kind), To: e.To, FilePath: e.FilePath, Line: e.Line}
			after := before
			after.To, after.Kind = tc.to, string(kind)
			want = append(want, rebuildfallbackaudit.Decision{Tier: tier, Branch: tc.branch, Before: before, After: after})
		}
	}
	require.ElementsMatch(t, want, got)
	require.Len(t, marks, len(want))
	// All fixture sites have distinct (From, Line) values. The selected
	// physical key is E/1 + escaped source + signed line + the 16-byte identity.
	// This proves each particular positive site reached real seal selection.
	for _, decision := range want {
		prefix := append([]byte{'E', 1}, []byte(decision.After.From)...)
		prefix = append(prefix, 0, 0)
		prefix = binary.BigEndian.AppendUint64(prefix, uint64(int64(decision.After.Line))^(1<<63))
		var matches int
		for _, mark := range marks {
			key, err := hex.DecodeString(mark.Key)
			require.NoError(t, err)
			if len(key) == len(prefix)+16 && string(key[:len(prefix)]) == string(prefix) {
				matches++
				require.Equal(t, []rebuildfallbackaudit.Tier{tier}, mark.Links)
			}
		}
		require.Equal(t, 1, matches, "selected site %s:%d", decision.After.FilePath, decision.After.Line)
	}
	require.Equal(t, uint64(len(want)), report.Counts[tier])
	for other, count := range report.Counts {
		if other != tier {
			require.Zero(t, count, "unexpected count for %s", other)
		}
	}
}

func TestRebuildFallbackAuditV1(t *testing.T) {
	const file = "src/dispatch.go"
	n := typeTestNode
	nodes := []*graph.Node{n("caller", "Caller", graph.KindFunction, "go", file), n("iface", "Reader", graph.KindInterface, "go", file)}
	for _, tc := range []struct {
		id, name, file, receiver string
		kind                     graph.NodeKind
	}{
		{"field", "Field", "src/config.go", "Config", graph.KindField},
		{"a-method", "Read", "src/one.go", "Alpha", graph.KindMethod},
		{"b-method", "Read", "src/two.go", "Beta", graph.KindMethod},
		{"a-remote", "Load", "remote/one.go", "Alpha", graph.KindMethod},
		{"b-remote", "Load", "remote/two.go", "Beta", graph.KindMethod},
	} {
		node := n(tc.id, tc.name, tc.kind, "go", tc.file)
		node.Meta = map[string]any{"receiver": tc.receiver}
		nodes = append(nodes, node)
	}
	edge := func(name, recv string, kind graph.EdgeKind, line int) *graph.Edge {
		e := typeTestEdge("caller", file, "*."+name, kind, "")
		e.Line, e.Meta["receiver_type"] = line, recv
		return e
	}
	checkRebuildFallbackAudit(t, rebuildfallbackaudit.V1, nodes, nil, []rebuildFallbackCase{
		{edge("Field", "Other", graph.EdgeReads, 10), "field", "same_dir_field", false},
		{edge("Field", "Config", graph.EdgeReads, 11), "field", "", false}, // exact receiver
		{edge("Read", "Reader", graph.EdgeReads, 12), "a-method", "interface_same_dir_method", true},
		{edge("Load", "Reader", graph.EdgeCalls, 13), "a-remote", "interface_first_method", false},
		{edge("Read", "Alpha", graph.EdgeCalls, 14), "a-method", "", false},      // exact method
		{edge("Read", "", graph.EdgeCalls, 15), "unresolved::*.Read", "", false}, // untyped ambiguity
	})
}

func TestRebuildFallbackAuditV2(t *testing.T) {
	const goFile, cFile, csFile, webFile = "src/caller.go", "src/caller.c", "src/Caller.cs", "src/view.ts"
	n := typeTestNode
	static := n("scope", "Scoped", graph.KindFunction, "c", cFile)
	static.Meta = map[string]any{MetaScopeStatic: true}
	wrongArity := n("a-overload", "Overload", graph.KindMethod, "csharp", csFile)
	wrongArity.Meta = map[string]any{"param_count": 1}
	otherArity := n("b-overload", "Overload", graph.KindMethod, "csharp", csFile)
	otherArity.Meta = map[string]any{"param_count": 2}
	value := n(webFile+"::Value", "Value", graph.KindVariable, "typescript", webFile)
	nodes := []*graph.Node{
		n("go", "Caller", graph.KindFunction, "go", goFile), n("c", "Caller", graph.KindFunction, "c", cFile),
		n("cs", "Caller", graph.KindFunction, "csharp", csFile), n("web", "Caller", graph.KindFunction, "typescript", webFile),
		n("file", "File", graph.KindFunction, "go", goFile),
		n("dir", "Dir", graph.KindMethod, "go", "src/neighbor.go"),
		n("first", "First", graph.KindFunction, "go", "remote/helper.go"),
		static, wrongArity, otherArity, value,
	}
	edge := func(from, file, name string, kind graph.EdgeKind, line int) *graph.Edge {
		e := typeTestEdge(from, file, name, kind, "")
		e.Line = line
		return e
	}
	cs := edge("cs", csFile, "Overload", graph.EdgeCalls, 13)
	cs.Meta["arg_count"] = 9
	checkRebuildFallbackAudit(t, rebuildfallbackaudit.V2, nodes, nil, []rebuildFallbackCase{
		{edge("go", goFile, "File", graph.EdgeReads, 10), "file", "same_file_callable", true},
		{edge("go", goFile, "Dir", graph.EdgeCalls, 11), "dir", "same_dir_callable", false},
		{edge("go", goFile, "First", graph.EdgeCalls, 12), "first", "first_callable", false},
		{cs, wrongArity.ID, "same_file_callable", false},
		{edge("c", cFile, "Scoped", graph.EdgeCalls, 14), static.ID, "", false},
		{edge("web", webFile, "Value", graph.EdgeReads, 15), value.ID, "", false},
	})
}

func TestRebuildFallbackAuditV3(t *testing.T) {
	const php, cs = "src/use.php", "src/use.cs"
	nodes := []*graph.Node{
		typeTestNode("php", "Caller", graph.KindFunction, "php", php),
		typeTestNode("cs", "Caller", graph.KindFunction, "csharp", cs),
		testNamespacedType("user", "User", "php", "Model"),
		testNamespacedType("button", "Button", "csharp", "UI.Widgets"),
		testNamespacedType("button-alt", "Button", "csharp", "UI.Widgets"),
	}
	edge := func(from, file, name, fqn string, line int) *graph.Edge {
		e := typeTestEdge(from, file, name, graph.EdgeReferences, fqn)
		e.Line = line
		return e
	}
	checkRebuildFallbackAudit(t, rebuildfallbackaudit.V3, nodes, nil, []rebuildFallbackCase{
		{edge("php", php, "User", `Other\User`, 10), "user", "php_namespace_miss", false},
		{edge("php", php, "User", `Model\User`, 11), "user", "", false},
		{edge("php", php, "User", "User", 12), "user", "", false},
		{edge("cs", cs, "Button", "Absent.Button", 13), "button", "csharp_qualifier_miss", false},
		{edge("cs", cs, "Button", "Widgets.Button", 14), "button", "", false},
	})
}

func TestRebuildFallbackAuditV4(t *testing.T) {
	const jsx, vue = "ui/Render.tsx", "ui/View.vue"
	n := typeTestNode
	nodes := []*graph.Node{
		n(jsx+"::Source", "Source", graph.KindFunction, "typescript", jsx),
		n(vue+"::Source", "Source", graph.KindType, "vue", vue),
		n("other/Widget.tsx::Widget", "Widget", graph.KindFunction, "typescript", "other/Widget.tsx"),
		n("other/Panel.ts::Panel", "Panel", graph.KindType, "typescript", "other/Panel.ts"),
		n("other/Handled.ts::Handled", "Handled", graph.KindType, "typescript", "other/Handled.ts"),
		n("ui/Direct.tsx::Direct", "Direct", graph.KindFunction, "typescript", "ui/Direct.tsx"),
	}
	imports := []*graph.Edge{
		{From: jsx, FilePath: jsx, To: "unresolved::import::./missing::Widget", Kind: graph.EdgeImports, Line: 1},
		{From: jsx, FilePath: jsx, To: "unresolved::import::./Direct::Direct", Kind: graph.EdgeImports, Line: 2},
		rebuildVueTestImport(vue, "external::./missing/Panel", "Panel", 3),
		rebuildVueTestImport(vue, "external::./missing/Handled.vue", "Handled", 4),
	}
	// The frontier supplies these owned import rows as read-only evidence.
	checkRebuildFallbackAudit(t, rebuildfallbackaudit.V4, nodes, imports, []rebuildFallbackCase{
		{rebuildVueTestRender(jsx, "Widget", 10), "other/Widget.tsx::Widget", "rendered_child_bare_name", false},
		{rebuildVueTestRender(jsx, "Direct", 11), "ui/Direct.tsx::Direct", "", false},
		{rebuildVueTestRef(vue, "Panel", "Panel", 12), "other/Panel.ts::Panel", "vue_bare_name", false},
		{rebuildVueTestRef(vue, "Handled", "Handled", 13), "unresolved::Handled", "", false},
		{rebuildVueTestRender(jsx, "Absent", 14), "unresolved::Absent", "", false},
	})
}

func TestRebuildFallbackAuditV5(t *testing.T) {
	const c, py = "repo/src/app.c", "repo/src/app.py"
	n := rebuildExternTestNode
	nodes := []*graph.Node{
		n("c", "Caller", c, "repo", "app", "c", graph.KindFunction),
		n("py", "Caller", py, "repo", "app", "python", graph.KindFunction),
		n("loose", "Loose", "repo/other/pkg/x.c", "repo", "app", "c", graph.KindFunction),
		n("full", "Full", "repo/sdk/pkg/x.c", "repo", "app", "c", graph.KindFunction),
		n("foreign", "Foreign", "deps/vendor/pkg/x.c", "deps", "app", "c", graph.KindFunction),
		n("python", "Py", "repo/pkg/api.py", "repo", "app", "python", graph.KindFunction),
	}
	edge := rebuildExternTestEdge
	checkRebuildFallbackAudit(t, rebuildfallbackaudit.V5, nodes, nil, []rebuildFallbackCase{
		{edge("c", c, "sdk/pkg::Loose", 10), "loose", "last_component_only", false},
		{edge("c", c, "sdk/pkg::Full", 11), "full", "", false},                      // both tests hold
		{edge("c", c, "host/deps/vendor/pkg::Foreign", 12), "foreign", "", false},   // cross-repo predicate
		{edge("py", py, "pkg.api::Py", 13), "python", "python_module_early", false}, // same workspace; no guard violation needed
	})
}

func TestRebuildFallbackAuditV6(t *testing.T) {
	const file = "src/view.ts"
	n := typeTestNode
	nodes := []*graph.Node{
		n("web", "Caller", graph.KindFunction, "typescript", file),
		n("one", "One", graph.KindVariable, "typescript", "remote/one.ts"),
		n("a-many", "Many", graph.KindVariable, "typescript", "remote/a.ts"),
		n("b-many", "Many", graph.KindVariable, "typescript", "remote/b.ts"),
		n("a-far", "Local", graph.KindVariable, "typescript", "remote/a.ts"),
		n("z-local", "Local", graph.KindVariable, "typescript", "src/z.ts"),
	}
	edge := func(name string, kind graph.EdgeKind, line int) *graph.Edge {
		e := typeTestEdge("web", file, name, kind, "")
		e.Line = line
		return e
	}
	checkRebuildFallbackAudit(t, rebuildfallbackaudit.V6, nodes, nil, []rebuildFallbackCase{
		{edge("One", graph.EdgeProvides, 10), "one", "off_dir_first", false},
		{edge("One", graph.EdgeProvides, 11), "one", "off_dir_first", false}, // distinct site, same endpoints
		{edge("Many", graph.EdgeConsumes, 12), "a-many", "off_dir_first", false},
		{edge("Local", graph.EdgeConsumes, 13), "z-local", "", false}, // late same-directory winner
		{edge("None", graph.EdgeProvides, 14), "unresolved::None", "", false},
	})
}
