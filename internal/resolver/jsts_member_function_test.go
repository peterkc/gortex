package resolver

import (
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestJSTSMemberFunctionNeedsReceiverEvidence(t *testing.T) {
	for _, ext := range []string{".js", ".ts", ".xsjs"} {
		for _, names := range [][2]string{{"decoy", "real"}, {"zdecoy", "areal"}} {
			t.Run(ext+"/"+names[0], func(t *testing.T) {
				caller := "caller" + ext
				real := names[1] + ".js"
				decoy := names[0] + ".js"
				g := buildGraphFromSources(t, map[string]string{
					caller: `function realJob() { return 0; }
export function direct() { return realJob(); }
export function dynamic(receiver) { return receiver.work(); }
export function probable(xs) { return xs.slice(0); }
export function local() { const receiver = { work: realJob }; return receiver.work(); }
export function changed(receiver, alternative) { let value = receiver; value = alternative; return value.work(); }
`,
					real:  `export function work() { return 2; }`,
					decoy: `export function work() { return 4; }`,
				})
				New(g).ResolveAll()
				if got := callEdgeTo(g, caller+"::direct", 2); got != caller+"::realJob" {
					t.Errorf("bare call got %s, want %s::realJob", got, caller)
				}
				for _, site := range []struct {
					name string
					line int
				}{{"dynamic", 3}, {"local", 5}, {"changed", 6}} {
					assertMemberFunctionTarget(t, g, caller+"::"+site.name, site.line, "unresolved::*.work")
				}
			})
		}
	}
}

func TestJSTSMemberFunctionControls(t *testing.T) {
	for _, tc := range []struct {
		name, ext, caller, want string
		line                    int
	}{
		// Follow-up: recover verified module exports and same-file property aliases.
		{"namespace", ".js", `import * as d from './real';
export function run() { return d.work(); }`, "unresolved::*.work", 2},
		{"namespace shadow", ".js", `import * as d from './decoy.js';
export function run(d) { return d.work(); }`, "unresolved::*.work", 2},
		{"require property write", ".js", `const d = require('./decoy');
export function run(other) { d.work = other; return d.work(); }`, "unresolved::*.work", 2},
		{"namespace different module", ".js", `import * as d from './other.js';
export function run() { return d.work(); }`, "unresolved::*.work", 2},
		{"commonjs", ".js", `const d = require('./real');
export function run() { return d.work(); }`, "unresolved::*.work", 2},
		{"shorthand", ".js", `function work() { return 1; }
const api = { work };
export function run() { return api.work(); }`, "unresolved::*.work", 3},
		{"explicit alias", ".js", `function work() { return 1; }
const api = { work: work };
export function run() { return api.work(); }`, "unresolved::*.work", 3},
		{"object method", ".js", `const api = { work() { return 1; } };
export function run() { return api.work(); }`, "caller.js::api.work@1", 2},
		{"default import", ".ts", `import d from './decoy.ts';
export function run() { return d.work(); }`, "dep::./decoy.ts::work", 2},
		{"instance", ".js", `class Svc { work() { return 1; } }
export function run() { const s = new Svc(); return s.work(); }`, "caller.js::Svc.work", 2},
		{"instance", ".ts", `class Svc { work() { return 1; } }
export function run() { const s = new Svc(); return s.work(); }`, "caller.ts::Svc.work", 2},
		{"this", ".js", `class Svc {
 work() { return 1; }
 run() { return this.work(); }
}`, "caller.js::Svc.work", 3},
		{"this", ".ts", `class Svc {
 work() { return 1; }
 run() { return this.work(); }
}`, "caller.ts::Svc.work", 3},
		{"namespace", ".ts", `import * as d from './decoy.ts';
export function run() { return d.work(); }`, "dep::./decoy.ts::work", 2},
	} {
		t.Run(tc.name+tc.ext, func(t *testing.T) {
			caller := "caller" + tc.ext
			files := map[string]string{caller: tc.caller, "decoy" + tc.ext: `export function work() { return 4; }`, "other" + tc.ext: `export function other() { return 2; }`}
			switch tc.name {
			case "namespace":
				files["real.js"] = `export function work() { return 3; }`
			case "commonjs":
				files["real.js"] = `function work() { return 3; } exports.work = work;`
			}
			g := buildGraphFromSources(t, files)
			New(g).ResolveAll()
			from := caller + "::run"
			if tc.name == "this" {
				from = caller + "::Svc.run"
			}
			assertMemberFunctionTarget(t, g, from, tc.line, tc.want)
		})
	}
}

func assertMemberFunctionTarget(t *testing.T, g graph.Store, from string, line int, want string) {
	t.Helper()
	var got []string
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == graph.EdgeCalls && e.Line == line && (strings.HasSuffix(e.To, ".work") || strings.HasSuffix(e.To, "::work") || strings.HasSuffix(e.To, ".work@1")) {
			got = append(got, e.To)
		}
	}
	if len(got) != 1 || got[0] != want {
		t.Errorf("%s:%d got %v, want exactly [%s]", from, line, got, want)
	}
}

func TestJSTSMemberFunctionNonCallsUnchanged(t *testing.T) {
	for _, kind := range []graph.EdgeKind{graph.EdgeReferences, graph.EdgeReads, graph.EdgeWrites} {
		t.Run(string(kind), func(t *testing.T) {
			g := buildGraphFromSources(t, map[string]string{
				"caller.js": `function use() {}`,
				"decoy.js":  `export function work() {}`,
			})
			g.AddEdge(&graph.Edge{From: "caller.js::use", To: "unresolved::*.work", Kind: kind, FilePath: "caller.js", Line: 1})
			New(g).ResolveAll()
			wantKind := kind
			if kind == graph.EdgeReads {
				wantKind = graph.EdgeReferences
			}
			var targets []string
			for _, e := range g.GetOutEdges("caller.js::use") {
				if e.Kind == wantKind {
					targets = append(targets, e.To)
				}
			}
			if len(targets) != 1 || targets[0] != "decoy.js::work" {
				t.Errorf("%s: targets %v, want [decoy.js::work]", wantKind, targets)
			}
		})
	}
}

func TestJSTSMemberFunctionCrossRepoRetry(t *testing.T) {
	const file, remote = "app/caller.ts", "dep/provider.ts"
	caller := &graph.Node{ID: file + "::caller", FilePath: file, RepoPrefix: "app", Language: "typescript", Kind: graph.KindFunction}
	for _, tc := range []struct {
		name, repo, file, receiver string
		kind                       graph.NodeKind
	}{
		{"same-repo function", "app", file, "", graph.KindFunction},
		{"reachable function", "dep", remote, "", graph.KindFunction},
		{"reachable method without receiver", "dep", remote, "", graph.KindMethod},
		{"exact reachable method", "dep", remote, "Worker", graph.KindMethod},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			callee := &graph.Node{ID: tc.file + "::job", Name: "job", FilePath: tc.file, RepoPrefix: tc.repo, Language: "typescript", Kind: tc.kind}
			if tc.kind == graph.KindMethod {
				callee.Meta = map[string]any{"receiver": "Worker"}
			}
			call := &graph.Edge{From: caller.ID, To: "unresolved::*.job", Kind: graph.EdgeCalls, FilePath: file, Line: 2}
			if tc.receiver != "" {
				call.Meta = map[string]any{"receiver_type": tc.receiver}
			}
			g.AddBatch([]*graph.Node{caller, callee}, nil)
			cr := NewCrossRepo(g)
			cr.reachableReposByFile = map[string]map[string]struct{}{file: {"dep": {}}}
			stats := &CrossRepoStats{ByRepo: make(map[string]int)}
			var moves []graph.EdgeReindex
			cr.resolveEdge(call, stats, &moves)
			if tc.receiver != "" {
				if call.To != callee.ID || call.Meta["js_member_call"] != true || len(stats.JSTSMemberCallsWithheld) != 0 {
					t.Fatalf("exact reachable member = %+v, refusals = %d", call, len(stats.JSTSMemberCallsWithheld))
				}
				return
			}
			if call.To != "unresolved::*.job" || len(stats.JSTSMemberCallsWithheld) != 1 {
				t.Fatalf("retry target = %q, refusals = %d; want unresolved selector and one refusal", call.To, len(stats.JSTSMemberCallsWithheld))
			}
		})
	}
}
