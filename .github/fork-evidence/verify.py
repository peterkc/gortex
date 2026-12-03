#!/usr/bin/env python3
"""Verify fork-test evidence artifacts on the Mac (fork-only, peterkc/gortex).

fork-test.yml uploads one artifact per test job when the package list has
an evidence line. This script downloads each one and accepts it only when
all of these hold:

- the zip's sha256 equals the API digest and the digest in the job log;
- the artifact ID equals the one in the job log;
- MANIFEST.json's sha256 equals the one in the job log;
- the manifest names this repository, run, attempt, job, runner and group,
  and the expected head under test, which the job log also names;
- the manifest's inventory sha256 equals the local reviewed inventory's;
- the zip holds exactly MANIFEST.json and files/<path> for each inventory
  path, with the manifest's size and sha256.

Anything else refuses that artifact. The script keeps the zip, the
unmodified job log and a verify record per job, and exits 1 unless every
test job of the attempt verified.

Usage: verify.py --run RUN_ID --head SHA --inventory FILE --out DIR
"""

import argparse
import dataclasses
import hashlib
import io
import json
import pathlib
import re
import subprocess
import sys
import zipfile
from collections.abc import Mapping, Sequence

REPO = "peterkc/gortex"
SCHEMA = "fork-test-evidence/v1"
JOB_RE = re.compile(
    r"^test \((?P<runner>[a-z0-9.-]+), group (?P<group>\d+)\)$")
MARKER_RE = re.compile(
    r"^\ufeff?\d{4}-\d\d-\d\dT[0-9:.]+Z (EVIDENCE_[A-Z_0-9]+): (\S+)\s*$")
MARKER_VALUE = {
    "EVIDENCE_ARTIFACT_ID": re.compile(r"^[1-9][0-9]*$"),
    "EVIDENCE_ARTIFACT_DIGEST": re.compile(r"^(sha256:)?[0-9a-f]{64}$"),
    "EVIDENCE_MANIFEST_SHA256": re.compile(r"^[0-9a-f]{64}$"),
    "EVIDENCE_HEAD_UNDER_TEST": re.compile(r"^[0-9a-f]{40}$"),
}
PATH_COMPONENT = re.compile(r"^[A-Za-z0-9_][A-Za-z0-9_.-]*$")


class VerifyError(Exception):
    """An I/O step failed, so nothing can be verified."""


@dataclasses.dataclass(frozen=True, slots=True)
class Expected:
    """What one job's artifact must match."""

    repository: str
    run_id: int
    run_attempt: int
    job_name: str
    runner: str
    group: int
    head: str
    inventory: tuple[str, ...]
    inventory_sha256: str


@dataclasses.dataclass(frozen=True, slots=True)
class Markers:
    """Values the job log printed, each exactly once."""

    artifact_id: int
    artifact_digest: str
    manifest_sha256: str
    head: str


def sha256(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def strip_digest(value: str) -> str:
    return value.removeprefix("sha256:")


def parse_inventory(text: str) -> tuple[str, ...] | str:
    """Return the sorted inventory paths, or the reason it is invalid.

    Same rules as fork-test.yml's plan job.
    """
    paths = []
    for raw in text.splitlines():
        line = raw.split("#", 1)[0].strip()
        if not line:
            continue
        if not all(PATH_COMPONENT.match(c) for c in line.split("/")):
            return f"bad inventory path: {line!r}"
        paths.append(line)
    if not 1 <= len(paths) <= 1000:
        return "the inventory must list 1 to 1000 paths"
    if len(set(paths)) != len(paths):
        return "an inventory path is listed twice"
    folders = {"/".join(p.split("/")[:i])
               for p in paths for i in range(1, p.count("/") + 1)}
    if folders & set(paths):
        return "an inventory path is both a file and a folder"
    return tuple(sorted(paths))


def parse_markers(log_text: str) -> Markers | str:
    """Read the evidence markers from a raw job log, or say what is wrong."""
    found: dict[str, list[str]] = {name: [] for name in MARKER_VALUE}
    for line in log_text.splitlines():
        match = MARKER_RE.match(line)
        if match and match.group(1) in found:
            found[match.group(1)].append(match.group(2))
    for name, values in found.items():
        if len(values) != 1:
            return f"{name} appears {len(values)} times in the job log"
        if not MARKER_VALUE[name].match(values[0]):
            return f"{name} has a malformed value"
    return Markers(
        artifact_id=int(found["EVIDENCE_ARTIFACT_ID"][0]),
        artifact_digest=strip_digest(found["EVIDENCE_ARTIFACT_DIGEST"][0]),
        manifest_sha256=found["EVIDENCE_MANIFEST_SHA256"][0],
        head=found["EVIDENCE_HEAD_UNDER_TEST"][0],
    )


def check_manifest(manifest: Mapping[str, object],
                   expected: Expected) -> list[str]:
    """Compare the manifest's identity fields with the expected ones."""
    want = {
        "schema": SCHEMA,
        "repository": expected.repository,
        "run_id": expected.run_id,
        "run_attempt": expected.run_attempt,
        "job": expected.job_name,
        "runner": expected.runner,
        "group": expected.group,
        "head_under_test": expected.head,
        "inventory_sha256": expected.inventory_sha256,
    }
    reasons = [f"manifest {key} is {manifest.get(key)!r}, expected {value!r}"
               for key, value in want.items() if manifest.get(key) != value]
    files = manifest.get("files")
    if not isinstance(files, list):
        return [*reasons, "manifest files is not a list"]
    paths = [f.get("path") if isinstance(f, dict) else None for f in files]
    if paths != list(expected.inventory):
        reasons.append("manifest file list differs from the inventory")
    return reasons


def check_archive(zip_bytes: bytes, markers: Markers, api_digest: str,
                  expected: Expected) -> list[str]:
    """Return every reason to refuse this artifact; empty means verified."""
    reasons = []
    zip_sha = sha256(zip_bytes)
    if zip_sha != strip_digest(api_digest):
        reasons.append("zip sha256 differs from the API digest")
    if zip_sha != markers.artifact_digest:
        reasons.append("zip sha256 differs from the digest in the job log")
    if markers.head != expected.head:
        reasons.append("job log names a different head under test")
    try:
        archive = zipfile.ZipFile(io.BytesIO(zip_bytes))
        entries = [i for i in archive.infolist() if not i.is_dir()]
        names = [i.filename for i in entries]
        contents = {i.filename: archive.read(i) for i in entries}
    except (zipfile.BadZipFile, OSError, EOFError) as err:
        return [*reasons, f"zip cannot be read: {err}"]
    if len(set(names)) != len(names):
        return [*reasons, "zip holds a name twice"]
    want_names = {"MANIFEST.json"} | {f"files/{p}" for p in expected.inventory}
    if set(names) != want_names:
        return [*reasons, "zip entries differ from MANIFEST.json plus the "
                          "inventory files"]
    manifest_bytes = contents["MANIFEST.json"]
    if sha256(manifest_bytes) != markers.manifest_sha256:
        return [*reasons, "MANIFEST.json sha256 differs from the job log"]
    try:
        manifest = json.loads(manifest_bytes)
    except ValueError as err:
        return [*reasons, f"MANIFEST.json is not JSON: {err}"]
    if not isinstance(manifest, dict):
        return [*reasons, "MANIFEST.json is not an object"]
    reasons += check_manifest(manifest, expected)
    for entry in manifest.get("files", []):
        if not isinstance(entry, dict):
            continue
        data = contents.get(f"files/{entry.get('path')}")
        if data is None:
            continue
        if len(data) != entry.get("size"):
            reasons.append(f"size differs for {entry.get('path')}")
        if sha256(data) != entry.get("sha256"):
            reasons.append(f"sha256 differs for {entry.get('path')}")
    return reasons


def artifact_name(attempt: int, runner: str, group: int) -> str:
    return f"evidence-a{attempt}-{runner}-g{group}"


# Thin outer layer: gh, files and the command line.

def gh_bytes(path: str) -> bytes:
    # Job logs hold terminal escape codes; gh refuses them without this flag.
    result = subprocess.run(
        ["gh", "api", "--allow-escape-sequences", path],
        capture_output=True, check=False)
    if result.returncode != 0:
        raise VerifyError(f"gh api {path} failed: "
                          f"{result.stderr.decode(errors='replace').strip()}")
    return result.stdout


def gh_json(path: str) -> dict:
    return json.loads(gh_bytes(path))


def verify_job(job: Mapping, run: Mapping, artifacts: Sequence[Mapping],
               head: str, inventory: tuple[str, ...], inventory_sha: str,
               out: pathlib.Path) -> dict:
    match = JOB_RE.match(job["name"])
    assert match, job["name"]
    runner, group = match.group("runner"), int(match.group("group"))
    expected = Expected(REPO, run["id"], run["run_attempt"], job["name"],
                        runner, group, head, inventory, inventory_sha)
    name = artifact_name(expected.run_attempt, runner, group)
    record = {"job_id": job["id"], "job": job["name"], "artifact": name}
    log_bytes = gh_bytes(f"repos/{REPO}/actions/jobs/{job['id']}/logs")
    log_path = out / f"job-{job['id']}.raw.log"
    log_path.write_bytes(log_bytes)
    record["raw_log"] = {"path": str(log_path), "size": len(log_bytes),
                         "sha256": sha256(log_bytes)}
    markers = parse_markers(log_bytes.decode("utf-8", errors="replace"))
    found = [a for a in artifacts if a["name"] == name]
    reasons = []
    if isinstance(markers, str):
        reasons.append(markers)
    if len(found) != 1:
        reasons.append(f"{len(found)} artifacts named {name}")
    elif found[0].get("expired"):
        reasons.append("artifact expired")
    if reasons:
        return {**record, "verdict": "refused", "reasons": reasons}
    artifact = found[0]
    assert not isinstance(markers, str)
    if artifact["id"] != markers.artifact_id:
        reasons.append("artifact ID differs from the job log")
    zip_bytes = gh_bytes(f"repos/{REPO}/actions/artifacts/"
                         f"{artifact['id']}/zip")
    zip_path = out / f"{name}.zip"
    zip_path.write_bytes(zip_bytes)
    reasons += check_archive(zip_bytes, markers, artifact.get("digest") or "",
                             expected)
    record.update({
        "artifact_id": artifact["id"],
        "api_digest": artifact.get("digest"),
        "logged_digest": markers.artifact_digest,
        "logged_manifest_sha256": markers.manifest_sha256,
        "logged_head": markers.head,
        "zip": {"path": str(zip_path), "size": len(zip_bytes),
                "sha256": sha256(zip_bytes)},
        "files": len(inventory),
    })
    verdict = "refused" if reasons else "verified"
    return {**record, "verdict": verdict, "reasons": reasons}


def main(argv: Sequence[str]) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--run", type=int, required=True)
    parser.add_argument("--head", required=True)
    parser.add_argument("--inventory", type=pathlib.Path, required=True)
    parser.add_argument("--out", type=pathlib.Path, required=True)
    args = parser.parse_args(argv)
    inventory_bytes = args.inventory.read_bytes()
    inventory = parse_inventory(inventory_bytes.decode("utf-8"))
    if isinstance(inventory, str):
        print(f"refused: {inventory}", file=sys.stderr)
        return 1
    args.out.mkdir(parents=True, exist_ok=True)
    run = gh_json(f"repos/{REPO}/actions/runs/{args.run}")
    attempt = run["run_attempt"]
    jobs = gh_json(f"repos/{REPO}/actions/runs/{args.run}/attempts/"
                   f"{attempt}/jobs?per_page=100")["jobs"]
    artifacts = gh_json(f"repos/{REPO}/actions/runs/{args.run}/"
                        "artifacts?per_page=100")["artifacts"]
    test_jobs = [j for j in jobs if JOB_RE.match(j["name"])]
    records = [verify_job(j, run, artifacts, args.head, inventory,
                          sha256(inventory_bytes), args.out)
               for j in test_jobs]
    ok = bool(records) and all(r["verdict"] == "verified" for r in records)
    summary = {
        "repository": REPO, "run_id": args.run, "run_attempt": attempt,
        "head": args.head, "inventory": str(args.inventory),
        "inventory_sha256": sha256(inventory_bytes),
        "verdict": "verified" if ok else "refused", "jobs": records,
    }
    record_path = args.out / f"verify-{args.run}-a{attempt}.json"
    record_path.write_text(json.dumps(summary, indent=2) + "\n")
    print(json.dumps(summary, indent=2))
    return 0 if ok else 1


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except VerifyError as err:
        print(f"error, nothing verified: {err}", file=sys.stderr)
        sys.exit(2)
