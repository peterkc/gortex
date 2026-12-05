"""Strict clean-cold Product comparison. No Native paths or modes."""

from base64 import b64decode
from collections import Counter
from contextlib import closing
import gzip
from hashlib import sha256
from itertools import count, zip_longest
import json
from math import isfinite
from pathlib import Path
import re
from runpy import run_path
import sqlite3
import stat
from tempfile import TemporaryDirectory
from time import monotonic
from types import SimpleNamespace

ARMS = {"PRODUCT": 1 << 20, "PRODUCT-1": 1}
PUBLIC = ("published-manifest", "published-file_graph", "published-relations",
          "published-contracts", "published-derived", "publication")
STAGES = (1, 2, 3, 6, 4, 5)
PRIVATE = ("raw-admission", "after-main", "pre-framework-1",
           "post-frameworks", "post-external-calls")
ISOLATED = ("post-isolation", "post-restore")
SPECIAL = ("pre-05", "post-05", "pre-12", "post-12-pre-13", "post-13-pre-14",
           "post-14-pre-15", "post-15")
AC54 = ("published-relations", "published-contracts", "publication")
RANKS = ("Q01", "Q02", "Q03", "common-ctx", "common-path", "bm25-ctx",
         "bm25-path")
STAGE_ENCODING = "AQIDBgQF"
RECEIPTS = {"product-input.ndjson", "product-complete.ndjson"}
SHA = re.compile(r"[0-9a-f]{64}")
OID = re.compile(r"[0-9a-f]{40}")
STREAM = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]*\.ndjson(?:\.gz)?")
PAGE = 4096


class PairError(ValueError):
    """One fail-closed comparison result, with a bounded first failure."""

    def __init__(self, stream, reason, **details):
        super().__init__(f"{stream}: {reason}")
        self.first_failure = {"stream": stream, "reason": reason, **details}


def need(condition, where, reason):
    if not condition:
        raise PairError(where, reason)


def unique_fields(pairs):
    fields = dict(pairs)
    if len(fields) != len(pairs):
        raise ValueError("duplicate JSON field")
    return fields


def invalid_constant(value):
    raise ValueError(f"invalid JSON constant: {value}")


def decode(raw):
    return json.loads(raw.decode("utf-8"), object_pairs_hook=unique_fields,
                      parse_constant=invalid_constant)


def canonical(value):
    return json.dumps(value, sort_keys=True, allow_nan=False,
                      ensure_ascii=False, separators=(",", ":")).encode()


def private_path(path, *, directory=False):
    info = path.lstat()
    valid = (stat.S_ISDIR(info.st_mode) if directory else
             stat.S_ISREG(info.st_mode) and info.st_nlink == 1)
    need(valid and path.resolve(strict=True) == path,
         path.name, "not a distinct canonical private path")
    return info


def forbid_native(entries):
    for entry in entries:
        name = entry.name.lower()
        need(name not in {"native", "oracle"} and
             not name.startswith(("native-", "native.", "oracle-", "oracle."))
             and
             not name.endswith((".sqlite", ".sqlite-wal", ".sqlite-shm")),
             entry.name, "unexpected Native or foreign scratch artifact")


def digest(path, size, check):
    result = sha256()
    seen = 0
    with path.open("rb") as source:
        while block := source.read(1 << 20):
            check()
            seen += len(block)
            need(seen <= size, path.name, "pinned file grew during read")
            result.update(block)
    need(seen == size, path.name, "pinned file size changed during read")
    return result.hexdigest()


def document(path, expected, limit, check):
    info = private_path(path)
    need(info.st_size <= limit, path.name, "document exceeds record budget")
    with path.open("rb") as source:
        raw = source.read(limit + 1)
    check()
    need(len(raw) <= limit and sha256(raw).hexdigest() == expected,
         path.name, "document SHA or size mismatch")
    return decode(raw)


def rows(path, limit, check):
    opener = gzip.open if path.suffix == ".gz" else open
    with opener(path, "rb") as source:
        for index in count(1):
            check()
            raw = source.readline(limit + 1)
            if not raw:
                return
            need(len(raw) <= limit and raw.endswith(b"\n"), path.name,
                 f"record {index} exceeds budget or lacks newline")
            try:
                yield decode(raw)
            except (ValueError, RecursionError) as err:
                reason = f"invalid JSON at row {index}"
                raise PairError(path.name, reason) from err


def one(path, limit, check):
    with closing(rows(path, limit, check)) as source:
        row = next(source, None)
        need(isinstance(row, dict) and next(source, source) is source,
             path.name, "expected exactly one object")
        return row


def required_streams():
    """Baseline for the composed Product overlay; spec pins every family."""
    private = PRIVATE + ISOLATED
    cuts = private + SPECIAL + PUBLIC
    logical = {tag + (".ndjson.gz" if tag in SPECIAL else ".ndjson")
               for tag in cuts}
    logical |= {f"{tag}-edge-custody.ndjson.gz" for tag in private + SPECIAL}
    logical |= {f"{tag}-families.ndjson.gz" for tag in PUBLIC}
    logical |= {"accepted-inputs.ndjson", "profile-families.ndjson.gz",
                "raw-admission-held.ndjson.gz"}
    logical |= {"post-isolation-held.ndjson.gz",
                "before-restore-held.ndjson.gz"}
    physical = {f"{tag}-physical.ndjson.gz" for tag in private + PUBLIC}
    ordered = {f"{tag}-witness.ndjson" for tag in PUBLIC}
    ordered |= {f"{tag}-ac54.ndjson" for tag in AC54}
    ordered.add("profile-ranks.ndjson")
    ordered |= {f"{tag}-holdout-scopes.ndjson" for tag in
                ("raw-admission", "post-isolation", "before-restore")}
    return logical, physical, ordered, cuts


OPTIONAL_STREAM_MODES = {
    "ac54-framework.ndjson": "object",
    "ac54-held-endpoints.ndjson": "object",
    "ac54-held-host.ndjson": "object",
    "ac54-import-sites.ndjson": "object",
    "holdout-position-1-ids.ndjson": "ordered",
}


def verify_optional_streams(spec, compared, observed_only):
    optional = spec.get("optional_streams", {})
    need(isinstance(optional, dict) and all(
        name in OPTIONAL_STREAM_MODES and mode == OPTIONAL_STREAM_MODES[name]
        for name, mode in optional.items()), "pair spec",
        "unknown optional stream or comparison mode")
    need(not optional.keys() & (compared | observed_only), "pair spec",
         "optional stream duplicates a mandatory proof")
    return optional


def w1_pair(identity):
    return (identity.get("corpus"), identity.get("scope"),
            identity.get("profile")) == ("gortex", "mixed", "full")


W1_ADAPTER_SHA = {'w1-policy.json': 'cb0a72e2d6372b85dfc69dd12e4f0962125fe9fa6518f97d529022ce25056dbb', 'object_pair.py': '25548d5652298ae7f39974d0df046c7ff4f0a34ae41a454374ea2d29ba70d88e', 'ordered_witness.py': 'a021af9b8ca2dc23c1e25264e162f6f03730cf52cb1e6ff20ab614cefb63e092'}


def load_w1_adapters():
    """Bind sealed sibling adapters to this comparator's own helpers."""
    root = Path(__file__).resolve().parent
    for name, expected in W1_ADAPTER_SHA.items():
        path = root / name
        private_path(path)
        need(sha256(path.read_bytes()).hexdigest() == expected, name,
             "sealed W1 adapter or policy changed")
    ordered_helpers = SimpleNamespace(
        ARMS=ARMS, RANKS=RANKS, need=need, private_path=private_path,
        one=one, physical_rows=physical_rows, rows=rows, ordered=ordered,
    )
    object_helpers = dict(PairError=PairError, SHA=SHA, canonical=canonical,
                          decode=decode, invalid_constant=invalid_constant,
                          need=need, rows=rows, unique_fields=unique_fields)
    ordered_witness = run_path(str(root / "ordered_witness.py"),
                               init_globals={"pair": ordered_helpers})
    object_pair = run_path(str(root / "object_pair.py"),
                           init_globals=object_helpers)
    return SimpleNamespace(**ordered_witness), SimpleNamespace(**object_pair)


def verify_producer_pins(pins):
    need(set(pins) == ARMS.keys(), "pair spec",
         "missing, extra or repeated producer pin")
    need(all(isinstance(value, str) and SHA.fullmatch(value)
             for value in pins.values()),
         "pair spec", "invalid SHA-256 trust anchor")
    need(len(set(pins.values())) == len(ARMS), "pair spec",
         "missing, extra or repeated producer pin")


def verify_spec(spec, identity, run_id):
    need(type(run_id) is str and re.fullmatch(r"[A-Za-z0-9][\w.-]{0,127}",
                                             run_id, re.ASCII),
         "pair spec", "invalid run ID")
    for value in (spec["packet_sha256"],
                  spec["capture_spec_sha256"], spec["binary_sha256"],
                  *(identity[key] for key in ("manifest_sha256",
                                               "recipe_sha256",
                                               "overlay_sha256"))):
        need(isinstance(value, str) and SHA.fullmatch(value),
             "pair spec", "invalid SHA-256 trust anchor")
    for key in ("head", "tree", "overlay_tree", "commit"):
        need(isinstance(identity[key], str) and OID.fullmatch(identity[key]),
             "pair spec", f"invalid {key} trust anchor")
    need(identity["corpus"] in {"gortex", "prime-agent", "gh-stack"} and
         identity["scope"] in {"mixed", "supported"} and
         identity["profile"] in {"full", "default"},
         "pair spec", "unknown corpus, scope or profile")
    for key in ("max_record_bytes", "max_scratch_bytes"):
        need(type(spec[key]) is int and 0 < spec[key] < 1 << 63,
             "pair spec", f"invalid {key}")
    logical, physical, ordered, cuts = required_streams()
    w1 = w1_pair(identity)
    ordered_witness = object_pair = None
    if w1:
        ordered_witness, object_pair = load_w1_adapters()
        policy = decode(Path(__file__).with_name("w1-policy.json").read_bytes())
        need(all(spec.get(key) == value for key, value in policy.items()),
             "pair spec", "W1 differs from sealed source-derived policy")
        ordered_witness.validate_spec(spec)
    markers = {"positive", "zero", "optional"} if w1 else {"positive", "zero"}
    compared = set()
    for kind, required in (("logical", logical), ("physical", physical),
                           ("ordered", ordered)):
        rules = spec[kind]
        need(required <= rules.keys(), "pair spec",
             f"missing {kind} cuts: {sorted(required - rules.keys())}")
        need(not compared.intersection(rules), "pair spec",
             "stream assigned multiple comparison modes")
        compared.update(rules)
        for name, expected in rules.items():
            if kind == "ordered":
                if w1 and ordered_witness.witness_rule(name, expected):
                    continue
                low, high = expected["min_rows"], expected["max_rows"]
                need(set(expected) == {"min_rows", "max_rows"} and
                     type(low) is type(high) is int and 0 <= low <= high,
                     name, "invalid ordered row bounds")
                continue
            need(expected and all(
                isinstance(family, str) and family and
                (kind == "logical" or re.fullmatch(r"[a-f0-9]{2}", family))
                and marker in markers
                for family, marker in expected.items()),
                name, "invalid explicit family expectations")
    for tag in cuts:
        graph_rows = tag + (".ndjson.gz" if tag in SPECIAL else ".ndjson")
        need(set(spec["logical"][graph_rows]) == {"N", "E"}, graph_rows,
             "need explicit N and E graph family expectations")
        if tag not in PUBLIC:
            custody = f"{tag}-edge-custody.ndjson.gz"
            need(set(spec["logical"][custody]) == {"E"}, custody,
                 "need explicit custody E expectation")
    need(spec["logical"]["published-file_graph.ndjson"]["E"] == "zero" and
         spec["physical"]["published-file_graph-physical.ndjson.gz"].get("45")
         == "zero", "published-file_graph", "FileGraph must prove zero edges")
    for tag in PUBLIC:
        name = f"{tag}-physical.ndjson.gz"
        need(spec["physical"][name].get("57") == "positive", name,
             "publication requires physical witness family 57")
    family_sets = {"profile-families.ndjson.gz": {
        "counter", "doc", "posting", "stats", "prefix-df", "exact", "term",
    }}
    for tag in PUBLIC:
        family_sets[f"{tag}-families.ndjson.gz"] = {
            "typed-N-meta", "typed-E-meta", "shape", "shape-owner-full-N",
            "omission", "search-doc", "search-stats", "counter-physical",
        }
    for name in logical:
        if name.endswith("-held.ndjson.gz"):
            family_sets[name] = {"N", "E", "restore-E"}
    for name, expected in family_sets.items():
        need(set(spec["logical"][name]) == expected, name,
             "need complete positive/zero family inventory")
    observed_only = RECEIPTS | {f"{tag}-local-closure.ndjson" for tag in cuts}
    need(not compared.intersection(observed_only), "pair spec",
         "receipt cannot be an equality stream")
    optional = verify_optional_streams(spec, compared, observed_only)
    need(w1 or not optional, "pair spec", "optional streams require W1")
    need(set(spec["streams"]) == ARMS.keys(), "pair spec", "wrong arm roster")
    for arm, roster in spec["streams"].items():
        need(isinstance(roster, (tuple, list)) and
             all(isinstance(name, str) and STREAM.fullmatch(name)
                 for name in roster), arm, "invalid stream roster")
        names = set(roster)
        need(len(names) == len(roster), arm, "duplicate stream in roster")
        need(not names & optional.keys(), arm,
             "stream both required and optional")
        need(compared | observed_only <= names, arm,
             "required comparison/receipt stream absent from roster")
        if w1:
            observations = set(spec["observed_streams"])
            object_checks = set(spec["object_streams"])
            need(not (compared & (observations | object_checks) or
                      observations & object_checks) and
                 names == compared | observations | object_checks and
                 observed_only <= observations, arm,
                 "unclassified or missing W1 stream")
        forbid_native(Path(name) for name in names)
        need("c5-rank.ndjson" not in names or
             "c5-rank.ndjson" in spec["logical"], arm,
             "C5 rank stream is present but not compared")
    return cuts, ordered_witness, object_pair


def verify_inputs(run, run_id, identity, spec, limit, check):
    capture = document(run / "capture-spec.json", spec["capture_spec_sha256"],
                       limit, check)
    expected = {"identity": identity, "run_id": run_id,
                "packet_sha256": spec["packet_sha256"],
                "binary_sha256": spec["binary_sha256"]}
    need(all(capture.get(key) == value for key, value in expected.items()),
         "capture-spec.json", "wrong run, binary, packet or identity")
    manifest = run / "manifest.json"
    size = private_path(manifest).st_size
    need(digest(manifest, size, check) == identity["manifest_sha256"],
         manifest.name, "manifest SHA differs from independent identity")
    if w1_pair(identity):
        doc = document(run / "accepted.json", capture["accepted_sha256"],
                       limit, check)
        need(doc["identity"] == identity and len(doc["files"]) == 3258 and
             all(sha256(canonical(doc[key])).hexdigest() == value
                 for key, value in spec["accepted_maps_sha256"].items()),
             "accepted.json", "foreign W1 admitted roster")
        return doc["files"]
    return None


def verify_arm(root, arm, run_id, pin, identity, spec, limit, check):
    private_path(root, directory=True)
    forbid_native(root.iterdir())
    need(not (root / "producer-error.json").exists(), arm,
         "conflicting producer error receipt")
    streams = root / "streams"
    private_path(streams, directory=True)
    receipt = document(root / "producer.json", pin, limit, check)
    expected = {"schema": "b2-product-producer/2", "run_id": run_id,
                "status": "CAPTURED", "arm": arm, "threshold": ARMS[arm],
                "identity": identity, "binary_sha256": spec["binary_sha256"],
                "expected_binary_sha256": spec["binary_sha256"],
                "packet_sha256": spec["packet_sha256"],
                "spec_sha256": spec["capture_spec_sha256"]}
    need(all(receipt.get(key) == value for key, value in expected.items()) and
         type(receipt.get("threshold")) is int and
         type(receipt.get("exit")) is int and receipt["exit"] == 0 and
         type(receipt.get("failed_count")) is int and
         receipt["failed_count"] == 0 and receipt.get("first_failures") == [],
         arm, "foreign, swapped or incomplete producer")
    actual = {entry.name for entry in streams.iterdir()}
    names = set(spec["streams"][arm])
    records = receipt["streams"]
    allowed = names | spec.get("optional_streams", {}).keys()
    need(names <= actual <= allowed and actual == records.keys(), arm,
         f"wrong stream inventory: missing={sorted(names - actual)[:8]}, "
         f"extra={sorted(actual - allowed)[:8]}")
    for name in sorted(actual):
        check()
        path = streams / name
        info = private_path(path)
        record = records[name]
        need(set(record) == {"size", "sha256"} and
             type(record["size"]) is int and record["size"] == info.st_size and
             isinstance(record["sha256"], str) and
             SHA.fullmatch(record["sha256"]),
             name, f"{arm} invalid pinned stream descriptor or size")
        need(digest(path, info.st_size, check) == record["sha256"], name,
             f"{arm} stream SHA differs from producer pin")
    runtime = one(streams / "product-input.ndjson", limit, check)
    need(all(runtime.get(key) == identity[key] for key in
             ("commit", "corpus", "scope", "manifest_sha256")),
         arm, "Product runtime input identity differs")
    req = runtime["request"]
    witness = req["Witness"]
    recipe = json.dumps(witness["Recipe"], separators=(",", ":"),
                        allow_nan=False).encode()
    need(req["ProvidersOff"] is True and req["SkipPlaceholderSources"] is False
         and witness["Profile"] == identity["profile"] and
         sha256(recipe).hexdigest() == identity["recipe_sha256"],
         arm, "Product recipe, profile or providers mode differs")
    done = one(streams / "product-complete.ndjson", limit, check)
    need(done.get("complete") is True and done.get("stages") == STAGE_ENCODING
         and type(done.get("owner_elapsed_ns")) is int and
         done["owner_elapsed_ns"] > 0, arm, "incomplete Product stages")
    return streams


def check_families(counts, expected, name):
    for family, expectation in sorted(expected.items()):
        count = counts.get(family, 0)
        if expectation != "optional":
            need((count == 0) == (expectation == "zero"), name,
                 f"family {family!r} expected {expectation}, observed {count}")
    return {family: counts.get(family, 0) for family in sorted(expected)}


def check_nonzero_family(family, expected, name):
    need(expected.get(family) in {"positive", "optional"}, name,
         f"undeclared or expected-zero family {family[:96]!r}")


def sqlite_rows(path, expected, counts, limit, check):
    for row in rows(path, limit, check):
        need(isinstance(row, list) and len(row) == 3 and
             isinstance(row[0], str) and row[1] is not None,
             path.name, "invalid logical family, key or value row")
        family, key, value = row
        check_nonzero_family(family, expected, path.name)
        counts[family] += 1
        yield family, canonical(key), canonical(value)


def object_rows(path, expected, counts, limit, check):
    for row in rows(path, limit, check):
        need(isinstance(row, dict), path.name, "invalid object trace row")
        counts["object"] += 1
        yield "object", b"", canonical(row)


def logical(left, right, expected, output, scratch_bytes, limit, check,
            *, read_rows=sqlite_rows):
    # Reviewed clean-cold sort/join shape. Store multiplicities directly
    # instead of materializing all values of one key or expanding gzip.
    name = left.name
    with TemporaryDirectory(prefix=".scratch-", dir=output) as scratch:
        with closing(sqlite3.connect(Path(scratch) / "rows.db")) as db:
            db.execute("PRAGMA page_size=4096")
            db.execute("PRAGMA journal_mode=OFF")
            db.execute("PRAGMA cache_size=-8192")
            pages = scratch_bytes // PAGE
            need(pages > 0, name, "SQLite scratch budget below one page")
            db.execute(f"PRAGMA max_page_count={pages}")
            counts = []
            try:
                for table, path in (("high", left), ("low", right)):
                    check()
                    db.execute(f"CREATE TABLE {table}(family TEXT, key BLOB, "
                               "value BLOB, n INTEGER NOT NULL, "
                               "PRIMARY KEY(family,key,value)) WITHOUT ROWID")
                    found = Counter()
                    with closing(read_rows(path, expected, found, limit,
                                            check)) as source:
                        db.executemany(
                            f"INSERT INTO {table} VALUES (?,?,?,1) "
                            "ON CONFLICT DO UPDATE SET n=n+1", source)
                    counts.append(found)
            except sqlite3.Error as err:
                why = ("SQLite scratch budget exceeded" if
                       getattr(err, "sqlite_errorcode", None) ==
                       sqlite3.SQLITE_FULL else "SQLite join failed")
                raise PairError(name, why) from err
            high, low = (db.execute(f"SELECT family,key,value,n FROM {table} "
                                    "ORDER BY family,key,value")
                         for table in ("high", "low"))
            for a, b in zip_longest(high, low):
                check()
                if a != b:
                    first = min(row for row in (a, b) if row is not None)
                    family, key, value, _ = first
                    raise PairError(name, "logical row/multiplicity differs",
                                    family=family, key=key[:160].decode(
                                        "utf-8", errors="replace"),
                                    value_sha256=sha256(value).hexdigest(),
                                    high=(a[3] if a and a[:3] == first[:3]
                                          else 0),
                                    low=(b[3] if b and b[:3] == first[:3]
                                         else 0))
            return check_families(counts[0], expected, name)


def physical_rows(path, limit, check):
    previous = b""
    for row in rows(path, limit, check):
        need(isinstance(row, list) and len(row) == 2 and
             isinstance(row[0], str) and
             re.fullmatch(r"(?:[0-9a-f]{2})+", row[0]) and
             (row[1] is None or isinstance(row[1], str)),
             path.name, "malformed physical row")
        key = bytes.fromhex(row[0])
        need(key > previous, path.name, "unordered or repeated physical key")
        previous = key
        value = None if row[1] is None else b64decode(row[1], validate=True)
        yield key, value


def physical(left, right, expected, limit, check):
    counts = Counter()
    with closing(physical_rows(left, limit, check)) as lhs, closing(
            physical_rows(right, limit, check)) as rhs:
        for a, b in zip_longest(lhs, rhs):
            key = min(row[0] for row in (a, b) if row is not None)
            family = key[:1].hex()
            if a != b:
                raise PairError(left.name, "physical key/value bytes differ",
                                family=family, key=key[:80].hex())
            check_nonzero_family(family, expected, left.name)
            counts[family] += 1
    return check_families(counts, expected, left.name)


def ordered(left, right, bounds, limit, check):
    count = 0
    with closing(rows(left, limit, check)) as lhs, closing(
            rows(right, limit, check)) as rhs:
        missing = object()
        paired = zip_longest(lhs, rhs, fillvalue=missing)
        for count, (a, b) in enumerate(paired, 1):
            need(count <= bounds["max_rows"], left.name,
                 "ordered row count exceeds expectation")
            if a is missing or b is missing or canonical(a) != canonical(b):
                raise PairError(left.name, "ordered row differs", row=count)
            if left.name == "profile-ranks.ndjson":
                need(count <= len(RANKS) and isinstance(a, list) and
                     len(a) == 3 and
                     a[:2] == ["rank-ordered", RANKS[count - 1]]
                     and isinstance(a[2], list) and all(
                         isinstance(hit, list) and len(hit) == 2 and
                         isinstance(hit[0], str) and hit[0] and
                         isinstance(hit[1], str) and
                         re.fullmatch(r"[0-9a-f]{16}", hit[1])
                         for hit in a[2]),
                     left.name, "wrong profile query inventory or score bits")
    need(count >= bounds["min_rows"], left.name, "missing ordered rows")
    if left.name == "profile-ranks.ndjson":
        need(count == len(RANKS), left.name, "missing profile query rows")
    return count


def publication_witness(path, cut, physical_counts, limit, check):
    witness = one(path, limit, check)
    stage = STAGES[PUBLIC.index(cut)]
    families = witness["Families"]
    need(type(witness.get("Stage")) is int and witness["Stage"] == stage
         and (families is None or isinstance(families, list)), path.name,
         "wrong published witness stage or families")
    witnessed = {}
    for record in families or ():
        family, count, digest = (record[key] for key in ("Family", "Count",
                                                         "Digest"))
        need(type(family) is int and 0 <= family <= 255 and
             type(count) is int and count >= 0 and isinstance(digest, list)
             and len(digest) == 32 and
             all(type(n) is int and 0 <= n <= 255 for n in digest),
             path.name, "malformed published witness family record")
        prefix = f"{family:02x}"
        need(prefix not in witnessed and
             physical_counts.get(prefix, 0) == count,
             path.name, "duplicate or unbound published witness family")
        witnessed[prefix] = count
    need(all(not count or prefix == "57" or prefix in witnessed
             for prefix, count in physical_counts.items()), path.name,
         "physical family absent from published witness")
    return witness


def verify_ac54(path, witness, limit, check):
    # R53 read_sealed framing, without any Native comparison policy.
    digest = sha256()
    counts = Counter()
    footer = None
    previous = b""
    with closing(rows(path, limit, check)) as source:
        for row in source:
            need(footer is None, path.name, "AC-54 row after seal")
            if isinstance(row, dict):
                footer = row
                continue
            need(isinstance(row, list) and len(row) == 2 and
                 all(isinstance(value, str) and
                     re.fullmatch(r"(?:[a-f0-9]{2})*", value)
                     for value in row),
                 path.name, "invalid AC-54 scope row")
            raw = bytes.fromhex(row[0])
            need(raw > previous and raw[:1] in (b"L", b"O"), path.name,
                 "unordered, duplicate or foreign AC-54 scope key")
            previous = raw
            counts[raw[0]] += 1
            digest.update(canonical(row) + b"\n")
    need(footer == {"witness": witness, "rows": sum(counts.values()),
                    "sha256": digest.hexdigest()}, path.name,
         "AC-54 rows do not bind to the publication witness")
    families = {record["Family"]: record["Count"]
                for record in witness["Families"] or ()}
    need(all(counts[family] == families.get(family, 0) for family in b"LO"),
         path.name, "AC-54 family count differs from witness")


def checked_closure(path, cut, graph, witness, limit, check):
    row = one(path, limit, check)
    view = "published" if witness is not None else "working"
    need((row.get("cut"), row.get("view"), row.get("status")) ==
         (cut, view, "PASS"), path.name, "missing or foreign G10 closure")
    metrics = {"elapsed_ns", "rows_scanned", "point_reads"}
    need(all(type(row.get(key)) is int and row[key] >= 0 for key in metrics)
         and row["elapsed_ns"] > 0, path.name, "malformed G10 metrics")
    facts = row["facts"]
    need(set(facts) == {"node_lookups", "edge_out_in", "edge_in_out",
                        "counters", "witness_families"} and
         all(type(count) is int and count >= 0 for count in facts.values()),
         path.name, "malformed G10 facts")
    witness_count = len(witness["Families"] or []) if witness else 0
    need(facts["node_lookups"] == graph["N"] and
         facts["edge_out_in"] == facts["edge_in_out"] == graph["E"] and
         facts["witness_families"] == witness_count and
         row["rows_scanned"] >= graph["N"] + 2 * graph["E"] and
         row["point_reads"] >= graph["N"] + 2 * graph["E"],
         path.name, "G10 closure does not cover the compared live cut")
    return row


def compare_cuts(streams, spec, cuts, output, check, *, ordered_bounds=None):
    limit = spec["max_record_bytes"]
    high, low = (streams[arm] for arm in ARMS)
    checks = {}
    for name, mode in sorted(spec.get("optional_streams", {}).items()):
        presence = [(root / name).is_file() for root in (high, low)]
        need(presence[0] == presence[1], name,
             "one-sided optional stream presence")
        count = 0
        if name == "holdout-position-1-ids.ndjson":
            for root, present in zip((high, low), presence):
                dispatch = one(root / "holdout-position-1-dispatch.ndjson", limit, check)
                need(isinstance(dispatch, dict) and set(dispatch) == {"ids", "selected"} and
                     type(dispatch["selected"]) is bool and dispatch["selected"] is present,
                     name, "optional IDs presence differs from dispatch selection")
        if presence[0]:
            if mode == "object":
                count = logical(high / name, low / name,
                                {"object": "optional"}, output,
                                spec["max_scratch_bytes"], limit, check,
                                read_rows=object_rows)["object"]
            else:
                # ID rows are emitted in exact order. Compare bytes as well.
                a, b = high / name, low / name
                need(a.stat().st_size == b.stat().st_size and
                     digest(a, a.stat().st_size, check) ==
                     digest(b, b.stat().st_size, check), name,
                     "optional stream bytes differ")
                with closing(rows(a, limit, check)) as source:
                    count = sum(1 for _ in source)
                dispatch = one(high / "holdout-position-1-dispatch.ndjson", limit, check)
                need(count == 1 and one(a, limit, check) == dispatch["ids"], name,
                     "optional IDs differ from compared dispatch IDs")
        checks[name] = {"present": presence[0], "rows": count,
                        "coverage_credit": False}
    for name, families in sorted(spec["logical"].items()):
        checks[name] = logical(high / name, low / name, families, output,
                               spec["max_scratch_bytes"], limit, check)
    for name, families in sorted(spec["physical"].items()):
        checks[name] = physical(high / name, low / name, families,
                                limit, check)
    for name, bounds in sorted(spec["ordered"].items()):
        bounds = (ordered_bounds or {}).get(name, bounds)
        checks[name] = {"rows": ordered(high / name, low / name, bounds,
                                        limit, check)}
    for cut in cuts:
        check()
        suffix = ".ndjson.gz" if cut in SPECIAL else ".ndjson"
        graph = checks[cut + suffix]
        closure_name = f"{cut}-local-closure.ndjson"
        entry = {"logical": graph}
        witness = None
        if cut in PUBLIC:
            witness_path = high / f"{cut}-witness.ndjson"
            physical_counts = checks[f"{cut}-physical.ndjson.gz"]
            witness = publication_witness(witness_path, cut, physical_counts,
                                          limit, check)
            if cut in AC54:
                # Ordered comparison already proved both arms have these rows.
                verify_ac54(high / f"{cut}-ac54.ndjson", witness, limit, check)
            entry["families"] = checks[f"{cut}-families.ndjson.gz"]
        else:
            custody = checks[f"{cut}-edge-custody.ndjson.gz"]
            need(custody["E"] == graph["E"], cut,
                 "edge custody does not cover compared live cut")
            entry["custody"] = custody
        if cut not in SPECIAL:
            entry["physical"] = checks[f"{cut}-physical.ndjson.gz"]
        entry["closure"] = {
            arm: checked_closure(root / closure_name, cut, graph, witness,
                                 limit, check)
            for arm, root in streams.items()
        }
        checks[cut] = entry
    return checks


def stage_value_matches(value, schema):
    if isinstance(schema, dict):
        return isinstance(value, dict) and value.keys() == schema.keys() and all(
            stage_value_matches(value[key], rule) for key, rule in schema.items())
    if isinstance(schema, list):
        return type(value) is str and value in schema
    if schema == "bool":
        return type(value) is bool
    return schema == "uint" and type(value) is int and 0 <= value < 1 << 64


def stage_projection(path, threshold, rules, limit, check):
    schemas = rules["schemas"]
    projected = {}
    with closing(rows(path, limit, check)) as source:
        for row in source:
            need(isinstance(row, dict), path.name, "invalid stage result row")
            stage = row.get("stage")
            need(isinstance(stage, str) and stage in schemas and stage not in projected,
                 path.name, "unknown or duplicate stage result")
            effective = stage in {"RunRebuildTemporal", "contractSourceCapture", "RebuildCapabilities"}
            fields = {"stage", "spill_threshold", "value"}
            if effective:
                fields.add("effective_spill_threshold_bytes")
            need(row.keys() == fields and type(row["spill_threshold"]) is int and
                 row["spill_threshold"] == threshold and
                 (not effective or type(row["effective_spill_threshold_bytes"]) is int and
                  row["effective_spill_threshold_bytes"] == (1048576 if stage == "RebuildCapabilities" else threshold)),
                 path.name, "wrong stage result envelope or threshold")
            value = row["value"]
            need(stage_value_matches(value, schemas[stage]), path.name, "wrong stage result value schema")
            for field in rules["excluded_value_fields"].get(stage, ()):
                parent = value
                parts = field.split(".")
                for part in parts[:-1]:
                    parent = parent[part]
                del parent[parts[-1]]
            projected[stage] = value
    need(projected.keys() == schemas.keys(), path.name, "missing stage result")
    return projected


def compare_pair(run, run_id, pins, identity, pair_spec, output, timeout, *,
                 guard):
    """Return the item4 PASS shape, or raise without publishing a verdict.

    The caller independently pins pair_spec and the two producer receipts.
    The exclusive batch must keep owner data immutable during this join.
    """
    need(type(timeout) in (int, float) and isfinite(timeout) and timeout > 0,
         "comparison", "invalid or expired comparison cutoff")
    end = monotonic() + timeout
    next_guard = 0.0

    def check(*, force=False):
        nonlocal next_guard
        now = monotonic()
        need(now < end, "comparison", "comparison cutoff reached")
        if force or now >= next_guard:
            guard()
            now = monotonic()
            need(now < end, "comparison", "comparison cutoff reached")
            next_guard = now + 0.1

    phase = "pair spec"
    try:
        check(force=True)
        verify_producer_pins(pins)
        cuts, ordered_witness, object_pair = verify_spec(
            pair_spec, identity, run_id)
        phase = "run inputs"
        private_path(run, directory=True)
        forbid_native(run.iterdir())
        need(output.parent == run, "comparison", "foreign output directory")
        limit = pair_spec["max_record_bytes"]
        accepted_files = verify_inputs(run, run_id, identity, pair_spec,
                                       limit, check)
        streams = {}
        for arm in ARMS:
            phase = arm
            root = run / f"{arm}-owner"
            streams[arm] = verify_arm(root, arm, run_id, pins[arm], identity,
                                      pair_spec, limit, check)
        phase = "comparison"
        check(force=True)
        output.mkdir(mode=0o700, exist_ok=False)
        bounds = None
        if ordered_witness is not None:
            bounds = ordered_witness.resolve_bounds(run, streams, pair_spec,
                                                    limit, check)
            for root in streams.values():
                ordered_witness.check_ranks(root, limit, check)
        cuts = compare_cuts(streams, pair_spec, cuts, output, check,
                            ordered_bounds=bounds)
        if object_pair is not None:
            high, low = (streams[arm] for arm in ARMS)
            cuts[object_pair.RECEIPTS] = object_pair.parse_receipts(
                high, low, accepted_files, limit, check)
            cuts[object_pair.TRACE] = object_pair.contract_trace(
                high / object_pair.TRACE, low / object_pair.TRACE, limit,
                check)
            census_name = "census.ndjson"
            a, b = (one(root / census_name, limit, check) for root in (high, low))
            need(isinstance(a, dict) and set(a) == {"admitted", "by_path", "by_id", "origins"}
                 and canonical(a) == canonical(b), census_name,
                 "census object differs or has a foreign shape")
            cuts[census_name] = {"rows": 1}
            frozen_name = "frozen-inputs.ndjson.gz"
            count = 0
            with closing(rows(high / frozen_name, limit, check)) as left, closing(
                    rows(low / frozen_name, limit, check)) as right:
                for a, b in zip_longest(left, right):
                    need(isinstance(a, dict) and isinstance(b, dict) and
                         canonical(a) == canonical(b), frozen_name,
                         "frozen sidecar row differs or has a foreign shape")
                    count += 1
            need(count > 0, frozen_name, "empty frozen sidecar")
            cuts[frozen_name] = {"rows": count}
            stage_name = "stage-results.ndjson"
            stage_rules = pair_spec["stage_results"]
            a, b = (stage_projection(streams[arm] / stage_name, threshold,
                                     stage_rules, limit, check)
                    for arm, threshold in ARMS.items())
            need(canonical(a) == canonical(b), stage_name, "stage semantic results differ")
            cuts[stage_name] = {"rows": len(a), "excluded_value_fields": stage_rules["excluded_value_fields"],
                                "excluded_envelope_fields": stage_rules["excluded_envelope_fields"]}
            cuts["c5-source-cut.ndjson"] = {"status": "NOT COMPARED",
                                          "source_proof_credit": False}
            cuts["ordered_witnesses"] = {
                name: {**witness, "rows": cuts[name]["rows"], "coverage_credit": False}
                for name, witness in pair_spec["ordered_witnesses"].items()}
            for mode in ("logical", "physical"):
                for name, families in pair_spec[mode].items():
                    for family, marker in families.items():
                        if marker == "optional":
                            cuts[name][family] = {"rows": cuts[name][family],
                                                  "optional": True, "coverage_credit": False}
            cuts["observed_only_reasons"] = dict(pair_spec["observed_streams"])
        check(force=True)
    except PairError:
        raise
    except (ValueError, OSError, EOFError, TypeError, KeyError, AttributeError,
            OverflowError, RecursionError, sqlite3.Error) as err:
        why = f"{type(err).__name__}: {str(err)[:256]}"
        raise PairError(phase, why) from err
    return {"schema": "b2-product-clean-cold/2", "run": run_id,
            "identity": dict(identity), "verdict": "PASS", "exit": 0,
            "arms": {arm: {"exit": 0, "producer_sha256": pins[arm]}
                     for arm in ARMS}, "cuts": cuts}
