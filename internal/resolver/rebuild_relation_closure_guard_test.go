package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func guardClosureRules() store_pebble.RebuildRelationClosureRules {
	return store_pebble.RebuildRelationClosureRules{
		Node: func(n *graph.Node, held bool, emit store_pebble.RebuildRelationClosureEmit) error {
			if held && n.Kind == graph.KindFile {
				if err := rebuildRelationPathFile(emit, n, n.FilePath, held); err != nil {
					return err
				}
			}
			return rebuildRelationGuardNode(emit, n, held)
		},
		GuardEligible: rebuildRelationGuardEligible,
		GuardReexportPath: func(e *graph.Edge, mark func(string) error) error {
			keys, _, unproved, err := rebuildRelationImportKeys(e, nil)
			if err != nil {
				return err
			}
			return rebuildRelationGuardReexportPaths(mark, keys, unproved)
		},
		Edge: func(e *graph.Edge, source, target *graph.Node, held bool, emit store_pebble.RebuildRelationClosureEmit, _ store_pebble.RebuildRelationClosureSeed) error {
			return rebuildRelationGuardEdge(emit, e, source, target, held)
		},
		Bridge: func(e *graph.Edge, source, target *graph.Node, bridge store_pebble.RebuildRelationClosureBridge) error {
			if err := rebuildRelationGuardBridge(bridge, e, source, target); err != nil {
				return err
			}
			keys, _, unproved, err := rebuildRelationImportKeys(e, nil)
			if err != nil {
				return err
			}
			return rebuildRelationImportBridge(bridge, e, source, keys, unproved)
		},
	}
}

func guardClosureNode(repo, file, name, language string, kind graph.NodeKind) *graph.Node {
	n := closureFrameworkNode(file, name, language, kind)
	n.RepoPrefix = repo
	if kind == graph.KindFile {
		n.ID = file
	}
	return n
}

func guardClosureCall(n *graph.Node, name, receiver string) *graph.Edge {
	return &graph.Edge{From: n.ID, To: "unresolved::" + name, FilePath: n.FilePath, Line: 3,
		Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred, Meta: map[string]any{"receiver_type": receiver}}
}

func TestRebuildRelationClosureGuardReceiver(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		heldKind                     graph.NodeKind
		heldRepo, receiver, spelling string
		want                         string
	}{
		{"type", graph.KindType, "r", "Client", "*.Do", "python"},
		{"interface", graph.KindInterface, "r", "Client", "*.Do", "python"},
		{"wrong held kind", graph.KindFunction, "r", "Client", "*.Do", ""},
		{"other receiver", graph.KindType, "r", "Unrelated", "*.Do", ""},
		{"other repo", graph.KindType, "s", "Client", "*.Do", ""},
		{"no receiver", graph.KindType, "r", "", "*.Do", ""},
		{"bare Go call", graph.KindType, "r", "Client", "Do", ""},
		{"no held receiver", graph.KindType, "", "Client", "*.Do", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := guardClosureNode("r", "r/app/call.go", "Use", "go", graph.KindFunction)
			method := guardClosureNode("r", "r/impl/method.go", "Do", "go", graph.KindMethod)
			wrongKind := guardClosureNode("r", "r/impl/function.go", "Do", "go", graph.KindFunction)
			wrongName := guardClosureNode("r", "r/impl/other.go", "Other", "go", graph.KindMethod)
			wrongRepo := guardClosureNode("s", "s/impl/method.go", "Do", "go", graph.KindMethod)
			wrongLanguage := guardClosureNode("r", "r/impl/method.ts", "Do", "typescript", graph.KindMethod)
			held := guardClosureNode(tc.heldRepo, tc.heldRepo+"/client.py", "Client", "python", tc.heldKind)
			if tc.heldRepo == "" {
				held.FilePath, held.ID, held.Name = "r/unrelated.py", "r/unrelated.py::Other", "Other"
				held.RepoPrefix = "r"
			}
			facts := []store_pebble.ParseFacts{
				closureFrameworkFacts(caller, guardClosureCall(caller, tc.spelling, tc.receiver)),
				closureFrameworkFacts(method), closureFrameworkFacts(wrongKind), closureFrameworkFacts(wrongName),
				closureFrameworkFacts(wrongRepo), closureFrameworkFacts(wrongLanguage), closureFrameworkFacts(held),
			}
			snap := sealFrameworkClosure(t, guardClosureRules(), facts...)
			requireFrameworkClosure(t, snap, caller, tc.want)
			requireFrameworkClosure(t, snap, method, tc.want)
			for _, n := range []*graph.Node{wrongKind, wrongName, wrongRepo, wrongLanguage} {
				requireFrameworkClosure(t, snap, n, "")
			}
		})
	}
}

func TestRebuildRelationClosureGuardBarrel(t *testing.T) {
	for _, tc := range []struct {
		name, deepExtractor, want string
		endpoint                  bool
	}{
		{"held deep reexport", "vue", "vue", false},
		{"selected-only reexports", "typescript", "", false},
		{"live unresolved reexport to held file", "typescript", "vue", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := guardClosureNode("r", "r/app/caller.ts", "Use", "typescript", graph.KindFunction)
			outer := guardClosureNode("r", "r/lib/index.ts", "index", "typescript", graph.KindFile)
			mid := guardClosureNode("r", "r/lib/mid.ts", "mid", "typescript", graph.KindFile)
			deep := guardClosureNode("r", "r/lib/deep.ts", "deep", "typescript", graph.KindFile)
			impl := guardClosureNode("r", "r/impl/target.ts", "foo", "typescript", graph.KindFunction)
			unrelated := guardClosureNode("r", "r/unrelated.vue", "Unrelated", "vue", graph.KindFile)
			otherRepo := guardClosureNode("s", "s/app/caller.ts", "Use", "typescript", graph.KindFunction)
			otherTarget := guardClosureNode("s", "s/impl/target.ts", "foo", "typescript", graph.KindFunction)
			value := guardClosureNode("r", "r/value.ts", "foo", "typescript", graph.KindVariable)
			wrongKind := guardClosureNode("r", "r/wrong/type.ts", "foo", "typescript", graph.KindType)
			wrongLang := guardClosureNode("r", "r/wrong/lang.go", "foo", "go", graph.KindFunction)
			wrongName := guardClosureNode("r", "r/wrong/name.ts", "other", "typescript", graph.KindFunction)
			fileOnly := guardClosureNode("r", "r/wrong/only.ts", "foo", "typescript", graph.KindFile)
			reexport := func(n *graph.Node, spec string) *graph.Edge {
				return &graph.Edge{From: n.ID, To: "unresolved::import::" + spec, FilePath: n.FilePath, Line: 1, Kind: graph.EdgeReExports}
			}
			deepEdge := reexport(deep, "../impl/target")
			if tc.endpoint {
				deepEdge.To = "unresolved::import::../unrelated.vue"
			}
			deepFacts := rebuildEventFacts(deep.FilePath, tc.deepExtractor, []*graph.Node{deep}, deepEdge)
			imp := &graph.Edge{From: caller.ID, To: "unresolved::import::../lib/index", Kind: graph.EdgeImports, FilePath: caller.FilePath, Line: 1}
			facts := []store_pebble.ParseFacts{
				closureFrameworkFacts(caller, imp, guardClosureCall(caller, "foo", "")),
				closureFrameworkFacts(outer, reexport(outer, "./mid")),
				closureFrameworkFacts(mid, reexport(mid, "./deep")), deepFacts,
				closureFrameworkFacts(impl), closureFrameworkFacts(value), closureFrameworkFacts(unrelated),
				closureFrameworkFacts(otherRepo, guardClosureCall(otherRepo, "foo", "")), closureFrameworkFacts(otherTarget),
				closureFrameworkFacts(wrongKind), closureFrameworkFacts(wrongLang), closureFrameworkFacts(wrongName), closureFrameworkFacts(fileOnly),
			}
			snap := sealFrameworkClosure(t, guardClosureRules(), facts...)
			requireFrameworkClosure(t, snap, caller, tc.want)
			requireFrameworkClosure(t, snap, impl, tc.want)
			requireFrameworkClosure(t, snap, value, tc.want)
			// Foreign sites are intentionally no longer excluded when the
			// global guard activation is present. Candidate names still gate.
			requireFrameworkClosure(t, snap, otherRepo, tc.want)
			requireFrameworkClosure(t, snap, otherTarget, tc.want)
			for _, n := range []*graph.Node{wrongKind, wrongLang, wrongName, fileOnly} {
				requireFrameworkClosure(t, snap, n, "")
			}
		})
	}
}

func TestRebuildRelationClosureGuardAdmission(t *testing.T) {
	source := guardClosureNode("r", "r/app.ts", "Use", "typescript", graph.KindFunction)
	for _, tc := range []struct {
		name, to, origin string
		kind             graph.EdgeKind
		want             bool
	}{
		{"bare call", "foo", graph.OriginASTInferred, graph.EdgeCalls, true},
		{"member reference", "*.foo", graph.OriginTextMatched, graph.EdgeReferences, true},
		{"promotable member read", "*.foo", graph.OriginTextMatched, graph.EdgeReads, true},
		{"promotable bare read", "foo", graph.OriginTextMatched, graph.EdgeReads, true},
		{"structured read is not promoted here", "import::foo", graph.OriginTextMatched, graph.EdgeReads, false},
		{"default weak origin", "foo", "", graph.EdgeCalls, true},
		{"import target", "import::foo", graph.OriginASTInferred, graph.EdgeCalls, false},
		{"strong origin", "foo", graph.OriginASTResolved, graph.EdgeCalls, false},
		{"not a guard job", "foo", graph.OriginASTInferred, graph.EdgeWrites, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := guardClosureCall(source, tc.to, "")
			e.Origin, e.Kind = tc.origin, tc.kind
			var projected, eligible bool
			require.NoError(t, rebuildRelationGuardEdge(func(kind store_pebble.RebuildRelationClosure, token string) error {
				if kind == store_pebble.RebuildRelationGuardReexport {
					projected = true
				}
				return nil
			}, e, source, nil, false))
			require.NoError(t, rebuildRelationGuardEligible(e, source, func(string) error {
				eligible = true
				return nil
			}))
			require.Equal(t, tc.want, projected)
			require.Equal(t, tc.want, eligible)
		})
	}
}

func TestRebuildRelationClosureGuardHeldReexportScope(t *testing.T) {
	for _, tc := range []struct {
		name           string
		source, target *graph.Node
		want           []string
	}{
		{"normal", &graph.Node{RepoPrefix: "r"}, nil, []string{store_pebble.RebuildRelationGuardScope}},
		{"missing source", nil, nil, []string{store_pebble.RebuildRelationGuardScope}},
		{"cross repo", &graph.Node{RepoPrefix: "r"}, &graph.Node{RepoPrefix: "s"}, []string{store_pebble.RebuildRelationGuardScope}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &graph.Edge{From: "r/lib/index.ts", To: "unresolved::import::./impl", Kind: graph.EdgeReExports}
			var got []string
			require.NoError(t, rebuildRelationGuardEdge(func(kind store_pebble.RebuildRelationClosure, token string) error {
				require.Equal(t, store_pebble.RebuildRelationGuardReexport, kind)
				got = append(got, token)
				return nil
			}, e, tc.source, tc.target, true))
			require.Equal(t, tc.want, got)
		})
	}
}

func TestRebuildRelationClosureGuardImportOutcome(t *testing.T) {
	selection, err := NewFrameworkSynthesizerSelection(nil)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, qual, want string
		unknown          bool
	}{
		{"held import qualifier", "pkg", "python", false},
		{"unrelated held qualifier", "other", "", false},
		{"unproved alias", "other", "python", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := guardClosureNode("r", "r/app/main.ts", "Use", "typescript", graph.KindFunction)
			callee := guardClosureNode("r", "r/lib/pkg/helpers.ts", "foo", "typescript", graph.KindMethod)
			alternate := guardClosureNode("r", "r/lib/pkg/index.ts", "index", "typescript", graph.KindFile)
			decoy := guardClosureNode("s", "s/foreign/decoy.py", "stub", "python", graph.KindPackage)
			decoy.QualName = tc.qual
			unrelated := guardClosureNode("r", "r/other.ts", "NotCalled", "typescript", graph.KindFunction)
			imp := &graph.Edge{From: caller.ID, To: "unresolved::import::pkg", Kind: graph.EdgeImports, FilePath: caller.FilePath, Line: 1}
			calls := 0
			rules := RebuildRelationClosureRules(selection, func(file, spec string) (RebuildRelationImportVariants, []string, bool, error) {
				calls++
				require.Equal(t, caller.FilePath, file)
				require.Equal(t, "pkg", spec)
				if tc.unknown {
					return RebuildRelationImportVariants{}, []string{"python"}, false, nil
				}
				return RebuildRelationImportVariants{}, nil, true, nil
			})
			snap := sealFrameworkClosure(t, rules, closureFrameworkFacts(caller, imp, guardClosureCall(caller, "foo", "")),
				closureFrameworkFacts(callee), closureFrameworkFacts(alternate), closureFrameworkFacts(decoy),
				closureFrameworkFacts(unrelated))
			require.Equal(t, 1, calls, "one checked observation per immutable raw edge")
			requireFrameworkClosure(t, snap, caller, tc.want)
			requireFrameworkClosure(t, snap, callee, tc.want)
			requireFrameworkClosure(t, snap, unrelated, "")
		})
	}
}

func TestRebuildRelationClosureGuardForeignBarrelType(t *testing.T) {
	caller := guardClosureNode("r", "r/ui/props.ts", "Props", "typescript", graph.KindInterface)
	target := guardClosureNode("r", "r/models/state.ts", "AppState", "typescript", graph.KindType)
	outer := guardClosureNode("s", "s/lib/index.ts", "index", "typescript", graph.KindFile)
	deep := guardClosureNode("s", "s/lib/deep.vue", "deep", "vue", graph.KindFile)
	unrelated := guardClosureNode("r", "r/models/unrelated.ts", "OtherState", "typescript", graph.KindType)
	export := &graph.Edge{From: deep.ID, To: "unresolved::import::r/models/state", Kind: graph.EdgeReExports, FilePath: deep.FilePath, Line: 1}
	hop := &graph.Edge{From: outer.ID, To: "unresolved::import::./deep.vue", Kind: graph.EdgeReExports, FilePath: outer.FilePath, Line: 1}
	imp := &graph.Edge{From: caller.ID, To: "unresolved::import::s/lib/index", Kind: graph.EdgeImports, FilePath: caller.FilePath, Line: 1}
	ref := &graph.Edge{From: caller.ID, To: "unresolved::AppState", Kind: graph.EdgeReferences, FilePath: caller.FilePath, Line: 2}
	for _, reachable := range []bool{false, true} {
		name := "unconnected foreign barrel conservatively activates"
		if reachable {
			name = "reachable foreign barrel"
		}
		t.Run(name, func(t *testing.T) {
			var edges []*graph.Edge
			if reachable {
				edges = append(edges, imp)
			}
			edges = append(edges, ref)
			snap := sealFrameworkClosure(t, guardClosureRules(), closureFrameworkFacts(caller, edges...),
				closureFrameworkFacts(outer, hop), closureFrameworkFacts(deep, export), closureFrameworkFacts(target), closureFrameworkFacts(unrelated))
			requireFrameworkClosure(t, snap, caller, "vue")
			requireFrameworkClosure(t, snap, target, "vue")
			requireFrameworkClosure(t, snap, unrelated, "")
		})
	}
}

func TestRebuildRelationClosureGuardEmittedJS(t *testing.T) {
	selection, err := NewFrameworkSynthesizerSelection(nil)
	require.NoError(t, err)
	for _, tc := range []struct {
		written, source string
	}{
		{"", ".d.ts"},
		{"", "/index.d.ts"},
		{".js", ".ts"},
		{".js", ".d.ts"},
		{".js", ".js.d.ts"},
		{".jsx", ".tsx"},
		{".mjs", ".mts"},
		{".cjs", ".cts"},
	} {
		t.Run(tc.written+"/"+tc.source, func(t *testing.T) {
			for _, heldPoint := range []bool{true, false} {
				name, want := "unrelated held file", ""
				file := "r/other/held" + tc.source
				if heldPoint {
					name, want = "held emitted source", "json"
					file = "r/lib/pkg/index" + tc.source
				}
				t.Run(name, func(t *testing.T) {
					caller := guardClosureNode("r", "r/app/main.ts", "Use", "typescript", graph.KindFunction)
					third := guardClosureNode("r", "r/impl/target.ts", "foo", "typescript", graph.KindMethod)
					unrelated := guardClosureNode("r", "r/impl/other.ts", "other", "typescript", graph.KindMethod)
					point := guardClosureNode("r", file, "held", "json", graph.KindFile)
					spec := "../lib/pkg/index" + tc.written
					imp := &graph.Edge{From: caller.ID, To: "unresolved::import::" + spec, Kind: graph.EdgeImports, FilePath: caller.FilePath, Line: 1}
					native := resolveJSTSImportTarget(func(id string) *graph.Node {
						if id == point.ID {
							return point
						}
						return nil
					}, nil, caller.FilePath, spec)
					if heldPoint {
						require.Equal(t, point.ID, native)
					} else {
						require.Empty(t, native)
					}
					snap := sealFrameworkClosure(t, RebuildRelationClosureRules(selection, nil), closureFrameworkFacts(caller, imp, guardClosureCall(caller, "foo", "")),
						closureFrameworkFacts(point), closureFrameworkFacts(third), closureFrameworkFacts(unrelated))
					requireFrameworkClosure(t, snap, caller, want)
					requireFrameworkClosure(t, snap, third, want)
					requireFrameworkClosure(t, snap, unrelated, "")
				})
			}
		})
	}
}

func TestRebuildRelationClosureGuardAliasPoint(t *testing.T) {
	selection, err := NewFrameworkSynthesizerSelection(nil)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, heldFile, native, deferred string
	}{
		{"held declaration", "r/src/x.d.ts", "r/src/x.d.ts", "json"},
		{"unrelated held file", "r/other/held.d.ts", "r/src/x/index.ts", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const spec, stem = "@/x", "r/src/x"
			caller := guardClosureNode("r", "r/app/main.ts", "Use", "typescript", graph.KindFunction)
			point := guardClosureNode("r", tc.heldFile, "held", "json", graph.KindFile)
			alternate := guardClosureNode("r", "r/src/x/index.ts", "index", "typescript", graph.KindFile)
			third := guardClosureNode("r", "r/impl/target.ts", "foo", "typescript", graph.KindMethod)
			unrelated := guardClosureNode("r", "r/impl/other.ts", "other", "typescript", graph.KindMethod)
			imp := &graph.Edge{From: caller.ID, To: "unresolved::import::" + spec, Kind: graph.EdgeImports, FilePath: caller.FilePath, Line: 1}
			alias := func(file, raw string) string {
				require.Equal(t, caller.FilePath, file)
				require.Equal(t, spec, raw)
				return stem
			}
			native := resolveJSTSImportTarget(func(id string) *graph.Node {
				if id == point.ID {
					return point
				}
				if id == alternate.ID {
					return alternate
				}
				return nil
			}, alias, caller.FilePath, spec)
			require.Equal(t, tc.native, native)
			// The alias's earlier existence probe can succeed on index.ts,
			// without observing the held declaration the graph point probes first.
			rules := RebuildRelationClosureRules(selection, func(file, raw string) (RebuildRelationImportVariants, []string, bool, error) {
				require.Equal(t, caller.FilePath, file)
				require.Equal(t, spec, raw)
				return RebuildRelationImportVariants{Paths: []string{"src/x", stem}}, nil, true, nil
			})
			snap := sealFrameworkClosure(t, rules, closureFrameworkFacts(caller, imp, guardClosureCall(caller, "foo", "")),
				closureFrameworkFacts(point), closureFrameworkFacts(alternate), closureFrameworkFacts(third), closureFrameworkFacts(unrelated))
			requireFrameworkClosure(t, snap, caller, tc.deferred)
			requireFrameworkClosure(t, snap, alternate, tc.deferred)
			requireFrameworkClosure(t, snap, third, tc.deferred)
			requireFrameworkClosure(t, snap, unrelated, "")
		})
	}
}

func TestRebuildRelationClosureGuardUnprovedBarrel(t *testing.T) {
	for _, unknown := range []bool{true, false} {
		name, want := "proved barrel", ""
		if unknown {
			name, want = "unproved barrel", "python"
		}
		t.Run(name, func(t *testing.T) {
			caller := guardClosureNode("r", "r/app/main.ts", "Use", "typescript", graph.KindFunction)
			barrel := crossPassFileNode("r/lib/index.ts", "typescript")
			carrier := crossPassFileNode("s/app/carrier.ts", "typescript")
			decoy := guardClosureNode("s", "s/foreign/held.py", "Decoy", "python", graph.KindPackage)
			terminal := guardClosureNode("r", "r/factory/run.go", "Run", "go", graph.KindMethod)
			terminal.Meta = map[string]any{"receiver": "Final"}
			unrelated := guardClosureNode("r", "r/factory/other.go", "Other", "go", graph.KindMethod)
			unrelated.Meta = map[string]any{"receiver": "Final"}
			imp := crossPassImport(caller.FilePath, "../lib/index.ts")
			imp.From = caller.ID
			export := crossPassImport(barrel.ID, "@barrel/target")
			export.Kind = graph.EdgeReExports
			observed := crossPassImport(carrier.ID, "@carrier/input")
			observed.Kind = graph.EdgeReferences
			call := guardClosureCall(caller, "*.Run", "")
			call.Meta["receiver_expr"] = "Make().Next()"
			// A seen held receipt avoids the automatic GuardScope and
			// link-chain census seeds, which otherwise mask this branch.
			// Only the separate checked observation seeds unproved-import-path.
			// Keep the caller declaration, not a KindFile at its path: a file
			// node would join that broad Path cohort even for a proved barrel.
			rules := RebuildRelationClosureRules(crossPassSelection(t, SynthFactoryChain), func(file, spec string) (RebuildRelationImportVariants, []string, bool, error) {
				switch file {
				case barrel.FilePath:
					require.Equal(t, "@barrel/target", spec)
					return RebuildRelationImportVariants{}, nil, !unknown, nil
				case carrier.FilePath:
					require.Equal(t, "@carrier/input", spec)
					return RebuildRelationImportVariants{}, []string{"python"}, false, nil
				}
				t.Fatalf("unexpected import observation: %s %s", file, spec)
				return RebuildRelationImportVariants{}, nil, true, nil
			})
			snap := sealFrameworkClosure(t, rules,
				closureFrameworkFacts(caller, imp, call),
				closureFrameworkFacts(barrel, export), closureFrameworkFacts(carrier, observed),
				closureFrameworkFacts(decoy), closureFrameworkFacts(terminal), closureFrameworkFacts(unrelated))
			requireFrameworkClosure(t, snap, caller, want)
			requireFrameworkClosure(t, snap, terminal, want)
			requireFrameworkClosure(t, snap, unrelated, "")
		})
	}
}

func TestRebuildRelationClosureGuardHeldImport(t *testing.T) {
	selection, err := NewFrameworkSynthesizerSelection(nil)
	require.NoError(t, err)
	for _, retained := range []bool{false, true} {
		name := "held caller only"
		if retained {
			name = "held recorder with retained caller"
		}
		t.Run(name, func(t *testing.T) {
			caller := guardClosureNode("r", "r/app/main.ts", "Use", "typescript", graph.KindFunction)
			file := guardClosureNode("r", caller.FilePath, "main", "typescript", graph.KindFile)
			callee := guardClosureNode("r", "r/lib/fn.ts", "foo", "typescript", graph.KindFunction)
			unrelated := guardClosureNode("r", "r/other.ts", "unused", "typescript", graph.KindFunction)
			held := guardClosureNode("r", "r/ui/Comp.vue", "Comp", "vue", graph.KindFile)
			imp := &graph.Edge{From: held.ID, To: "unresolved::import::./missing", Kind: graph.EdgeImports, FilePath: held.FilePath}
			want := ""
			imported := guardClosureNode("r", "r/lib/index.ts", "index", "typescript", graph.KindFile)
			if retained {
				imp.From, imp.To = file.ID, imported.ID
				want = "vue"
			}
			call := guardClosureCall(caller, "foo", "")
			facts := []store_pebble.ParseFacts{
				rebuildEventFacts(file.FilePath, file.Language, []*graph.Node{file, caller}, call),
				closureFrameworkFacts(callee), closureFrameworkFacts(unrelated), closureFrameworkFacts(imported), closureFrameworkFacts(held, imp),
			}
			for _, includeHeld := range []bool{false, true} {
				native := crossPassNative(facts, includeHeld)
				_, err := New(native).ResolveAllContext(t.Context())
				require.NoError(t, err)
				target := call.To
				if retained && includeHeld {
					target = callee.ID
				}
				crossPassRequireTarget(t, native, caller.ID, graph.EdgeCalls, target)
			}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(selection, nil), facts...)
			requireFrameworkClosure(t, snap, callee, want)
			requireFrameworkClosure(t, snap, unrelated, "")
			if !retained {
				requireFrameworkClosure(t, snap, caller, "")
				requireFrameworkClosure(t, snap, imported, "")
			}
		})
	}
}
