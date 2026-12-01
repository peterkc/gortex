"""Verify the sealed native K3 registry before using it as an oracle.

The caller must bind the receipt and all streams to the outer guest seal, then
join raw winners and D83 lineage to the full native and Product receipts.
"""

import hashlib
import json
from collections import defaultdict
from dataclasses import dataclass
from pathlib import Path

NATIVE = "1a742a090f940dfcd9469f7bebda56352fc5edf3"
SCHEMA = "native-k3-v1"
LIVE = {"go", "javascript", "typescript"}


class Refusal(ValueError):
    pass


def check(condition, why):
    if not condition:
        raise Refusal(f"native K3: {why}")


def key(value):
    return tuple(value) if isinstance(value, list) else value


def rows(root, receipt, name, *, empty=False):
    spec = receipt["streams"].get(name)
    path = root / f"{name}.ndjson"
    if empty and spec is None and not path.exists():
        return
    check(spec is not None and path.is_file() and not path.is_symlink(), f"missing {name}")
    count = 0
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for line in stream:
            digest.update(line)
            count += 1
            value = json.loads(line)
            check(isinstance(value, list) and len(value) == 3, f"malformed {name}:{count}")
            yield value, line.rstrip(b"\n")
    check((count, digest.hexdigest()) == (spec["rows"], spec["sha256"]), f"unsealed {name}")


def index(rows_):
    out = {}
    for tag, ident, value in rows_:
        item = (tag, key(ident))
        check(item not in out, f"duplicate witness {item!r}")
        out[item] = value
    return out


def record_key(c):
    return (c.get("repo_prefix", ""), c["id"], c["file_path"],
            c.get("symbol_id", ""), c["role"])


def verify_registry(trace, logical, typed):
    records = {k: v for (tag, k), v in trace.items() if tag == "record"}
    election = {k: v for (tag, k), v in trace.items() if tag == "election"}
    buckets = defaultdict(list)
    for (tag, ident), value in trace.items():
        if tag == "occurrence":
            cid, ordinal = ident
            check(cid == value["contract"]["id"], "foreign bucket occurrence")
            buckets[cid].append((ordinal, value))
    reps = {}
    for bucket in buckets.values():
        for i, (ordinal, value) in enumerate(sorted(bucket)):
            check(ordinal == i, "nonconsecutive bucket occurrence")
            reps.setdefault(record_key(value["contract"]), value)
    check(records.keys() == reps.keys() == election.keys(), "incomplete registry/election")
    check(sorted(v["all_ordinal"] for v in records.values()) == list(range(len(records))),
          "invalid All order")
    ordered = sorted(records, key=lambda k: (k[1], k[2], k[3], k[4], records[k]["contract"]["line"]))
    expected = {}
    owners = {}
    for rank, ident in enumerate(ordered):
        rec = records[ident]
        c = rec["contract"]
        chosen = election[ident]
        check(ident == record_key(c) and all(rec[k] == v for k, v in reps[ident].items()),
              "wrong registry representative")
        cid, path, symbol, role = ident[1:]
        winner = cid not in owners
        check(chosen["rank"] == rank and chosen["winner"] is winner, "wrong election order")
        if winner:
            owners[cid] = path
            n = logical.get(("N", cid))
            check(n is not None and n["id"] == cid and n["file_path"] == path
                  and n["meta"]["role"] == role and n["meta"]["type"] == c["type"]
                  and n["meta"]["symbol_id"] == symbol and n["meta"]["line"] == c["line"]
                  and n["meta"]["contract_meta"] == c.get("meta")
                  and n["meta"]["contract_owner_record"] == bool(chosen["owner"]),
                  f"wrong contract node {cid!r}")
            expected[("N", cid)] = True
        if chosen["owner"]:
            kind = "consumes" if role == "consumer" else "provides"
            eid = (chosen["owner"], kind, cid, path, c["line"])
            e = logical.get(("E", eid))
            check(e is not None and e["meta"]["contract_owner_meta"] == c.get("meta"),
                  f"missing or altered owner edge {eid!r}")
            expected[("E", eid)] = True
            if symbol and role == "provider" and c["type"] in {"http", "grpc", "thrift", "topic", "ws", "graphql"}:
                route = (symbol, "handles_route", cid, path, c["line"])
                e = logical.get(("E", route))
                check(e is not None and e["meta"]["contract_owner_meta"] == c.get("meta"),
                      f"missing or altered route edge {route!r}")
                expected[("E", route)] = True
    check(expected.keys() == logical.keys() == typed.keys(), "unbound native output key")
    check(trace.get(("registry-complete", "all")) == {"ids": len(owners), "records": len(records)},
          "registry completion differs")
    return owners


def verify_raw(root, receipt, trace, inputs):
    held_n = {k: v for (tag, k), v in trace.items() if tag == "held-N"}
    held_e = {k: v for (tag, k), v in trace.items() if tag == "held-E"}
    seen_held = set()
    expected = {"nodes": {"count": 0, "xor": bytearray(32)},
                "edges": {"count": 0, "xor": bytearray(32)}}
    for (tag, ident, v), line in rows(root, receipt, "native-raw-live"):
        check(tag in {"N", "E"} and v["file_path"] in inputs, "unbound native raw row")
        omit = not inputs[v["file_path"]]["live"]
        if tag == "E":
            omit |= ident[0] in held_n or ident[2] in held_n
        held = held_n if tag == "N" else held_e
        check((key(ident) in held) == omit, f"unexpected raw selection {ident!r}")
        if omit:
            check((tag, key(ident)) not in seen_held and held[key(ident)] == v,
                  f"duplicate or changed held raw row {ident!r}")
            seen_held.add((tag, key(ident)))
            continue
        d = expected["nodes" if tag == "N" else "edges"]
        d["count"] += 1
        for i, x in enumerate(hashlib.sha256(line).digest()):
            d["xor"][i] ^= x
    check(len(seen_held) == len(held_n) + len(held_e), "unused held raw row")
    for d in expected.values():
        d["xor"] = list(d["xor"])
    check(trace.get(("raw-selected", "all")) == expected | {
        "held_nodes": len(held_n), "held_edges": len(held_e)}, "wrong selected raw payload/count")


@dataclass(frozen=True)
class Selected:
    ids: dict
    logical: list
    typed: dict
    trace: dict


def load(root: Path, expected_manifest_sha256: str, accepted: dict) -> Selected:
    receipt = json.loads((root / "native-receipt.json").read_bytes())
    check(receipt["revision"] == NATIVE and receipt["manifest_sha256"] == expected_manifest_sha256
          and receipt["k3_schema"] == SCHEMA and receipt["k3_selected"] is True
          and receipt["shadow"] is True and receipt["requested_path"] == "shadow"
          and receipt["stop"] == "before-clones" and receipt["drained_edges"] == 0,
          "wrong or incomplete selected arm")
    trace = index(r for r, _ in rows(root, receipt, "native-k3-trace") if r[0] != "selected-source")
    check(trace.get(("schema", "native")) == {
        "schema": SCHEMA, "selected": True, "scope": receipt["scope"], "corpus": receipt["corpus"],
        "manifest_sha256": expected_manifest_sha256, "revision": NATIVE}, "trace recipe differs")
    check(trace.get(("complete", "selected")) is True, "missing selected completion")
    inputs = {p: v for (tag, p), v in trace.items() if tag == "input"}
    check(accepted == {p: v["sha256"] for p, v in inputs.items()}, "accepted input set differs")
    check(all(v["extractor"] and v["live"] is (v["extractor"] in LIVE) for v in inputs.values()),
          "wrong D72 extractor partition")
    verify_raw(root, receipt, trace, inputs)
    complete = trace.get(("registry-complete", "all"), {})
    empty = complete.get("ids") == 0 and complete.get("records") == 0
    logical = [r for r, _ in rows(root, receipt, "native-contracts-before-write", empty=empty)]
    typed = index(r for r, _ in rows(root, receipt, "native-k3-typed", empty=empty))
    owners = verify_registry(trace, index(logical), typed)
    check(all((path == "go.mod" and cid.startswith("dep::")) or inputs[path]["live"]
              for cid, path in owners.items()), "held canonical owner")
    return Selected(owners, logical, typed, trace)
