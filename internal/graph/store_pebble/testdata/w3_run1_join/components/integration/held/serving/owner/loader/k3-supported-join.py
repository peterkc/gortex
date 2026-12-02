"""Post-copy validation of the supported-only D26 K3 evidence."""

from collections import Counter
from dataclasses import dataclass
import gzip
import hashlib
import json
from pathlib import Path
import re
import runpy


HERE = Path(__file__).resolve().parent
HELD = HERE.parents[2]
INTEGRATION = HELD.parent
PACKET = INTEGRATION.parent / "packet-candidate"
CUSTODY = runpy.run_path(str(HELD / "offline-custody/supported-custody.py"))
SOURCES = runpy.run_path(str(INTEGRATION / "sources/supported_sources.py"))
PUBLICATION = runpy.run_path(str(INTEGRATION / "publication" /
                                 "k3-publication.py"))
COUNTERS = runpy.run_path(str(HELD / "serving-verifier/carried_counters.py"))
COMPARE = runpy.run_path(str(PACKET / "compare.py"))
SELECTION = HELD / "supported-held.json"
NATIVE_PIN = "1a742a090f940dfcd9469f7bebda56352fc5edf3"
PRODUCT_PIN = "c6cf37e113fcbce1e96c6afe3a5cc7175bbbe773"

K3 = runpy.run_path(str(PACKET / "k3.py"))
REGISTRY = runpy.run_path(str(PACKET / "k3" / "selected.py"))
require = K3["require"]
unique = K3["unique"]
same = K3["same"]
CUTS = ("pre-framework-1", "post-frameworks")
PRODUCTS = {"PRODUCT": 1048576, "PRODUCT-1": 1}
SCOPE = Path("receipts/U5/gortex-supported")
OWNER = {"provides", "consumes", "handles_route"}
BLOCKER = (
    "full serving verifier incomplete; diagnostic supported K3 has no credit"
)


def sha(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def parse(raw):
    return json.loads(raw, object_pairs_hook=unique)


@dataclass(frozen=True, slots=True)
class SealedRun:
    scope: Path
    hashes: dict

    def file(self, relative, *, optional=False):
        path = self.scope / relative
        expected = self.hashes.get(relative)
        if optional and expected is None:
            require(not path.exists() and not path.is_symlink(),
                    f"unsealed optional input: {relative}")
            return None
        require(expected is not None and not path.is_symlink()
                and path.is_file() and path.resolve(strict=True) == path
                and sha(path) == expected, f"wrong or unsealed: {relative}")
        return path

    def rows(self, relative, *, optional=False):
        path = self.file(relative, optional=optional)
        if path is not None:
            opener = gzip.open if path.suffix == ".gz" else Path.open
            with opener(path, "rb") as stream:
                for raw in stream:
                    yield parse(raw)

    def one(self, relative):
        value, = self.rows(relative)
        return value

    def native(self, receipt, name, *, empty=False):
        relative = f"ORACLE/{name}.ndjson"
        spec = receipt["streams"].get(name)
        path = self.file(relative, optional=empty and spec is None)
        if path is None:
            return
        require(spec is not None and spec["sha256"] == self.hashes[relative],
                f"native receipt does not bind {name}")
        count = 0
        with path.open("rb") as stream:
            for count, raw in enumerate(stream, 1):
                row = parse(raw)
                require(type(row) is list and len(row) == 3,
                        f"malformed native stream {name}:{count}")
                yield row
        require(type(spec["rows"]) is int and count == spec["rows"],
                f"native receipt row count differs: {name}")


def open_run(guest: Path, expected_sha: str) -> SealedRun:
    guest = guest.absolute()
    require(guest.name == "GUEST-SHA256SUMS" and guest.is_file()
            and guest.resolve(strict=True) == guest, "wrong guest seal path")
    raw = guest.read_bytes()
    require(hashlib.sha256(raw).hexdigest() == expected_sha,
            "wrong outer guest seal")
    entries = []
    prefix = SCOPE.as_posix() + "/"
    for line in raw.decode().splitlines():
        match = re.fullmatch(r"([a-f0-9]{64})  ([a-zA-Z0-9._/-]+)", line)
        require(match is not None, "malformed outer guest seal")
        digest, name = match.groups()
        require(all(p not in {"", ".", ".."} for p in name.split("/")),
                "aliased outer guest seal entry")
        entries.append((name, digest))
    hashes = {name[len(prefix):]: digest
              for name, digest in unique(entries).items()
              if name.startswith(prefix)}
    require(hashes and not any(name.startswith("ORACLE-") for name in hashes),
            "expected one ordinary supported ORACLE, no selected/direct arm")
    return SealedRun(guest.parent / SCOPE, hashes)


def accepted(rows, files):
    result = {}
    for tag, path, digest in rows:
        require(tag == "file" and path not in result
                and isinstance(digest, str) and files.get(path) == digest,
                f"unexpected accepted input: {path!r}")
        result[path] = digest
    require(result, "missing accepted inputs")
    return result


def tagged(rows, tag):
    return unique((key, value) for kind, key, value in rows if kind == tag)


def untype(row):
    kind, *rest = row
    if kind in {"map[string]interface {}", "[]interface {}"}:
        nil, payload = rest
        require(type(nil) is bool, "invalid typed nil flag")
        if kind.startswith("map"):
            require(type(payload) is dict, "invalid typed map")
            decoded = {k: untype(v) for k, v in payload.items()}
        else:
            require(type(payload) is list, "invalid typed slice")
            decoded = [untype(v) for v in payload]
        require(not nil or not decoded, "nonempty typed nil")
        return None if nil else decoded
    value, = rest
    require(type(kind) is str and kind, "invalid Go type name")
    return value


def check_native(run, manifest, identity, native_revision, held, nonparse):
    receipt = run.one("ORACLE/native-receipt.json")
    require(all(receipt[k] == v for k, v in identity.items())
            and receipt["revision"] == native_revision
            and "k3_selected" not in receipt and "stop" not in receipt
            and receipt["requested_path"] == "auto"
            and type(receipt["shadow"]) is bool
            and type(receipt["drained_edges"]) is int
            and (receipt["drained_edges"] > 0 if receipt["shadow"]
                 else receipt["drained_edges"] == 0), "wrong ordinary ORACLE")

    def read(name, *, empty=False):
        return run.native(receipt, name, empty=empty)

    files = accepted(read("accepted-inputs"), manifest["files"])
    events = list(read("native-events"))
    recipe = tagged(events, "recipe")["native"]
    require(all(recipe[k] == v for k, v in identity.items())
            and recipe["revision"] == native_revision
            and recipe["requested_path"] == "auto"
            and recipe["k1_c1"] is False and recipe["native_config"] is True
            and tagged(events, "path-selected")["cold"]["shadow"]
            is receipt["shadow"], "ORACLE recipe or route differs")
    drained = [value for tag, key, value in events
               if (tag, key) == ("shadow-drain-edge-batch", "edges")]
    require(all(type(n) is int and n > 0 for n in drained)
            and sum(drained) == receipt["drained_edges"], "unbound drain")
    cuts = tagged(events, "graph-cut")
    require(tuple(cuts) == ("native-raw-live", "after-main", *CUTS,
                            "publication"), "incomplete ordinary native cuts")
    walk = {path: v["language"] for path, v in
            tagged(events, "walk-admitted").items()}
    parsed = tagged(events, "parse-output")
    langs = {path: v["language"] for path, v in parsed.items()}
    live = REGISTRY["LIVE"]
    parsed_totals = dict(Counter(langs.values()))
    walk_totals = dict(Counter(walk.values()))
    require(files.keys() == parsed.keys() == walk.keys()
            and all(parsed[p]["sha256"] == d for p, d in files.items())
            and set(walk.values()) <= (live | {"tsx", "jsx"}
                                      | {v["effective_language"]
                                         for v in held.values()})
            and same(parsed_totals, receipt["parsed_languages"])
            and same(walk_totals, receipt["admitted_languages"])
            and all(receipt[f"{s}_files"] == len(files)
                    for s in ("accepted", "admitted", "parsed")),
            "incomplete native admission census")
    CUSTODY["exact_deferred"](langs, files, held, nonparse, "ORACLE")
    facts = list(read("native-parse-facts"))
    require(tagged(facts, "raw-parse-sidecar").keys() == files.keys()
            and all(files.get(p) == v["sha256"] for p, v in
                    tagged(facts, "prepared-source").items()),
            "native parse facts not bound to accepted inputs")
    trace = REGISTRY["index"](read("native-k3-trace"))
    require(all(tag in {"schema", "record", "occurrence", "election",
                        "registry-complete"} for tag, _ in trace)
            and same(trace[("schema", "native")], {
                "schema": REGISTRY["SCHEMA"], "selected": False,
                "scope": "supported", "corpus": "gortex",
                "manifest_sha256": identity["manifest_sha256"],
                "revision": native_revision,
            }), "wrong ordinary native K3 trace")
    empty = same(trace[("registry-complete", "all")], {"ids": 0, "records": 0})
    logical = K3["graph"](list(read(K3["NATIVE_BATCH"], empty=empty)))
    typed = REGISTRY["index"](read("native-k3-typed", empty=empty))
    ids = REGISTRY["verify_registry"](trace, logical, typed)
    require(all(same(untype(typ), logical[k]["meta"])
                for k, typ in typed.items()), "native typed payload differs")
    records = [v for (tag, _), v in trace.items()
               if tag in {"record", "occurrence"}]
    require(all(same(untype(v["typed_meta"]), v["contract"].get("meta"))
                and (v["contract"]["file_path"] in files
                     or (v["contract"]["file_path"] == "go.mod"
                         and v["contract"]["type"] == "dependency"
                         and "go.mod" in manifest["files"]))
                for v in records), "unbound native registry source or type")
    require(not any(v["contract"]["file_path"] in held for v in records)
            and not any(v["file_path"] in held for v in logical.values()),
            "held contract source requires an independent selected registry")
    return receipt, files, langs, logical, typed, ids, cuts, events


def focus(rows, contract_ids):
    out = []
    counts = Counter()
    for family, key, value in rows:
        counts[family] += 1
        if family == "N":
            is_contract = (value["kind"] == "contract"
                           and value.get("language") == "contract")
            match = key in contract_ids or is_contract
        elif family == "E":
            match = key[1] in OWNER and (
                key[2] in contract_ids or
                "contract_owner_type" in (value.get("meta") or {}))
        else:
            raise ValueError(f"unexpected graph cut family: {family!r}")
        if match:
            out.append(((family, REGISTRY["key"](key)), value))
    return unique(out), counts


def private_keys(ids, graph, key_strings):
    """Expected presence of Product private primaries and exact own indexes."""
    wanted = {}
    for cid, path in ids.items():
        wanted[key_strings(b"N", cid)] = None  # Hash-bound by overlay journal.
        wanted[key_strings(b"F", path, cid)] = cid.encode()
        wanted[key_strings(b"R", "", cid)] = cid.encode()
        wanted[key_strings(b"Mr", cid, "", "contract", cid)] = None
    absent = set()
    for tag, key in graph:
        if tag == "E":
            primary = (key_strings(b"E\x01", *key[:4])
                       + (key[4] ^ (1 << 63)).to_bytes(8, "big"))
            absent.add(primary)
            absent.add(key_strings(b"E\x02", key[2]) + primary)
    return wanted, absent


def overlay_key_id(key):
    """Read only pending node and index key fields touched by the overlay."""
    if key[:1] == b"N":
        fields, tail = 1, key[1:]
    elif key[:1] in {b"F", b"R"}:
        fields, tail = 2, key[1:]
    elif key[:2] == b"Mr":
        fields, tail = 4, key[2:]
    elif key[:2] == b"M\x02":
        fields, tail = 2, key[2:]
    else:
        return None
    for _ in range(fields):
        ident, tail = COUNTERS["key_string"](tail)
    require(not tail, "wrong pending overlay index key")
    return ident


def private_physical(rows, ids, graph, key_strings):
    wanted, absent = private_keys(ids, graph, key_strings)
    found = {}
    journal = {}
    # Ordered g~ rows follow the overlay primaries and indexes. Keep only
    # the live digests for elected IDs; other rows are not an undo target.
    live = {}
    id_bytes = {cid.encode() for cid in ids}
    last = b""
    for hexkey, value in rows:
        raw = bytes.fromhex(hexkey)
        require(raw > last and raw.hex() == hexkey,
                "duplicate or out-of-order private physical key")
        last = raw
        require(raw not in absent, "withheld contract edge/index is physical")
        if overlay_key_id(raw) in id_bytes:
            payload = CUSTODY["b64"](value)
            live[raw] = hashlib.sha256(b"\x01" + payload).digest()
            if raw in wanted:
                found[raw] = payload
        elif raw.startswith(b"g~"):
            journal[raw[2:]] = CUSTODY["b64"](value)
    require(found.keys() == wanted.keys() <= journal.keys(),
            "private primary/index or overlay journal missing")
    missing_digest = hashlib.sha256(b"").digest()
    for k, payload in journal.items():
        require(overlay_key_id(k) in id_bytes
                and len(payload) >= 32
                and (len(payload) == 32 or payload[32] == 1)
                and payload[:32] == live.get(k, missing_digest),
                f"private overlay journal bytes differ: {k.hex()}")
        # A displaced old index may be deleted; every live journal key
        # must be one of the four exact per-ID overlay keys.
        require(k in wanted or k not in live,
                f"foreign live overlay journal key: {k.hex()}")
    for k, value in found.items():
        require(wanted[k] is None or wanted[k] == value,
                f"private index bytes differ: {k.hex()}")
    for cid in ids:
        n = found[key_strings(b"N", cid)]
        name = found[key_strings(b"Mr", cid, "", "contract", cid)]
        require(n and name == cid.encode() + len(n).to_bytes(8, "big"),
                f"private exact name candidate size differs: {cid!r}")


def check_product(run, arm, identity, native, key_strings):
    _, files, langs, logical, typed, ids, _, events = native
    def read(name, *, optional=False):
        return run.rows(f"{arm}/{name}", optional=optional)

    def one(name):
        return run.one(f"{arm}/{name}.ndjson")

    product = one("product-input")
    complete = one("product-complete")
    spill = [v["spill_threshold"] for v in read("stage-results.ndjson")]
    require(all(product[k] == v for k, v in identity.items())
            and product["request"]["Witness"]["Profile"] == "full"
            and complete["complete"] is True
            and complete["stages"] == "AQIDBgQF"
            and all(type(v) is int and v == PRODUCTS[arm] for v in spill)
            and spill, f"foreign or incomplete Product arm: {arm}")
    require(accepted(read("accepted-inputs.ndjson"), files) == files,
            f"accepted cohort differs: {arm}")
    owners = unique((r["input"]["Path"], r["sha256"])
                    for r in read("owner-inputs.ndjson"))
    census = one("census")
    require(owners == files and census["by_path"] == langs
            and census["origins"].keys() == files.keys()
            and set(census["origins"].values()) == files.keys()
            and same(census["by_id"], dict(Counter(langs.values())))
            and type(census["admitted"]) is int
            and type(product["admitted"]) is int
            and census["admitted"] == product["admitted"] == len(files),
            f"incomplete Product census: {arm}")
    names = {"accepted-inputs.ndjson", "parse-receipts.ndjson",
             "source-extraction-events.ndjson"}
    stream_index = unique((r["file"], r)
                          for r in read("stream-digests.ndjson"))
    require(stream_index.keys() == names,
            f"Product stream index differs: {arm}")
    for name, item in stream_index.items():
        path = run.file(f"{arm}/{name}")
        require(item["present"] is True
                and path.stat().st_size == item["bytes"]
                and item["sha256"] == run.hashes[f"{arm}/{name}"],
                f"unbound Product evidence: {arm}/{name}")
    receipts = unique((r["input"]["Path"], r["base"]["EffectiveLanguage"])
                      for r in read("parse-receipts.ndjson"))
    require(receipts == langs, f"Product parse receipt census differs: {arm}")
    # D72 holds were verified independently for this exact arm by custody.
    early = unique((v["cut"], v["ids"])
                   for v in read("early-contract-ids.ndjson"))
    clone = one("holdout-clone-ids")
    dispatch = one("holdout-position-1-dispatch")
    require(early == dict.fromkeys(("before-clones", CUTS[0]), ids)
            and clone == dispatch["ids"] == ids
            and type(dispatch["selected"]) is bool,
            "early ID/owner maps differ")
    consumer_path = f"{arm}/holdout-position-1-ids.ndjson"
    if dispatch["selected"]:
        require(run.one(consumer_path) == ids,
                "position-1 consumer differs from dispatch")
    else:
        require(run.file(consumer_path, optional=True) is None,
                "unselected position 1 performed a store read")
    late = [K3["id_set"](list(read(f"late-{cut}-ids.ndjson")))
            for cut in ("complete", "selected")]
    require(late[0] == set(ids), "early vs late-complete IDs differ")
    require(late[1] == late[0],
            "nonidentity D83 projection on supported inputs")
    batch = list(read("contract-batches.ndjson", optional=not logical))
    require(not any(f == "omission" for f, _, _ in batch),
            "unexpected D83 omission")
    require(K3["same_rows"](logical, K3["graph"](batch, product=True)),
            "Product graph differs from native prewrite")
    product_types = REGISTRY["index"]((f, k, v["meta_types"])
                                      for f, k, v in batch if f in {"N", "E"})
    require(K3["same_rows"](typed, product_types),
            "Product typed graph differs")
    election = list(read("contract-trace.ndjson", optional=not ids))
    K3["_check_election"](election, logical)
    sources = list(read("holdout-early-sources.ndjson"))
    source_tags = {"root-dependencies", "constant-refresh", "post-main-DI",
                   "pre-router-join", "post-router-join"}
    require(all(tag in source_tags for tag, _, _ in sources),
            "unknown Product early source")
    for source in ("pre-router-join", "post-router-join"):
        _, = tagged(sources, source).values()
    owners = {}
    post = tagged(sources, "post-router-join")[""]["records"] or []
    for record in sorted(post, key=K3["_record_order"]):
        owners.setdefault(record["id"], record["file_path"])
    require(owners == ids, "Product post-router source owners differ")
    sealed, _ = focus(read("published-contracts.ndjson"), ids)
    sealed_ids = {k for f, k in sealed if f == "N"}
    require(late[1] == sealed_ids, "D83-selected vs sealed IDs differ")
    require(K3["same_rows"](logical, sealed), "Product sealed graph differs")
    relations, _ = focus(read("published-relations.ndjson"), ids)
    seeds = tagged(events, "k3-root-seeds")["go.mod"] or []
    root_rows = unique((("N", row["id"]), row) for row in seeds)
    require(K3["same_rows"](relations, root_rows),
            "sealed Relations differs from ordinary dependency seeds")
    overlay = {("N", k): K3["overlay"](k, p) for k, p in ids.items()}
    for cut in CUTS:
        result, _ = focus(read(f"{cut}.ndjson"), ids)
        require(K3["same_rows"](result, overlay),
                f"{arm}: wrong overlay at {cut}")
        private_physical(read(f"{cut}-physical.ndjson.gz"), ids, logical,
                         key_strings)


NEGATIVE_ID = "w3-k3-negative::never-admitted"
NATIVE_QUERIES = "native-k3-private-queries"


def complete_graph(rows, name):
    """Keep exact logical values; index identities without rewriting rows."""
    def entries():
        for family, key, value in rows:
            ident = CUSTODY["graph_key"](family, key)
            fields = ("from", "kind", "to", "file_path", "line")
            require(type(value) is dict and (
                value.get("id") == key if family == "N" else
                same([value.get(k) for k in fields], key)),
                f"{name}: graph identity differs")
            yield ident, value
    return unique(entries())


def query_rows(rows, route, ids, queries, name):
    """Queries are reads of the same arm/cut, not equal to another arm.

    Go map walks and name/adjacency result order are not a row contract;
    exact payload multiplicity is. Empty adjacency is [] only in native,
    null in Product. Node lookups use native nil slices for empty sets.
    """
    nodes = {key: value for (family, key), value in rows.items()
             if family == "N"}
    cohort = {key: val["file_path"] for key, val in nodes.items()
              if val["kind"] == "contract"}
    require(cohort == ids, f"{name}: query owner cohort differs")
    require(NEGATIVE_ID not in nodes, f"{name}: negative node admitted")
    paths = set(ids.values())
    names = {cid: [] for cid in ids}
    files = {path: [] for path in paths}
    repo = []
    counts = Counter()
    kinds, langs = Counter(), Counter()
    for node in nodes.values():
        if node.get("name") in names:
            names[node["name"]].append(node)
        if node.get("file_path") in files:
            files[node["file_path"]].append(node)
        if (node.get("repo_prefix", "") == "" and
                node.get("language", "") == "contract"):
            repo.append(node)
        # In-memory Graph.Stats excludes proxy nodes; SQLite stats do not
        # mint proxies. Product's observer visits every actual primary.
        if route == "shadow" and node.get("stub") and node.get("origin"):
            continue
        counts["total_nodes"] += 1
        kinds[node["kind"]] += 1
        lang = node.get("language", "")
        if lang or route == "direct":
            langs[lang] += 1
    adjacency = {(side, cid): [] for cid in ids for side in ("in", "out")}
    for (family, key), value in rows.items():
        if family != "E":
            continue
        counts["total_edges"] += 1
        for side, endpoint in (("in", key[2]), ("out", key[0])):
            if endpoint in ids:
                adjacency[(side, endpoint)].append([list(key), value])
    scalars = {("point", cid): nodes[cid] for cid in ids}
    scalars.update({
        ("stats", ""): {"total_nodes": counts["total_nodes"],
                        "total_edges": counts["total_edges"],
                        "by_kind": dict(kinds), "by_language": dict(langs)},
        ("missing", NEGATIVE_ID): None,
        ("complete", ""): {"ids": len(ids), "paths": len(paths)},
    })
    if route == "direct":
        scalars[("sqlite-integrity", "")] = "ok"
    lists = {("name", key): val for key, val in names.items()}
    lists.update({("file", key): val for key, val in files.items()})
    lists[("repo-language", "")] = repo
    lists.update(adjacency)
    require(queries.keys() == scalars.keys() | lists.keys(),
            f"{name}: incomplete/foreign private query inventory")
    for key, value in scalars.items():
        require(same(queries[key], value), f"{name}: wrong query {key!r}")
    for key, value in lists.items():
        actual = queries[key]
        if not value:
            native_adj = key[0] in {"in", "out"} and route != "product"
            empty = [] if native_adj else None
            require(same(actual, empty), f"{name}: wrong empty query {key!r}")
        else:
            require(type(actual) is list and
                    Counter(map(K3["encode"], actual)) ==
                    Counter(map(K3["encode"], value)),
                    f"{name}: wrong query values {key!r}")


def check_private_queries(run, native):
    receipt, _, _, _, _, ids, cuts, _ = native
    route = "shadow" if receipt["shadow"] else "direct"
    want_type = "*graph.Graph" if route == "shadow" else "*store_sqlite.Store"
    queries = {cut: {} for cut in CUTS}
    for tag, key, value in run.native(receipt, NATIVE_QUERIES):
        require(type(key) is list and len(key) == 2 and key[0] in CUTS
                and type(key[1]) is str and type(tag) is str,
                "foreign native private query key")
        cut, ident = key
        require((tag, ident) not in queries[cut], "duplicate native query")
        queries[cut][tag, ident] = value
    for cut in CUTS:
        rows = complete_graph(run.native(receipt, cut), f"ORACLE/{cut}")
        counts = Counter(family for family, _ in rows)
        require(cuts[cut]["type"] == want_type and
                same(cuts[cut]["nodes"], counts["N"]) and
                same(cuts[cut]["edges"], counts["E"]),
                f"ORACLE/{cut}: native route/cut census differs")
        query_rows(rows, route, ids, queries[cut], f"ORACLE/{cut}")
        del rows
        for arm in PRODUCTS:
            name = f"{arm}/{cut}"
            rows = complete_graph(run.rows(f"{name}.ndjson"), name)
            capture = unique(((tag, key), value) for tag, key, value in
                             run.rows(f"{arm}/k3-{cut}-queries.ndjson"))
            query_rows(rows, "product", ids, capture, name)
            del rows


def check_held_binding(run, custody, held):
    require(custody.keys() == PRODUCTS.keys(), "missing or foreign D72 spill")
    for arm, proof in custody.items():
        require(proof["receipts"].keys() == held.keys() and
                proof["private_absence"].keys() ==
                {"post-isolation", "after-main", *CUTS},
                f"{arm}: missing D72 custody inventory")
        # Re-bind the returned same-arm proof to the sealed parse receipts;
        # equality between arms alone would admit identical foreign proof.
        expected = unique((r["input"]["Path"], (r["key"], r["sha256"],
                           r["payload_bytes"], r["input"]))
                          for r in run.rows(f"{arm}/parse-receipts.ndjson")
                          if r["input"]["Path"] in held)
        require(same(proof["receipts"], expected),
                f"{arm}: foreign D72 held receipt binding")
        winners = unique(
            (CUSTODY["graph_key"](r["family"], r["key"]), r)
            for r in run.rows(f"{arm}/holdout-raw-winners.ndjson.gz"))
        require(K3["same_rows"](proof["winners"], winners),
                f"{arm}: foreign D72 raw winner")
        for cut, absence in proof["private_absence"].items():
            live = CUSTODY["logical"](run.rows(f"{arm}/{cut}.ndjson"),
                                      winners, f"{arm}/{cut}")
            expected = {k: row["value"] for k, row in winners.items()
                        if k not in live}
            require(K3["same_rows"](absence, expected),
                    f"{arm}/{cut}: incomplete or foreign D72 absence")
    require(custody["PRODUCT"] == custody["PRODUCT-1"],
            "Product spills have conflicting D72 proof")


def check_publication_binding(run, publication, expected_sha, native, checked):
    receipt = native[0]
    expected = {
        "guest_sha256": expected_sha,
        "manifest_sha256": run.hashes["manifest.json"],
        "native_route": "shadow" if receipt["shadow"] else "direct",
        "native_revision": NATIVE_PIN, "product_revision": PRODUCT_PIN,
        "spill_thresholds": PRODUCTS,
    }
    require(type(publication) is dict and all(
        k in publication and same(publication[k], v)
        for k, v in expected.items()), "wrong terminal publication binding")
    # The helper proves these itself by executing the comparators. Bind the
    # summary back to this exact scope, and require both same-arm results.
    inputs = publication.get("inputs_sha256", {})
    prefix = SCOPE.as_posix() + "/"
    required = {"manifest.json", "ORACLE/native-receipt.json"}
    required.update(f"{arm}/{name}" for arm in PRODUCTS for name in (
        "publication.ndjson", "publication-physical.ndjson.gz",
        "product-input.ndjson", "stage-results.ndjson"))
    require(type(inputs) is dict and all(
        name in run.hashes and inputs.get(prefix + name) == run.hashes[name]
        for name in required) and all(
        run.hashes.get(name[len(prefix):]) == digest
        for name, digest in inputs.items() if name.startswith(prefix)),
        "foreign or incomplete terminal input seal")
    require(publication.get("ordinary", {}).keys() == {
        f"{arm}-{cut}" for arm in PRODUCTS
        for cut in ("after-main", "publication")},
        "missing ordinary terminal cut proof")
    checks = [publication.get("c5"), publication.get("physical"),
              *publication["ordinary"].values()]
    require(all(type(v) is dict and type(v.get("exit")) is int and
                v["exit"] == 0 and
                re.fullmatch(r"[a-f0-9]{64}", v.get("summary_sha256", ""))
                for v in checks), "missing or conflicting terminal proof")
    serving = publication.get("serving", {})
    require(type(serving) is dict and serving.keys() == PRODUCTS.keys() and
            same(serving, checked), "missing/conflicting serving result")
    # No full-serving success ABI exists yet. This is a structural check
    # only, and MUST NOT be used to construct a credited K3Cut.


def _join(guest, expected_sha, *, native_revision, product_revision,
          selection, custody_check, source_check, publication_check,
          verify_serving):
    """Diagnostic orchestration. Only tests inject dependencies here."""
    require((native_revision, product_revision) == (NATIVE_PIN, PRODUCT_PIN),
            "wrong approved revisions")
    run = open_run(guest, expected_sha)
    manifest = run.one("manifest.json")
    identity, manifest_files, held, nonparse = CUSTODY["selection"](
        run, selection)
    require(manifest_files == manifest["files"] and len(held) == 6
            and len(nonparse) == 4, "wrong supported selector")
    native = check_native(run, manifest, identity, native_revision, held,
                          nonparse)
    receipt, _, _, logical, _, ids, cuts, _ = native
    # Bind same-arm custody independently, never derive holds from output
    # mismatches or accept rows merely because two spill arms agree.
    custody = custody_check(run, selection, native_revision=native_revision,
                            packet=PACKET)
    check_held_binding(run, custody, held)
    for cut in CUTS:
        rows, counts = focus(run.native(receipt, cut), ids)
        require(K3["same_rows"](logical, rows), f"native cut differs at {cut}")
        require(counts["N"] == cuts[cut]["nodes"]
                and counts["E"] == cuts[cut]["edges"],
                "native cut count differs")
    source_proofs = {}
    for arm in PRODUCTS:
        check_product(run, arm, identity, native, COMPARE["key_strings"])
        source_proofs[arm] = source_check(run, native, manifest, arm, ids)
        fields = {"root_occurrences", "constant_lookups", "di_occurrences",
                  "non_di_provides_consumes", "mount_facts", "mount_rewrites"}
        require(source_proofs[arm].keys() == fields and all(
            type(n) is int and n >= 0 for n in source_proofs[arm].values()),
            f"{arm}: missing four-source proof")
    require(same(source_proofs["PRODUCT"], source_proofs["PRODUCT-1"]),
            "Product four-source observations conflict")
    check_private_queries(run, native)
    checked = {}

    def serving_callback(arm, path):
        require(arm in PRODUCTS and arm not in checked and path.name == arm,
                "foreign or duplicate serving callback")
        for name in ("publication.ndjson", "stage-results.ndjson"):
            require(sha(path / name) == run.hashes[f"{arm}/{name}"],
                    f"{arm}: foreign staged serving input")
        proof = verify_serving(arm, path)
        # No production serving result ABI is available. The only allowed
        # positive callback in this *diagnostic* join is the explicit test
        # sentinel. A real complete verifier will need owner integration.
        fixture_marker = {"status": "FIXTURE-ONLY", "arm": arm,
                          "fixture_input_sha256":
                              run.hashes[f"{arm}/publication.ndjson"]}
        require(same(proof, fixture_marker),
                f"{arm}: missing/partial or foreign serving result")
        checked[arm] = parse(K3["encode"](proof))
        return proof

    publication = publication_check(
        run, guest=guest, expected_sha=expected_sha,
        native_revision=native_revision, product_revision=product_revision,
        verify_serving=serving_callback)
    check_publication_binding(run, publication, expected_sha, native, checked)
    # Even the fixture path returns the ordinary existing projection only,
    # never a credited proof class or a selector for the comparator.
    return run, K3["_projection"](logical, logical, set())


def load(guest, expected_sha, *, native_revision, product_revision):
    """Real path: fixed independent helpers, no injection and no credit."""
    _join(Path(guest), expected_sha, native_revision=native_revision,
          product_revision=product_revision, selection=SELECTION,
          custody_check=CUSTODY["check"],
          source_check=SOURCES["check_sources"],
          publication_check=PUBLICATION["check_publication"],
          verify_serving=COUNTERS["verify_serving"])
    # Missing owner-supplied complete verifier and proof ABI. Never make
    # a returned nonempty dict or the fixture projection into credit.
    require(False, BLOCKER)
