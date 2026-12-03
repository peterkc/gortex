#!/usr/bin/env python3
"""Verify fork-test evidence artifacts on the Mac (fork-only, peterkc/gortex).

fork-test.yml uploads one artifact per test job when the package list has
an evidence line. This script checks the latest attempt of one run and
accepts an artifact only when all of these hold:

- the run came from .github/workflows/fork-test.yml, that file's blob at
  the run's commit is the reviewed blob given with --workflow-blob, and the
  run's commit has exactly one parent, the head under test given with
  --head;
- the job and its go test step concluded success (or --allow-failed-test
  is given, and the verdict then says so);
- the job log's evidence and record steps print the artifact ID, the zip
  digest, the MANIFEST.json sha256 and the head under test once each;
- the zip's sha256 equals the API digest and the logged digest, and the
  artifact ID equals the logged one;
- MANIFEST.json's sha256 equals the logged one, and it names this
  repository, run, attempt, job, runner, group, run commit and head under
  test, and the local inventory's sha256;
- the zip holds exactly MANIFEST.json and files/<path> for each inventory
  path, with the manifest's size and sha256.

The script keeps the zip, the unmodified job log and a verify record per
run. Exit 0 when every test job verified, 1 when any job was refused, and
2 when a gh call failed so that nothing could be verified.

Usage: verify.py --run RUN_ID --head SHA --workflow-blob SHA
                 --inventory FILE --out DIR [--allow-failed-test]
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
import zlib
from collections.abc import Mapping, Sequence

REPO = "peterkc/gortex"
SCHEMA = "fork-test-evidence/v1"
WORKFLOW = ".github/workflows/fork-test.yml"
CHECK_STEP = "# fork-test evidence: check and stage"
RECORD_STEP = "# fork-test evidence: record the artifact"
MAX_MANIFEST = 16 << 20
JOB_RE = re.compile(
    r"^test \((?P<runner>[a-z0-9.-]+), group (?P<group>\d+)\)$")
TIMESTAMP_RE = re.compile(r"^\ufeff?\d{4}-\d\d-\d\dT[0-9:.]+Z ")
MARKER_RE = re.compile(r"^(EVIDENCE_[A-Z_0-9]+): (.*)$")
CHECK_MARKERS = {
    "EVIDENCE_HEAD_UNDER_TEST": re.compile(r"^[0-9a-f]{40}$"),
    "EVIDENCE_MANIFEST_SHA256": re.compile(r"^[0-9a-f]{64}$"),
}
RECORD_MARKERS = {
    "EVIDENCE_ARTIFACT_ID": re.compile(r"^[1-9][0-9]*$"),
    "EVIDENCE_ARTIFACT_DIGEST": re.compile(r"^(sha256:)?[0-9a-f]{64}$"),
}
PATH_COMPONENT = re.compile(r"^[A-Za-z0-9_][A-Za-z0-9_.-]*$")
SHA1_RE = re.compile(r"^[0-9a-f]{40}$")


class VerifyError(Exception):
    """An I/O step failed, so nothing can be verified."""


@dataclasses.dataclass(frozen=True, slots=True)
class RunFacts:
    """What the API says about the run and its commit."""

    run_id: int
    run_attempt: int
    path: str
    head_sha: str
    parents: tuple[str, ...]
    workflow_blob: str | None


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
    workflow_commit: str
    inventory: tuple[str, ...]
    inventory_sha256: str


@dataclasses.dataclass(frozen=True, slots=True)
class Markers:
    """Values the job's evidence and record steps printed."""

    artifact_id: int
    artifact_digest: str
    manifest_sha256: str
    head: str


def sha256(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def strip_digest(value: str) -> str:
    return value.removeprefix("sha256:")


def parse_inventory(data: bytes) -> tuple[str, ...] | str:
    """Return the sorted inventory paths, or the reason it is invalid.

    Same rules as fork-test.yml's plan job.
    """
    try:
        text = data.decode("utf-8")
    except UnicodeDecodeError:
        return "the inventory is not UTF-8"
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


def check_run(run: RunFacts, head: str, workflow_blob: str) -> list[str]:
    """Return the reasons the run itself cannot carry evidence for head."""
    reasons = []
    if run.path != WORKFLOW:
        reasons.append(f"run came from {run.path!r}, not {WORKFLOW}")
    if run.parents != (head,):
        reasons.append("the run's commit is not a single-parent child of "
                       "the head under test")
    if run.workflow_blob != workflow_blob:
        reasons.append(f"{WORKFLOW} at the run's commit is blob "
                       f"{run.workflow_blob}, not the reviewed "
                       f"{workflow_blob}")
    return reasons


def step_section(lines: Sequence[str], header: str) -> list[str]:
    """Return the lines of the last step whose first script line is header.

    Test output comes before these steps, so a forged header in it is not
    the last one.
    """
    starts = [i for i, line in enumerate(lines)
              if line == f"##[group]Run {header}"]
    if not starts:
        return []
    section = []
    for line in lines[starts[-1] + 1:]:
        if line.startswith("##[group]Run ") or line == "Post job cleanup.":
            break
        section.append(line)
    return section


def read_markers(section: Sequence[str],
                 patterns: Mapping[str, re.Pattern[str]]
                 ) -> dict[str, str] | str:
    found: dict[str, list[str]] = {name: [] for name in patterns}
    for line in section:
        match = MARKER_RE.match(line)
        if match and match.group(1) in found:
            found[match.group(1)].append(match.group(2).strip())
    values = {}
    for name, got in found.items():
        if len(got) != 1:
            return f"{name} appears {len(got)} times in its step"
        if not patterns[name].match(got[0]):
            return f"{name} has a malformed value"
        values[name] = got[0]
    return values


def parse_markers(log_text: str) -> Markers | str:
    """Read the evidence markers from a raw job log, or say what is wrong."""
    lines = [TIMESTAMP_RE.sub("", line, count=1)
             for line in log_text.splitlines()]
    check = read_markers(step_section(lines, CHECK_STEP), CHECK_MARKERS)
    if isinstance(check, str):
        return check
    record = read_markers(step_section(lines, RECORD_STEP), RECORD_MARKERS)
    if isinstance(record, str):
        return record
    return Markers(
        artifact_id=int(record["EVIDENCE_ARTIFACT_ID"]),
        artifact_digest=strip_digest(record["EVIDENCE_ARTIFACT_DIGEST"]),
        manifest_sha256=check["EVIDENCE_MANIFEST_SHA256"],
        head=check["EVIDENCE_HEAD_UNDER_TEST"],
    )


def check_job(job: Mapping, artifacts: Sequence[Mapping], name: str,
              markers: Markers | str, *,
              allow_failed_test: bool) -> tuple[list[str], Mapping | None]:
    """Return the job-level reasons to refuse and the artifact to read."""
    reasons = []
    steps = [s for s in job.get("steps", []) if s.get("name") == "go test"]
    test_ok = len(steps) == 1 and steps[0].get("conclusion") == "success"
    if not allow_failed_test:
        if job.get("conclusion") != "success":
            reasons.append(f"job concluded {job.get('conclusion')!r}")
        if not test_ok:
            reasons.append("the go test step did not succeed")
    if isinstance(markers, str):
        reasons.append(markers)
    found = [a for a in artifacts if a.get("name") == name]
    if len(found) != 1:
        return [*reasons, f"{len(found)} artifacts named {name}"], None
    artifact = found[0]
    if artifact.get("expired"):
        return [*reasons, "artifact expired"], None
    if not isinstance(markers, str) and artifact.get("id") != \
            markers.artifact_id:
        reasons.append("artifact ID differs from the job log")
    return reasons, artifact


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
        "workflow_commit": expected.workflow_commit,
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
        return reasons + read_archive(zip_bytes, markers, expected)
    except (zipfile.BadZipFile, zlib.error, RuntimeError,
            NotImplementedError, EOFError, OSError, ValueError) as err:
        return [*reasons, f"zip cannot be read: {err}"]


def read_archive(zip_bytes: bytes, markers: Markers,
                 expected: Expected) -> list[str]:
    archive = zipfile.ZipFile(io.BytesIO(zip_bytes))
    entries = {}
    for info in archive.infolist():
        if info.is_dir():
            continue
        if info.filename in entries:
            return ["zip holds a name twice"]
        entries[info.filename] = info
    want_names = {"MANIFEST.json"} | {f"files/{p}" for p in expected.inventory}
    if set(entries) != want_names:
        return ["zip entries differ from MANIFEST.json plus the inventory "
                "files"]
    if entries["MANIFEST.json"].file_size > MAX_MANIFEST:
        return ["MANIFEST.json is too large"]
    manifest_bytes = archive.read(entries["MANIFEST.json"])
    if sha256(manifest_bytes) != markers.manifest_sha256:
        return ["MANIFEST.json sha256 differs from the job log"]
    manifest = json.loads(manifest_bytes)
    if not isinstance(manifest, dict):
        return ["MANIFEST.json is not an object"]
    reasons = check_manifest(manifest, expected)
    if reasons:
        return reasons
    for entry in manifest["files"]:
        info = entries[f"files/{entry['path']}"]
        # Compare the declared size before reading the bytes.
        if info.file_size != entry.get("size"):
            reasons.append(f"size differs for {entry['path']}")
            continue
        if sha256(archive.read(info)) != entry.get("sha256"):
            reasons.append(f"sha256 differs for {entry['path']}")
    return reasons


def verdict(records: Sequence[Mapping]) -> str:
    """Name the run's verdict from its job records."""
    if not records or any(r["verdict"] == "refused" for r in records):
        return "refused"
    if any(r["verdict"] != "verified" for r in records):
        return "verified-with-failed-test"
    return "verified"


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


def run_facts(run_id: int) -> RunFacts:
    run = gh_json(f"repos/{REPO}/actions/runs/{run_id}")
    sha = run["head_sha"]
    if not SHA1_RE.match(sha):
        raise VerifyError(f"run head_sha is malformed: {sha!r}")
    commit = gh_json(f"repos/{REPO}/commits/{sha}")
    workflow = gh_json(f"repos/{REPO}/contents/{WORKFLOW}?ref={sha}")
    return RunFacts(
        run_id=run["id"], run_attempt=run["run_attempt"], path=run["path"],
        head_sha=sha,
        parents=tuple(p["sha"] for p in commit["parents"]),
        workflow_blob=workflow.get("sha"))


def verify_job(job: Mapping, run: RunFacts, artifacts: Sequence[Mapping],
               args: argparse.Namespace, inventory: tuple[str, ...],
               inventory_sha: str) -> dict:
    match = JOB_RE.match(job["name"])
    assert match, job["name"]
    runner, group = match.group("runner"), int(match.group("group"))
    expected = Expected(REPO, run.run_id, run.run_attempt, job["name"],
                        runner, group, args.head, run.head_sha, inventory,
                        inventory_sha)
    name = artifact_name(run.run_attempt, runner, group)
    steps = [s for s in job.get("steps", []) if s.get("name") == "go test"]
    record = {
        "job_id": job["id"], "job": job["name"],
        "job_run_attempt": job.get("run_attempt"),
        "job_conclusion": job.get("conclusion"),
        "go_test_conclusion": steps[0].get("conclusion") if steps else None,
        "artifact": name,
    }
    log_bytes = gh_bytes(f"repos/{REPO}/actions/jobs/{job['id']}/logs")
    log_path = args.out / f"job-{job['id']}.raw.log"
    log_path.write_bytes(log_bytes)
    record["raw_log"] = {"path": str(log_path), "size": len(log_bytes),
                         "sha256": sha256(log_bytes)}
    markers = parse_markers(log_bytes.decode("utf-8", errors="replace"))
    reasons, artifact = check_job(job, artifacts, name, markers,
                                  allow_failed_test=args.allow_failed_test)
    if artifact is None or isinstance(markers, str):
        return {**record, "verdict": "refused", "reasons": reasons}
    zip_bytes = gh_bytes(f"repos/{REPO}/actions/artifacts/"
                         f"{artifact['id']}/zip")
    zip_path = args.out / f"{name}.zip"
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
    test_failed = record["job_conclusion"] != "success" or \
        record["go_test_conclusion"] != "success"
    if reasons:
        job_verdict = "refused"
    elif test_failed:
        job_verdict = "verified-with-failed-test"
    else:
        job_verdict = "verified"
    return {**record, "verdict": job_verdict, "reasons": reasons}


def main(argv: Sequence[str]) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--run", type=int, required=True)
    parser.add_argument("--head", required=True)
    parser.add_argument("--workflow-blob", required=True)
    parser.add_argument("--inventory", type=pathlib.Path, required=True)
    parser.add_argument("--out", type=pathlib.Path, required=True)
    parser.add_argument("--allow-failed-test", action="store_true",
                        help="accept evidence from a failed job or go test "
                             "step; the verdict then names it")
    args = parser.parse_args(argv)
    inventory_bytes = args.inventory.read_bytes()
    inventory = parse_inventory(inventory_bytes)
    if isinstance(inventory, str):
        print(f"refused: {inventory}", file=sys.stderr)
        return 1
    args.out.mkdir(parents=True, exist_ok=True)
    run = run_facts(args.run)
    run_reasons = check_run(run, args.head, args.workflow_blob)
    jobs = gh_json(f"repos/{REPO}/actions/runs/{args.run}/attempts/"
                   f"{run.run_attempt}/jobs?per_page=100")["jobs"]
    artifacts = gh_json(f"repos/{REPO}/actions/runs/{args.run}/"
                        "artifacts?per_page=100")["artifacts"]
    records = [] if run_reasons else [
        verify_job(j, run, artifacts, args, inventory,
                   sha256(inventory_bytes))
        for j in jobs if JOB_RE.match(j["name"])]
    summary = {
        "repository": REPO, "run_id": args.run,
        "latest_run_attempt": run.run_attempt, "run_path": run.path,
        "run_commit": run.head_sha, "run_commit_parents": run.parents,
        "workflow_blob": run.workflow_blob,
        "reviewed_workflow_blob": args.workflow_blob,
        "head": args.head, "inventory": str(args.inventory),
        "inventory_sha256": sha256(inventory_bytes),
        "allow_failed_test": args.allow_failed_test,
        "run_reasons": run_reasons,
        "verdict": "refused" if run_reasons else verdict(records),
        "jobs": records,
    }
    record_path = args.out / f"verify-{args.run}-a{run.run_attempt}.json"
    record_path.write_text(json.dumps(summary, indent=2) + "\n")
    print(json.dumps(summary, indent=2))
    return 1 if summary["verdict"] == "refused" else 0


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except VerifyError as err:
        print(f"error, nothing verified: {err}", file=sys.stderr)
        sys.exit(2)
