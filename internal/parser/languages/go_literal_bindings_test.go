package languages

import (
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

const literalBindingsSource = `package foo

func Run(items []string) {
	f := func(v int, rest ...string) int {
		x := v; const c = 1; y, _ := v, c; _ = y
		var a, b int
		for i, s := range rest {
			_ = s
			a += i
		}
		for j := 0; j < 2; j++ {
			b += j; if z := j; z > 0 { z := 2; _ = z }
		}
		var val interface{} = x
		switch t := val.(type) {
		case int:
			_ = t
		}
		var k int
		for k = range items {
		}
		g := func(w int) int { y := w; return y }
		return x + a + b + k + g(1)
	}
	_ = f
	pair(func(v int) {}, func(v int) {})
}

func pair(a, b func(int)) {}
`

const literalF = "pkg/foo.go::Run#closure@+2"

// Given a function literal with a plain and a variadic parameter, when the Go
// extractor runs, then each parameter is a KindParam node under the literal's
// closure, linked by param_of with its position, type and variadic flag in
// Meta, and no literal binding has a typed_as edge.
func TestGoLiteralParamsAreParamNodesOfTheirClosure(t *testing.T) {
	fix := runGoExtract(t, literalBindingsSource)
	for id, meta := range map[string]map[string]any{
		literalF + "#param:v":    {"position": 0, "type": "int"},
		literalF + "#param:rest": {"position": 1, "type": "string", "variadic": true},
	} {
		param := fix.nodesByID[id]
		require.NotNil(t, param, id)
		assert.Equal(t, graph.KindParam, param.Kind, id)
		assert.Equal(t, 4, param.StartLine, id)
		assert.Equal(t, meta, param.Meta, id)
		edge := receiverEdge(t, fix, id, graph.EdgeParamOf)
		assert.Equal(t, literalF, edge.To, id)
		assert.Equal(t, 4, edge.Line, id)
	}
	for _, e := range fix.edgesByKind[graph.EdgeTypedAs] {
		assert.NotContains(t, e.From, "#closure@", "a literal binding's type stays in Meta: %+v", e)
	}
}

// Given a function literal that declares locals by short variable
// declaration, a var spec with two names, a := range clause, a for-loop
// initializer, a var with a value and two same-name declarations on one line
// (one node), and that also has a constant, a blank name in a short variable
// declaration, a type switch variable, a range clause that assigns (=) and a
// nested literal, when the Go extractor runs, then each declared local is a
// KindLocal node under the closure, offset from the literal's first line and
// linked by member_of, and the constant, the blank name, the type switch
// variable, the assigning range and the nested literal's bindings get no
// node. No dataflow edge starts or ends at a literal binding.
func TestGoLiteralLocalsAreLocalNodesOfTheirClosure(t *testing.T) {
	fix := runGoExtract(t, literalBindingsSource)
	want := map[string]int{
		literalF + "#local:x@+2":    5,
		literalF + "#local:y@+2":    5,
		literalF + "#local:a@+3":    6,
		literalF + "#local:b@+3":    6,
		literalF + "#local:i@+4":    7,
		literalF + "#local:s@+4":    7,
		literalF + "#local:j@+8":    11,
		literalF + "#local:z@+9":    12,
		literalF + "#local:val@+11": 14,
		literalF + "#local:k@+16":   19,
		literalF + "#local:g@+19":   22,
	}
	got := map[string]int{}
	for _, n := range fix.nodesByKind[graph.KindLocal] {
		if strings.Contains(n.ID, "#closure@") {
			_, dup := got[n.ID]
			assert.False(t, dup, "one node per binding ID: %s", n.ID)
			got[n.ID] = n.StartLine
		}
	}
	assert.Equal(t, want, got)
	for _, id := range []string{literalF + "#local:c@+2", literalF + "#local:_@+2"} {
		assert.Nil(t, fix.nodesByID[id], "no node for %s", id)
	}
	for id := range want {
		assert.Equal(t, literalF, receiverEdge(t, fix, id, graph.EdgeMemberOf).To, id)
	}
	var params []string
	for _, n := range fix.nodesByKind[graph.KindParam] {
		if strings.Contains(n.ID, "#closure@") {
			params = append(params, n.ID)
		}
	}
	sort.Strings(params)
	assert.Equal(t, []string{
		literalF + "#param:rest",
		literalF + "#param:v",
		"pkg/foo.go::Run#closure@+24#1#param:v",
		"pkg/foo.go::Run#closure@+24#2#param:v",
	}, params, "the nested literal's w has no node")
	for _, kind := range []graph.EdgeKind{graph.EdgeValueFlow, graph.EdgeArgOf, graph.EdgeReturnsTo} {
		for _, e := range fix.edgesByKind[kind] {
			assert.NotContains(t, e.From, "#closure@", "%s %+v", kind, e)
			assert.NotContains(t, e.To, "#closure@", "%s %+v", kind, e)
		}
	}
}

// Given two function literals on one line that both name their parameter v,
// when the Go extractor runs, then each v has its own node under its own
// closure, and each closure keeps one param_of edge.
func TestGoSameLineLiteralsKeepDistinctParams(t *testing.T) {
	fix := runGoExtract(t, literalBindingsSource)
	for _, closure := range []string{"pkg/foo.go::Run#closure@+24#1", "pkg/foo.go::Run#closure@+24#2"} {
		require.NotNil(t, fix.nodesByID[closure], closure)
		param := fix.nodesByID[closure+"#param:v"]
		require.NotNil(t, param, closure)
		assert.Equal(t, 26, param.StartLine)
		assert.Equal(t, closure, receiverEdge(t, fix, param.ID, graph.EdgeParamOf).To)
	}
}
