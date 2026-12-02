"""Check the W3 holdout receipts or write the small AC-64/81 fixtures."""
import argparse
import collections
import gzip
import hashlib
import json
from pathlib import Path


SHARED = "env::SHARED"
HELD = "env::HELD_ONLY"
CALLER = "tests/test_pricing.py::test_discount"
CALLEE = "src/shop/pricing.py::apply_discount"

CONTROL = {
    "z.go": '''package p
import "os"
func Read() { _ = os.Getenv("SHARED") }
''',
    "a.py": '''import os

def env_only():
    return os.getenv("HELD_ONLY")

def shared():
    return os.getenv("SHARED")
''',
    "src/shop/__init__.py": "",
    "src/shop/pricing.py": (
        "def apply_discount(price):\n    return price // 2\n"
    ),
    "tests/test_pricing.py": '''from shop.pricing import apply_discount

def test_discount():
    assert apply_discount(2) == 1
''',
}


def require(condition, message):
    if not condition:
        raise ValueError(message)


def rows(path):
    opener = gzip.open if path.suffix == ".gz" else Path.open
    with opener(path, "rt", encoding="utf-8") as stream:
        for line in stream:
            yield json.loads(line)


def unique(pairs):
    values = {}
    for key, value in pairs:
        require(key not in values, f"repeated witness key: {key}")
        values[key] = value
    return values


def check_receipts(out, raw_rows):
    census, = rows(out / "census.ndjson")
    held_by_path = unique((path, val) for family, path, val in
                          rows(out / "holdout-checked-receipts.ndjson")
                          if family == "held-receipt")
    checked = unique((row["key"], row["sha256"]) for row in
                     rows(out / "parse-receipts.ndjson"))
    event_file = out / "holdout-receipt-opens.ndjson"
    opens = collections.Counter()
    checked_opens = collections.Counter()
    if event_file.exists():
        for family, path, val in rows(event_file):
            key = held_by_path[path]["key"]
            require(val["key"] == key, f"open on wrong receipt: {path}")
            if family == "D83-raw-omission-open":
                opens[path] += 1
            elif family == "D83-raw-omission-checked":
                require(checked[key] == val["payload_sha256"],
                        f"changed omission receipt: {path}")
                checked_opens[path] += 1
            else:
                raise ValueError(f"forbidden/unknown receipt open: {path}")
    require(opens == checked_opens == dict.fromkeys(held_by_path, 1),
            "held receipts must have one checked D83-only audit read each")
    # The store stamps the normalized graph path; the receipt uses literal
    # manifest bytes. Join them through the real graph-path census.
    for row in raw_rows:
        origin = census["origins"].get(row["receipt"], row["receipt"])
        if origin:
            require(origin in held_by_path,
                    f"unbound held winner receipt: {row['key']!r}")
    return len(held_by_path)


def graph_rows(path):
    for family, key, value in rows(path):
        if family == "N" or family == "E":
            yield family, tuple(key) if family == "E" else key, value


def contract_ids(path):
    # Native GoFrame can emit raw KindContract nodes with Language=go.
    # Save them in graph cuts but do not put them in the C3 registry ID set.
    return unique((key, val["file_path"])
                  for fam, key, val in graph_rows(path)
                  if fam == "N" and val["kind"] == "contract"
                  and val["language"] == "contract")


def private_ids(path):
    ids = unique((key, value) for family, key, value in rows(path)
                 if family == "contract-ID")
    require(all(key == value for key, value in ids.items()),
            f"invalid private IDs: {path}")
    return set(ids)


def check_product(out):
    raw = list(rows(out / "holdout-raw-winners.ndjson.gz"))
    held_receipts = check_receipts(out, raw)
    wanted = unique(((r["family"], tuple(r["key"]) if r["family"] == "E"
                      else r["key"]), r) for r in raw)
    product_input, = rows(out / "product-input.ndjson")
    profile = product_input["request"]["Witness"]["Profile"]
    require(profile in {"full", "default"}, f"unknown profile: {profile}")
    omitted = {"local", "param", "generic_param", "closure"}
    restored_rows = list(rows(out / "holdout-restored.ndjson.gz"))
    require(len(restored_rows) == len(raw) + 1,
            "incomplete runtime restoration receipt")
    restored = unique(((family, tuple(key) if family == "E" else key), value)
                      for family, key, value in restored_rows[:-1])
    require(restored.keys() == wanted.keys(), "runtime restoration identities differ")
    additions = 0
    for ident, val in restored.items():
        source = wanted[ident]
        require(val["raw"] == source, f"runtime raw binding differs: {ident}")
        if val["manifest_retained"]:
            require(val["manifest_proof"] is not None and val["after_value"] is not None
                    and val["before_bytes"] == val["after_bytes"] == val["manifest_proof"],
                    f"runtime manifest binding differs: {ident}")
        elif source["restore"]:
            require(val["manifest_proof"] is None and val["before_bytes"] is None
                    and val["after_bytes"] == source["bytes"], f"runtime restoration differs: {ident}")
            additions += 1
    require(restored_rows[-1] == ["restore-summary", "primary-N/E",
                                  {"additions": additions}],
            "runtime restoration count differs")
    stage_paths = {"file": out / "published-file_graph.ndjson",
                   "relation": out / "published-relations.ndjson"}
    for stage, path in stage_paths.items():
        seen = set()
        for fam, key, val in graph_rows(path):
            if stage == "file":
                require(fam != "E", f"FileGraph published {key}")
            ident = fam, key
            row = wanted.get(ident)
            if row is None:
                continue
            require(ident not in seen, f"duplicate {stage} row: {ident}")
            seen.add(ident)
            witness = restored[ident]
            expected_value = (witness["after_value"] if stage == "relation" and witness["manifest_retained"]
                              else row["value"])
            require(expected_value == val, f"{stage} changed held row: {ident}")
        expected = set()
        for ident, val in wanted.items():
            fam = ident[0]
            if profile == "default" and (fam == "E" or
                                         val["value"]["kind"] in omitted):
                continue  # In default all restore-E kinds are off-group.
            if (stage == "file" and fam == "N") or (
                stage == "relation" and (val["restore"] or restored[ident]["manifest_retained"])
            ):
                expected.add(ident)
        require(seen == expected, f"{stage}: key differences "
                f"absent={list(expected - seen)[:5]!r} "
                f"unexpected={list(seen - expected)[:5]!r}")
    clone, = rows(out / "holdout-clone-ids.ndjson")
    dispatch, = rows(out / "holdout-position-1-dispatch.ndjson")
    require(type(dispatch["selected"]) is bool and isinstance(clone, dict)
            and clone == dispatch["ids"], "clone / position 1 dispatch IDs differ")
    if dispatch["selected"]:
        one, = rows(out / "holdout-position-1-ids.ndjson")
        require(clone == one, "selected position 1 consumer IDs differ")
    else:
        require(not (out / "holdout-position-1-ids.ndjson").exists(),
                "unselected position 1 performed a store read")
    require(set(clone) == private_ids(out / "late-complete-ids.ndjson"),
            "early vs late complete private IDs differ")
    published = contract_ids(out / "published-contracts.ndjson")
    require(set(published) == private_ids(out / "late-selected-ids.ndjson"),
            "published vs selected late IDs differ")
    return clone, published, {"held_receipts": held_receipts,
                              "held_primary_winners": len(raw),
                              "position_one_selected": dispatch["selected"],
                              "early_ids": len(clone),
                              "published_ids": len(published)}


def exact_fixture(mode):
    if mode == "built-empty":
        return "supported", {"z.go": "package p\nfunc AlphaValue() int { "
                                     "return 17 }\n"}
    if mode == "isolated-control":
        return "supported", {"z.go": CONTROL["z.go"]}
    return "mixed", CONTROL


def write_fixture(mode, dest):
    dest.mkdir()
    checkout = dest / "checkout"
    checkout.mkdir()
    scope, files = exact_fixture(mode)
    hashes = {}
    for name, content in files.items():
        path = checkout / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")
        hashes[name] = hashlib.sha256(content.encode()).hexdigest()
    receipt = {"scope": scope, "files": hashes, "corpus": "gh-stack"}
    with (dest / "manifest.unbound.json").open("x", encoding="utf-8") as f:
        json.dump(receipt, f, sort_keys=True)


def check_fixture(mode, product, native):
    early, published, info = check_product(product)
    pre_one = native / "pre-framework-1.ndjson"
    native_early = contract_ids(pre_one)
    if mode == "built-empty":
        require(not (early or published or native_early), "not built-empty")
        return info
    if mode == "isolated-control":
        require(early == native_early == {SHARED: "z.go"},
                "supported-only control: early ID/owner proof differs")
        require(published == contract_ids(native / "publication.ndjson"),
                "supported-only control: published ID/owner proof differs")
        return info
    require(early == published == {SHARED: "z.go"},
            "mixed control: wrong isolated private/public set or owner")
    require(native_early == {HELD: "a.py", SHARED: "a.py"},
            "mixed control: full-native held contender and ID not proved")
    full_native = contract_ids(native / "publication.ndjson")
    require(full_native == native_early,
            "mixed control: native public ID/owner proof differs")
    relation = product / "published-relations.ndjson"
    def incident(key):
        return key[:3] == (CALLER, "calls", CALLEE)

    native_calls = [(key, val) for fam, key, val in graph_rows(pre_one)
                    if fam == "E" and incident(key)]
    require(len(native_calls) == 1,
            "mixed control: exact native deferred-dependent call not proved")
    require(not any(fam == "E" and incident(k)
                    for fam, k, _ in graph_rows(relation)),
            "mixed control: deferred-dependent call leaked")
    return {**info, "mixed_native_call": native_calls[0]}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    modes = ("built-empty", "isolated-control", "mixed-deciding")
    fixture = sub.add_parser("fixture")
    fixture.add_argument("mode", choices=modes)
    fixture.add_argument("destination", type=Path)
    check = sub.add_parser("check")
    check.add_argument("product", type=Path)
    check.add_argument("--native", type=Path)
    check.add_argument("--fixture", choices=modes)
    args = parser.parse_args()
    if args.command == "fixture":
        write_fixture(args.mode, args.destination)
        return
    if args.fixture is not None:
        if args.native is None:
            parser.error("--fixture needs --native")
        info = check_fixture(args.fixture, args.product, args.native)
    else:
        early, _, info = check_product(args.product)
        if args.native is not None:
            native = contract_ids(args.native / "pre-framework-1.ndjson")
            require(early == native, "supported-only native early IDs differ")
    print(json.dumps(info, sort_keys=True))


if __name__ == "__main__":
    main()
