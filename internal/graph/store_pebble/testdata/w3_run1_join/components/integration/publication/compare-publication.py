"""Strict physical product-family comparison for two complete published heads."""
import argparse
import base64
import gzip
import json
import sys
from collections import Counter
from pathlib import Path


CUTS = ("published-manifest", "published-file_graph", "published-relations",
        "published-contracts", "published-derived", "publication")


def rows(path):
    previous = None
    with gzip.open(path, "rt", encoding="utf-8") as stream:
        for line in stream:
            key, val = json.loads(line)
            raw = bytes.fromhex(key)
            if not raw or (previous is not None and raw <= previous):
                raise ValueError(f"missing or out-of-order key: {path}: {key}")
            previous = raw
            if val is not None:
                base64.b64decode(val, validate=True)
            yield key, val


def compare(left, right, output):
    result = {}
    for cut in CUTS:
        native = rows(left / f"{cut}-physical.ndjson.gz")
        rebuild = rows(right / f"{cut}-physical.ndjson.gz")
        counts = Counter()
        diff = Counter()
        lhs, rhs = next(native, None), next(rebuild, None)
        with (output / f"{cut}-diff.ndjson").open("x") as ledger:
            while lhs is not None or rhs is not None:
                if rhs is None or (lhs is not None and lhs[0] < rhs[0]):
                    key, l, r = lhs[0], lhs, None
                    lhs = next(native, None)
                elif lhs is None or rhs[0] < lhs[0]:
                    key, l, r = rhs[0], None, rhs
                    rhs = next(rebuild, None)
                else:
                    key, l, r = lhs[0], lhs, rhs
                    lhs, rhs = next(native, None), next(rebuild, None)
                family = bytes.fromhex(key)[:1].decode("ascii")
                if l is not None:
                    counts[f"left:{family}"] += 1
                if r is not None:
                    counts[f"right:{family}"] += 1
                if l != r:
                    diff[family] += 1
                    print(json.dumps({"family": family, "key": key,
                                      "left": l, "right": r}), file=ledger)
        if not counts or not counts.get("left:W") or not counts.get("right:W"):
            raise ValueError(f"no witness rows at {cut}")
        if cut == "published-file_graph" and (counts.get("left:E") or counts.get("right:E")):
            raise ValueError("FileGraph has published edges")
        result[cut] = {"counts": dict(counts), "differences": dict(diff)}
    stop = any(v["differences"] for v in result.values())
    report = {"status": "STOP" if stop else "strict-byte-equal",
              "cuts": result}
    (output / "summary.json").write_text(json.dumps(report, indent=2) + "\n")
    return int(stop)


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    for name in ("left", "right", "output"):
        cli.add_argument(name, type=Path)
    args = cli.parse_args()
    args.output.mkdir()
    return compare(args.left, args.right, args.output)


if __name__ == "__main__":
    sys.exit(main())
