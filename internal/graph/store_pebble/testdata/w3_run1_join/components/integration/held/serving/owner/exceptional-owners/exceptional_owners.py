"""Fixture-only R51 exceptional ownership from sealed Product evidence.

The caller qualifies the immutable seal, completed arm, producer, and Full
Profile. This module does not read published physical E1/E3 or write files.
"""

import base64
from collections import Counter
from collections.abc import Iterator, Mapping
from dataclasses import dataclass
import gzip
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import unicodedata
import zlib

from carried_counters import (
    ARMS,
    PRIVATE,
    Cursor,
    Edge,
    Stop,
    builtin,
    go_bare_source,
    go_source_proved,
    invalid_json_constant,
    key_string,
    proxy,
    read_edge,
    recorder_identity,
    require,
    unique_pairs,
)


SOURCE_OID = "c6cf37e113fcbce1e96c6afe3a5cc7175bbbe773"
CODEC_SHA256 = (
    "c348f508e0701986917feb2810094c9391602ed49f00c5d1885e71d4bf4c8570"
)
RELATIONS, TERMINAL = "published-relations", "publication"
CUSTODY = "post-restore-edge-custody.ndjson.gz"
INPUTS = (f"{RELATIONS}.ndjson", f"{TERMINAL}.ndjson", PRIVATE, CUSTODY,
          "census.ndjson", "parse-receipts.ndjson", "stage-results.ndjson")
MAX_LINE = 64 << 20
HEX_SHA = re.compile(r"[0-9a-f]{64}")
DECODER = json.JSONDecoder(object_pairs_hook=unique_pairs,
                           parse_constant=invalid_json_constant)
GO_FUNCS = frozenset(b"""append cap clear close complex copy delete imag len
    make max min new panic print println real recover""".split())
GO_TYPES = frozenset(b"""any bool byte comparable complex64 complex128 error
    float32 float64 int int8 int16 int32 int64 rune string uint uint8 uint16
    uint32 uint64 uintptr""".split())
Seal = Mapping[str, tuple[str, int]]


class _SealedReader:
    """Hash the actual compressed or plain bytes read, not a reopened path."""

    def __init__(self, raw, size: int):
        self.raw = raw
        self.size = size
        self.count = 0
        self.hash = hashlib.sha256()

    def read(self, n: int) -> bytes:
        data = self.raw.read(min(n, self.size - self.count + 1))
        self.count += len(data)
        require(self.count <= self.size, "input grew while reading")
        self.hash.update(data)
        return data


def _lines(path: Path, seal: Seal) -> Iterator[str]:
    name = f"{path.parent.name}/{path.name}"
    record = seal.get(name)
    require(type(record) is tuple and len(record) == 2,
            f"missing sealed input: {name}")
    digest, size = record
    require(type(digest) is str and HEX_SHA.fullmatch(digest) and
            type(size) is int and size >= 0, f"malformed seal: {name}")
    try:
        require(path.resolve(strict=True) == path and path.is_file(),
                f"aliased or non-regular input: {name}")
        with path.open("rb") as raw:
            st = os.fstat(raw.fileno())
            require(stat.S_ISREG(st.st_mode) and st.st_size == size,
                    f"sealed input type or size differs: {name}")
            if path.suffix == ".gz":
                reader = _SealedReader(raw, size)
                with gzip.GzipFile(fileobj=reader, mode="rb") as zipped:
                    yield from _text_lines(zipped)
                count, observed = reader.count, reader.hash.hexdigest()
            else:
                h = hashlib.sha256()
                count = 0
                for line in _text_lines(raw, h):
                    yield line
                count, observed = raw.tell(), h.hexdigest()
            require((count, observed) == (size, digest),
                    f"sealed input bytes differ: {name}")
    except (EOFError, OSError, UnicodeError, zlib.error) as exc:
        raise Stop(f"bad sealed input: {name}") from exc


def _text_lines(stream, digest=None) -> Iterator[str]:
    while raw := stream.readline(MAX_LINE + 1):
        require(len(raw) <= MAX_LINE and raw.endswith(b"\n"),
                "over-limit or unterminated receipt line")
        if digest is not None:
            digest.update(raw)
        yield raw.decode("utf-8")


def _rows(path: Path, seal: Seal) -> Iterator[object]:
    for line in _lines(path, seal):
        yield DECODER.decode(line)


def _token(text: str, start: int) -> tuple[object, str, int]:
    while start < len(text) and text[start] in " \t\r\n":
        start += 1
    obj, end = DECODER.raw_decode(text, start)
    return obj, text[start:end], end


def _separator(text: str, start: int, want: str) -> int:
    while start < len(text) and text[start] in " \t\r\n":
        start += 1
    require(start < len(text) and text[start] == want, "receipt row shape")
    return start + 1


def _triple(line: str) -> tuple[object, object, object, str]:
    tag, _, end = _token(line, _separator(line, 0, "["))
    key, _, end = _token(line, _separator(line, end, ","))
    body, raw, end = _token(line, _separator(line, end, ","))
    require(not line[_separator(line, end, "]"):].strip(),
            "foreign logical row suffix")
    return tag, key, body, raw


def _need_map(value: object) -> dict:
    require(type(value) is dict, "expected receipt object")
    return value


def _string(value: object) -> bytes:
    require(type(value) is str, "expected receipt string")
    return value.encode("utf-8")


def _identity(key: object) -> tuple[bytes, bytes, bytes, bytes, int]:
    require(type(key) is list and len(key) == 5 and type(key[4]) is int
            and -(1 << 63) <= key[4] < 1 << 63, "invalid edge identity")
    source, kind, target, file = map(_string, key[:4])
    require(source and kind and target and not proxy(source) and
            not proxy(target), "empty or proxy edge identity")
    return source, kind, target, file, key[4]


def _json_edge(body: object) -> Edge:
    v = _need_map(body)
    identity = [v.get(k) for k in ("from", "kind", "to", "file_path", "line")]
    source, kind, target, file, line = _identity(identity)
    return Edge(source, target, kind, file, line,
                _string(v.get("origin", "")), None)


def _edge_site(e: Edge) -> tuple:
    return e.source, e.kind, e.target, e.file, e.line


def _logical_edge(key: object, body: object) -> Edge:
    edge = _json_edge(body)
    bits = body.get("confidence_bits")
    require(_edge_site(edge) == _identity(key) and type(bits) is int and
            0 <= bits < 1 << 64 and ((bits >> 52) & 0x7ff) != 0x7ff and
            "meta" in body and (body["meta"] is None or
                                type(body["meta"]) is dict),
            "logical edge key/body or value differs")
    return edge


def _fixture_path(path: bytes) -> bool:
    # Product guest is Unix; Go filepath.ToSlash leaves backslashes alone.
    return path.startswith(b"testdata/") or b"/testdata/" in path


@dataclass(frozen=True, slots=True)
class RecordingFile:
    kind: bytes
    repo: bytes


def _recording_file(node: dict, id_: bytes) -> RecordingFile | None:
    if (node.get("file_path") != id_.decode() or
            node.get("language") != "go"):
        return None
    kind = _string(node.get("kind"))
    if kind == b"fixture":
        if not (_fixture_path(id_) and type(node.get("meta")) is dict and
                node["meta"].get("fixture") is True):
            return None
    elif kind != b"file":
        return None
    return RecordingFile(kind, _string(node.get("repo_prefix", "")))


def _node_census(path: Path, seal: Seal):
    nodes, files = set(), {}
    for line in _lines(path, seal):
        tag, key, body, _ = _triple(line)
        require(tag in ("N", "E"), "foreign logical row family")
        if tag != "N":
            continue
        id_ = _string(key)
        node = _need_map(body)
        require(id_ and _string(node.get("id")) == id_ and
                _string(node.get("kind")) not in (b"", b"builtin") and
                not (node.get("stub") and node.get("origin")) and
                not builtin(id_) and not proxy(id_) and id_ not in nodes,
                "duplicate or foreign logical node")
        nodes.add(id_)
        file = _recording_file(node, id_)
        if file is not None:
            files[id_] = file
    return nodes, files


@dataclass(frozen=True, slots=True)
class Candidate:
    edge: Edge
    digest: str
    file: RecordingFile


def _candidates(
    path: Path, seal: Seal, nodes: set[bytes],
    files: Mapping[bytes, RecordingFile],
) -> dict[bytes, Candidate]:
    found = {}
    for line in _lines(path, seal):
        tag, key, body, raw = _triple(line)
        if tag != "E":
            continue
        edge = _logical_edge(key, body)
        if edge.source in nodes and not builtin(edge.source):
            continue
        file = files.get(edge.file)
        require(file is not None, "missing logical Go recording file")
        ident = edge.pending_key
        require(ident not in found, "duplicate exceptional logical edge")
        sha = hashlib.sha256(raw.encode("utf-8")).hexdigest()
        found[ident] = Candidate(edge, sha, file)
    return found


def _native_file(raw: bytes, path: bytes, expected: RecordingFile):
    c = Cursor(raw)
    require(c.take(1) == b"1", "private recording node format")
    id_, kind, _, _, file = (c.string() for _ in range(5))
    for _ in range(4):
        c.integer()
    language, repo = c.string(), c.string()
    for _ in range(3):
        c.string()
    origin, stub = c.string(), c.boolean()
    c.string()  # timestamp
    meta = c.string() if c.boolean() else None
    c.finish()
    require(id_ == file == path and language == b"go" and
            RecordingFile(kind, repo) == expected and not (origin and stub),
            "foreign private Go recording file")
    if kind == b"fixture":
        require(meta is not None and _fixture_path(path) and
                _fixture_marker(meta), "unproved private fixture marker")


def _fixture_marker(meta: bytes) -> bool:
    # The pin's fixture classifier adds one typed bool to the existing map.
    # Parse via the native field shapes needed to reach the marker. A layout
    # outside this fixture helper's supported codec is a STOP, not fallback.
    c = Cursor(meta)
    require(c.take(2) == b"\0\1", "unsupported native fixture metadata")
    previous, got = None, False
    for _ in range(c.uint()):
        key = c.string()
        require(previous is None or key > previous, "fixture metadata order")
        previous = key
        tag = c.take(1)[0]
        if key == b"fixture":
            require(tag == 3, "fixture marker is not a typed boolean")
            got = c.boolean()
            continue
        if tag == 1:
            continue
        if tag in (2, 11, 14):
            c.string()
        elif tag == 3:
            c.boolean()
        elif tag in (4, 5, 12):
            c.uint()
        elif tag == 6:
            c.take(8)
        else:
            raise Stop("unsupported fixture metadata companion; need "
                       "post-restore logical N joined to this native N")
    c.finish()
    return got


def _b64(value: object) -> bytes:
    require(type(value) is str, "missing native receipt bytes")
    encoded = value.encode("ascii")
    raw = base64.b64decode(encoded, validate=True)
    require(base64.b64encode(raw) == encoded, "noncanonical native bytes")
    return raw


def _pending(
    path: Path, seal: Seal, candidates: Mapping[bytes, Candidate],
    nodes: set[bytes],
) -> tuple[dict[bytes, bytes], dict[bytes, bytes]]:
    files = {c.edge.file: c.file for c in candidates.values()}
    absent = {c.edge.source for c in candidates.values()}
    saved, recorders, seen_files = {}, {}, set()
    previous = b""
    for row in _rows(path, seal):
        require(type(row) is list and len(row) == 2 and type(row[0]) is str
                and re.fullmatch(r"(?:[a-f0-9]{2})+", row[0]),
                "malformed private physical row")
        key = bytes.fromhex(row[0])
        require(key > previous, "duplicate or unordered private physical key")
        previous = key
        if key.startswith(b"E\x01"):
            source, *_ = recorder_identity(key)
            if source not in nodes or builtin(source):
                # The supported runs use FullProfile. A pending exceptional
                # edge cannot silently disappear from the Relations cut.
                require(key in candidates, "pending exceptional edge missing "
                        "from Relations")
                raw = _b64(row[1])
                edge = read_edge(raw)
                want = candidates[key].edge
                require(edge.pending_key == key and edge.origin == want.origin,
                        "foreign pending exceptional edge")
                saved[key] = hashlib.sha256(raw).digest()
        elif key.startswith(b"N"):
            id_, tail = key_string(key[1:])
            require(not tail and id_ not in absent,
                    "invalid private node key or source is not node-free")
            if id_ in files:
                _native_file(_b64(row[1]), id_, files[id_])
                seen_files.add(id_)
        elif key.startswith(b"gZ") and key[2:] in candidates:
            recorders[key[2:]] = _b64(row[1])
    require(saved.keys() == candidates.keys(), "missing pending edge")
    require(seen_files == files.keys(), "missing private Go recording file")
    return saved, recorders


def _observer_custody(path: Path, seal: Seal,
                      candidates: Mapping[bytes, Candidate],
                      saved: Mapping[bytes, bytes],
                      recorders: Mapping[bytes, bytes], nodes: set[bytes]):
    seen = set()
    for line in _lines(path, seal):
        tag, ident, body, raw = _triple(line)
        require(tag == "E", "foreign pending custody row family")
        source, kind, target, file, n = _identity(ident)
        key = Edge(source, target, kind, file, n, b"", None).pending_key
        if key not in candidates:
            require(source in nodes and not builtin(source),
                    "foreign pending exceptional custody edge")
            continue
        require(key not in seen, "duplicate pending custody edge")
        seen.add(key)
        body = _need_map(body)
        require(set(body) == {"edge", "sha256", "raw_key", "proof_code",
                              "proof_source", "recorder_bytes"},
                "malformed pending custody fields")
        # Go emits a map here. Locate its exact nested E token, not a
        # description reconstructed from the key, or normalized JSON.
        require(raw.startswith('{"edge":'), "noncanonical custody body")
        value, edge_token, _ = _token(raw, len('{"edge":'))
        live = _logical_edge(ident, value)
        want = candidates[key]
        require(live.origin == want.edge.origin and
                hashlib.sha256(edge_token.encode()).hexdigest() == want.digest,
                "published exceptional body differs from pending evidence")
        require(body["sha256"] == saved[key].hex(), "pending wire SHA differs")
        recorder = recorders.get(key)
        observation = body["recorder_bytes"]
        if observation is not None:
            observation = _b64(observation)
        require(observation == recorder, "foreign pending recorder bytes")
        _check_recorder(body, recorder, saved[key])
    require(seen == candidates.keys(), "missing pending edge custody")


def _check_recorder(body: dict, recorder: bytes | None, sha: bytes):
    code, source, raw_key = (body[k] for k in ("proof_code", "proof_source",
                                               "raw_key"))
    require(type(code) is int, "invalid pending proof code")
    source = _string(source)
    if recorder is None:
        require(code == 0 and not source and raw_key is None,
                "unbacked pending proof assertion")
    elif recorder.startswith(b"E\x01"):
        fields = recorder_identity(recorder)
        expected = (*fields[:4], int.from_bytes(fields[4], "big") - (1 << 63))
        require(code == 0 and not source and _identity(raw_key) == expected,
                "foreign raw pending recorder")
    else:
        require(1 <= code <= 25 and raw_key is None and
                (not source or code == 24) and len(recorder) >= 34 and
                recorder[:2] == bytes((1, code)) and recorder[34:] == source,
                "malformed pending proof")
        # Exceptional dataflow requires no detour. This fixture cannot
        # qualify a nonempty proof source on a retained exceptional row.
        require(not source and recorder[2:34] == sha,
                "stale or detoured pending proof digest")


def _bare_arg(e: Edge) -> bool:
    return (e.kind == b"arg_of" and e.origin == b"ast_inferred" and
            e.line > 0 and go_bare_source(e.source))


def _go_admission(root: Path, seal: Seal,
                  candidates: Mapping[bytes, Candidate]) -> set[tuple]:
    census, = _rows(root / "census.ndjson", seal)
    census = _need_map(census)
    paths = _need_map(census.get("by_path"))
    origins = _need_map(census.get("origins"))
    by_id = _need_map(census.get("by_id"))
    require(type(census.get("admitted")) is int and
            len(paths) == census["admitted"] and
            all(_string(k) and _string(v) for k, v in paths.items()) and
            all(type(v) is int for v in by_id.values()) and
            dict(Counter(paths.values())) == by_id,
            "incomplete extractor census")
    literals = set()
    for graph_path, literal in origins.items():
        require(_string(graph_path) and _string(literal) and
                literal not in literals, "invalid census origin")
        require(literal.isascii() or unicodedata.unidata_version == "17.0.0",
                "exact NFC 17 path codec unavailable")
        require(unicodedata.normalize("NFC", literal) == graph_path,
                "foreign graph path attribution")
        literals.add(literal)
    require(paths.keys() <= literals, "missing graph path attribution")
    files = {c.edge.file.decode() for c in candidates.values()}
    literal_to_graph = {origins.get(path): path for path in files}
    require(all(paths.get(origins.get(path)) == "go" for path in files),
            "missing or foreign Go census attribution")

    # Bare ArgOf has no native producer proof. Its source/kind/site must
    # appear in its own admitted Go parse receipt. Target can be lifted.
    needed = {(c.edge.source, c.edge.file, c.edge.line)
              for c in candidates.values() if _bare_arg(c.edge)}
    recorded, seen = set(), set()
    for receipt in _rows(root / "parse-receipts.ndjson", seal):
        receipt = _need_map(receipt)
        input_ = _need_map(receipt.get("input"))
        base = _need_map(receipt.get("base"))
        file = _need_map(base.get("File"))
        literal = input_.get("Path")
        require(_string(literal) and literal in paths and literal not in seen
                and file.get("FilePath") == literal and
                base.get("EffectiveLanguage") == paths[literal],
                "foreign or duplicate parse receipt attribution")
        seen.add(literal)
        graph_path = literal_to_graph.get(literal)
        if graph_path is None:
            continue
        edges = base.get("Edges")
        require(edges is None or type(edges) is list, "parse receipt edges")
        for value in edges or ():
            v = _need_map(value)
            if v.get("kind") != "arg_of":
                continue
            edge = _json_edge(v)
            site = (edge.source, graph_path.encode(), edge.line)
            if (site in needed and edge.file == literal.encode() and
                    _bare_arg(edge)):
                recorded.add(site)
    require(seen == paths.keys(), "missing parse receipt attribution")
    return recorded


def _builtin_role(edge: Edge, file: RecordingFile) -> bool:
    prefix = file.repo + b"::" if file.repo else b""
    head = prefix + b"builtin::go::"
    if (edge.line <= 0 or edge.kind not in
            (b"arg_of", b"value_flow", b"returns_to") or
            not edge.source.startswith(head)):
        return False
    tail = edge.source[len(head):]
    return tail in GO_FUNCS or (tail.startswith(b"type::") and
                                tail[6:] in GO_TYPES)


def _render(candidates: Mapping[bytes, Candidate],
            saved: Mapping[bytes, bytes], recorders: Mapping[bytes, bytes],
            args: set[tuple]) -> bytes:
    rows, seen = [], set()
    for key, c in sorted(candidates.items()):
        edge, sha = c.edge, saved[key]
        recorder = recorders.get(key)
        if builtin(edge.source):
            require(_builtin_role(edge, c.file), "foreign Go builtin role or "
                    "recording repository")
            require(recorder == b"\x01\x17" + sha,
                    "missing same-site Go builtin source producer proof")
            kind = "go-builtin"
        else:
            if _bare_arg(edge):
                require((edge.source, edge.file, edge.line) in args,
                        "bare Go argument has no admitted source/site")
            else:
                evidence = {} if recorder is None else {b"gZ" + key: recorder}
                require(go_source_proved(edge, sha, evidence, b"go"),
                        "missing native Go dataflow source producer proof")
            kind = "go-node-free"
        require(c.digest not in seen, "duplicate exceptional logical digest")
        seen.add(c.digest)
        row = ["owner", c.digest, kind, edge.file.decode()]
        rows.append(json.dumps(row, ensure_ascii=False, separators=(",", ":")))
    return b"".join(row.encode("utf-8") + b"\n" for row in rows)


def qualify_owner_receipts(arm: str, staged_arm_dir: str | Path, *,
                           seal: Seal) -> dict[str, bytes]:
    """Return both cut payloads, or raise Stop; never stage a partial result.

    The seal maps scope-relative ``arm/filename`` to ``(sha256, size)``.
    It must already be qualified for the exact producer, full profile, and
    same completed arm. Do not synthesize it from a directory scan.
    """
    root = Path(staged_arm_dir)
    try:
        require(arm in ARMS and root.name == arm and root.is_absolute() and
                root.resolve(strict=True) == root, "foreign staged arm")
        stages = list(_rows(root / "stage-results.ndjson", seal))
        require(stages and all(type(s) is dict and
                               type(s.get("spill_threshold")) is int and
                               s["spill_threshold"] == ARMS[arm]
                               for s in stages), "foreign spill arm")
        relations_path = root / f"{RELATIONS}.ndjson"
        nodes, files = _node_census(relations_path, seal)
        relations = _candidates(relations_path, seal, nodes, files)
        saved, recorders = _pending(root / PRIVATE, seal, relations, nodes)
        _observer_custody(root / CUSTODY, seal, relations, saved, recorders,
                          nodes)
        del nodes, files
        args = _go_admission(root, seal, relations)
        data = _render(relations, saved, recorders, args)
        terminal_path = root / f"{TERMINAL}.ndjson"
        nodes, files = _node_census(terminal_path, seal)
        terminal = _candidates(terminal_path, seal, nodes, files)
        require(terminal == relations,
                "terminal exceptional owner is not exact Relations carry")
        return {RELATIONS: data, TERMINAL: data}
    except Stop:
        raise
    except (OSError, ValueError, RecursionError) as exc:
        raise Stop(f"malformed or unavailable owner evidence: {arm}") from exc
