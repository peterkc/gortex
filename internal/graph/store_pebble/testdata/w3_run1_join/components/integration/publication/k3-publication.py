"""Offline supported D26 publication evidence; never grants private K3 credit."""

from contextlib import closing, redirect_stdout
import hashlib
import io
from pathlib import Path
import re
import runpy
import shutil
import sqlite3
import subprocess
import sys
from tempfile import TemporaryDirectory


PACKET = Path(__file__).resolve().parent
SCOPE = Path("receipts/U5/gortex-supported")
PINS = {
    "SEED": ("1a742a090f940dfcd9469f7bebda56352fc5edf3", "5dd74d972ac450a9b9c945623387112448f550d6"),
    "HEAD": ("c6cf37e113fcbce1e96c6afe3a5cc7175bbbe773", "2e800574d39faa0800b9e011f4348bcefcab4864"),
    "CORPUS": ("bac1db5d89d0b8fa2fa4a73628cefa98293e1e69", "80d872c9046d97633f2e2a2b380d7a2646b0eaaa"),
}
ARMS = {"PRODUCT": 1048576, "PRODUCT-1": 1}
CONTROLS = {
    "native-stored-facts.log": "TestW3NativeStoredFacts",
    "native-status-codes.log": "TestW3NativeStatusCodes",
    "product-c5-controls.log": "TestW3C5FactsControls",
}
CONTROL_STREAMS = (
    "native-status-codes/native-status-control.ndjson",
    "native-status-codes/native-typed-status.ndjson",
    "native-status-codes/c5-edge-status-control.ndjson",
    "product-c5-controls/c5-product-controls.ndjson",
)
NATIVE_ROWS = (
    "after-main", "publication", "native-events", "c5-native-raw", "c5-native-sqlite",
    "c5-rank", "native-search-documents", "native-split-shapes", "c5-native-shape-owner",
)
PRODUCT_STREAMS = (
    "after-main.ndjson", "publication.ndjson", "publication-families.ndjson.gz",
    "product-input.ndjson", "product-complete.ndjson", "c5-source-cut.ndjson",
    "source-extraction-events.ndjson", "contract-batches.ndjson", "parse-receipts.ndjson",
    "c5-rank.ndjson", "search-inputs.ndjson.gz", "stage-results.ndjson",
    "k3-publication-read.ndjson",
)
STAGES = dict(zip(("published-manifest", "published-file_graph", "published-relations",
                   "published-contracts", "published-derived", "publication"),
                  (1, 2, 3, 6, 4, 5), strict=True))


def require(ok, message):
    if not ok:
        raise ValueError(message)


def sha(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def seal(guest, expected_sha, run):
    guest = Path(guest).absolute()
    require(guest.name == "GUEST-SHA256SUMS" and guest.resolve(strict=True) == guest
            and run.scope == guest.parent / SCOPE, "wrong outer seal path or scope")
    raw = guest.read_bytes()
    require(hashlib.sha256(raw).hexdigest() == expected_sha, "wrong outer guest seal hash")
    hashes = {}
    for line in raw.decode("utf-8").splitlines():
        match = re.fullmatch(r"([a-f0-9]{64})  ([a-zA-Z0-9._/-]+)", line)
        require(match is not None, "malformed outer guest seal")
        digest, path = match.groups()
        require(path not in hashes and all(p not in {"", ".", ".."} for p in path.split("/")),
                f"duplicate or aliased outer seal path: {path}")
        hashes[path] = digest
    prefix = SCOPE.as_posix() + "/"
    require(run.hashes == {p[len(prefix):]: h for p, h in hashes.items() if p.startswith(prefix)},
            "scope hashes differ from the trusted outer seal")
    return guest.parent, hashes


def stage_file(root, scratch, hashes, name, *, optional=False):
    src = root / name
    if optional and name not in hashes:
        require(not src.exists() and not src.is_symlink(), f"unsealed optional input: {name}")
        return None
    require(name in hashes and src.is_file() and src.resolve(strict=True) == src,
            f"missing, wrong or unsealed publication input: {name}")
    dst = scratch / name
    dst.parent.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(src, dst)
    require(sha(dst) == hashes[name], f"publication scratch copy hash differs: {name}")
    dst.chmod(0o400)
    return dst


def passed(log, case):
    text = log.read_text(encoding="utf-8")
    require(re.search(rf"^--- PASS: {re.escape(case)} \([^)]+\)$", text, re.M) is not None
            and "PASS" in text.splitlines() and "FAIL" not in text.splitlines(),
            f"missing successful named selector: {case}")


def read_one(c5, path):
    value, = c5["rows"](path)
    return value


def keyed(c5, rows, family):
    result = {}
    for tag, key, value in rows:
        require(tag == family and isinstance(key, str) and key, f"wrong query row: {tag}")
        c5["put"](result, key, value)
    return result


def reads(c5, path):
    witnesses = {cut: read_one(c5, path / f"{cut}-witness.ndjson") for cut in STAGES}
    for cut, stage in STAGES.items():
        w = witnesses[cut]
        require(type(w["Stage"]) is int and w["Stage"] == stage and w["Profile"] == "full"
                and all(c5["same"](w[field], witnesses["publication"][field])
                        for field in ("Input", "Recipe", "FrozenInputs")),
                f"{path.name}: foreign stage witness: {cut}")
        if cut in {"published-contracts", "published-derived", "publication"}:
            require(c5["same"](w["Contracts"], {"OmittedRecords": 0}),
                    f"{path.name}: absent Contracts or supported omission: {cut}")
    old = witnesses["published-relations"]
    require(old["Contracts"] is None, f"{path.name}: Relations unexpectedly has Contracts")
    row = read_one(c5, path / "k3-publication-read.ndjson")
    for field, expected in (("old_before", old), ("old_after", old), ("current", witnesses["publication"]),
                            ("old_pending", {"requested": "Contracts", "available": "Relations",
                                             "kind": "ErrStagePending"})):
        require(field in row and c5["same"](row[field], expected),
                f"{path.name}: wrong or absent pinned publication {field}")
    for field in ("contracts", "search"):
        result = row.get(field)
        state = result.get("state") if isinstance(result, dict) else None
        require(state == "built" and type(result.get("rows")) is list,
                f"{path.name}: current {field} result is not built: {state!r}")
    contracts = [(f, k, v) for (f, k), v in c5["contract_pub"](path).items() if f == "N"]
    require(c5["same"](keyed(c5, row["contracts"]["rows"], "N"), keyed(c5, contracts, "N")),
            f"{path.name}: current Contracts query differs")
    hits, _, _ = c5["rank"](path)
    require(c5["same"](keyed(c5, row["search"]["rows"], "hits"), hits),
            f"{path.name}: current Search query differs")


def typed_coverage(c5, path, *, native=False):
    # C5's value comparison can treat two absent typed rows as equal. Final
    # Contract/owner rows require the typed observations independently per arm.
    contracts = c5["contract_pub"](path)
    for family in ("N", "E"):
        required = {key for f, key in contracts if f == family}
        tag = family if native else f"typed-{family}-meta"
        source = "c5-native-sqlite.ndjson" if native else "publication-families.ndjson.gz"
        actual = c5["tags"](path / source, {tag})[tag]
        require(required <= actual.keys(), f"{path.name}: missing final typed C5 {family} rows")
        for key in required:
            c5["typed_fields"](actual[key])


def native_sqlite(path):
    # Native checkpoints before emitting publication. SQLite immutable must
    # never ignore committed pages in a nonempty WAL, even if its hash matches.
    wal = path.with_name(path.name + "-wal")
    shm = path.with_name(path.name + "-shm")
    require(not (wal.exists() and wal.stat().st_size), "native SQLite has a nonempty WAL after checkpoint")
    require(not shm.exists() or wal.exists(), "native SQLite SHM without sealed WAL")
    return sqlite3.connect(path.as_uri() + "?mode=ro&immutable=1", uri=True)


def run_c5(c5, scope, out):
    db = scope / "ORACLE/native.sqlite"
    with closing(native_sqlite(db)) as connection:
        require(connection.execute("PRAGMA integrity_check").fetchall() == [("ok",)],
                "native scratch SQLite integrity check failed")
    stdout = io.StringIO()
    with redirect_stdout(stdout):
        status = c5["main"]([
            "--corpus", "gortex", "--scope", "supported", "--native", str(db.parent),
            "--product", str(scope / "PRODUCT"), "--product-low-spill", str(scope / "PRODUCT-1"),
            "--receipt-dir", str(out),
        ], open_native=native_sqlite)
    require(status == 0, f"offline C5 STOP: {stdout.getvalue().strip()}")
    summary = read_one(c5, out / "summary.json")
    require(summary["status"] == "exact-or-proven-codec-loss" and not summary["differences"],
            "offline supported C5 did not pass exactly or with keyed codec proof")
    return {"exit": status, "summary_sha256": sha(out / "summary.json"),
            "ledger_sha256": sha(out / "differences.ndjson")}


def ordinary_cut(c5, scope, cut, arm, out):
    native = scope / "ORACLE" / f"{cut}.ndjson"
    product = scope / arm / native.name
    ledger = out / "differences.ndjson"
    result = subprocess.run([
        sys.executable, "-I", str(PACKET / "compare.py"), "supported", "gortex", cut,
        str(native), str(product), str(out / "scratch.sqlite"), str(ledger),
        "--required-family=N", "--required-family=E",
    ], capture_output=True, check=False)
    require(result.returncode == 0, f"{arm}/{cut}: ordinary FR-77 STOP: "
            + (result.stderr or result.stdout).decode("utf-8", errors="replace").strip())
    (out / "comparator-summary.json").write_bytes(result.stdout)
    summary = c5["read_json"](result.stdout)
    require(summary["status"] == "cut-compared" and summary["cut"] == cut
            and summary["input_sha256"] == {"native": sha(native), "rebuild": sha(product)}
            and not summary["classes"], f"{arm}/{cut}: wrong ordinary FR-77 summary")
    return {"exit": result.returncode, "summary_sha256": hashlib.sha256(result.stdout).hexdigest(),
            "ledger_sha256": sha(ledger)}


def check_publication(run, *, guest, expected_sha, native_revision, product_revision,
                      verify_serving=None):
    """Join independently verified terminal evidence on the same accepted run.

    verify_serving(arm, path) must execute the owner's full physical index and
    counter recomputation on the staged arm and return its JSON proof, or raise.
    There is no fallback to an ingested report or arm-to-arm equality.
    """
    require((native_revision, product_revision) == (PINS["SEED"][0], PINS["HEAD"][0]),
            "wrong approved native or Product pin")
    root, hashes = seal(guest, expected_sha, run)
    c5 = runpy.run_path(str(PACKET / "c5/compare.py"))
    physical = runpy.run_path(str(PACKET / "compare-publication.py"))
    require(tuple(STAGES) == physical["CUTS"], "unexpected strict publication cut inventory")
    with TemporaryDirectory(prefix="k3-publication-") as tmp:
        scratch = Path(tmp).resolve(strict=True)
        scope = scratch / SCOPE
        inputs = {}

        def stage(name, *, optional=False):
            p = stage_file(root, scratch, hashes, name, optional=optional)
            if p is not None:
                inputs[name] = hashes[name]
            return p

        def local(name, *, optional=False):
            return stage((SCOPE / name).as_posix(), optional=optional)

        pinfile = stage("receipts/git-pins.tsv")
        pins = {}
        for line in pinfile.read_text(encoding="utf-8").splitlines():
            label, commit, tree = line.split("\t")
            c5["put"](pins, label, (commit, tree))
        require({name: pins.get(name) for name in PINS} == PINS, "wrong sealed commit or tree pins")
        for log, case in CONTROLS.items():
            passed(stage(f"receipts/U5/{log}"), case)
        for name in CONTROL_STREAMS:
            stage(f"receipts/U5/{name}")
        manifest_path = local("manifest.json")
        manifest = c5["read_json"](manifest_path.read_bytes())
        identity = {"corpus": "gortex", "scope": "supported", "commit": PINS["CORPUS"][0],
                    "manifest_sha256": sha(manifest_path)}
        require(all(manifest[k] == identity[k] for k in ("corpus", "scope", "commit")),
                "wrong supported corpus manifest")
        receipt = c5["read_json"](local("ORACLE/native-receipt.json").read_bytes())
        require(all(receipt[k] == v for k, v in identity.items()) and receipt["revision"] == native_revision
                and receipt["requested_path"] == "auto" and type(receipt["shadow"]) is bool
                and type(receipt["drained_edges"]) is int
                and (receipt["drained_edges"] > 0 if receipt["shadow"] else receipt["drained_edges"] == 0)
                and "stop" not in receipt and "k3_selected" not in receipt,
                "wrong ordinary native receipt")
        passed(local("ORACLE.test.log"), "TestRebuildNativeLanguageProjection")
        for stream in NATIVE_ROWS:
            path = local(f"ORACLE/{stream}.ndjson")
            spec = receipt["streams"][stream]
            with path.open("rb") as rows:
                count = sum(1 for _ in rows)
            require(spec["sha256"] == inputs[path.relative_to(scratch).as_posix()]
                    and type(spec["rows"]) is int and spec["rows"] == count,
                    f"native receipt does not bind {stream}")
        typed_coverage(c5, scope / "ORACLE", native=True)
        for name in ("native.sqlite", "native.sqlite-wal", "native.sqlite-shm"):
            local(f"ORACLE/{name}", optional=name != "native.sqlite")
        for arm, spill in ARMS.items():
            path = scope / arm
            passed(local(f"{arm}.test.log"), "TestW3ProductProjection")
            for file in PRODUCT_STREAMS:
                local(f"{arm}/{file}")
            local(f"{arm}/c5-late-read.ndjson", optional=True)
            for cut in STAGES:
                local(f"{arm}/{cut}-physical.ndjson.gz")
                local(f"{arm}/{cut}-witness.ndjson")
            product = read_one(c5, path / "product-input.ndjson")
            complete = read_one(c5, path / "product-complete.ndjson")
            results = [r["spill_threshold"] for r in c5["rows"](path / "stage-results.ndjson")]
            require(all(product[k] == v for k, v in identity.items())
                    and product["request"]["Witness"]["Profile"] == "full"
                    and results and all(type(r) is int and r == spill for r in results)
                    and complete["complete"] is True
                    and complete["stages"] == "AQIDBgQF", f"wrong spill or incomplete Product {arm}")
            for tag, _, _ in c5["triple"](path / "publication-families.ndjson.gz"):
                require(tag != "omission", f"supported D83 omission claimed by {arm}")
            reads(c5, path)
            typed_coverage(c5, path)

        outputs = scratch / "checks"
        outputs.mkdir()
        c5_proof = run_c5(c5, scope, outputs / "c5")
        phys = outputs / "physical"
        phys.mkdir()
        status = physical["compare"](scope / "PRODUCT", scope / "PRODUCT-1", phys)
        require(status == 0, "strict physical publication STOP")
        physical_summary = c5["read_json"]((phys / "summary.json").read_bytes())
        require(physical_summary["status"] == "strict-byte-equal"
                and all(not any(key.endswith(":O") for key in item["counts"])
                        for item in physical_summary["cuts"].values()),
                "supported physical publication has an omission")
        physical_proof = {"exit": status, "summary_sha256": sha(phys / "summary.json"),
                          "ledgers_sha256": {cut: sha(phys / f"{cut}-diff.ndjson") for cut in STAGES}}
        ordinary = {}
        for cut in ("after-main", "publication"):
            for arm in ARMS:
                name = f"{arm}-{cut}"
                proof_dir = outputs / name
                proof_dir.mkdir()
                ordinary[name] = ordinary_cut(c5, scope, cut, arm, proof_dir)
        require(verify_serving is not None, "missing independent serving index and count verifier")
        serving = {}
        for arm in ARMS:
            proof = verify_serving(arm, scope / arm)
            require(isinstance(proof, dict) and proof, f"{arm}: missing checked serving proof")
            serving[arm] = proof
        for name, digest in inputs.items():
            require(sha(scratch / name) == digest, f"verified scratch input changed: {name}")
        return {"guest_sha256": expected_sha, "manifest_sha256": identity["manifest_sha256"],
                "native_route": "shadow" if receipt["shadow"] else "direct", "native_revision": native_revision,
                "product_revision": product_revision, "spill_thresholds": dict(ARMS), "inputs_sha256": inputs,
                "c5": c5_proof, "physical": physical_proof, "ordinary": ordinary, "serving": serving}
