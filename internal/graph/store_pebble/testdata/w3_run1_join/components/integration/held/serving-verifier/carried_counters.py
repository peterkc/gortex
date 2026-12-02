"""R51 carried counters only; not a serving publication verifier.

Inputs must be independently qualified and staged from the trusted guest seal.
The private scan supplies V, primary rows, and endpoint receipt custody.
Published C values are observations only, never an input to recomputation.
"""

import base64
from collections import Counter
from collections.abc import Mapping
from dataclasses import dataclass
import gzip
import hashlib
import json
import math
from pathlib import Path
import re
import struct
import unicodedata


ARMS = {"PRODUCT": 1048576, "PRODUCT-1": 1}
PRIVATE = "post-restore-physical.ndjson.gz"
RELATIONS = "published-relations-physical.ndjson.gz"
TERMINAL = "publication-physical.ndjson.gz"
FILES = (PRIVATE, RELATIONS, TERMINAL, "census.ndjson",
         "parse-receipts.ndjson", "stage-results.ndjson")
LABELS = ("revisions", "external import endpoints",
          "go dataflow source endpoints")
GO_KEYWORDS = frozenset("""break default func interface select case defer go
map struct chan else goto package switch const fallthrough if range type
continue for import return var""".split())


class Stop(ValueError):
    pass


def require(ok, reason):
    if not ok:
        raise Stop(reason)


def unique_pairs(items):
    result = {}
    for key, value in items:
        require(key not in result, "duplicate JSON member")
        result[key] = value
    return result


def invalid_json_constant(_):
    raise Stop("nonfinite JSON constant")


def json_rows(path):
    opener = gzip.open if path.suffix == ".gz" else open
    with opener(path, "rb") as stream:
        for line in stream:
            require(line.endswith(b"\n"), f"truncated row: {path.name}")
            yield json.loads(line, object_pairs_hook=unique_pairs,
                             parse_constant=invalid_json_constant)


def physical(path):
    previous = b""
    for row in json_rows(path):
        require(type(row) is list and len(row) == 2, "physical row shape")
        key, value = row
        require(type(key) is str and re.fullmatch(r"(?:[0-9a-f]{2})+", key),
                "noncanonical physical key")
        key = bytes.fromhex(key)
        require(key > previous, "duplicate or unordered physical key")
        previous = key
        if value is not None:
            require(type(value) is str, "physical value shape")
            decoded = base64.b64decode(value, validate=True)
            require(base64.b64encode(decoded).decode() == value,
                    "noncanonical physical value")
            value = decoded
        yield key, value


def key_strings(prefix, *fields):
    return prefix + b"".join(field.replace(b"\0", b"\0\xff") + b"\0\0"
                             for field in fields)


def key_string(raw):
    field = bytearray()
    pos = 0
    while pos < len(raw):
        ch = raw[pos]
        pos += 1
        if ch == 0:
            require(pos < len(raw), "key string terminator")
            escape = raw[pos]
            pos += 1
            if escape == 0:
                return bytes(field), raw[pos:]
            require(escape == 255, "key string escape")
        field.append(ch)
    raise Stop("key string terminator")


def count_key(label):
    return key_strings(b"C", label.encode())


def count(raw):
    require(type(raw) is bytes and len(raw) == 8, "counter width")
    value = int.from_bytes(raw, "big")
    require(value < 1 << 63, "counter overflow")
    return value


class Cursor:
    """Light record cursor for the pinned 0x31/0x32 envelope."""

    def __init__(self, raw):
        self.raw = raw
        self.pos = 0

    def take(self, width):
        require(self.pos + width <= len(self.raw), "truncated record")
        start = self.pos
        self.pos += width
        return self.raw[start:self.pos]

    def integer(self):
        result = self.uint()
        return -(result >> 1) - 1 if result & 1 else result >> 1

    def uint(self):
        result = 0
        for shift in range(0, 70, 7):
            byte = self.take(1)[0]
            require(shift < 63 or byte <= 1, "overflowing varint")
            result |= (byte & 127) << shift
            if byte < 128:
                require(shift == 0 or byte != 0, "noncanonical varint")
                return result
        raise Stop("overflowing varint")

    def string(self):
        return self.take(self.uint())

    def boolean(self):
        value = self.take(1)[0]
        require(value in (0, 1), "invalid record boolean")
        return bool(value)

    def finish(self):
        require(self.pos == len(self.raw), "trailing record bytes")


@dataclass(frozen=True, slots=True)
class Edge:
    source: bytes
    target: bytes
    kind: bytes
    file: bytes
    line: int
    origin: bytes
    meta: bytes | None

    @property
    def line_key(self):
        return (self.line + (1 << 63)).to_bytes(8, "big")

    @property
    def pending_key(self):
        return key_strings(b"E\x01", self.source, self.kind, self.target,
                           self.file) + self.line_key

    @property
    def published_prefix(self):
        return key_strings(b"E\x01", self.source) + self.line_key


def read_edge(raw):
    require(type(raw) is bytes, "missing primary E value")
    c = Cursor(raw)
    require(c.take(1) == b"2", "edge format")
    source, target, kind, file = (c.string() for _ in range(4))
    line = c.integer()
    require(math.isfinite(struct.unpack("<d", c.take(8))[0]),
            "nonfinite edge confidence")
    c.string()  # confidence label
    origin = c.string()
    c.string()  # tier
    c.boolean()
    for _ in range(4):
        c.string()  # context, return usage, via, alias
    c.boolean()
    c.boolean()
    meta = c.string() if c.boolean() else None
    c.finish()
    require(source and target and kind, "empty edge identity")
    return Edge(source, target, kind, file, line, origin, meta)


def read_node_id(raw):
    require(type(raw) is bytes, "missing primary N value")
    c = Cursor(raw)
    require(c.take(1) == b"1", "node format")
    id_, kind = c.string(), c.string()
    for _ in range(3):
        c.string()
    for _ in range(4):
        c.integer()
    for _ in range(5):
        c.string()
    origin = c.string()
    stub = c.boolean()
    c.string()  # timestamp; not part of this proof
    if c.boolean():
        c.string()  # metadata; not part of this proof
    c.finish()
    require(id_ and kind != b"builtin" and not (stub and origin),
            "invalid Relations node identity")
    return id_


def recorder_identity(key):
    require(key.startswith(b"E\x01"), "invalid recorder identity")
    tail = key[2:]
    fields = []
    for _ in range(4):
        field, tail = key_string(tail)
        fields.append(field)
    require(len(tail) == 8, "invalid recorder line")
    return (*fields, tail)


def unresolved(id_):
    if id_.startswith(b"unresolved::"):
        return id_[len(b"unresolved::"):]
    return id_.partition(b"::unresolved::")[2]


def builtin(id_):
    parts = id_.split(b"::", 2)
    # StubKind gives precedence to the unprefixed closed set of categories.
    kinds = {b"builtin", b"stdlib", b"external_call", b"module"}
    if len(parts) >= 2 and parts[0] in kinds:
        return parts[0] == b"builtin"
    return len(parts) == 3 and parts[1] == b"builtin"


def proxy(id_):
    return id_.startswith(b"remote:") and b"~" in id_[7:]


def go_identifier(raw):
    # Go 1.27.3 unicode/tables.go uses 17.0.0. Do not silently use a
    # different Unicode table for token.IsIdentifier.
    require(unicodedata.unidata_version == "17.0.0" or raw.isascii(),
            "Go Unicode 17 identifier codec unavailable")
    try:
        name = raw.decode("utf-8")
    except UnicodeError:
        return False
    return bool(name and name not in GO_KEYWORDS and all(
        ch == "_" or unicodedata.category(ch).startswith("L") or
        (i > 0 and unicodedata.category(ch) == "Nd")
        for i, ch in enumerate(name)))


def go_bare_source(id_):
    name = unresolved(id_).removeprefix(b"*.")
    return (id_ != b"unresolved::_" and go_identifier(name) and
            id_ in (b"unresolved::" + name, b"unresolved::*." + name))


def flat_string_metadata(raw):
    # Direct codegen producers write a string-only v1 map. Unknown layouts
    # are a STOP, not a guessed external classification.
    require(type(raw) is bytes, "missing direct-codegen metadata")
    c = Cursor(raw)
    require(c.take(2) == b"\0\x01", "direct-codegen metadata version")
    result = {}
    previous = None
    for _ in range(c.uint()):
        key = c.string()
        require(previous is None or key > previous, "metadata key order")
        previous = key
        require(c.take(1) == b"\x02", "unproved direct-codegen meta type")
        result[key] = c.string()
    c.finish()
    return result


def codegen_direct(edge):
    if edge.kind != b"generated_by" or edge.line != 0:
        return False
    meta = flat_string_metadata(edge.meta)
    tool = meta.get(b"tool")
    if tool is None:
        return False
    if b"source" in meta:
        if edge.source != edge.file or edge.origin != b"ast_resolved":
            return False
        source = meta[b"source"]
        target = (b"external::generator-source:" + source if source else
                  b"external::generator-tool:" + tool if tool else
                  b"external::generator-unknown")
    else:
        if not tool or not (edge.origin == b"ast_resolved" or
                            (edge.origin == b"ast_inferred" and
                             tool == b"lombok")):
            return False
        target = b"external::generator-tool:" + tool
    return edge.target == target


def external_proved(edge, digest, evidence, extractor):
    key = edge.pending_key
    direct = evidence.get(b"gq~p" + key)
    if direct == digest and ((edge.target == b"external::error" and
                              edge.kind in (b"returns", b"throws")) or
                             codegen_direct(edge)):
        return True
    moved = evidence.get(b"gq~m" + key)
    if moved is None:
        return False
    spec, saved = key_string(moved)
    require(saved == digest and spec and b"\0" not in spec and
            edge.target == b"external::" + spec, "external move evidence")
    raw = evidence.get(b"gZ" + key)
    require(type(raw) is bytes, "missing external recorder")
    source, kind, target, file, line_key = recorder_identity(raw)
    require((source, kind, file, line_key) ==
            (edge.source, edge.kind, edge.file, edge.line_key),
            "foreign external recording site")
    lang = evidence.get(b"gq~r" + raw)
    require(type(lang) is bytes and lang and lang == extractor,
            "missing or foreign external raw extractor evidence")
    name = unresolved(target)
    if name.startswith(b"extern::"):
        original = name[len(b"extern::"):]
        return original == spec and b"::" not in original
    if name.startswith(b"pyrel::"):
        return edge.kind == b"imports" and name[len(b"pyrel::"):] == spec
    if name.startswith(b"import::"):
        original = name[len(b"import::"):]
        return bool(original and (original == spec or lang in
                                 (b"typescript", b"javascript")))
    return False


def go_source_proved(edge, digest, evidence, extractor):
    if (extractor != b"go" or not edge.file or edge.line <= 0 or
            (edge.kind, edge.origin) not in
            ((b"arg_of", b"ast_inferred"),
             (b"value_flow", b"ast_resolved"))):
        return False
    bare = go_bare_source(edge.source)
    if edge.kind == b"arg_of" and bare:
        return True  # original argument rule needs no recorder proof
    prefix = b"unresolved::extern::"
    if edge.source.startswith(prefix):
        path, separator, name = edge.source[len(prefix):].rpartition(b"::")
        shape = bool(path and separator and go_identifier(name))
    else:
        shape = edge.kind == b"value_flow" and bare
    if not shape:
        return False
    # Proof format=1; GoDataflowSource is the 24th proof code. Empty
    # detour source means the blob is exactly the two bytes plus digest.
    return evidence.get(b"gZ" + edge.pending_key) == b"\x01\x18" + digest


def extractors(census_path, receipts_path):
    census, = json_rows(census_path)
    by_path, origins = census["by_path"], census["origins"]
    require(type(by_path) is dict and type(origins) is dict and
            type(census["admitted"]) is int and
            len(by_path) == census["admitted"] and
            all(type(k) is str and k and type(v) is str and v
                for k, v in by_path.items()), "incomplete extractor census")
    by_id = census["by_id"]
    require(type(by_id) is dict and all(type(v) is int for v in by_id.values())
            and by_id == dict(Counter(by_path.values())) and
            set(by_path) <= set(origins.values()), "extractor census tally")
    receipts = {}
    for receipt in json_rows(receipts_path):
        path = receipt["input"]["Path"]
        base = receipt["base"]
        lang = base["EffectiveLanguage"]
        require(path not in receipts and path in by_path and
                base["File"]["FilePath"] == path and lang == by_path[path],
                "missing/foreign/duplicate parse receipt attribution")
        receipts[path] = lang
    require(receipts == by_path, "missing parse receipt attribution")
    # origins also includes checked skips with no admitted receipt. Product
    # uses the exact saved graph-path mapping rather than guessing by suffix.
    require(all(type(k) is str and k and type(v) is str and v
                for k, v in origins.items()) and
            len(set(origins.values())) == len(origins), "bad origin map")
    for graph_path, literal in origins.items():
        require(unicodedata.unidata_version == "17.0.0" or literal.isascii(),
                "exact NFC 17 path codec unavailable")
        require(graph_path == unicodedata.normalize("NFC", literal),
                "foreign graph path attribution")
    return {key.encode(): receipts[path].encode() for key, path in
            origins.items() if path in receipts}


def private_inputs(path):
    nodes, edges, evidence = {}, {}, {}
    revisions = 0  # missing exact V means zero only after full scan
    for key, raw in physical(path):
        if key.startswith(b"N"):
            id_ = read_node_id(raw)
            require(key == key_strings(b"N", id_) and not proxy(id_),
                    "private node identity mismatch")
            nodes[id_] = hashlib.sha256(raw).digest()
        elif key.startswith(b"E\x01"):
            edge = read_edge(raw)
            require(key == edge.pending_key, "private E1 identity mismatch")
            edges[key] = (edge, hashlib.sha256(raw).digest())
        elif key == b"V":
            revisions = count(raw)
            require(revisions > 0, "private V zero must be absent")
        elif key.startswith(b"V"):
            raise Stop("foreign private V key")
        elif key.startswith((b"gZ", b"gq~p", b"gq~r", b"gq~m")):
            require(type(raw) is bytes and raw, "missing custody bytes")
            evidence[key] = raw
    return nodes, edges, evidence, revisions


def expected_counts(nodes, edges, evidence, extractor_by_file, revisions):
    counts = dict.fromkeys(LABELS, 0)
    counts["revisions"] = revisions
    for edge, digest in edges.values():
        require(not proxy(edge.source) and not proxy(edge.target),
                "proxy Relations endpoint")
        if not builtin(edge.source) and edge.source not in nodes:
            require(go_source_proved(edge, digest, evidence,
                                     extractor_by_file.get(edge.file)),
                    "unproved node-free Go dataflow source")
            counts["go dataflow source endpoints"] += 1
        if (builtin(edge.target) or edge.target in nodes or
                unresolved(edge.target)):
            continue
        require(edge.target.startswith(b"external::") and
                edge.target != b"external::" and b"\0" not in edge.target,
                "unproved dangling Relations target")
        require(external_proved(edge, digest, evidence,
                                extractor_by_file.get(edge.file)),
                "unproved external import endpoint")
        counts["external import endpoints"] += 1
    return counts


def observe(path, expected, *, relations=None):
    """Compare the three exact C keys; at Relations join private N/E1 values.

    E1 prefix is checked, NOT its unavailable BLAKE3 tie-breaker.
    This is only a carried-counter primitive, even if every check succeeds.
    """
    observed = {}
    counts = {count_key(label): label for label in LABELS}
    if relations is not None:
        nodes, edges = relations
        seen_nodes, seen_edges = set(), set()
    for key, raw in physical(path):
        if key in counts:
            observed[counts[key]] = count(raw)
        elif key.startswith(tuple(counts)):
            raise Stop("foreign carried counter key suffix")
        elif relations is not None and key.startswith(b"N"):
            id_ = read_node_id(raw)
            require(key == key_strings(b"N", id_) and
                    id_ not in seen_nodes and nodes.get(id_) ==
                    hashlib.sha256(raw).digest(), "foreign Relations N")
            seen_nodes.add(id_)
        elif relations is not None and key.startswith(b"E\x01"):
            edge = read_edge(raw)
            pending = edge.pending_key
            require(key[:-16] == edge.published_prefix and
                    pending not in seen_edges and pending in edges and
                    edges[pending][1] == hashlib.sha256(raw).digest(),
                    "foreign or duplicate Relations E1 primary")
            seen_edges.add(pending)
    if relations is not None:
        require(seen_nodes == nodes.keys() and seen_edges == edges.keys(),
                "missing Relations primary")
    expected_present = {label: value for label, value in expected.items()
                        if label == "revisions" or value != 0}
    require(observed == expected_present,
            f"{path.name}: carried counters differ from independent inputs: "
            f"expected={expected_present!r}, observed={observed!r}")


def verify_files(arm, path, seal: Mapping[str, tuple[str, int]]):
    require(arm in ARMS and path.name == arm and path.is_absolute() and
            path.resolve(strict=True) == path, "wrong staged arm path")
    for name in FILES:
        file = path / name
        record = seal.get(f"{arm}/{name}")
        require(type(record) is tuple and len(record) == 2,
                f"missing sealed input: {arm}/{name}")
        digest, size = record
        require(type(digest) is str and re.fullmatch("[a-f0-9]{64}", digest)
                and type(size) is int and size >= 0,
                f"malformed seal record: {arm}/{name}")
        require(file.is_file() and file.resolve(strict=True) == file and
                file.stat().st_size == size,
                f"missing, aliased or wrong-size input: {arm}/{name}")
        with file.open("rb") as stream:
            observed = hashlib.file_digest(stream, "sha256").hexdigest()
            require(observed == digest,
                    f"wrong sealed input digest: {arm}/{name}")


def check_carried_counts(arm, staged_arm_dir, *, seal):
    """No serving credit: caller must already qualify complete arm custody.

    seal keys are scope-relative arm/file paths; values are (SHA256, size).
    """
    path = Path(staged_arm_dir)
    verify_files(arm, path, seal)
    thresholds = [row["spill_threshold"] for row in
                  json_rows(path / "stage-results.ndjson")]
    require(thresholds and all(type(n) is int and n == ARMS[arm]
                               for n in thresholds), "foreign spill arm")
    langs = extractors(path / "census.ndjson", path / "parse-receipts.ndjson")
    nodes, edges, evidence, revisions = private_inputs(path / PRIVATE)
    expected = expected_counts(nodes, edges, evidence, langs, revisions)
    observe(path / RELATIONS, expected, relations=(nodes, edges))
    observe(path / TERMINAL, expected)
    verify_files(arm, path, seal)
    return {"status": "carried-counters-only", "arm": arm,
            "counts": expected, "private_nodes": len(nodes),
            "private_edges": len(edges),
            "private_attribution_rows": len(langs),
            "inputs": {name: {"sha256": seal[f"{arm}/{name}"][0],
                              "size": seal[f"{arm}/{name}"][1]}
                       for name in FILES}, "serving_credit": False}


def verify_serving(arm, staged_arm_dir):
    """Mandatory publication callback: never promote a partial proof."""
    raise Stop(f"{arm}: full serving STOP: exact BLAKE3 E1/E2/E3/E4/E5 "
               "identity and pointer codec unavailable; no serving credit")
