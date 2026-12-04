"""Check every required mini cut and bind both completed Product receipts."""
from base64 import b64decode
from collections import Counter
import gzip
from itertools import zip_longest
import json
from pathlib import Path

from capture import decode, need, regular, sha

PUBLIC = ("published-manifest", "published-file_graph", "published-relations",
          "published-contracts", "published-derived", "publication")
PRIVATE = ("raw-admission", "post-isolation", "after-main", "pre-framework-1",
           "post-frameworks", "post-external-calls", "post-restore")
SPECIAL = ("pre-05", "post-05", "pre-12", "post-12-pre-13", "post-13-pre-14",
           "post-14-pre-15", "post-15")
ARMS = {"PRODUCT": 1 << 20, "PRODUCT-1": 1}
CAP = 16 << 20  # mini comparator only; never a Product or corpus-scale limit


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), allow_nan=False)


def bounded_rows(path):
    opener = gzip.open if path.suffix == ".gz" else open
    with opener(regular(path), "rb") as stream:
        spent = 0
        while raw := stream.readline(CAP - spent + 1):
            spent += len(raw)
            need(spent <= CAP and raw.endswith(b"\n"), f"oversize/truncated mini stream: {path.name}")
            yield decode(raw)


def logical(root, name, shape):
    rows = Counter()
    for row in bounded_rows(root / name):
        need(isinstance(row, list) and len(row) == 3 and isinstance(row[0], str) and
             row[1] is not None, f"bad logical row: {name}")
        need(shape is None or row[0] in shape, f"unknown logical family: {name}")
        rows[(row[0], canonical(row[1]), canonical(row[2]))] += 1
    return rows


def compare_logical(high, low, name, shape=None):
    a, b = (logical(root, name, shape) for root in (high, low))
    if a != b:
        delta = next(iter((a - b) or (b - a)))
        raise ValueError(f"unequal logical cut {name}: {str(delta[:2])[:280]}")
    counts = Counter()
    for (family, _, _), count in a.items():
        counts[family] += count
    return dict(counts)


def physical_rows(root, name):
    previous = b""
    for row in bounded_rows(root / name):
        need(isinstance(row, list) and len(row) == 2, f"bad physical row: {name}")
        key, value = row
        key = bytes.fromhex(key)
        need(key > previous, f"duplicate or unordered physical key: {name}")
        need(value is None or isinstance(value, str), f"bad physical value: {name}")
        previous = key
        yield key, None if value is None else b64decode(value, validate=True)


def compare_physical(high, low, name, published):
    counts = Counter()
    for a, b in zip_longest(physical_rows(high, name), physical_rows(low, name)):
        need(a is not None and a == b,
             f"unequal physical cut {name}: {str((a or b)[0].hex())[:160]}")
        counts[a[0][:1].hex()] += 1
    if published:
        need(counts.get("57", 0) > 0, f"missing published witness: {name}")
    return dict(counts)


def closure(root, cut, view, logical_counts):
    row, = bounded_rows(root / f"{cut}-local-closure.ndjson")
    need((row["cut"], row["view"], row["status"]) == (cut, view, "PASS"),
         f"missing live closure: {cut}")
    need(all(type(row[k]) is int and row[k] >= 0
             for k in ("elapsed_ns", "rows_scanned", "point_reads")) and row["elapsed_ns"] > 0,
         f"malformed closure metrics: {cut}")
    facts = row["facts"]
    need(set(facts) == {"node_lookups", "edge_out_in", "edge_in_out", "counters", "witness_families"} and
         all(type(value) is int and value >= 0 for value in facts.values()),
         f"malformed closure counts: {cut}")
    need(facts["node_lookups"] == logical_counts.get("N", 0) and
         facts["edge_out_in"] == facts["edge_in_out"] == logical_counts.get("E", 0),
         f"closure does not cover live cut: {cut}")
    return row


def compare_cuts(high, low):
    result = {}
    for cut in (*PRIVATE, *SPECIAL, *PUBLIC):
        logical_file = cut + (".ndjson.gz" if cut in SPECIAL else ".ndjson")
        counts = compare_logical(high, low, logical_file, {"N", "E"})
        view = "published" if cut in PUBLIC else "working"
        entry = {"logical": counts, "closure": {
            arm: closure(root, cut, view, counts) for arm, root in zip(ARMS, (high, low))}}
        if cut not in SPECIAL:
            entry["physical"] = compare_physical(high, low, cut + "-physical.ndjson.gz", cut in PUBLIC)
        if cut in PRIVATE or cut in SPECIAL:
            entry["custody"] = compare_logical(high, low, cut + "-edge-custody.ndjson.gz", {"E"})
            need(entry["custody"].get("E", 0) == counts.get("E", 0), f"uncounted custody: {cut}")
        if cut in PUBLIC:
            entry["families"] = compare_logical(high, low, cut + "-families.ndjson.gz")
            left, = bounded_rows(high / f"{cut}-witness.ndjson")
            right, = bounded_rows(low / f"{cut}-witness.ndjson")
            need(canonical(left) == canonical(right), f"unequal published witness: {cut}")
        result[cut] = entry
    ranks = "profile-ranks.ndjson"
    rank_left = list(bounded_rows(high / ranks))
    need(len(rank_left) == 7 and rank_left == list(bounded_rows(low / ranks)),
         "wrong profile ranks, query inventory, or score bits")
    result[ranks] = {"query_rows": len(rank_left)}
    for name in ("c5-rank.ndjson", "profile-families.ndjson.gz"):
        result[name] = compare_logical(high, low, name)
    need(sum(result["c5-rank.ndjson"].values()) == 10, "wrong C5 rank count")
    for name in ("raw-admission-held.ndjson.gz", "post-isolation-held.ndjson.gz"):
        # Holdout has only typed three-field rows.
        result[name] = compare_logical(high, low, name)
    for cut in PUBLIC[2:4] + ("publication",):
        name = f"{cut}-ac54.ndjson"
        need(list(bounded_rows(high / name)) == list(bounded_rows(low / name)),
             f"unequal AC-54 rows or witness: {cut}")
    return result


def verify_producer(owner, arm, expected_sha, identity, streams):
    path = regular(owner / "producer.json")
    need(sha(path) == expected_sha, f"wrong {arm} producer SHA")
    row = decode(path.read_bytes())
    need(row["schema"] == "b2-product-producer/2" and row["identity"] == identity and row["exit"] == 0 and
         row["arm"] == arm and row["threshold"] == ARMS[arm] and row["status"] == "CAPTURED",
         f"wrong or incomplete {arm} producer")
    need(set(row["streams"]) == {p.name for p in streams.iterdir()}, f"wrong {arm} stream inventory")
    for name, record in row["streams"].items():
        need(Path(name).name == name, f"unsafe stream path: {name}")
        path = regular(streams / name)
        need(record["size"] == path.stat().st_size and record["sha256"] == sha(path),
             f"unbound {arm} stream: {name}")
    return row


def compare_pair(owners, run_id, pins, identity):
    need(set(owners) == set(pins) == set(ARMS), "missing or extra mini arm")
    paths = {arm: owners[arm] / "streams" for arm in ARMS}
    need(paths["PRODUCT"].resolve() != paths["PRODUCT-1"].resolve(), "same Product arm root")
    producers = {arm: verify_producer(owners[arm], arm, pins[arm], identity, paths[arm]) for arm in ARMS}
    need(producers["PRODUCT"]["binary_sha256"] == producers["PRODUCT-1"]["binary_sha256"],
         "cross-arm Product binary mismatch")
    checks = compare_cuts(paths["PRODUCT"], paths["PRODUCT-1"])
    return {"schema": "b2-product-clean-cold/2", "run": run_id, "verdict": "PASS", "exit": 0,
            "identity": identity, "arms": {arm: {"exit": row["exit"], "producer_sha256": pins[arm]}
                                           for arm, row in producers.items()}, "cuts": checks}
