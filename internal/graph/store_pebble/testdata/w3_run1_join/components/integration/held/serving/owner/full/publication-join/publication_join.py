"""Scratch supported K3 publication join. No serving or comparator credit."""

from dataclasses import dataclass
import gzip
import hashlib
from itertools import zip_longest
from pathlib import Path
import runpy
import subprocess
import sys
from tempfile import TemporaryDirectory


HERE = Path(__file__).resolve().parent
OWNER = HERE.parents[1]
HELD = OWNER.parents[1]
BASE = HELD.parent
LOADER = runpy.run_path(str(OWNER / "loader/k3-supported-join.py"))
PUB = LOADER["PUBLICATION"]
D72 = LOADER["CUSTODY"]
PACKET = LOADER["PACKET"]
FILES = BASE / "publication"
C5 = runpy.run_path(str(FILES / "c5/compare.py"))
PHYS = runpy.run_path(str(FILES / "compare-publication.py"))
COMPARE = runpy.run_path(str(FILES / "compare.py"))

require = PUB["require"]
sha = PUB["sha"]
same = C5["same"]
ARMS = PUB["ARMS"]
SCOPE = PUB["SCOPE"]
STAGES = PUB["STAGES"]
PINS = PUB["PINS"] | {
    "HEAD": ("e6a607f03997da331d2ef1cbd6ddff51e6a4c7a3",
             "432635adf2e055a672c802d482f8321b7bd074d1"),
}

CUTS = ("published-relations", "publication")
PRIVATE = "post-restore-physical.ndjson.gz"
EDGE_CUSTODY = "post-restore-edge-custody.ndjson.gz"
RESTORED = "post-restore.ndjson"
SERVING = (
    PRIVATE, EDGE_CUSTODY, RESTORED, "census.ndjson", "parse-receipts.ndjson",
    "stage-results.ndjson", "product-input.ndjson", "product-complete.ndjson",
    "k3-publication-read.ndjson", "c5-rank.ndjson",
    "publication-families.ndjson.gz",
    *(f"{cut}{suffix}" for cut in CUTS for suffix in
      (".ndjson", "-physical.ndjson.gz", "-witness.ndjson")),
)
CUSTODY_FILES = (
    "accepted-inputs.ndjson", "owner-inputs.ndjson", "stream-digests.ndjson",
    "holdout-raw-winners.ndjson.gz", "holdout-restored.ndjson.gz",
    "holdout-checked-receipts.ndjson", "holdout-receipt-opens.ndjson",
    "holdout-clone-ids.ndjson", "holdout-position-1-dispatch.ndjson",
    "late-complete-ids.ndjson", "late-selected-ids.ndjson",
    "published-file_graph.ndjson", "published-contracts.ndjson",
    *(f"{cut}{suffix}" for cut in ("raw-admission", "post-isolation",
      "before-restore") for suffix in
      ("-held.ndjson.gz", "-holdout-scopes.ndjson")),
    *(f"{cut}{suffix}" for cut in ("raw-admission", "post-isolation",
      *D72["PRIVATE"]) for suffix in (".ndjson", "-physical.ndjson.gz")),
)
STOP = (
    "STOP: no independent full serving proof/result contract and no "
    "qualified sealed supported corpus; publication fixture only"
)


@dataclass(frozen=True, slots=True)
class FixtureRequest:
    arm: str
    path: Path
    spill: int
    guest_sha256: str
    manifest_sha256: str
    # Same-arm sealed input descriptors: basename, SHA-256, size.
    files: tuple[tuple[str, str, int], ...]


def load(*args, **kwargs):
    """The scratch candidate has no production success path."""
    raise ValueError(STOP)


def stage_inputs(root, hashes, scratch):
    inputs = {}

    def stage(name, *, optional=False):
        path = PUB["stage_file"](root, scratch, hashes, name,
                                 optional=optional)
        if path is not None:
            inputs[name] = (hashes[name], path.stat().st_size)
        return path

    def local(name, *, optional=False):
        return stage((SCOPE / name).as_posix(), optional=optional)

    pins = {}
    for line in stage("receipts/git-pins.tsv").read_text("utf-8").splitlines():
        label, commit, tree = line.split("\t")
        C5["put"](pins, label, (commit, tree))
    require({label: pins.get(label) for label in PINS} == PINS,
            "wrong sealed native, Product or corpus commit/tree pins")
    for log, case in PUB["CONTROLS"].items():
        PUB["passed"](stage(f"receipts/U5/{log}"), case)
    for name in PUB["CONTROL_STREAMS"]:
        stage(f"receipts/U5/{name}")
    local("manifest.json")
    local("ORACLE/native-receipt.json")
    PUB["passed"](local("ORACLE.test.log"),
                  "TestRebuildNativeLanguageProjection")
    for name in dict.fromkeys((*PUB["NATIVE_ROWS"], "accepted-inputs",
                               "native-raw-live", *D72["PRIVATE"])):
        local(f"ORACLE/{name}.ndjson")
    for suffix in ("", "-wal", "-shm"):
        local(f"ORACLE/native.sqlite{suffix}", optional=bool(suffix))
    for arm in ARMS:
        PUB["passed"](local(f"{arm}.test.log"), "TestW3ProductProjection")
        required = dict.fromkeys((
            *PUB["PRODUCT_STREAMS"], *SERVING, *CUSTODY_FILES,
            *(f"{cut}{suffix}" for cut in STAGES for suffix in
              ("-physical.ndjson.gz", "-witness.ndjson")),
        ))
        for name in required:
            local(f"{arm}/{name}")
        for name in ("c5-late-read.ndjson", "holdout-position-1-ids.ndjson"):
            local(f"{arm}/{name}", optional=True)
    return inputs


def native_route(run, receipt, identity):
    shadow, drained = receipt["shadow"], receipt["drained_edges"]
    require(all(same(receipt[k], v) for k, v in identity.items())
            and receipt["revision"] == PINS["SEED"][0]
            and receipt["requested_path"] == "auto"
            and type(shadow) is bool and type(drained) is int
            and (drained > 0 if shadow else drained == 0)
            and "stop" not in receipt and "k3_selected" not in receipt,
            "wrong native route or receipt")
    events = list(run.native(receipt, "native-events"))
    recipe, = (r for f, k, r in events if (f, k) == ("recipe", "native"))
    selected, = (r for f, k, r in events
                 if (f, k) == ("path-selected", "cold"))
    want_type = "*graph.Graph" if shadow else "*store_sqlite.Store"
    cut, = (r for f, k, r in events if (f, k) == ("graph-cut", "after-main"))
    batches = [r for f, k, r in events
               if (f, k) == ("shadow-drain-edge-batch", "edges")]
    require(recipe["k1_c1"] is False and recipe["native_config"] is True
            and selected["shadow"] is shadow and cut["type"] == want_type
            and all(type(n) is int and n > 0 for n in batches)
            and sum(batches) == drained, "native route events differ")
    for name in PUB["NATIVE_ROWS"]:
        if name == "native-events":
            continue
        # Exhaust the existing receipt reader; it verifies the count and SHA.
        for _ in run.native(receipt, name):
            pass
    return "shadow" if shadow else "direct"


def checked_physical(path):
    previous = ""
    for key, payload in PHYS["rows"](path):
        require(bytes.fromhex(key).hex() == key and key > previous
                and type(payload) is str, f"invalid physical row: {path}")
        previous = key
        yield key, D72["b64"](payload)


def stage_private(path):
    # These are separate producer scans. Match pending E coverage and the
    # exact observed wire digest without asserting its typed interpretation.
    pending = ((key, raw) for key, raw in checked_physical(path / PRIVATE)
               if key.startswith("4501"))
    logical = ((key, value) for family, key, value in
               C5["rows"](path / RESTORED) if family == "E")
    with gzip.open(path / EDGE_CUSTODY, "rb") as stream:
        for physical, pair, raw in zip_longest(pending, logical, stream):
            require(all(v is not None for v in (physical, pair, raw)),
                    f"{path.name}: incomplete post-restore edge custody")
            family, key, body = C5["read_json"](raw)
            ident = D72["graph_key"](family, key)
            edge = body["edge"]
            digest = hashlib.sha256(physical[1]).hexdigest()
            require(family == "E" and D72["edge_ident"](edge) == ident
                    and physical[0] == D72["primary"](ident, COMPARE).hex()
                    and same((key, edge), pair) and body["sha256"] == digest,
                    f"{path.name}: foreign or duplicate post-restore custody")


def arm_witnesses(path, product):
    arm = path.name
    request = product["request"]["Witness"]
    require(request["Profile"] == "full" and same(request["Stage"], 1)
            and request["UsesGitIgnorePolicy"] is False,
            f"{arm}: wrong bound FullProfile request")
    fields = ("Input", "Recipe", "FrozenInputs", "Dependencies",
              "UsesGitIgnorePolicy", "PlatformCatalogRevision")
    for cut in STAGES:
        witness = PUB["read_one"](C5, path / f"{cut}-witness.ndjson")
        require(all(same(witness[field], request[field]) for field in fields),
                f"{arm}/{cut}: witness differs from bound request")
        witnesses = [(key, raw) for key, raw in checked_physical(
            path / f"{cut}-physical.ndjson.gz") if key.startswith("57")]
        require(len(witnesses) == 1 and witnesses[0][0] == "57"
                and witnesses[0][1],
                f"{arm}/{cut}: missing or duplicate physical W witness")
    # Immutable consumer checks retained Relations, typed Contracts pending,
    # current Search, and exact checked Contracts/rank query rows.
    PUB["reads"](C5, path)


def product_arm(run, arm, identity):
    path = run.scope / arm
    product = run.one(f"{arm}/product-input.ndjson")
    complete = run.one(f"{arm}/product-complete.ndjson")
    results = D72["unique"](((row["stage"], row) for row in
                            run.rows(f"{arm}/stage-results.ndjson")), arm)
    require(all(same(product[k], v) for k, v in identity.items())
            and complete["complete"] is True
            and complete["stages"] == "AQIDBgQF"
            and results and all(type(k) is str and k and "value" in r
                                and same(r["spill_threshold"], ARMS[arm])
                                for k, r in results.items()),
            f"{arm}: foreign/full/spill stage results")
    for tag, _, _ in C5["triple"](path / "publication-families.ndjson.gz"):
        require(tag != "omission", f"{arm}: supported D83 omission")
    arm_witnesses(path, product)
    stage_private(path)
    PUB["typed_coverage"](C5, path)


def strict_after_main(run, arm, custody, out):
    """Explain exact D72 absences without changing the strict STOP ledger."""
    native = run.file("ORACLE/after-main.ndjson")
    product = run.file(f"{arm}/after-main.ndjson")
    ledger = out / "differences.ndjson"
    result = subprocess.run([
        sys.executable, "-I", str(FILES / "compare.py"), "supported", "gortex",
        "after-main", str(native), str(product), str(out / "scratch.sqlite"),
        str(ledger), "--strict", "--required-family=N", "--required-family=E",
    ], capture_output=True, check=False)
    require(result.stdout and not result.stderr
            and result.returncode in (0, 1),
            f"{arm}: strict after-main comparator failed: {result.stderr!r}")
    (out / "strict-summary.json").write_bytes(result.stdout)
    report = C5["read_json"](result.stdout)
    expected = custody["private_absence"]["after-main"]
    wanted = len(expected)
    classes = {"unknown discrepancy": wanted} if wanted else {}
    require(report["classes"] == classes and not report["family_stop"]
            and report["cut"] == "after-main"
            and same(report["different_key_groups"], wanted)
            and report["status"] == ("STOP" if wanted else "cut-compared")
            and result.returncode == bool(wanted)
            and report["input_sha256"] == {"native": sha(native),
                                            "rebuild": sha(product)},
            f"{arm}: strict after-main has an unbound discrepancy")

    # Retain the exact raw native transport bytes. Do not serialize a value
    # back into an alleged native receipt or treat Product wire as native.
    found = {}
    encode = COMPARE["encode"]
    with native.open("rb") as rows:
        for number, raw in enumerate(rows, 1):
            family, key, value = LOADER["parse"](raw)
            ident = D72["graph_key"](family, key)
            if ident in expected:
                require(ident not in found
                        and encode(expected[ident]) == encode(value),
                        f"{arm}: non-exact native D72 row")
                found[ident] = (value, number, hashlib.sha256(raw).hexdigest())
    require(found.keys() == expected.keys(), f"{arm}: missing native D72 key")

    observed = {}
    for row in map(LOADER["parse"], ledger.read_bytes().splitlines()):
        ident = D72["graph_key"](row["family"], row["key"])
        require(ident in found and ident not in observed
                and encode(row["native"]) == encode([found[ident][0]])
                and row["rebuild"] == [] and row["proof"] is None
                and row["class_"] == "unknown discrepancy",
                f"{arm}: strict after-main row lacks exact D72 custody")
        winner = custody["winners"][ident]
        held_receipt = custody["receipts"][winner["receipt"]]
        key = D72["b64"](winner["store_key"])
        raw = D72["b64"](winner["bytes"])
        require(key == D72["primary"](ident, COMPARE) and raw
                and encode(winner["value"]) == encode(found[ident][0]),
                f"{arm}: D72 key or winner bytes unbound")
        observed[ident] = {
            "family": row["family"], "key": row["key"],
            "difference_sha256": row["difference_sha256"],
            "native_line": found[ident][1], "native_sha256": found[ident][2],
            "pending_key": key.hex(), "pending_winner_sha256":
            hashlib.sha256(raw).hexdigest(), "held_path": winner["receipt"],
            "receipt_key": held_receipt[0], "receipt_sha256": held_receipt[1],
        }
    require(observed.keys() == expected.keys(),
            f"{arm}: missing D72 ledger row")
    return {"exit": result.returncode, "status": report["status"],
            "summary_sha256": hashlib.sha256(result.stdout).hexdigest(),
            "ledger_sha256": sha(ledger),
            "private_absence": list(observed.values())}


def fixture_join(guest, expected_sha, *, native_revision, product_revision,
                 verify_fixture):
    """Run bounded synthetic orchestration; return STOP and no credit."""
    require((native_revision, product_revision)
            == (PINS["SEED"][0], PINS["HEAD"][0]), "wrong approved revisions")
    require(callable(verify_fixture), "missing fixture callback")
    original = LOADER["open_run"](Path(guest), expected_sha)
    root, hashes = PUB["seal"](guest, expected_sha, original)
    with TemporaryDirectory(prefix="fixture-stage-", dir=HERE) as temp:
        scratch = Path(temp)
        inputs = stage_inputs(root, hashes, scratch)
        scope = scratch / SCOPE
        prefix = SCOPE.as_posix() + "/"
        run = LOADER["SealedRun"](scope, {
            name.removeprefix(prefix): digest for name, (digest, _) in
            inputs.items() if name.startswith(prefix)
        })
        selection = LOADER["SELECTION"]
        identity, _, held, _ = D72["selection"](run, selection)
        receipt = run.one("ORACLE/native-receipt.json")
        route = native_route(run, receipt, identity)
        custody = D72["check"](run, selection, native_revision=native_revision,
                               packet=PACKET)
        LOADER["check_held_binding"](run, custody, held)
        PUB["typed_coverage"](C5, scope / "ORACLE", native=True)
        for arm in ARMS:
            product_arm(run, arm, identity)

        checks = scratch / "checks"
        checks.mkdir()
        c5 = PUB["run_c5"](C5, scope, checks / "c5")
        physical = checks / "physical"
        physical.mkdir()
        require(PHYS["compare"](scope / "PRODUCT", scope / "PRODUCT-1",
                                physical) == 0, "strict physical STOP")
        summary = C5["read_json"]((physical / "summary.json").read_bytes())
        require(summary["status"] == "strict-byte-equal"
                and not any(family.endswith(":O")
                            for cut in summary["cuts"].values()
                            for family in cut["counts"]), "physical omission")
        ordinary = {}
        for arm in ARMS:
            out = checks / f"{arm}-after-main"
            out.mkdir()
            ordinary[f"{arm}-after-main"] = strict_after_main(
                run, arm, custody[arm], out)
            out = checks / f"{arm}-publication"
            out.mkdir()
            ordinary[f"{arm}-publication"] = PUB["ordinary_cut"](
                C5, scope, "publication", arm, out)
        fixture_acks = []
        for arm, spill in ARMS.items():
            request = FixtureRequest(
                arm, scope / arm, spill, expected_sha,
                identity["manifest_sha256"], tuple(
                    (name, *inputs[f"{prefix}{arm}/{name}"])
                    for name in SERVING
                ),
            )
            require(verify_fixture(request) is request,
                    f"{arm}: missing, partial or foreign fixture result")
            fixture_acks.append(arm)
        for name, (digest, size) in inputs.items():
            path = scratch / name
            require(path.resolve(strict=True) == path and path.is_file()
                    and path.stat().st_size == size and sha(path) == digest,
                    f"staged input changed: {name}")
        return {"status": "STOP", "fixture_only": True,
                "serving_credit": False,
                "blocker": STOP, "fixture_acks": fixture_acks,
                "guest_sha256": expected_sha, "native_route": route,
                "native_revision": native_revision,
                "product_revision": product_revision,
                "manifest_sha256": identity["manifest_sha256"],
                "inputs_sha256": {k: d for k, (d, _) in inputs.items()},
                "c5": c5, "physical_sha256": sha(physical / "summary.json"),
                "ordinary": ordinary}
