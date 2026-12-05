"""Produce a bounded repeat digest receipt from private Product evidence."""

import argparse
from base64 import b64decode
from collections import Counter
from contextlib import closing, contextmanager
from dataclasses import dataclass
from functools import partial
import gzip
from hashlib import sha256
import json
import os
from pathlib import Path
import re
import resource
import shutil
import signal
import sqlite3
import stat
import sys
from tempfile import TemporaryDirectory
from time import monotonic
from types import SimpleNamespace
import zlib


SCHEMA = "gortex-d26-repeat/v2"
# The envelope changed; the pinned semantic fingerprints did not.
PROJECTION_DOMAIN = "gortex-d26-repeat/v1"
OUT = "repeat-digests.json"
GIB = 1 << 30
WIRE_BYTES = 4 << 20
BLOCK = 1 << 20
RECORD_BYTES = 64 << 20
HIGH_THRESHOLD = 1 << 20  # Product count selector, not 128 MiB FR47 bytes.
SPILL_BYTES = 128 << 20
KEYS_MAX = 24000  # Final encoded receipt cap also applies across all tables.
RECEIPTS = "parse-receipts.ndjson"
OWNERS = "owner-inputs.ndjson"
WINNERS = "holdout-raw-winners.ndjson.gz"
DISPATCH = "holdout-position-1-dispatch.ndjson"
IDS = "holdout-position-1-ids.ndjson"
STAGE = "stage-results.ndjson"
HELD = tuple(f"{name}-held.ndjson.gz" for name in (
    "raw-admission", "post-isolation", "before-restore",
))
HEX = re.compile(r"[0-9a-f]{64}")
OID = re.compile(r"[0-9a-f]{40}")
PINNED = {
    "pair-spec.json": "6d235fb41931f1a82c5f0eec83e4edfa9"
                     "ae2b906456e9d5ee582da4e7baf2a61",
    "compare_pair.py": "0e0a3ea25b17f71b60b74c59e3e0722a"
                       "e8a3027608a4fc08cbf8f0b04194a986",
    "object_pair.py": "25548d5652298ae7f39974d0df046c7ff"
                      "4f0a34ae41a454374ea2d29ba70d88e",
    "ordered_witness.py": "a021af9b8ca2dc23c1e25264e162f6f"
                           "03730cf52cb1e6ff20ab614cefb63e092",
    "w1-policy.json": "cb0a72e2d6372b85dfc69dd12e4f096212"
                      "5fe9fa6518f97d529022ce25056dbb",
}


class Invalid(ValueError):
    """Private failure; its values never cross the wire."""


class Cutoff(Invalid):
    """Terminal projector budget exhausted."""


INPUT_ERRORS = (ValueError, TypeError, KeyError, AttributeError, IndexError,
                OSError, EOFError, OverflowError, RecursionError, MemoryError,
                sqlite3.Error, zlib.error)


def require(condition):
    if not condition:
        raise Invalid()


def unique_fields(pairs):
    result = dict(pairs)
    require(len(result) == len(pairs))
    return result


def invalid_constant(_):
    raise Invalid()


def decode(raw, **options):
    return json.loads(raw.decode("utf-8"), object_pairs_hook=unique_fields,
                      parse_constant=invalid_constant, **options)


def encode(value):
    return json.dumps(value, ensure_ascii=True, sort_keys=True,
                      separators=(",", ":"), allow_nan=False).encode("ascii")


@contextmanager
def regular(path):
    # CI owns and freezes the parent directory before handing it over.
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as stream:
        info = os.fstat(stream.fileno())
        require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1)
        yield stream, info


def directory(path):
    require(path.is_absolute() and path.resolve(strict=True) == path
            and path.is_dir())
    return path


def small_bytes(path, expected=None):
    with regular(path) as (stream, info):
        require(info.st_size <= WIRE_BYTES)
        raw = stream.read(WIRE_BYTES + 1)
    require(len(raw) == info.st_size)
    if expected is not None:
        require(sha256(raw).hexdigest() == expected)
    return raw


@dataclass(frozen=True, slots=True)
class Limits:
    record: int = RECORD_BYTES
    stored: int = 30 * GIB
    expanded: int = 120 * GIB
    scratch: int = 30 * GIB
    free_floor: int = 10 * GIB
    key_count: int = KEYS_MAX
    wire: int = WIRE_BYTES


class Budget:
    def __init__(self, deadline, scratch, clock, limits):
        self.deadline = deadline
        self.scratch = scratch
        self.clock = clock
        self.limits = limits
        self.stored = 0
        self.expanded = 0
        self.next_disk_check = 0
        self.cutoff = False

    def stop(self, _signum, _frame):
        self.cutoff = True

    def check(self):
        now = self.clock()
        if self.cutoff or now >= self.deadline:
            self.cutoff = True
            raise Cutoff()
        if now >= self.next_disk_check:
            if shutil.disk_usage(self.scratch).free < self.limits.free_floor:
                self.cutoff = True
                raise Cutoff()
            self.next_disk_check = now + 0.1

    def charge(self, *, stored=0, expanded=0):
        self.stored += stored
        self.expanded += expanded
        if (self.stored > self.limits.stored
                or self.expanded > self.limits.expanded):
            self.cutoff = True
            raise Cutoff()
        self.check()


def fingerprint(source, budget, size):
    digest = sha256()
    count = 0
    while block := source.read(BLOCK):
        budget.check()
        count += len(block)
        require(count <= size)
        digest.update(block)
    require(count == size)
    return digest.hexdigest()


def read_rows(path, limit, _check, *, budget, signed=False):
    with regular(path) as (raw, _info):
        source = gzip.GzipFile(fileobj=raw) if path.suffix == ".gz" else raw
        with source:
            while True:
                budget.check()
                row = source.readline(limit + 1)
                if not row:
                    return
                budget.charge(expanded=len(row))
                require(len(row) <= limit and row.endswith(b"\n"))
                if signed and b"-0" in row:
                    yield decode(row, parse_int=signed_integer)
                else:
                    yield decode(row)


def signed_integer(token):
    return -0.0 if token == "-0" else int(token)


def load_sealed(pair_dir, spec_path, budget):
    """Execute only exact pinned code and bind the bounded row readers."""
    directory(pair_dir)

    def module(name, **helpers):
        data = small_bytes(pair_dir / name, PINNED[name])
        scope = {"__name__": name, **helpers}
        exec(compile(data, name, "exec"), scope)
        return scope

    spec = decode(small_bytes(spec_path, PINNED["pair-spec.json"]))
    small_bytes(pair_dir / "w1-policy.json", PINNED["w1-policy.json"])
    pair = module("compare_pair.py")
    pair["rows"] = partial(read_rows, budget=budget)
    pair = SimpleNamespace(**pair)
    obj = module("object_pair.py", **{
        key: getattr(pair, key) for key in (
            "PairError", "SHA", "canonical", "decode", "invalid_constant",
            "need", "rows", "unique_fields",
        )
    })
    obj["object_rows"] = partial(read_rows, budget=budget, signed=True)
    witness = SimpleNamespace(**module("ordered_witness.py", pair=pair))
    witness.validate_spec(spec)
    return spec, pair, obj, witness


def priority(spec):
    modes = {}
    for key in ("logical", "physical", "ordered", "object_streams",
                "optional_streams", "observed_streams"):
        for name in spec[key]:
            require(name not in modes)
            modes[name] = key
    selected = set(modes) - spec["observed_streams"].keys()
    first = {n for n in selected if n == RECEIPTS or n.startswith("holdout-")
             or "-held.ndjson" in n}
    second = {n for n in selected - first
              if n.startswith(("publication", "published-"))}
    third = selected - first - second
    require((len(first), len(second), len(third)) == (12, 27, 57))
    return modes, [*sorted(first), *sorted(second), *sorted(third),
                   *sorted(spec["observed_streams"])]


def uint(value):
    return value.to_bytes(8, "big")


def frame(digest, *fields):
    for field in fields:
        digest.update(uint(len(field)))
        digest.update(field)


def domain(*fields):
    digest = sha256()
    frame(digest, PROJECTION_DOMAIN.encode(), *fields)
    return digest


class Groups:
    def __init__(self, mode, name, groups):
        self.hash = {
            group: domain(mode.encode(), name.encode(), group.encode())
            for group in groups
        }
        self.counts = Counter()

    def add(self, groups, count, *fields):
        for group in groups:
            frame(self.hash[group], *fields, uint(count))
            self.counts[group] += count

    def result(self):
        return {group: {"count": self.counts[group], "sha256": dig.hexdigest()}
                for group, dig in self.hash.items()}


def entry(status, groups=None, keys=None):
    return {"status": status, "groups": groups or {}, "keys": keys or {}}


def key_entry(kind, count, digest):
    return {"class": kind, "count": count, "sha256": digest.hexdigest()}


@contextmanager
def sort_db(budget):
    with TemporaryDirectory(dir=budget.scratch) as work, closing(
            sqlite3.connect(Path(work) / "bag.db")) as db:
        db.execute("PRAGMA page_size=4096")
        pages = budget.limits.scratch // 4096
        require(pages > 0)
        effective, = db.execute(f"PRAGMA max_page_count={pages}").fetchone()
        require(effective <= pages)
        db.execute("PRAGMA journal_mode=OFF")
        db.execute("PRAGMA cache_size=-16384")
        db.execute("PRAGMA mmap_size=0")
        db.execute("PRAGMA temp_store=MEMORY")

        def progress():
            try:
                budget.check()
            except Cutoff:
                return 1
            return 0

        db.set_progress_handler(progress, 4096)
        try:
            db.execute("CREATE TABLE bag (f BLOB, k BLOB, v BLOB, n INTEGER, "
                       "PRIMARY KEY(f,k,v)) WITHOUT ROWID")
            yield db
        except sqlite3.OperationalError as err:
            # SQLite reports a progress-handler cutoff as "interrupted".
            if budget.cutoff:
                raise Cutoff() from err
            raise


ACCEPTED_SHA = ("510f76ae178a5fd2d87ba55905aa4f99dd"
                "db93a01f51615c5b92daf1b944f275")
RECIPE_SHA = ("58c3018246a40cdbbc7287bf4966b380b"
              "208b1618b578f3a1ec6b9016952ce75")
NATIVE_DIGESTS = "stream-digests.ndjson"
ACCEPTED_STREAM = "accepted-inputs.ndjson"
SOURCE_EVENTS = "source-extraction-events.ndjson"
PRODUCER_DIGESTS = {ACCEPTED_STREAM, RECEIPTS, SOURCE_EVENTS}
REFS = {arm: f"refs/heads/ci/storage/rep-{arm.lower()}" for arm in ("A", "B")}
IDENTITY = {"tree", "corpus_commit", "fixture_sha256", "policy_sha256",
            "selector_sha256", "observer", "spill_bytes",
            "fallback_budget_bytes"}


def is_uint(value):
    return type(value) is int and 0 <= value < 1 << 64


def binding(doc, policy_hash):
    require(doc.keys() == {"arm", "identity", "run"})
    arm = doc["arm"]
    identity, run = doc["identity"], doc["run"]
    require(arm in REFS and identity.keys() == IDENTITY)
    require(all(OID.fullmatch(identity[n]) for n in ("tree", "corpus_commit")))
    require(all(HEX.fullmatch(identity[n]) for n in (
        "fixture_sha256", "policy_sha256", "selector_sha256",
    )))
    require(identity["policy_sha256"] == policy_hash
            and identity["observer"] == "ON"
            and type(identity["spill_bytes"]) is int
            and identity["spill_bytes"] == HIGH_THRESHOLD
            and type(identity["fallback_budget_bytes"]) is int
            and identity["fallback_budget_bytes"] == SPILL_BYTES)
    require(run.keys() == {"id", "attempt", "job", "ref"}
            and all(is_uint(run[k]) and run[k] > 0 for k in ("id", "attempt"))
            and run["job"] == "test" and run["ref"] == REFS[arm])
    return doc


def check_policy(policy, spec):
    modes, names = priority(spec)
    selected = names[:96]
    require(policy.keys() == {"schema", "pair_spec_sha256", "primitives",
                              "streams", "observed"})
    require(policy["schema"] == "gortex-d26-repeat-policy/v1"
            and policy["pair_spec_sha256"] == PINNED["pair-spec.json"]
            and policy["primitives"] == {
                n: v for n, v in PINNED.items() if n != "pair-spec.json"
            } and policy["observed"] == spec["observed_streams"]
            and policy["streams"].keys() == set(selected))
    for index, name in enumerate(selected):
        mode = modes[name]
        groups = sorted(spec[mode][name]) if mode in (
            "logical", "physical",
        ) else []
        keyed = ("receipt" if name == RECEIPTS else "held"
                 if name in (*HELD, WINNERS) else None)
        expected = {"mode": mode, "groups": ["@all", *groups],
                    "priority": 1 if index < 12 else 2 if index < 39 else 3,
                    "keyed": keyed, "compare": name != OWNERS,
                    "optional": mode == "optional_streams"}
        require(policy["streams"][name] == expected)
    return selected


def accepted_files(path, identity, spec, canonical):
    doc = decode(small_bytes(path, ACCEPTED_SHA))
    require(doc.keys() == {"files", "identity", "skips"}
            and len(doc["files"]) == 3258 and len(doc["skips"]) == 19
            and doc["identity"]["commit"] == identity["corpus_commit"]
            and doc["identity"]["manifest_sha256"]
            == identity["fixture_sha256"]
            and doc["identity"]["recipe_sha256"] == RECIPE_SHA)
    require(all(sha256(canonical(doc[k])).hexdigest() == digest
                for k, digest in spec["accepted_maps_sha256"].items()))
    return doc["files"]


def file_identity(info):
    return (info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns,
            info.st_ctime_ns)


class Projector:
    """Private per-arm state, shared by the streams and their prerequisites."""

    def __init__(self, root, budget, spec, rules, sealed, accepted):
        self.root, self.budget, self.spec = root, budget, spec
        self.rules, self.accepted = rules, accepted
        self.pair, self.obj, self.witness = sealed
        self.check = budget.check
        self.limit = min(spec["max_record_bytes"], budget.limits.record)
        self.files = {}
        self.digests = None
        self.keys_used = 0
        self.wire_used = 0
        self.results = {}
        self.markers = {}
        self.publication = {}
        self.dispatch = None
        self.scopes = None
        self.ranks = None
        self.raw = {}

    def open_control(self, name):
        self.register(name)
        return self.root / name

    def register(self, name):
        self.check()
        path = self.root / name
        info = path.lstat()
        require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1)
        current = file_identity(info)
        if name not in self.files:
            self.budget.charge(stored=info.st_size)
            self.files[name] = current
        require(self.files[name] == current)

    def raw_digest(self, name):
        self.register(name)
        if name in self.raw:
            require(self.raw[name]["status"] == "PRESENT")
            return self.raw[name]["sha256"]
        with regular(self.root / name) as (stream, info):
            require(file_identity(info) == self.files[name])
            digest = fingerprint(stream, self.budget, info.st_size)
            after = file_identity(os.fstat(stream.fileno()))
            require(after == self.files[name])
        self.register(name)
        return digest

    def measure_raw(self, name):
        try:
            self.register(name)
        except FileNotFoundError:
            if self.rules[name]["optional"] and name not in self.files:
                return {"status": "ABSENT"}
            raise
        digest = self.raw_digest(name)
        return {"status": "PRESENT", "size": self.files[name][2],
                "sha256": digest}

    def one(self, path):
        return self.pair.one(path, self.limit, self.check)

    def rows(self, path):
        return self.pair.rows(path, self.limit, self.check)

    def runtime(self, identity):
        names = ("product-input.ndjson", "product-complete.ndjson")
        runtime, done = (self.one(self.open_control(n)) for n in names)
        require(runtime["commit"] == identity["corpus_commit"]
                and runtime["manifest_sha256"] == identity["fixture_sha256"]
                and runtime["corpus"] == "gortex"
                and runtime["scope"] == "mixed"
                and type(runtime["admitted"]) is int
                and runtime["admitted"] == 3258)
        request = runtime["request"]
        witness = request["Witness"]
        recipe = json.dumps(witness["Recipe"], separators=(",", ":"),
                            allow_nan=False).encode()
        require(request["ProvidersOff"] is True
                and request["SkipPlaceholderSources"] is False
                and witness["Profile"] == "full"
                and sha256(recipe).hexdigest() == RECIPE_SHA)
        require(done["complete"] is True
                and done["stages"] == self.pair.STAGE_ENCODING
                and is_uint(done["owner_elapsed_ns"])
                and done["owner_elapsed_ns"] > 0)
        for name in names:
            self.register(name)

    def native_digest(self, name):
        if self.digests is None:
            path = self.open_control(NATIVE_DIGESTS)
            result = {}
            with closing(self.rows(path)) as rows:
                for row in rows:
                    n = row["file"]
                    require(n in PRODUCER_DIGESTS and n not in result
                            and is_uint(row["bytes"]))
                    if row["present"] is True:
                        require(row.keys() == {"file", "bytes", "present",
                                               "sha256"}
                                and HEX.fullmatch(row["sha256"]))
                    else:
                        require(row.keys() == {"file", "bytes", "present"}
                                and row["present"] is False
                                and row["bytes"] == 0)
                    result[n] = row
            require(result.keys() == PRODUCER_DIGESTS)
            aux = result[SOURCE_EVENTS]
            if aux["present"]:
                self.register(SOURCE_EVENTS)
                require(aux["bytes"] == self.files[SOURCE_EVENTS][2]
                        and aux["sha256"] == self.raw_digest(SOURCE_EVENTS))
            else:
                require(not os.path.lexists(self.root / SOURCE_EVENTS))
            self.register(NATIVE_DIGESTS)
            self.digests = result
        row = self.digests[name]
        require(row["present"] is True
                and row["bytes"] == self.files[name][2]
                and row["sha256"] == self.raw_digest(name))

    def logical(self, path, groups, *, objects=False, keyed=False):
        name = path.name
        expected = ({"object": "optional"} if objects
                    else self.spec["logical"][name])
        counts = Counter()
        reader = self.pair.object_rows if objects else self.pair.sqlite_rows
        keys = {}
        seen = set()

        def store_key(family, key, dig, count):
            require(self.keys_used + len(keys) < self.budget.limits.key_count)
            kid = domain(b"held-membership", family, key).hexdigest()
            require(kid not in keys)
            keys[kid] = key_entry("held", count, dig)

        with sort_db(self.budget) as db:
            with closing(reader(path, expected, counts, self.limit,
                                self.check)) as rows:
                for family, key, value in rows:
                    if name == ACCEPTED_STREAM:
                        require(self.accepted is not None)
                        text = decode(key)
                        require(isinstance(text, str) and text not in seen
                                and decode(value) == self.accepted.get(text)
                                and text in self.accepted)
                        seen.add(text)
                    db.execute("INSERT INTO bag VALUES(?,?,?,1) "
                               "ON CONFLICT(f,k,v) DO UPDATE SET n=n+1",
                               (family.encode(), key, value))
            if name == ACCEPTED_STREAM:
                require(seen == self.accepted.keys())
            self.pair.check_families(counts, expected, name)
            current, key_digest, count = None, None, 0
            for fam, key, value, n in db.execute(
                    "SELECT f,k,v,n FROM bag ORDER BY f,k,v"):
                self.check()
                group = ('@all',) if objects else ('@all', fam.decode())
                groups.add(group, n, b"canonical-triple", fam, key, value)
                if keyed:
                    if (fam, key) != current:
                        if current is not None:
                            store_key(*current, key_digest, count)
                        current, count = (fam, key), 0
                        key_digest = domain(b"held-values", name.encode(),
                                            fam, key)
                    frame(key_digest, value, uint(n))
                    count += n
            if current is not None:
                store_key(*current, key_digest, count)
        return keys

    def physical(self, path, groups):
        expected = self.spec["physical"][path.name]
        counts = Counter()
        markers = Counter()
        fields = {self.witness.RAW_PHYSICAL: b"pneftv",
                  self.witness.POST_PHYSICAL: b"pftv"}.get(path.name, b"")
        prefixes = {b"g!" + bytes((n,)): chr(n) for n in fields}
        markers.update({name: 0 for name in prefixes.values()})
        with closing(self.pair.physical_rows(path, self.limit,
                                             self.check)) as rows:
            for key, value in rows:
                family = key[:1].hex()
                self.pair.check_nonzero_family(family, expected, path.name)
                counts[family] += 1
                if prefixes and (marker := prefixes.get(key[:3])):
                    require(len(key) > 3)
                    markers[marker] += 1
                value_type = b"null" if value is None else b"bytes"
                groups.add(("@all", family), 1, b"physical-pair", key,
                           value_type, value or b"")
        self.pair.check_families(counts, expected, path.name)
        if path.name == self.witness.RAW_PHYSICAL:
            require(not any(markers[f] for f in "ftv"))
        elif path.name == self.witness.POST_PHYSICAL:
            require(markers["p"] == 0)
        self.markers[path.name] = markers

    def need_result(self, name):
        if name not in self.results:
            self.attempt(name)
        result = self.results[name]
        require(result["status"] == "COMPLETE")
        return {k: v["count"] for k, v in result["groups"].items()}

    def winner_count(self):
        raw_name = self.witness.RAW_PHYSICAL
        self.need_result(raw_name)
        raw = self.markers[raw_name]
        name = self.witness.RAW_SCOPE
        self.register(name)
        self.witness.scope_rows(self.root, name, {
            "p": raw["p"], "f": 0, "t": 0, "v": 0,
        }, self.limit, self.check)
        self.register(name)
        return raw["n"] + raw["e"]

    def scope_count(self):
        if self.scopes is None:
            self.need_result(self.witness.POST_PHYSICAL)
            post = self.markers[self.witness.POST_PHYSICAL]
            names = [f"{cut}-holdout-scopes.ndjson" for cut in (
                "post-isolation", "before-restore",
            )]
            for name in names:
                self.register(name)
                self.witness.scope_rows(self.root, name, post, self.limit,
                                        self.check)
            minimum = 1 + sum(post[f] for f in "ftv")
            self.pair.ordered(*(self.root / n for n in names),
                              {"min_rows": minimum, "max_rows": minimum},
                              self.limit, self.check)
            for name in names:
                self.register(name)
            self.scopes = minimum
        return self.scopes

    def rank_controls(self):
        if self.ranks is None:
            names = (self.witness.C5, self.witness.PROFILE)
            for name in names:
                self.register(name)
            self.witness.check_ranks(self.root, self.limit, self.check)
            for name in names:
                self.register(name)
            self.ranks = True

    def dispatch_control(self):
        if self.dispatch is None:
            row = self.one(self.open_control(DISPATCH))
            require(row.keys() == {"ids", "selected"}
                    and type(row["selected"]) is bool
                    and row["selected"] == os.path.lexists(self.root / IDS))
            self.register(DISPATCH)
            self.dispatch = row
        return self.dispatch

    def ordered(self, path, groups):
        name = path.name
        bounds = self.spec["ordered"][name]
        if name == WINNERS:
            size = self.winner_count()
        elif name == self.witness.RAW_SCOPE:
            self.winner_count()
            size = 1
        elif name.endswith("-holdout-scopes.ndjson"):
            size = self.scope_count()
        elif name in self.witness.RULES:
            cut = name.removesuffix("-ac54.ndjson")
            self.need_result(f"{cut}-witness.ndjson")
            size = self.witness.publication_rows(self.root, cut, self.limit,
                                                 self.check)
            self.pair.verify_ac54(path, self.publication[cut], self.limit,
                                  self.check)
        else:
            size = None
        if size is not None:
            bounds = {"min_rows": size, "max_rows": size}
        if name == DISPATCH:
            self.dispatch_control()
        if name == self.witness.PROFILE:
            self.rank_controls()
        if name.endswith("-witness.ndjson"):
            cut = name.removesuffix("-witness.ndjson")
            physical = self.need_result(f"{cut}-physical.ndjson.gz")
            physical.pop("@all")
            self.publication[cut] = self.pair.publication_witness(
                path, cut, physical, self.limit, self.check,
            )
        return self.sequence(path, groups, bounds, keyed=name == WINNERS)

    def sequence(self, path, groups, bounds, *, reader=None, projection=None,
                 keyed=False):
        keys = {}
        count = 0
        read = self.rows if reader is None else reader
        project = self.pair.canonical if projection is None else projection
        with closing(read(path)) as rows:
            for count, row in enumerate(rows, 1):
                require(count <= bounds["max_rows"])
                value = project(row)
                pos = uint(count)
                groups.add(("@all",), 1, b"ordered-position", pos, value)
                if keyed:
                    require(row["family"] in ("N", "E")
                            and row["key"] is not None
                            and b64decode(row["primary"], validate=True))
                    require(self.keys_used + len(keys)
                            < self.budget.limits.key_count)
                    key = domain(b"held-winner-position", pos).hexdigest()
                    fp = domain(b"held-winner-row", pos, value)
                    keys[key] = key_entry("held", 1, fp)
        require(count >= bounds["min_rows"])
        return keys

    def optional(self, path, groups):
        if path.name != IDS:
            return self.logical(path, groups, objects=True)
        row = self.dispatch_control()
        require(self.one(path) == row["ids"])
        digest = bytes.fromhex(self.raw_digest(path.name))
        groups.add(("@all",), 1, b"exact-dispatch-id-file", digest)
        return {}

    def object_stream(self, path, groups):
        name = path.name
        if name in (OWNERS, RECEIPTS):
            require(self.accepted is not None)
            if name == OWNERS:
                owners = self.obj["owner_inputs"](self.root, self.accepted,
                                                   self.limit, self.check)
                groups.add(("@all",), len(owners), b"arm-local-count")
                return {}
            self.register(OWNERS)
            values = self.obj["receipt_digests"](self.root, self.accepted,
                                                  self.limit, self.check)
            self.register(OWNERS)
            require(self.keys_used + len(values)
                    <= self.budget.limits.key_count)
            keys = {}
            for owner in sorted(values):
                self.check()
                raw = owner.encode("utf-8")
                groups.add(("@all",), 1, b"receipt-path-and-digest", raw,
                           values[owner])
                key = domain(b"receipt-path", raw).hexdigest()
                keys[key] = key_entry("receipt", 1, domain(
                    b"receipt-row", raw, values[owner],
                ))
            require(len(keys) == len(values))
            return keys
        if name == STAGE:
            value = self.pair.stage_projection(path, HIGH_THRESHOLD,
                                               self.spec["stage_results"],
                                               self.limit, self.check)
            groups.add(("@all",), len(value), b"stage-results",
                       self.pair.canonical(value))
        elif name == "census.ndjson":
            value = self.one(path)
            require(value.keys()
                    == {"admitted", "by_path", "by_id", "origins"})
            groups.add(("@all",), 1, b"census", self.pair.canonical(value))
        elif name == "contract-trace.ndjson":
            return self.sequence(path, groups,
                                 {"min_rows": 1, "max_rows": (1 << 64) - 1},
                                 reader=partial(self.obj["object_rows"],
                                                limit=self.limit,
                                                _check=self.check),
                                 projection=self.obj["election"])
        elif name == "frozen-inputs.ndjson.gz":
            def sidecar(value):
                require(isinstance(value, dict))
                return self.pair.canonical(value)

            return self.sequence(path, groups,
                                 {"min_rows": 1, "max_rows": (1 << 64) - 1},
                                 projection=sidecar)
        else:
            raise Invalid()
        return {}

    def closure(self, cut, graph):
        name = f"{cut}-local-closure.ndjson"
        path = self.open_control(name)
        witness = self.publication.get(cut)
        self.pair.checked_closure(path, cut, graph, witness, self.limit,
                                  self.check)
        self.register(name)

    def project(self, name):
        rules = self.rules[name]
        path = self.root / name
        if name == IDS:
            self.dispatch_control()
        raw_status = self.raw.get(name, {}).get("status")
        try:
            self.register(name)
        except FileNotFoundError:
            if rules["optional"] and raw_status != "PRESENT":
                return entry("ABSENT")
            raise
        require(raw_status != "ABSENT")
        if name in (ACCEPTED_STREAM, RECEIPTS):
            self.native_digest(name)
        mode = rules["mode"]
        groups = Groups(mode, name, rules["groups"])
        keys = {}
        if mode == "logical":
            if name == self.witness.C5:
                self.rank_controls()
            keys = self.logical(path, groups, keyed=rules["keyed"] == "held")
            cuts = (self.pair.PRIVATE + self.pair.ISOLATED
                    + self.pair.SPECIAL + self.pair.PUBLIC)
            cut = name.split(".ndjson", 1)[0]
            if cut in cuts:
                if cut in self.pair.PUBLIC:
                    self.need_result(f"{cut}-witness.ndjson")
                self.closure(cut, groups.counts)
            elif cut.endswith("-edge-custody"):
                graph = cut.removesuffix("-edge-custody")
                suffix = (".ndjson.gz" if graph in self.pair.SPECIAL
                          else ".ndjson")
                result = self.need_result(graph + suffix)
                require(result["E"] == groups.counts["E"])
        elif mode == "physical":
            self.physical(path, groups)
        elif mode == "ordered":
            keys = self.ordered(path, groups)
        elif mode == "object_streams":
            keys = self.object_stream(path, groups)
        elif mode == "optional_streams":
            keys = self.optional(path, groups)
        else:
            raise Invalid()
        self.register(name)
        return entry("COMPLETE", groups.result(), keys)

    def attempt(self, name):
        self.results[name] = entry("INCOMPLETE")
        try:
            result = self.project(name)
            self.check()
            # Count encoded deltas up front. No partial keyed table is used.
            delta = len(encode(result)) - len(encode(self.results[name]))
            require(self.wire_used + delta <= self.budget.limits.wire)
            self.wire_used += delta
            self.keys_used += len(result["keys"])
            self.results[name] = result
        except INPUT_ERRORS:
            # The budget latches cutoff. No exception text reaches the wire.
            pass


def make_receipt(doc, order, projector):
    streams = {name: projector.results.get(name, entry("INCOMPLETE"))
               for name in order}
    pending = sorted(name for name, stream in streams.items()
                     if stream["status"] == "INCOMPLETE")
    raw = {name: projector.raw.get(name, {"status": "INCOMPLETE"})
           for name in order}
    pending_raw = any(row["status"] == "INCOMPLETE" for row in raw.values())
    return {"schema": SCHEMA, **doc, "streams": streams, "pending": pending,
            "raw": raw, "status": ("INCOMPLETE" if pending or pending_raw
                                  else "COMPLETE")}


def collect(doc, order, projector, checkpoint=None):
    def save():
        if checkpoint is not None:
            checkpoint(make_receipt(doc, order, projector))

    empty = len(encode(make_receipt(doc, order, projector))) + 1
    limit = projector.budget.limits.wire
    require(empty <= limit)
    projector.wire_used = empty
    try:
        projector.runtime(doc["identity"])
    except INPUT_ERRORS:
        # Runtime pins apply to the whole arm, not just the first stream.
        return make_receipt(doc, order, projector)
    for name in order:
        if projector.budget.cutoff:
            break
        try:
            result = projector.measure_raw(name)
            delta = len(encode(result)) - len(b'{"status":"INCOMPLETE"}')
            require(projector.wire_used + delta <= limit)
        except INPUT_ERRORS:
            continue
        projector.raw[name] = result
        projector.wire_used += delta
        save()
    if len(projector.raw) == len(order):
        # Owner inputs require arm-local validation. Stage results include
        # volatile fields handled by the existing pinned projection.
        for name in (STAGE, OWNERS, *order):
            if projector.budget.cutoff:
                break
            if name not in projector.results:
                projector.attempt(name)
                save()
    return make_receipt(doc, order, projector)


def receipt_bytes(receipt, budget):
    body = encode(receipt) + b"\n"
    require(len(body) <= budget.limits.wire)
    return body


def emit(path, body, *, checkpoint=False):
    directory(path.parent)
    # Stage only in private scratch. A kill can never leave partial bytes
    # at either receipt path or a temp file in the evidence directory.
    with TemporaryDirectory(dir=path.parent) as tmp:
        staged = Path(tmp) / OUT
        fd = os.open(staged, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(fd, "wb") as stream:
            stream.write(body)
        if checkpoint:
            os.replace(staged, path)
        else:
            os.link(staged, path)


class ArgumentParser(argparse.ArgumentParser):
    def error(self, _message):
        raise Invalid()


def cli(argv):
    parser = ArgumentParser(description=__doc__)
    for name in ("streams", "policy", "pair-spec", "identity", "output",
                 "checkpoint"):
        parser.add_argument(f"--{name}", type=Path, required=True)
    for name in ("accepted", "pair-dir", "scratch"):
        parser.add_argument(f"--{name}", type=Path)
    parser.add_argument("--seconds", type=int, required=True)
    args = parser.parse_args(argv)
    start = monotonic()
    require(0 <= args.seconds <= 25 * 60)
    root = directory(args.streams.absolute())
    output, checkpoint = args.output, args.checkpoint
    scratch = directory(args.scratch or output.parent)
    require(not scratch.is_relative_to(root))
    require(output.name == OUT and output != checkpoint)
    require(all(path.is_absolute() and path.parent == scratch
                and not os.path.lexists(path)
                for path in (output, checkpoint)))
    if sys.platform == "linux":
        soft, hard = resource.getrlimit(resource.RLIMIT_AS)
        cap = 4 * GIB if soft == resource.RLIM_INFINITY else min(soft, 4 * GIB)
        resource.setrlimit(resource.RLIMIT_AS, (cap, hard))
    budget = Budget(start + args.seconds, scratch, monotonic, Limits())
    previous = signal.signal(signal.SIGTERM, budget.stop)
    try:
        return run(args, root, budget)
    finally:
        signal.signal(signal.SIGTERM, previous)


def run(args, root, budget):
    pair_dir = (args.pair_dir or args.pair_spec.parent).absolute()
    spec, pair, obj, witness = load_sealed(pair_dir, args.pair_spec, budget)
    raw = small_bytes(args.policy)
    policy = decode(raw)
    order = check_policy(policy, spec)
    doc = binding(decode(small_bytes(args.identity)), sha256(raw).hexdigest())
    allowed = set(order) | policy["observed"].keys()
    require(all(p.name in allowed for p in root.iterdir()))
    accepted = None
    if args.accepted is not None:
        try:
            accepted = accepted_files(args.accepted, doc["identity"], spec,
                                      pair.canonical)
        except INPUT_ERRORS:
            # Receipt, owner and admitted-input projections remain pending.
            pass
    projector = Projector(root, budget, spec, policy["streams"],
                          (pair, obj, witness), accepted)

    def checkpoint(receipt):
        emit(args.checkpoint, receipt_bytes(receipt, budget), checkpoint=True)

    receipt = collect(doc, order, projector, checkpoint)
    body = receipt_bytes(receipt, budget)
    emit(args.checkpoint, body, checkpoint=True)
    emit(args.output, body)
    return 0


def main(argv=None):
    try:
        return cli(argv)
    except INPUT_ERRORS:
        print("repeat projector could not emit a checked receipt",
              file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())
