package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/zzet/gortex/internal/graph"
)

// Compare all targets at the site, including read-to-reference promotion.
func checkGoLookup(t *testing.T, g graph.Store, file string, line int, want string, kinds ...graph.EdgeKind) {
	t.Helper()
	var got []string
	for _, e := range g.AllEdges() {
		if e.FilePath != file || e.Line != line {
			continue
		}
		for _, k := range kinds {
			if e.Kind == k {
				got = append(got, string(k)+" "+e.To)
			}
		}
	}
	assert.Equal(t, []string{want}, got, "%s:%d", file, line)
}

func TestGoBareLookupRejectsMethodAcrossKinds(t *testing.T) {
	const file = "p/use.go"
	g := buildMultiLangGraph(t, map[string]string{"p/config.go": "package p\nvar hook func(int)", file: `package p
type Handler struct{}
func (Handler) hook(int) {}
func use(h Handler, x int) {
 hook(x)
 _ = func() { hook(1) }
 h.hook(2)
}
func read(hook string) {
 println(hook)
}`})
	New(g).ResolveAll()
	checkGoLookup(t, g, file, 5, "calls unresolved::hook", graph.EdgeCalls)
	checkGoLookup(t, g, file, 5, "arg_of unresolved::hook", graph.EdgeArgOf)
	checkGoLookup(t, g, file, 10, "reads p/use.go::read#param:hook", graph.EdgeReads, graph.EdgeReferences)
	checkGoLookup(t, g, file, 6, "captures unresolved::hook", graph.EdgeCaptures)
	checkGoLookup(t, g, file, 7, "calls p/use.go::Handler.hook", graph.EdgeCalls)
}

func TestGoBareLookupKeepsPackageFuncOverMethod(t *testing.T) {
	const file = "p/use_test.go"
	g := buildMultiLangGraph(t, map[string]string{"p/helper_test.go": "package p\nfunc helper(int) {}", file: `package p
type H struct{}
func (H) helper(int) {}
func sameFile() {}
func use(x int) {
 helper(x)
 sameFile()
}`})
	New(g).ResolveAll()
	checkGoLookup(t, g, file, 6, "calls p/helper_test.go::helper", graph.EdgeCalls)
	checkGoLookup(t, g, file, 6, "arg_of p/helper_test.go::helper", graph.EdgeArgOf)
	checkGoLookup(t, g, file, 7, "calls p/use_test.go::sameFile", graph.EdgeCalls)
}

func TestGoFirstCallableRejectsInvisibleRepoFunction(t *testing.T) {
	const file = "client/use.go"
	g := buildMultiLangGraph(t, map[string]string{"example.org/other/f.go": "package other\nfunc Hook(int) {}", file: `package client
import _ "example.org/other"
func use(x int) {
 Hook(x)
}`})
	New(g).ResolveAll()
	checkGoLookup(t, g, file, 4, "calls unresolved::Hook", graph.EdgeCalls)
	checkGoLookup(t, g, file, 4, "arg_of unresolved::Hook", graph.EdgeArgOf)
}

func TestGoCallKeepsProvenImportedFunction(t *testing.T) {
	const file = "client/use.go"
	g := buildMultiLangGraph(t, map[string]string{"example.org/other/f.go": "package other\nfunc Hook() {}", "decoy/f.go": "package decoy\nfunc Hook() {}", file: `package client
import imported "example.org/other"
func use() { imported.Hook() }`})
	New(g).ResolveAll()
	checkGoLookup(t, g, file, 3, "calls example.org/other/f.go::Hook", graph.EdgeCalls)
}
