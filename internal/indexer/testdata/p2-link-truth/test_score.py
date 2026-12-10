"""Independent synthetic inputs for scorer regressions, not Product evidence."""
from contextlib import redirect_stderr, redirect_stdout
from copy import deepcopy
import io
import json
from pathlib import Path
import shutil
import sys
import tempfile
import unittest
from unittest.mock import patch

import score


def label(eid: str, kind: str = "calls", start: int = 4) -> dict:
    return {
        "id": eid, "relation": kind, "language": "go", "mode": "positive",
        "mandatory": True, "site": {"path": "x.go", "start": start},
        "recording_lines": [4],
        "source": {"kind": "function", "path": "x.go", "text": "F", "line": 3},
        "targets": [{"kind": "function", "path": "y.go", "text": "T", "line": 2}],
    }


def row(kind: str = "calls", target: str = "y.go::T", line: int = 4) -> dict:
    return {"from": "x.go::F", "to": target, "file_path": "x.go", "line": line,
            "kind": kind, "meta": None, "meta_types": {},
            "confidence_bits": "0000000000000000", "origin": "ast_resolved"}


def cut(*rows: dict) -> dict:
    return {"stage": "relations", "edges": list(rows), "nodes": {
        "x.go::F": {"id": "x.go::F", "file_path": "x.go", "kind": "function",
                    "name": "F", "start_line": 3, "end_line": 8},
        "y.go::T": {"id": "y.go::T", "file_path": "y.go", "kind": "function",
                    "name": "T", "start_line": 2, "end_line": 3},
        "z.go::T": {"id": "z.go::T", "file_path": "z.go", "kind": "function",
                    "name": "T", "start_line": 2, "end_line": 3},
    }}


def raw_receipt() -> tuple:
    spec = {"recording_file": "flow.go", "line": 10, "relation": "arg_of",
            "offers": [{"source": "a", "slot": 0}, {"source": "a", "slot": 1},
                       {"source": "a", "slot": 0}, {"source": "b", "slot": 1}]}
    offers = []
    for src, pos in (("a", 0), ("a", 1), ("a", 0), ("b", 1)):
        r = row("arg_of", "unresolved::Pair", 10)
        r.update({"from": "flow.go::Flow#param:" + src, "file_path": "flow.go",
                  "meta": {"arg_position": pos}, "meta_types": {"arg_position": "int"}})
        offers.append(r)
    return spec, {"stage": "file_graph", "parse_receipt_sha256": "a" * 64,
                  "offers": offers, "published": []}


def repeat_relations() -> tuple:
    ls, rows, nodes = [], [], {}
    for src, dst, slot in (("a", "x", 0), ("a", "y", 1), ("b", "y", 1)):
        fr, to = f"flow.go::Flow#param:{src}", f"target.go::Pair#param:{dst}"
        x = label(f"{src}-{slot}", "arg_of")
        x.update(site={"path": "flow.go", "start": 1}, recording_lines=[10],
                 source={"path": "flow.go", "kind": "parameter", "owner": "Flow", "text": src},
                 targets=[{"path": "target.go", "kind": "parameter", "owner": "Pair", "text": dst}],
                 meta={"arg_position": slot})
        nodes[fr] = {"id": fr, "name": src, "kind": "param", "file_path": "flow.go"}
        nodes[to] = {"id": to, "name": dst, "kind": "param", "file_path": "target.go"}
        r = row("arg_of", to, 10)
        rows.append({**r, "from": fr, "file_path": "flow.go", "meta": x["meta"]})
        ls.append(x)
    return {"stage": "relations", "edges": rows, "nodes": nodes}, ls


class ScorerTest(unittest.TestCase):
    def test_nonempty_neutral(self):
        result = score.score_cut(cut(row()), [label("neutral")])
        self.assertEqual(result["label_verdicts"], {"neutral": "C"})
        self.assertEqual(result["totals"]["positive_recall"], [1, 1])
        self.assertFalse(result["complete"])

    def test_same_name_wrong_owner_and_wrong_extra_take_precedence(self):
        both = cut(row(), row(target="z.go::T"))
        result = score.score_cut(both, [label("neutral")])
        self.assertEqual(result["label_verdicts"], {"neutral": "W"})
        self.assertEqual(result["totals"]["missed_true_sites"], 1)
        self.assertEqual(len(result["contradictions"]), 1)

    def test_every_kind_rejects_wrong_target(self):
        roster = Path(__file__).parent / "roster"
        inventory = score.read_json(roster / "family-inventory.json", score.PINS["family-inventory.json"])
        kinds = [x["relation"] for x in inventory if x["owner"] == "P2"]
        self.assertEqual(len(set(kinds)), 37)
        for kind in kinds:
            with self.subTest(kind=kind):
                ls = [label("changed", kind), label("neutral")]
                ls[1]["recording_lines"] = [5]
                result = score.score_cut(cut(row(kind, "z.go::T"), row(line=5)), ls)
                self.assertEqual(result["label_verdicts"], {"changed": "W", "neutral": "C"})
                self.assertEqual(result["totals"]["precision"], [1, 2])

    def test_drop_output_or_all_withheld(self):
        for c in (cut(), cut(row(target="unresolved::T"))):
            result = score.score_cut(c, [label("mandatory")])
            self.assertEqual(result["totals"]["U"], 1)
            self.assertEqual(result["totals"]["missed_true_sites"], 1)
            self.assertIsNone(result["totals"]["precision"])
            self.assertEqual(len(result["mandatory_failures"]), 1)

    def test_one_row_cannot_claim_three_occurrences(self):
        labels = [label(str(i), start=i) for i in range(3)]
        result = score.score_cut(cut(row()), labels)
        self.assertEqual(result["totals"]["C"], 0)
        self.assertEqual(result["totals"]["missed_true_sites"], 3)
        self.assertEqual(result["unknown_assignment"][0]["minimum_multiplicity_deficit"], 2)

    def test_wrong_status_and_missing_platform_status(self):
        status = row()
        status["meta"] = {"link_status": "platform"}
        self.assertEqual(score.score_cut(cut(status), [label("shadow")])
                         ["label_verdicts"], {"shadow": "W"})
        builtin = label("platform")
        builtin["targets"] = [{"name": "len", "kind": "builtin"}]
        builtin["meta"] = {"link_status": "platform"}
        result = score.score_cut(cut(row(target="builtin::go::len")), [builtin])
        self.assertEqual(result["label_verdicts"], {"platform": "W"})

    def test_wrong_slot_and_access_role(self):
        for kind, k, wanted, wrong in (("arg_of", "arg_position", 0, 1),
                                       ("accesses_field", "access", "read", "write")):
            x, r = label("typed", kind), row(kind)
            x["meta"], r["meta"] = {k: wanted}, {k: wrong}
            self.assertEqual(score.score_cut(cut(r), [x])["label_verdicts"], {"typed": "W"})

    def test_member_of_scores_only_rows_from_the_label_source(self):
        # A receiver parameter's member_of row at the method's line is another
        # node's correct membership, not a claim about the method's owner.
        param = row("member_of", "x.go::F")
        param["from"] = "x.go::F#param:owner"
        result = score.score_cut(cut(row("member_of"), param), [label("owner", "member_of")])
        self.assertEqual(result["label_verdicts"], {"owner": "C"})
        self.assertEqual(result["contradictions"], [])
        self.assertEqual(result["unscored_rows"], {"member_of": 1})
        # The label's own source pointing at a phantom owner stays wrong.
        phantom = score.score_cut(cut(row("member_of", "x.go::Owner"), param),
                                  [label("phantom", "member_of")])
        self.assertEqual(phantom["label_verdicts"], {"phantom": "W"})
        # Other relations keep counting an unattributable row against the bucket.
        other = row()
        other["from"] = "x.go::F#param:owner"
        self.assertEqual(score.score_cut(cut(row(), other), [label("calls")])
                         ["label_verdicts"], {"calls": "W"})

    def test_member_of_origins_ignore_receiver_row(self):
        owner = row("member_of")
        receiver = row("member_of", "x.go::F")
        receiver["from"] = "x.go::F#param:owner"
        receiver["origin"] = "ast"
        for edges, verdict, origin in (
            ((owner, receiver), "C", "ast_resolved"),
            ((receiver,), "U", "<no-row>"),
        ):
            with self.subTest(verdict=verdict):
                observed = cut(*edges)
                observed["nodes"][receiver["from"]] = {
                    "kind": "param", "file_path": "x.go", "name": "owner",
                }
                result = score.score_cut(
                    observed, [label("owner", "member_of")]
                )
                self.assertEqual(result["label_verdicts"], {"owner": verdict})
                self.assertEqual(result["unscored_rows"], {"member_of": 1})
                self.assertEqual(result["raw_row_origins"]["ast"], 1)
                self.assertEqual(
                    result["label_origin_sets"], {"owner": [origin]}
                )
                self.assertEqual(
                    [(s["origin_set"], s[verdict]) for s in result["strata"]],
                    [((origin,), 1)],
                )

    def test_fallback_includes_unlabelled_rows_outside_selected_files(self):
        other = row("annotated")
        other["file_path"] = "elsewhere.go"
        result = score.score_cut(cut(row(), other), [label("neutral")])
        self.assertEqual(result["unlabelled_election_tripwire"], [other])
        self.assertEqual(result["precision_scope"]["annotated"], "Unambiguous form only")

    def test_repeat_slots_at_relations_with_empty_file_graph(self):
        spec, raw = raw_receipt()
        rel, ls = repeat_relations()
        out = score.first_offer(raw, spec, rel, ls)
        self.assertEqual(out["file_graph_row_count"], 0)
        self.assertEqual(out["raw_offer_count"], 4)
        self.assertEqual(out["observed_distinct_slots"], 3)
        self.assertEqual(out["missing_slots"], [])
        bad = deepcopy(raw)
        bad["offers"][0], bad["offers"][1] = bad["offers"][1], bad["offers"][0]
        with self.assertRaisesRegex(score.Refuse, "order/slot mismatch"):
            score.first_offer(bad, spec, rel, ls)

    def test_repeat_reports_missing_a_slot_1(self):
        spec, raw = raw_receipt()
        rel, ls = repeat_relations()
        del rel["edges"][1]
        out = score.first_offer(raw, spec, rel, ls)
        self.assertEqual(out["observed_distinct_slots"], 2)
        self.assertEqual(out["missing_slots"], [
            {"source": "a", "slot": 1, "from_id": "flow.go::Flow#param:a"}
        ])
        bad = deepcopy(rel)
        bad["edges"][0]["to"] = "target.go::Pair#param:y"
        out = score.first_offer(raw, spec, bad, ls)
        self.assertEqual(len(out["unexpected_rows"]), 1)
        self.assertEqual(len(out["missing_slots"]), 2)

    def test_mutating_roster_cannot_repin_it(self):
        roster = Path(__file__).parent / "roster"
        member = roster / "labels-core.json"
        pin = score.PINS[member.name]
        valid = score.read_json(member, pin)
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / member.name
            for ls in (valid["labels"][:-1], valid["labels"] + valid["labels"][:1]):
                mutated = {**valid, "count": len(ls), "labels": ls}
                out.write_text(json.dumps(mutated))
                with self.assertRaisesRegex(score.Refuse, "digest refusal"):
                    score.read_json(out, pin)

    def test_wrong_h_wrong_manifest_and_empty_cut(self):
        base = {"schema": "p2-product/v1", "variant": "v", "manifest": "fixture",
                "identity": {"P2_H": "abc"}, "stages": [],
                "product_selector": "^TestP2ProductCapture$",
                "child_selector": "^TestRebuildBuildChildEntry$",
                "binary_sha256": "b" * 64, "compiler": "go1.27.3", "platform": "linux/amd64"}
        for spec, identity, reason in (
            ({"manifest_sha256": "fixture"}, {"P2_H": "def"}, "wrong Product H"),
            ({"manifest_sha256": "changed"}, {"P2_H": "abc"}, "wrong Product manifest"),
            ({"manifest_sha256": "fixture"}, {"P2_H": "abc"}, "missing/failed Product stage"),
        ):
            with self.assertRaisesRegex(score.Refuse, reason):
                score.check_identity(base, "v", spec, identity)


    def test_nonadmitted_file_and_duplicate_key(self):
        c = cut(row())
        c["nodes"].pop("z.go::T")
        c.update({
            "files": [{"Path": "x.go", "Language": "go", "Size": 1,
                       "Kind": ord("f"), "Content": [1] * 32,
                       "Extractor": [1] * 32}],
            "source_sha256": {"x.go": "a" * 64}, "coverage": {"x.go": None},
            "publication": {"Version": [1] * 32, "WitnessDigest": [1] * 32,
                            "Incarnation": "test"},
            "witness": {"Stage": 3, "Input": [1] * 32, "FrozenInputs": [1] * 32,
                        "Recipe": [1] * 32, "Relations": {"IsolationChecked": True}},
        })
        spec = {"files": {"x.go": {"sha256": "a" * 64, "bytes": 1}},
                "expected_recording_files": ["x.go"]}
        score.check_cut(c, "v", spec, [label("neutral")])
        with self.assertRaisesRegex(score.Refuse, "nonadmitted recording file"):
            score.check_cut(c, "v", {**spec, "expected_recording_files": ["missing.go"]}, [])
        c["edges"].append(deepcopy(c["edges"][0]))
        with self.assertRaisesRegex(score.Refuse, "duplicate persisted edge key"):
            score.check_cut(c, "v", spec, [label("neutral")])

    def test_mixed_coverage_must_flip_with_the_held_file(self):
        want = {"Languages": ["json"], "Affected": [{
            "FilePath": "caller.ts", "SupportedLanguage": "typescript",
            "DeferredLanguage": "json", "Cause": "ts-alias", "Count": 1,
        }]}
        c = cut()
        c["nodes"] = {}
        c.update({
            "files": [{"Path": p, "Language": "typescript", "Size": 1,
                       "Kind": ord("f"), "Content": [1] * 32, "Extractor": [1] * 32}
                      for p in ("caller.ts", "unrelated.ts")],
            "source_sha256": {"caller.ts": "a" * 64, "unrelated.ts": "a" * 64},
            "coverage": {"caller.ts": want, "unrelated.ts": None},
            "publication": {"Version": [1] * 32, "WitnessDigest": [1] * 32,
                            "Incarnation": "test"},
            "witness": {"Stage": 3, "Input": [1] * 32, "FrozenInputs": [1] * 32,
                        "Recipe": [1] * 32, "Relations": {"IsolationChecked": True}},
        })
        spec = {"files": {p: {"sha256": "a" * 64, "bytes": 1}
                          for p in ("caller.ts", "unrelated.ts")},
                "expected_recording_files": ["caller.ts", "unrelated.ts"]}
        score.check_cut(c, "mixed-held", spec, [])
        with self.assertRaisesRegex(score.Refuse, "stale affected scope"):
            score.check_cut(c, "mixed-clear", spec, [])
        c["coverage"]["caller.ts"] = None
        score.check_cut(c, "mixed-clear", spec, [])
        with self.assertRaisesRegex(score.Refuse, "false completeness"):
            score.check_cut(c, "mixed-held", spec, [])


    def test_symbol_matches_and_all_negative_controls(self):
        roster = Path(__file__).parent / "roster"
        labels = score.read_json(roster / "labels-core.json",
                                 score.PINS["labels-core.json"])["labels"]
        cohort = {x["match_control"]: x for x in labels
                  if x["relation"] == "matches"}
        self.assertEqual(set(cohort), {"unique", "dynamic-path",
                         "skip-empty-symbol", "skip-self-pair",
                         "ambiguous-two-providers"})
        unique = cohort["unique"]
        ids = {x["id"] for x in cohort.values()}
        c = cut()
        missing_stage = score.score_cut(c, list(cohort.values()))
        self.assertEqual(set(missing_stage["not_yet_published_label_ids"]), ids)
        c["stage"] = "contracts"
        absent = score.score_cut(c, list(cohort.values()))
        self.assertEqual(absent["totals"]["missed_true_sites"], 1)
        self.assertEqual(absent["label_verdicts"][unique["id"]], "U")
        self.assertEqual(len(absent["mandatory_failures"]), 1)

        def node(d):
            eid = d["path"] + "::" + d["text"]
            return eid, {"id": eid, "kind": "function", "name": d["text"],
                         "file_path": d["path"], "start_line": d["line"]}

        def recorded(label, source, target):
            fr, a = node(source)
            to, b = node(target)
            c["nodes"].update({fr: a, to: b})
            return {**row("matches", to, label["site"]["line"]),
                    "from": fr, "file_path": label["site"]["path"]}

        correct = recorded(unique, unique["source"], unique["targets"][0])
        for stage in ("contracts", "search"):
            c["stage"] = stage
            for meta in (None, {"irrelevant": True}):
                c["edges"] = [{**correct, "meta": meta}]
                result = score.score_cut(c, list(cohort.values()))
                self.assertEqual(result["label_verdicts"][unique["id"]], "C")
                self.assertFalse(result["mandatory_failures"])
        wrong = recorded(unique, unique["source"], unique["wrong_target"])
        for bad in (wrong, {**correct, "cross_repo": True},
                    {**correct, "to": correct["from"]}):
            c["edges"] = [bad]
            self.assertEqual(score.score_cut(c, list(cohort.values()))
                             ["label_verdicts"][unique["id"]], "W")
        c["edges"] = [{**correct, "line": 99}]
        result = score.score_cut(c, list(cohort.values()))
        self.assertEqual(result["totals"]["missed_true_sites"], 1)
        self.assertTrue(result["contradictions"])

        for kind in ("dynamic-path", "skip-empty-symbol", "skip-self-pair",
                     "ambiguous-two-providers"):
            x = cohort[kind]
            source = x["source"] if kind != "skip-empty-symbol" else unique["source"]
            targets = x.get("provider_candidates") or [x["wrong_target"]]
            c["edges"] = [correct] + [recorded(x, source, t) for t in targets]
            result = score.score_cut(c, list(cohort.values()))
            self.assertEqual(result["label_verdicts"][x["id"]], "W", kind)
            self.assertEqual(result["label_verdicts"][unique["id"]], "C", kind)
        x = cohort["ambiguous-two-providers"]
        unknown = recorded(x, x["source"], x["provider_candidates"][0])
        c["edges"] = [correct, {**unknown, "to": "unresolved::duplicate"}]
        result = score.score_cut(c, list(cohort.values()))
        self.assertEqual(result["label_verdicts"][x["id"]], "U")
        self.assertFalse(result["mandatory_failures"])


class ClosureReceiptTest(unittest.TestCase):
    def run_closure_score(self, change=None):
        roster = Path(__file__).parent / "roster"
        variants, labels = score.load_roster(roster, "all")
        roots = {v for v in variants if v.startswith("closure-")}
        cases = {v.removeprefix("closure-"): v for v in roots}
        custody = {"schema": "p2-run-custody/v2", "identity": {
            "P2_REPOSITORY": "fork/gortex", "P2_RUN": "12", "P2_ATTEMPT": "1",
            "P2_JOB": "capture (ubuntu-24.04)", "P2_H": "a" * 40,
            "P2_TREE": "b" * 40, "P2_EXECUTION": "c" * 40,
            "P2_RECIPE_SHA": "d" * 64}, "product_sha256": {}, "go_facts_sha256": {}}
        identity = custody["identity"]
        publication = {"Version": [1] * 32, "WitnessDigest": [1] * 32,
                       "Incarnation": "test"}
        witness = {"Stage": 3, "Input": [1] * 32, "Recipe": [1] * 32,
                   "FrozenInputs": [1] * 32, "Profile": 1,
                   "Relations": {"IsolationChecked": True}}
        tools = score.read_json(roster / "ts-toolchain.json")
        libs = tools["compiler_and_lib_sha256"]
        runtime = {"platform": "linux", "arch": "x64", "node": "v" + tools["node"]["version"],
                   "node_sha256": "e" * 64, "compiler": tools["version"],
                   "compiler_sha256": libs["package/lib/typescript.js"],
                   "libs": {"package/lib/lib.d.ts": libs["package/lib/lib.d.ts"]}}
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            product = root / "files" / "product"
            product.mkdir(parents=True)
            facts_dir = product.parent / "closure-facts"
            facts_dir.mkdir()
            go = product.parent / "go-facts"
            go.mkdir()

            def write(path, doc):
                data = score.canonical(doc)
                path.write_bytes(data)
                return score.digest(data)

            for v in score.GO_ROOTS:
                file = go / f"{v}.json"
                doc = {"schema": "p2-go-facts/v2", "identity": identity, "version": "go1.27.3",
                       "os": "linux", "arch": "amd64", "diagnostics": [],
                       "loader": "go/importer:source", "facts": [{"site": {"path": "x.go",
                                                                         "start": 0, "end": 1}}],
                       "files": {p: f["sha256"] for p, f in variants[v]["files"].items()}}
                custody["go_facts_sha256"][file.name] = write(file, doc)
            ts = product.parent / "ts-facts.json"
            ts_files = variants["ts"]["files"]
            legacy_receipt = {**runtime, "schema": "p2-ts-facts/v2",
                              "identity": identity, "files": ts_files,
                              "config": ts_files["tsconfig.json"]["sha256"],
                              "diagnostics": [], "facts": [
                                  {"site": {"path": "x.ts", "start": 0, "end": 1}}]}
            if change == "unknown legacy library":
                legacy_receipt["libs"] = {"unknown.d.ts": None}
            custody["ts_facts_sha256"] = write(ts, legacy_receipt)
            for case, v in sorted(cases.items()):
                x, = labels[v]
                files = variants[v]["files"]
                site = x["site"]
                caller = site["path"]
                expect = score.read_json(roster.parent / "closure-witness" /
                                         "compiler-fixtures" / case / "expect.json")
                calls = [{"role": "call", "site": site, "objects": [
                    {"declaration": target} for target in x["targets"]]}]
                diagnostics = []
                if not x["targets"]:
                    literal = {"relativeRootMissDecoy": b"'../lib/u'",
                               "primeNodePrefix": b"'node:fs'"}[case]
                    start = (roster / "fixtures" / v / caller).read_bytes().index(literal)
                    calls.append({"role": "module", "target": None,
                                  "site": {"path": caller, "start": start,
                                           "end": start + len(literal)}})
                    code, = expect["diagnostic_codes"]
                    diagnostics = [{"code": code, "path": caller, "start": start,
                                    "length": len(literal)}]
                write(facts_dir / f"{case}.json", {**runtime, "schema": "p2-ts-facts/v1",
                    "files": files, "config": files["tsconfig.json"]["sha256"],
                    "expectation": expect, "facts": calls, "diagnostics": diagnostics})
                f = files[caller]
                chosen = {"stage": "relations", "files": [{"Path": caller, "Language": "typescript",
                    "Size": f["bytes"], "Kind": ord("f"), "Content": [1] * 32, "Extractor": [1] * 32}],
                    "source_sha256": {caller: f["sha256"]}, "coverage": {caller: None},
                    "publication": publication, "witness": witness, "edges": [], "nodes": {}}
                if x["mandatory"]:
                    target, = x["targets"]
                    dst = f'{target["path"]}::{target["text"]}'
                    chosen["edges"] = [{**row(target=dst, line=site["line"]),
                                         "file_path": caller, "from": caller}]
                    chosen["nodes"] = {caller: {"id": caller, "kind": "file"}, dst: {
                        "id": dst, "name": target["text"], "kind": "function",
                        "file_path": target["path"], "start_line": target["line"]}}
                reopened = {**chosen, "stage": "search",
                            "publication": {**publication, "WitnessDigest": [2] * 32},
                            "witness": {**witness, "Stage": 5}}
                path = product / f"{v}.json"
                custody["product_sha256"][path.name] = write(path, {"schema": "p2-product/v1",
                    "variant": v, "identity": identity, "manifest": variants[v]["manifest_sha256"],
                    "product_selector": "^TestP2ProductCapture$", "child_selector": "^TestRebuildBuildChildEntry$",
                    "platform": "linux/amd64", "compiler": "go1.27.3", "binary_sha256": "b" * 64,
                    "stages": list(score.STAGES), "cuts": [chosen, reopened], "raw_first_offer": None})
            victim = facts_dir / "directNamed.json"
            if change == "swap":
                victim.write_bytes((facts_dir / "barrel.json").read_bytes())
            if change in {"unknown library", "declaration"}:
                doc = score.read_json(victim)
                if change == "unknown library":
                    doc["libs"] = {"unknown.d.ts": None}
                else:
                    doc["facts"][0]["objects"][0]["declaration"]["start"] += 1
                write(victim, doc)
            if change == "module fact":
                path = facts_dir / "primeNodePrefix.json"
                doc = score.read_json(path)
                module, = (f for f in doc["facts"] if f["role"] == "module")
                module["site"]["start"] += 1
                module["site"]["end"] += 1
                write(path, doc)
            if change in {"relative import code", "node import code"}:
                case, code = ("relativeRootMissDecoy", 2591) if change == "relative import code" else ("primeNodePrefix", 2307)
                path = facts_dir / f"{case}.json"
                doc = score.read_json(path)
                doc["diagnostics"][0]["code"] = code
                write(path, doc)
            if change == "diagnostic":
                path = facts_dir / "primeNodePrefix.json"
                doc = score.read_json(path)
                doc["diagnostics"][0]["start"] += 1
                write(path, doc)
            manifest = root / "MANIFEST.json"
            members = [{"path": p.relative_to(product.parent).as_posix(), "size": p.stat().st_size,
                        "sha256": score.digest(p.read_bytes())}
                       for p in sorted([ts, *product.iterdir(), *facts_dir.iterdir(), *go.iterdir()])]
            custody["artifact_manifest_sha256"] = write(manifest, {
                "schema": "fork-p2-evidence/v1", "slice": "all", "recipe_outcome": "success",
                "repository": "fork/gortex", "run_id": 13 if change == "run" else 12,
                "run_attempt": 1, "job": identity["P2_JOB"],
                "head_under_test": identity["P2_H"], "tree_under_test": identity["P2_TREE"],
                "workflow_commit": identity["P2_EXECUTION"], "recipe_sha256": identity["P2_RECIPE_SHA"],
                "files": members})
            if change == "missing":
                victim.unlink()
            cust = root / "custody.json"
            args = ["score.py", str(roster), str(go), "--ts-file", str(ts), "--product", str(product),
                    "--artifact-manifest", str(manifest), "--custody", str(cust),
                    "--custody-sha256", write(cust, custody)]
            # Use the real legacy validator with synthetic compiler receipts only.
            # Select the closure Product cohort separately so no unrelated truth facts are invented.
            legacy_labels = {v: [] for v in variants}
            check_legacy = score.check_truth

            def validate_legacy(root, _selected, _labels, go_dir, ts_file,
                                run_custody):
                return check_legacy(root, variants, legacy_labels, go_dir,
                                    ts_file, run_custody)

            selected = {v: variants[v] for v in roots}
            selected_labels = {v: labels[v] for v in roots}
            report = score.score(selected, selected_labels, product, custody, {"source_variant": "gp"})
            self.assertTrue(report["mandatory_pass"])
            stdout, stderr = io.StringIO(), io.StringIO()
            with patch.object(sys, "argv", args), \
                 patch.object(score, "load_roster", return_value=(selected, selected_labels)), \
                 patch.object(score, "check_truth", side_effect=validate_legacy), \
                 redirect_stdout(stdout), redirect_stderr(stderr):
                try:
                    status = score.main()
                except SystemExit as error:
                    status = error.code
            return status, stdout.getvalue(), stderr.getvalue()

    def test_missing_closure_receipt_refuses(self):
        self.assertEqual(self.run_closure_score("missing"),
                         (2, "", "P2 evidence refused: missing directNamed.json\n"))

    def test_swapped_closure_receipt_refuses(self):
        self.assertEqual(self.run_closure_score("swap"),
                         (2, "", "P2 evidence refused: closure case/expectation directNamed\n"))

    def test_unknown_closure_library_refuses(self):
        self.assertEqual(self.run_closure_score("unknown library"),
                         (2, "", "P2 evidence refused: closure compiler "
                                 "runtime/library hashes directNamed\n"))

    def test_unknown_legacy_ts_library_refuses(self):
        self.assertEqual(self.run_closure_score("unknown legacy library"),
                         (2, "", "P2 evidence refused: TS compiler inputs\n"))

    def test_shifted_closure_declaration_refuses(self):
        self.assertEqual(self.run_closure_score("declaration"),
                         (2, "", "P2 evidence refused: closure declaration span "
                                 "directNamed\n"))

    def test_wrong_closure_diagnostic_code_refuses(self):
        for change, case in [("relative import code", "relativeRootMissDecoy"),
                             ("node import code", "primeNodePrefix")]:
            with self.subTest(case=case):
                self.assertEqual(self.run_closure_score(change),
                                 (2, "", f"P2 evidence refused: closure diagnostic codes {case}\n"))

    def test_shifted_closure_diagnostic_refuses(self):
        self.assertEqual(self.run_closure_score("diagnostic"),
                         (2, "", "P2 evidence refused: closure unresolved "
                                 "import diagnostic primeNodePrefix\n"))

    def test_shifted_closure_module_fact_refuses(self):
        self.assertEqual(self.run_closure_score("module fact"),
                         (2, "", "P2 evidence refused: closure unresolved "
                                 "import diagnostic primeNodePrefix\n"))

    def test_wrong_closure_run_refuses(self):
        self.assertEqual(self.run_closure_score("run"),
                         (2, "", "P2 evidence refused: closure artifact "
                                 "run/head identity\n"))

    def test_matching_closure_receipts_score(self):
        status, stdout, stderr = self.run_closure_score()
        self.assertEqual((status, stderr), (0, ""))
        self.assertTrue(json.loads(stdout)["compiler_truth_verified"])


class ReviewGuardTest(unittest.TestCase):
    def test_partial_identifier_rejected(self):
        source = {"x.go": b"type Runner interface { Run() }"}
        part = {"path": "x.go", "line": 1, "text": "Run",
                "start": 5, "end": 8, "column": 6}
        with self.assertRaisesRegex(score.Refuse, "partial identifier"):
            score.valid_span(source, part)
        score.valid_span(source, {**part, "start": 24, "end": 27, "column": 25})

    def test_parameter_owner_and_process_target(self):
        sites = {"path": "x.go", "start": 1, "end": 2}
        dst = {"path": "x.go", "start": 3, "end": 4}
        fact = {"role": "parameter-owner", "object": {"declaration": sites},
                "auxiliary": {"declaration": dst}}
        param = {"relation": "param_of", "site": sites,
                 "source": sites, "targets": [dst]}
        index = {score.span_key(sites): [fact]}
        self.assertTrue(score.go_truth(param, index))
        swapped = {**dst, "start": 5, "end": 6}
        self.assertFalse(score.go_truth({**param, "targets": [swapped]}, index))
        proc = {**param, "relation": "executes_process",
                "targets": [{"kind": "process", "name": "os/exec"}]}
        calls = {score.span_key(sites): [
            {"role": "call", "object": {"name": "Command", "package": "os/exec"}}
        ]}
        self.assertTrue(score.go_truth(proc, calls))
        self.assertFalse(score.go_truth({**proc, "targets": [
            {"kind": "process", "name": "os"}
        ]}, calls))

    def test_worker_refusal_invalidates_evidence(self):
        identity = {"P2_REPOSITORY": "fork/gortex", "P2_RUN": "12",
                    "P2_ATTEMPT": "1", "P2_JOB": "34", "P2_H": "a" * 40,
                    "P2_TREE": "b" * 40, "P2_EXECUTION": "c" * 40,
                    "P2_RECIPE_SHA": "d" * 64}
        spec = {"files": {"x.go": {"sha256": "a" * 64, "bytes": 1}},
                "expected_recording_files": ["x.go"], "manifest_sha256": "f"}
        base = {"schema": "p2-product/v1", "identity": identity,
                "manifest": "f", "product_selector": "^TestP2ProductCapture$",
                "child_selector": "^TestRebuildBuildChildEntry$",
                "platform": "linux/amd64", "compiler": "go1.27.3",
                "binary_sha256": "a" * 64, "raw_first_offer": None}
        rel = cut(row())
        del rel["nodes"]["z.go::T"]
        f = {"Path": "x.go", "Language": "go", "Size": 1,
             "Kind": ord("f"), "Content": [1] * 32, "Extractor": [1] * 32}
        rel.update(files=[f], source_sha256={"x.go": "a" * 64},
                   coverage={"x.go": None}, publication={
                       "Version": [1] * 32, "WitnessDigest": [1] * 32,
                       "Incarnation": "test"}, witness={
                           "Stage": 3, "Input": [1] * 32, "Recipe": [1] * 32,
                           "FrozenInputs": [1] * 32, "Profile": 1,
                           "Relations": {"IsolationChecked": True}})
        search = deepcopy(rel)
        search.update(stage="search")
        search["witness"]["Stage"] = 5
        search["publication"]["WitnessDigest"] = [2] * 32
        healthy = {**base, "variant": "z-healthy", "cuts": [rel, search],
                   "stages": list(score.STAGES)}
        refusal = {"code": "jsts-import-closure", "detail":
                   'rebuild main resolution rule not implemented: JS/TS import closure '
                   'for "neutral" in "unrelated.ts"'}
        bad = {**base, "variant": "mixed-clear", "cuts": None,
               "stages": list(score.STAGES[:2]), "worker_refusal": refusal}
        sites = {"mixed-clear": [label("unrun"), {**label("optional"), "mandatory": False}],
                 "z-healthy": [label("observed")]}
        for v, xs in sites.items():
            for x in xs:
                x["variant"] = v
                x["basis"] = "hand-test-only"
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            pins = {}
            for doc in (bad, healthy):
                name = doc["variant"] + ".json"
                data = json.dumps(doc).encode()
                (root / name).write_bytes(data)
                pins[name] = score.digest(data)
            custody = {"schema": "p2-run-custody/v2", "identity": identity,
                       "product_sha256": pins}
            with self.assertRaisesRegex(score.Refuse, "unexpected worker refusal"):
                score.score(dict.fromkeys(sites, spec), sites, root, custody,
                            {"source_variant": "gp"})
        for malformed in ({**healthy, "worker_refusal": refusal},
                          {**bad, "stages": list(score.STAGES[:3])},
                          {**bad, "worker_refusal": {**refusal, "detail": "timeout"}},
                          {**bad, "cuts": [rel]}):
            with self.assertRaisesRegex(score.Refuse, "unexpected worker refusal"):
                score.check_identity(malformed, malformed["variant"], spec, identity)

    def test_fixture_envelope_materializes_exact_go_bytes(self):
        roster = Path(__file__).parent / "roster"
        source = roster / "fixtures" / "gp" / "flow.go.txt"
        raw = source.read_bytes()
        self.assertIn(b"Pair(a,a); Pair(a,b)", raw.splitlines()[9])
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "prepared"
            score.materialize_fixtures(roster, root)
            self.assertEqual((root / "gp" / "flow.go").read_bytes(), raw)
            self.assertFalse((root / "gp" / "flow.go.txt").exists())
            ordinary = Path("gp/target.go")
            self.assertEqual((root / ordinary).read_bytes(),
                             (roster / "fixtures" / ordinary).read_bytes())
            with self.assertRaises(FileExistsError):
                score.materialize_fixtures(roster, root)

    def test_fixture_envelope_refuses_extra_symlink_and_changed_bytes(self):
        roster = Path(__file__).parent / "roster"
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "roster"
            shutil.copytree(roster, root)
            dest = Path(tmp) / "prepared"
            source = root / "fixtures" / "gp" / "flow.go.txt"
            raw = source.read_bytes()
            source.write_bytes(raw.replace(b"Pair(a,a)", b"Pair(a,b)", 1))
            with self.assertRaisesRegex(score.Refuse, "gp source digest flow.go"):
                score.materialize_fixtures(root, dest)
            self.assertFalse(dest.exists())
            original = Path(tmp) / "original.txt"
            original.write_bytes(raw)
            source.unlink()
            source.symlink_to(original)
            with self.assertRaisesRegex(score.Refuse, "source type"):
                score.materialize_fixtures(root, dest)
            self.assertFalse(dest.exists())
            source.unlink()
            source.write_bytes(raw)
            source.with_suffix("").write_bytes(raw)
            with self.assertRaisesRegex(score.Refuse, "gp source inventory"):
                score.materialize_fixtures(root, dest)
            self.assertFalse(dest.exists())

    def test_symbol_is_checks_path_for_path_only_target(self):
        symbol = {"name": "F", "declaration": {"path": "real.go"}}
        self.assertTrue(score.symbol_is(symbol, {"name": "F", "path": "real.go"}))
        self.assertFalse(score.symbol_is(symbol, {"name": "F", "path": "wrong.go"}))

    def test_compiler_receipt_pin_and_identity(self):
        identity = {"P2_H": "a" * 40}
        with tempfile.TemporaryDirectory() as tmp:
            file = Path(tmp) / "witness.json"
            body = json.dumps({"identity": identity}).encode()
            file.write_bytes(body)
            pin = score.digest(body)
            score.compiler_receipt(file, pin, identity)
            with self.assertRaisesRegex(score.Refuse, "missing or invalid compiler pin"):
                score.compiler_receipt(file, None, identity)
            with self.assertRaisesRegex(score.Refuse, "compiler run/head identity"):
                score.compiler_receipt(file, pin, {"P2_H": "b" * 40})
            file.write_bytes(body + b"\n")
            with self.assertRaisesRegex(score.Refuse, "digest refusal"):
                score.compiler_receipt(file, pin, identity)

    def test_guard_nonadmitted_label_file(self):
        f = {"Path": "x.go", "Language": "go", "Size": 1,
             "Kind": ord("f"), "Content": [1] * 32, "Extractor": [1] * 32}
        spec = {"files": {"x.go": {"sha256": "a" * 64, "bytes": 1}},
                "expected_recording_files": ["x.go"]}
        c = cut()
        c.update(files=[f], source_sha256={"x.go": "a" * 64}, nodes={},
                 coverage={"x.go": None}, publication={
                     "Version": [1] * 32, "WitnessDigest": [1] * 32,
                     "Incarnation": "test"}, witness={
                         "Stage": 3, "Input": [1] * 32, "FrozenInputs": [1] * 32,
                         "Recipe": [1] * 32, "Relations": {"IsolationChecked": True}})
        x = label("site")
        score.check_cut(c, "v", spec, [x])
        x["site"]["path"] = "not-admitted.go"
        with self.assertRaisesRegex(score.Refuse, "nonadmitted label file"):
            score.check_cut(c, "v", spec, [x])

    def test_guard_duplicate_site(self):
        roster = Path(__file__).parent / "roster"
        source_path = roster / "labels-core.json"
        doc = score.read_json(source_path, score.PINS[source_path.name])
        copy = deepcopy(doc["labels"][0])
        copy["id"] = "different-id-at-the-same-site"
        doc["labels"][1] = copy
        read = score.read_json

        def controlled_read(file, pin=None):
            # Enter the guard with a coherent outer seal and a semantic duplicate.
            return doc if file == source_path else read(file, pin)

        with patch.object(score, "read_json", side_effect=controlled_read):
            with self.assertRaisesRegex(score.Refuse, "duplicate site"):
                score.load_roster(roster, "core")

    def test_guard_stale_projection_contradiction(self):
        x = label("stale", "models_table")
        x["forbid_stale_projection"] = {"file": "x.go", "line": 5,
            "target": {"kind": "function", "path": "z.go", "text": "T", "line": 2}}
        correct = row("models_table")
        clean = score.score_cut(cut(correct), [x])
        self.assertEqual(clean["label_verdicts"]["stale"], "C")
        stale = row("models_table", "z.go::T", 5)
        bad = score.score_cut(cut(correct, stale), [x])
        self.assertEqual(bad["label_verdicts"]["stale"], "W")
        self.assertEqual(bad["contradictions"], [score.row_key(stale)])

    def test_guard_equal_admission_across_cuts(self):
        identity = {"P2_H": "a" * 40}
        w = dict.fromkeys(("Input", "Recipe", "FrozenInputs", "Profile", "Relations"))
        rel = {"stage": "relations", "files": [{"Path": "x.go"}],
               "source_sha256": {"x.go": "a" * 64}, "witness": w,
               "publication": {"Version": [1] * 32, "WitnessDigest": [1] * 32}}
        search = deepcopy(rel)
        search.update(stage="search", publication={
            "Version": [1] * 32, "WitnessDigest": [2] * 32})
        doc = {"schema": "p2-product/v1", "variant": "v", "identity": identity,
               "manifest": "f", "product_selector": "^TestP2ProductCapture$",
               "child_selector": "^TestRebuildBuildChildEntry$",
               "platform": "linux/amd64", "compiler": "go1.27.3",
               "binary_sha256": "a" * 64, "stages": list(score.STAGES),
               "cuts": [rel, search]}
        spec = {"manifest_sha256": "f"}
        score.check_identity(doc, "v", spec, identity)
        search["files"].append({"Path": "y.go"})
        search["source_sha256"]["y.go"] = "b" * 64
        with self.assertRaisesRegex(score.Refuse, "admitted input changed across cuts"):
            score.check_identity(doc, "v", spec, identity)

    def test_strata_keep_language_and_truth_basis_separate(self):
        a = {**label("js"), "language": "js", "basis": "hand-js"}
        b = {**label("ts"), "language": "ts", "basis": "hand-ts"}
        c = {**label("compiler"), "language": "ts", "basis": "ts-compiler"}
        ls = [a, b, c]
        result = score.score_strata(ls, {x["id"]: "U" for x in ls},
                                    {x["id"]: ["<no-row>"] for x in ls})
        self.assertEqual({(r["language"], r["basis"]) for r in result},
                         {("js", "hand"), ("ts", "hand"), ("ts", "ts-compiler")})
        self.assertEqual(sum(r["L"] for r in result), 3)

    def test_guard_run_object_pins(self):
        identity = {"P2_REPOSITORY": "fork/gortex", "P2_RUN": "12",
                    "P2_ATTEMPT": "1", "P2_JOB": "34", "P2_H": "a" * 40,
                    "P2_TREE": "b" * 40, "P2_EXECUTION": "c" * 40,
                    "P2_RECIPE_SHA": "d" * 64}
        doc = {"schema": "p2-run-custody/v2", "identity": identity}
        self.assertEqual(score.check_custody(doc), identity)
        identity["P2_TREE"] = "nonempty-but-not-an-object-id"
        with self.assertRaisesRegex(score.Refuse, "run object pins"):
            score.check_custody(doc)


if __name__ == "__main__":
    unittest.main()
