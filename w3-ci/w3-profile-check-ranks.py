"""Check every saved capped order and score bit. Never reorder inside a page."""
import argparse
import hashlib
import json
import re
from pathlib import Path

QUERIES = Path(__file__).with_name("w3-profile-queries.json")


def read(path, cases):
    values = []
    for line in path.read_text().splitlines():
        family, key, hits = json.loads(line)
        if family != "rank-ordered" or not isinstance(hits, list):
            raise ValueError(f"bad ranked row: {path} {key}")
        for node, bits in hits:
            if not node or not re.fullmatch(r"[0-9a-f]{16}", bits):
                raise ValueError(f"bad raw score/ID: {key}")
        values.append((key,hits))
    if [key for key, _ in values] != [q["id"] for q in cases]:
        raise ValueError(f"wrong or missing query rows: {path}")
    if any(len(hits) > q["limit"] for q,(_,hits) in zip(cases,values,strict=True)):
        raise ValueError(f"reader exceeded limit: {path}")
    return values


def compare(left, right, output, control):
    raw = QUERIES.read_bytes()
    if hashlib.sha256(raw).hexdigest() != "66c25de374996ceecb15827d235b200d3e92d36564689b1cd9a20da74c4a0f19":
        raise ValueError("query binding changed")
    cases = json.loads(raw)
    native, rebuild = (read(p / "profile-ranks.ndjson",cases) for p in (left,right))
    gaps = []
    empty_native = []
    with output.open("x") as f:
        for (key,want),(_,got) in zip(native,rebuild,strict=True):
            print(json.dumps(["rank-exact" if want==got else "rank-mismatch",key,{"native":want,"other":got}]),file=f)
            if want != got:
                gaps.append(key + ": order, membership, or score bits differ")
            if not want:
                empty_native.append(key)
            if key == "bm25-ctx" and control.startswith("fixture-"):
                excluded = {"new/src.py::" + k for k in ("local","param","generic_param","closure")}
                members = {x[0] for x in want}
                if control == "fixture-full" and (not want or want[0][0] not in excluded or not excluded <= members):
                    gaps.append(key + ": full control did not rank all four and put one first")
                if control == "fixture-default" and [x[0] for x in want] != ["new/src.py::Retained"]:
                    gaps.append(key + ": default control did not rank the retained doc alone")
        print(json.dumps(["result",control,{"gaps":gaps,"empty_native_queries":empty_native}]),file=f)
    if gaps:
        raise SystemExit("STOP: " + "; ".join(gaps))


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("control",choices=("d26","fixture-default","fixture-full"))
    for arg in ("left","right","output"):
        cli.add_argument(arg,type=Path)
    args=cli.parse_args()
    compare(args.left,args.right,args.output,args.control)
