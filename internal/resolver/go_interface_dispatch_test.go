package resolver_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
)

func TestGoInterfaceDispatch(t *testing.T) {
	for _, tc := range []struct {
		name, workerFile, otherFile string
	}{
		{"worker-first", "pkg/a.go", "pkg/z.go"},
		{"other-first", "pkg/z.go", "pkg/a.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			for _, f := range []struct{ path, source string }{
				{"pkg/call.go", `package gp
type Runner interface{ Run() }
func Dispatch(r Runner) { r.Run() }
func Direct(w Worker) { w.Run() }
func (Worker) Forward(r Runner) { r.Run() }
`},
				{tc.workerFile, `package gp
type Worker struct{}
func (Worker) Run() {}
`},
				{tc.otherFile, `package gp
type Other struct{}
func (Other) Run() {}
`},
			} {
				result, err := languages.NewGoExtractor().Extract(f.path, []byte(f.source))
				require.NoError(t, err)
				if result.Tree != nil {
					defer result.Tree.Close()
				}
				g.AddBatch(result.Nodes, result.Edges)
			}
			// Go interfaces expose method names in Meta, not separate method nodes.
			require.NotNil(t, g.GetNode("pkg/call.go::Runner"))
			require.Nil(t, g.GetNode("pkg/call.go::Runner.Run"))
			stats := resolver.New(g).ResolveAll()
			for _, name := range []string{"Dispatch", "Worker.Forward"} {
				assertGoDispatchCallTarget(t, g, "pkg/call.go::"+name, "unresolved::*.Run")
			}
			assertGoDispatchCallTarget(t, g, "pkg/call.go::Direct", tc.workerFile+"::Worker.Run")
			assert.GreaterOrEqual(t, stats.Unresolved, 2)
		})
	}
}

func TestGoInterfaceDispatchControls(t *testing.T) {
	for _, tc := range []struct {
		name, source, foreign, want string
	}{
		{"single-implementation", `package gp
type Runner interface{ Run() }
type Worker struct{}
func (Worker) Run() {}
func Dispatch(r Runner) { r.Run() }
`, "", "pkg/call.go::Worker.Run"},
		{"promoted", `package gp
type Base struct{}
func (Base) Promoted() {}
type Outer struct{ Base }
func Dispatch(o Outer) { o.Promoted() }
`, "", "pkg/call.go::Base.Promoted"},
		{"foreign-interface", `package gp
type Base struct{}
func (Base) Run() {}
type Runner struct{ Base }
type Other struct{}
func (Other) Run() {}
func Dispatch(r Runner) { r.Run() }
`, "package foreign; type Runner interface{ Run() }", "pkg/call.go::Base.Run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			for path, source := range map[string]string{"pkg/call.go": tc.source, "other/types.go": tc.foreign} {
				if source == "" {
					continue
				}
				result, err := languages.NewGoExtractor().Extract(path, []byte(source))
				require.NoError(t, err)
				if result.Tree != nil {
					defer result.Tree.Close()
				}
				g.AddBatch(result.Nodes, result.Edges)
			}
			resolver.New(g).ResolveAll()
			edge := assertGoDispatchCallTarget(t, g, "pkg/call.go::Dispatch", tc.want)
			assert.Nil(t, edge.Meta["dispatch"], "a same-name interface in another package is not receiver evidence")
		})
	}
}

func assertGoDispatchCallTarget(t *testing.T, g *graph.Graph, caller, want string) *graph.Edge {
	t.Helper()
	var calls []*graph.Edge
	for _, edge := range g.GetOutEdges(caller) {
		if edge.Kind == graph.EdgeCalls {
			calls = append(calls, edge)
		}
	}
	require.Len(t, calls, 1, caller)
	assert.Equal(t, want, calls[0].To, caller)
	return calls[0]
}

func TestGoImportedInterfaceDispatch(t *testing.T) {
	for _, tc := range []struct {
		name, imported, qualifier, typ, method, want string
	}{
		{"interface", `"example.test/project/item"`, "item", "Runner", "Run", "unresolved::*.Run"},
		{"alias", `alias "example.test/project/item"`, "alias", "Runner", "Run", "unresolved::*.Run"},
		{"concrete", `"example.test/project/item"`, "item", "Worker", "Run", "item/types.go::Worker.Run"},
		{"external", `"io"`, "io", "Reader", "Read", "unresolved::*.Read"},
	} {
		for _, reverse := range []bool{false, true} {
			order := "forward"
			if reverse {
				order = "reverse"
			}
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				g := graph.New()
				args := ""
				if tc.method == "Read" {
					args = "nil"
				}
				files := []struct{ path, source string }{
					{"caller/call.go", "package caller; import " + tc.imported + "; func Dispatch(r " + tc.qualifier + "." + tc.typ + ") { r." + tc.method + "(" + args + ") }"},
					{"item/types.go", `package item
 type Runner interface { Run() }
 type Worker struct{}
 func (Worker) Run() {}
 func (Worker) Read([]byte) (int, error) { return 0, nil }
`},
					{"caller/other.go", `package caller
 type Other struct{}
 func (Other) Run() {}
 func (Other) Read([]byte) (int, error) { return 0, nil }
`},
				}
				if reverse {
					files[1], files[2] = files[2], files[1]
				}
				for _, f := range files {
					result, err := languages.NewGoExtractor().Extract(f.path, []byte(f.source))
					require.NoError(t, err)
					g.AddBatch(result.Nodes, result.Edges)
					result.ReleaseTree()
				}
				r := resolver.New(g)
				r.SetGoModules(map[string]string{"": "example.test/project"})
				r.ResolveAll()
				edge := assertGoDispatchCallTarget(t, g, "caller/call.go::Dispatch", tc.want)
				assert.Equal(t, tc.typ, edge.Meta["receiver_type"])
				assert.Equal(t, tc.qualifier, edge.Meta["receiver_type_qualifier"])
			})
		}
	}
}

func TestGoReceiverTypeQualifier(t *testing.T) {
	result, err := languages.NewGoExtractor().Extract("caller.go", []byte(`package caller
import item "example.test/project/item"
var global item.Runner
func FromGlobal() { global.Run() }
func FromParam(r item.Runner) { r.Run() }
func FromPointer(r *item.Worker) { r.Run() }
type Local struct{}
func (Local) ViaMethod(r item.Runner) { r.Run() }
func Bare(r Local) { r.Run() }
`))
	require.NoError(t, err)
	defer result.ReleaseTree()
	g := graph.New()
	g.AddBatch(result.Nodes, result.Edges)
	for _, tc := range []struct{ caller, typ, qualifier string }{
		{"FromGlobal", "Runner", "item"},
		{"FromParam", "Runner", "item"},
		{"FromPointer", "Worker", "item"},
		{"Local.ViaMethod", "Runner", "item"},
		{"Bare", "Local", ""},
	} {
		edge := assertGoDispatchCallTarget(t, g, "caller.go::"+tc.caller, "unresolved::*.Run")
		assert.Equal(t, tc.typ, edge.Meta["receiver_type"], tc.caller)
		qualifier, _ := edge.Meta["receiver_type_qualifier"].(string)
		assert.Equal(t, tc.qualifier, qualifier, tc.caller)
	}
}
