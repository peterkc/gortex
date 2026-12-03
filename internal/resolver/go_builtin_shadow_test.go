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
		{"LocalShadow", "p2/target.go::Count"},
		{"Builtin", "builtin::go::len"},
		{"Later", "builtin::go::len"},
		{"Sibling", "builtin::go::len"},
		{"Reassigned", ""},
		{"Append", ""},
		{"Nested", "p2/target.go::Count"},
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

func TestResolveGoBuiltinAliasRequiresPackageFunction(t *testing.T) {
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
			New(g).ResolveAll()
			target := goBuiltinShadowTestCall(t, g, "p2/flow.go::Run")
			require.True(t, graph.IsUnresolvedTarget(target), "per-repo: got %s, want unresolved", target)
			NewCrossRepo(g).ResolveAll()
			target = goBuiltinShadowTestCall(t, g, "p2/flow.go::Run")
			require.True(t, graph.IsUnresolvedTarget(target), "cross-repo: got %s, want unresolved", target)
		})
	}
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
