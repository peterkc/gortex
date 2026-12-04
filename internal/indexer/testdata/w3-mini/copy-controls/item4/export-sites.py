"""AC-84 bounded read-only slice of W3 formatted logical streams."""

import argparse
from collections import Counter, defaultdict
from collections.abc import Mapping, Sequence
from hashlib import sha256
import json
import os
from pathlib import Path
import platform
import re
import signal
import sys
import time

CAP = 512 * 1024
PREFIX = "receipts/U5/gortex-supported/"
LOGICAL = ("raw-admission", "publication")
INPUTS = ("accepted-inputs", *LOGICAL)
OID = re.compile(r"[0-9a-f]{40}")
SHA = re.compile(r"[0-9a-f]{64}")


def require(condition: bool, reason: str) -> None:
    if not condition:
        raise ValueError(reason)


def record(value: object) -> bytes:
    return (json.dumps(value, ensure_ascii=False, sort_keys=True,
                       allow_nan=False, separators=(",", ":")) + "\n").encode()


def unique_fields(pairs: Sequence) -> dict:
    fields = dict(pairs)
    require(len(fields) == len(pairs), "duplicate JSON fields")
    return fields


def load(raw: bytes) -> object:
    return json.loads(raw, object_pairs_hook=unique_fields)


def pin_bytes(path: Path, expected: str) -> bytes:
    raw = path.read_bytes()
    require(sha256(raw).hexdigest() == expected, f"SHA mismatch: {path}")
    return raw


def source_file(root: Path, rel: str) -> Path:
    path = root / rel
    require(path.resolve(strict=True) == path and path.is_file(),
            f"not a regular non-aliased input: {rel}")
    return path


def w3_path(role: str, kind: str) -> str:
    arm = "PRODUCT" if role == "product" else "ORACLE"
    leaf = ("native-raw-live" if arm == "ORACLE" and kind == "raw-admission"
            else kind)
    return f"{PREFIX}{arm}/{leaf}.ndjson"


def row_selector(key: object) -> tuple:
    require(isinstance(key, list) and len(key) == 5 and
            all(isinstance(part, str) for part in key[:4]) and
            type(key[4]) is int, "malformed E key")
    return tuple(key[:2] + key[3:])


def read_cut(path: Path, pin: Mapping, kind: str, keys: set,
             source_hashes: Mapping) -> tuple:
    digest = sha256()
    count = size = kept_bytes = 0
    rows = defaultdict(list)
    admitted = {}
    with path.open("rb") as stream:
        for raw in stream:
            digest.update(raw)
            count += 1
            size += len(raw)
            family, key, value = load(raw)
            if kind == "accepted-inputs":
                require(family == "file" and isinstance(key, str),
                        "unexpected accepted-input record")
                if key in source_hashes:
                    require(key not in admitted, f"duplicate accepted {key}")
                    require(value == source_hashes[key],
                            f"wrong accepted source hash: {key}")
                    admitted[key] = value
            elif family == "E":
                selector = row_selector(key)
                if selector in keys:
                    require(isinstance(value, dict), "missing E value")
                    fields = ("from", "kind", "to", "file_path", "line")
                    require([value.get(field) for field in fields] == key,
                            "key and payload disagree")
                    row = [family, key, value]
                    kept_bytes += len(record(row))
                    require(kept_bytes <= CAP, "selected rows exceed cap")
                    rows[selector].append(row)
    require(size == pin["size"] and digest.hexdigest() == pin["sha256"],
            f"input size/SHA256 mismatch: {pin['path']}")
    require(count > 0, f"empty input: {pin['path']}")
    return rows, admitted, dict(pin, cut=kind, scanned_rows=count)


def select_cases(selection: Mapping, role: str) -> list:
    cases = selection["cases"]
    bound = 30 if role == "product" else 50
    require(0 < len(cases) <= bound, "invalid candidate count")
    require(len({case["id"] for case in cases}) == len(cases),
            "duplicate site ID")
    seen = set()
    for case in cases:
        key = tuple(case["selector"])
        require(case["family"] == "E" and len(key) == 4 and
                all(isinstance(part, str) for part in key[:3]) and
                type(key[3]) is int and key[3] > 0 and
                case["cut"] in LOGICAL, "invalid selected site")
        require(key not in seen, "duplicate source-side selector")
        seen.add(key)
    return cases


def extract(root: Path, pins: Mapping, selection: Mapping) -> tuple:
    role = pins["role"]
    require(role in ("native", "product", "rehearsal"), "unknown role")
    ident = pins["identity"]
    for field in ("source_oid", "head", "corpus_commit"):
        require(OID.fullmatch(ident[field]) is not None, f"invalid {field}")
    for field in ("corpus", "corpus_commit", "scope", "manifest_sha256"):
        require(ident[field] == selection[field], f"selection {field} drift")
    cases = select_cases(selection, role)
    need = {case["cut"] for case in cases} | {"accepted-inputs"}
    require(set(pins["streams"]) == need, "wrong stream inventory")
    if role == "product":
        require(ident["source_oid"] == ident["head"], "wrong Product head")
        for field in ("tree", "overlay_tree"):
            require(OID.fullmatch(ident[field]) is not None, field)
        for field in ("binary_sha256", "recipe_sha256", "verdict_sha256"):
            require(SHA.fullmatch(ident[field]) is not None, field)
        require(ident["profile"] == "full" and ident["arm"] == "PRODUCT",
                "wrong Product profile or arm")
        require(len(cases) == 30 and selection["control_selected"] ==
                {"unchanged": 5, "missing": 5}, "unqualified roster")
    if role == "native":
        require(selection["run"] == ident["run"], "wrong historical run")
        raw_seal = pin_bytes(source_file(root, "GUEST-SHA256SUMS"),
                             pins["guest_seal_sha256"])
        guest_lines = [line.split(maxsplit=1) for line in
                       raw_seal.decode().splitlines()]
        guest = {path.lstrip(" *"): digest for digest, path in guest_lines}
        require(len(guest) == len(guest_lines), "duplicate guest seal path")
    else:
        guest = {}
    source_hashes = {case["selector"][2]:
                     selection["source_hashes"][case["selector"][2]]
                     for case in cases}
    inputs, selected = [], {}
    for kind in INPUTS:
        if kind not in need:
            continue
        pin = pins["streams"][kind]
        rel = w3_path(role, kind)
        require(pin["path"] == rel, f"unexpected {kind} path")
        require(SHA.fullmatch(pin["sha256"]) is not None and
                type(pin["size"]) is int and pin["size"] > 0,
                f"malformed input pin: {rel}")
        if role == "native":
            require(guest.get(rel) == pin["sha256"], f"foreign seal: {rel}")
        in_cut = [case for case in cases if case["cut"] == kind]
        keys = {tuple(case["selector"]) for case in in_cut}
        rows, admitted, receipt = read_cut(source_file(root, rel), pin, kind,
                                           keys, source_hashes)
        inputs.append(receipt)
        if kind == "accepted-inputs":
            require(admitted == source_hashes, "unadmitted selected source")
        for case in in_cut:
            selected[case["id"]] = rows.get(tuple(case["selector"]), [])
    return cases, inputs, selected


def report_selection(cases: Sequence, selected: Mapping) -> tuple:
    counts = Counter()
    lines = []
    for case in cases:
        id_ = case["id"]
        rows = selected[id_]
        state = "found" if rows else "checked-absence"
        counts[state] += 1
        counts["rows"] += len(rows)
        lines.append(record(dict(id=id_, cut=case["cut"], family="E",
                                 selector=case["selector"], state=state,
                                 row_count=len(rows), rows=rows)))
    return b"".join(lines), dict(selected=len(cases),
                                 found=counts["found"],
                                 absent=counts["checked-absence"],
                                 rows=counts["rows"])


def publish(out: Path, verdict: Mapping,
            selected: bytes | None = None) -> str:
    files = {"verdict.json": record(verdict)}
    if selected is not None:
        files["selected.ndjson"] = selected
    seal = "".join(f"{sha256(raw).hexdigest()}  {name}\n"
                   for name, raw in sorted(files.items())).encode()
    require(sum(map(len, files.values())) + len(seal) <= CAP,
            "inclusive 512 KiB cap exceeded; no output slice")
    for name, raw in [*files.items(), ("SHA256SUMS", seal)]:
        with (out / name).open("xb") as stream:
            stream.write(raw)
    return sha256(seal).hexdigest()


def interrupted(signum: int, _frame: object) -> None:
    raise InterruptedError(f"signal {signum}")


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, required=True)
    parser.add_argument("--pins", type=Path, required=True)
    parser.add_argument("--pins-sha", required=True)
    parser.add_argument("--selection", type=Path, required=True)
    parser.add_argument("--selection-sha", required=True)
    parser.add_argument("--out", type=Path, required=True)
    a = parser.parse_args()
    os.umask(0o077)
    a.out.mkdir(mode=0o700)
    script = Path(__file__)
    verdict = dict(schema="ac84-site-export/1", script=script.name,
                   script_sha256=sha256(script.read_bytes()).hexdigest(),
                   argv=sys.argv, python_version=sys.version,
                   host=platform.node(), start_unix_ns=time.time_ns(),
                   selection_sha256=a.selection_sha, pins_sha256=a.pins_sha)
    signal.signal(signal.SIGTERM, interrupted)
    try:
        pins = load(pin_bytes(a.pins, a.pins_sha))
        verdict.update(role=pins["role"], identity=pins["identity"],
                       expected_inputs=pins["streams"])
        selection = load(pin_bytes(a.selection, a.selection_sha))
        cases, inputs, selected = extract(a.root.resolve(), pins, selection)
        payload, counts = report_selection(cases, selected)
        verdict.update(state="EXPORTED", exit_code=0,
                       end_unix_ns=time.time_ns(), inputs=inputs,
                       counts=counts,
                       selected_ndjson_bytes=len(payload))
        seal = publish(a.out, verdict, payload)
    except (OSError, ValueError, KeyError, TypeError, IndexError,
            KeyboardInterrupt) as error:
        verdict = {key: value for key, value in verdict.items() if key not in
                   {"inputs", "counts", "selected_ndjson_bytes"}}
        verdict.update(state="ERROR", exit_code=1,
                       end_unix_ns=time.time_ns(), error=str(error)[:2000])
        # Failure before publication cannot expose any selected rows.
        if not any(a.out.iterdir()):
            seal = publish(a.out, verdict)
            print(f"{seal}  SHA256SUMS")
        print(f"ERROR: {error}", file=sys.stderr)
        return 1
    print(f"{seal}  SHA256SUMS")
    return 0


if __name__ == "__main__":
    sys.exit(main())
