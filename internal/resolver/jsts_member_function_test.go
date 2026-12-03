package resolver

import (
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestJSTSMemberFunctionNeedsReceiverEvidence(t *testing.T) {
	for _, ext := range []string{".js", ".ts"} {
		for _, names := range [][2]string{{"decoy", "real"}, {"zdecoy", "areal"}} {
			t.Run(ext+"/"+names[0], func(t *testing.T) {
				caller := "caller" + ext
				real := names[1] + ext
				decoy := names[0] + ext
				g := buildGraphFromSources(t, map[string]string{
					caller: `import {job as realJob} from './` + real + `';
export function direct() { return realJob(); }
export function dynamic(receiver) { return receiver.work(); }
export function probable(xs) { return xs.slice(0); }
export function local() { const receiver = { work: realJob }; return receiver.work(); }
export function changed(receiver, alternative) { receiver.work = alternative; return receiver.work(); }
`,
					real: `export function job() { return 1; }
export function work() { return 2; }`,
					decoy: `export function job() { return 3; }
export function work() { return 4; }`,
				})
				New(g).ResolveAll()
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
		{"namespace", ".js", `import * as d from './decoy.js';
export function run() { return d.work(); }`, "decoy.js::work", 2},
		{"namespace shadow", ".js", `import * as d from './decoy.js';
export function run(d) { return d.work(); }`, "unresolved::*.work", 2},
		{"require property write", ".js", `const d = require('./decoy');
export function run(other) { d.work = other; return d.work(); }`, "unresolved::*.work", 2},
		{"namespace different module", ".js", `import * as d from './other.js';
export function run() { return d.work(); }`, "unresolved::*.work", 2},
		{"commonjs", ".js", `const d = require('./decoy');
export function run() { return d.work(); }`, "decoy.js::work", 2},
		{"shorthand", ".js", `function work() { return 1; }
const api = { work };
export function run() { return api.work(); }`, "unresolved::*.work", 3},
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
			if tc.name == "namespace" && tc.ext == ".js" || tc.name == "commonjs" {
				files["aardvark"+tc.ext] = `export function work() { return 3; }`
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
		if e.Kind == graph.EdgeCalls && e.Line == line && (strings.HasSuffix(e.To, ".work") || strings.HasSuffix(e.To, "::work")) {
			got = append(got, e.To)
		}
	}
	if len(got) != 1 || got[0] != want {
		t.Errorf("%s:%d got %v, want exactly [%s]", from, line, got, want)
	}
}
