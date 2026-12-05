"""Review-only object checks for the pinned clean-cold build."""

from contextlib import closing
from hashlib import sha256
from itertools import zip_longest
import json

# The comparator supplies its shared helpers via run_path.

RECEIPTS = "parse-receipts.ndjson"
OWNERS = "owner-inputs.ndjson"
TRACE = "contract-trace.ndjson"
INPUT = {"Path", "Language", "Kind", "Size", "Content"}
RECEIPT = {"input", "key", "sha256", "payload_bytes", "base", "contract_facts",
           "reused", "extractor_recipe", "receiver_hints_v1"}
BASE = {"Nodes", "Edges", "File", "Constants", "Shingles", "Symbols",
        "EffectiveLanguage"}
FACTS = {"Records", "Questions", "Shapes", "Handlers", "LaravelHandlerClasses",
         "Router", "ConfigKeys", "ScanSkipped"}
ELECTION = {"record", "meta_types", "owner", "winner", "keep"}
RECORD = {"id", "type", "role", "symbol_id", "file_path", "line", "confidence"}
OPTIONAL = {"repo_prefix", "workspace_id", "project_id", "meta"}
CONTRACT_TYPES = {"http", "grpc", "thrift", "graphql", "topic", "ws", "env",
                  "openapi", "dependency", "di", "trpc"}
MAP = "map[string]interface {}"
SLICE = "[]interface {}"
LEAVES = {"<nil>", "string", "bool", "int", "int64", "uint64", "float64",
          "[]string", "[]int", "[]int64", "[]uint64", "[]bool", "[]float64",
          "map[string]int", "map[string]string", "[]map[string]string",
          "[]map[string]interface {}", "*contracts.Shape"}


def has_fields(value, fields):
    return isinstance(value, dict) and value.keys() == fields


def owner_inputs(root, accepted_files, limit, check):
    # The caller supplies the independently pinned accepted file map.
    owners = {}
    with closing(rows(root / OWNERS, limit, check)) as stream:
        for row in stream:
            need(has_fields(row, {"input", "sha256"}) and
                 has_fields(row["input"], INPUT), OWNERS, "invalid owner row")
            item = row["input"]
            path = item["Path"]
            need(isinstance(path, str) and path in accepted_files and
                 path not in owners and row["sha256"] == accepted_files[path],
                 OWNERS, "unexpected, duplicate or unbound owner")
            need(isinstance(item["Language"], str) and item["Language"] and
                 type(item["Kind"]) is int and item["Kind"] in (102, 108) and
                 type(item["Size"]) is int and item["Size"] >= 0 and
                 isinstance(item["Content"], list) and
                 len(item["Content"]) == 32 and all(type(b) is int and
                 0 <= b <= 255 for b in item["Content"]), OWNERS,
                 "invalid frozen input")
            owners[path] = canonical(item)
    need(owners.keys() == accepted_files.keys(), OWNERS, "missing owner")
    return owners


def signed_integer(token):
    return -0.0 if token == "-0" else int(token)


def object_rows(path, limit, check):
    # Go writes float64 negative zero as -0. The common decoder erases
    # its sign. Keep that bit in the total projection of these two files.
    with path.open("rb") as source:
        index = 0
        while True:
            check()
            raw = source.readline(limit + 1)
            if not raw:
                return
            index += 1
            need(len(raw) <= limit and raw.endswith(b"\n"), path.name,
                 f"record {index} exceeds budget or lacks newline")
            try:
                if b"-0" in raw:
                    yield json.loads(raw.decode("utf-8"),
                                     object_pairs_hook=unique_fields,
                                     parse_constant=invalid_constant,
                                     parse_int=signed_integer)
                else:
                    yield decode(raw)
            except (ValueError, RecursionError) as err:
                raise PairError(path.name, f"invalid row {index}") from err


def receipt_digests(root, accepted_files, limit, check):
    owners = owner_inputs(root, accepted_files, limit, check)
    found = {}
    with closing(object_rows(root / RECEIPTS, limit, check)) as stream:
        for row in stream:
            need(has_fields(row, RECEIPT) and has_fields(row["input"], INPUT),
                 RECEIPTS, "invalid receipt or producer fields")
            item = row["input"]
            path = item["Path"]
            need(isinstance(path, str) and path in owners and
                 owners.pop(path) == canonical(item), RECEIPTS,
                 "unexpected, duplicate or mismatched producer input")
            need(row["reused"] is False and type(row["payload_bytes"]) is int
                 and row["payload_bytes"] > 0 and all(isinstance(row[k], str)
                 and SHA.fullmatch(row[k]) for k in ("key", "sha256",
                                                    "extractor_recipe")),
                 RECEIPTS, "invalid cold receipt or payload identity")
            base = row["base"]
            need(has_fields(base, BASE) and isinstance(base["File"], dict)
                 and base["File"].get("FilePath") == path
                 and has_fields(row["contract_facts"], FACTS)
                 and isinstance(row["receiver_hints_v1"], list), RECEIPTS,
                 "invalid decoded facts, file identity or receiver hints")
            # Keep raw payload identity AND the complete emitted projection.
            # Do not sort or deduplicate arrays within a producer.
            found[path] = sha256(canonical(row)).digest()
    need(not owners, RECEIPTS, "missing accepted parse receipt")
    return found


def parse_receipts(high_root, low_root, accepted_files, limit, check):
    high = receipt_digests(high_root, accepted_files, limit, check)
    low = receipt_digests(low_root, accepted_files, limit, check)
    for path in high:
        if high[path] != low[path]:
            raise PairError(RECEIPTS, "receipt differs", path=path[:160])
    return {"matched_paths": len(high)}


def check_meta_types(node):
    need(isinstance(node, list) and len(node) >= 2 and
         isinstance(node[0], str), TRACE, "invalid typed metadata")
    tag = node[0]
    if tag in (MAP, SLICE):
        shape = dict if tag == MAP else list
        need(len(node) == 3 and type(node[1]) is bool and
             isinstance(node[2], shape), TRACE, "invalid metadata collection")
        for child in node[2].values() if tag == MAP else node[2]:
            check_meta_types(child)
    else:
        need(tag in LEAVES and len(node) == 2, TRACE,
             "NOT COMPARED: unknown or malformed metadata type")


def election(row):
    need(has_fields(row, {"tag", "value"}), TRACE, "invalid trace envelope")
    need(row["tag"] == "record-election", TRACE,
         "NOT COMPARED: tag has no source-backed comparison rule")
    value = row["value"]
    need(has_fields(value, ELECTION) and isinstance(value["owner"], str)
         and type(value["winner"]) is bool and type(value["keep"]) is bool,
         TRACE, "invalid record-election value")
    record = value["record"]
    types = value["meta_types"]
    need(isinstance(record, dict) and RECORD <= record.keys() <=
         RECORD | OPTIONAL and isinstance(record["id"], str) and record["id"]
         and isinstance(record["type"], str)
         and record["type"] in CONTRACT_TYPES
         and record["role"] in ("provider", "consumer")
         and type(record["line"]) is int
         and type(record["confidence"]) in (int, float)
         and isinstance(types, list) and types and types[0] == MAP,
         TRACE, "invalid contract record, type, role or metadata root")
    check_meta_types(types)
    return canonical(value)


def contract_trace(high_path, low_path, limit, check):
    # WithOrderedRepresentatives emits native graph order, not worker arrival.
    count = 0
    missing = object()
    with closing(object_rows(high_path, limit, check)) as high, closing(
            object_rows(low_path, limit, check)) as low:
        for count, (a, b) in enumerate(zip_longest(high, low,
                                                   fillvalue=missing), 1):
            if a is missing or b is missing or election(a) != election(b):
                raise PairError(TRACE, "ordered election differs", row=count)
    need(count > 0, TRACE, "empty present append-only trace")
    return {"record-election": count}
