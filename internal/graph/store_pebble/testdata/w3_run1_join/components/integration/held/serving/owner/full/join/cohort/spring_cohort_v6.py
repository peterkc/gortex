"""Run1 no-copy successor of the independent v6 cohort exporter."""

import base64
from collections import Counter
import hashlib
import json
from pathlib import Path, PurePosixPath
import re
import runpy
import unicodedata


HERE = Path(__file__).resolve().parent
HELD = HERE.parents[4]
D72 = runpy.run_path(str(HELD / "offline-custody/supported-custody.py"))
SCOPE = Path("receipts/U5/gortex-supported")
ARMS = D72["ARMS"]
LIVE = D72["LIVE"]
IDENTITY = {
    "scope": "supported", "corpus": "gortex",
    "commit": "bac1db5d89d0b8fa2fa4a73628cefa98293e1e69",
    "manifest_sha256": (
        "68a6a518de43eb6c315fd06dccbc5ca5e0be2d5bf22f3cd4737ac7140f565022"
    ),
}
# Exact approved product and native identities, not the historical mixed run.
PRODUCT = "e6a607f03997da331d2ef1cbd6ddff51e6a4c7a3"
TREE = "432635adf2e055a672c802d482f8321b7bd074d1"
NATIVE = "1a742a090f940dfcd9469f7bebda56352fc5edf3"
PINS = {
    "SEED": (NATIVE, "5dd74d972ac450a9b9c945623387112448f550d6"),
    "HEAD": (PRODUCT, TREE),
    "CORPUS": (IDENTITY["commit"],
               "80d872c9046d97633f2e2a2b380d7a2646b0eaaa"),
}
STAGES = dict(zip(("published-manifest", "published-file_graph",
                   "published-relations", "published-contracts",
                   "published-derived", "publication"), (1, 2, 3, 6, 4, 5)))
PRIVATE = ("raw-admission", "post-isolation", "after-main",
           "pre-framework-1", "post-frameworks")
HELD_CUTS = ("raw-admission", "post-isolation", "before-restore")
# All names are emitted by exact e6 and staged by the final publication join.
# The map is a same-arm binding, not evidence from another spill.
SOURCES = (
    "product-input.ndjson", "product-complete.ndjson", "stage-results.ndjson",
    "accepted-inputs.ndjson", "owner-inputs.ndjson", "parse-receipts.ndjson",
    "census.ndjson", "stream-digests.ndjson",
    "source-extraction-events.ndjson",
    "frozen-inputs.ndjson.gz", "k3-supported-inputs.ndjson",
    "holdout-raw-winners.ndjson.gz", "holdout-checked-receipts.ndjson",
    "holdout-receipt-opens.ndjson", "holdout-restored.ndjson.gz",
    "post-restore.ndjson", "post-restore-physical.ndjson.gz",
    *(f"{cut}{suffix}" for cut in PRIVATE for suffix in
      (".ndjson", "-physical.ndjson.gz")),
    *(f"{cut}{suffix}" for cut in HELD_CUTS for suffix in
      ("-held.ndjson.gz", "-holdout-scopes.ndjson")),
    *(f"{cut}-witness.ndjson" for cut in STAGES),
)
SKIP_REASONS = frozenset(("large_document", "vector_data", "large_data_asset",
                          "large_image_asset", "untracked_asset"))
MODULE_PATHS = frozenset(("go.mod", "package.json", "package-lock.json",
                          "yarn.lock", "pnpm-lock.yaml"))


def require(ok, message):
    if not ok:
        raise ValueError(f"Spring cohort STOP: {message}")


def unique(pairs):
    result = {}
    for key, value in pairs:
        require(key not in result, f"duplicate key: {key!r}")
        result[key] = value
    return result


def malformed_constant(value):
    raise ValueError(f"nonfinite JSON constant: {value}")


def parse(raw):
    return json.loads(raw, object_pairs_hook=unique,
                      parse_constant=malformed_constant)


def same(a, b):
    # Python equates bool/int; these are distinct transport types.
    return json.dumps(a, sort_keys=True, allow_nan=False) == json.dumps(
        b, sort_keys=True, allow_nan=False)


def sha(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def sealed_path(path, expected):
    require(path.is_absolute() and path.is_file()
            and path.resolve(strict=True) == path and sha(path) == expected,
            f"missing, aliased or corrupt source {path.name}")


def outer(run):
    """Rebind exact scope to its outer manifest (caller trusted its SHA)."""
    require(run.scope.parts[-len(SCOPE.parts):] == SCOPE.parts,
            "foreign run scope")
    root = run.scope.parents[len(SCOPE.parts) - 1]
    seal = root / "GUEST-SHA256SUMS"
    require(seal.is_file() and seal.resolve(strict=True) == seal,
            "missing or aliased guest seal")
    raw = seal.read_bytes()
    pairs = []
    for line in raw.decode("utf-8").splitlines():
        match = re.fullmatch(r"([a-f0-9]{64})  ([a-zA-Z0-9._/-]+)", line)
        require(match is not None, "malformed guest seal row")
        digest, name = match.groups()
        require(all(p not in {"", ".", ".."} for p in name.split("/")),
                "aliased guest seal row")
        pairs.append((name, digest))
    full = unique(pairs)
    prefix = SCOPE.as_posix() + "/"
    expected = {p[len(prefix):]: h for p, h in full.items()
                if p.startswith(prefix)}
    require(run.hashes == expected and expected and not any(
        p.startswith("ORACLE-") for p in expected), "foreign scope source map")
    pin_path = root / "receipts/git-pins.tsv"
    sealed_path(pin_path, full.get("receipts/git-pins.tsv"))
    pins = unique((a, (b, c)) for a, b, c in (
        line.split("\t") for line in pin_path.read_text().splitlines()))
    require(all(pins.get(k) == v for k, v in PINS.items()), "foreign pin")
    return hashlib.sha256(raw).hexdigest()


def check_log(run, arm):
    path = run.file(f"{arm}.test.log")
    text = path.read_text(encoding="utf-8")
    require(re.search(r"^--- PASS: TestW3ProductProjection \([^)]+\)$",
                      text, re.M) is not None
            and "PASS" in text.splitlines()
            and "FAIL" not in text.splitlines(),
            "missing successful named Product test")


def source_map(run, arm):
    require(arm in ARMS, "foreign arm")
    hashes = {}
    for name in SOURCES:
        run.file(f"{arm}/{name}")
        hashes[name] = run.hashes[f"{arm}/{name}"]
    return hashes


def digest_bytes(value, label, *, nonzero=True):
    require(type(value) is list and len(value) == 32
            and all(type(n) is int and 0 <= n <= 255 for n in value)
            and (not nonzero or any(value)), f"invalid digest {label}")
    return bytes(value)


def path_bytes(value):
    decoded = base64.b64decode(value, validate=True)
    require(base64.b64encode(decoded).decode() == value,
            "noncanonical frozen path")
    return decoded.decode("utf-8")


def literal(path):
    require(D72["canonical"](path) and "\ufffd" not in path,
            f"invalid literal path {path!r}")
    return path


def normalized(path):
    return unicodedata.normalize("NFC", literal(path))


def request_identity(run, arm, ident):
    product = run.one(f"{arm}/product-input.ndjson")
    require(all(same(product[k], v) for k, v in ident.items()),
            "foreign Product request identity")
    request = product["request"]
    w = request["Witness"]
    require(request["ProvidersOff"] is True
            and request["SkipPlaceholderSources"] is False
            and request["TrackedRepos"] in (None, [])
            and w["Profile"] == "full" and type(w["Stage"]) is int
            and w["Stage"] == 1 and w["UsesGitIgnorePolicy"] is False,
            "foreign full profile or policy")
    fields = ("Input", "Recipe", "FrozenInputs")
    for field in fields:
        digest_bytes(w[field], field)
    digest_bytes(request["BaseRecipe"], "BaseRecipe")
    require(same(parse(base64.b64decode(request["Config"], validate=True)),
                 product["config"]), "owner and worker config differ")
    complete = run.one(f"{arm}/product-complete.ndjson")
    require(complete["complete"] is True and complete["stages"] == "AQIDBgQF"
            and type(complete["owner_elapsed_ns"]) is int
            and complete["owner_elapsed_ns"] > 0,
            "incomplete Product stage sequence")
    results = unique((r["stage"], r) for r in run.rows(
        f"{arm}/stage-results.ndjson"))
    require(results and all(type(k) is str and k and "value" in r
                            and type(r["spill_threshold"]) is int
                            and r["spill_threshold"] == ARMS[arm]
                            for k, r in results.items()), "foreign spill")
    for cut, stage in STAGES.items():
        witness = run.one(f"{arm}/{cut}-witness.ndjson")
        require(type(witness["Stage"]) is int and witness["Stage"] == stage
                and witness["Profile"] == "full" and all(same(w[k], witness[k])
                for k in (*fields, "Dependencies", "UsesGitIgnorePolicy",
                          "PlatformCatalogRevision")),
                f"foreign W request identity {cut}")
    return product, w


def classification(row, max_size):
    f = row["classification"]
    size, limit = f["size"], f["max_file_size"]
    lang = f.get("language", "")
    reason = f.get("content_skip_reason", "")
    prefix = f.get("prefix_bytes", 0)
    require(type(size) is int and size >= 0 and type(limit) is int
            and limit == max_size and type(lang) is str
            and lang == lang.strip()
            and type(prefix) is int and prefix >= 0,
            "bad checked classification")
    oversized = bool(lang) and limit > 0 and size > limit
    require(reason == "" or reason in SKIP_REASONS and lang and not oversized,
            "bad checked content skip")
    raw = digest_bytes(f.get("prefix_digest", [0] * 32), "prefix",
                       nonzero=False)
    require((any(raw) and prefix == min(size, 512)) or
            (not any(raw) and prefix == 0 and (oversized or reason)),
            "bad checked prefix")
    return oversized, bool(reason)


def frozen_inventory(rows, manifest, config):
    max_size = config["MaxFileSize"]
    require(type(max_size) is int, "foreign frozen file size limit")
    max_size = max(0, max_size)
    classes, modules, go_root = {}, {}, []
    close_root = 0
    for row in rows:
        kind = row["kind"]
        require(type(kind) is int and 1 <= kind <= 18, "unknown frozen kind")
        name = path_bytes(row["path"])
        if kind == 10 and name == ".":
            close_root += 1
        if kind == 14:
            require(literal(name) in manifest and name not in classes,
                    "foreign or duplicate classification")
            require(not row.get("present") and "digest" not in row,
                    "unexpected classification row payload")
            classification(row, max_size)
            classes[name] = row["classification"]
        elif kind == 18:
            require(name in MODULE_PATHS and name not in modules,
                    "unexpected or duplicate root module fact")
            if name == "go.mod":
                require(row.get("present") is True
                        and type(row.get("module")) is dict,
                        "missing present root module")
                digest_bytes(row["digest"], "module root")
            else:
                require(row.get("present", False) is False
                        and "module" not in row and "digest" not in row,
                        "unexpected present module root")
            modules[name] = row
        elif kind == 11 and name == "go.mod":
            go_root.append(row)
    require(close_root == 1 and modules.keys() == MODULE_PATHS
            and len(go_root) == 1, "incomplete exact frozen inventory")
    return classes, modules["go.mod"], go_root[0]


def root_binding(run, arm, native_receipt, manifest, module, root, witness):
    events = [v for t, k, v in run.native(native_receipt, "native-events")
              if (t, k) == ("k3-supported-native-root", "go.mod")]
    require(len(events) == 1, "foreign native root event inventory")
    native = events[0]
    product = [v for t, k, v in run.rows(f"{arm}/k3-supported-inputs.ndjson")
               if (t, k) == ("root", "go.mod")]
    require(len(product) == 1, "foreign Product root event inventory")
    product = product[0]
    expected = native["blake3"]
    require(type(expected) is str and re.fullmatch(r"[0-9a-f]{64}", expected),
            "invalid independent root digest")
    require(native["sha256"] == manifest["go.mod"]
            and type(native["frozen"]) is bool
            and native["tracked"] in (None, {})
            and product["tracked"] in (None, {})
            and product["checked"] is True and product["present"] is True
            and product["path"] == "go.mod" and product["blake3"] == expected
            and same(product["frozen_inputs"], witness["FrozenInputs"])
            and root["present"] is True
            and digest_bytes(root["digest"], "kind 11").hex() == expected
            and digest_bytes(module["digest"], "kind 18").hex() == expected,
            "checked D26 root module/native/consumer binding differs")
    # V4 Go also hashes exact embedded D26 root bytes and checks the module
    # constructor against physical N. Do not use the module digest as a SHA.


def file_identity(node, raw):
    require(type(node) is dict and node["kind"] == "file",
            "invalid checked File node")
    ident = {"id": node["id"], "file_path": node.get("file_path", ""),
             "language": node.get("language", ""),
             "repo_prefix": node.get("repo_prefix", ""),
             "workspace_id": node.get("workspace_id", "")}
    require(all(type(v) is str for v in ident.values()) and ident["id"]
            and (ident["file_path"] or ident["id"]) == normalized(raw)
            and ident["repo_prefix"] == ident["workspace_id"] == ""
            and node.get("project_id", "") == "",
            f"foreign File identity {raw!r}")
    return ident


def receipt_origins(rows, owners, held, classes):
    result, nodeids = {}, set()
    for receipt in rows:
        inp, base = receipt["input"], receipt["base"]
        name = literal(inp["Path"])
        lang = base["EffectiveLanguage"]
        require(name in owners and same(inp, owners[name]["input"])
                and name not in result and lang in LIVE | {
                    v["effective_language"] for v in held.values()}
                and (name in held) == (lang not in LIVE),
                f"foreign checked parse origin {name!r}")
        require(type(inp["Kind"]) is int and inp["Kind"] == ord("f")
                and type(inp["Size"]) is int and inp["Size"] >= 0
                and type(inp["Language"]) is str and inp["Language"],
                f"invalid owner input {name!r}")
        digest_bytes(inp["Content"], "admitted content")
        fact = classes.get(name)
        if fact is not None:
            require(fact["size"] == inp["Size"]
                    and fact.get("language", "") == inp["Language"]
                    and not fact.get("content_skip_reason")
                    and (fact["max_file_size"] == 0
                         or fact["size"] <= fact["max_file_size"])
                    and (fact.get("prefix_bytes", 0) != fact["size"]
                         or fact["prefix_digest"] == inp["Content"]),
                    f"classification contradicts parse receipt {name!r}")
        nodes = base["Nodes"]
        require(nodes is None or type(nodes) is list, "invalid receipt Nodes")
        nodes = nodes or []
        require(type(base["File"]["NodeCount"]) is int
                and base["File"]["NodeCount"] == len(nodes),
                "wrong receipt node count")
        fs = [file_identity(n, name) for n in nodes if n["kind"] == "file"]
        require(len(fs) <= 1, f"multiple receipt Files {name!r}")
        f = fs[0] if fs else None
        if f is not None:
            require(f["id"] not in nodeids, "duplicate checked File ID")
            nodeids.add(f["id"])
        if name in held:
            require(lang == held[name]["effective_language"],
                    "named held extractor differs")
        status = "parsed-held" if name in held else "parsed-live"
        result[name] = {"status": status, "extractor": lang, "file": f}
    require(result.keys() == owners.keys() and held.keys() <= result.keys(),
            "incomplete independent checked parse origin inventory")
    return result


def skip_node(name, fact):
    # rebuildCheckedSkipNode + sizeSkipNode / contentSkipNode. The pinned
    # single-repo builder has empty workspace, project and repo prefix.
    p = normalized(name)
    lang = fact.get("language", "")
    size, limit = fact["size"], fact["max_file_size"]
    reason = fact.get("content_skip_reason", "")
    if lang and limit > 0 and size > limit:
        return {"id": p, "file_path": p, "language": lang, "kind": "file",
                "name": PurePosixPath(p).name, "meta": {
                    "skip_reason": "size", "skipped_due_to_size": True,
                    "file_size_bytes": size, "max_file_size_bytes": limit}}
    if reason:
        return {"id": p, "file_path": p, "language": lang, "kind": "file",
                "name": PurePosixPath(p).name, "start_line": 1, "meta": {
                    "skip_reason": reason, "skipped_due_to_content": True,
                    "file_size_bytes": size}}
    return None


def finish_origins(parsed, classes, nonparse, census):
    origins = dict(parsed)
    skips = {}
    for name, fact in classes.items():
        if name in parsed:
            continue
        skip = skip_node(name, fact)
        if skip:
            # The same pinned D72 producer rejects held checked skips at
            # w3_holdout_observer.go:87–90; no held skip result can pass here.
            require(skip["language"] in LIVE, f"unexpected held skip {name!r}")
            origins[name] = {"status": "skip-live", "extractor": "",
                             "file": file_identity(skip, name)}
            skips[name] = skip
        else:
            require(not fact.get("language"),
                    f"unadmitted non-skip language {name!r}")
            origins[name] = {"status": "nonparse", "extractor": "",
                             "file": None}
    require(nonparse.keys() <= origins.keys() and all(
        origins[p]["status"] == "nonparse" for p in nonparse),
        "missing independent nonparse support classification")
    ids = [v["file"]["id"] for v in origins.values() if v["file"] is not None]
    require(len(ids) == len(set(ids)), "duplicate normalized File ID")
    bypath = {p: v["extractor"] for p, v in parsed.items()}
    graph_origins = unique((normalized(p), p) for p, v in origins.items()
                           if v["status"] != "nonparse")
    expected = {"admitted": len(parsed), "by_path": bypath,
                "by_id": dict(Counter(bypath.values())),
                "origins": graph_origins}
    require(same(census, expected), "incomplete or foreign census/origins")
    return origins, skips


def check_file_cut(rows, origins, skips, cut):
    # Expected identities derive from checked parse receipts, not this cut.
    expected = {f["id"]: (p, f) for p, v in origins.items()
                if (f := v["file"]) is not None and
                (cut == "raw-admission" or v["status"] != "parsed-held")}
    observed = {}
    for family, key, val in rows:
        if family == "N":
            require(type(key) is str and val["id"] == key,
                    f"wrong node identity {cut}")
            if val["kind"] != "file":
                continue
            require(key not in observed and key in expected,
                    f"foreign or duplicate File {cut}/{key!r}")
            p, f = expected[key]
            require(same(file_identity(val, p), f),
                    f"wrong checked File {cut}/{key!r}")
            if p in skips:
                stub = skips[p]
                require(all(same(val.get(k), v) for k, v in stub.items()),
                        f"wrong checked skip node {cut}/{key!r}")
            observed[key] = f
        elif family != "E":
            raise ValueError(f"foreign logical family in {cut}")
    require(observed.keys() == expected.keys(), f"missing File at {cut}")


def check_d72(run, arm, custody, selected, origins):
    require(set(custody) == {"raw_p", "receipts", "winners", "private_absence",
                            "holdout"}, "malformed checked D72 arm result")
    receipts = {p: (r["key"], r["sha256"], r["payload_bytes"], r["input"])
                for p, r in selected.items()}
    require(custody["receipts"] == receipts, "foreign checked D72 receipts")
    winners = D72["unique"](((D72["graph_key"](r["family"], r["key"]), r)
                            for r in run.rows(
        f"{arm}/holdout-raw-winners.ndjson.gz")), arm)
    require(custody["winners"] == winners, "foreign D72 winner result")
    restored = D72["read_restore"](run, arm, winners)
    for cut in HELD_CUTS:
        D72["scope"](run, arm, cut, raw_p=custody["raw_p"] if
                     cut == "raw-admission" else None)
        before = restored if cut == "before-restore" else None
        D72["held_rows"](run, arm, cut, winners, raw=cut == "raw-admission",
                         restored=before)
    for path in selected:
        file = origins[path]["file"]
        if file is not None:
            ident = ("N", file["id"])
            require(ident in winners and winners[ident]["receipt"] == path,
                    "held File is not the checked winner")
            require(same(file_identity(winners[ident]["value"], path), file),
                    "held File winner differs from parse receipt")
            for cut in ("post-isolation", "after-main"):
                require(same(custody["private_absence"][cut].get(ident),
                             winners[ident]["value"]),
                        f"held File not absent at {cut}")
    # The restore evidence is not allowed to choose the producer cohort.
    expected = {k: v["after_value"] for k, v in restored.items()
                if v["after_value"] is not None}
    require(D72["logical"](run.rows(f"{arm}/post-restore.ndjson"), winners,
                           arm) == expected, "post-restore logical differs")
    # Match physical restored primaries, not a serving snapshot.
    packet = HELD.parent.parent / "packet-candidate"
    compare = runpy.run_path(str(packet / "compare.py"))
    primaries = {D72["primary"](key, compare): key for key in restored}
    physical, _ = D72["physical"](run, arm, "post-restore", primaries)
    for key, ident in primaries.items():
        wanted = restored[ident]["after_bytes"]
        expected_bytes = D72["b64"](wanted) if wanted is not None else None
        require(physical.get(key) == expected_bytes,
                "post-restore physical differs")


def canonical_row(value):
    # The Go checker marshals the struct before accepting; respect struct
    # field order while sorting only its two Go maps. HTML-escape as Go does.
    value = dict(value)
    for name in ("checked_sources", "origins"):
        value[name] = dict(sorted(value[name].items()))
    text = json.dumps(value, ensure_ascii=False, separators=(",", ":"),
                      allow_nan=False)
    for char in ("<", ">", "&", "\u2028", "\u2029"):
        text = text.replace(char, f"\\u{ord(char):04x}")
    return (text + "\n").encode("utf-8")


def check_v6_witness_abi(run, arm, origins):
    expected = sorted({v["extractor"] for v in origins.values()
                       if v["status"] == "parsed-held"})
    require(expected == ["gitignore", "json", "yaml"],
            "foreign supported deferred census")
    for cut in ("published-relations", "published-contracts", "publication"):
        w = run.one(f"{arm}/{cut}-witness.ndjson")
        relation = w["Relations"]
        require(relation["IsolationChecked"] is True
                and same(relation["DeferredLanguages"], expected),
                f"wrong actual deferred census {cut}")
        require(relation["IsolationDependencies"] in (None, []),
                f"unsupported isolation dependency {cut}")


def write_cohort(path, arm, seal, sources, witness, origins):
    value = {"arm": arm, "spill_threshold": ARMS[arm], "product": PRODUCT,
             "tree": TREE, "manifest_sha256": IDENTITY["manifest_sha256"],
             "guest_sha256": seal, "checked_sources": sources,
             "scope": {"repo_prefix": "", "workspace_id": ""},
             "input": witness["Input"], "recipe": witness["Recipe"],
             "frozen": witness["FrozenInputs"], "origins": origins}
    raw = canonical_row(value)
    target = path / "qualified-spring-cohort.ndjson"
    require(not target.exists() and not target.is_symlink(),
            "qualified cohort already exists")
    with target.open("xb") as stream:
        stream.write(raw)
    target.chmod(0o400)
    digest = hashlib.sha256(raw).hexdigest()
    sealed_path(target, digest)
    require(target.stat().st_size == len(raw), "wrong generated cohort size")
    return {"path": str(target), "sha256": digest, "size": len(raw)}


def export_cohort(run, arm, *, custody, selection, identity, output_arm_dir):
    """Build the scoped descriptor after independent same-arm checks only.

    `run` is the original authenticated full-scope SealedRun. Caller owns
    trusted expected outer SHA and the exact D72 + four-source checks.
    The descriptor is a premise for the disposable Go verifier, not credit.
    """
    require(arm in ARMS and same(identity, IDENTITY), "foreign identity")
    output_arm_dir = Path(output_arm_dir)
    require(output_arm_dir.name == arm and output_arm_dir.is_absolute()
            and output_arm_dir.resolve(strict=True) == output_arm_dir
            and output_arm_dir.is_dir()
            and not output_arm_dir.is_relative_to(run.scope.parents[2]),
            "generated output overlaps sealed guest")
    seal = outer(run)
    check_log(run, arm)
    ident, manifest, held, nonparse = D72["selection"](run, selection)
    require(same(ident, identity), "foreign checked selection")
    sources = source_map(run, arm)
    product, witness = request_identity(run, arm, ident)
    native = D72["check_native"](run, ident, manifest, held, nonparse, NATIVE)
    selected = D72["receipt_inventory"](run, arm, ident, manifest, native,
                                        held, nonparse)
    owners = unique((r["input"]["Path"], r) for r in run.rows(
        f"{arm}/owner-inputs.ndjson"))
    classes, mod, root = frozen_inventory(
        run.rows(f"{arm}/frozen-inputs.ndjson.gz"), manifest,
        product["config"])
    root_binding(run, arm, native[0], manifest, mod, root, witness)
    parsed = receipt_origins(run.rows(f"{arm}/parse-receipts.ndjson"), owners,
                             held, classes)
    origins, skips = finish_origins(parsed, classes, nonparse,
                                   run.one(f"{arm}/census.ndjson"))
    check_d72(run, arm, custody, selected, origins)
    for cut in ("raw-admission", "post-isolation", "after-main"):
        check_file_cut(run.rows(f"{arm}/{cut}.ndjson"), origins, skips, cut)
    check_v6_witness_abi(run, arm, origins)
    require(outer(run) == seal and source_map(run, arm) == sources,
            "source changed during cohort qualification")
    return write_cohort(output_arm_dir, arm, seal, sources, witness, origins)
