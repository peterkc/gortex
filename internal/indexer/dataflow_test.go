package indexer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// indexAll indexes a single-file Go fixture and runs the global
// resolve + dataflow materialisation pass. Returns the graph for
// assertions.
func indexAll(t *testing.T, src string) graph.Store {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o644))

	g := graph.New()
	idx := newTestIndexer(g)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	idx.ResolveAll()
	return g
}

// findEdges returns all edges matching the predicate.
func findEdges(g graph.Store, kind graph.EdgeKind, match func(*graph.Edge) bool) []*graph.Edge {
	var out []*graph.Edge
	for _, e := range g.AllEdges() {
		if e.Kind != kind {
			continue
		}
		if match(e) {
			out = append(out, e)
		}
	}
	return out
}

// TestMaterializeDataflowParams_ArgOfLifted verifies the post-pass
// rewrites EdgeArgOf targets from the function node to the actual
// param node at the recorded position.
func TestMaterializeDataflowParams_ArgOfLifted(t *testing.T) {
	src := `package main

func Sink(payload string) {}

func Driver(input string) {
	Sink(input)
}
`
	g := indexAll(t, src)

	// Look up the resolved Driver function ID — we only know the
	// suffix, the prefix is whatever IndexDirectory uses.
	driverID := findFuncID(t, g, "Driver")
	sinkID := findFuncID(t, g, "Sink")

	args := findEdges(g, graph.EdgeArgOf, func(e *graph.Edge) bool {
		return e.From == driverID+"#param:input"
	})
	if len(args) == 0 {
		t.Fatalf("no arg_of edges from Driver#param:input; have edges:\n%s", dumpAllEdges(g))
	}
	// The post-pass should have lifted To from sinkID itself to
	// sinkID#param:payload.
	want := sinkID + "#param:payload"
	for _, e := range args {
		if e.To == want {
			return
		}
	}
	t.Fatalf("arg_of not lifted to %q; got: %s", want, dumpEdges(args))
}

// TestMaterializeDataflowParams_ReturnsToLifted verifies the post-pass
// rewrites EdgeReturnsTo From from the placeholder caller ID to
// the resolved callee.
func TestMaterializeDataflowParams_ReturnsToLifted(t *testing.T) {
	src := `package main

func Source() string { return "hi" }

func Driver() {
	v := Source()
	_ = v
}
`
	g := indexAll(t, src)

	driverID := findFuncID(t, g, "Driver")
	sourceID := findFuncID(t, g, "Source")

	rets := findEdges(g, graph.EdgeReturnsTo, func(e *graph.Edge) bool {
		return strings.HasPrefix(e.To, driverID+"#local:v@")
	})
	if len(rets) == 0 {
		t.Fatalf("no returns_to edges; have edges:\n%s", dumpAllEdges(g))
	}
	for _, e := range rets {
		if e.From == sourceID {
			return
		}
	}
	t.Fatalf("returns_to.From not lifted to %q; got: %s", sourceID, dumpEdges(rets))
}

// TestMaterializeDataflowParams_CrossFileBinding asserts dataflow
// edges connect across files: `Driver` (in driver.go) calls
// `Sink` (in sink.go) and the post-pass binds the arg_of edge to
// Sink's param node, even though neither side has the other's
// AST visible at extraction time.
func TestMaterializeDataflowParams_CrossFileBinding(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sink.go"), []byte(`package main

func Sink(payload string) {}
`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "driver.go"), []byte(`package main

func Driver(input string) {
	Sink(input)
}
`), 0o644))

	g := graph.New()
	idx := newTestIndexer(g)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	idx.ResolveAll()

	driverID := findFuncID(t, g, "Driver")
	sinkID := findFuncID(t, g, "Sink")
	want := sinkID + "#param:payload"

	args := findEdges(g, graph.EdgeArgOf, func(e *graph.Edge) bool {
		return e.From == driverID+"#param:input" && e.To == want
	})
	if len(args) == 0 {
		t.Fatalf("missing cross-file arg_of(Driver#param:input → %s); have:\n%s", want, dumpAllEdges(g))
	}
}

// TestMaterializeDataflowParams_NoStrandedPlaceholders asserts the
// post-pass leaves no stranded placeholders for resolvable callees.
func TestMaterializeDataflowParams_NoStrandedPlaceholders(t *testing.T) {
	src := `package main

func A(x int) int { return x }
func B(y int) int { return y }

func Driver(z int) int {
	return A(B(z))
}
`
	g := indexAll(t, src)

	// All arg_of edges that reference resolved callees should have
	// been lifted to a param-node target.
	driverID := findFuncID(t, g, "Driver")
	args := findEdges(g, graph.EdgeArgOf, func(e *graph.Edge) bool {
		return e.From == driverID+"#param:z" || e.From == ""
	})
	for _, e := range args {
		if !strings.Contains(e.To, "#param:") {
			t.Errorf("expected arg_of.To to contain #param:; got %q", e.To)
		}
	}
}

func findFuncID(t *testing.T, g graph.Store, name string) string {
	t.Helper()
	candidates := g.FindNodesByName(name)
	for _, n := range candidates {
		if n.Kind == graph.KindFunction || n.Kind == graph.KindMethod {
			return n.ID
		}
	}
	t.Fatalf("function %q not found", name)
	return ""
}

func dumpAllEdges(g graph.Store) string {
	var b strings.Builder
	for _, e := range g.AllEdges() {
		b.WriteString(string(e.Kind))
		b.WriteString(" ")
		b.WriteString(e.From)
		b.WriteString(" -> ")
		b.WriteString(e.To)
		b.WriteString("\n")
	}
	return b.String()
}

func dumpEdges(edges []*graph.Edge) string {
	var b strings.Builder
	for i, e := range edges {
		if i > 0 {
			b.WriteString(" | ")
		}
		b.WriteString(string(e.Kind))
		b.WriteString(" ")
		b.WriteString(e.From)
		b.WriteString(" -> ")
		b.WriteString(e.To)
	}
	return b.String()
}

func TestMaterializeDataflowParams_ArgOfThroughGoBinding(t *testing.T) {
	const src = `package main
func Pair(x, y string) string { return x + y }
func Alternate(x, y string) string { return y + x }
func Flow(a, b string, unknown func(string, string) string, choose bool) {
	_ = unknown(a, b)
	f := Pair
	_ = f(a, b)
	g := Pair
	if choose { g = Alternate }
	_ = g(a, b)
	go unknown(a, b)
	_ = missing(a, b)
	_ = Pair(a, b)
}
func Shadow(len func([]string) int, xs []string) int { return len(xs) }
func Count(xs []string) int { return 0 }
func LocalShadow(xs []string) int {
	len := Count
	return len(xs)
}
`
	g := indexAll(t, src)
	flow := findFuncID(t, g, "Flow")
	pair := findFuncID(t, g, "Pair")
	for _, tt := range []struct {
		name string
		line int
		want []string
	}{
		{"parameter", 5, nil},
		{"local", 7, nil},
		{"reassigned local", 10, nil},
		{"go statement", 11, nil},
		{"unresolved direct", 12, []string{"unresolved::missing", "unresolved::missing"}},
		{"direct", 13, []string{pair + "#param:x", pair + "#param:y"}},
		{"builtin shadow parameter", 15, nil},
		{"builtin shadow local", 19, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			edges := findEdges(g, graph.EdgeArgOf, func(e *graph.Edge) bool { return e.Line == tt.line })
			var got []string
			if len(tt.want) > 0 {
				got = make([]string, len(tt.want))
			}
			require.Lenf(t, edges, len(got), "%s", dumpEdges(edges))
			for _, e := range edges {
				pos, ok := argPositionFromMeta(e.Meta)
				require.True(t, ok)
				require.GreaterOrEqual(t, pos, 0)
				require.Less(t, pos, len(got))
				require.Empty(t, got[pos], "duplicate position in %s", dumpEdges(edges))
				if len(got) == 2 {
					require.Equal(t, flow+"#param:"+[]string{"a", "b"}[pos], e.From)
				}
				got[pos] = e.To
			}
			require.Equal(t, tt.want, got)
		})
	}
}

func TestMaterializeDataflowParams_ReturnsToWithoutGoCallee(t *testing.T) {
	const src = `package main
func Pair(x, y string) string { return x + y }
func Flow(a, b string, unknown func(string, string) string) string {
	r := unknown(a, b)
	v := missing(a, b)
	x := make([]string, 2)
	s := Pair(a, b)
	_, _ = v, x
	return r + s
}
`
	g := indexAll(t, src)
	flow := findFuncID(t, g, "Flow")
	pair := findFuncID(t, g, "Pair")
	for _, tt := range []struct {
		name string
		line int
		from string
	}{
		{"parameter", 4, ""},
		{"missing", 5, "unresolved::missing"},
		{"make", 6, "builtin::go::make"},
		{"direct", 7, pair},
	} {
		t.Run(tt.name, func(t *testing.T) {
			edges := findEdges(g, graph.EdgeReturnsTo, func(e *graph.Edge) bool { return e.Line == tt.line })
			if tt.from == "" {
				require.Empty(t, edges, "%s must not publish a callee result: %s", tt.name, dumpEdges(edges))
				return
			}
			require.Len(t, edges, 1)
			require.Equal(t, tt.from, edges[0].From)
			if tt.name == "direct" {
				require.Equal(t, flow+"#local:s@+5", edges[0].To)
			}
		})
	}
}

func TestReturnsToUnresolvedSource(t *testing.T) {
	for _, route := range []string{"memory", "shadow", "direct"} {
		t.Run(route, func(t *testing.T) {
			if route == "direct" {
				t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
			}
			var g graph.Store = graph.New()
			if route != "memory" {
				g = newFTSStore(t)
			}
			dir := t.TempDir()
			caller := filepath.Join(dir, "caller.go")
			callee := filepath.Join(dir, "callee.go")
			const src = `package p
func Pair(a, b int) int { return a + b }
func Flow(ext any, a int) {
	r := ext.Unknown(a)
	v := Missing(a)
	x := make([]int, 0)
	s := Pair(a, a)
	_, _, _, _ = r, v, x, s
}
`
			writeFile(t, caller, src)
			idx := newTestIndexer(g)
			defer idx.Close()
			_, err := idx.Index(dir)
			require.NoError(t, err)
			flow := findFuncID(t, g, "Flow")
			pair := findFuncID(t, g, "Pair")
			check := func(t *testing.T, missingSource string) {
				for _, want := range []struct {
					line          int
					local, source string
				}{
					{4, "r", "unresolved::*.Unknown"},
					{5, "v", missingSource},
					{6, "x", "builtin::go::make"},
					{7, "s", pair},
				} {
					rows := findEdges(g, graph.EdgeReturnsTo, func(e *graph.Edge) bool { return e.FilePath == "caller.go" && e.Line == want.line })
					if len(rows) != 1 {
						t.Errorf("line %d: want exactly one return row, got %s", want.line, dumpEdges(rows))
						continue
					}
					if rows[0].From != want.source || !strings.HasPrefix(rows[0].To, flow+"#local:"+want.local+"@") {
						t.Errorf("line %d: want %s -> %s#local:%s, got %s", want.line, want.source, flow, want.local, dumpEdges(rows))
					}
					if strings.HasPrefix(want.source, "unresolved::") && rows[0].Meta["returns_to_caller"] != flow {
						t.Errorf("line %d: caller metadata: %v, want %s", want.line, rows[0].Meta["returns_to_caller"], flow)
					}
				}
			}
			t.Run("cold", func(t *testing.T) { check(t, "unresolved::Missing") })
			t.Run("save", func(t *testing.T) {
				bumpMtime(t, caller, src+"\n// save\n")
				require.NoError(t, idx.IndexFile(caller))
				check(t, "unresolved::Missing")
			})
			t.Run("add", func(t *testing.T) {
				writeFile(t, callee, "package p\nfunc Missing(a int) int { return a }\n")
				_, err := idx.IncrementalReindexPaths(dir, []string{callee})
				require.NoError(t, err)
				check(t, findFuncID(t, g, "Missing"))
			})
			t.Run("remove", func(t *testing.T) {
				require.NoError(t, os.Remove(callee))
				_, err := idx.IncrementalReindexPaths(dir, []string{callee})
				require.NoError(t, err)
				check(t, "unresolved::Missing")
			})
		})
	}
}
