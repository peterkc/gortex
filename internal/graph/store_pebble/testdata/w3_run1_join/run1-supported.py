#!/usr/bin/env python3
"""Run1 offline proof. Trusted seal and codec digest come from the caller.

The only receipt copies are the sealed native SQLite bundle. All other inputs
remain at their authenticated, read-only paths. Generated evidence is separate.
"""

import argparse
from contextlib import closing, redirect_stdout
from tempfile import TemporaryDirectory
import hashlib
import io
import json
import os
from pathlib import Path
import re
import runpy
import shutil
import subprocess
import sys

HERE = Path(__file__).resolve().parent
JOIN = HERE / "components/integration/held/serving/owner/full/join"
F = runpy.run_path(str(JOIN / "final_join.py"))
P = F["P"]
PUB = F["PUB"]
L = F["L"]
C5 = F["C5"]
ARMS = F["ARMS"]
D = F["D"]
PHYS = F["PHYS"]
COHORT = runpy.run_path(str(JOIN / "cohort/spring_cohort_v6.py"))
require = F["require"]
same = F["same"]
sha = F["sha"]
STAGES = ("published-relations", "published-contracts", "publication")
DEFERRED = ["gitignore", "json", "yaml"]
SUPPORTED = ["go", "javascript", "typescript"]


def save(path, value):
    data = json.dumps(value, indent=2, sort_keys=True, allow_nan=False)
    with path.open("x", encoding="utf-8") as stream:
        stream.write(data + "\n")


def assert_input(root, hashes, name, *, optional=False):
    path = root / name
    if name not in hashes and optional:
        require(not path.exists() and not path.is_symlink(),
                f"unsealed optional input: {name}")
        return None
    require(name in hashes, f"missing sealed input: {name}")
    descriptor = F["input_descriptor"](path)
    require(descriptor["sha256"] == hashes[name],
            f"sealed input changed: {name}")
    return (descriptor["sha256"], descriptor["size"])


def sealed_inputs(root, hashes):
    """Check the complete consumed inventory, including all scope files."""
    prefix = F["SCOPE"].as_posix() + "/"
    names = {k for k in hashes if k.startswith(prefix)}
    controls = {"receipts/git-pins.tsv"}
    controls.update(f"receipts/U5/{n}" for n in P["CONTROLS"])
    controls.update(f"receipts/U5/{n}" for n in P["CONTROL_STREAMS"])
    required = {prefix + n for n in ("manifest.json",
                 "ORACLE/native-receipt.json", "ORACLE.test.log",
                 "ORACLE/native.sqlite")}
    # Producer stream inventory derives from the existing independent checks.
    for n in set(P["NATIVE_ROWS"]) | {"accepted-inputs", "native-raw-live",
                    *D["PRIVATE"], *F["EXTRA_NATIVE"]}:
        required.add(prefix + f"ORACLE/{n}.ndjson")
    for arm in ARMS:
        required.add(prefix + f"{arm}.test.log")
        for n in set(P["PRODUCT_STREAMS"]) | set(PUB["SERVING"]) | set(
                PUB["CUSTODY_FILES"]) | set(F["EXTRA_PRODUCT"]) | {
                f"{cut}{suffix}" for cut in P["STAGES"] for suffix in
                ("-physical.ndjson.gz", "-witness.ndjson")} | {
                    "d72-coverage.ndjson"}:
            required.add(prefix + f"{arm}/{n}")
    require(required <= names, f"missing required files: {sorted(required - names)}")
    for n in ("ORACLE/native.sqlite-wal", "ORACLE/native.sqlite-shm",
              *(f"{a}/{n}" for a in ARMS for n in
                ("holdout-position-1-ids.ndjson", "c5-late-read.ndjson"))):
        assert_input(root, hashes, prefix + n, optional=True)
    records = {n: assert_input(root, hashes, n)
               for n in sorted(names | controls)}
    pins = L["unique"]((a, (b, c)) for a, b, c in (
        line.split("\t") for line in (root / "receipts/git-pins.tsv")
        .read_text().splitlines()))
    require(all(pins.get(k) == v for k, v in F["PINS"].items()),
            "foreign sealed Product/native/corpus pins")
    for filename, case in P["CONTROLS"].items():
        P["passed"](root / "receipts/U5" / filename, case)
    scope = root / F["SCOPE"]
    P["passed"](scope / "ORACLE.test.log", "TestRebuildNativeLanguageProjection")
    for arm in ARMS:
        P["passed"](scope / f"{arm}.test.log", "TestW3ProductProjection")
    return records


def copy_native_sqlite(run, target):
    target.mkdir()
    for suffix in ("", "-wal", "-shm"):
        name = "native.sqlite" + suffix
        source = run.file("ORACLE/" + name, optional=bool(suffix))
        if source is None:
            continue
        path = target / name
        # Targeted copy before opening; never open the original receipt DB.
        with source.open("rb") as read, path.open("xb") as write:
            shutil.copyfileobj(read, write, 1 << 20)
        require(sha(path) == run.hashes["ORACLE/" + name],
                "copied native SQLite digest differs")
        path.chmod(0o400)
    return target / "native.sqlite"


def run_c5(run, output):
    with TemporaryDirectory(prefix="native-db-", dir=output.parent) as tmp:
        copied = copy_native_sqlite(run, Path(tmp) / "bundle")
        return c5_with_copy(run, output, copied)


def c5_with_copy(run, output, copy):
    expected = run.scope / "ORACLE/native.sqlite"

    def open_copy(path):
        require(path == expected, "foreign C5 SQLite request")
        return P["native_sqlite"](copy)

    with closing(open_copy(expected)) as db:
        require(db.execute("PRAGMA integrity_check").fetchall() == [("ok",)],
                "copied native SQLite failed integrity check")
    stdout = io.StringIO()
    with redirect_stdout(stdout):
        exit_code = C5["main"]([
            "--corpus", "gortex", "--scope", "supported",
            "--native", str(expected.parent),
            "--product", str(run.scope / "PRODUCT"),
            "--product-low-spill", str(run.scope / "PRODUCT-1"),
            "--receipt-dir", str(output)], open_native=open_copy)
    (output / "stdout.log").write_text(stdout.getvalue())
    require(exit_code == 0, "offline C5 STOP")
    summary = P["read_one"](C5, output / "summary.json")
    require(summary["status"] == "exact-or-proven-codec-loss"
            and not summary["differences"], "wrong offline C5 receipt")
    return {"exit": exit_code, "summary_sha256": sha(output / "summary.json"),
            "ledger_sha256": sha(output / "differences.ndjson")}


def coverage(run, arm):
    """Check actual scope-specific calls. Not a graph parity credit."""
    rows = list(run.rows(f"{arm}/d72-coverage.ndjson"))
    require(len(rows) == len(STAGES), f"{arm}: coverage call inventory differs")
    for cut, row in zip(STAGES, rows, strict=True):
        witness = run.one(f"{arm}/{cut}-witness.ndjson")
        want = {"witness": witness,
                "all": {"request_languages": [], "complete": False,
                        "error_type": "ErrLinksNotAvailable",
                        "languages": DEFERRED,
                        "message": "links not available for gitignore, json, yaml",
                        "affected": []},
                "selected": {"request_languages": SUPPORTED, "complete": True}}
        require(same(row, want), f"{arm}/{cut}: incorrect coverage result")
    return {"scope_calls": 2 * len(rows), "deferred": DEFERRED,
            "serving_credit": False}


def custody_receipt(proof):
    """Preserve complete held identities and absence values, not just counts."""
    def values(rows):
        return [{"family": f, "key": k, "value": v}
                for (f, k), v in rows.items()]
    return {"raw_p": proof["raw_p"], "receipts": proof["receipts"],
            "winners": list(proof["winners"].values()),
            "private_absence": {cut: values(rows) for cut, rows in
                                proof["private_absence"].items()},
            "holdout": proof["holdout"]}


class Codec:
    """Only the fixed named tests on an independently hash-pinned executable."""

    ALLOWED = {"TestW3K3SpringCodecReceipt": "w3-k3-spring-spec",
               "TestW3K3ServingProjectionReceipt": "w3-k3-serving-spec"}

    def __init__(self, binary, digest, generated, guest_root):
        self.binary = Path(binary)
        self.digest = digest
        self.generated = generated
        require(not self.binary.is_relative_to(guest_root) and
                not self.binary.is_relative_to(generated),
                "codec executable is not a trusted independent input")
        self.check()

    def check(self):
        descriptor = F["input_descriptor"](self.binary)
        require(descriptor["sha256"] == self.digest and
                os.access(self.binary, os.X_OK), "untrusted codec executable")

    def __call__(self, selector, flag, descriptor):
        require(self.ALLOWED.get(selector) == flag, "wrong codec selector")
        path = Path(descriptor["path"])
        require(path.parent.parent == self.generated and path.parent.name in ARMS
                and descriptor == F["input_descriptor"](path),
                "wrong generated codec descriptor")
        self.check()
        proc = subprocess.run([
            str(self.binary), "-test.run=^" + selector + "$", "-test.v",
            "-test.count=1", "-test.timeout=40m", "-" + flag + "=" + str(path),
            "-w3-k3-generated-root=" + str(self.generated)],
            cwd=self.generated, env={"PATH": "/usr/bin:/bin", "LC_ALL": "C",
                                      "HOME": str(self.generated)},
            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=2460)
        self.check()
        require(descriptor == F["input_descriptor"](path),
                "codec descriptor changed")
        if proc.returncode == 0:
            lines = proc.stdout.splitlines()
            require(b"PASS" in lines and b"FAIL" not in lines and any(
                re.fullmatch(rb"--- PASS: " + selector.encode() + rb" \([^)]+\)", x)
                for x in lines), "missing actual named codec PASS")
        return proc.returncode, proc.stdout


def _join(guest, expected_sha, output, binary, binary_sha, *, fixture_only):
    run = L["open_run"](guest, expected_sha)
    root, hashes = P["seal"](guest, expected_sha, run)
    output = Path(output)
    require(output.is_absolute() and output.parent.resolve(strict=True) == output.parent
            and not output.is_relative_to(root) and not root.is_relative_to(output),
            "proof output must be separate from sealed guest")
    output.mkdir(mode=0o700)
    records = sealed_inputs(root, hashes)
    seal = {k.removeprefix(F["SCOPE"].as_posix() + "/"): v for k, v in
            records.items() if k.startswith(F["SCOPE"].as_posix() + "/")}
    save(output / "input-descriptors.json", {k: {"sha256": v[0], "size": v[1]}
                                             for k, v in records.items()})
    generated = output / "generated"
    generated.mkdir(mode=0o700)
    codec = Codec(binary, binary_sha, generated, root)
    manifest = run.one("manifest.json")
    identity, _, held, _ = D["selection"](run, L["SELECTION"])
    receipt = run.one("ORACLE/native-receipt.json")
    native_revision = F["PINS"]["SEED"][0]
    route = PUB["native_route"](run, receipt, identity)
    custody = D["check"](run, L["SELECTION"], native_revision=native_revision,
                         packet=L["PACKET"])
    native, sources = F["private_checks"](run, manifest, identity, custody,
                                          native_revision)
    for arm in ARMS:
        save(output / (arm + "-d72-custody.json"), custody_receipt(custody[arm]))
    save(output / "four-sources.json", sources)
    # Both full Spring writer scans precede any C5/contract batch filter.
    sys.path.insert(0, str(PUB["HELD"] / "serving-verifier"))
    try:
        owners = runpy.run_path(str(PUB["OWNER"] /
            "exceptional-owners/exceptional_owners.py"))
    finally:
        sys.path.pop(0)
    serving, origins, scope_calls = {}, {}, {}
    for arm in ARMS:
        arm_out = generated / arm
        arm_out.mkdir(mode=0o700)
        cohort = COHORT["export_cohort"](run, arm, custody=custody[arm],
            selection=L["SELECTION"], identity=identity, output_arm_dir=arm_out)
        serving[arm] = F["arm_results"](run, run.scope / arm, seal,
            (expected_sha, identity["manifest_sha256"]), cohort, arm_out,
            owners_check=owners["qualify_owner_receipts"],
            carried_check=L["COUNTERS"]["check_carried_counts"], invoke=codec)
        origins[arm] = F["qualified_origins"](arm_out, cohort)
        scope_calls[arm] = coverage(run, arm)
        save(arm_out / "serving-summary.json", serving[arm])
    for arm in ARMS:
        L["check_product"](run, arm, identity, native, L["COMPARE"]["key_strings"],
                           qualified_origins=origins[arm])
    L["check_private_queries"](run, native)
    save(output / "k3-private-checks.json", {
        "native_revision": native_revision, "guest_sha256": expected_sha,
        "native_route": route, "accepted_paths": native[1],
        "parsed_languages": native[2], "elected_ids": native[5],
        "native_cut_census": native[6], "checks": list(ARMS),
        "typed_native_registry_rows": len(native[4]),
        "complete_native_registry_rows": len(native[3])})
    P["typed_coverage"](C5, run.scope / "ORACLE", native=True)
    for arm in ARMS:
        PUB["product_arm"](run, arm, identity)
    checks = output / "checks"
    checks.mkdir()
    c5 = run_c5(run, checks / "c5")
    physical = checks / "physical"
    physical.mkdir()
    require(PHYS["compare"](run.scope / "PRODUCT", run.scope / "PRODUCT-1",
                            physical) == 0, "strict physical STOP")
    summary = C5["read_json"]((physical / "summary.json").read_bytes())
    require(summary["status"] == "strict-byte-equal" and not any(
        family.endswith(":O") for cut in summary["cuts"].values()
        for family in cut["counts"]), "physical omission")
    ordinary = {}
    for arm in ARMS:
        for cut in ("after-main", "publication"):
            name = f"{arm}-{cut}"
            path = checks / name
            path.mkdir()
            ordinary[name] = (PUB["strict_after_main"](run, arm, custody[arm], path)
                if cut == "after-main" else P["ordinary_cut"](C5, run.scope, cut, arm, path))
            save(path / "checked-summary.json", ordinary[name])
            for suffix in ("", "-wal", "-shm", "-journal"):
                (path / ("scratch.sqlite" + suffix)).unlink(missing_ok=True)
    require(P["seal"](guest, expected_sha, run) == (root, hashes), "seal changed")
    require(all(assert_input(root, hashes, k) == v for k, v in records.items()),
            "sealed input changed during proof")
    codec.check()
    result = {"status": ("synthetic-joined-control" if fixture_only else
                         "joined-proof-checked"),
              "fixture_only": fixture_only, "guest_sha256": expected_sha,
              "product_revision": F["PINS"]["HEAD"][0],
              "native_revision": native_revision, "native_route": route,
              "manifest_sha256": identity["manifest_sha256"],
              "codec_sha256": binary_sha, "four_sources": sources,
              "d72_coverage": scope_calls, "c5": c5,
              "physical_sha256": sha(physical / "summary.json"),
              "ordinary": ordinary, "serving": serving,
              "strict_after_main_stop": any(v["exit"] for name, v in
                    ordinary.items() if name.endswith("after-main")),
              "d72_receipts": {arm: sha(output / (arm + "-d72-custody.json"))
                               for arm in ARMS},
              "k3_private_sha256": sha(output / "k3-private-checks.json"),
              "serving_credit": False, "readiness_credit": False}
    save(output / "summary.json", result)
    return result


def run_join(guest, expected_sha, output, binary, binary_sha):
    return _join(guest, expected_sha, output, binary, binary_sha,
                 fixture_only=False)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("guest", type=Path)
    parser.add_argument("guest_sha256")
    parser.add_argument("output", type=Path)
    parser.add_argument("codec_binary", type=Path)
    parser.add_argument("codec_sha256")
    args = parser.parse_args()
    try:
        result = run_join(args.guest, args.guest_sha256, args.output,
                          args.codec_binary, args.codec_sha256)
        print(json.dumps(result, sort_keys=True))
    except (ValueError, OSError, KeyError, TypeError, subprocess.SubprocessError) as exc:
        print(f"Run1 supported proof STOP: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
