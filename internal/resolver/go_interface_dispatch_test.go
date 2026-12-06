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
			master := resolver.New(g)
			master.SetStampTerminal(true)
			stats := master.ResolveAll()
			for _, name := range []string{"Dispatch", "Worker.Forward"} {
				assertGoDispatchCallTarget(t, g, "pkg/call.go::"+name, "unresolved::*.Run")
			}
			assertGoDispatchCallTarget(t, g, "pkg/call.go::Direct", tc.workerFile+"::Worker.Run")
			assert.GreaterOrEqual(t, stats.Unresolved, 2)

			// Warmup runs the cross-repo resolver over the master's unresolved edges.
			_, err := resolver.NewCrossRepo(g).ResolveAllContext(t.Context())
			require.NoError(t, err)
			assertGoDispatchCallTarget(t, g, "pkg/call.go::Dispatch", "unresolved::*.Run")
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
		{"single-implementation-with-function", `package gp
type Runner interface{ Run() }
type Worker struct{}
func (Worker) Run() {}
func Run() {}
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
