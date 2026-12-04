"""Run the reviewed W3 Product test binary and bind its actual receipts."""

from hashlib import file_digest, sha256
import json
import os
from pathlib import Path, PurePosixPath
import re
import stat
import time

BASE = "a5f7308a65a843af686a4ef10a268e0893110451"
TREE = "09eb45a11747de2e0aed1af55953cea1b72b508c"
THRESHOLDS = {"PRODUCT": 1048576, "PRODUCT-1": 1}
# encoding/json encodes the W3 []Stage (uint8, no marshaler) as base64.
# CoreStages order is Manifest, FileGraph, Relations, Contracts, Derived, Search.
STAGES = "AQIDBgQF"
SAFE_ENV = {"PATH": "/usr/bin:/bin", "LC_ALL": "C", "GOMAXPROCS": "8",
            "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null",
            "GIT_NO_REPLACE_OBJECTS": "1", "GIT_TERMINAL_PROMPT": "0",
            "GORTEX_PARSER_ISOLATION": "0"}


def need(ok, message):
    if not ok:
        raise ValueError(message)


def pairs(fields):
    result = {}
    for key, value in fields:
        need(key not in result, f"duplicate JSON field: {key}")
        result[key] = value
    return result


def decode(raw):
    return json.loads(raw, object_pairs_hook=pairs)


def sha(path, guard=None):
    with path.open("rb") as stream:
        if guard is None:
            return file_digest(stream, "sha256").hexdigest()
        digest = sha256()
        while chunk := stream.read(16 << 20):
            guard()
            digest.update(chunk)
        return digest.hexdigest()


def save(path, data):
    with path.open("x", encoding="utf-8") as stream:
        json.dump(data, stream, sort_keys=True, allow_nan=False)
        stream.write("\n")


def rows(path):
    with path.open("rb") as stream:
        for line in stream:
            need(line.endswith(b"\n"), f"truncated record: {path.name}")
            yield decode(line)


def regular(path):
    info = path.lstat()
    need(path.absolute() == path.resolve(strict=True) and
         stat.S_ISREG(info.st_mode) and info.st_nlink == 1,
         f"not a private regular file: {path}")
    return path


def pin(path, digest):
    need(re.fullmatch(r"[a-f0-9]{64}", digest) is not None and
         sha(regular(path)) == digest, f"SHA mismatch: {path.name}")
    return path


def file_map(data):
    need(isinstance(data, dict) and data, "empty or invalid path map")
    for name, expected in data.items():
        relative = PurePosixPath(name)
        need(relative.parts and not relative.is_absolute() and
             relative.as_posix() == name and
             not {"..", ".git"}.intersection(relative.parts) and
             re.fullmatch(r"[a-f0-9]{64}", expected),
             f"invalid bound path or digest: {name}")
    return data


def no_native(name):
    lower = name.lower()
    return not (lower in {"native", "oracle"} or
                lower.startswith(("native-", "oracle-")) or
                lower.endswith((".sqlite", ".sqlite-wal", ".sqlite-shm")))


def artifact_files(root, guard):
    result = {}
    for top, dirs, names in os.walk(root):
        for name in sorted(dirs + names):
            path = Path(top) / name
            need(not path.is_symlink() and no_native(name),
                 f"unexpected evidence entry: {path.relative_to(root)}")
            if name in names:
                info = regular(path).stat()
                result[path.relative_to(root).as_posix()] = {
                    "size": info.st_size, "sha256": sha(path, guard),
                }
    return result


def admit(run, spec_sha):
    spec = decode(pin(run / "capture-spec.json", spec_sha).read_bytes())
    ctx = spec["identity"]
    need((ctx["head"], ctx["tree"]) == (BASE, TREE), "foreign base or tree")
    for key in ("recipe_sha256", "manifest_sha256", "overlay_sha256"):
        need(re.fullmatch(r"[a-f0-9]{64}", ctx[key]), f"unbound {key}")
    need(re.fullmatch(r"[a-f0-9]{40}", ctx["commit"]) and
         ctx["corpus"] in {"gortex", "prime-agent", "gh-stack"} and
         ctx["scope"] in {"supported", "mixed"} and
         ctx["profile"] in {"full", "default"}, "foreign corpus identity")
    source = pin(run / "manifest.json", ctx["manifest_sha256"])
    manifest = decode(source.read_bytes())
    for key in ("commit", "corpus", "scope"):
        need(manifest[key] == ctx[key], f"manifest {key} mismatch")
    files = file_map(manifest["files"])
    expected_doc = decode(pin(run / "accepted.json", spec["accepted_sha256"]).read_bytes())
    need(expected_doc["identity"] == ctx, "foreign accepted-input authority")
    accepted = file_map(expected_doc["files"])
    need(all(files.get(path) == digest for path, digest in accepted.items()),
         "independent accepted paths do not bind to manifest")
    # The pinned W3 test also walks the full tree before and after rebuilding.
    # Here independently check the accepted paths and all runtime inputs.
    corpus = run / "corpus"
    for name, digest in accepted.items():
        pin(corpus / name, digest)
    tool_dir = run / "tools"
    need({p.name for p in tool_dir.iterdir()} == {"product.test", "queries.json"},
         "wrong runtime tools inventory")
    binary = pin(tool_dir / "product.test", spec["binary_sha256"])
    query = pin(tool_dir / "queries.json", spec["queries_sha256"])
    return spec, accepted, binary, query


def collect(out, ctx, expected, owner_log):
    with owner_log.open("rb") as stream:
        passed = sum(line.startswith(b"--- PASS: TestW3ProductProjection (")
                     for line in stream)
    need(passed == 1, "missing or repeated named Product PASS")
    runtime, = rows(out / "product-input.ndjson")
    for key in ("commit", "corpus", "scope", "manifest_sha256"):
        need(runtime[key] == ctx[key], f"runtime {key} mismatch")
    req = runtime["request"]
    witness = req["Witness"]
    recipe = json.dumps(witness["Recipe"], separators=(",", ":")).encode()
    need(req["ProvidersOff"] is True and req["SkipPlaceholderSources"] is False and
         witness["Profile"] == ctx["profile"] and
         sha256(recipe).hexdigest() == ctx["recipe_sha256"],
         "foreign recipe/profile or provider mode")
    found = {}
    for kind, path, digest in rows(out / "accepted-inputs.ndjson"):
        need(kind == "file" and path not in found, f"invalid/duplicate accepted row: {path}")
        found[path] = digest
    need(found == expected, "actual accepted inputs differ from independent authority")
    complete, = rows(out / "product-complete.ndjson")
    need(complete["complete"] is True and complete["stages"] == STAGES and
         type(complete["owner_elapsed_ns"]) is int and complete["owner_elapsed_ns"] > 0,
         "Product did not publish every core stage and exit")
    return len(found)


def capture(run, arm, spec_sha, monitor):
    monitor.require_room(61)
    threshold = THRESHOLDS[arm]
    spec, accepted, binary, queries = admit(run, spec_sha)
    owner = run / (arm + "-owner")
    owner.mkdir(mode=0o700, exist_ok=False)
    for name in ("home", "config", "data", "state", "cache", "tmp", "streams"):
        (owner / name).mkdir(mode=0o700)
    output = owner / "streams"
    env = dict(SAFE_ENV, W3_ROOT=str(run / "corpus"), W3_MANIFEST=str(run / "manifest.json"),
               W3_OUT=str(output), W3_PROFILE_QUERIES=str(queries),
               HOME=str(owner / "home"), XDG_CONFIG_HOME=str(owner / "config"),
               XDG_DATA_HOME=str(owner / "data"), XDG_STATE_HOME=str(owner / "state"),
               XDG_CACHE_HOME=str(owner / "cache"), TMPDIR=str(owner / "tmp"))
    ctx = spec["identity"]
    env.update(W3_CORPUS=ctx["corpus"], W3_SCOPE=ctx["scope"],
               W3_PROFILE=ctx["profile"], W3_SPILL_BYTES=str(threshold))
    remaining = int(monitor.remaining())
    need(remaining >= 90, "too little time to start Product capture")
    cmd = [str(binary), "-test.v", "-test.count=1", f"-test.timeout={remaining}s",
           "-test.run=^TestW3ProductProjection$"]
    started = time.time_ns()
    log = owner / "owner.log"
    monitor.run(cmd, owner, env, log, peak_gib=46, kept_gib=16)
    count = collect(output, ctx, accepted, log)
    files = artifact_files(output, lambda: monitor.require_room(15))
    monitor.require_room(15)
    save(owner / "producer.json", {
        "schema": "b2-product-producer/2", "status": "CAPTURED", "exit": 0,
        "arm": arm, "threshold": threshold, "identity": ctx, "argv": cmd,
        "spec_sha256": spec_sha, "binary_sha256": sha(binary),
        "accepted_count": count, "started_ns": started, "ended_ns": time.time_ns(),
        "log_sha256": sha(log), "streams": files,
    })
