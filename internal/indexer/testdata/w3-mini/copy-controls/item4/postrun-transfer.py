#!/usr/bin/env python3
"""Stage and verify a bounded evidence subset, not receipt-tree parity.

SPEC is trusted, fixed by the reviewed packet on both hosts. It is JSON:
{"proofs": [{"id": "proof-id", "copy": ["receipts/postrun/.../summary.json"]}],
 "copy": ["operator/...", "receipts/...producer-seal..."]}
Every proof verdict is implicit; other files must be named individually.
The producer has stopped writing before prepare; the copy is complete before
verify. Both commands require exclusive ownership of their private roots.
"""

import argparse
import hashlib
import json
import os
import re
import shutil
import stat
import sys
import tempfile
from pathlib import Path

MAX_BYTES = 128 * 1024 * 1024
FULL = "GUEST-SHA256SUMS"
SUBSET = "COPY-SHA256SUMS"
PRODUCER = "receipts/postrun-input/PRODUCER-SHA256SUMS"
STAGE = "postrun-transfer"
ANCHOR = "W3_RUN1_POSTRUN_TRANSFER"
LINE = re.compile(r"([0-9a-f]{64})  ([A-Za-z0-9._/-]+)")
COMPONENT = re.compile(r"[A-Za-z0-9._-]+")
VERDICT = re.compile(r"receipts/postrun/[^/]+/verdict[.]json")


def sha(payload):
    return hashlib.sha256(payload).hexdigest()


def exact_name(name):
    if not isinstance(name, str) or any(
        not COMPONENT.fullmatch(part) or part in {".", ".."}
        for part in name.split("/")
    ):
        raise ValueError(f"invalid root-relative path: {name!r}")
    if not name.startswith(("receipts/", "operator/")):
        raise ValueError(f"not a receipt path: {name}")
    return name


def check_aliases(names):
    # Check all prefixes, including directory spellings on a casefolding Mac.
    prefixes = {}
    for name in names:
        for path in (Path(name), *Path(name).parents):
            if path == Path("."):
                continue
            key = str(path).lower()
            if prefixes.setdefault(key, str(path)) != str(path):
                raise ValueError(f"case alias: {path}")
            if path != Path(name) and str(path) in names:
                raise ValueError(f"file/directory alias: {path}")


def parse_manifest(payload, *, subset=False):
    entries = {}
    text = payload.decode("ascii")
    if not text or not text.endswith("\n"):
        raise ValueError("empty or unterminated manifest")
    for line in text[:-1].split("\n"):
        match = LINE.fullmatch(line)
        if not match:
            raise ValueError("malformed manifest line")
        digest, name = match.groups()
        if not (subset and name == FULL):
            exact_name(name)
        if name in entries:
            raise ValueError(f"duplicate manifest path: {name}")
        entries[name] = digest
    # The full Linux manifest need not be portable in its omitted raw paths.
    if subset:
        check_aliases(entries)
    else:
        for name in entries:
            if any(str(parent) in entries for parent in Path(name).parents):
                raise ValueError(f"manifest file/directory alias: {name}")
    return entries


def unique_object(pairs):
    obj = {}
    for key, value in pairs:
        if key in obj:
            raise ValueError(f"duplicate JSON key: {key}")
        obj[key] = value
    return obj


def read_spec(path):
    with path.open("rb") as stream:
        payload = stream.read(MAX_BYTES + 1)
    if len(payload) > MAX_BYTES:
        raise ValueError("SPEC exceeds byte limit")
    spec = json.loads(payload, object_pairs_hook=unique_object)
    if not isinstance(spec, dict) or set(spec) != {"proofs", "copy"}:
        raise ValueError("SPEC needs proofs and copy")
    if not isinstance(spec["proofs"], list) or not spec["proofs"]:
        raise ValueError("SPEC needs fixed, nonempty proof IDs")
    ids = set()
    names = set()
    verdicts = set()

    def add_copy(paths):
        if not isinstance(paths, list):
            raise ValueError("SPEC copy must be an exact path list")
        for path in paths:
            path = exact_name(path)
            if path in names or VERDICT.fullmatch(path):
                raise ValueError(f"duplicate or implicit copy path: {path}")
            names.add(path)

    add_copy(spec["copy"])
    if PRODUCER not in names:
        raise ValueError("SPEC must explicitly select the producer seal")
    for proof in spec["proofs"]:
        if (not isinstance(proof, dict) or "id" not in proof
                or set(proof) - {"id", "copy"}):
            raise ValueError("invalid SPEC proof entry")
        proof_id = proof["id"]
        if (not isinstance(proof_id, str)
                or not COMPONENT.fullmatch(proof_id)
                or proof_id in {".", ".."} or proof_id in ids):
            raise ValueError(f"invalid or duplicate proof ID: {proof_id!r}")
        ids.add(proof_id)
        verdicts.add(f"receipts/postrun/{proof_id}/verdict.json")
        add_copy(proof.get("copy", []))
    selected = names | verdicts
    check_aliases(selected)
    return selected, verdicts


def private_root(root):
    if root.resolve(strict=True) != root:
        raise ValueError(f"root must be an absolute, real path: {root}")
    private_directory(root)


def private_directory(path):
    info = path.lstat()
    if (info.st_mode != (stat.S_IFDIR | 0o700)
            or info.st_uid != os.getuid()):
        raise ValueError(f"directory must be owned 0700: {path}")


def standalone(info, path, *, private=False):
    if (not stat.S_ISREG(info.st_mode) or info.st_nlink != 1
            or (private and (info.st_uid != os.getuid()
                            or info.st_mode & 0o077))):
        raise ValueError(f"not a standalone private file: {path}")


def inventory(root, *, guest):
    files = set()
    dirs = set()
    pending = [root / "receipts", root / "operator"] if guest else [root]
    while pending:
        directory = pending.pop()
        info = directory.lstat()
        if not stat.S_ISDIR(info.st_mode):
            raise ValueError(f"not a real directory: {directory}")
        if not guest:
            private_directory(directory)
        if directory != root:
            dirs.add(directory.relative_to(root).as_posix())
        for path in directory.iterdir():
            info = path.lstat()
            if stat.S_ISDIR(info.st_mode):
                pending.append(path)
            else:
                standalone(info, path, private=not guest)
                files.add(path.relative_to(root).as_posix())
    return files, dirs


def expected_dirs(names):
    return {str(parent) for name in names for parent in Path(name).parents
            if parent != Path(".")}


def read_private(root, name, limit):
    path = root / name
    # The stopped producer/complete copy is the exclusive writer boundary.
    for parent in path.parents:
        if parent == root:
            break
        if not stat.S_ISDIR(parent.lstat().st_mode):
            raise ValueError(f"not a real parent: {parent}")
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as stream:
        info = os.fstat(stream.fileno())
        standalone(info, path, private=True)
        if info.st_size > limit:
            raise ValueError(f"logical copy byte limit exceeded: {name}")
        payload = stream.read(info.st_size + 1)
        if len(payload) != info.st_size:
            raise ValueError(f"file size changed while reading: {name}")
        return payload


def check_selection(full, selected, verdicts):
    actual = {name for name in full if VERDICT.fullmatch(name)}
    if actual != verdicts:
        raise ValueError(f"verdict inventory differs: "
                         f"missing={sorted(verdicts - actual)} "
                         f"extra={sorted(actual - verdicts)}")
    if selected - full.keys():
        raise ValueError(f"selected files missing from full manifest: "
                         f"{sorted(selected - full.keys())}")


def render_manifest(entries):
    return "".join(f"{entries[n]}  {n}\n" for n in sorted(entries)).encode(
        "ascii")


def selected_payloads(root, full, selected, verdicts, remaining):
    payloads = {}
    for name in sorted(selected):
        payload = read_private(root, name, remaining)
        if sha(payload) != full[name]:
            raise ValueError(f"full manifest digest mismatch: {name}")
        if name in verdicts:
            verdict = json.loads(payload, object_pairs_hook=unique_object)
            if (not isinstance(verdict, dict)
                    or verdict.get("verdict") not in
                    ("PASS", "FAIL", "ERROR")):
                raise ValueError(f"invalid verdict: {name}")
        payloads[name] = payload
        remaining -= len(payload)
    return payloads


def sync_path(path, *, full=False):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    try:
        os.fsync(fd)
        if full and sys.platform == "darwin":
            import fcntl

            fcntl.fcntl(fd, fcntl.F_FULLFSYNC)
    finally:
        os.close(fd)


def write_private(path, payload):
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "wb") as stream:
        stream.write(payload)
        stream.flush()
        os.fsync(stream.fileno())


def prepare(root, spec):
    private_root(root)
    target = root / STAGE
    if os.path.lexists(target):
        raise ValueError(f"staging copy already exists: {target}")
    selected, verdicts = read_spec(spec)
    original = read_private(root, FULL, MAX_BYTES)
    full = parse_manifest(original)
    actual, _ = inventory(root, guest=True)
    if actual != full.keys():
        raise ValueError("full manifest differs from guest receipt inventory")
    check_selection(full, selected, verdicts)
    subset = {name: full[name] for name in selected}
    subset[FULL] = sha(original)
    subset_bytes = render_manifest(subset)
    remaining = MAX_BYTES - len(original) - len(subset_bytes)
    if remaining < 0:
        raise ValueError("logical copy byte limit exceeded by manifests")
    payloads = selected_payloads(root, full, selected, verdicts, remaining)
    payloads.update({FULL: original, SUBSET: subset_bytes})
    size = sum(map(len, payloads.values()))
    staged = Path(tempfile.mkdtemp(prefix=f".{STAGE}-", dir=root))
    try:
        dirs = sorted(expected_dirs(payloads), key=lambda p: p.count("/"))
        for name in dirs:
            (staged / name).mkdir(mode=0o700)
        for name, payload in payloads.items():
            write_private(staged / name, payload)
        for name in reversed(dirs):
            sync_path(staged / name)
        sync_path(staged)
        staged.rename(target)
        sync_path(root)
    finally:
        if staged.exists():
            shutil.rmtree(staged)
    print(f"{ANCHOR} {subset[FULL]} {sha(subset_bytes)} {size}")


def verify(dest, full_sha, subset_sha, spec, expected_size=None):
    private_root(dest)
    private_root(dest.parent)
    receipt = dest.with_name(dest.name + ".postrun-verification.json")
    if os.path.lexists(receipt):
        raise ValueError(f"verification receipt already exists: {receipt}")
    selected, verdicts = read_spec(spec)
    original = read_private(dest, FULL, MAX_BYTES)
    if sha(original) != full_sha:
        raise ValueError("guest full manifest anchor mismatch")
    subset_bytes = read_private(dest, SUBSET, MAX_BYTES - len(original))
    if sha(subset_bytes) != subset_sha:
        raise ValueError("copy subset manifest anchor mismatch")
    full = parse_manifest(original)
    subset = parse_manifest(subset_bytes, subset=True)
    check_selection(full, selected, verdicts)
    expected = {name: full[name] for name in selected}
    expected[FULL] = full_sha
    if subset != expected:
        raise ValueError("subset differs from selection and full manifest")
    files, dirs = inventory(dest, guest=False)
    required = selected | {FULL, SUBSET}
    if files != required or dirs != expected_dirs(required):
        raise ValueError("destination inventory differs from exact selection")
    remaining = MAX_BYTES - len(original) - len(subset_bytes)
    payloads = selected_payloads(dest, full, selected, verdicts, remaining)
    size = sum(map(len, payloads.values())) + len(original) + len(subset_bytes)
    if expected_size is not None and size != expected_size:
        raise ValueError("copied bytes differ from guest transfer anchor")
    for name in sorted(files):
        sync_path(dest / name)
    for name in sorted(dirs, key=lambda p: -p.count("/")):
        sync_path(dest / name)
    sync_path(dest)
    sync_path(dest.parent, full=True)
    record = {"schema": "w3-postrun-transfer/1", "destination": str(dest),
              "full_manifest_sha256": full_sha,
              "subset_manifest_sha256": subset_sha,
              "copied_logical_bytes": size, "copied_files": len(files),
              "full_manifest_files": len(full), "scope": "subset-only",
              "full_receipt_parity": False,
              "verdicts": {name: json.loads(payloads[name])["verdict"]
                           for name in sorted(verdicts)}}
    # Publish a separate complete receipt after all copied bytes are synced.
    fd, name = tempfile.mkstemp(prefix=".postrun-verification-",
                                dir=dest.parent)
    temp = Path(name)
    try:
        with os.fdopen(fd, "wb") as stream:
            stream.write((json.dumps(record, sort_keys=True) + "\n").encode())
        sync_path(temp, full=True)
        temp.rename(receipt)
        sync_path(dest.parent, full=True)
    finally:
        if temp.exists():
            temp.unlink()
    print(f"verified and synced subset only: {len(files)} files, {size} bytes")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    prep = sub.add_parser("prepare")
    prep.add_argument("root", type=Path)
    prep.add_argument("spec", type=Path)
    check = sub.add_parser("verify")
    check.add_argument("dest", type=Path)
    check.add_argument("full_sha")
    check.add_argument("subset_sha")
    check.add_argument("spec", type=Path)
    check.add_argument("expected_size", type=int, nargs="?")
    args = parser.parse_args()
    try:
        if args.command == "prepare":
            prepare(args.root, args.spec)
        else:
            verify(args.dest, args.full_sha, args.subset_sha, args.spec, args.expected_size)
    except (OSError, ValueError, RecursionError) as error:
        parser.exit(2, f"postrun transfer refused: {error}\n")


if __name__ == "__main__":
    main()
