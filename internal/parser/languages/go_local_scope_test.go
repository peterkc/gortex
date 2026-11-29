package languages

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// goLocalScopeSrc pairs package-level declarations with locals of the same
// names. Marker comments name the lines the tests inspect: fn-* on a
// function's first line, decl-* on a declaration, the rest on a read.
const goLocalScopeSrc = `package demo

func helper() int { return 1 }
func run()        {}
func fn()         {}
func sink(...any) {}

type T struct{ F any }

func paramShadows(helper int) { // fn-param
	sink(helper) // param-arg
}

func shortVarReturned() int { // fn-shortvar
	run := 1 // decl-shortvar
	return run // local-return
}

func usedBeforeLocal() { // fn-before
	sink(helper) // before-local
	helper := 2 // decl-before
	sink(helper) // after-local
}

func closureReadsOuter() { // fn-closure
	run := 1 // decl-closure
	f := func() {
		sink(run) // closure-read
	}
	f() // local-func-call
}

func rangeAndTypeSwitch(xs []int, v any) { // fn-range
	for _, run := range xs { // decl-range
		sink(run) // range-arg
	}
	switch helper := v.(type) {
	case int:
		sink(helper) // typeswitch-arg
	}
}

func namedResult() (run int) {
	_ = T{F: run} // named-result-field
	return
}

func callsParam(fn func()) {
	fn() // param-call
}

func callsPackageFunc() {
	fn() // package-call
}

func shadowsParam(run int) { // fn-shadow
	sink(run) // shadow-outer
	if true {
		run := 2 // decl-shadow
		sink(run) // shadow-inner
	}
}

func pass(x int) int { return x }

func reassigned(limit int) { // fn-reassign
	var total int // decl-total
	sink(total) // total-first
	total += 1 // assign-total
	sink(total) // total-after
	total = pass(total) // assign-rhs
	limit = 2 // assign-param
	sink(limit) // param-after
	if true {
		total := 9 // decl-inner
		total = 10 // assign-inner
		sink(total) // inner-read
	}
	sink(total) // after-block
	func() {
		total = 11
	}()
	sink(total) // after-closure
}
`

func goLocalScopeLine(t *testing.T, marker string) int {
	t.Helper()
	for i, line := range strings.Split(goLocalScopeSrc, "\n") {
		if strings.HasSuffix(line, "// "+marker) {
			return i + 1
		}
	}
	t.Fatalf("no line marked %q", marker)
	return 0
}

// goLocalScopeLocalID is the dataflow local ID of the declaration on the
// line marked decl, owned by the function on the line marked fnMarker.
func goLocalScopeLocalID(t *testing.T, owner, fnMarker, name, decl string) string {
	t.Helper()
	offset := goLocalScopeLine(t, decl) - goLocalScopeLine(t, fnMarker) + 1
	return "demo.go::" + owner + "#local:" + name + "@+" + strconv.Itoa(offset)
}

// goLocalScopeEdges extracts goLocalScopeSrc and returns its edges by line.
func goLocalScopeEdges(t *testing.T) map[int][]*graph.Edge {
	t.Helper()
	res, err := NewGoExtractor().Extract("demo.go", []byte(goLocalScopeSrc))
	require.NoError(t, err)
	byLine := map[int][]*graph.Edge{}
	for _, e := range res.Edges {
		byLine[e.Line] = append(byLine[e.Line], e)
	}
	return byLine
}

// goLocalScopeEdge returns the edge of kind to target on the marked line.
func goLocalScopeEdge(t *testing.T, edges map[int][]*graph.Edge, marker string, kind graph.EdgeKind, to string) *graph.Edge {
	t.Helper()
	for _, e := range edges[goLocalScopeLine(t, marker)] {
		if e.Kind == kind && e.To == to {
			return e
		}
	}
	return nil
}

func TestGoLocalScope_LocalReadsBindTheirDeclaration(t *testing.T) {
	edges := goLocalScopeEdges(t)
	for _, tc := range []struct{ marker, name, to string }{
		// 1. a parameter shadows a package func
		{"param-arg", "helper", "demo.go::paramShadows#param:helper"},
		// 2. a := local returned
		{"local-return", "run", goLocalScopeLocalID(t, "shortVarReturned", "fn-shortvar", "run", "decl-shortvar")},
		// 3. read after the local :=
		{"after-local", "helper", goLocalScopeLocalID(t, "usedBeforeLocal", "fn-before", "helper", "decl-before")},
		// 4. a closure reads the outer local
		{"closure-read", "run", goLocalScopeLocalID(t, "closureReadsOuter", "fn-closure", "run", "decl-closure")},
		// 5. a range variable
		{"range-arg", "run", goLocalScopeLocalID(t, "rangeAndTypeSwitch", "fn-range", "run", "decl-range")},
		// shadowing: the outer read binds the param, the inner read the local
		{"shadow-outer", "run", "demo.go::shadowsParam#param:run"},
		{"shadow-inner", "run", goLocalScopeLocalID(t, "shadowsParam", "fn-shadow", "run", "decl-shadow")},
	} {
		assert.NotNil(t, goLocalScopeEdge(t, edges, tc.marker, graph.EdgeReads, tc.to), "%s: reads %s", tc.marker, tc.to)
		assert.Nil(t, goLocalScopeEdge(t, edges, tc.marker, graph.EdgeReads, "unresolved::"+tc.name), "%s: unresolved read left", tc.marker)
	}
}

// A local with no node of its own keeps the unresolved read, marked as a
// fallback: 5. a type-switch binding and 6. a named result (neither the
// dataflow pass nor the parameter pass emits a node for them).
func TestGoLocalScope_LocalWithoutNodeKeepsUnresolvedRead(t *testing.T) {
	edges := goLocalScopeEdges(t)
	for _, tc := range []struct{ marker, name, meta string }{
		{"typeswitch-arg", "helper", "fallback:no_node:type_switch"},
		{"named-result-field", "run", "fallback:no_node:result"},
	} {
		e := goLocalScopeEdge(t, edges, tc.marker, graph.EdgeReads, "unresolved::"+tc.name)
		if assert.NotNil(t, e, tc.marker) {
			assert.Equal(t, tc.meta, e.Meta["local_scope"], tc.marker)
		}
	}
}

func TestGoLocalScope_LocalCallsEmitNoEdge(t *testing.T) {
	edges := goLocalScopeEdges(t)
	// 4. a call of the local closure; 7. a call of a func-valued parameter
	assert.Nil(t, goLocalScopeEdge(t, edges, "local-func-call", graph.EdgeCalls, "unresolved::f"))
	assert.Nil(t, goLocalScopeEdge(t, edges, "param-call", graph.EdgeCalls, "unresolved::fn"))
}

func TestGoLocalScope_PackageLevelNamesKeepTheirEdge(t *testing.T) {
	edges := goLocalScopeEdges(t)
	// 3. read before the local := names the package func
	assert.NotNil(t, goLocalScopeEdge(t, edges, "before-local", graph.EdgeReads, "unresolved::helper"))
	// 7. no local fn: the package func
	assert.NotNil(t, goLocalScopeEdge(t, edges, "package-call", graph.EdgeCalls, "unresolved::fn"))
	// control: the package func sink is still called
	assert.NotNil(t, goLocalScopeEdge(t, edges, "param-arg", graph.EdgeCalls, "unresolved::sink"))
}

// A read binds the dataflow node of the latest plain assignment to its own
// declaration that ends before the read (the dataflow pass's convention),
// else the declaration's node.
func TestGoLocalScope_ReadsBindTheReachingAssignment(t *testing.T) {
	edges := goLocalScopeEdges(t)
	local := func(decl string) string {
		return goLocalScopeLocalID(t, "reassigned", "fn-reassign", "total", decl)
	}
	for _, tc := range []struct{ marker, name, to string }{
		// before any assignment: the zero-value declaration
		{"total-first", "total", local("decl-total")},
		// after a compound assignment: its node
		{"total-after", "total", local("assign-total")},
		// a read on the right of an assignment: the binding before it
		{"assign-rhs", "total", local("assign-total")},
		// a reassigned parameter: the assignment's local node
		{"param-after", "limit", goLocalScopeLocalID(t, "reassigned", "fn-reassign", "limit", "assign-param")},
		// an inner shadow's own assignment
		{"inner-read", "total", local("assign-inner")},
		// after the block: the outer variable's latest assignment, not the shadow's
		{"after-block", "total", local("assign-rhs")},
		// an assignment inside a closure has no node; the earlier one stays
		{"after-closure", "total", local("assign-rhs")},
	} {
		assert.NotNil(t, goLocalScopeEdge(t, edges, tc.marker, graph.EdgeReads, tc.to), "%s: reads %s", tc.marker, tc.to)
		assert.Nil(t, goLocalScopeEdge(t, edges, tc.marker, graph.EdgeReads, "unresolved::"+tc.name), "%s: unresolved read left", tc.marker)
	}
}
