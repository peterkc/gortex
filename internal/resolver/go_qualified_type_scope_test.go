package resolver

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestGoQualifiedTypePackageScope(t *testing.T) {
	for _, tc := range []struct {
		name, importSpec, qualifier, realDir, pkg, typeName, want string
	}{
		{"plain", `"example.test/p/real/item"`, "item", "real/item", "item", "Thing", "real/item/decl.go::Thing"},
		{"alias", `alias "example.test/p/real/item"`, "alias", "real/item", "item", "Thing", "real/item/decl.go::Thing"},
		{"package clause", `"example.test/p/real/item/v2"`, "item", "real/item/v2", "item", "Thing", "real/item/v2/decl.go::Thing"},
		{"wrong package clause", `"example.test/p/real/item"`, "absent", "real/item", "item", "Thing", "unresolved::Thing"},
		{"missing import", `"example.test/p/other/item"`, "item", "real/item", "item", "Thing", "unresolved::Thing"},
		{"renamed import", `alias "example.test/p/real/item"`, "item", "real/item", "item", "Thing", "unresolved::Thing"},
		{"external time", `"time"`, "time", "", "time", "Duration", "unresolved::Duration"},
		{"vendored yaml", `"gopkg.in/yaml.v3"`, "yaml", "vendor/gopkg.in/yaml.v3", "yaml", "Node", "vendor/gopkg.in/yaml.v3/decl.go::Node"},
		{"external yaml", `"gopkg.in/yaml.v3"`, "yaml", "", "yaml", "Node", "unresolved::Node"},
	} {
		for _, reverse := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/forward", true: "/reverse"}[reverse], func(t *testing.T) {
				g := graph.New()
				add := func(path, src string) {
					result, err := languages.NewGoExtractor().Extract(path, []byte(src))
					require.NoError(t, err)
					defer result.ReleaseTree()
					for _, n := range result.Nodes {
						g.AddNode(n)
					}
					for _, e := range result.Edges {
						g.AddEdge(e)
					}
				}
				paths := []string{"decoy/item/decl.go"}
				if tc.name == "external time" {
					paths = append(paths, "time/decl.go")
				}
				if tc.realDir != "" {
					paths = append(paths, tc.realDir+"/decl.go")
				}
				if reverse {
					slices.Reverse(paths)
				}
				for _, path := range paths {
					add(path, "package "+tc.pkg+"\ntype "+tc.typeName+" struct{}")
				}
				if tc.realDir != "" {
					add(tc.realDir+"/a_test.go", "package "+tc.pkg+"_test\ntype "+tc.typeName+" struct{}")
				}
				const body = `
 type Embed struct{ Q.Thing }
 type Derived Q.Thing
 func Use(x Q.Thing) Q.Thing {
   _ = Q.Thing{}
   var m map[string]Q.Thing
   _ = m
   return x
 }`
				add("caller/use.go", "package caller\nimport "+tc.importSpec+strings.ReplaceAll(strings.ReplaceAll(body, "Q.", tc.qualifier+"."), "Thing", tc.typeName))
				r := New(g)
				r.SetGoModules(map[string]string{"": "example.test/p"})
				r.ResolveAll()
				counts := map[graph.EdgeKind]int{}
				for _, e := range g.AllEdges() {
					if e.FilePath != "caller/use.go" || e.Meta[graph.MetaGoTypeQualifier] != tc.qualifier {
						continue
					}
					counts[e.Kind]++
					if e.To != tc.want {
						t.Errorf("%s at line %d: got %s want %s", e.Kind, e.Line, e.To, tc.want)
					}
				}
				for _, kind := range []graph.EdgeKind{graph.EdgeComposes, graph.EdgeExtends, graph.EdgeReturns, graph.EdgeTypedAs, graph.EdgeInstantiates, graph.EdgeReferences} {
					require.Positive(t, counts[kind], "missing %s", kind)
				}
			})
		}
	}
}
