"""Construct a tiny complete synthetic observation under the exact Run1 ABI.

No corpus or original receipt is opened. The pinned manifest is an inventory
anchor only; the nodes, parse facts, rows, ranks and DB below are invented.
The native Go fixture wire path is selected explicitly by the CI caller.
"""
from collections import Counter
from copy import deepcopy
import base64
import gzip
import hashlib
import json
from pathlib import Path
import runpy
import sqlite3
import subprocess

HERE = Path(__file__).resolve().parent
J = runpy.run_path(str(HERE.parent / "run1-supported.py"))
F, P, L, D, C5 = (J[k] for k in ("F", "P", "L", "D", "C5"))
ARMS = J["ARMS"]
ROOT_B3 = "d1a7e876acc6bdeab93fff4148a03e2c5280d5e0de92afb3cc7fe52f9a9c9839"
FILE = "bench/baselines/adapters.go"
FN = FILE + "::Fixture"
HELD = json.loads(L["SELECTION"].read_text())["held"]
NONPARSE = json.loads(L["SELECTION"].read_text())["nonparse_support"]
MODULE = "example.test/fixture"
DEP = "dep::" + MODULE
IDS = {DEP: "go.mod"}
REC = {"id": DEP, "type": "dependency", "role": "consumer",
       "file_path": "go.mod", "line": 3, "symbol_id": "", "confidence": 1,
       "meta": {"module": MODULE, "version": "v1.0.0"}}
RECORD = {"module": MODULE, "version": "v1.0.0", "line": 3}
QUERIES = ("main", "OverlayFile", "GET", "POST", "http")
MAP = "map[string]interface {}"
STAMP = "0001-01-01T00:00:00Z"
CUTS = ("after-main", *L["CUTS"])


def wire(value):
    return (json.dumps(value, separators=(",", ":"), ensure_ascii=False)
            + "\n").encode()


def ndjson(path, rows):
    path.parent.mkdir(parents=True, exist_ok=True)
    data = b"".join(wire(r) for r in rows)
    path.write_bytes(gzip.compress(data, mtime=0) if path.suffix == ".gz"
                     else data)


def read(path):
    raw = path.read_bytes()
    if path.suffix == ".gz":
        raw = gzip.decompress(raw)
    return [json.loads(line) for line in raw.splitlines()]


def sha(raw):
    return hashlib.sha256(raw).hexdigest()


def b64(raw):
    return base64.b64encode(raw).decode()


def node(id_, path, language, kind="file", name=None, **kwargs):
    return {"id": id_, "kind": kind, "name": name or id_, "file_path": path,
            "start_line": 0, "language": language, **kwargs,
            "fetched_at": STAMP}


def edge(source, kind, target, file, line):
    val = {"from": source, "to": target, "kind": kind, "file_path": file,
           "line": line, "confidence_bits": 0, "meta": None}
    return ["E", [source, kind, target, file, line], val]


def n(row):
    return ["N", row["id"], row]


def key(row):
    return D["primary"](D["graph_key"](*row[:2]), L["COMPARE"])


def sorted_rows(rows):
    # The observer emits pending E key order; sort N and E separately.
    return sorted(rows, key=lambda r: (r[0] != "N", key(r)))


def typed(value):
    if value is None:
        return ["<nil>", None]
    if type(value) is bool:
        return ["bool", value]
    if type(value) is int:
        return ["int", value]
    if type(value) is str:
        return ["string", value]
    if type(value) is dict:
        return [MAP, False, {k: typed(v) for k, v in sorted(value.items())}]
    raise ValueError("unsupported synthetic typed value")


def query_rows(rows, route):
    nodes = [v for f, _, v in rows if f == "N"]
    edges = [r for r in rows if r[0] == "E"]
    dep = next(v for v in nodes if v["id"] == DEP)
    lists = [["point", DEP, dep], ["name", DEP, [dep]],
             ["file", "go.mod", [v for v in nodes if v["file_path"] == "go.mod"]],
             ["repo-language", "", [v for v in nodes if v["language"] == "contract"]],
             ["in", DEP, [] if route == "native" else None],
             ["out", DEP, [] if route == "native" else None],
             ["missing", L["NEGATIVE_ID"], None],
             ["complete", "", {"ids": 1, "paths": 1}],
             ["stats", "", {"total_nodes": len(nodes), "total_edges": len(edges),
                            "by_kind": dict(Counter(v["kind"] for v in nodes)),
                            "by_language": dict(Counter(v["language"] for v in nodes))}]]
    return lists


def make_graph():
    held = [n(node(p, p, f["effective_language"])) for p, f in HELD.items()]
    path = next(iter(HELD))
    child = path + "::entry"
    held += [n(node(child, path, HELD[path]["effective_language"], "variable")),
             edge(path, "defines", child, path, 1)]
    ordinary = [n(node(FILE, FILE, "go")), n(node(FN, FILE, "go", "function")),
                edge(FILE, "defines", FN, FILE, 1),
                edge(FN, "calls", FN, FILE, 2)]
    artifact = n(node("go.mod", "go.mod", "go"))
    seed = n(node(DEP, "go.mod", "contract", "contract",
                  meta={"type": "dependency", "role": "consumer"}))
    full = deepcopy(seed)
    full[2]["meta"].update(symbol_id="", line=3, contract_meta=REC["meta"],
                          contract_owner_record=False, confidence=1)
    overlay = n(node(DEP, "go.mod", "contract", "contract"))
    return held, ordinary, artifact, seed, full, overlay


def witness(stage):
    return {"Stage": P["STAGES"][stage], "Input": [1] * 32,
            "Recipe": [2] * 32, "FrozenInputs": [3] * 32, "Profile": "full",
            "Dependencies": None, "UsesGitIgnorePolicy": False,
            "PlatformCatalogRevision": 0,
            "Relations": {"IsolationChecked": True,
                          "DeferredLanguages": J["DEFERRED"],
                          "IsolationDependencies": None},
            "Contracts": ({"OmittedRecords": 0} if stage in
                          ("published-contracts", "published-derived", "publication")
                          else None)}


def build_wire_request(root, held, ordinary, artifact, seed, full, overlay):
    """Small typed generator request. Actual Go builds the publication rows."""
    request = {"held": sorted_rows(held), "live": sorted_rows(ordinary),
               "artifact": artifact, "seed": seed, "full": full,
               "overlay": overlay}
    path = root / "wire-request.json"
    ndjson(path, [request])
    return path


def make(root, *, emit_wire):
    """emit_wire is the fixture-only path generator, never the real join."""
    root.mkdir(mode=0o700)
    scope = root / F["SCOPE"]
    scope.mkdir(parents=True)
    native = scope / "ORACLE"
    native.mkdir()
    manifest_path = scope / "manifest.json"
    manifest_path.write_bytes(gzip.decompress(
        (HERE / "d26-supported-manifest.json.gz").read_bytes()))
    manifest = json.loads(manifest_path.read_text())
    ident = {k: manifest[k] for k in ("corpus", "scope", "commit")}
    ident["manifest_sha256"] = sha(manifest_path.read_bytes())
    pins = root / "receipts/git-pins.tsv"
    pins.write_text("".join(f"{k}\t{v[0]}\t{v[1]}\n" for k, v in F["PINS"].items()))
    for name, selector in P["CONTROLS"].items():
        passlog(scope.parent / name, selector)
    status = runpy.run_path(str(HERE / "status_fixture.py"))
    status["status_controls"](scope.parent / "native-status-codes")
    ndjson(scope.parent / "product-c5-controls/c5-product-controls.ndjson", [C5["CONTROL"]])
    passlog(scope / "ORACLE.test.log", "TestRebuildNativeLanguageProjection")
    held, ordinary, artifact, seed, full, overlay = make_graph()
    request = build_wire_request(root, held, ordinary, artifact, seed, full, overlay)
    emit_wire(request, scope)
    # Read canonical logical rows produced by the chosen fixture wire emitter.
    # The Go CI emitter uses the actual pinned codecs, not Python's light stub.
    first = scope / "PRODUCT"
    raw = read(first / "raw-admission.ndjson")
    product_main = read(first / "after-main.ndjson")
    pre = read(first / "pre-framework-1.ndjson")
    relations = read(first / "published-relations.ndjson")
    publication = read(first / "publication.ndjson")
    full = next(r for r in publication if r[0:2] == ["N", DEP])
    seed = next(r for r in product_main if r[0:2] == ["N", DEP])
    assert full[2]["meta"]["contract_meta"] == REC["meta"]
    held_raw = [r for r in raw if r[2]["file_path"] in HELD]
    langs = {p: v["effective_language"] for p, v in HELD.items()} | {FILE: "go"}
    accepted = [["file", p, manifest["files"][p]] for p in langs]
    native_main = sorted_rows(product_main + held_raw)
    native_pre = sorted_rows([r for r in pre if r[0:2] != ["N", DEP]] + held_raw + [full])
    receipt_values = {p: {"input": {"Path": p, "Language": lang, "Kind": 102,
                "Size": 20, "Content": [23] * 32},
               "key": sha(("key:" + p).encode()), "sha256": sha(("receipt:" + p).encode()),
               "payload_bytes": 64,
               "base": {"EffectiveLanguage": lang,
                        "File": {"FilePath": p, "Size": 20, "ContentHash": "17" * 32,
                                 "NodeCount": sum(r[0] == "N" and r[2]["file_path"] == p for r in raw)},
                        "Nodes": [r[2] for r in raw if r[0] == "N" and r[2]["file_path"] == p],
                        "Edges": [r[2] for r in raw if r[0] == "E" and r[2]["file_path"] == p]},
               "contract_facts": {"Records": [], "Questions": [], "Router": None, "Shapes": {}}}
               for p, lang in langs.items()}
    buckets = {"buckets": {DEP: [REC]}, "records": [REC]}
    # Distinct empty source proofs for constant/DI/mount, not omitted streams.
    events = [["recipe", "native", ident | {"revision": F["PINS"]["SEED"][0],
                "requested_path": "auto", "native_config": True, "k1_c1": False}],
              ["path-selected", "cold", {"shadow": True}],
              ["shadow-drain-edge-batch", "edges", 1]]
    facts = []
    for p, lang in langs.items():
        value = {"language": lang, "sha256": manifest["files"][p]}
        events.extend([["walk-admitted", p, value], ["parse-source", p, value],
                       ["parse-output", p, value]])
        facts.extend([["raw-parse-sidecar", p, {}], ["prepared-source", p, value]])
    def cut_event(name, graph):
        count = Counter(r[0] for r in graph)
        return ["graph-cut", name, {"type": "*graph.Graph", "nodes": count["N"], "edges": count["E"]}]
    events.extend([cut_event("native-raw-live", raw),
         ["contract-registry-after-constant-refresh", "all", []],
         ["k3-supported-native-root", "go.mod", {"sha256": manifest["files"]["go.mod"],
                      "blake3": ROOT_B3, "tracked": None, "frozen": False}],
         ["k3-root-dependencies", "go.mod", [REC]], ["k3-root-seeds", "go.mod", [seed[2]]],
         cut_event("after-main", native_main), ["k3-di-complete", "all", {"eligible": 0}],
         ["k3-supported-native-mount-pre", "all", buckets | {"scan": []}],
         ["k3-supported-native-mount-post", "all", buckets],
         cut_event("pre-framework-1", native_pre), cut_event("post-frameworks", native_pre),
         cut_event("publication", publication)])
    typed_contract = typed(full[2]["meta"])
    record_key = ["", DEP, "go.mod", "", "consumer"]
    occurrence = {"contract": REC, "typed_meta": typed(REC["meta"])}
    trace = [["schema", "native", {"schema": "native-k3-v1", "selected": False,
              "scope": "supported", "corpus": "gortex", "manifest_sha256": ident["manifest_sha256"],
              "revision": F["PINS"]["SEED"][0]}],
             ["record", record_key, occurrence | {"all_ordinal": 0}],
             ["occurrence", [DEP, 0], occurrence],
             ["election", record_key, {"rank": 0, "winner": True, "owner": ""}],
             ["registry-complete", "all", {"ids": 1, "records": 1}]]
    ranks = [["hits", q, []] for q in QUERIES] + [["prefix-counts", q, [0]] for q in QUERIES]
    tokens = "fixture"
    native_rows = {"accepted-inputs": accepted, "native-events": events,
                   "native-parse-facts": facts, "native-k3-trace": trace,
                   "native-k3-typed": [["N", DEP, typed_contract]],
                   L["K3"]["NATIVE_BATCH"]: [full], "native-order": [{"class": "EI1", "event": "fixture"}],
                   "native-raw-live": raw, "after-main": native_main,
                   "pre-framework-1": native_pre, "post-frameworks": native_pre,
                   "publication": publication,
                   L["NATIVE_QUERIES"]: [[t, [cut, k], v] for cut in L["CUTS"]
                       for t, k, v in query_rows(native_pre, "native")],
                   "c5-native-raw": [["batch", "ordered", [1, 0]], ["N", DEP, [full[2], typed_contract]]],
                   "c5-native-sqlite": [["N", DEP, typed_contract]],
                   "c5-rank": ranks + [["totals", q, [1, 1]] for q in QUERIES],
                   "native-search-documents": [["symbol_fts", DEP, {"rowid": 1,
                       "repo_prefix": {"String": "", "Valid": True},
                       "tokens": {"String": tokens, "Valid": True}}]],
                   "native-split-shapes": [], "c5-native-shape-owner": []}
    specs = {}
    for name, rows in native_rows.items():
        path = native / (name + ".ndjson")
        ndjson(path, rows)
        specs[name] = {"sha256": sha(path.read_bytes()), "rows": len(rows)}
    ndjson(native / "native-receipt.json", [ident | {
        "revision": F["PINS"]["SEED"][0], "shadow": True, "drained_edges": 1,
        "requested_path": "auto", "accepted_files": len(langs), "admitted_files": len(langs),
        "parsed_files": len(langs), "parsed_languages": dict(Counter(langs.values())),
        "admitted_languages": dict(Counter(langs.values())), "streams": specs}])
    with sqlite3.connect(native / "native.sqlite") as db:
        db.execute("CREATE VIRTUAL TABLE symbol_fts USING fts5(node_id UNINDEXED, repo_prefix UNINDEXED, tokens)")
        db.execute("INSERT INTO symbol_fts VALUES (?, '', ?)", (DEP, tokens))
    db.close()
    for arm, spill in ARMS.items():
        target = scope / arm
        passlog(scope / (arm + ".test.log"), "TestW3ProductProjection")
        raw_p = {bytes.fromhex(k): base64.b64decode(v) for k, v in
                 read(target / "raw-admission-physical.ndjson.gz")}
        winners, restores, raw_held, private_held = [], [], [], []
        for row in held_raw:
            family, ident_key, v = row
            primary = key(row)
            w = {"family": family, "key": ident_key, "receipt": v["file_path"],
                 "restore": True, "store_key": b64(primary), "bytes": b64(raw_p[primary]), "value": v}
            winners.append(w)
            if family == "N":
                h = {"receipt": w["receipt"], "node": v, "bytes": w["bytes"]}
                raw_held.append([family, ident_key, h]); private_held.append([family, ident_key, h])
            else:
                raw_held.append([family, ident_key, {"receipt": w["receipt"], "live_bytes": w["bytes"]}])
                private_held.extend([[family, ident_key, {"receipt": w["receipt"], "live_bytes": None}],
                                     ["restore-E", ident_key, {"edge": v, "bytes": w["bytes"]}]])
            restores.append([family, ident_key, {"raw": w, "before_bytes": None, "after_bytes": w["bytes"],
                             "after_value": v, "manifest_retained": False, "manifest_proof": None}])
        restores.append(["restore-summary", "primary-N/E", {"additions": len(winners)}])
        frozen = [{"kind": 10, "path": b64(b".")},
                  {"kind": 11, "path": b64(b"go.mod"), "present": True, "digest": list(bytes.fromhex(ROOT_B3)),
                   "config": {"direct_deps": [MODULE], "contract_deps": [RECORD]}},
                  {"kind": 18, "path": b64(b"go.mod"), "present": True, "digest": list(bytes.fromhex(ROOT_B3)), "module": {}}]
        frozen += [{"kind": 18, "path": b64(p.encode())} for p in
                   ("package.json", "package-lock.json", "yarn.lock", "pnpm-lock.yaml")]
        frozen += [{"kind": 14, "path": b64(p.encode()), "classification": {
            "size": 20, "max_file_size": 1000, "language": "", "prefix_bytes": 20, "prefix_digest": [23]*32}} for p in NONPARSE]
        # Actual pre-request witness fields must match all Go-generated witnesses.
        witnesses = {c: read(target / (c + "-witness.ndjson"))[0] for c in P["STAGES"]}
        req_w = deepcopy(witnesses["published-manifest"])
        request_value = {"Witness": req_w, "ProvidersOff": True, "SkipPlaceholderSources": False,
                         "TrackedRepos": None, "BaseRecipe": [7]*32,
                         "Config": b64(json.dumps({"MaxFileSize": 1000}).encode())}
        early = [["root-dependencies", "go.mod", [MODULE]]] + [["constant-refresh", p, {
                     "raw_records": [], "questions": [], "answers_as_records": []}] for p in (FILE,)]
        early += [["post-main-DI-complete", "", {"eligible": 0}],
                  ["pre-router-join", "", {"records": [REC], "facts": {}}],
                  ["post-router-join", "", {"records": [REC], "overlap": None}]]
        inputs = [["root", "go.mod", {"checked": True, "present": True, "path": "go.mod", "blake3": ROOT_B3,
                      "frozen_inputs": req_w["FrozenInputs"], "tracked": {}, "deps": [MODULE], "records": [RECORD]}],
                  ["mount-before", "all", buckets | {"enabled": False}],
                  ["mount-cohort", "all", {"scan": False, "scan_files": [], "selected": {}, "missing": None}],
                  ["mount-after", "all", buckets | {"overlap": None}]]
        old = witnesses["published-relations"]
        reads = {"old_before": old, "old_after": old, "current": witnesses["publication"],
                 "old_pending": {"requested": "Contracts", "available": "Relations", "kind": "ErrStagePending"},
                 "contracts": {"state": "built", "rows": [full]}, "search": {"state": "built", "rows": ranks[:5]}}
        coverage = [{"witness": witnesses[cut],
                       "all": {"request_languages": [], "complete": False,
                               "error_type": "ErrLinksNotAvailable",
                               "languages": J["DEFERRED"],
                               "message": "links not available for gitignore, json, yaml",
                               "affected": []},
                       "selected": {"request_languages": J["SUPPORTED"],
                                    "complete": True}}
                      for cut in J["STAGES"]]
        pending = {bytes.fromhex(k): base64.b64decode(v) for k, v in read(target / "post-restore-physical.ndjson.gz")}
        edge_custody = [["E", r[1], {"edge": r[2], "sha256": sha(pending[key(r)])}]
                        for r in read(target / "post-restore.ndjson") if r[0] == "E"]
        # The inherited election checker accepts a complete elected owner trace.
        election = [{"tag": "record-election", "value": {"record": REC, "winner": True, "keep": True}}]
        # Match Go's sorted map keys without reordering nested struct fields.
        product_input = dict(sorted((ident | {"admitted": len(langs),
            "request": request_value, "config": {"MaxFileSize": 1000}}).items()))
        arm_rows = {"product-input.ndjson": [product_input],
                    "product-complete.ndjson": [{"complete": True, "owner_elapsed_ns": 1, "stages": "AQIDBgQF"}],
                    "stage-results.ndjson": [{"spill_threshold": spill, "stage": "capture", "value": True}],
                    "stage-samples.ndjson": [{"stage": stage, "event": event, "time_ns": i, "pid": 1, "error": ""}
                        for i, (stage, event) in enumerate((s, e) for s in ("readRebuildEarlyContractFacts", "runRebuildFrozenMain", "finish", "BeginRebuildContractOverlay") for e in ("entry", "exit"))],
                    "accepted-inputs.ndjson": accepted, "parse-receipts.ndjson": list(receipt_values.values()),
                    "owner-inputs.ndjson": [{"input": r["input"], "sha256": manifest["files"][p]} for p, r in receipt_values.items()],
                    "census.ndjson": [{"admitted": len(langs),
                        "by_id": dict(sorted(Counter(langs.values()).items())),
                        "by_path": dict(sorted(langs.items())),
                        "origins": {p: p for p in sorted(langs)}}],
                    "source-extraction-events.ndjson": [{"pid": 1, "event": e} for e in ("readFrozenRebuildInput", "extract")],
                    "c5-source-cut.ndjson": [["file_graph", 1]], "holdout-raw-winners.ndjson.gz": winners,
                    "holdout-restored.ndjson.gz": restores, "raw-admission-held.ndjson.gz": raw_held,
                    "post-isolation-held.ndjson.gz": private_held, "before-restore-held.ndjson.gz": private_held,
                    "holdout-checked-receipts.ndjson": [["held-receipt", p, {"key": receipt_values[p]["key"],
                          "input": receipt_values[p]["input"], "extractor": langs[p]}] for p in HELD],
                    "holdout-receipt-opens.ndjson": [[tag, p, {"key": receipt_values[p]["key"]} | ({} if tag.endswith("open") else
                         {"payload_sha256": receipt_values[p]["sha256"], "payload_bytes": receipt_values[p]["payload_bytes"]})]
                         for p in HELD for tag in ("D83-raw-omission-open", "D83-raw-omission-checked")],
                    **{c + "-holdout-scopes.ndjson": [{"p": 0, "f": 0, "t": 0, "v": 0}] for c in ("raw-admission", "post-isolation", "before-restore")},
                    "frozen-inputs.ndjson.gz": frozen, "k3-supported-inputs.ndjson": inputs,
                    "holdout-early-sources.ndjson": early, "early-contract-ids.ndjson": [{"cut": c, "ids": IDS} for c in ("before-clones", "pre-framework-1")],
                    "holdout-clone-ids.ndjson": [IDS], "holdout-position-1-dispatch.ndjson": [{"selected": False, "ids": IDS}],
                    **{f"late-{c}-ids.ndjson": [["contract-ID", DEP, DEP]] for c in ("complete", "selected")},
                    "contract-trace.ndjson": election, "contract-batches.ndjson": [["N", DEP, {"meta_types": typed_contract, "node": full[2]}]],
                    "post-restore-edge-custody.ndjson.gz": edge_custody,
                    "k3-publication-read.ndjson": [reads], "d72-coverage.ndjson": coverage,
                    "c5-rank.ndjson": ranks, "search-inputs.ndjson.gz": [["search-text", DEP, tokens]],
                    "publication-families.ndjson.gz": [["typed-N-meta", DEP, typed_contract],
                        ["search-stats", "global", {"Rows": 1, "Tokens": 1, "Count": 1, "Repos": [""]}],
                        ["search-doc", DEP, {"NodePresent": True, "ID": DEP, "Kind": "contract", "Rowid": 1,
                            "Repo": "", "Length": 1, "Terms": [{"Text": tokens, "Freq": 1}]}]],
                    **{f"k3-{c}-queries.ndjson": query_rows(read(target / (c + ".ndjson")), "product") for c in L["CUTS"]}}
        for name, rows in arm_rows.items():
            ndjson(target / name, rows)
        ndjson(target / "stream-digests.ndjson", [{"file": n, "present": True,
                  "sha256": sha((target / n).read_bytes()), "bytes": (target / n).stat().st_size}
                 for n in ("accepted-inputs.ndjson", "parse-receipts.ndjson", "source-extraction-events.ndjson")])
    request.unlink()  # Generated fixture request is not part of guest receipts.
    return reseal(root)


def passlog(path, selector):
    path.write_text(f"=== RUN   {selector}\n--- PASS: {selector} (0.01s)\nPASS\n")


def reseal(root):
    path = root / "GUEST-SHA256SUMS"
    names = sorted(p for p in (root / "receipts").glob("**/*") if p.is_file())
    path.write_text("".join(f"{sha(p.read_bytes())}  {p.relative_to(root).as_posix()}\n" for p in names))
    return path, sha(path.read_bytes())
