package indexer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildJSTSMemberCheckoutCuts(t *testing.T) {
	rebuildJSTSCheckoutCuts(t, false, map[string]string{
		"app/use.js": `export function member(obj) { return obj.work(); }
export function collision(obj) { return obj.map(); }
export function array() { return [1].slice(0); }
export function text() { return "abc".slice(0); }`,
		"app/decoy.js": `export function work() {} export function map() {}`,
	}, func(s *store_pebble.Snapshot, stage store_pebble.Stage) {
		assert.Equal(t, []string{"unresolved::*.work"}, rebuildJSTSCheckoutTargets(s.GetOutEdges("app/use.js::member"), graph.EdgeCalls), "%v member target", stage)
		assert.Equal(t, []string{"unresolved::*.map"}, rebuildJSTSCheckoutTargets(s.GetOutEdges("app/use.js::collision"), graph.EdgeCalls), "%v builtin collision target", stage)
		checkRebuildJSTSCheckoutCallSite(t, s, stage, "app/use.js::array", 3, "builtin::js::array::slice")
		checkRebuildJSTSCheckoutCallSite(t, s, stage, "app/use.js::text", 4, "builtin::js::string::slice")
	})
}

func TestRebuildJSTSMemberReceiverCheckoutCuts(t *testing.T) {
	const ts = "app/members.ts"
	const js = "app/script.js"
	rebuildJSTSCheckoutCuts(t, false, map[string]string{
		ts: `import { ExportedWorker as Local } from '../lib/real';
import { ExportedWorker as Other } from '../lib/other';
import * as ns from '../lib/real';
import { named as renamed } from '../lib/real';
class Worker { perform() {} }
export function local(w: Worker) { w.run(); w.perform(); }
export function imported(w: Local) { return w.run(); }
export function uncapturedUnion(w: Local | Other) { return w.run(); }
export function platform(xs: string[]) { return xs.slice(0); }
class Box { slice(n: number) { return n; } }
export function scopedUserOnly(b: Box) { return b.slice(0); }
export function provedUser(input: Box) { const exactBox: Box = input; return exactBox.slice(0); }
export class More extends Local {
  run() { return super.run(); }
  rec() { return this.rec(); }
  forward() { return super.x(); }
}
export function imports() { ns.callable(); renamed(); }
`,
		js: `class Parent { go() {} }
class Child extends Parent { go() { return super.go(); } }
`,
		"lib/real.ts":  `export class ExportedWorker { run() {} } export function callable() {} export function named() {}`,
		"lib/other.ts": `export class ExportedWorker { run() {} }`,
	}, func(s *store_pebble.Snapshot, stage store_pebble.Stage) {
		for _, tc := range []struct {
			from string
			line int
			want []string
		}{
			{ts + "::local", 6, []string{"unresolved::*.run", ts + "::Worker.perform"}},
			{ts + "::imported", 7, []string{"unresolved::*.run"}},
			// This parameter has no captured receiver evidence. Keep the existing fallback.
			{ts + "::uncapturedUnion", 8, []string{ts + "::More.run"}},
			{ts + "::platform", 9, []string{"unresolved::*.slice"}},
			{ts + "::provedUser", 12, []string{ts + "::Box.slice"}},
			{ts + "::More.run", 14, []string{"unresolved::*.run"}},
			{ts + "::More.rec", 15, []string{ts + "::More.rec"}},
			{ts + "::More.forward", 16, []string{"unresolved::*.x"}},
			{ts + "::imports", 18, []string{"lib/real.ts::callable", "lib/real.ts::named"}},
			{js + "::Child.go", 2, []string{"unresolved::*.go"}},
		} {
			checkRebuildJSTSCheckoutCallSite(t, s, stage, tc.from, tc.line, tc.want...)
		}
		for _, e := range checkRebuildJSTSCheckoutCallSite(t, s, stage, ts+"::scopedUserOnly", 11, ts+"::Box.slice") {
			assertRebuildJSTSScopedOwnerPayload(t, stage, e)
		}
	})
}

func TestRebuildJSTSMemberCapturedUnionCheckoutCuts(t *testing.T) {
	root, src := rebuildInputFixture(t)
	require.NoError(t, os.CopyFS(root, os.DirFS("testdata/p2-link-truth/roster/fixtures/ts")))
	rebuildJSTSCheckoutCutsAt(t, src, t.TempDir(), false, func(s *store_pebble.Snapshot, stage store_pebble.Stage) {
		checkRebuildJSTSCheckoutCallSite(t, s, stage, "consumer.ts::use", 6, "unresolved::*.run")
		checkRebuildJSTSCheckoutCallSite(t, s, stage, "consumer.ts::dynamic", 11, "unresolved::*.run")
		checkRebuildJSTSCheckoutCallSite(t, s, stage, "consumer.ts::platform", 12, "unresolved::*.slice")
		for _, e := range checkRebuildJSTSCheckoutCallSite(t, s, stage, "consumer.ts::shadow", 14, "consumer.ts::Box.slice") {
			assertRebuildJSTSScopedOwnerPayload(t, stage, e)
		}
		checkRebuildJSTSCheckoutCallSite(t, s, stage, "consumer.ts::local", 16, "unresolved::*.run")
		checkRebuildJSTSCheckoutCallSite(t, s, stage, "consumer.ts::More.run", 18, "unresolved::*.run")
	})
}

func TestRebuildJSTSMemberScopedOwnerCheckoutCuts(t *testing.T) {
	for _, tc := range []struct{ name, source, target string }{
		{"generic", `class Worker { perform() {} }
export function call<Worker extends { perform(): void }>(w: Worker) { w.perform(); }`, "unresolved::*.perform"},
		{"inner alias", `class Worker { perform() {} }
export function outer() { type Worker = { perform(): void };
return function call(w: Worker) { w.perform(); }; }`, "unresolved::*.perform"},
		{"inner class", `class Worker { perform() {} }
export function outer() { class Worker {}
return function call(w: Worker) { w.perform(); }; }`, "unresolved::*.perform"},
		{"merged", `class Worker { perform() {} }
interface Worker { extra: string }
export function call(w: Worker) { w.perform(); }`, "unresolved::*.perform"},
		{"qualified", `class Worker { perform() {} }
namespace NS { export interface Worker { perform(): void } }
export function call(w: NS.Worker) { w.perform(); }`, "unresolved::*.perform"},
		{"inherited", `class Base { perform() {} }
class Worker extends Base {}
export function call(w: Worker) { w.perform(); }`, "unresolved::*.perform"},
		{"base with override", `class Base { perform() {} }
class Worker extends Base { perform() {} }
export function call(b: Base) { b.perform(); }`, "use.ts::Base.perform"},
		{"cross-file", `export interface Box { slice(n: number): void }
export function call(b: Box) { b.slice(0); }`, "unresolved::*.slice"},
		{"namespace import alias", `class Worker { perform() {} }
namespace Model { export interface Other { perform(): void } }
namespace Use { import Worker = Model.Other;
export function call(w: Worker) { w.perform(); } }`, "unresolved::*.perform"},
		{"top-level import alias", `class Worker { perform() {} }
namespace Model { export interface Other { perform(): void } }
import Worker = Model.Other;
export function call(w: Worker) { w.perform(); }`, "unresolved::*.perform"},
		{"enum binder", `class Worker { toString() {} }
namespace Use { enum Worker { One }
export function call(w: Worker) { w.toString(); } }`, "unresolved::*.toString"},
		{"namespace binder", `class Worker { perform() {} }
namespace Worker { export const unrelated = 1; }
export function call(w: Worker) { w.perform(); }`, "unresolved::*.perform"},
		{"static is not instance", `class Base { perform() {} }
class Worker extends Base { static perform() {} }
export function call(w: Worker) { w.perform(); }`, "unresolved::*.perform"},
		{"getter is not a direct method", `function impl() {}
class Worker { get perform() { return impl; } }
export function call(w: Worker) { w.perform(); }`, "unresolved::*.perform"},
		{"setter is not a direct method", `class Worker { set perform(fn: () => void) {} }
export function call(w: Worker) { w.perform(); }`, "unresolved::*.perform"},
		{"method named get", `class Worker { get() {} }
export function call(w: Worker) { w.get(); }`, "use.ts::Worker.get"},
		{"object method is not a class member", `class Base { perform() {} }
class Worker extends Base { field = { perform() {} }; }
export function call(w: Worker) { w.perform(); }`, "unresolved::*.perform"},
		{"duplicate methods", `class Worker {
perform() {}
perform() {}
}
export function call(w: Worker) { w.perform(); }`, "unresolved::*.perform"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"use.ts": tc.source}
			if tc.name == "cross-file" {
				files["box.ts"] = `export class Box { slice(n: number) {} }`
			}
			line := 1 + strings.Count(tc.source, "\n")
			rebuildJSTSCheckoutCuts(t, false, files, func(s *store_pebble.Snapshot, stage store_pebble.Stage) {
				// Nested named function expressions may be attributed to their enclosing function.
				var targets []string
				for _, e := range s.AllEdges() {
					if e.Kind == graph.EdgeCalls && e.FilePath == "use.ts" && e.Line == line {
						targets = append(targets, e.To)
						if !graph.IsUnresolvedTarget(tc.target) {
							assertRebuildJSTSScopedOwnerPayload(t, stage, e)
						}
					}
				}
				require.NoError(t, s.ReadError())
				assert.Equal(t, []string{tc.target}, targets, "%v: %s", stage, tc.source)
			})
		})
	}
}

func TestRebuildJSTSMemberAnnotationEdits(t *testing.T) {
	const file = "app/use.ts"
	const raw = `class Worker {}
class More { run() {} }
export function use(w%s) { return w.run(); }
`
	root, src := rebuildInputFixture(t)
	parseDir := t.TempDir()
	for _, tc := range []struct{ name, annotation, target string }{
		{"untyped", "", file + "::More.run"},
		{"annotated", ": Worker", "unresolved::*.run"},
		{"annotation_removed", "", file + "::More.run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeRebuildTSAliasFixtureFile(t, root, file, strings.Replace(raw, "%s", tc.annotation, 1))
			rebuildJSTSCheckoutCutsAt(t, src, parseDir, false, func(s *store_pebble.Snapshot, stage store_pebble.Stage) {
				checkRebuildJSTSCheckoutCallSite(t, s, stage, file+"::use", 3, tc.target)
			})
		})
	}
}

func TestRebuildJSTSMemberUseClassCheckoutCuts(t *testing.T) {
	for _, tc := range []struct{ fixture, target string }{
		{"nest-ambiguous", "unresolved::*.notify"},
		{"nest", "email-notifier.service.ts::EmailNotifier.notify"},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			const dir = "bench/fixtures/di/nestjs/src/notifications/"
			root, src := rebuildInputFixture(t)
			require.NoError(t, os.CopyFS(root, os.DirFS(filepath.Join("testdata/p2-link-truth/roster/fixtures", tc.fixture))))
			target := tc.target
			if !graph.IsUnresolvedTarget(target) {
				target = dir + target
			}
			rebuildJSTSCheckoutCutsAt(t, src, t.TempDir(), false, func(s *store_pebble.Snapshot, stage store_pebble.Stage) {
				checkRebuildJSTSCheckoutCallSite(t, s, stage, dir+"notifications.controller.ts::NotificationsController.send", 20, target)
			})
		})
	}
}

func assertRebuildJSTSScopedOwnerPayload(t *testing.T, stage store_pebble.Stage, e *graph.Edge) {
	t.Helper()
	assert.Equal(t, graph.OriginASTResolved, e.Origin, "%v: call origin", stage)
	assert.Equal(t, 0.95, e.Confidence, "%v: call confidence", stage)
}

func checkRebuildJSTSCheckoutCallSite(t *testing.T, s *store_pebble.Snapshot, stage store_pebble.Stage, from string, line int, want ...string) []*graph.Edge {
	t.Helper()
	var targets []string
	var found []*graph.Edge
	file, _, _ := strings.Cut(from, "::")
	for _, e := range s.GetOutEdges(from) {
		if e.Kind == graph.EdgeCalls && e.Line == line {
			assert.Equal(t, file, e.FilePath)
			targets = append(targets, e.To)
			found = append(found, e)
		}
	}
	require.NoError(t, s.ReadError())
	assert.ElementsMatch(t, want, targets, "%v: %s at line %d", stage, from, line)
	return found
}
