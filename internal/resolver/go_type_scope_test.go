package resolver

import (
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"strings"
	"testing"
)

func TestGoBareTypePackageScope(t *testing.T) {
	const sites = `type Embed struct{ Thing }
 type Derived Thing
 func Use(x Thing) Thing {
   _ = Thing{}
   var m map[string]Thing
   _ = m
   _ = func() { _ = Foreign }
   return x
 }`
	for _, tc := range []struct {
		name, caller, imports, declarations string
		want                                string
	}{
		{"foreign only", "package p", "", "", "unresolved::"},
		{"same package", "package p", "", "package p\ntype Thing struct{}\nfunc Foreign() {}", "p/decl.go::"},
		{"external test package", "package p_test", "", "package p\ntype Thing struct{}\nfunc Foreign() {}", "unresolved::"},
		{"qualified legacy", "package p", `import item "example.org/a"`, "", "a/decl.go::"},
		{"dot legacy", "package p", `import . "example.org/a"`, "", "a/decl.go::"},
	} {
		for _, reverse := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/forward", true: "/reverse"}[reverse], func(t *testing.T) {
				g := graph.New()
				add := func(path, src string) {
					e, err := languages.NewGoExtractor().Extract(path, []byte(src))
					require.NoError(t, err)
					defer e.ReleaseTree()
					for _, n := range e.Nodes {
						g.AddNode(n)
					}
					for _, ed := range e.Edges {
						g.AddEdge(ed)
					}
				}
				candidates := []string{"a/decl.go", "z/decl.go"}
				if reverse {
					candidates[0], candidates[1] = candidates[1], candidates[0]
				}
				for _, f := range candidates {
					add(f, "package item\ntype Thing struct{}\nfunc Foreign() {}")
				}
				if tc.declarations != "" {
					add("p/decl.go", tc.declarations)
				}
				body := sites
				if tc.name == "qualified legacy" {
					body = strings.ReplaceAll(body, "Thing", "item.Thing")
					body = strings.ReplaceAll(body, "Foreign", "item.Foreign")
				}
				caller := "p/use.go"
				if tc.name == "external test package" {
					caller = "p/use_test.go"
				}
				add(caller, tc.caller+"\n"+tc.imports+"\n"+body)
				New(g).ResolveAll()
				counts := map[graph.EdgeKind]int{}
				for _, e := range g.AllEdges() {
					if e.FilePath != caller {
						continue
					}
					switch e.Kind {
					case graph.EdgeComposes, graph.EdgeExtends, graph.EdgeReturns, graph.EdgeTypedAs, graph.EdgeInstantiates, graph.EdgeReferences, graph.EdgeCaptures:
					default:
						continue
					}
					if !strings.HasSuffix(e.To, "Thing") && (e.Kind != graph.EdgeCaptures || !strings.HasSuffix(e.To, "Foreign")) {
						continue
					}
					if (tc.name == "dot legacy" || tc.name == "qualified legacy") && e.Kind == graph.EdgeReferences && e.Meta["ref_context"] != "generic_arg" {
						continue
					}
					name := "Thing"
					if e.Kind == graph.EdgeCaptures {
						name = "Foreign"
					}
					if e.Kind == graph.EdgeCaptures && tc.name == "qualified legacy" {
						continue
					}
					counts[e.Kind]++
					if e.To != tc.want+name {
						t.Errorf("%s at line %d: got %s want %s", e.Kind, e.Line, e.To, tc.want+name)
					}
				}
				for _, kind := range []graph.EdgeKind{graph.EdgeComposes, graph.EdgeExtends, graph.EdgeReturns, graph.EdgeTypedAs, graph.EdgeInstantiates, graph.EdgeReferences, graph.EdgeCaptures} {
					if kind == graph.EdgeCaptures && tc.name == "qualified legacy" {
						continue
					}
					require.Positive(t, counts[kind], "missing %s", kind)
				}
			})
		}
	}
}
