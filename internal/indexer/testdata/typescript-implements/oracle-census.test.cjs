"use strict";

const assert = require("node:assert/strict");
const { spawnSync } = require("node:child_process");
const { createHash } = require("node:crypto");
const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const { test } = require("node:test");
const { compiler, compilerProblems, checkNodeControls, endpointDeclarationFiles, indexDeclarations,
  makeScorer, scoreCapture, compare, compareRequests } = require("./oracle.cjs");

const fixture = path.join(__dirname, "fixture");
const { cut, rebuild, ...seed } = require("./fixture-capture.json");
const baseline = { ...seed, cuts: [
  { ...structuredClone(cut), name: "native" },
  ...["rebuild-selected", "rebuild-reopened"].map((name) => ({ ...structuredClone(cut), ...structuredClone(rebuild), name })),
] };
const compilerRoot = process.env.TS_CAPTURE_TYPESCRIPT_ROOT;
const input = "owner.ts::Input";
const editor = "owner.ts::Editor";
const target = "target.ts::Target";
const component = "target.ts::Component";
const nested = "target.ts::Nested";
const via = "method-set-inference";
const key = (from, to) => JSON.stringify([from, to]);
const nodeRoot = "/corpus/node_modules/@types/node";
const undiciRoot = "/corpus/node_modules/undici-types";

function setup(corpus, sites, deps = new Map(), arrange) {
  const { ts, program, identity } = compiler(compilerRoot, corpus, deps);
  arrange?.(ts, program.getTypeChecker());
  const declarations = indexDeclarations(ts, program, sites);
  return { identity, declarations, scorer: makeScorer(ts, program, declarations, identity.declaration_files) };
}

const files = new Map(fs.readdirSync(fixture).map((p) => [p, fs.readFileSync(path.join(fixture, p))]));
const original = setup(files, baseline.declarations);
const score = (capture, arm = "before") => scoreCapture(capture, original.declarations, original.scorer, arm, true);

function afterCapture() {
  const capture = structuredClone(baseline);
  for (const cut of capture.cuts) {
    cut.implements.rows = cut.implements.rows.filter((r) => r.meta?.via !== via || r.from === input);
  }
  return capture;
}

function temp(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "ts-oracle-check-"));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

function spawnOracle(args, env) {
  const clean = { ...process.env };
  delete clean.NODE_OPTIONS;
  delete clean.NODE_PATH;
  const result = spawnSync(process.execPath, [path.join(__dirname, "oracle.cjs"), ...args],
    { env: { ...clean, ...env }, encoding: "utf8", timeout: 30_000 });
  assert.ifError(result.error);
  return result;
}

function cli(t, capture, env = {}, source = fixture) {
  const dir = temp(t);
  fs.writeFileSync(path.join(dir, "capture.json"), JSON.stringify(capture));
  return { ...spawnOracle(["fixture", "before", source, dir, compilerRoot], env), dir };
}

function refused(run, message, output) {
  assert.equal(run.status, 1, run.stderr);
  assert.match(run.stderr, message);
  assert(!fs.existsSync(output));
}

test("timing is copied but does not change verdicts", (t) => {
  const run = cli(t, baseline);
  assert.equal(run.status, 0, run.stderr);
  const receipt = JSON.parse(fs.readFileSync(path.join(run.dir, "verdicts.json")));
  assert.deepEqual(receipt.timing, baseline.timing);
  assert.deepEqual(score({ ...baseline, timing: null }), score(baseline));
});

for (const [name, value] of [["NODE_OPTIONS", "--no-warnings"], ["NODE_PATH", "/not-a-real-package-root"]]) {
  test(`refuses ambient ${name}`, (t) => {
    const run = cli(t, baseline, { [name]: value });
    refused(run, /ambient Node options or paths/, path.join(run.dir, "verdicts.json"));
  });
  test(`compare refuses ambient ${name}`, (t) => {
    const dir = temp(t);
    const summary = path.join(dir, "summary.json");
    const run = spawnOracle(["compare", dir, dir, summary], { [name]: value });
    refused(run, /ambient Node options or paths/, summary);
  });
}

test("compare refuses an extra argument", (t) => {
  const dir = temp(t);
  const summary = path.join(dir, "summary.json");
  const run = spawnOracle(["compare", dir, dir, summary, "extra"]);
  refused(run, /expected compare BEFORE_DIR AFTER_DIR SUMMARY_FILE/, summary);
});

const badCaptures = [
  ["schema", (c) => { c.schema = "wrong"; }, /typescript-implements-capture\/v1/],
  ["manifest digest", (c) => { c.manifest_sha256 = "bad-digest"; }, /bad-digest/],
  ["unbound admitted file", (c) => { c.cuts[0].files[0].sha256 = "wrong"; }, /unbound admitted file/],
  ["incomplete export row", (c) => { delete c.cuts[0].implements.endpoints[target]; }, /incomplete export row/],
  ["changed reopened witness", (c) => { c.cuts[2].witness.Stage = "wrong-stage"; }, /wrong-stage/],
  ["changed reopened publication", (c) => { c.cuts[2].publication.EventID = "wrong-publication"; }, /wrong-publication/],
  ["changed reopened implements export", (c) => { c.cuts[2].implements.rows[0].confidence_bits = "wrong-bits"; }, /wrong-bits/],
  ["changed reopened file ledger", (c) => { c.cuts[2].files.reverse(); }, /Expected values to be strictly deep-equal/],
];
for (const [label, damage, message] of badCaptures) {
  test(`capture validation refuses ${label}`, (t) => {
    const capture = structuredClone(baseline);
    damage(capture);
    const run = cli(t, capture);
    refused(run, message, path.join(run.dir, "verdicts.json"));
  });
}

const badSources = [
  ["an unexpected file", (dir) => fs.writeFileSync(path.join(dir, "unexpected.txt"), "extra"), /unexpected file: unexpected.txt/],
  ["a digest mismatch", (dir) => fs.appendFileSync(path.join(dir, "owner.ts"), "// changed\n"), /digest mismatch: owner.ts/],
  ["an incomplete set", (dir) => fs.rmSync(path.join(dir, "package.json")), /incomplete file set/],
];
for (const [label, damage, message] of badSources) {
  test(`source validation refuses ${label}`, (t) => {
    const source = temp(t);
    fs.cpSync(fixture, source, { recursive: true });
    damage(source);
    const run = cli(t, baseline, {}, source);
    refused(run, message, path.join(run.dir, "verdicts.json"));
  });
}

test("counts the Native before replay and keeps rebuild reconstruction diagnostic", () => {
  const receipt = score(baseline);
  assert.deepEqual(receipt.problems, []);
  assert.equal(receipt.candidates.count, 3);
  assert.deepEqual(receipt.candidates.count_source, {
    arm: "before", head: "H_before", producer: "Native settled replay", boundary: "inferring interfaces",
  });
  assert.deepEqual(receipt.candidates.native_emission_delta, { candidate_only: [], emitted_only: [] });
  assert.equal(receipt.candidates.rebuild_reconstruction.diagnostic, true);
  assert.deepEqual(receipt.candidates.rebuild_reconstruction.delta_from_native, []);
  for (const cut of receipt.cuts) assert.deepEqual(cut.outside_native_candidates, []);
});

test("explains and counts a supported rebuild-only name match", () => {
  const capture = structuredClone(baseline);
  capture.native_inputs.member_methods[input] = [];
  capture.cuts[0].implements.rows = capture.cuts[0].implements.rows.filter((r) => r.from !== input || r.to !== target);
  const receipt = score(capture);
  assert.deepEqual(receipt.problems, []);
  assert.equal(receipt.candidates.count, 2);
  assert.deepEqual(receipt.candidates.rebuild_reconstruction.delta_from_native.map((r) => r.pair), [key(input, target)]);
  assert.deepEqual(receipt.cuts.map((c) => c.counts.total), [2, 3, 3]);
  for (const cut of receipt.cuts.slice(1)) {
    assert.deepEqual(cut.outside_native_candidates, [{ pair: key(input, target), reason: "native-missing-required-method" }]);
  }
});

test("refuses an unexplained extra rebuild pair on both cuts", (t) => {
  const capture = structuredClone(baseline);
  for (const cut of capture.cuts.slice(1)) {
    const originalRow = cut.implements.rows.find((r) => r.from === input && r.to === target);
    cut.implements.rows.push({ ...originalRow, to: component });
  }
  const run = cli(t, capture);
  assert.equal(run.status, 1);
  const receipt = JSON.parse(fs.readFileSync(path.join(run.dir, "verdicts.json")));
  assert.equal(receipt.pass, false);
  assert.deepEqual(receipt.problems, ["rebuild-selected", "rebuild-reopened"].map((cut) =>
    `${cut}: unexplained inferred pair outside Native census: ${key(input, component)}`));
  for (const cut of receipt.cuts.slice(1)) {
    assert.deepEqual(cut.outside_native_candidates, [{ pair: key(input, component), reason: "unexplained" }]);
    assert.equal(cut.pairs[key(input, component)], "wrong");
  }
});

test("refuses Native before drift in both directions and lists IDs", () => {
  const capture = structuredClone(baseline);
  const rows = capture.cuts[0].implements.rows;
  const row = rows.find((r) => r.from === input && r.to === target);
  capture.cuts[0].implements.rows = rows.filter((r) => r !== row).concat({ ...row, to: component });
  const receipt = score(capture);
  assert.deepEqual(receipt.candidates.native_emission_delta, {
    candidate_only: [key(input, target)], emitted_only: [key(input, component)],
  });
  assert.deepEqual(receipt.problems, ["before Native replay disagrees with emitted pairs"]);
});

test("lists mixed and non-class TS candidates outside the count", () => {
  const capture = structuredClone(baseline);
  for (const [id, language, flavor] of [["js.ts::SomeJS", "javascript", "class"], ["alias.ts::Alias", "typescript", "alias"]]) {
    capture.native_inputs.owners[id] = { ...capture.native_inputs.owners[input], id, language, flavor };
    capture.native_inputs.member_methods[id] = [{ Name: "cursor" }];
  }
  const receipt = score(capture);
  assert.deepEqual(receipt.problems, []);
  assert.equal(receipt.candidates.count, 3);
  assert.deepEqual(receipt.candidates.uncounted_ts_candidates.native.map((r) => r.pair),
    [key("alias.ts::Alias", target), key("js.ts::SomeJS", target)]);
});

const typeProblem = "native: undecidable inferred pair or unexplained TS row";

test("refuses an emitted undecidable with valid endpoints", () => {
  const scoring = setup(new Map(files).set("owner.ts", Buffer.from(files.get("owner.ts").toString()
    .replace("cursor(): number { return 1; }", "cursor(): any { return 1; }"))), baseline.declarations);
  const receipt = scoreCapture(baseline, scoring.declarations, scoring.scorer, "before", true);
  assert.deepEqual(receipt.problems, ["native", "rebuild-selected", "rebuild-reopened"].map((n) => typeProblem.replace("native", n)));
  assert(receipt.cuts.every((c) => c.counts.undecidable === 1 && c.anomalies.length === 0));
});

test("refuses an unexplained TS row without relying on undecidable counts", () => {
  const capture = afterCapture();
  const rd = capture.cuts[0].implements;
  rd.endpoints["missing::T"] = null;
  rd.rows.push({ ...rd.rows.find((r) => r.from === input), to: "missing::T" });
  const receipt = score(capture, "after");
  assert.deepEqual(receipt.problems, [typeProblem]);
  assert.equal(receipt.cuts[0].counts.undecidable, 0);
});

test("refuses a wrong after pair apart from the structural controls", () => {
  const capture = afterCapture();
  capture.cuts[0].implements.rows.push(baseline.cuts[0].implements.rows.find((r) => r.from === editor && r.to === nested));
  assert.deepEqual(score(capture, "after").problems, ["native: wrong inferred pair after fix"]);
});

test("refuses a failed structural control with zero wrong pairs", () => {
  const capture = afterCapture();
  capture.cuts[0].implements.rows = capture.cuts[0].implements.rows.filter((r) => r.from !== input);
  assert.deepEqual(score(capture, "after").problems, [`native: failed control ${key(input, target)}`]);
});

function tinyProgram(text, types = []) {
  const config = { compilerOptions: { strict: true, skipLibCheck: true, target: "ES2022", module: "Node16", types } };
  return new Map([["tsconfig.json", Buffer.from(JSON.stringify(config))], ["example.ts", Buffer.from(text)]]);
}

function declared(text, deps = new Map(), types = [], arrange) {
  const sites = [...text.matchAll(/^(class|interface) (\w+)/gm)].map(([full, kind, name]) => {
    const start = text.indexOf(full);
    const line = text.slice(0, start).split("\n").length;
    return { file: "example.ts", name, kind: kind + "_declaration", start, name_start: start + full.indexOf(name), line, end_line: line };
  });
  const { scorer, identity } = setup(tinyProgram(text, types), sites, deps, arrange);
  const endpoints = sites.map((d) => ({ ...d, language: "typescript", repo: "", id: d.file + "::" + d.name,
    kind: d.kind === "class_declaration" ? "type" : "interface" }));
  const owner = endpoints.find((e) => e.kind === "type");
  const iface = endpoints.find((e) => e.name === "Target");
  return { verdict: scorer.score(owner, iface), identity };
}

for (const [type, body] of [["string[]", "return [];"], ["Promise<void>", "return Promise.resolve();"]]) {
  test(`scores a ${type} return without recursing into bound declarations`, () => {
    const { verdict } = declared(`interface Target { run(): ${type} }\nclass Owner { run(): ${type} { ${body} } }`);
    assert.equal(verdict.verdict, "correct");
  });
}

test("still inspects type arguments of bound generics", () => {
  const { verdict } = declared("interface Target { run(): Promise<void> }\nclass Owner { run(): Promise<any> { return Promise.resolve(); } }");
  assert.equal(verdict.verdict, "undecidable");
});

test("uses declaration identity to stop an expanding user generic", () => {
  const { verdict } = declared(`interface Chain<T> { link: Chain<T[]>; item: T }
interface Target { run(): Chain<string> }
class Owner { run(): Chain<string> { throw {}; } }`);
  assert.equal(verdict.verdict, "correct");
});

const maskingCases = [
  ["inherited Map argument", `interface Target { get(key: string): number | undefined }
class Owner extends Map<string, any> {}`],
  ["inherited EventEmitter argument", `import { EventEmitter } from 'node';
interface Target { get(): number }
class Owner extends EventEmitter<any> {}`, new Map([
    [`${nodeRoot}/package.json`, Buffer.from('{"name":"@types/node","version":"22.20.1","types":"index.d.ts"}')],
    [`${nodeRoot}/index.d.ts`, Buffer.from("export class EventEmitter<T> { get(): T }")],
  ]), ["node"]],
  ["inherited Array alias argument", `type Loose = any;
interface Target { pop(): number | undefined }
class Owner extends Array<Loose> {}`],
  ["recursive LocalNode argument", `interface LocalNode<T> { value: T; parent: LocalNode<any> }
interface TreeNode<T> { value: T; parent: TreeNode<T> }
interface Target { node: TreeNode<number> }
class Owner { node!: LocalNode<number> }`],
  ["recursive class static side", `interface Target { link: { constructorType: { leak: number } } }
class Owner { static leak: any; link: Owner = this; constructorType: typeof Owner = Owner; }`],
  ["extracted bound method", `interface Target { lookup(): (k: string) => number | undefined }
class Owner { lookup() { return new Map<string, any>().get; } }`],
  ["recursive generic alias argument", `type LocalNode<T> = { value: T; parent: LocalNode<any> };
type TreeNode<T> = { value: T; parent: TreeNode<T> };
interface Target { node: TreeNode<number> }
class Owner { node!: LocalNode<number> }`],
];
for (const [label, body, deps, types] of maskingCases) {
  test(`withholds an any-masked pair through ${label}`, () => {
    const { verdict } = declared(body, deps, types);
    assert.equal(verdict.verdict, "undecidable");
    assert(verdict.combinations.some((v) => v.evidence.owner.blockers.includes("any-or-recovery")));
  });
}

const mapperCases = [
  ["Object.fromEntries<any>", "undecidable", `interface Target { entries(): Record<string, number> }
class Owner { entries() { return Object.fromEntries<any>([]); } }`],
  ["Object.getOwnPropertyDescriptors with user any", "undecidable", `interface Target { descriptors(): { x: { value?: number } } }
class Owner { descriptors() { return Object.getOwnPropertyDescriptors({ x: 1 as any }); } }`],
  ["Map<string, number>.get", "correct", `interface Target { lookup(): (k: string) => number | undefined }
class Owner { lookup() { return new Map<string, number>().get; } }`],
  ["Map<string, number>.forEach", "correct", `interface Target { each(): (cb: (v: number, k: string) => void) => void }
class Owner { each() { return new Map<string, number>().forEach; } }`],
  ["ReturnType with user any", "undecidable", `declare function f(): any;
interface Target { output: number }
class Owner { output!: ReturnType<typeof f>; }`],
  ["ReturnType without user any", "correct", `declare function f(): number;
interface Target { output: number }
class Owner { output!: ReturnType<typeof f>; }`],
  ["generic ReturnType without user any", "correct", `interface Target { output: number }
class Owner<T extends () => number> { output!: ReturnType<T> }`],
  ["generic ReturnType with any found by the constraint walk", "undecidable", `interface Target { output: number }
class Owner<T extends () => any> { output!: ReturnType<T> }`],
  ["Parameters with user any", "undecidable", `declare function f(input: any): void;
interface Target { inputs: [number] }
class Owner { inputs!: Parameters<typeof f>; }`],
  ["Parameters without user any", "correct", `declare function f(input: number): void;
interface Target { inputs: [number] }
class Owner { inputs!: Parameters<typeof f>; }`],
  ["direct member inferred from JSON.parse", "undecidable", `interface Target { output: number }
class Owner { output = JSON.parse("1"); }`],
];
for (const [label, expected, body] of mapperCases) {
  test(`scores ${label} as ${expected}`, () => {
    const { verdict } = declared(body);
    assert.equal(verdict.verdict, expected);
    if (expected === "undecidable") {
      assert(verdict.combinations.some((v) => v.evidence.owner.blockers.includes("any-or-recovery")));
    }
  });
}

test("scores the mapped key declared in a bound package as a leaf", () => {
  const deps = new Map([
    [`${nodeRoot}/package.json`, Buffer.from('{"name":"@types/node","version":"22.20.1","types":"index.d.ts"}')],
    [`${nodeRoot}/index.d.ts`, Buffer.from("export type Values<T> = { [K in keyof T & any]: number }")],
  ]);
  let readBoundConstraint = false;
  const { verdict } = declared(`import { Values } from 'node';
interface Target { output: Record<string, number> }
class Owner { output!: Values<{x: number}>; }`, deps, ["node"], (_ts, checker) => {
    const read = checker.getBaseConstraintOfType;
    checker.getBaseConstraintOfType = (type) => {
      const symbol = type.getSymbol();
      if (symbol?.name === "K" && symbol.declarations?.[0]?.getSourceFile().fileName === `${nodeRoot}/index.d.ts`) {
        readBoundConstraint = true;
      }
      return read(type);
    };
  });
  assert.equal(verdict.verdict, "correct");
  assert.equal(readBoundConstraint, false, "must not expand a bound parameter's constraint");
});

function mapperFixture(mapper) {
  const [, , body] = mapperCases.find(([label]) => label === "Map<string, number>.get");
  let injected = false;
  const outcome = declared(body, undefined, undefined, (ts, checker) => {
    const readReturn = checker.getReturnTypeOfSignature;
    checker.getReturnTypeOfSignature = (signature) => {
      const type = readReturn(signature);
      if (signature.declaration && ts.isClassDeclaration(signature.declaration.parent) && type.getSymbol()?.name === "get") {
        assert(type.mapper, "expected an instantiated Map.get");
        injected = true;
        // Keep the real compiler's assignability caches intact.
        return Object.assign(Object.create(Object.getPrototypeOf(type)), type, { mapper });
      }
      return type;
    };
  });
  assert(injected, "fixture did not reach the mapper read");
  return outcome.verdict;
}

for (const [label, mapper, blocker] of [
  ["an unknown mapper kind", { kind: 99 }, "mapper-kind:99"],
  ["a missing mapper", undefined, "mapper-kind:missing"],
  ["a function mapper without a readable domain", { kind: 3, func: (t) => t }, "mapper-kind:3-unobservable"],
]) {
  test(`withholds with ${label}`, () => {
    const verdict = mapperFixture(mapper);
    assert.equal(verdict.verdict, "undecidable");
    assert(verdict.combinations.some((v) => v.evidence.owner.blockers.includes(blocker)));
  });
}

test("ignores a bound conditional's intrinsic any extends operand", () => {
  const deps = new Map([
    [`${nodeRoot}/package.json`, Buffer.from('{"name":"@types/node","version":"22.20.1","types":"index.d.ts"}')],
    [`${nodeRoot}/index.d.ts`, Buffer.from("export type BoundResult<T> = T extends any ? number : never;")],
  ]);
  const { verdict } = declared(`import { BoundResult } from 'node';
interface Target { output: number }
class Owner<T extends () => number> { output!: BoundResult<T> }`, deps, ["node"]);
  assert.equal(verdict.verdict, "correct");
});

test("withholds a user conditional with an any extends operand", () => {
  const { verdict } = declared(`type UserResult<T> = T extends any ? number : never;
interface Target { output: number }
class Owner<T extends () => number> { output!: UserResult<T> }`);
  assert.equal(verdict.verdict, "undecidable");
  assert(verdict.combinations.some((v) => v.evidence.owner.blockers.includes("any-or-recovery")));
});

function boundFiles(nodeFile = "import { Request } from 'undici-types'; export interface AbortSignal { request: Request; opaque: any }") {
  return new Map([
    [`${nodeRoot}/package.json`, Buffer.from('{"name":"@types/node","version":"22.20.1","types":"index.d.ts"}')],
    [`${nodeRoot}/index.d.ts`, Buffer.from(nodeFile)],
    [`${undiciRoot}/package.json`, Buffer.from('{"name":"undici-types","version":"6.21.0","types":"index.d.ts"}')],
    [`${undiciRoot}/index.d.ts`, Buffer.from("export interface Request { url: string }")],
  ]);
}

test("records reached bound package paths and versions for compared endpoints", () => {
  const result = declared(`interface Target { node(): import('node').AbortSignal; request(): import('undici-types').Request }
class Owner { node(): import('node').AbortSignal { throw {}; } request(): import('undici-types').Request { throw {}; } }`,
    boundFiles(), ["node"]);
  assert.equal(result.verdict.verdict, "correct");
  assert.deepEqual(compilerProblems(result.identity, false), []);
  const rows = endpointDeclarationFiles([result.verdict]);
  assert.deepEqual(rows["example.ts"].map((r) => [r.file, r.version]), [
    [`${nodeRoot}/index.d.ts`, "22.20.1"], [`${undiciRoot}/index.d.ts`, "6.21.0"],
  ]);
});

test("refuses program diagnostics", () => {
  const { identity } = compiler(compilerRoot, tinyProgram("export {};", ["not-bound"]), new Map());
  assert(identity.program_diagnostics.length > 0);
  assert.deepEqual(compilerProblems(identity, true), ["compiler program or bound declaration diagnostics"]);
});

test("refuses declaration diagnostics with skipLibCheck disabled", () => {
  const { identity } = compiler(compilerRoot, tinyProgram("export {};", ["node"]),
    boundFiles("export type Broken = AbsentType;"));
  assert.equal(identity.declaration_diagnostic_count, 1);
  assert.deepEqual(compilerProblems(identity, true), ["compiler program or bound declaration diagnostics"]);
});

test("refuses a missing bound package", () => {
  const { identity } = compiler(compilerRoot, tinyProgram("export {};"), new Map());
  assert.deepEqual(compilerProblems(identity, false), ["missing bound declaration package in the program"]);
});

test("refuses an unbound type-package file", () => {
  const files = tinyProgram("export {};");
  files.set("nested/node_modules/undici-types/index.d.ts", Buffer.from("export {};"));
  assert.throws(() => compiler(compilerRoot, files, new Map()), /unbound type package file/);
});

function nodeControlsFixture({ coding = "correct", tui = "wrong", signals = true, observed = true } = {}) {
  const problems = [];
  const from = "packages/tui/src/components/cancellable-loader.ts::CancellableLoader";
  const to = "packages/coding-agent/src/modes/interactive/components/centered-overlay.ts::InputHandler";
  let next = 0;
  const scorer = { score: () => ({ verdict: [coding, tui][next++] }), nodeSignal: () => signals ? [{ file: `${nodeRoot}/index.d.ts` }] : [] };
  const controls = checkNodeControls({ byID: new Map() }, scorer,
    { candidates: { native_ids: observed ? [key(from, to)] : [] }, cuts: [] }, "before", problems);
  return { controls, problems };
}

test("accepts a supported wrong tui control named in the before capture", () => {
  const { controls, problems } = nodeControlsFixture();
  assert.deepEqual(problems, []);
  assert.equal(controls[1].observed_before, true);
});

for (const [name, input, reason] of [
  ["wrong coding Node control", { coding: "wrong" }, /unsupported Node control.*InProcessAgentConnection/],
  ["undecidable tui Node control", { tui: "undecidable" }, /unsupported Node control.*CancellableLoader/],
  ["unproved Node types on controls", { signals: false }, /unsupported Node control/],
  ["tui control absent from the before capture", { observed: false }, /tui Node control not named/],
]) {
  test(`refuses ${name}`, () => assert.match(nodeControlsFixture(input).problems.join("\n"), reason));
}

function requestReceipt(arm) {
  const after = arm === "after";
  const typescript = after ? 5 : 4;
  return {
    full_sha256: (after ? "b" : "a").repeat(64), non_recipe_sha256: "c".repeat(64),
    root: "/corpus", parse_dir: "/capture-parse", zeroed_fields: ["BaseRecipe", "Recipes", "Witness.Recipe"],
    recipe_inputs: {
      policy: {}, contract: { versions: ["extract", "dependency", "fingerprint"], settings_event_bus_blake3: "digest" },
      default_version: 1, extractor_versions: { javascript: 2, typescript }, admitted_versions: { typescript },
      capture_versions: [1, 4, 1, 9, 5, 2],
      project: { domain: `gortex/rebuild/project-name/v${after ? 26 : 25}\0tracked-set:0\0dependency-exports:ABSENT\0`, clone_threshold: 0.6 },
    },
  };
}

function compareInput(arm, capture = arm === "before" ? structuredClone(baseline) : afterCapture()) {
  capture.rebuild_request ??= requestReceipt(arm);
  const raw = JSON.stringify(capture);
  const report = { ...score(capture, arm), mode: "fixture", arm, schema: "typescript-implements-verdicts/v1",
    capture_sha256: createHash("sha256").update(raw).digest("hex"), manifest_sha256: capture.manifest_sha256,
    identity: original.identity, pass: true };
  return { capture, raw, report };
}

function writeArm(dir, name, arm) {
  const files = path.join(dir, name);
  fs.mkdirSync(files);
  fs.writeFileSync(path.join(files, "capture.json"), arm.raw);
  fs.writeFileSync(path.join(files, "verdicts.json"), JSON.stringify(arm.report));
  return files;
}

function compareFixture(t, before = compareInput("before"), after = compareInput("after")) {
  const dir = temp(t);
  const b = writeArm(dir, "before", before);
  const a = writeArm(dir, "after", after);
  const summary = path.join(dir, "summary.json");
  compare(b, a, summary);
  return JSON.parse(fs.readFileSync(summary));
}

test("compares two matching receipts with recall and the Native count", (t) => {
  const result = compareFixture(t);
  assert.equal(result.candidates.count, 3);
  assert.equal(result.cuts.length, 3);
  assert(result.cuts.every((c) => c.before.total === 3 && c.after.total === 1 &&
    c.retained.length === 1 && c.retained[0] === key(input, target) && c.new.length === 0 && c.lost.length === 0));
});

test("request comparison admits only the reviewed version delta", () => {
  const b = requestReceipt("before");
  const a = requestReceipt("after");
  assert.doesNotThrow(() => compareRequests(b, a));
  for (const [label, damage] of [
    ["extra extractor change", (r) => { r.recipe_inputs.extractor_versions.javascript++; }],
    ["missing extractor change", (r) => { r.recipe_inputs.extractor_versions.typescript = 4; }],
    ["missing admitted TS change", (r) => { r.recipe_inputs.admitted_versions.typescript = 4; }],
    ["missing project change", (r) => { r.recipe_inputs.project.domain = b.recipe_inputs.project.domain; }],
    ["capture version drift", (r) => { r.recipe_inputs.capture_versions[4]++; }],
    ["omitted contract input", (r) => { delete r.recipe_inputs.contract.settings_event_bus_blake3; }],
    ["effective threshold drift", (r) => { r.recipe_inputs.project.clone_threshold = 0.7; }],
    ["non-recipe drift", (r) => { r.non_recipe_sha256 = "d".repeat(64); }],
    ["same full digest", (r) => { r.full_sha256 = b.full_sha256; }],
    ["different root", (r) => { r.root += "-other"; }],
    ["different parse directory", (r) => { r.parse_dir += "-other"; }],
    ["extra zeroed field", (r) => { r.zeroed_fields.push("Root"); }],
  ]) {
    const changed = structuredClone(a);
    damage(changed);
    assert.throws(() => compareRequests(b, changed), /^Error: request_digest_mismatch$/, label);
  }
  assert.throws(() => compareRequests(b, undefined), /^Error: request_digest_mismatch$/);
});

test("compare reports a request mismatch as a bounded refusal", (t) => {
  const dir = temp(t);
  const before = compareInput("before");
  const changed = afterCapture();
  changed.rebuild_request = requestReceipt("after");
  changed.rebuild_request.full_sha256 = before.capture.rebuild_request.full_sha256;
  const after = compareInput("after", changed);
  const b = writeArm(dir, "before", before);
  const a = writeArm(dir, "after", after);
  const summary = path.join(dir, "summary.json");
  const result = spawnOracle(["compare", b, a, summary]);
  assert.equal(result.status, 1);
  assert.match(result.stderr.trim(), /^AC106-REFUSE request_digest_mismatch step=compare elapsed=[0-9]{1,5}\.[0-9]{6}$/);
  assert(!fs.existsSync(summary));
});

const samePair = key(input, target);
const compareRejections = [
  ["verdict schema", (r) => { r.schema = "different"; }],
  ["capture digest", (r) => { r.capture_sha256 = "different"; }],
  ["arm label", (r) => { r.arm = "before"; }],
  ["failed receipt", (r) => { r.pass = false; }, /receipt did not pass/],
  ["remaining problems", (r) => { r.problems = ["failed"]; }, /receipt did not pass/],
  ["candidate count source", (r) => { r.candidates.count_source = {}; }],
  ["candidate IDs", (r) => { r.candidates.native_ids = []; }],
  ["candidate count", (r) => { r.candidates.count = 1; }],
  ["reconstruction label", (r) => { r.candidates.rebuild_reconstruction.diagnostic = false; }],
  ["reconstruction delta", (r) => { r.candidates.rebuild_reconstruction.delta_from_native = [{}]; }],
  ["cut names", (r) => { r.cuts.reverse(); }],
  ["ledger verdict", (r) => { delete r.ledger[samePair]; }],
  ["count totals", (r) => { r.cuts[0].counts.total++; }],
  ["TS row anomaly", (r) => { r.cuts[0].anomalies.push({ reason: "unexplained" }); }],
  ["inferred set", (r) => { r.cuts[0].pairs = {}; r.cuts[0].counts.total = r.cuts[0].counts.correct = 0; }],
  ["Native emission delta", (r) => { r.candidates.native_emission_delta = {}; }],
  ["outside-Native ledger", (r) => { r.cuts[0].outside_native_candidates = [{}]; }],
  ["controls", (r) => { r.cuts[0].controls = []; }],
  ["after control result", (r) => {
    r.cuts[0].origins[samePair] = r.cuts[0].controls[1].actual = ["explicit-resolved"];
    r.cuts[0].controls[1].pass = false;
  }],
  ["manifest differs between arms", (r) => { r.manifest_sha256 = "different"; }],
  ["declaration roster differs between arms", (r) => { r.declaration_roster_sha256 = "different"; }],
  ["program identity differs between arms", (r) => { r.identity = {}; }, /bound program identity changed/],
];
for (const [label, damage, reason] of compareRejections) {
  test(`compare refuses ${label}`, (t) => {
    const after = compareInput("after");
    damage(after.report);
    assert.throws(() => compareFixture(t, compareInput("before"), after), reason);
  });
}

function withSharedVerdict(arm, label) {
  arm.report.ledger[samePair].verdict = label;
  for (const cut of arm.report.cuts) {
    cut.pairs[samePair] = label;
    cut.counts.correct--;
    cut.counts[label]++;
  }
  return arm;
}

test("compare refuses an invalid verdict label", (t) => {
  assert.throws(() => compareFixture(t, withSharedVerdict(compareInput("before"), "total"),
    withSharedVerdict(compareInput("after"), "total")));
});

test("compare refuses an undecidable count", (t) => {
  assert.throws(() => compareFixture(t, withSharedVerdict(compareInput("before"), "undecidable"),
    withSharedVerdict(compareInput("after"), "undecidable")));
});

test("compare refuses incomplete row origins", (t) => {
  const before = compareInput("before");
  delete before.report.cuts[0].origins[key(editor, nested)];
  assert.throws(() => compareFixture(t, before));
});

test("compare refuses a wrong after count", (t) => {
  assert.throws(() => compareFixture(t, withSharedVerdict(compareInput("before"), "wrong"),
    withSharedVerdict(compareInput("after"), "wrong")));
});

test("compare refuses a mode that differs between arms", (t) => {
  const before = compareInput("before");
  const pilot = scoreCapture(before.capture, original.declarations, original.scorer, "before", false);
  before.report.mode = "pilot";
  before.report.cuts = pilot.cuts;
  assert.throws(() => compareFixture(t, before));
});

test("compare refuses a different verdict on a shared pair", (t) => {
  const before = compareInput("before");
  before.report.ledger[samePair].verdict = "wrong";
  for (const cut of before.report.cuts) {
    cut.pairs[samePair] = "wrong";
    cut.counts.correct--; cut.counts.wrong++;
  }
  assert.throws(() => compareFixture(t, before), /shared pair verdict changed/);
});

test("compare refuses a different admitted file set", (t) => {
  const capture = afterCapture();
  capture.cuts[0].files = capture.cuts[0].files.filter((f) => f.path !== "package.json");
  assert.throws(() => compareFixture(t, compareInput("before"), compareInput("after", capture)));
});

test("compare refuses different producer settings", (t) => {
  const capture = afterCapture();
  capture.index_config = {};
  assert.throws(() => compareFixture(t, compareInput("before"), compareInput("after", capture)), /producer settings changed/);
});

test("compare refuses a different Native boundary", (t) => {
  const after = compareInput("after");
  after.capture.native_inputs.boundary = "different";
  after.raw = JSON.stringify(after.capture);
  after.report.capture_sha256 = createHash("sha256").update(after.raw).digest("hex");
  assert.throws(() => compareFixture(t, compareInput("before"), after));
});

test("compare refuses Native drift even when the report claims pass", (t) => {
  const capture = structuredClone(baseline);
  capture.cuts[0].implements.rows = capture.cuts[0].implements.rows.filter((r) => r.from !== input);
  const before = compareInput("before", capture);
  before.report.problems = [];
  assert.throws(() => compareFixture(t, before), /before Native replay disagrees with emitted pairs/);
});

test("compare refuses unexplained rebuild-only output even when the report claims pass", (t) => {
  const capture = structuredClone(baseline);
  for (const cut of capture.cuts.slice(1)) {
    const row = cut.implements.rows.find((r) => r.from === input);
    cut.implements.rows.push({ ...row, to: component });
  }
  const before = compareInput("before", capture);
  before.report.problems = [];
  assert.throws(() => compareFixture(t, before));
});
