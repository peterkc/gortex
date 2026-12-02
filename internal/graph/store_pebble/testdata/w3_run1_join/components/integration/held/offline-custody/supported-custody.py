"""Exact supported D26 D72 custody; no comparison waiver or proof class.

Use with k3-supported.py's SealedRun. Only the six pinned deferred parse
receipts can create selected absence. All other comparator rows stay strict.
"""

import base64
from collections import Counter
import hashlib
import json
from pathlib import PurePosixPath
import re
import runpy


SELECTION_SHA = (
    "94b691938f55f1b42f8e4c5f8c2e123ecb850746d8ff45b4c98964037515432c"
)
ARMS = {"PRODUCT": 1048576, "PRODUCT-1": 1}
PRIVATE = ("after-main", "pre-framework-1", "post-frameworks")
LIVE = {"go", "javascript", "typescript"}


def require(condition, message):
    if not condition:
        raise ValueError(f"supported D72: {message}")


def unique(pairs, name):
    result = {}
    for key, value in pairs:
        require(key not in result, f"{name}: duplicate {key!r}")
        result[key] = value
    return result


def digest(value):
    return isinstance(value, str) and re.fullmatch(r"[a-f0-9]{64}", value)


def canonical(path):
    return (isinstance(path, str) and path and path != "."
            and not PurePosixPath(path).is_absolute()
            and PurePosixPath(path).as_posix() == path
            and ".." not in PurePosixPath(path).parts and "\0" not in path
            and "\\" not in path)


def selection(run, path):
    raw = path.read_bytes()
    require(hashlib.sha256(raw).hexdigest() == SELECTION_SHA,
            "selection SHA-256 differs")
    chosen = json.loads(raw)
    manifest = run.one("manifest.json")
    identity = {k: manifest[k] for k in ("scope", "corpus", "commit")}
    identity["manifest_sha256"] = run.hashes["manifest.json"]
    require(identity == {"scope": chosen["scope"],
                         "corpus": chosen["corpus"],
                         "commit": chosen["source_commit"],
                         "manifest_sha256": chosen["source_manifest_sha256"]},
            "foreign supported D26 manifest")
    held = chosen["held"]
    nonparse = chosen["nonparse_support"]
    require(len(held) == 6 and len(nonparse) == 4
            and all(manifest["files"].get(p) == v["sha256"]
                    for p, v in held.items())
            and all(manifest["files"].get(p) == v
                    for p, v in nonparse.items()), "selection manifest rows")
    return identity, manifest["files"], held, nonparse


def accepted(rows, manifest, name):
    found = {}
    for family, path, sha in rows:
        require(family == "file" and canonical(path) and digest(sha)
                and manifest.get(path) == sha and path not in found,
                f"{name}: invalid accepted input {path!r}")
        found[path] = sha
    return found


def exact_deferred(langs, files, held, nonparse, name):
    deferred = {p: lang for p, lang in langs.items() if lang not in LIVE}
    expected = {p: v["effective_language"] for p, v in held.items()}
    changed = sorted(p for p in expected.keys() & deferred.keys()
                     if expected[p] != deferred[p])
    require(deferred == expected and not (nonparse.keys() & langs.keys()),
            f"{name}: deferred path/language census differs; "
            f"missing={sorted(expected.keys() - deferred.keys())!r}, "
            f"extra={sorted(deferred.keys() - expected.keys())!r}, "
            f"changed={changed!r}")
    require(all(files.get(p) == v["sha256"] for p, v in held.items()),
            f"{name}: selected source bytes differ")


def check_native(run, identity, manifest, held, nonparse, revision):
    rec = run.one("ORACLE/native-receipt.json")
    require(all(rec[k] == v for k, v in identity.items())
            and rec["revision"] == revision and rec["requested_path"] == "auto"
            and "k3_selected" not in rec and "stop" not in rec,
            "foreign ordinary ORACLE/native-receipt.json")
    files = accepted(run.native(rec, "accepted-inputs"), manifest, "ORACLE")
    events = run.native(rec, "native-events")
    parsed, walk, sources, recipes = {}, {}, {}, []
    for tag, path, val in events:
        if tag == "recipe":
            recipes.append((path, val))
        if tag not in {"parse-output", "walk-admitted", "parse-source"}:
            continue
        target = {"parse-output": parsed, "walk-admitted": walk,
                  "parse-source": sources}[tag]
        require(canonical(path) and path in files and path not in target,
                f"ORACLE/native-events {tag}: foreign/duplicate {path!r}")
        target[path] = val
    require(len(recipes) == 1 and recipes[0][0] == "native"
            and all(recipes[0][1][k] == v for k, v in identity.items())
            and recipes[0][1]["revision"] == revision
            and recipes[0][1]["requested_path"] == "auto",
            "ORACLE: wrong recipe")
    langs = {p: v["language"] for p, v in parsed.items()}
    require(files.keys() == parsed.keys() == walk.keys()
            and all(parsed[p]["sha256"] == sha for p, sha in files.items())
            and all(rec[f"{k}_files"] == len(files)
                    for k in ("accepted", "admitted", "parsed"))
            and rec["parsed_languages"] == dict(Counter(langs.values()))
            and rec["admitted_languages"] == dict(Counter(
                v["language"] for v in walk.values())),
            "ORACLE: incomplete accepted/parsed/walk census")
    exact_deferred(langs, files, held, nonparse, "ORACLE")
    for p in held:
        require(p in sources and sources[p]["sha256"] == files[p]
                and sources[p]["language"] == walk[p]["language"]
                and walk[p]["language"] == langs[p],
                f"ORACLE/native-events parse-source/walk {p!r} differs")
    return rec, files, langs


def receipt_inventory(run, arm, identity, manifest, native, held, nonparse):
    _, files, langs = native

    def rows(name):
        return run.rows(f"{arm}/{name}.ndjson")

    product, = rows("product-input")
    completion, = rows("product-complete")
    require(all(product[k] == v for k, v in identity.items())
            and product["request"]["Witness"]["Profile"] == "full"
            and product["admitted"] == len(files)
            and completion["complete"] is True
            and completion["stages"] == "AQIDBgQF"
            and {r["spill_threshold"] for r in rows("stage-results")}
            == {ARMS[arm]}, f"{arm}: foreign/incomplete full spill arm")
    streams = unique(((r["file"], r) for r in rows("stream-digests")), arm)
    require(streams.keys() == {"accepted-inputs.ndjson",
                               "parse-receipts.ndjson",
                               "source-extraction-events.ndjson"},
            f"{arm}: wrong stream inventory")
    for name, item in streams.items():
        rel = f"{arm}/{name}"
        path = run.file(rel)
        require(item["present"] is True
                and item["bytes"] == path.stat().st_size
                and item["bytes"] > 0 and item["sha256"] == run.hashes[rel],
                f"{rel}: stream digest differs")
    require(accepted(rows("accepted-inputs"), manifest, arm) == files,
            f"{arm}: accepted bytes differ from ORACLE")
    owners = unique(((r["input"]["Path"], r)
                     for r in rows("owner-inputs")), arm)
    require({p: r["sha256"] for p, r in owners.items()} == files,
            f"{arm}: owner inputs differ")
    census, = rows("census")
    require(census["by_path"] == langs and census["admitted"] == len(files)
            and census["by_id"] == dict(Counter(langs.values()))
            and all(census["origins"].get(p) == p for p in held),
            f"{arm}: census differs from ORACLE")
    seen, keys, selected = {}, set(), {}
    for r in rows("parse-receipts"):
        inp, base = r["input"], r["base"]
        p, lang = inp["Path"], base["EffectiveLanguage"]
        require(canonical(p) and p in owners and p not in seen
                and inp == owners[p]["input"] and lang == langs[p]
                and digest(r["key"]) and r["key"] not in keys
                and digest(r["sha256"]) and type(r["payload_bytes"]) is int
                and r["payload_bytes"] > 0
                and base["File"]["FilePath"] == p
                and base["File"]["Size"] == inp["Size"]
                and len(inp["Content"]) == 32
                and all(type(b) is int and 0 <= b <= 255
                        for b in inp["Content"])
                and base["File"]["ContentHash"] == bytes(inp["Content"]).hex(),
                f"{arm}/parse-receipts: malformed/unbound {p!r}")
        seen[p] = lang
        keys.add(r["key"])
        if p in held:
            selected[p] = r
    require(seen == langs, f"{arm}/parse-receipts: incomplete census")
    exact_deferred(seen, files, held, nonparse, arm)
    checked = {}
    for tag, p, entry in rows("holdout-checked-receipts"):
        require(tag == "held-receipt" and p in selected and p not in checked,
                f"{arm}/holdout-checked-receipts: foreign/duplicate {p!r}")
        r = selected[p]
        require(entry == {"key": r["key"], "input": r["input"],
                          "extractor": seen[p]},
                f"{arm}/holdout-checked-receipts: receipt differs {p!r}")
        checked[p] = entry
    require(checked.keys() == held.keys(), f"{arm}: missing held receipt")
    audits = {p: [] for p in held}
    for tag, p, entry in rows("holdout-receipt-opens"):
        require(p in selected, f"{arm}/holdout-receipt-opens: foreign {p!r}")
        audits[p].append((tag, entry))
    for p, r in selected.items():
        require(audits[p] == [
            ("D83-raw-omission-open", {"key": r["key"]}),
            ("D83-raw-omission-checked", {"key": r["key"],
                                         "payload_sha256": r["sha256"],
                                         "payload_bytes": r["payload_bytes"]})
        ], f"{arm}: wrong D83-only read/receipt payload bytes {p!r}")
    return selected


def graph_key(family, key):
    if family == "N":
        require(type(key) is str and key, "malformed raw N identity")
        return family, key
    require(family == "E" and type(key) is list and len(key) == 5
            and all(type(v) is str and v for v in key[:4])
            and type(key[4]) is int and -(1 << 63) <= key[4] < (1 << 63),
            "malformed raw E identity")
    return family, tuple(key)


def primary(ident, compare):
    f, k = ident
    if f == "N":
        return compare["key_strings"](b"N", k)
    return compare["pending_edge_key"](k)


def b64(value):
    raw = base64.b64decode(value, validate=True)
    require(base64.b64encode(raw).decode() == value,
            "noncanonical value bytes")
    return raw


def capture(path, raw, compare):
    text = path.encode()
    return compare["uvarint"](len(text)) + text + raw


def logical(rows, keys, name):
    def selected():
        for f, k, val in rows:
            ident = (f, tuple(k) if f == "E" else k)
            if ident in keys:
                yield graph_key(f, k), val
    return unique(selected(), name)


def physical(run, arm, cut, primaries):
    """Full scan, retaining selected primary/manifest and all n/e/p custody."""
    found = {}
    p_count = 0
    previous = b""
    for key, value in run.rows(f"{arm}/{cut}-physical.ndjson.gz"):
        raw = bytes.fromhex(key)
        require(raw > previous and raw.hex() == key,
                f"{arm}/{cut}: unordered physical key {key!r}")
        previous = raw
        if raw.startswith(b"g!p"):
            p_count += 1
        if (raw in primaries or raw.startswith((b"g!n", b"g!e"))
                or raw[:3] in (b"g!s", b"g!w", b"g!p")
                and raw[3:] in primaries):
            found[raw] = b64(value)
    return found, p_count


def scope(run, arm, cut, *, raw_p=None):
    count, = run.rows(f"{arm}/{cut}-holdout-scopes.ndjson")
    require(type(count) is dict and count.keys() == set("pftv")
            and all(type(n) is int and n >= 0 for n in count.values())
            and all(count[k] == 0 for k in "ftv")
            and count["p"] == (0 if raw_p is None else raw_p),
            f"{arm}/{cut}: unexpected private p/f/t/v {count!r}")
    return count["p"]


def edge_ident(value):
    return graph_key("E", [value[k] for k in
                           ("from", "kind", "to", "file_path", "line")])


def selected_candidates(receipts):
    candidates = {}
    for path, r in receipts.items():
        base = r["base"]
        for node in base["Nodes"] or []:
            ident = graph_key("N", node["id"])
            candidates.setdefault(ident, []).append((path, node))
        for edge in base["Edges"] or []:
            ident = edge_ident(edge)
            candidates.setdefault(ident, []).append((path, edge))
    return candidates


def check_raw(run, arm, native, selected, compare):
    candidates = selected_candidates(selected)
    winners = unique(((graph_key(r["family"], r["key"]), r) for r in
                      run.rows(f"{arm}/holdout-raw-winners.ndjson.gz")), arm)
    keys = set(candidates) | winners.keys()
    primaries = {primary(k, compare): k for k in keys}
    files, p_count = physical(run, arm, "raw-admission", primaries)
    scope(run, arm, "raw-admission", raw_p=p_count)
    raw = logical(run.rows(f"{arm}/raw-admission.ndjson"), keys, arm)
    native_raw = logical(run.native(native[0], "native-raw-live"), keys,
                         "ORACLE/native-raw-live")
    require(winners.keys() <= candidates.keys(),
            f"{arm}: raw winner not in the six parsed receipts")
    markers = {k for k in files if k.startswith((b"g!n", b"g!e"))}
    expected = set()
    # A competing linked receipt is not a license to remove its row.
    # This observer does not emit independently encoded contender bytes.
    for r in run.rows(f"{arm}/parse-receipts.ndjson"):
        path = r["input"]["Path"]
        if path in selected:
            continue
        for node in r["base"]["Nodes"] or []:
            ident = ("N", node["id"])
            require(ident not in keys,
                    f"{arm}: unresolved linked N contender {path}: {ident!r}")
        for edge in r["base"]["Edges"] or []:
            ident = ("E", tuple(edge[k] for k in
                                ("from", "kind", "to", "file_path", "line")))
            require(ident not in keys,
                    f"{arm}: unresolved linked E contender {path}: {ident!r}")
    for ident, r in winners.items():
        family, key = ident
        payload = b64(r["bytes"])
        p = primary(ident, compare)
        path = r["receipt"]
        require(path in selected and r["value"]["file_path"] == path
                and b64(r["store_key"]) == p and payload
                and files.get(p) == payload
                and raw.get(ident) == native_raw.get(ident) == r["value"],
                f"{arm}: unbound raw winner {ident!r}")
        claims = candidates[ident]
        require(all(origin == path for origin, _ in claims),
                f"{arm}: ambiguous deferred raw election {ident!r}")
        if family == "N":
            require(claims[-1][1] == r["value"],
                    f"{arm}: held N is not receipt winner {ident!r}")
            marker = b"g!n" + p
            wanted = capture(path, payload, compare)
            restores = True
        else:
            require(edge_ident(r["value"]) == ident
                    and all(r["value"].get(k) == v
                            for k, v in claims[0][1].items()),
                    f"{arm}: held E is not receipt winner {ident!r}")
            marker = b"g!e" + p
            wanted = path.encode()
            restores = (key[1] in {"defines", "contains"} and all(
                winners.get(("N", endpoint), {}).get("receipt") == path
                for endpoint in (key[0], key[2])))
        require(files.get(marker) == wanted and r["restore"] is restores,
                f"{arm}: raw election/restore binding differs {ident!r}")
        expected.add(marker)
    require(markers == expected, f"{arm}: incomplete raw held marker set")
    # JSON parse receipts do not contain typed encoded row bytes for losing
    # contenders. Never derive an omission from a candidate without election.
    for ident in candidates.keys() - winners.keys():
        raise ValueError(f"{arm}: unresolved deferred raw election {ident!r}; "
                         "need independently checked winning receipt/bytes")
    return winners, p_count


def held_rows(run, arm, cut, winners, *, raw=False, restored=None):
    held, restore = {}, {}
    for f, k, value in run.rows(f"{arm}/{cut}-held.ndjson.gz"):
        ident = graph_key("E" if f == "restore-E" else f, k)
        target = restore if f == "restore-E" else held
        require(ident in winners and ident not in target,
                f"{arm}/{cut}: foreign/duplicate held key {ident!r}")
        target[ident] = value
    require(held.keys() == winners.keys()
            and restore.keys() == (set() if raw else {
                k for k, v in winners.items()
                if k[0] == "E" and v["restore"]}),
            f"{arm}/{cut}: held/restore inventory differs")
    for ident, row in winners.items():
        if ident[0] == "N":
            expected = {"node": row["value"], "bytes": row["bytes"],
                        "receipt": row["receipt"]}
        else:
            live = row["bytes"] if raw else None
            if restored is not None:
                live = restored[ident]["before_bytes"]
            expected = {"receipt": row["receipt"], "live_bytes": live}
        require(held[ident] == expected and (ident not in restore or
                restore[ident] == {"bytes": row["bytes"],
                                   "edge": row["value"]}),
                f"{arm}/{cut}: held bytes differ {ident!r}")


def read_restore(run, arm, winners):
    # check_product independently verifies the restore summary, exact raw
    # bytes and published FileGraph/Relations. These rows bind private cuts.
    rows = list(run.rows(f"{arm}/holdout-restored.ndjson.gz"))
    restored = unique(((graph_key(f, k), v) for f, k, v in rows[:-1]), arm)
    require(restored.keys() == winners.keys(), f"{arm}: restore keys differ")
    for ident, value in restored.items():
        r = winners[ident]
        require(value["raw"] == r and type(value["manifest_retained"]) is bool,
                f"{arm}: restore raw binding differs {ident!r}")
        if value["manifest_retained"]:
            # The writer-owned replacement can only name the selected
            # package.json file or an authorized incident manifest edge.
            if ident[0] == "N":
                raw = r["value"]
                require(raw["kind"] == "file"
                        and raw["id"] == raw["file_path"]
                        and PurePosixPath(raw["file_path"]).name
                        == "package.json",
                        f"{arm}: foreign manifest node proof {ident!r}")
            else:
                require(ident[1][1] in {"depends_on_module",
                                        "package_workspace_member"},
                        f"{arm}: foreign manifest edge proof {ident!r}")
            require(value["manifest_proof"] is not None and
                    value["before_bytes"] == value["after_bytes"]
                    == value["manifest_proof"]
                    and value["after_value"] is not None,
                    f"{arm}: invalid manifest supersession {ident!r}")
        else:
            expected = r["bytes"] if r["restore"] else None
            require(value["before_bytes"] is None
                    and value["manifest_proof"] is None
                    and value["after_bytes"] == expected
                    and value["after_value"]
                    == (r["value"] if expected else None),
                    f"{arm}: unproved before/after restoration {ident!r}")
    return restored


def check_private(run, arm, cut, winners, restored, native, compare):
    keys = {primary(k, compare): k for k in winners}
    rows = logical(run.rows(f"{arm}/{cut}.ndjson"), winners, arm)
    phys, p_count = physical(run, arm, cut, keys)
    require(p_count == 0,
            f"{arm}/{cut}: linked receipt attribution not cleared")
    absent = {}
    markers = {k for k in phys if k.startswith((b"g!n", b"g!e"))}
    expected = set()
    for p, ident in keys.items():
        marker = (b"g!n" if ident[0] == "N" else b"g!e") + p
        r = winners[ident]
        want = (capture(r["receipt"], b64(r["bytes"]), compare)
                if ident[0] == "N" else r["receipt"].encode())
        require(phys.get(marker) == want,
                f"{arm}/{cut}: missing/changed held capture {ident!r}")
        expected.add(marker)
        row = winners[ident]
        proof = phys.get((b"g!s" if ident[0] == "N" else b"g!w") + p)
        if ident not in rows:
            require(p not in phys and proof is None,
                    f"{arm}/{cut}: held live physical row {ident!r}")
            absent[ident] = row["value"]
        else:
            require(cut != "post-isolation" and proof is not None
                    and phys.get(p) == proof
                    and restored[ident]["manifest_retained"] is True
                    and b64(restored[ident]["manifest_proof"]) == proof
                    and restored[ident]["after_value"] == rows[ident],
                    f"{arm}/{cut}: unproved live held key {ident!r}")
    require(markers == expected, f"{arm}/{cut}: foreign held capture")
    if cut in PRIVATE:
        ordinary = logical(run.native(native[0], cut), winners,
                           f"ORACLE/{cut}")
        require(ordinary == {**absent, **rows},
                f"{arm}/{cut}: selected native row differs from exact raw "
                "absence or byte-proved manifest winner")
    return absent


def checked_arm(run, arm, identity, manifest, native, held, nonparse,
                compare, holdout):
    selected = receipt_inventory(run, arm, identity, manifest, native,
                                 held, nonparse)
    winners, raw_p = check_raw(run, arm, native, selected, compare)
    restored = read_restore(run, arm, winners)
    for cut in ("raw-admission", "post-isolation", "before-restore"):
        if cut != "raw-admission":
            scope(run, arm, cut)
        held_rows(run, arm, cut, winners, raw=cut == "raw-admission",
                  restored=restored if cut == "before-restore" else None)
    absent = {cut: check_private(run, arm, cut, winners, restored, native,
                                 compare)
              for cut in ("post-isolation", *PRIVATE)}
    for ident, proof in restored.items():
        if proof["manifest_retained"]:
            require(any(ident not in absent[cut] for cut in PRIVATE),
                    f"{arm}: missing independent private s/w proof {ident!r}")
    # Reuse the common checker, after sealing every stream that it consumes.
    for name in ("holdout-clone-ids", "holdout-position-1-dispatch",
                 "late-complete-ids", "late-selected-ids",
                 "published-contracts",
                 "published-file_graph", "published-relations"):
        run.file(f"{arm}/{name}.ndjson")
    run.file(f"{arm}/holdout-position-1-ids.ndjson", optional=True)
    _, _, info = holdout["check_product"](run.scope / arm)
    # Final publication has no special accepts: selected rows must also equal
    # ordinary native publication, incl. nonrestorable absence on both arms.
    pub = {k: v["after_value"] for k, v in restored.items()
           if v["after_value"] is not None}
    require(logical(run.rows(f"{arm}/publication.ndjson"), winners, arm) == pub
            and logical(run.native(native[0], "publication"), winners,
                        "ORACLE/publication") == pub,
            f"{arm}: unsupported selected publication difference")
    receipts = {p: (r["key"], r["sha256"], r["payload_bytes"], r["input"])
                for p, r in selected.items()}
    return {"raw_p": raw_p, "receipts": receipts,
            "winners": winners, "private_absence": absent, "holdout": info}


def check(run, selection_path, *, native_revision, packet):
    """Both spills must independently pass; return exact cut inventories.

    Call with already hash-sealed SealedRun (ordinary supported D26).
    Never use this for mixed, another corpus, OFF, or publication waivers.
    The ordinary comparison of every other row remains mandatory.
    """
    identity, manifest, held, nonparse = selection(run, selection_path)
    compare = runpy.run_path(str(packet / "compare.py"))
    holdout = runpy.run_path(str(packet / "w3-holdout-check.py"))
    native = check_native(run, identity, manifest, held, nonparse,
                          native_revision)
    results = {arm: checked_arm(run, arm, identity, manifest, native, held,
                               nonparse, compare, holdout) for arm in ARMS}
    require(results["PRODUCT"] == results["PRODUCT-1"],
            "Product spill custody evidence differs")
    return results
