"""Score sealed occurrence labels against independently verified P2 receipts."""

import argparse
from collections import Counter, defaultdict
import hashlib
import json
from pathlib import Path
import re


PINS = {'README.md': '178938846c994479bc2f3ab97a74f7072e5d7a46c35c6442a302b3ea4aa510f8', 'SHA256SUMS': '51cc5240a1cd0258301f87b4e6536130c8190fa6c580489b74a5991d1bb9d902', 'family-inventory.json': '4c371757b4b7003a1f2625acf5b867bbc6ae6c4338caf4a70821eff697392e3f', 'labels-core.json': 'afb28da40a7d63d5f45bd27bb6457b12c239b49d53c2ad8ccf9be53fc0e20870', 'labels-ts-compiler.json': 'b64871e261e6abf0cb33395ad332b45859bd7b4b6702905438e3a11774961014', 'manifest.json': '74aba2712509ed616e90b9823de0ff77acfd3e18458db42da159168375ea1a85', 'node-SHASUMS256.txt': '41f4c8ff7c0634558469d6f6c8744cecf417d3fd0aed5c57b3c2c571335a62dc', 'p0-authority.json': '85921b9d131c642d8066aa9d8bdb9ea2c629bc9f08e9185112162e944e6cab06', 'repeat-key-truth.json': '3fd0ce26ca1f31d9a405112fd833e08f696a7a66d59c3e1ca16a5d16f8ed5a0d', 'ts-toolchain.json': '4c2272fb9ff7ca19a791cb9126108ee070d7ba1a221a68f6d25006ca52f59813'}
STAGES = ("manifest", "file_graph", "relations", "contracts", "derived", "search")
GO_ROOTS = {"gp", "gp-extra", "lane-mini", "d131-valid", "d131-go-no-pending"}
OUTSIDE = {
    "annotated": "A pending target could take rebuild-only default name "
    "election, but no fixture gives a labelable two-candidate annotation.",
    "param_of": "A pending target could take rebuild-only default name "
    "election, but no fixture gives a labelable two-candidate owner.",
    "accesses_field": "TypeScript property nodes are variables, not fields.",
}
PRECISION_SCOPE = {
    kind: "Unambiguous form only" for kind in ("annotated", "param_of")
}


class Refuse(ValueError):
    """The evidence is invalid; no score follows."""


def require(condition: bool, reason: str) -> None:
    if not condition:
        raise Refuse(reason)


def digest(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def pairs(items: list) -> dict:
    obj = dict(items)
    require(len(obj) == len(items), "duplicate JSON key")
    return obj


def invalid_constant(value: str) -> None:
    raise Refuse(f"invalid JSON number {value}")


def read_json(file: Path, pin: str | None = None) -> dict | list:
    require(file.is_file() and not file.is_symlink(), f"missing {file.name}")
    require(0 < file.stat().st_size <= 10 << 20, f"size {file.name}")
    data = file.read_bytes()
    require(pin is None or digest(data) == pin, f"digest refusal {file.name}")
    return json.loads(data, object_pairs_hook=pairs,
                      parse_constant=invalid_constant)


def canonical(obj: dict) -> bytes:
    return json.dumps(obj, separators=(",", ":"), sort_keys=True).encode()


def span_key(span: dict) -> tuple:
    return span["path"], span["start"], span["end"]


def valid_span(files: dict, d: dict) -> None:
    if "start" not in d:
        return
    path, start, end = span_key(d)
    data = files[path]
    require(0 <= start < end <= len(data), f"span bounds {d}")
    require(data[start:end] == d["text"].encode(), f"span text {d}")
    require(d["line"] == data[:start].count(b"\n") + 1, f"span line {d}")
    require(d["column"] == start - data[:start].rfind(b"\n"), f"column {d}")
    if d["text"].isidentifier():
        before = data[:start].decode()[-1:]
        after = data[end:].decode()[:1]
        require(not any(ch and (("a" + ch).isidentifier() or ch == "$")
                        for ch in (before, after)), f"partial identifier {d}")


def fixture_files(root: Path, variant: str, spec: dict) -> dict:
    fixture = root / "fixtures" / variant
    paths = {p.relative_to(fixture).as_posix(): p
             for p in fixture.rglob("*") if p.is_symlink() or not p.is_dir()}
    expected = set(spec["files"])
    if variant == "gp":
        expected = (expected - {"flow.go"}) | {"flow.go.txt"}
    require(set(paths) == expected, f"{variant} source inventory")
    if variant == "gp":
        paths["flow.go"] = paths.pop("flow.go.txt")
    files = {}
    require(digest(canonical(spec["files"])) == spec["manifest_sha256"],
            f"{variant} manifest identity")
    for name, path in paths.items():
        require(path.is_file() and not path.is_symlink(), f"source type {path}")
        data = path.read_bytes()
        require(spec["files"][name] == {"bytes": len(data), "sha256": digest(data)},
                f"{variant} source digest {name}")
        files[name] = data
    return files


def materialize_fixtures(roster: Path, destination: Path) -> None:
    manifest = read_json(roster / "manifest.json", PINS["manifest.json"])
    inputs = {variant: fixture_files(roster, variant, spec)
              for variant, spec in manifest["variants"].items()}
    destination.mkdir()
    for variant, files in inputs.items():
        for name, data in files.items():
            target = destination / variant / name
            target.parent.mkdir(parents=True, exist_ok=True)
            with target.open("xb") as output:
                output.write(data)
            require(digest(target.read_bytes()) == digest(data),
                    f"materialized fixture hash {variant}/{name}")


def load_roster(root: Path, selection: str) -> tuple:
    manifest = read_json(root / "manifest.json", PINS["manifest.json"])
    variants = {
        k: v for k, v in manifest["variants"].items()
        if selection == "all" or v["slice"] == "core"
    }
    by_variant = defaultdict(list)
    ids, spans = set(), set()
    slices = ("core", "ts-compiler") if selection == "all" else ("core",)
    for subset in slices:
        name = f"labels-{subset}.json"
        doc = read_json(root / name, PINS[name])
        n = {"core": 169, "ts-compiler": 29}[subset]
        require(doc["schema"] == "p2-link-labels/v2" and doc["slice"] == subset
                and n == doc["count"] == len(doc["labels"]), "roster count")
        for label in doc["labels"]:
            key = (label["variant"], label["relation"], *span_key(label["site"]))
            require(label["id"] not in ids and key not in spans, "duplicate site")
            ids.add(label["id"])
            spans.add(key)
            require(label["variant"] in variants, "unknown variant")
            by_variant[label["variant"]].append(label)
    require(set(by_variant) == set(variants), "variant roster mismatch")
    for variant, v in variants.items():
        files = fixture_files(root, variant, v)
        labels = by_variant[variant]
        for label in labels:
            for d in [label["site"], label["source"], *label["targets"],
                      label["wrong_target"], *label.get("allowed_static", []),
                      label.get("callee", {}), label.get("parent_call", {}),
                      label.get("known_destination", {}),
                      *label.get("provider_candidates", []),
                      *label.get("provider_sites", [])]:
                valid_span(files, d)
            require(label["mode"] in {"positive", "ambiguous", "outside"}
                    and bool(label["targets"]) == (label["mode"] == "positive"),
                    f"bad mode {label['id']}")
    return variants, by_variant


def is_hex(value: str, width: int) -> bool:
    return isinstance(value, str) and re.fullmatch(f"[0-9a-f]{{{width}}}",
                                                   value) is not None


def head_digest(value: list) -> bool:
    return isinstance(value, list) and len(value) == 32 and any(value) and all(
        type(b) is int and 0 <= b <= 255 for b in value
    )


def row_key(row: dict) -> tuple:
    return tuple(row[k] for k in ("file_path", "line", "kind", "from", "to"))


def check_identity(doc: dict, variant: str, spec: dict, identity: dict) -> None:
    require(doc["schema"] == "p2-product/v1" and doc["variant"] == variant,
            "wrong Product record identity")
    require(doc["identity"] == identity, "wrong Product H/run/attempt/job/recipe")
    require(doc["manifest"] == spec["manifest_sha256"], "wrong Product manifest")
    require(doc["product_selector"] == "^TestP2ProductCapture$"
            and doc["child_selector"] == "^TestRebuildBuildChildEntry$",
            "wrong selectors")
    require(doc["platform"] in {"linux/amd64", "linux/arm64"}
            and doc["compiler"] == "go1.27.3"
            and is_hex(doc["binary_sha256"], 64), "wrong Product toolchain")
    require("worker_refusal" not in doc, "unexpected worker refusal")
    require(tuple(doc["stages"]) == STAGES, "missing/failed Product stage")
    stages = ["relations", "search"]
    if variant == "contract-match":
        stages.insert(1, "contracts")
    cuts = doc["cuts"]
    require([c["stage"] for c in cuts] == stages, "wrong cut order")
    first = cuts[0]
    for cut in cuts[1:]:
        require(all(first[k] == cut[k] for k in ("files", "source_sha256")),
                "admitted input changed across cuts")
        for k in ("Input", "Recipe", "FrozenInputs", "Profile", "Relations"):
            require(first["witness"][k] == cut["witness"][k], f"cut witness {k}")
        require(first["publication"]["Version"] == cut["publication"]["Version"],
                "cut publication mismatch")
    require(len({tuple(c["publication"]["WitnessDigest"]) for c in cuts})
            == len(stages), "reused cut witness")


def check_cut(cut: dict, variant: str, spec: dict, labels: list) -> None:
    w, p = cut["witness"], cut["publication"]
    require(w["Stage"] == {"relations": 3, "contracts": 6, "search": 5}[cut["stage"]],
            "wrong witness stage")
    require(head_digest(p["Version"]) and head_digest(p["WitnessDigest"])
            and head_digest(w["Input"]) and head_digest(w["FrozenInputs"])
            and head_digest(w["Recipe"]) and bool(p["Incarnation"]),
            "invalid publication digests")
    manifest = {f["Path"]: f for f in cut["files"]}
    require(len(manifest) == len(cut["files"]), "duplicate admitted file")
    require(set(manifest) == set(cut["source_sha256"]), "manifest custody")
    for path, f in manifest.items():
        expected = spec["files"].get(path)
        require(expected and expected["sha256"] == cut["source_sha256"][path]
                and expected["bytes"] == f["Size"] and f["Kind"] == ord("f")
                and f["Language"] and head_digest(f["Content"])
                and head_digest(f["Extractor"]), f"bad admitted file {path}")
    recording = set(spec["expected_recording_files"])
    require(recording <= set(manifest) and set(cut["coverage"]) == recording,
            "nonadmitted recording file or incomplete coverage receipt")
    require(w["Relations"]["IsolationChecked"] is True, "unproved isolation")
    for label in labels:
        path = label["site"]["path"]
        f = manifest.get(path)
        require(f is not None, f"nonadmitted label file {path}")
        if f is not None:
            require(f["Language"] == {
                "ts": "typescript", "js": "javascript"
            }.get(label["language"], label["language"]),
                    "wrong admitted language")
    if variant in {"mixed-held", "mixed-clear"}:
        want = None
        if variant == "mixed-held":
            want = {"Languages": ["json"], "Affected": [{
                "FilePath": "caller.ts", "SupportedLanguage": "typescript",
                "DeferredLanguage": "json", "Cause": "ts-alias", "Count": 1,
            }]}
        require(cut["coverage"]["caller.ts"] == want
                and cut["coverage"]["unrelated.ts"] is None,
                "mixed scope false completeness or stale affected scope")
    keys, endpoints = set(), set()
    for row in cut["edges"]:
        key = row_key(row)
        meta = row["meta"] or {}
        require(key not in keys, "duplicate persisted edge key")
        keys.add(key)
        endpoints.update((row["from"], row["to"]))
        require(is_hex(row["confidence_bits"], 16) and row["from"]
                and row["to"] and row["kind"] and type(row["line"]) is int
                and row["line"] >= 0 and set(row["meta_types"]) == set(meta),
                "untyped edge custody")
        for k, t in row["meta_types"].items():
            if t == "string":
                require(type(meta[k]) is str, f"wrong metadata type {k}")
            if t in {"int", "int64", "uint64"}:
                require(type(meta[k]) is int, f"wrong metadata type {k}")
    require(endpoints == set(cut["nodes"]) and len(keys) <= 25_000,
            "endpoint inventory or row limit")
    for eid, n in cut["nodes"].items():
        require(n is None or eid == n["id"], "endpoint identity mismatch")


def member_name(target: dict) -> str:
    return target.get("text", target.get("name", ""))


def unresolved(eid: str) -> bool:
    return eid.startswith("unresolved::") or "::unresolved::" in eid


def endpoint(eid: str, target: dict, nodes: dict, language: str) -> bool:
    n = nodes.get(eid)
    kind, name = target["kind"], member_name(target)
    path, owner = target.get("path"), target.get("owner", "")
    if kind == "annotation":
        return eid == f"annotation::{ {'ts': 'typescript'}.get(language, language) }::{name}"
    if kind == "event":
        return eid == f"event::{name}"
    if kind == "config_key":
        return eid == "cfg::" + name.replace(":", "::", 1)
    if kind == "file":
        return eid == path and n is not None and n["kind"] == "file"
    if kind == "directory":
        return eid == path and n is not None and n["kind"] in {"dir", "package"}
    if kind == "process":
        return eid == f"string::process::{name}"
    if kind == "literal":
        return eid == f"string::{name}"
    if kind == "table":
        return (n is not None and n["kind"] == "table" and
                n["name"] == name and n.get("meta", {}).get("schema") ==
                target["schema"])
    if kind == "generator-source":
        return eid in {name, f"external::generator-source:{name}"}
    if kind == "error-type":
        return eid == "external::error"
    if kind == "builtin":
        return eid == f"builtin::{language}::{name}"
    if "package" in target:
        package = target["package"]
        return eid in {f"external::{package}.{name}",
                       f"builtin::javascript::{package}.{name}"}
    if not n or n["file_path"] != path:
        return False
    kinds = {"parameter": {"param"}, "type": {"type", "interface"},
             "constant": {"variable"}}
    if language == "ts" and kind == "field":
        kinds[kind] = {"variable"}
    if n["kind"] not in kinds.get(kind, {kind}):
        return False
    if "line" in target and not n["start_line"] <= target["line"] <= n.get(
        "end_line", n["start_line"]
    ):
        return False
    if kind == "parameter":
        return n["name"] == name and eid.endswith(f"::{owner}#param:{name}")
    if kind == "local":
        return n["name"] == name and f"::{owner}#local:{name}@+" in eid
    if kind == "closure":
        return eid.endswith(f"::{owner}#closure@{target['line']}")
    qualifier = f"{owner}.{name}" if owner else name
    return n["name"] == name and eid.endswith("::" + qualifier)


def hit(row: dict, target: dict, label: dict, nodes: dict) -> bool:
    return endpoint(row["to"], target, nodes, label["language"])


def matches(row: dict, label: dict, nodes: dict) -> bool:
    if not endpoint(row["from"], label["source"], nodes, label["language"]):
        return False
    if not any(hit(row, target, label, nodes) for target in label["targets"]):
        return False
    if row["kind"] == "matches":
        return row["from"] != row["to"] and not row.get("cross_repo", False)
    meta = row["meta"] or {}
    if row["kind"] == "calls" and not row["to"].startswith("builtin::"):
        if meta.get("link_status") in {"platform", "probable-platform", "unresolved"}:
            return False
    for k, v in label.get("meta", {}).items():
        if k == "forbid_link_status":
            if meta.get("link_status") in (v, "probable-platform"):
                return False
        elif k not in meta or meta[k] != v or type(meta[k]) is not type(v):
            return False
    return True


def withheld(row: dict, label: dict, nodes: dict) -> bool:
    if row["kind"] == "matches" and (
        label.get("match_control", "").startswith("skip-")
        or row.get("cross_repo", False) or row["from"] == row["to"]
    ):
        return False
    source = endpoint(row["from"], label["source"], nodes, label["language"])
    if label["relation"] == "generated_by" and row["to"] == "external::generator-unknown":
        return source
    if unresolved(row["to"]) and source:
        return (row["meta"] or {}).get("link_status") not in {
            "platform", "probable-platform"
        }
    if unresolved(row["from"]) and "known_destination" in label:
        return hit(row, label["known_destination"], label, nodes)
    return source and any(hit(row, t, label, nodes)
                          for t in label.get("allowed_static", []))


def bucket_results(labels: list, rows: list, nodes: dict) -> tuple:
    digits = {label["id"]: "U" for label in labels}
    eligible = {label["id"]: [] for label in labels}
    wrong, unscored = [], Counter()
    for row in rows:
        candidates = [x for x in labels if matches(row, x, nodes)]
        if candidates:
            for x in candidates:
                eligible[x["id"]].append(row_key(row))
        elif not any(withheld(row, x, nodes) for x in labels):
            attributable = [x for x in labels if endpoint(
                row["from"], x["source"], nodes, x["language"]
            )]
            # A member_of row names its own source's owner; at a method's line
            # a receiver parameter's membership says nothing about the method.
            if not attributable and row["kind"] == "member_of":
                unscored[row["kind"]] += 1
                continue
            wrong.append(row_key(row))
            for x in attributable or labels:
                digits[x["id"]] = "W"
    # Without a column/slot witness, assignment is unknown if more than one
    # source site claims the same row. Do not break that tie using row order.
    owners = Counter(k for options in eligible.values() for k in options)
    unknown = []
    for eid, options in eligible.items():
        if len(options) == 1 and owners[options[0]] == 1:
            if digits[eid] != "W":
                digits[eid] = "C"
        elif options:
            unknown.append({"id": eid, "candidate_row_keys": options})
    return digits, wrong, unknown, unscored


def summarize(labels: list, results: dict) -> dict:
    c = Counter(results[x["id"]] for x in labels)
    positive = [x for x in labels if x["mode"] == "positive"]
    correct, wrong, unresolved_n, outside = (c[k] for k in "CWUO")
    total, in_scope = len(labels), len(labels) - outside
    require(in_scope == correct + wrong + unresolved_n, "score reconciliation")
    p_true = sum(results[x["id"]] == "C" for x in positive)
    return dict(L=total, I=in_scope, C=correct, W=wrong, U=unresolved_n, O=outside,
                precision=[correct, correct + wrong] if correct + wrong else None,
                recall=[correct, in_scope] if in_scope else None,
                truth_coverage=[in_scope, total] if total else None,
                resolved_coverage=[correct + wrong, in_scope] if in_scope else None,
                positive_recall=[p_true, len(positive)] if positive else None,
                missed_true_sites=len(positive) - p_true)


def basis_group(label: dict) -> str:
    basis = label.get("basis", "hand")
    for prefix in ("go-types", "ts-compiler", "P0"):
        if basis.startswith(prefix):
            return prefix
    return "hand"


def score_strata(labels: list, results: dict, origins: dict) -> list:
    groups = defaultdict(list)
    for x in labels:
        key = (x["relation"], x["language"], basis_group(x),
               tuple(origins[x["id"]]))
        groups[key].append(x)
    return [{"relation": rel, "language": lang, "basis": basis,
             "origin_set": origin, **summarize(ls, results)}
            for (rel, lang, basis, origin), ls in sorted(groups.items())]


def score_cut(cut: dict, labels: list) -> dict:
    scoped = defaultdict(list)
    rows = defaultdict(list)
    results, failures, contradictions, uncertain = {}, [], [], []
    unjudged = Counter()
    tripwire, outside = [], []
    match_cohort = any("match_control" in x for x in labels)
    not_due = [x["id"] for x in labels if cut["stage"] == "relations"
               and x.get("first_stage") == "contracts"]
    labels = [x for x in labels if x["id"] not in not_due]
    for x in labels:
        if x["mode"] == "outside":
            results[x["id"]] = "O"
            outside.append({"id": x["id"], "relation": x["relation"], "sites": 1,
                            "site": x["site"], "reason": OUTSIDE[x["relation"]]})
        else:
            for line in x["recording_lines"]:
                scoped[(x["site"]["path"], line, x["relation"])].append(x)
    origins = defaultdict(set)
    raw_origins = Counter()
    for row in cut["edges"]:
        key = row_key(row)
        origin = row.get("origin", "<absent>")
        raw_origins[origin] += 1
        if not_due and row["kind"] == "matches":
            failures.append({"premature_matches": key})
        if key[:3] in scoped:
            rows[key[:3]].append(row)
        else:
            unjudged[row["kind"]] += 1
            if match_cohort and not not_due and row["kind"] == "matches":
                contradictions.append(key)
                failures.append({"unlabelled_matches_recording_site": key})
        # No election path/candidate cardinality is persisted at this cut.
        # Report every unlabelled row, not just rows outside selected files.
        if row["kind"] in PRECISION_SCOPE and not any(
            matches(row, x, cut["nodes"]) for x in scoped.get(key[:3], ())
        ):
            tripwire.append(row)
    for key, cohort in scoped.items():
        digits, wrong, unknown, unscored = bucket_results(cohort, rows[key], cut["nodes"])
        unjudged.update(unscored)
        require(not results.keys() & digits.keys(), "duplicate scored occurrence")
        results.update(digits)
        contradictions.extend(wrong)
        if unknown:
            possible = {k for u in unknown for k in u["candidate_row_keys"]}
            uncertain.append({"bucket": key, "labels": unknown,
                              "observed_eligible_keys": len(possible),
                              "minimum_multiplicity_deficit": max(0, len(unknown) - len(possible))})
        for x in cohort:
            eid = x["id"]
            origins[eid].update(
                r.get("origin", "<absent>") for r in rows[key]
                if r["kind"] != "member_of" or endpoint(
                    r["from"], x["source"], cut["nodes"], x["language"]
                )
            )
            verdict = digits[eid]
            if verdict == "W" or (x["mandatory"] and x["mode"] == "positive"
                                  and verdict != "C"):
                failures.append({"id": eid, "verdict": verdict, "bucket": key})
    for x in labels:
        stale = x.get("forbid_stale_projection")
        if stale:
            for row in cut["edges"]:
                if (row_key(row)[:3] == (stale["file"], stale["line"], x["relation"])
                        and hit(row, stale["target"], x, cut["nodes"])):
                    results[x["id"]] = "W"
                    contradictions.append(row_key(row))
                    failures.append({"id": x["id"], "verdict": "W", "stale": True})
    origin_sets = {x["id"]: sorted(origins[x["id"]]) or ["<no-row>"]
                   for x in labels}
    return {"stage": cut["stage"], "complete": False, "totals": summarize(labels, results),
            "label_verdicts": results, "outside_coverage": outside,
            "not_yet_published_label_ids": not_due,
            "match_controls": {x["match_control"]: {"id": x["id"],
                               "verdict": results[x["id"]]} for x in labels
                               if "match_control" in x},
            "precision_scope": PRECISION_SCOPE, "unlabelled_election_tripwire": tripwire,
            "tripwire_basis": "Election path not persisted; inspect every listed row.",
            "ordinary_readback_does_not_prove_first_offer": True,
            "contradictions": contradictions, "mandatory_failures": failures,
            "unknown_assignment": uncertain, "unscored_rows": dict(unjudged),
            "raw_row_origins": dict(raw_origins),
            "label_origin_sets": origin_sets,
            "strata": score_strata(labels, results, origin_sets)}


def symbol_is(symbol: dict | None, target: dict) -> bool:
    if not symbol or not target:
        return False
    if target.get("package") == "builtin":
        return symbol.get("name") == target.get("name") and not symbol.get("package")
    if "start" in target:
        d = symbol.get("declaration")
        return d is not None and span_key(d) == span_key(target)
    if "path" in target and (symbol.get("declaration") or {}).get("path") != target["path"]:
        return False
    return symbol.get("name") == target.get("name") and (
        "package" not in target or target["package"] == "builtin"
        or symbol.get("package") == target["package"]
    )


def go_truth(x: dict, index: dict) -> bool:
    rel = x["relation"]
    rows = index.get(span_key(x["site"]), [])
    src = x["source"]
    dest = x["targets"][0] if x["targets"] else None
    if rel == "arg_of":
        slot = x["meta"]["arg_position"]
        args = [r for r in rows if r["role"] == "argument" and
                r["slot"] == slot and
                span_key(r["call"]) == span_key(x["parent_call"])]
        if not args:
            return False
        if src["kind"] == "literal":
            return any(r.get("value") == member_name(src) for r in args) and any(
                r["role"] == "call" and symbol_is(r.get("object"), dest)
                for r in index[span_key(x["parent_call"])]
            )
        return any(symbol_is(r.get("object"), src) and
                   (dest is None or symbol_is(r.get("parameter"), dest))
                   for r in args)
    if rel in {"reads_env", "reads_config", "executes_process"}:
        pkg, name = ("os/exec", "Command") if rel == "executes_process" else (
            "os", "Getenv"
        )
        hit_call = any(r["role"] == "call" and symbol_is(r.get("object"),
                       {"package": pkg, "name": name}) for r in rows)
        if dest is None:
            if rel == "executes_process":
                return bool(rows) and not hit_call
            return hit_call and not any(r.get("value") is not None for r in
               call_args(index, x["site"]))
        if not hit_call:
            return False
        if rel == "executes_process":
            return dest == {"kind": "process", "name": pkg}
        return any(
            r.get("value") == dest["name"].removeprefix("env:")
            for r in call_args(index, x["site"])
        )
    if rel == "imports":
        return any(r["role"] == "import" and r.get("object", {}).get("package")
                   == dest["package"] for r in rows)
    if rel == "implements":
        return any(r["role"] == "implements" and symbol_is(r.get("object"), src)
                   and symbol_is(r.get("type"), dest) for r in rows)
    if rel == "member_of":
        return any(r["role"] == "receiver" and symbol_is(r.get("object"), src)
                   and symbol_is(r.get("type"), dest) for r in rows)
    if rel == "value_flow":
        return any(r["role"] == "assignment" and symbol_is(r.get("object"), src)
                   and symbol_is(r.get("auxiliary"), dest) for r in rows)
    if rel == "param_of":
        return any(r["role"] == "parameter-owner"
                   and symbol_is(r.get("object"), src)
                   and symbol_is(r.get("auxiliary"), dest) for r in rows)
    if rel == "instantiates":
        return any(r["role"] == "composite" and symbol_is(r.get("type"), dest)
                   for r in rows)
    if rel in {"calls", "spawns", "tests", "returns_to"}:
        calls = [r for r in rows if r["role"] == "call"]
        if x.get("allowed_static"):
            return any(symbol_is(r.get("object"), d) for r in calls
                       for d in x["allowed_static"])
        target = src if rel == "returns_to" and dest else dest
        if target is None:
            return any((r.get("object") or {}).get("kind") == "*types.Var"
                       for r in calls)
        if any(symbol_is(r.get("object"), target) for r in calls):
            return True
        if "closed-immutable-assignment" in x["basis"]:
            return any(a["role"] == "assignment" and
                       symbol_is(a.get("object"), target) and
                       a.get("auxiliary") == r.get("object")
                       for group in index.values() for a in group for r in calls)
        return False
    if rel == "throws" and dest is None:
        return any(r["role"] == "use" and r.get("object", {}).get("name") ==
                   x["site"]["text"] != "error" for r in rows)
    return any(symbol_is(r.get("object"), dest) for r in rows)


def call_args(index: dict, site: dict) -> list:
    return [r for group in index.values() for r in group
            if r["role"] == "argument" and
            span_key(r["call"]) == span_key(site)]


def ts_truth(x: dict, index: dict) -> bool:
    rows = index.get(span_key(x["site"]), [])
    dst = x["targets"][0] if x["targets"] else None
    rel = x["relation"]
    if rel in {"imports", "re_exports"}:
        return any(r["role"] == "module" and r["target"] == dst["path"]
                   for r in rows)
    if rel == "calls" and x["mode"] == "ambiguous":
        return any(r["role"] == "call" and len({span_key(o["declaration"])
                   for o in r["objects"]}) > 1 for r in rows)
    if rel == "calls" and dst.get("package") == "Array":
        return any(r["role"] == "call" and
                   (r.get("signature") or {}).get("path", "").startswith(
                       "package/lib/lib.es"
                   ) and any(o["owner"] == "Array" and o["name"] == "slice"
                             for o in r["objects"]) for r in rows)
    roles = {"calls": "call", "extends": "type", "implements": "type",
             "instantiates": "new", "reads": "selection", "writes": "selection",
             "overrides": "override", "returns": "type", "typed_as": "type"}
    return any(r["role"] == roles[rel] and any(symbol_is(o, dst)
               for o in r["objects"]) for r in rows)


def compiler_index(facts: list) -> dict:
    require(isinstance(facts, list) and bool(facts), "empty compiler facts")
    index = defaultdict(list)
    for fact in facts:
        index[span_key(fact["site"])].append(fact)
    return index


def compiler_receipt(file: Path, pin: str | None,
                     identity: dict | None) -> dict:
    if identity is not None:
        require(is_hex(pin, 64), f"missing or invalid compiler pin {file.name}")
    doc = read_json(file, pin)
    if identity is not None:
        require(doc["identity"] == identity,
                f"compiler run/head identity {file.name}")
    return doc


def check_truth(roster: Path, variants: dict, labels: dict,
                go_dir: Path, ts_file: Path | None,
                custody: dict | None) -> dict:
    facts_count = {}
    expected_go = {f"{v}.json" for v in GO_ROOTS}
    require({p.name for p in go_dir.iterdir()} == expected_go,
            "Go receipt inventory")
    identity = None
    go_pins = {}
    ts_pin = None
    if custody is not None:
        identity = check_custody(custody)
        go_pins = custody["go_facts_sha256"]
        require(set(go_pins) == expected_go, "Go receipt pin inventory")
        ts_pin = custody.get("ts_facts_sha256")
        require(("ts" in variants) == (ts_pin is not None),
                "TS receipt pin does not match slice")
    for variant in sorted(GO_ROOTS):
        name = f"{variant}.json"
        doc = compiler_receipt(go_dir / name, go_pins.get(name), identity)
        require(doc["schema"] == "p2-go-facts/v2" and
                doc["version"] == "go1.27.3" and doc["os"] == "linux" and
                doc["arch"] in {"amd64", "arm64"} and not doc["diagnostics"] and
                doc["loader"] == "go/importer:source", "Go compiler receipt")
        files = variants[variant]["files"]
        require(doc["files"] == {p: x["sha256"] for p, x in files.items()},
                f"Go compiler source mismatch {variant}")
        index = compiler_index(doc["facts"])
        for x in labels[variant]:
            if x["basis"].startswith("go-types-ci-pending"):
                require(go_truth(x, index), f"Go truth mismatch {x['id']} {x['site']}")
        facts_count[variant] = len(doc["facts"])
    p0 = read_json(roster / "p0-authority.json", PINS["p0-authority.json"])
    for x in labels["lane-d26"]:
        expected = x["targets"][0]
        target = "go:{path}:{line}:{column}:{text}".format(**expected)
        require(any(r["record"]["target"] == target and
                    r["record"]["line"] == x["site"]["line"] and
                    r["record"]["file"] == x["site"]["path"]
                    for r in p0["selected_records"]), "P0 selected fact mismatch")
    if "ts" in variants:
        require(ts_file is not None, "missing TS compiler receipt")
        ts = compiler_receipt(ts_file, ts_pin, identity)
        p = read_json(roster / "ts-toolchain.json", PINS["ts-toolchain.json"])
        libs = p["compiler_and_lib_sha256"]
        require(ts["schema"] == "p2-ts-facts/v2" and ts["platform"] == "linux"
                and ts["node"] == "v" + p["node"]["version"]
                and ts["compiler"] == p["version"]
                and ts["compiler_sha256"] == libs["package/lib/typescript.js"]
                and is_hex(ts["node_sha256"], 64) and not ts["diagnostics"],
                "TS compiler runtime or diagnostics")
        require(ts["files"] == variants["ts"]["files"] and
                ts["config"] == variants["ts"]["files"]["tsconfig.json"]["sha256"]
                and bool(ts["libs"])
                and all(k in libs and libs[k] == h
                        for k, h in ts["libs"].items()), "TS compiler inputs")
        index = compiler_index(ts["facts"])
        for x in labels["ts"]:
            if x["mode"] != "outside":
                require(ts_truth(x, index), f"TS truth mismatch {x['id']} {x['site']}")
        facts_count["ts"] = len(ts["facts"])
    return facts_count


def check_closure_truth(roster: Path, variants: dict, labels: dict,
                        product: Path, custody: dict, ts_file: Path | None,
                        artifact_manifest: Path | None) -> None:
    cohort = {v: xs for v, xs in labels.items() if v.startswith("closure-")}
    if not cohort:
        return
    require(len(cohort) == 9, "closure label inventory")
    identity = check_custody(custody)
    pin = custody.get("artifact_manifest_sha256")
    require(artifact_manifest is not None and is_hex(pin, 64),
            "missing verified closure artifact manifest pin")
    manifest = read_json(artifact_manifest, pin)
    fields = {"P2_REPOSITORY": "repository", "P2_RUN": "run_id",
              "P2_ATTEMPT": "run_attempt", "P2_JOB": "job",
              "P2_H": "head_under_test", "P2_TREE": "tree_under_test",
              "P2_EXECUTION": "workflow_commit", "P2_RECIPE_SHA": "recipe_sha256"}
    require(manifest["schema"] == "fork-p2-evidence/v1" and manifest["slice"] == "all"
            and manifest["recipe_outcome"] == "success"
            and all(str(manifest[field]) == identity[key] for key, field in fields.items()),
            "closure artifact run/head identity")
    members = {item["path"]: item for item in manifest["files"]}
    require(len(members) == len(manifest["files"]), "duplicate artifact member")
    ts_pin = custody["ts_facts_sha256"]
    require(members["ts-facts.json"]["sha256"] == ts_pin,
            "closure and legacy TS artifact mismatch")
    legacy = compiler_receipt(ts_file, ts_pin, identity)
    toolchain = read_json(roster / "ts-toolchain.json", PINS["ts-toolchain.json"])
    witness = roster.parent / "closure-witness"
    index = read_json(witness / "compiler-case-index.json",
                      "d0c50c0f0426160af79b59ec290b6109fe272e4fd03a2fa61a73c9c94eb0a090")
    cases = {entry["name"]: entry for entry in index["cases"]}
    imports = {"relativeRootMissDecoy": b"'../lib/u'", "primeNodePrefix": b"'node:fs'"}

    for variant, xs in sorted(cohort.items()):
        case = variant.removeprefix("closure-")
        require(len(xs) == 1 and xs[0]["basis"] == "ts-compiler-closure-witness"
                and xs[0]["relation"] == "calls" and xs[0]["language"] == "ts",
                f"closure label {case}")
        label = xs[0]
        case_dir = witness / "compiler-fixtures" / case
        entry = cases[case]
        expectation = read_json(case_dir / "expect.json", entry["expect_sha256"])
        sealed = read_json(case_dir / "manifest.json", entry["manifest_sha256"])
        name = f"closure-facts/{case}.json"
        require(name in members and is_hex(members[name]["sha256"], 64),
                f"missing closure artifact member pin {case}")
        receipt = compiler_receipt(artifact_manifest.parent / "files" / name,
                                   members[name]["sha256"], None)
        require(receipt["schema"] == "p2-ts-facts/v1"
                and receipt["expectation"] == expectation
                and expectation["name"] == case
                and expectation["caller"] == label["site"]["path"],
                f"closure case/expectation {case}")
        runtime = ("platform", "arch", "node", "node_sha256", "compiler",
                   "compiler_sha256")
        libs = {name: pin for name, pin in
                toolchain["compiler_and_lib_sha256"].items()
                if name.endswith(".d.ts")}
        require(all(receipt[k] == legacy[k] for k in runtime)
                and receipt["libs"]
                and all(name in libs and libs[name] == pin
                        for name, pin in receipt["libs"].items()),
                f"closure compiler runtime/library hashes {case}")
        spec = variants[variant]
        files = spec["files"]
        require(receipt["files"] == sealed["variants"]["ts"]["files"] == files
                and receipt["config"] == files["tsconfig.json"]["sha256"],
                f"closure fixture/config map {case}")
        product_name = f"{variant}.json"
        product_pin = custody["product_sha256"][product_name]
        require(is_hex(product_pin, 64)
                and members[f"product/{product_name}"]["sha256"] == product_pin,
                f"closure Product artifact member {case}")
        check_identity(read_json(product / product_name, product_pin),
                       variant, spec, identity)
        caller = expectation["caller"]
        facts = receipt["facts"]
        calls = [f for f in facts if f["role"] == "call" and f["site"]["path"] == caller]
        require(len(calls) == 1 and span_key(calls[0]["site"]) == span_key(label["site"]),
                f"closure caller span {case}")
        diagnostics = receipt["diagnostics"]
        expected_codes = expectation["diagnostic_codes"]
        require({d["code"] for d in diagnostics} == set(expected_codes),
                f"closure diagnostic codes {case}")
        if label["mode"] == "positive":
            target, = label["targets"]
            require(expectation["compiler_target"] == f'{target["path"]}::{target["text"]}'
                    and any(span_key(o["declaration"]) == span_key(target)
                            for o in calls[0]["objects"]),
                    f"closure declaration span {case}")
        else:
            literal = imports[case]
            data = (roster / "fixtures" / variant / caller).read_bytes()
            data.decode("ascii")  # These sealed diagnostic positions are also UTF-8 offsets.
            start = data.index(literal)
            end = start + len(literal)
            require(len(expected_codes) == 1, f"closure unresolved import code {case}")
            expected_code, = expected_codes
            require(label["mode"] == "ambiguous" and expectation["compiler_target"] is None
                    and any(f["role"] == "module" and f["target"] is None
                            and span_key(f["site"]) == (caller, start, end) for f in facts)
                    and any(d["code"] == expected_code and d["path"] == caller
                            and d["start"] == start and d["length"] == end - start
                            for d in diagnostics), f"closure unresolved import diagnostic {case}")


def first_offer(receipt: dict, spec: dict, cut: dict, labels: list) -> dict:
    require(receipt["stage"] == "file_graph" and
            is_hex(receipt["parse_receipt_sha256"], 64), "first-offer custody")
    offered, expected = [], {}
    for r in receipt["offers"]:
        key = row_key(r)
        require(key[:3] == (spec["recording_file"], spec["line"], spec["relation"]),
                "raw first-offer site")
        slot = r["meta"]["arg_position"]
        param = r["from"].rsplit("#param:", 1)
        require(len(param) == 2 and type(slot) is int, "raw argument types")
        offered.append((param[1], slot))
        group = (r["from"], r["kind"], r["file_path"], r["line"], slot)
        expected[group] = {"source": param[1], "slot": slot}
    require(offered == [(r["source"], r["slot"]) for r in spec["offers"]],
            "raw offer order/slot mismatch")
    require(cut["stage"] == "relations", "repeat-key needs Relations")
    seen = set()
    unexpected = []
    for row in cut["edges"]:
        key = row_key(row)
        if key[:3] != (spec["recording_file"], spec["line"], spec["relation"]):
            continue
        slot = (row["meta"] or {}).get("arg_position")
        group = (row["from"], row["kind"], row["file_path"], row["line"], slot)
        if (type(slot) is not int or group not in expected or group in seen
                or not any(x["relation"] == spec["relation"]
                           and x["site"]["path"] == spec["recording_file"]
                           and spec["line"] in x["recording_lines"]
                           and matches(row, x, cut["nodes"]) for x in labels)):
            unexpected.append(key)
            continue
        seen.add(group)
    missing = [dict(item, from_id=key[0]) for key, item in expected.items()
               if key not in seen]
    return {"stage": "relations", "raw_offer_count": len(offered),
            "file_graph_row_count": len(receipt["published"]),
            "expected_distinct_slots": len(expected),
            "observed_distinct_slots": len(seen),
            "missing_slots": missing, "unexpected_rows": unexpected}


def check_custody(custody: dict) -> dict:
    require(custody["schema"] == "p2-run-custody/v2", "custody schema")
    identity = custody["identity"]
    require(set(identity) == {"P2_REPOSITORY", "P2_RUN", "P2_ATTEMPT", "P2_JOB",
                "P2_H", "P2_TREE", "P2_EXECUTION", "P2_RECIPE_SHA"}
            and all(identity.values()), "run identity fields")
    require(all(is_hex(identity[k], 40) for k in ("P2_H", "P2_TREE", "P2_EXECUTION"))
            and is_hex(identity["P2_RECIPE_SHA"], 64), "run object pins")
    return identity


def score_variant(doc: dict, variant: str, spec: dict, labels: list,
                  repeat: dict) -> list:
    raw = doc.get("raw_first_offer")
    require((variant == repeat["source_variant"]) == (raw is not None),
            "unexpected or missing first-offer evidence")
    cuts = []
    for cut in doc["cuts"]:
        check_cut(cut, variant, spec, labels)
        result = score_cut(cut, labels)
        if raw is not None and cut["stage"] == "relations":
            measured = first_offer(raw, repeat, cut, labels)
            result["repeat_key"] = measured
            if measured["missing_slots"] or measured["unexpected_rows"]:
                result["mandatory_failures"].append({"repeat_key": measured})
        cuts.append(result)
    return cuts


def score(variants: dict, labels: dict, product: Path, custody: dict,
          repeat: dict) -> dict:
    identity = check_custody(custody)
    expected = {f"{v}.json" for v in variants}
    require({p.name for p in product.iterdir()} == expected and
            set(custody["product_sha256"]) == expected, "Product receipt inventory")
    report = {"complete": False, "identity": identity, "variants": {}}
    all_digits = {"relations": {}, "contracts": {}, "search": {}}
    all_origins = {stage: {} for stage in all_digits}
    binary = None
    for v, spec in sorted(variants.items()):
        name = f"{v}.json"
        pin = custody["product_sha256"][name]
        require(is_hex(pin, 64), "unsafe Product member pin")
        doc = read_json(product / name, pin)
        check_identity(doc, v, spec, identity)
        binary = binary or doc["binary_sha256"]
        require(binary == doc["binary_sha256"], "mixed Product binaries")
        cuts = score_variant(doc, v, spec, labels[v], repeat)
        for result in cuts:
            all_digits[result["stage"]].update(result["label_verdicts"])
            all_origins[result["stage"]].update(result["label_origin_sets"])
        report["variants"][v] = cuts
    roster = [x for ll in labels.values() for x in ll]
    report["totals"] = {
        stage: summarize([x for x in roster if x["id"] in verdicts], verdicts)
        for stage, verdicts in all_digits.items()
    }
    report["strata"] = {
        stage: score_strata([x for x in roster if x["id"] in verdicts],
                            verdicts, all_origins[stage])
        for stage, verdicts in all_digits.items()
    }
    report["go_labels_without_fresh_compiler_check"] = [
        {"id": x["id"], "variant": x["variant"], "site": x["site"],
         "relation": x["relation"], "basis": x["basis"], "mode": x["mode"]}
        for x in roster if x["language"] == "go" and (
            (x["mode"] == "positive" and basis_group(x) != "go-types")
            or (x["mode"] == "ambiguous" and basis_group(x) == "hand"))
    ]
    report["null_ratios"] = "Not measured: denominator is zero."
    report["changes_between_cuts"] = [x["id"] for x in roster
        if x["id"] in all_digits["relations"] and
        all_digits["relations"][x["id"]] != all_digits["search"][x["id"]]]
    report["contract_match_changes_after_contracts"] = [
        eid for eid, verdict in all_digits["contracts"].items()
        if verdict != all_digits["search"][eid]
    ]
    report["outside_coverage"] = [item for cuts in report["variants"].values()
                                  for item in cuts[-1]["outside_coverage"]]
    report["outside_coverage_counts"] = dict(Counter(
        x["relation"] for x in report["outside_coverage"]
    ))
    report["precision_scope"] = PRECISION_SCOPE
    report["matches_scope"] = (
        "Within one repository only; cross-repository matches are not scored."
        " Only same-level candidates compete; a service-level counterpart "
        "does not make a method-level pair ambiguous."
    )
    report["matches_service_level_outside_coverage"] = {
        "service_consumer_to_all_providers": "not exercised",
        "registration_provider_to_all_consumers": "not exercised",
        "reason": "Service-level fan-out is not a method-level match. "
                  "The sealed HTTP roster has neither shape. "
                  "Do not count this category as misses or contradictions.",
    }
    report["mandatory_pass"] = not any(
        cut["mandatory_failures"] for cuts in report["variants"].values() for cut in cuts
    )
    return report


def main() -> int:
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("roster", type=Path)
    cli.add_argument("go_dir", type=Path)
    cli.add_argument("--ts-file", type=Path)
    cli.add_argument("--slice", choices=("core", "all"), default="all")
    cli.add_argument("--product", type=Path)
    cli.add_argument("--custody", type=Path)
    cli.add_argument("--custody-sha256")
    cli.add_argument("--artifact-manifest", type=Path)
    args = cli.parse_args()
    try:
        variants, labels = load_roster(args.roster, args.slice)
        if (args.product is None and args.custody is None
                and args.custody_sha256 is None):
            facts = check_truth(args.roster, variants, labels, args.go_dir,
                                args.ts_file, None)
            print(json.dumps({"compiler_truth_verified": False,
                              "unverified_fact_counts": facts}, sort_keys=True))
            return 0
        require(args.product is not None and args.custody is not None and
                is_hex(args.custody_sha256, 64), "verified custody pin required")
        custody = read_json(args.custody, args.custody_sha256)
        truth = check_truth(args.roster, variants, labels, args.go_dir,
                            args.ts_file, custody)
        check_closure_truth(args.roster, variants, labels, args.product, custody,
                            args.ts_file, args.artifact_manifest)
        repeat = read_json(args.roster / "repeat-key-truth.json",
                           PINS["repeat-key-truth.json"])
        report = score(variants, labels, args.product, custody, repeat)
        report["compiler_truth_verified"] = True
        report["compiler_fact_counts"] = truth
        print(json.dumps(report, sort_keys=True, indent=2))
        return 0 if report["mandatory_pass"] else 1
    except (OSError, KeyError, TypeError, ValueError, AttributeError,
            IndexError, OverflowError) as exc:
        cli.exit(2, f"P2 evidence refused: {exc}\n")
    except Exception as exc:
        cli.exit(2, f"P2 scorer error ({type(exc).__name__}): {exc}\n")


if __name__ == "__main__":
    raise SystemExit(main())
