package resolver

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestRebuildMemberNativeRows(t *testing.T) {
	const goFile, cFile, csFile, tsFile = "src/caller.go", "src/caller.c", "src/caller.cs", "src/caller.ts"
	const field, method, fn = graph.KindField, graph.KindMethod, graph.KindFunction
	const reads, writes, refs, calls = graph.EdgeReads, graph.EdgeWrites, graph.EdgeReferences, graph.EdgeCalls
	node := func(id, name, file, lang, receiver string, kind graph.NodeKind) *graph.Node {
		return &graph.Node{ID: id, Name: name, QualName: id, FilePath: file, Language: lang,
			RepoPrefix: "repo", Kind: kind, Meta: map[string]any{"receiver": receiver}}
	}
	goCaller := node("caller-go", "caller", goFile, "go", "Owner", method)
	goCaller.Meta["scope_pkg"] = "project/pkg"
	ownerField := node("z-owner-stamped", "Owned", "other/partial.go", "go", "Owner", field)
	ownerField.Meta["scope_pkg"] = "project/pkg"
	foreign := node("a-foreign", "Slot", goFile, "go", "T", field)
	foreign.RepoPrefix = "other"
	cStatic := node("z-local-static", "Scoped", cFile, "c", "", fn)
	cStatic.Meta[MetaScopeStatic] = true
	csWrong := node("a-wrong-arity", "Run", csFile, "csharp", "T", method)
	csWrong.Meta["param_count"], csWrong.Meta["method_type_params"] = 1, "T"
	csWrongType := node("b-wrong-type-arity", "Run", csFile, "csharp", "T", method)
	csWrongType.Meta["param_count"], csWrongType.Meta["method_type_params"] = 2, "T,U"
	csRight := node("z-right-arity", "Run", csFile, "csharp", "T", method)
	csRight.Meta["param_count"], csRight.Meta["method_type_params"] = 2, "U"
	nodes := []*graph.Node{
		goCaller, node("caller-c", "caller", cFile, "c", "", fn),
		node("caller-cs", "caller", csFile, "csharp", "", fn),
		node("caller-ts", "caller", tsFile, "typescript", "", fn),
		foreign, node("a-other-language", "Slot", goFile, "python", "T", field),
		node("a-far-slot", "Slot", "other/slot.go", "go", "T", field),
		node("a-local-slot-method", "Slot", goFile, "go", "T", method),
		node("y-local-slot", "Slot", "src/data.go", "go", "T", field),
		node("z-local-slot", "Slot", goFile, "go", "T", field),
		node("a-last-resort", "Far", goFile, "go", "Other", field),
		node("z-far-field", "Far", "other/data.go", "go", "T", field),
		node("a-wrong-package", "Owned", goFile, "go", "Owner", field), ownerField,
		node("a-local-any", "Local", goFile, "go", "Other", field),
		node("a-unrelated-field", "Handle", "other/data.go", "go", "Other", field),
		node("a-unrelated-method", "Handle", goFile, "go", "Other", method),
		node("z-exact-method", "Handle", "other/data.go", "go", "T", method),
		node("a-remote-exact", "Choose", "other/data.go", "go", "T", method),
		node("b-local-exact", "Choose", "src/data.go", "go", "T", method),
		node("z-local-exact", "Choose", goFile, "go", "T", method),
		node("a-ambiguous", "Ambiguous", goFile, "go", "First", method),
		node("z-ambiguous", "Ambiguous", goFile, "go", "Second", method),
		node("a-c-method", "Scoped", cFile, "c", "T", method), cStatic,
		csWrong, csWrongType, csRight,
	}
	cases := []struct {
		from, file, name, receiver string
		kind                       graph.EdgeKind
		meta                       map[string]any
		to                         string
		wantKind                   graph.EdgeKind
		confidence                 float64
		origin                     string
	}{
		{"caller-go", goFile, "Slot", "T", reads, nil, "y-local-slot", reads, 0.95, graph.OriginASTInferred},
		{"caller-go", goFile, "Slot", "T", writes, nil, "y-local-slot", writes, 0.95, graph.OriginASTInferred},
		{"caller-go", goFile, "Far", "T", writes, nil, "z-far-field", writes, 0.85, graph.OriginASTInferred},
		{"caller-go", goFile, "Owned", "", reads, nil, "z-owner-stamped", reads, 0.85, graph.OriginASTInferred},
		// The Local bind to a different owner: accepted known-wrong for now; a later
		// link-accuracy change must fix or withhold it.
		{"caller-go", goFile, "Local", "T", reads, nil, "a-local-any", reads, 0.6, graph.OriginASTInferred},
		{"caller-go", goFile, "Handle", "T", reads, nil, "z-exact-method", refs, 0.85, graph.OriginASTResolved},
		{"caller-go", goFile, "Handle", "T", writes, nil, "z-exact-method", writes, 0.85, graph.OriginASTResolved},
		{"caller-go", goFile, "Choose", "T", calls, nil, "b-local-exact", calls, 0.95, graph.OriginASTResolved},
		{"caller-go", goFile, "Ambiguous", "", reads, nil, "unresolved::*.Ambiguous", reads, 0.42, graph.OriginASTInferred},
		{"caller-go", goFile, "Missing", "T", writes, nil, "unresolved::*.Missing", writes, 0.42, graph.OriginASTInferred},
		{"caller-go", goFile, "", "T", reads, nil, "unresolved::*.", reads, 0.42, graph.OriginASTInferred},
		{"caller-c", cFile, "Scoped", "T", calls, nil, "z-local-static", calls, 0.92, graph.OriginASTResolved},
		{"caller-cs", csFile, "Run", "T", calls, map[string]any{"arg_count": 2, "type_arg_count": 1}, "z-right-arity", calls, 0.95, graph.OriginASTResolved},
		{"caller-ts", tsFile, "push", "", reads, nil, "repo::builtin::ts::array::push", refs, 0.42, graph.OriginASTInferred},
	}
	edges := make([]*graph.Edge, 0, len(cases))
	for i, tc := range cases {
		e := &graph.Edge{From: tc.from, FilePath: tc.file, Line: i + 1, To: "unresolved::*." + tc.name,
			Kind: tc.kind, Confidence: 0.42, Origin: graph.OriginASTInferred, CrossRepo: true,
			Meta: map[string]any{"receiver_type": tc.receiver, "payload": map[string]any{"kept": true}}}
		maps.Copy(e.Meta, tc.meta)
		setEdgeTerminal(e, terminalReasonNoDefinition)
		edges = append(edges, e)
	}

	// The same complete SQLite rows must survive either native insertion
	// order and either worker order. Opposite fixture order stresses the
	// canonical tie order instead of just checking that a winner exists.
	for _, order := range []string{"forward", "reverse"} {
		t.Run(order, func(t *testing.T) {
			ctx, build, opts := frontierFixture(t, 0)
			opts.SpillBytes = 1
			ordered := slices.Clone(nodes)
			if order == "reverse" {
				slices.Reverse(ordered)
			}
			build.AddBatch(ordered, edges)
			slices.Reverse(ordered)
			want := rebuildMemberNativeSaved(t, ordered, edges, len(cases)-3)
			require.NoError(t, runRebuildMain(ctx, build, opts, false, RebuildMainInputs{}))
			got := rebuildFnPointerSaved(t, build)
			require.Equal(t, want, got)
			require.Len(t, got, len(cases))
			for _, e := range got {
				tc := cases[e.Line-1]
				require.Equal(t, tc.to, e.To, "line %d", e.Line)
				require.Equal(t, tc.wantKind, e.Kind, "line %d", e.Line)
				require.Equal(t, tc.confidence, e.Confidence, "line %d", e.Line)
				require.Equal(t, tc.origin, e.Origin, "line %d", e.Line)
				require.Equal(t, graph.IsUnresolvedTarget(e.To), edgeTerminalFlag(e), "line %d", e.Line)
			}
			checkFrontierScratch(t, opts.ScratchParent)
		})
	}
}

func TestRebuildGoFieldReadAmbiguity(t *testing.T) {
	const goFile, tsFile = "src/use.go", "src/use.ts"
	const reads, writes = graph.EdgeReads, graph.EdgeWrites
	field := func(id, name, file, lang, receiver string) *graph.Node {
		return &graph.Node{ID: id, Name: name, Kind: graph.KindField,
			FilePath: file, Language: lang, RepoPrefix: "repo", Meta: map[string]any{"receiver": receiver}}
	}
	nodes := []*graph.Node{
		{ID: "go-caller", Name: "caller", Kind: graph.KindFunction, FilePath: goFile, Language: "go", RepoPrefix: "repo"},
		{ID: "go-method", Name: "method", Kind: graph.KindMethod, FilePath: goFile, Language: "go", RepoPrefix: "repo", Meta: map[string]any{"receiver": "Config"}},
		{ID: "ts-caller", Name: "caller", Kind: graph.KindFunction, FilePath: tsFile, Language: "typescript", RepoPrefix: "repo"},
		field("a-wrong", "Lane", "src/evidence.go", "go", "Evidence"),
		field("z-config", "Lane", "src/config.go", "go", "Config"),
		field("only-go", "Only", "src/config.go", "go", "Config"),
		field("a-ts", "Lane", "src/evidence.ts", "typescript", "Evidence"),
		field("z-ts", "Lane", "src/config.ts", "typescript", "Config"),
		field("a-blank-mixed", "Mixed", "src/notes.go", "", "Other"),
		field("z-go-mixed", "Mixed", "src/config.go", "go", "Other"),
		field("a-blank-solo", "Solo", "other/notes.go", "", "Other"),
		field("z-go-solo", "Solo", "src/config.go", "go", "Other"),
	}
	cases := []struct {
		label, caller, file, name, receiver, want string
		kind                                      graph.EdgeKind
		confidence                                float64
	}{
		{"ambiguous-go-read", "go-caller", goFile, "Lane", "", "unresolved::*.Lane", reads, 0.42},
		{"known-receiver", "go-caller", goFile, "Lane", "Config", "z-config", reads, 0.95},
		{"ambiguous-go-read-unmatched-receiver", "go-caller", goFile, "Lane", "Missing", "unresolved::*.Lane", reads, 0.42},
		{"method-receiver-tier", "go-method", goFile, "Lane", "", "z-config", reads, 0.85},
		// The Go Only and Solo directory fallbacks are accepted known-wrong
		// for now. JS/TS directory-only field picks stay pending.
		{"unique-field", "go-caller", goFile, "Only", "", "only-go", reads, 0.6},
		// A Go caller's lookup family is go plus "" (resolverCompatibleLanguages),
		// so a Language "" field beside one Go field is still a second owner.
		{"blank-language-sibling-withholds", "go-caller", goFile, "Mixed", "", "unresolved::*.Mixed", reads, 0.42},
		// A "" field in another directory does not touch the directory tier.
		{"single-go-field-binds", "go-caller", goFile, "Solo", "", "z-go-solo", reads, 0.6},
		{"typescript-directory-read", "ts-caller", tsFile, "Lane", "", "unresolved::*.Lane", reads, 0.42},
		{"ambiguous-go-write", "go-caller", goFile, "Lane", "", "unresolved::*.Lane", writes, 0.42},
	}
	var edges []*graph.Edge
	for i, tc := range cases {
		e := &graph.Edge{From: tc.caller, To: "unresolved::*." + tc.name, Kind: tc.kind, FilePath: tc.file,
			Line: i + 1, Confidence: 0.42, Origin: graph.OriginASTInferred, Meta: map[string]any{"payload": "kept"}}
		if tc.receiver != "" {
			e.Meta["receiver_type"] = tc.receiver
		}
		setEdgeTerminal(e, terminalReasonNoDefinition)
		edges = append(edges, e)
	}
	for _, mode := range []string{"scalar", "batched"} {
		t.Run(mode, func(t *testing.T) {
			ctx, build, opts := frontierFixture(t, 0)
			build.AddBatch(nodes, edges)
			before := rebuildFnPointerSaved(t, build)
			require.NoError(t, runRebuildLinkFrontier(ctx, build, opts, nil, func(f *rebuildLinkFrontier, page []*graph.Edge) error {
				reduce := reduceRebuildMainPage
				if mode == "scalar" {
					reduce = rebuildMemberTestMoves
				}
				moves, err := reduce(ctx, f, page)
				if err != nil {
					return err
				}
				return build.ApplyLinkReindexes(ctx, moves)
			}))
			got := rebuildFnPointerSaved(t, build)
			require.Len(t, got, len(cases))
			for i, tc := range cases {
				t.Run(tc.label, func(t *testing.T) {
					want := cloneFrameworkEdge(rebuildFnPointerSavedAt(t, before, tc.kind, tc.caller, i+1))
					want.To, want.Confidence = tc.want, tc.confidence
					if !graph.IsUnresolvedTarget(tc.want) {
						clearEdgeTerminal(want)
					}
					require.Equal(t, want, rebuildFnPointerSavedAt(t, got, tc.kind, tc.caller, i+1))
				})
			}
			checkFrontierScratch(t, opts.ScratchParent)
		})
	}
}

func TestRebuildWebMemberCallSettlement(t *testing.T) {
	for _, site := range []struct{ file, lang, prefix string }{
		{"src/caller.js", "javascript", "repo::builtin::js::"},
		{"src/caller.tsx", "typescript", "repo::builtin::ts::"},
	} {
		t.Run(site.lang, func(t *testing.T) {
			const legacy = "array/string::slice"
			const unresolved = "unresolved::*.slice"
			caller := &graph.Node{ID: "caller", Name: "caller", Kind: graph.KindFunction, FilePath: site.file, Language: site.lang, RepoPrefix: "repo"}
			method := &graph.Node{ID: "custom::push", Name: "push", Kind: graph.KindMethod, FilePath: site.file, Language: site.lang, RepoPrefix: "repo",
				Meta: map[string]any{"receiver": "Custom"}}
			nodes := []*graph.Node{caller, method}
			cases := []struct {
				name, form, family string
				native, rebuild    string
				status             graph.LinkStatus
			}{
				{"slice", "instance", "array", site.prefix + legacy, site.prefix + "array::slice", graph.LinkStatusProbablePlatform},
				{"slice", "instance", "string", site.prefix + legacy, site.prefix + "string::slice", graph.LinkStatusProbablePlatform},
				{"slice", "unknown", "", site.prefix + legacy, site.prefix + legacy, graph.LinkStatusProbablePlatform},
				{"slice", "", "", site.prefix + legacy, site.prefix + legacy, graph.LinkStatusProbablePlatform},
				{"slice", "import", "", site.prefix + legacy, unresolved, graph.LinkStatusUnresolved},
				{"slice", "shadowed", "", site.prefix + legacy, unresolved, graph.LinkStatusUnresolved},
				{"slice", "user", "", site.prefix + legacy, unresolved, graph.LinkStatusUnresolved},
				{"push", "user", "", method.ID, method.ID, graph.LinkStatusResolved},
				{"custom", "instance", "array", "unresolved::*.custom", "unresolved::*.custom", graph.LinkStatusUnresolved},
			}
			var raw, hinted []*graph.Edge
			for i, tc := range cases {
				e := &graph.Edge{From: caller.ID, To: "unresolved::*." + tc.name, Kind: graph.EdgeCalls, FilePath: site.file, Line: i + 1,
					Confidence: 0.42, Origin: graph.OriginASTInferred, Meta: map[string]any{"payload": "kept", "member_call": true}}
				if tc.name == "push" {
					e.Meta["receiver_type"] = "Custom"
				}
				raw = append(raw, e)
				h := cloneFrameworkEdge(e)
				if tc.form != "" {
					hint := graph.BuiltinReceiverHint{Language: site.lang, Form: tc.form, Family: tc.family}
					switch tc.form {
					case "import":
						hint.Name, hint.Module = "Custom", "other"
					case "user":
						hint.Name = "Custom"
					}
					h.SetBuiltinReceiverHint(hint)
				}
				hinted = append(hinted, h)
			}
			native := rebuildMemberNativeSaved(t, nodes, raw, len(raw)-1) // custom has no legacy entry.
			ctx, build, opts := frontierFixture(t, 0)
			build.AddBatch(nodes, hinted)
			require.NoError(t, runRebuildMain(ctx, build, opts, false, RebuildMainInputs{}))
			rows := rebuildFnPointerSaved(t, build)
			require.Len(t, rows, len(cases))
			for i, tc := range cases {
				control := rebuildFnPointerSavedAt(t, native, graph.EdgeCalls, caller.ID, i+1)
				require.Equal(t, tc.native, control.To)
				want := cloneFrameworkEdge(control)
				want.To = tc.rebuild
				maps.Copy(want.Meta, hinted[i].Meta)
				if graph.IsBuiltinStub(control.To) {
					require.Equal(t, true, control.Meta["js_member_call"])
				}
				if graph.IsBuiltinStub(want.To) {
					want.Meta[graph.MetaLinkStatus] = string(tc.status)
				} else if graph.IsUnresolvedTarget(want.To) {
					// Unlike the unhinted Native control, Product never retargeted these sites.
					delete(want.Meta, "js_member_call")
				}
				got := rebuildFnPointerSavedAt(t, rows, graph.EdgeCalls, caller.ID, i+1)
				require.Equal(t, want, got, "line %d", i+1)
				status, ok := got.LinkStatus()
				require.True(t, ok)
				require.Equal(t, tc.status, status)
			}
		})
	}
}

func TestRebuildWebMemberBuiltinCollision(t *testing.T) {
	const file = "src/caller.ts"
	caller := &graph.Node{ID: "caller", Name: "caller", Kind: graph.KindFunction, FilePath: file, Language: "typescript"}
	method := &graph.Node{ID: "box::slice", Name: "slice", Kind: graph.KindMethod, FilePath: file, Language: "typescript",
		Meta: map[string]any{"receiver": "Box"}}
	cases := []struct {
		label, language, form, family, receiver string
		withheld                                bool
	}{
		{"instance", "ts", "instance", "array", "", true},
		{"static beats exact name", "typescript", "static", "array", "Box", true},
		{"different language", "javascript", "instance", "array", "", false},
		{"missing family", "typescript", "instance", "", "", false},
		{"shadowed", "typescript", "shadowed", "array", "", false},
		{"proved user owner", "typescript", "user", "", "Box", false},
	}
	ctx, build, opts := frontierFixture(t, 0)
	var edges []*graph.Edge
	for i, tc := range cases {
		e := &graph.Edge{From: caller.ID, To: "unresolved::*.slice", Kind: graph.EdgeCalls, FilePath: file, Line: i + 1,
			Confidence: 0.42, Origin: graph.OriginASTInferred, Meta: map[string]any{"payload": "kept"}}
		if tc.receiver != "" {
			e.Meta["receiver_type"] = tc.receiver
		}
		e.SetBuiltinReceiverHint(graph.BuiltinReceiverHint{Language: tc.language, Form: tc.form, Family: tc.family})
		edges = append(edges, e)
	}
	build.AddBatch([]*graph.Node{caller, method}, edges)
	before := rebuildFnPointerSaved(t, build)
	require.NoError(t, runRebuildMain(ctx, build, opts, false, RebuildMainInputs{}))
	rows := rebuildFnPointerSaved(t, build)
	require.Len(t, rows, len(cases))
	for i, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			got := rebuildFnPointerSavedAt(t, rows, graph.EdgeCalls, caller.ID, i+1)
			if tc.withheld {
				require.Equal(t, rebuildFnPointerSavedAt(t, before, graph.EdgeCalls, caller.ID, i+1), got)
			} else {
				require.Equal(t, method.ID, got.To)
			}
		})
	}
}

func rebuildMemberNativeSaved(t *testing.T, nodes []*graph.Node, edges []*graph.Edge, moveCount int) []*graph.Edge {
	t.Helper()
	sql, err := store_sqlite.Open(filepath.Join(t.TempDir(), "native.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sql.Close()) })
	require.NoError(t, sql.AddBatchChecked(nodes, edges))
	native := New(sql)
	native.bulkMode = true
	pending := sql.AllEdges()
	rebuildFnPointerSortRows(pending)
	require.NoError(t, native.warmLookupCache(pending))
	defer native.clearLookupCache()
	require.True(t, native.buildReachabilityIndexForPending(pending, native.nodeByID))
	defer native.clearReachabilityIndex()
	var moves []graph.EdgeReindex
	for _, original := range pending {
		e := *original
		e.Meta = maps.Clone(e.Meta)
		if oldTo, changed := native.resolveEdge(&e, &ResolveStats{}); changed {
			clearEdgeTerminal(&e)
			moves = append(moves, graph.EdgeReindex{Edge: &e, OldTo: oldTo, OldKind: original.Kind})
		}
	}
	require.Len(t, moves, moveCount)
	require.True(t, sql.ReindexEdgesApplied(moves))
	saved := sql.AllEdges()
	rebuildFnPointerSortRows(saved)
	return saved
}

// Mirror the page owner's tentative copies and terminal handling without
// changing or depending on the shared dispatcher.
func rebuildMemberTestMoves(ctx context.Context, f *rebuildLinkFrontier, page []*graph.Edge) ([]graph.EdgeReindex, error) {
	var moves []graph.EdgeReindex
	for _, old := range page {
		e := *old
		name := strings.TrimPrefix(graph.UnresolvedName(e.To), "*.")
		if err := resolveRebuildMember(ctx, f, &e, name); err != nil {
			return nil, err
		}
		if e.To != old.To {
			e.Meta = maps.Clone(e.Meta)
			clearEdgeTerminal(&e)
			moves = append(moves, graph.EdgeReindex{Edge: &e, OldTo: old.To, OldKind: old.Kind})
		}
	}
	return moves, nil
}

func TestRebuildMemberRefusesMissingEvidence(t *testing.T) {
	for _, tc := range []struct {
		reason, lang, caller, file string
		meta                       map[string]any
	}{
		{"direct-import reachability", "python", "src/caller.py", "far/def.py", nil},
		{"first-use useClass", "go", "src/caller.go", "src/def.go", nil},
		{"C# extension visibility", "csharp", "src/caller.cs", "src/def.cs", map[string]any{"this_param_type": "I", "extension": true}},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			ctx, build, opts := frontierFixture(t, 0)
			opts.SpillBytes = 1
			badMeta := map[string]any{"receiver_type": "NotOwner", "payload": []any{"unchanged"}}
			if tc.lang == "csharp" {
				delete(badMeta, "receiver_type")
			}
			build.AddBatch([]*graph.Node{
				{ID: "a-go", Name: "caller", RepoPrefix: "repo", Language: "go", FilePath: "first.go", Kind: graph.KindFunction},
				{ID: "ok-method", Name: "Safe", RepoPrefix: "repo", Language: "go", FilePath: "first.go", Kind: graph.KindMethod,
					Meta: map[string]any{"receiver": "T"}},
				{ID: "z-other", Name: "caller", RepoPrefix: "repo", Language: tc.lang, FilePath: tc.caller, Kind: graph.KindFunction},
				{ID: "bad-method", Name: "NeedsEvidence", RepoPrefix: "repo", Language: tc.lang, FilePath: tc.file,
					Kind: graph.KindMethod, Meta: tc.meta},
				{ID: "local-distractor", Name: "NeedsEvidence", RepoPrefix: "repo", Language: tc.lang, FilePath: tc.caller, Kind: graph.KindField},
			}, []*graph.Edge{
				{From: "a-go", To: "unresolved::*.Safe", Kind: graph.EdgeReads, FilePath: "first.go", Meta: map[string]any{"receiver_type": "T"}},
				{From: "z-other", To: "unresolved::*.NeedsEvidence", Kind: graph.EdgeCalls, FilePath: tc.caller, Meta: badMeta},
			})
			want := rebuildFnPointerSaved(t, build)
			require.Len(t, want, 2)
			err := runRebuildLinkFrontier(ctx, build, opts, nil, func(f *rebuildLinkFrontier, page []*graph.Edge) error {
				require.Len(t, page, 2)
				moves, err := rebuildMemberTestMoves(ctx, f, page[:1])
				require.NoError(t, err)
				require.Len(t, moves, 1)
				require.Equal(t, graph.EdgeReferences, moves[0].Edge.Kind)
				require.Equal(t, "ok-method", moves[0].Edge.To)
				before, e := *page[1], *page[1]
				before.Meta = maps.Clone(before.Meta)
				err = resolveRebuildMember(ctx, f, &e, "NeedsEvidence")
				require.Equal(t, before, e)
				require.Equal(t, before, *page[1])
				return err
			})
			require.ErrorIs(t, err, errRebuildMainRule)
			require.ErrorContains(t, err, tc.reason)
			require.Equal(t, want, rebuildFnPointerSaved(t, build))
			checkFrontierScratch(t, opts.ScratchParent)
		})
	}
}
