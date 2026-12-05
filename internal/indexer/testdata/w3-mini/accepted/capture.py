"""Run the reviewed W3 Product test binary and bind its actual receipts."""

from base64 import b64decode
import gzip
from hashlib import file_digest, sha256
from io import BytesIO
import json
import os
import platform
from pathlib import Path, PurePosixPath
import re
import stat
import sys
import time
import zlib

BASE = "314aedde762171e97ad3344e632d524d939c8008"
TREE = "97347ea601aca6965cb9dbb61ef18ef25b28ae3d"
THRESHOLDS = {"PRODUCT": 1048576, "PRODUCT-1": 1}
# encoding/json encodes the W3 []Stage (uint8, no marshaler) as base64.
# CoreStages order is Manifest, FileGraph, Relations, Contracts, Derived, Search.
STAGES = "AQIDBgQF"
# rebuild_input_sidecar.go:23-36 + rebuild_cpp_capture.go:36-38.
CLASSIFICATION = 14
DIGEST_STREAMS = {"accepted-inputs.ndjson", "parse-receipts.ndjson",
                  "source-extraction-events.ndjson"}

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
    opener = gzip.open if path.suffix == ".gz" else open
    with opener(regular(path), "rb") as stream:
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


def artifact_files(root, guard, physical=None):
    result = {}
    for top, dirs, names in os.walk(root):
        for name in sorted(dirs + names):
            path = Path(top) / name
            need(not path.is_symlink() and no_native(name),
                 f"unexpected evidence entry: {path.relative_to(root)}")
            if name in names:
                relative = path.relative_to(root).as_posix()
                if physical is not None and relative in FALLBACK_PHYSICAL:
                    result[relative] = physical(path, guard)
                else:
                    result[relative] = descriptor(path, guard)
    return result


def descriptor(path, guard=None):
    return {"size": regular(path).stat().st_size, "sha256": sha(path, guard)}


def admit(run, spec):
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
    skipped = expected_doc["skips"]
    need(isinstance(skipped, dict) and not (accepted.keys() & skipped.keys()),
         "invalid or overlapping independent skip authority")
    need(all(path in files and type(entry["size"]) is int and entry["size"] >= 0
             and isinstance(entry["reason"], str) and entry["reason"]
             for path, entry in skipped.items()), "invalid independent skip row")
    # The pinned W3 test also walks the full tree before and after rebuilding.
    # Here independently check the accepted paths and all runtime inputs.
    corpus = run / "corpus"
    sizes = {name: pin(corpus / name, digest).stat().st_size
             for name, digest in accepted.items()}
    for name, entry in skipped.items():
        need(pin(corpus / name, files[name]).stat().st_size == entry["size"],
             f"independent skip size mismatch: {name}")
    tool_dir = run / "tools"
    need({p.name for p in tool_dir.iterdir()} == {"product.test", "queries.json"},
         "wrong runtime tools inventory")
    binary = pin(tool_dir / "product.test", spec["binary_sha256"])
    query = pin(tool_dir / "queries.json", spec["queries_sha256"])
    return accepted, sizes, skipped, binary, query


def check_admission(out, runtime, expected, sizes, skipped):
    count = len(expected)
    need(type(runtime["admitted"]) is int and runtime["admitted"] == count,
         "runtime admitted count differs from independent authority")
    inputs = {}
    for row in rows(out / "owner-inputs.ndjson"):
        item = row["input"]
        path = item["Path"]
        need(path in expected and path not in inputs and
             row["sha256"] == expected[path] and type(item["Size"]) is int and
             item["Size"] == sizes[path], f"invalid elected owner input: {path}")
        inputs[path] = item
    need(inputs.keys() == expected.keys(), "incomplete elected owner inputs")
    census, = rows(out / "census.ndjson")
    need(type(census["admitted"]) is int and census["admitted"] == count and
         census["by_path"].keys() == expected.keys(), "census admission mismatch")
    observed_skips = {}
    classified = set()
    for row in rows(out / "frozen-inputs.ndjson.gz"):
        if row["kind"] != CLASSIFICATION:
            continue
        fact = row["classification"]
        path = b64decode(row["path"], validate=True).decode("utf-8")
        need(path not in classified, f"duplicate classification: {path}")
        classified.add(path)
        size, maximum = fact["size"], fact["max_file_size"]
        language = fact.get("language", "")
        need(type(size) is int and size >= 0 and type(maximum) is int and
             maximum >= 0 and isinstance(language, str), f"bad classification: {path}")
        reason = fact.get("content_skip_reason", "")
        if language and 0 < maximum < size:
            need(reason == "", f"overlapping classification reasons: {path}")
            reason = "size-limit"
        if not reason and not language:
            reason = "no-language"
        if reason:
            need(path not in inputs, f"elected path classified as skip: {path}")
            observed_skips[path] = {"size": size, "reason": reason}
        elif path in inputs:
            need(size == sizes[path] and inputs[path]["Language"] == language,
                 f"elected classification mismatch: {path}")
    need(observed_skips == skipped, "actual classified skip reasons/sizes differ")


def check_stream_digests(out, files):
    seen = set()
    for row in rows(out / "stream-digests.ndjson"):
        name = row["file"]
        need(name in DIGEST_STREAMS and name not in seen,
             f"unexpected or duplicate driver digest row: {name}")
        seen.add(name)
        observed = files.get(name)
        need(type(row["bytes"]) is int and
             ((row["present"] is True and observed is not None and
               row["bytes"] == observed["size"] and
               row["sha256"] == observed["sha256"]) or
              (row["present"] is False and observed is None and row["bytes"] == 0)),
             f"driver stream digest mismatch: {name}")
    need(seen == DIGEST_STREAMS, "incomplete driver stream digest inventory")


def collect(out, ctx, expected, sizes, skipped, owner_log):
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
    check_admission(out, runtime, expected, sizes, skipped)
    complete, = rows(out / "product-complete.ndjson")
    need(complete["complete"] is True and complete["stages"] == STAGES and
         type(complete["owner_elapsed_ns"]) is int and complete["owner_elapsed_ns"] > 0,
         "Product did not publish every core stage and exit")
    return len(found)


FALLBACK_KEYS = {f"V{i}" for i in range(1, 9)} | {"V10"}
FALLBACK_STAGES = tuple(f"{stage}-witness.ndjson" for stage in (
    "published-manifest", "published-file_graph", "published-relations",
    "published-contracts", "published-derived", "publication",
))
FALLBACK_TERMINAL = "product-complete.ndjson"
FALLBACK_LABELS = {
    tier: f"links published by excepted fallback tier {tier}"
    for tier in FALLBACK_KEYS - {"V7"}
}
FALLBACK_LABELS["V7"] = (
    "contract field decisions published by excepted fallback tier V7"
)
FALLBACK_V3_LABEL = "explicit-global PHP: not measured"
FALLBACK_LIMIT = 64 << 10
FALLBACK_BUDGET_BYTES = 128 << 20
FALLBACK_WRITERS = {
    "pending", "relations", "call_moves", "factory_chain", "value_refs",
    "django", "grpc", "external_calls", "fn_value", "restore", "contracts",
    "observer", "lineage_encoder",
}
FALLBACK_WRITE_FIELDS = (
    "checked_writes_by_writer", "evaluated_writes_by_writer",
    "after_latch_writes_by_writer", "v2_reasserted_by_writer",
)
FALLBACK_ACCOUNTING_FIELDS = {
    "budget_bytes", "high_water_bytes", "tier_high_water_bytes",
    "shared_high_water_bytes", "lineage_limit_bytes",
} | set(FALLBACK_WRITE_FIELDS)
FALLBACK_DELETE_ORIGINS = {
    "none", "unknown", "policy_revert", "source_reindex", "reindex",
    "explicit", "node_removal", "call_move", "csharp_partial", "efcore",
    "external_calls", "family_gate", "grpc", "isolation", "temporal",
}
FALLBACK_REFUSAL_SITES = {
    "invalid_tier": {
        "coverage_invalid", "explicit_invalidate", "proposal_without_turn",
        "proposal_bad_tier", "set_after_select", "untagged_overwrite",
        "tombstone_successor", "select_untagged", "empty_field_payload",
    },
    "incomplete_tier": {"coverage_incomplete"},
    "budget": {
        "proposal_budget", "pending_key_budget", "selected_key_budget",
        "field_key_budget", "field_site_budget",
    },
    "open_proposals": {"nested_turn", "open_turn"},
    "unselected_key": {"empty_selected_key", "empty_field_key",
                       "unselected_link"},
    "duplicate_key": {"repeat_proposal", "repeat_selection",
                      "repeat_field_key", "duplicate_selected_key"},
    "digest_conflict": {"selection_digest", "field_link_digest"},
    "not_finished": {"worker_not_finished"},
    "serializer_limit": {"lineage_limit"},
}
LINEAGE_LIMIT = 128 << 20
PHYSICAL_ROW_LIMIT = 64 << 20
FALLBACK_FINAL = "publication-physical.ndjson.gz"
FALLBACK_CONTRACTS = "published-contracts-physical.ndjson.gz"
FALLBACK_PHYSICAL = (FALLBACK_FINAL, FALLBACK_CONTRACTS)
FIELD_ID = ("Repo", "FilePath", "SymbolID", "Name", "ContractID", "Field")


def file_identity(info):
    # Reading may update atime. Compare the identity and content metadata.
    return (info.st_dev, info.st_ino, info.st_mode, info.st_nlink,
            info.st_size, info.st_mtime_ns, info.st_ctime_ns)


def bound_bytes(path, limit):
    """Read a bounded private file once for both its digest and parsing."""
    info = regular(path).stat()
    need(info.st_size <= limit, f"document exceeds budget: {path.name}")
    flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
    with os.fdopen(os.open(path, flags), "rb") as source:
        opened = os.fstat(source.fileno())
        need(stat.S_ISREG(opened.st_mode) and opened.st_nlink == 1 and
             file_identity(opened) == file_identity(info),
             f"document replaced: {path.name}")
        raw = source.read(limit + 1)
        need(len(raw) <= limit and len(raw) == opened.st_size and
             file_identity(os.fstat(source.fileno())) ==
             file_identity(opened) == file_identity(regular(path).stat()),
             f"document changed during read: {path.name}")
    return raw, {"size": len(raw), "sha256": sha256(raw).hexdigest()}


def pinned_doc(path, digest, limit):
    raw, desc = bound_bytes(path, limit)
    need(desc["sha256"] == digest, f"SHA mismatch: {path.name}")
    return decode(raw.decode("utf-8")), desc


def exact_fields(doc, fields, name):
    need(isinstance(doc, dict) and doc.keys() == fields,
         f"wrong fields: {name}")


def check_fallback_accounting(doc, name):
    budget, peak = doc["budget_bytes"], doc["high_water_bytes"]
    need(type(budget) is int and budget == FALLBACK_BUDGET_BYTES and
         type(peak) is int and 0 <= peak <= budget,
         f"invalid {name} byte accounting")
    limit = doc["lineage_limit_bytes"]
    need(type(limit) is int and limit == LINEAGE_LIMIT,
         f"invalid {name} lineage limit")
    for field in FALLBACK_WRITE_FIELDS:
        writes = doc[field]
        exact_fields(writes, FALLBACK_WRITERS, field)
        need(all(type(n) is int and 0 <= n < 1 << 63
                 for n in writes.values()), f"invalid {name} {field} counter")
    checked, evaluated, after_latch, reasserted = (
        doc[field] for field in FALLBACK_WRITE_FIELDS
    )
    need(all(checked[w] == evaluated[w] + after_latch[w] and
             reasserted[w] <= evaluated[w] for w in FALLBACK_WRITERS),
         f"inconsistent {name} write accounting")
    tiers = doc["tier_high_water_bytes"]
    exact_fields(tiers, FALLBACK_KEYS, "tier_high_water_bytes")
    # Peaks from different times need not sum to the overall peak.
    for field, value in (*tiers.items(),
                         ("shared_high_water_bytes",
                          doc["shared_high_water_bytes"])):
        need(type(value) is int and 0 <= value <= peak,
             f"invalid {name} byte accounting: {field}")


def fallback_toggle(run, spec):
    doc, desc = pinned_doc(run / "fallback-toggle.json",
                           spec["fallback_audit_sha256"], FALLBACK_LIMIT)
    ctx = spec["identity"]
    attempt = spec.get("attempt")
    need(type(attempt) is int and attempt > 0,
         "capture spec lacks independent positive attempt")
    need((ctx["head"], ctx["tree"]) == (BASE, TREE) and
         (ctx["corpus"], ctx["scope"], ctx["profile"]) ==
         ("gortex", "mixed", "full"), "wrong fallback capture identity")
    expected = {
        "schema": "b2-fallback-exact-toggle/1", "arm": "PRODUCT",
        "run_id": spec["run_id"], "attempt": attempt,
        "binary_sha256": spec["binary_sha256"],
        **{key: ctx[key] for key in (
            "head", "tree", "overlay_sha256", "commit", "corpus", "scope",
            "profile", "manifest_sha256", "recipe_sha256",
        )},
    }
    # This capture only admits the default budget, with no toggle override.
    need(isinstance(doc, dict) and type(doc.get("attempt")) is int and
         doc == expected, "foreign or malformed fallback toggle")
    return desc


def check_fallback_receipts(owner_doc, worker_doc, worker_desc, lineage_desc,
                            toggle_sha, streams):
    exact_fields(owner_doc, {
        "schema", "toggle_sha256", "pid", "lease", "child_exit",
        "stage_sha256", "terminal_sha256", "worker_sha256",
    }, "fallback owner")
    exact_fields(worker_doc, {
        "schema", "toggle_sha256", "pid", "lease", "report",
        "lineage_sha256", "lineage_encoded_bytes", "chooser_event_diagnostics",
    } | FALLBACK_ACCOUNTING_FIELDS, "fallback worker")
    check_fallback_accounting(worker_doc, "fallback worker")
    encoded = worker_doc["lineage_encoded_bytes"]
    need(type(encoded) is int and 0 <= encoded <= LINEAGE_LIMIT and
         encoded == lineage_desc["size"],
         "lineage size differs from worker receipt or exceeds limit")
    need(owner_doc["schema"] == "b2-fallback-exact-owner/1" and
         worker_doc["schema"] == "b2-fallback-exact-worker/4" and
         owner_doc["toggle_sha256"] == worker_doc["toggle_sha256"] ==
         toggle_sha and owner_doc["worker_sha256"] == worker_desc["sha256"],
         "foreign fallback schema, toggle or worker digest")
    lease = owner_doc["lease"]
    need(type(owner_doc["pid"]) is int and owner_doc["pid"] > 0 and
         type(worker_doc["pid"]) is int and
         owner_doc["pid"] == worker_doc["pid"] and
         isinstance(lease, str) and "\0" not in lease and
         PurePosixPath(lease).is_absolute() and worker_doc["lease"] == lease
         and type(owner_doc["child_exit"]) is int and
         owner_doc["child_exit"] == 0, "foreign or failed worker execution")
    need(all(name in streams for name in
             (*FALLBACK_STAGES, FALLBACK_TERMINAL)),
         "missing fallback witness stream")
    expected_stages = {name: streams[name]["sha256"]
                       for name in FALLBACK_STAGES}
    need(owner_doc["stage_sha256"] == expected_stages and
         owner_doc["terminal_sha256"] ==
         streams[FALLBACK_TERMINAL]["sha256"],
         "fallback witness SHA differs from collected streams")
    report = worker_doc["report"]
    exact_fields(report, {"Counts", "Completed", "Invalid", "Finished"},
                 "fallback report")
    counts, completed = report["Counts"], report["Completed"]
    diagnostics = worker_doc["chooser_event_diagnostics"]
    exact_fields(diagnostics, FALLBACK_KEYS, "chooser event diagnostics")
    need(all(type(n) is int and 0 <= n < 1 << 64 for n in diagnostics.values()),
         "invalid chooser event diagnostics")
    exact_fields(counts, FALLBACK_KEYS, "fallback counts")
    exact_fields(completed, FALLBACK_KEYS, "fallback completed")
    need(all(type(count) is int and 0 <= count < 1 << 64
             for count in counts.values()) and
         all(value is True for value in completed.values()) and
         report["Finished"] is True and report["Invalid"] == {},
         "incomplete or invalid fallback report")
    need(isinstance(worker_doc["lineage_sha256"], str) and
         re.fullmatch(r"[a-f0-9]{64}", worker_doc["lineage_sha256"]),
         "invalid lineage digest")
    return worker_doc["lineage_sha256"]


def hex_key(key):
    return (isinstance(key, str) and len(key) % 2 == 0 and
            re.fullmatch(r"[a-f0-9]+", key))


def parse_lineage(raw):
    """Bounded sidecar row claims; only publish counts after reconciliation."""
    final, contracts, field_types = {}, {}, {}
    counts = dict.fromkeys(FALLBACK_KEYS, 0)
    previous = ""
    need(not raw or raw.endswith(b"\n"), "truncated lineage record")
    for line in BytesIO(raw):
        row = decode(line.decode("utf-8"))
        need(isinstance(row, dict) and {"key", "sha256"} <= row.keys() <=
             {"key", "sha256", "links", "fields"} and
             ("links" in row or "fields" in row), "invalid lineage row")
        key, digest = row["key"], row["sha256"]
        need(hex_key(key) and key > previous and isinstance(digest, str)
             and re.fullmatch(r"[a-f0-9]{64}", digest),
             "invalid, duplicate or unsorted lineage key/digest")
        previous = key
        final[key] = digest
        if "links" in row:
            links = row["links"]
            need(isinstance(links, list) and links and
                 all(isinstance(tier, str) and tier in FALLBACK_LABELS
                     and tier != "V7" for tier in links) and
                 len(links) == len(set(links)), "invalid lineage links")
            for tier in links:
                counts[tier] += 1
        if "fields" in row:
            fields = row["fields"]
            need(isinstance(fields, list) and fields,
                 "invalid lineage fields")
            contracts[key] = digest
            for field in fields:
                exact_fields(field, set(FIELD_ID) | {"TypeID"}, "FieldSite")
                need(all(isinstance(value, str) for value in field.values())
                     and field["TypeID"] and field["Field"],
                     "invalid lineage FieldSite")
                site = tuple(field[name] for name in FIELD_ID)
                prior = field_types.setdefault(site, field["TypeID"])
                need(prior == field["TypeID"],
                     "lineage FieldSite TypeID disagreement")
    counts["V7"] = len(field_types)
    return {FALLBACK_FINAL: final, FALLBACK_CONTRACTS: contracts}, counts


class PhysicalReader:
    """Hash the same compressed bytes supplied to the gzip decoder."""

    def __init__(self, source, guard):
        self.source = source
        self.guard = guard
        self.digest = sha256()
        self.size = 0
        self.next_check = 0

    def read(self, size):
        if self.size >= self.next_check:
            self.guard()
            self.next_check = self.size + (16 << 20)
        chunk = self.source.read(size)
        self.size += len(chunk)
        self.digest.update(chunk)
        return chunk


def match_physical(stream, expected, guard):
    previous, matched, index = "", 0, 0
    while line := stream.readline(PHYSICAL_ROW_LIMIT + 1):
        if index % 1024 == 0:
            guard()
        index += 1
        need(len(line) <= PHYSICAL_ROW_LIMIT and line.endswith(b"\n"),
             "truncated or over-budget physical row")
        row = decode(line.decode("utf-8"))
        need(isinstance(row, list) and len(row) == 2 and hex_key(row[0])
             and row[0] > previous and
             (row[1] is None or isinstance(row[1], str)),
             "invalid, duplicate or unsorted physical row")
        key, payload = row
        previous = key
        if key in expected:
            need(isinstance(payload, str) and
                 sha256(b64decode(payload, validate=True)).hexdigest() ==
                 expected[key], f"physical raw SHA differs for key {key}")
            matched += 1
    need(matched == len(expected), "missing lineage key in physical stream")


def physical_descriptor(path, guard, expected=None):
    """Seal one stable private file, reconciling only when requested."""
    info = regular(path).stat()
    flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
    with os.fdopen(os.open(path, flags), "rb") as source:
        opened = os.fstat(source.fileno())
        need(stat.S_ISREG(opened.st_mode) and opened.st_nlink == 1 and
             file_identity(opened) == file_identity(info),
             f"physical stream replaced: {path.name}")
        raw = PhysicalReader(source, guard)
        if expected is not None:
            with gzip.GzipFile(fileobj=raw, mode="rb") as stream:
                match_physical(stream, expected, guard)
        while raw.read(16 << 20):
            pass
        guard()
        need(raw.size == opened.st_size and
             file_identity(os.fstat(source.fileno())) ==
             file_identity(opened) == file_identity(regular(path).stat()),
             f"physical stream changed: {path.name}")
        need(expected is None or raw.size,
             f"empty compressed physical stream: {path.name}")
        return {"size": raw.size, "sha256": raw.digest.hexdigest()}


def scan_physical(path, expected, guard, failures):
    """Seal bytes even if diagnostic reconciliation cannot qualify them."""
    guard_error = None

    def check_room():
        # Window.require_room can raise the same types as the scanner.
        nonlocal guard_error
        try:
            guard()
        except Exception as err:
            guard_error = err
            raise

    try:
        return physical_descriptor(path, check_room, expected)
    except (ValueError, EOFError, OSError, RecursionError, zlib.error) as err:
        if err is guard_error:
            raise
        failures.append(f"{path.name}: {err}")
    # Discard the failed scan and seal a fresh, checked descriptor as bytes.
    return physical_descriptor(path, guard)


def fallback_inputs(owner):
    sidecars, raw_docs, failures = {}, {}, []
    directory = owner / "fallback"
    lineage, counts = None, None
    limits = {"owner.json": FALLBACK_LIMIT, "worker.json": FALLBACK_LIMIT,
              "lineage.ndjson": LINEAGE_LIMIT}
    if os.path.lexists(directory / "refusal.json"):
        limits = {"refusal.json": FALLBACK_LIMIT}
    for name, limit in limits.items():
        try:
            raw_docs[name], sidecars[f"fallback/{name}"] = bound_bytes(
                directory / name, limit)
        except (OSError, ValueError) as err:
            failures.append(str(err))
    if failures:
        return sidecars, raw_docs, lineage, counts, failures
    try:
        need(stat.S_IMODE(directory.lstat().st_mode) == 0o700,
             "fallback receipt directory is not private")
        need({path.name for path in directory.iterdir()} == limits.keys(),
             "unexpected fallback receipt")
        if "lineage.ndjson" in raw_docs:
            lineage, counts = parse_lineage(raw_docs.pop("lineage.ndjson"))
    except (OSError, ValueError, RecursionError) as err:
        failures.append(str(err))
    return sidecars, raw_docs, lineage, counts, failures


def parse_refusal(raw, toggle_sha):
    doc = decode(raw.decode("utf-8"))
    exact_fields(doc, {
        "schema", "toggle_sha256", "pid", "reason", "site", "writer", "tier",
        "tiers", "elapsed_ns", "lineage_encoded_bytes", "delete_origin",
        "delete_writer",
    } | FALLBACK_ACCOUNTING_FIELDS, "fallback refusal")
    need(doc["schema"] == "b2-fallback-exact-refusal/3" and
         doc["toggle_sha256"] == toggle_sha and type(doc["pid"]) is int and
         0 < doc["pid"] < 1 << 63, "foreign or malformed fallback refusal")
    reason, site, writer = doc["reason"], doc["site"], doc["writer"]
    need(isinstance(reason, str) and isinstance(site, str) and
         site in FALLBACK_REFUSAL_SITES.get(reason, ()),
         "invalid fallback refusal reason or site")
    need(isinstance(writer, str) and writer in FALLBACK_WRITERS,
         "invalid fallback refusal writer")
    origin, delete_writer = doc["delete_origin"], doc["delete_writer"]
    need(isinstance(origin, str) and origin in FALLBACK_DELETE_ORIGINS and
         isinstance(delete_writer, str) and
         (delete_writer == "" if origin == "none" else
          delete_writer in FALLBACK_WRITERS),
         "invalid fallback refusal delete provenance")
    tier, tiers = doc["tier"], doc["tiers"]
    need(isinstance(tier, str) and isinstance(tiers, list) and
         all(isinstance(t, str) and t in FALLBACK_KEYS for t in tiers),
         "invalid fallback refusal tier provenance")
    if tier == "shared":
        valid_tiers = len(tiers) >= 2 and tiers == sorted(set(tiers))
    elif tier in ("unknown", "observer"):
        valid_tiers = not tiers
    else:
        valid_tiers = tiers == [tier]
    need(valid_tiers, "invalid fallback refusal tier provenance")
    if reason == "not_finished":
        need(tier == "observer" and writer == "observer",
             "invalid fallback unfinished worker provenance")
    elapsed = doc["elapsed_ns"]
    need(type(elapsed) is int and 0 <= elapsed <= 28_800_000_000_000,
         "invalid fallback refusal elapsed_ns")
    encoded = doc["lineage_encoded_bytes"]
    if reason == "serializer_limit":
        need(writer == "lineage_encoder" and tier == "observer" and
             type(encoded) is int and LINEAGE_LIMIT < encoded < 1 << 63,
             "invalid fallback serializer limit refusal")
    else:
        need(encoded is None and writer != "lineage_encoder",
             "unexpected lineage size or writer on observer refusal")
    check_fallback_accounting(doc, "fallback refusal")
    return doc


def fallback_measurement(run, spec, toggle_desc, streams, evidence):
    """Only the measurement loses credit after a successful Product capture."""
    sidecars, raw_docs, lineage, counts, failures = evidence
    result = {"status": "UNQUALIFIED", "labels": FALLBACK_LABELS,
              "v3_label": FALLBACK_V3_LABEL, "sidecars": sidecars}
    try:
        need(not failures, "; ".join(failures))
        need(fallback_toggle(run, spec) == toggle_desc,
             "fallback toggle changed after activation")
        if "refusal.json" in raw_docs:
            refusal = parse_refusal(raw_docs["refusal.json"],
                                    toggle_desc["sha256"])
            return {**result, "reason": refusal["reason"], "refusal": refusal}
        need(lineage is not None and all(name in streams for name in
                                         FALLBACK_PHYSICAL),
             "missing fallback physical publication stream")
        lineage_sha = check_fallback_receipts(
            decode(raw_docs["owner.json"].decode("utf-8")),
            decode(raw_docs["worker.json"].decode("utf-8")),
            sidecars["fallback/worker.json"],
            sidecars["fallback/lineage.ndjson"], toggle_desc["sha256"],
            streams)
        need(lineage_sha == sidecars["fallback/lineage.ndjson"]["sha256"],
             "lineage SHA differs from worker receipt")
    except (OSError, ValueError, RecursionError) as err:
        return {**result, "reason": str(err)[:2048]}
    return {**result, "status": "QUALIFIED", "counts": counts}


def revalidate_fallback(run, producer_sha256, spec_sha256, guard=None):
    """Return qualified counts only from independently pinned live evidence."""
    owner = run / "PRODUCT-owner"
    producer, _ = pinned_doc(owner / "producer.json", producer_sha256, 1 << 20)
    spec, _ = pinned_doc(run / "capture-spec.json", spec_sha256, 1 << 20)
    need(producer["schema"] == "b2-product-producer/2" and
         producer["arm"] == "PRODUCT" and producer["threshold"] == 1048576
         and producer["status"] == "CAPTURED" and
         type(producer["exit"]) is int and producer["exit"] == 0 and
         producer["spec_sha256"] == spec_sha256 and
         producer["run_id"] == spec["run_id"] and
         producer["identity"] == spec["identity"] and
         producer["binary_sha256"] == spec["binary_sha256"] and
         producer["packet_sha256"] == spec["packet_sha256"],
         "foreign or incomplete fallback producer")
    sealed = producer.get("fallback_audit")
    need(isinstance(sealed, dict) and sealed.get("status") == "QUALIFIED",
         "fallback measurement is not qualified")
    toggle_desc = fallback_toggle(run, spec)
    need(producer["inputs"]["fallback-toggle.json"] == toggle_desc,
         "fallback toggle descriptor differs from producer")
    evidence = fallback_inputs(owner)
    _, _, lineage, _, failures = evidence
    need(lineage is not None and not failures, "invalid fallback lineage")
    if guard is None:
        def guard():
            pass
    streams = {name: descriptor(owner / "streams" / name, guard)
               for name in (*FALLBACK_STAGES, FALLBACK_TERMINAL)}
    for name in FALLBACK_PHYSICAL:
        streams[name] = scan_physical(owner / "streams" / name,
                                      lineage[name], guard, failures)
    need(all(producer["streams"].get(name) == desc
             for name, desc in streams.items()), "fallback stream changed")
    need(sha(regular(owner / "owner.log"), guard) == producer["log_sha256"],
         "Product log changed")
    actual = fallback_measurement(run, spec, toggle_desc, streams, evidence)
    need(actual["status"] == "QUALIFIED" and
         json.dumps(actual, sort_keys=True) ==
         json.dumps(sealed, sort_keys=True),
         "fallback measurement changed or is not qualified")
    return actual


def capture(run, arm, spec_sha, monitor):
    monitor.require_room(61)
    threshold = THRESHOLDS[arm]
    owner = run / (arm + "-owner")
    owner.mkdir(mode=0o700, exist_ok=False)
    receipt = {
        "schema": "b2-product-producer/2", "arm": arm, "threshold": threshold,
        "spec_sha256": spec_sha, "started_ns": time.time_ns(), "exit": None,
        "python": sys.version, "host": {"node": platform.node(),
                                        "system": platform.system(),
                                        "machine": platform.machine()},
        "scripts": {}, "inputs": {}, "checks": {},
        "failed_count": 0, "first_failures": [],
    }
    step = "spec"
    try:
        source = Path(__file__).resolve().parent
        for name in ("capture.py", "window.py"):
            receipt["scripts"][name] = {"source": str(source / name),
                                       **descriptor(source / name)}
        spec_path = regular(run / "capture-spec.json")
        spec_raw = spec_path.read_bytes()
        need(sha256(spec_raw).hexdigest() == spec_sha,
             "SHA mismatch: capture-spec.json")
        spec = decode(spec_raw)
        receipt["inputs"][spec_path.name] = {
            "size": len(spec_raw), "sha256": spec_sha,
        }
        run_id, seal = spec["run_id"], spec["packet_sha256"]
        need(re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]{0,127}", run_id) and
             re.fullmatch(r"[a-f0-9]{64}", seal), "unbound run or packet identity")
        ctx = spec["identity"]
        receipt.update(identity=ctx, run_id=run_id, packet_sha256=seal,
                       expected_binary_sha256=spec["binary_sha256"])
        receipt["checks"][step] = 1
        toggle_desc = None
        if arm == "PRODUCT" and "fallback_audit_sha256" in spec:
            step = "fallback_toggle"
            toggle_desc = fallback_toggle(run, spec)
            receipt["inputs"]["fallback-toggle.json"] = toggle_desc
        step = "prepared_inputs"
        accepted, sizes, skipped, binary, queries = admit(run, spec)
        for path in (run / "manifest.json", run / "accepted.json", queries):
            receipt["inputs"][path.relative_to(run).as_posix()] = descriptor(path)
        receipt["checks"][step] = len(accepted) + len(skipped)
        for name in ("home", "config", "data", "state", "cache", "tmp", "streams"):
            (owner / name).mkdir(mode=0o700)
        output = owner / "streams"
        env = dict(SAFE_ENV, W3_ROOT=str(run / "corpus"),
                   W3_MANIFEST=str(run / "manifest.json"), W3_OUT=str(output),
                   W3_PROFILE_QUERIES=str(queries), HOME=str(owner / "home"),
                   XDG_CONFIG_HOME=str(owner / "config"), XDG_DATA_HOME=str(owner / "data"),
                   XDG_STATE_HOME=str(owner / "state"), XDG_CACHE_HOME=str(owner / "cache"),
                   TMPDIR=str(owner / "tmp"), W3_CORPUS=ctx["corpus"], W3_SCOPE=ctx["scope"],
                   W3_PROFILE=ctx["profile"], W3_SPILL_BYTES=str(threshold))
        if toggle_desc is not None:
            step = "fallback_toggle"
            need(fallback_toggle(run, spec) == toggle_desc,
                 "fallback toggle changed before activation")
            (owner / "fallback").mkdir(mode=0o700, exist_ok=False)
            env.update(W3_FALLBACK_TOGGLE=str(run / "fallback-toggle.json"),
                       W3_FALLBACK_SHA256=toggle_desc["sha256"],
                       W3_FALLBACK_DIR=str(owner / "fallback"))
        step = "command"
        remaining = int(monitor.remaining())
        need(remaining >= 90, "too little time to start Product capture")
        cmd = [str(binary), "-test.v", "-test.count=1", f"-test.timeout={remaining}s",
               "-test.run=^TestW3ProductProjection$"]
        receipt["argv"] = cmd
        log = owner / "owner.log"
        receipt["exit"] = monitor.run(cmd, owner, env, log, peak_gib=46, kept_gib=16)
        need(type(receipt["exit"]) is int and receipt["exit"] == 0,
             "missing or nonzero monitored Product exit")
        receipt["checks"][step] = 1
        guard = lambda: monitor.require_room(15)
        step = "post_run_binary"
        receipt["binary_sha256"] = sha(regular(binary), guard)
        need(receipt["binary_sha256"] == spec["binary_sha256"],
             "post-run Product binary SHA mismatch")
        receipt["checks"][step] = 1
        step = "observed_admission"
        count = collect(output, ctx, accepted, sizes, skipped, log)
        receipt.update(accepted_count=count, skipped_count=len(skipped))
        receipt["checks"][step] = count + len(skipped)
        step = "sealed_streams"
        physical = None
        if toggle_desc is not None:
            evidence = fallback_inputs(owner)
            _, _, lineage, _, failures = evidence
            if lineage is not None:
                def physical(path, check_room):
                    return scan_physical(path, lineage[path.name], check_room,
                                         failures)
        files = artifact_files(output, guard, physical)
        check_stream_digests(output, files)
        receipt.update(streams=files, log_sha256=sha(regular(log), guard),
                       resources=descriptor(owner / "resources.json", guard))
        receipt["checks"][step] = len(files)
        guard()
        if toggle_desc is not None:
            receipt["fallback_audit"] = fallback_measurement(
                run, spec, toggle_desc, files, evidence)
            guard()
    except Exception as err:
        if getattr(err, "returncode", None) is not None:
            receipt["exit"] = err.returncode
        receipt.update(status="ERROR", failed_count=1, ended_ns=time.time_ns(),
                       checked_count=sum(receipt["checks"].values()),
                       first_failures=[{"check": step, "type": type(err).__name__,
                                        "reason": str(err)[:2048]}])
        # Do not write under a resource stop. The enclosing batch must record
        # failures before owner creation, or when no safe verdict write fits.
        try:
            monitor.require_room(15)
            save(owner / "producer-error.json", receipt)
        except Exception as seal_err:
            err.add_note(f"could not seal producer ERROR: {seal_err}")
        raise
    receipt.update(status="CAPTURED", ended_ns=time.time_ns(),
                   checked_count=sum(receipt["checks"].values()))
    save(owner / "producer.json", receipt)
