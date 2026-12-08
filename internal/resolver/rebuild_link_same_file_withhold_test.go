package resolver

import (
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildJSTSBareNamesWithholdSameFileMethods(t *testing.T) {
	const file, pending = "src/use.ts", "unresolved::work"
	t.Run("call_through_parameter", func(t *testing.T) {
		facts := rebuildWithholdTSFacts(t, file, `export class Other { work() {} }
const work = 1;
export function Caller(work: () => void) {
  work();
}`)
		checkRebuildWithhold(t, []store_pebble.ParseFacts{facts}, []rebuildWithholdSite{{file + "::Caller", 4, pending, graph.EdgeCalls}}, false)
	})
	t.Run("bare_read_and_reindex", func(t *testing.T) {
		method := rebuildWithholdNode(file+"::Other.work", "work", file, "typescript", graph.KindMethod)
		read := &graph.Edge{From: file, To: pending, Kind: graph.EdgeReads, FilePath: file, Line: 2}
		member := &graph.Edge{From: file, To: pending, Kind: graph.EdgeCalls, FilePath: file, Line: 3, Meta: map[string]any{"member_call": true}}
		facts := rebuildWithholdFile(file, "typescript", []*graph.Node{method}, read, member)
		checkRebuildWithhold(t, []store_pebble.ParseFacts{facts}, []rebuildWithholdSite{{file, 2, pending, graph.EdgeReads}, {file, 3, method.ID, graph.EdgeCalls}}, true)
	})
	t.Run("javascript_argument", func(t *testing.T) {
		const file = "src/use.js"
		method := rebuildWithholdNode(file+"::Other.work", "work", file, "javascript", graph.KindMethod)
		arg := &graph.Edge{From: file, To: pending, Kind: graph.EdgeArgOf, FilePath: file, Line: 2}
		facts := rebuildWithholdFile(file, "javascript", []*graph.Node{method}, arg)
		checkRebuildWithhold(t, []store_pebble.ParseFacts{facts}, []rebuildWithholdSite{{file, 2, pending, graph.EdgeArgOf}}, false)
	})
	t.Run("go_method_unchanged", func(t *testing.T) {
		const file = "src/use.go"
		method := rebuildWithholdNode(file+"::Other.work", "work", file, "go", graph.KindMethod)
		call := &graph.Edge{From: file, To: pending, Kind: graph.EdgeCalls, FilePath: file, Line: 2}
		facts := rebuildWithholdFile(file, "go", []*graph.Node{method}, call)
		checkRebuildWithhold(t, []store_pebble.ParseFacts{facts}, []rebuildWithholdSite{{file, 2, method.ID, graph.EdgeCalls}}, false)
	})
}

func TestRebuildJSTSBareNamesKeepSameFileFunctions(t *testing.T) {
	const file = "src/use.ts"
	for _, tc := range []struct {
		name, source, from string
		line               int
	}{
		{"local_function", "export {};\nfunction work() {}\nwork();", file, 3},
		{"arrow_callable", "export {};\nconst work = () => {};\nwork();", file, 3},
		{"script_function", "function work() {}\nwork();", file, 2},
		{"method_and_function", "export class Other { work() {} }\nfunction work() {}\nwork();", file, 3},
		{"parameter_in_other_function", "export function work() {}\nexport function Other(work: () => void) {}\nexport function Caller() {\n  work();\n}", file + "::Caller", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts := rebuildWithholdTSFacts(t, file, tc.source)
			checkRebuildWithhold(t, []store_pebble.ParseFacts{facts}, []rebuildWithholdSite{{tc.from, tc.line, file + "::work", graph.EdgeCalls}}, false)
		})
	}
}

func TestRebuildJSTSBareNamesWithholdParameterCalls(t *testing.T) {
	const file = "src/use.ts"
	for _, tc := range []struct{ name, prefix string }{
		{"parameter_shadows_function", "export function work() {}\n"},
		{"parameter_shadows_function_with_method", "export class Other { work() {} }\nexport function work() {}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts := rebuildWithholdTSFacts(t, file, tc.prefix+`export function Caller(work: () => void) {
  work();
}`)
			checkRebuildWithhold(t, []store_pebble.ParseFacts{facts}, []rebuildWithholdSite{{file + "::Caller", strings.Count(tc.prefix, "\n") + 2, "unresolved::work", graph.EdgeCalls}}, true)
		})
	}
}
