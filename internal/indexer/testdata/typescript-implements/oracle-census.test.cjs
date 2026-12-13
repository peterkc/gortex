"use strict";

const assert = require("node:assert/strict");
const { spawnSync } = require("node:child_process");
const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const { test } = require("node:test");

const baseline = JSON.parse(fs.readFileSync(process.env.TS_CENSUS_FIXTURE_CAPTURE));
const compiler = process.env.TS_CENSUS_TYPESCRIPT_ROOT;
const input = "owner.ts::Input";
const target = "target.ts::Target";
const component = "target.ts::Component";
const key = (from, to) => JSON.stringify([from, to]);

function score(t, capture) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "ts-census-check-"));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  fs.writeFileSync(path.join(dir, "capture.json"), JSON.stringify(capture));
  const { status, stderr } = spawnSync(process.execPath, [path.join(__dirname, "oracle.cjs"), "fixture", "before",
    path.join(__dirname, "fixture"), dir, compiler], { encoding: "utf8", timeout: 30_000 });
  const receipt = JSON.parse(fs.readFileSync(path.join(dir, "verdicts.json")));
  return { status, stderr, receipt };
}

test("the before receipt uses the Native count and accepts matching rebuild pairs", (t) => {
  const { status, stderr, receipt } = score(t, baseline);
  assert.equal(status, 0, stderr);
  assert.equal(receipt.candidates.count, 3);
  assert.deepEqual(receipt.candidates.count_source, {
    arm: "before", head: "H_before", producer: "Native settled replay", boundary: "inferring interfaces",
  });
  assert.equal(receipt.candidates.rebuild_reconstruction.diagnostic, true);
  assert.deepEqual(receipt.candidates.rebuild_reconstruction.delta_from_native, []);
  for (const cut of receipt.cuts) assert.deepEqual(cut.outside_native_candidates, []);
});

test("a proven rebuild-only name match is explained and still counted on both rebuild cuts", (t) => {
  const capture = structuredClone(baseline);
  capture.native_inputs.member_methods[input] = [];
  const rows = capture.cuts[0].implements.rows;
  capture.cuts[0].implements.rows = rows.filter((r) => r.from !== input || r.to !== target);
  const { status, stderr, receipt } = score(t, capture);
  assert.equal(status, 0, stderr);
  assert.equal(receipt.candidates.count, 2);
  assert.deepEqual(receipt.candidates.rebuild_reconstruction.delta_from_native.map((r) => r.pair), [key(input, target)]);
  assert.deepEqual(receipt.cuts.map((c) => c.counts.total), [2, 3, 3]);
  for (const cut of receipt.cuts.slice(1)) {
    assert.deepEqual(cut.outside_native_candidates, [{ pair: key(input, target), reason: "native-missing-required-method" }]);
  }
});

test("an extra rebuild pair with no matching producer evidence fails both cuts", (t) => {
  const capture = structuredClone(baseline);
  for (const cut of capture.cuts.slice(1)) {
    const original = cut.implements.rows.find((r) => r.from === input && r.to === target);
    cut.implements.rows.push({ ...original, to: component });
  }
  const { status, receipt } = score(t, capture);
  assert.equal(status, 1);
  assert.equal(receipt.pass, false);
  assert.deepEqual(receipt.problems, ["rebuild-selected", "rebuild-reopened"].map((cut) =>
    `${cut}: unexplained inferred pair outside Native census: ${key(input, component)}`));
  for (const cut of receipt.cuts.slice(1)) {
    assert.deepEqual(cut.outside_native_candidates, [{ pair: key(input, component), reason: "unexplained" }]);
    assert.equal(cut.pairs[key(input, component)], "wrong");
  }
});
