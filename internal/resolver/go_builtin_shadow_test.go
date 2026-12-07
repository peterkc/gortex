package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestResolveGoBuiltinCallShadowing(t *testing.T) {
	const source = `package p2
func Shadow(len func([]string) int, xs []string) int { return len(xs) }
func LocalShadow(xs []string) int {
	len := Count
	return len(xs)
}
func Builtin(xs []string) int { return len(xs) }
func Later(xs []string) int {
	n := len(xs)
	len := Count
	_ = len
	return n
}
func Sibling(xs []string) int {
	{ len := Count; _ = len }
	return len(xs)
}
func Reassigned(xs []string) int {
	len := Count
	len = Other
	return len(xs)
}
func Append(append func([]string, string) []string, xs []string) []string {
	return append(xs, "x")
}
func Nested(xs []string) int {
	len := Count
	{ return len(xs) }
}
func RHSShadowed(Count func([]string) int, xs []string) int {
	len := Count
	return len(xs)
}
func NonShort(xs []string) int {
	var len = Count
	return len(xs)
}
func CaseScope(xs []string) int {
	switch len := Count; {
	default: return len(xs)
	}
}
func Addr(xs []string) int {
	len := Count
	*(&len) = Other
	return len(xs)
}
type Len func([]string) int
func (len Len) Receiver(xs []string) int { return len(xs) }
`
	g := buildMultiLangGraph(t, map[string]string{
		"p2/flow.go": source,
		"p2/target.go": `package p2
func Count(xs []string) int { return 1 }
func Other(xs []string) int { return 2 }`,
		"other/target.go": `package other
func Count(xs []string) int { return 3 }`,
	})
	New(g).ResolveAll()
	for _, tc := range []struct{ caller, target string }{
		{"Shadow", ""},
		{"LocalShadow", "unresolved::go-local::len"},
		{"Builtin", "builtin::go::len"},
		{"Later", "builtin::go::len"},
		{"Sibling", "builtin::go::len"},
		{"Reassigned", ""},
		{"Append", ""},
		{"Nested", "unresolved::go-local::len"},
		{"RHSShadowed", ""},
		{"NonShort", ""},
		{"CaseScope", ""},
		{"Addr", ""},
		{"Len.Receiver", ""},
	} {
		t.Run(tc.caller, func(t *testing.T) {
			target := goBuiltinShadowTestCall(t, g, "p2/flow.go::"+tc.caller)
			if tc.target == "" {
				require.True(t, graph.IsUnresolvedTarget(target), "got %s, want unresolved", target)
			} else {
				require.Equal(t, tc.target, target)
			}
		})
	}
}

func TestResolveGoBuiltinPackageShadowParity(t *testing.T) {
	for _, tc := range []struct{ name, decl, target string }{
		{"func", "func len([]string) int { return 1 }", "p2/target.go::len"},
		// Native has no function-value binding for this package variable.
		{"var", "var len = func([]string) int { return 1 }", "builtin::go::len"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := buildMultiLangGraph(t, map[string]string{
				"p2/flow.go":   "package p2\nfunc Run(xs []string) int { return len(xs) }",
				"p2/target.go": "package p2\n" + tc.decl,
			})
			New(g).ResolveAll()
			require.Equal(t, tc.target, goBuiltinShadowTestCall(t, g, "p2/flow.go::Run"))
		})
	}
}

func TestGoLocalCallAliasStaysUnresolved(t *testing.T) {
	for _, tc := range []struct{ name, path, decl string }{
		{"other_package", "p2/target.go", "package decoy\nfunc Count(xs []string) int { return 1 }"},
		{"other_dir", "decoy/target.go", "package p2\nfunc Count(xs []string) int { return 1 }"},
		{"test_file", "p2/target_test.go", "package p2\nfunc Count(xs []string) int { return 1 }"},
		{"package_variable", "p2/target.go", "package p2\nvar Count = func(xs []string) int { return 1 }"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := buildMultiLangGraph(t, map[string]string{
				"p2/flow.go": "package p2\nfunc Run(xs []string) int { len := Count; return len(xs) }",
				tc.path:      tc.decl,
			})
			check := func() {
				t.Helper()
				const stub = "unresolved::go-local::len"
				require.Equal(t, []string{"p2/flow.go::Run#local:len@+1"}, goLocalCallArgTargets(g, "p2/flow.go::Run#param:xs"))
				require.Equal(t, stub, goBuiltinShadowTestCall(t, g, "p2/flow.go::Run"))
			}
			New(g).ResolveAll()
			check()
			NewCrossRepo(g).ResolveAll()
			check()
		})
	}
}

func TestGoLocalCallArgOfBindsInScope(t *testing.T) {
	g := buildMultiLangGraph(t, map[string]string{"p/use.go": `package p
func Other(string) {}
func Walk(fn func(string), s string) { fn(s) }
func Alias(s string) { f := Other; f(s) }
func Go(fn func(string), s string) { go fn(s) }`})
	New(g).ResolveAll()
	for _, tc := range []struct{ owner, binding string }{
		{"Walk", "#param:fn"},
		{"Alias", "#local:f@+1"},
		{"Go", "#param:fn"},
	} {
		t.Run(tc.owner, func(t *testing.T) {
			owner := "p/use.go::" + tc.owner
			require.Equal(t, []string{owner + tc.binding}, goLocalCallArgTargets(g, owner+"#param:s"))
		})
	}
}

func goLocalCallArgTargets(g graph.Store, from string) []string {
	var args []string
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == graph.EdgeArgOf {
			args = append(args, e.To)
		}
	}
	return args
}

func TestGoParamCallDoesNotBindShadowedPackageFunc(t *testing.T) {
	checkGoCallSite(t, "func Use(hook func()) { hook() }", 2, "unresolved::go-local::hook")
}

func TestGoLocalCallDoesNotBindPackageFunc(t *testing.T) {
	checkGoCallSite(t, `import "context"
func Use(ctx context.Context) {
	_, cancel := context.WithCancel(ctx)
	defer cancel()
}`, 5, "unresolved::go-local::cancel")
}

func TestGoLocalCallAliasDoesNotBindTarget(t *testing.T) {
	checkGoCallSite(t, "func Use() { hook := Target; hook() }", 2, "unresolved::go-local::hook")
}

func TestGoLocalCallLexicalScope(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"closure", "hook := func() {}; return func() { hook() }", "unresolved::go-local::hook"},
		{"package", "hook(); return nil", "p/decl.go::hook"},
		{"later", "hook(); hook := func() {}; return hook", "p/decl.go::hook"},
		{"sibling", "{ hook := func() {}; _ = hook }; hook(); return nil", "p/decl.go::hook"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkGoCallSite(t, "func Use() func() { "+tc.body+" }", 2, tc.want)
		})
	}
}

func TestGoLocalCallSpawns(t *testing.T) {
	for _, tc := range []struct{ name, use, stub string }{
		{"parameter", "func Use(hook func()) { go hook() }", "unresolved::go-local::hook"},
		{"alias", "func Use() { f := cancel; go f() }", "unresolved::go-local::f"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkGoCallSite(t, tc.use, 2, tc.stub, graph.EdgeSpawns)
		})
	}
}

func checkGoCallSite(t *testing.T, use string, line int, want string, extra ...graph.EdgeKind) {
	t.Helper()
	g := buildMultiLangGraph(t, map[string]string{
		"p/use.go":  "package p\n" + use,
		"p/decl.go": "package p\nfunc hook() {}\nfunc cancel() {}\nfunc Target() {}\nfunc f() {}",
	})
	check := func(stage string) {
		t.Helper()
		for _, kind := range append(extra, graph.EdgeCalls) {
			var targets []string
			for e := range g.EdgesByKind(kind) {
				if e.FilePath == "p/use.go" && e.Line == line {
					targets = append(targets, e.To)
					if kind == graph.EdgeSpawns {
						require.Equal(t, true, e.Meta[graph.MetaGoBareLookup], stage)
						require.Equal(t, true, e.Meta[graph.MetaGoLocalCallAlias], stage)
					}
				}
			}
			require.Equal(t, []string{want}, targets, "%s %s", stage, kind)
		}
	}
	New(g).ResolveAll()
	check("per-repo")
	NewCrossRepo(g).ResolveAll()
	check("cross-repo")
}

func goBuiltinShadowTestCall(t *testing.T, g graph.Store, owner string) string {
	t.Helper()
	var targets []string
	for _, e := range g.GetOutEdges(owner) {
		if e.Kind == graph.EdgeCalls {
			targets = append(targets, e.To)
		}
	}
	require.Len(t, targets, 1, "call targets of %s", owner)
	return targets[0]
}
