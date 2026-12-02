"""Offline supported D26 four-source checks; no I/O except sealed readers.

Call check_sources(run, native, manifest, arm, ids) once per Product arm.
The loader must first check run/pin/receipt/arm identities, complete graph
and source stream hashes, accepted cohort and parse receipt binding. This
module does not grant a comparison class or cover publication/private queries.
"""

import base64
from collections import Counter
import json
import math
import re
import struct


ARMS = {"PRODUCT", "PRODUCT-1"}
GATE = {"fastapi/flask", "express", "nestjs"}
ROUTERS = GATE | {"flask", "gin/echo/chi", "spring", "rails", "laravel",
                  "axum", "fiber", "vapor", "actix"}
SCOPE = ("repo_prefix", "workspace_id", "project_id")
RECORD = ("id", "type", "role", "file_path", "symbol_id", "line")
ROUTE_META = {"framework", "method", "path", "original_path", "route_kind",
              "path_param_names", "route_prefix_joined"}
ENDPOINT_META = ROUTE_META | {"topic", "queue", "subject", "channel",
                              "event", "broker", "protocol", "path_params", "subtree"}


def require(condition, message):
    if not condition:
        raise ValueError("K3 sources STOP: " + message)


def encoded(value):
    return json.dumps(value, sort_keys=True, allow_nan=False,
                      separators=(",", ":"), ensure_ascii=False)


def same(left, right):
    return encoded(left) == encoded(right)


def seq(value):
    require(value is None or type(value) is list, "expected list or Go nil")
    return value if value is not None else []


def obj(value):
    require(value is None or type(value) is dict, "expected map or Go nil")
    return value if value is not None else {}


def index(pairs, name):
    result = {}
    for key, value in pairs:
        require(key not in result, f"duplicate {name}: {key}")
        result[key] = value
    return result


def tagged(rows, tag):
    return index(((k, v) for t, k, v in rows if t == tag), tag)


def event(rows, tag, key):
    result = tagged(rows, tag)
    require(set(result) == {key}, f"missing/foreign {tag}")
    return result[key]


def position(rows, tag, key):
    found = [i for i, (t, k, _) in enumerate(rows) if (t, k) == (tag, key)]
    require(len(found) == 1, f"missing/ambiguous order: {tag}/{key}")
    return found[0]


def digest_hex(value):
    require(type(value) is str and re.fullmatch(r"[0-9a-f]{64}", value),
            "malformed digest")
    return value


def digest_bytes(value):
    require(type(value) is list and len(value) == 32
            and all(type(b) is int and 0 <= b <= 255 for b in value),
            "malformed Go digest")
    return bytes(value).hex()


def bits(value):
    require(type(value) in (float, int) and math.isfinite(value),
            "malformed numeric confidence")
    return struct.unpack(">Q", struct.pack(">d", value))[0]


def record_projection(row, fields):
    require(type(row) is dict and all(k in row for k in RECORD),
            "malformed contract record")
    require(all(type(row[k]) is str for k in RECORD[:-1])
            and row["id"] and row["file_path"]
            and type(row["line"]) is int and row["line"] >= 0
            and all(row.get(k, "") == "" for k in SCOPE),
            "foreign or malformed contract identity")
    meta = obj(row.get("meta"))
    return [*[row[k] for k in RECORD],
            {k: meta[k] for k in fields if k in meta}]


def bag(rows, fields):
    return Counter(encoded(record_projection(r, fields)) for r in seq(rows))


def graph(rows):
    nodes, edges = [], []
    for family, key, row in rows:
        if family == "N":
            require(type(key) is str and row["id"] == key, "node identity")
            nodes.append((key, row))
        elif family == "E":
            key = tuple(key)
            require(key == edge_key(row), "edge key/value identity")
            edges.append((key, row))
        else:
            raise ValueError("K3 sources STOP: foreign graph family")
    return index(nodes, "graph N"), index(edges, "graph E")


def edge_key(row):
    k = tuple(row[f] for f in ("from", "kind", "to", "file_path", "line"))
    require(all(type(v) is str for v in k[:4]) and type(k[4]) is int,
            "malformed edge key")
    return k


def check_root(events, early, inputs, manifest, owner, request, native_main,
               product_main):
    native = event(events, "k3-supported-native-root", "go.mod")
    product = event(inputs, "root", "go.mod")
    root_sha = digest_hex(manifest["files"]["go.mod"])
    require(native["sha256"] == root_sha and type(native["frozen"]) is bool
            and obj(native["tracked"]) == {} and obj(product["tracked"]) == {},
            "root manifest or tracked map differs")
    root_digest = digest_hex(native["blake3"])
    require(product["checked"] is True and product["present"] is True
            and product["path"] == "go.mod" and product["blake3"] == root_digest,
            "root consumer is not checked against native bytes")
    witness = request["Witness"]["FrozenInputs"]
    require(digest_bytes(witness) != "0" * 64
            and same(witness, product["frozen_inputs"]), "root witness drift")
    # rebuildGoManifestFact = 11; path is []byte encoded as base64.
    rows = [r for r in owner if r["kind"] == 11
            and base64.b64decode(r["path"], validate=True) == b"go.mod"]
    require(len(rows) == 1, "missing/duplicate checked root sidecar row")
    row = rows[0]
    require(row["present"] is True and digest_bytes(row["digest"]) == root_digest,
            "owner root digest/presence differs")
    config = obj(row.get("config"))
    deps, records = seq(product["deps"]), seq(product["records"])
    require(same(deps, seq(config.get("direct_deps"))) and
            same(records, seq(config.get("contract_deps"))),
            "owner/consumer root dependencies differ")
    native_records = seq(event(events, "k3-root-dependencies", "go.mod"))
    expected = []
    prior_line = 0
    for r in native_records:
        meta = r["meta"]
        item = {"module": meta["module"], "version": meta["version"],
                "line": r["line"]}
        require(r["id"] == "dep::" + item["module"] and item["module"]
                and type(item["version"]) is str and item["version"]
                and r["file_path"] == "go.mod" and r["type"] == "dependency"
                and r["role"] == "consumer" and r["symbol_id"] == ""
                and all(r.get(k, "") == "" for k in SCOPE)
                and r["confidence"] == 1 and r["line"] > prior_line,
                "malformed ordered native dependency occurrence")
        prior_line = r["line"]
        expected.append(item)
    require(same(records, expected) and deps == sorted({r["module"]
            for r in records}) and same(deps, seq(event(early,
            "root-dependencies", "go.mod"))), "root dependency records differ")
    require(position(events, "k3-supported-native-root", "go.mod") <
            position(events, "k3-root-dependencies", "go.mod") <
            position(events, "k3-root-seeds", "go.mod") <
            position(events, "graph-cut", "after-main"), "root cut order")
    seeds = seq(event(events, "k3-root-seeds", "go.mod"))
    wanted = {"dep::" + d for d in deps}
    require({s["id"] for s in seeds} == wanted and
            Counter(s["id"] for s in seeds) == Counter(r["id"] for r in
            native_records), "root seed occurrence census differs")
    for s in seeds:
        cid = s["id"]
        require(s["name"] == cid and s["kind"] == "contract"
                and s["language"] == "contract" and s["file_path"] == "go.mod"
                and s["meta"] == {"type": "dependency", "role": "consumer"}
                and all(s.get(k, "") == "" for k in SCOPE)
                and same(s, native_main[0].get(cid))
                and same(s, product_main[0].get(cid)), "root seed bytes differ")
    return len(records)


def constant_key(key, files):
    require(type(key) is list and len(key) == 3 and key[0] in files
            and key[1] == "" and type(key[2]) is str and key[2]
            and key[2] == key[2].strip(), "foreign constant lookup")
    return tuple(key)


def vote(key, candidates, answer, parse_graph):
    nodes = parse_graph[0]
    file, _, name = key
    expected = {cid: n["file_path"] for cid, n in nodes.items()
                if n["kind"] == "constant" and n["name"] == name}
    require({cid: path for cid, (path, _) in candidates.items()} == expected,
            "constant candidate identity/census differs")
    local = {v for path, v in candidates.values() if path == file and v}
    all_values = {v for _, v in candidates.values() if v}
    # Native's same-file miss falls through to the repo tier, which cannot
    # become unique after a conflict in that subset.
    values = local if len(local) == 1 else all_values
    resolved = next(iter(values)) if len(values) == 1 else ""
    require(answer == resolved, "constant answer differs from votes")
    return candidates, answer


def native_votes(events, files, parse_graph):
    out = {}
    for tag, raw_key, v in events:
        if tag != "k3-supported-native-constant":
            continue
        key = constant_key(raw_key, files)
        require(v["read_error"] is False and type(v["answer"]) is str
                and v["found"] is bool(v["answer"]), "native constant read")
        values = obj(v["values"])
        candidates = index(((c["id"], (c["file_path"], values.get(c["id"])))
                            for c in seq(v["candidates"])), "constant candidate")
        require(values.keys() <= candidates.keys() and all(type(x) is str
                for x in values.values()), "foreign native constant value")
        out.setdefault(key, []).append(vote(key, candidates, v["answer"],
                                           parse_graph))
    return out


def product_votes(inputs, files, parse_graph):
    out = {}
    active = None
    candidates = {}
    for tag, raw_key, v in inputs:
        if tag not in {"constant-begin", "constant-candidate", "constant"}:
            continue
        key = constant_key(raw_key, files)
        if tag == "constant-begin":
            require(active is None and v is None, "constant begin boundary")
            active, candidates = key, {}
        elif tag == "constant-candidate":
            require(active == key and v["read_error"] is False and
                    v["id"] not in candidates and
                    (v["value"] is None or type(v["value"]) is str),
                    "Product constant candidate/read boundary")
            candidates[v["id"]] = (v["file"], v["value"])
        else:
            require(active == key and v["read_error"] is False
                    and type(v["answer"]) is str, "constant end boundary")
            out.setdefault(key, []).append(vote(key, candidates, v["answer"],
                                               parse_graph))
            active = None
    require(active is None, "unfinished Product constant lookup")
    return out


def check_constants(events, early, inputs, files, langs, receipts,
                    native_raw, product_raw):
    native = native_votes(events, files, native_raw)
    product = product_votes(inputs, files, product_raw)
    require(native.keys() == product.keys(), "constant asked names differ")
    for key, votes in native.items():
        require(len(votes) == len(product[key]) and
                all(same(v, votes[0]) for v in votes + product[key]),
                "constant vote/result/multiplicity differs")
    refresh = tagged(events, "k3-refreshed-file")
    replay = tagged(events, "constant-contract-replay-source")
    rerecord = tagged(events, "constant-contract-refreshed-records")
    require(refresh.keys() == replay.keys() == rerecord.keys() ==
            {k[0] for k in native}, "native refresh cohort differs")
    complete = position(events, "contract-registry-after-constant-refresh", "all")
    for i, (tag, key, _) in enumerate(events):
        if tag == "k3-supported-native-constant":
            require(i < position(events, "constant-contract-replay-source", key[0]) < complete,
                    "constant lookup not in actual refresh turn")
    require(complete < position(events, "k3-supported-native-root", "go.mod"),
            "constant refresh cut order")
    registry = seq(event(events, "contract-registry-after-constant-refresh", "all"))
    for path in refresh:
        row = replay[path]
        require(row["nil"] is False and row["sha256"] == files[path]
                and row["language"] == langs[path]
                and same(refresh[path], rerecord[path])
                and position(events, "k3-refreshed-file", path) < complete,
                "native refreshed source or records differ")
        # Registry.All keeps the first row per ID/path/symbol/role.
        representatives = {}
        for r in seq(refresh[path]):
            k = tuple(r[f] for f in ("id", "file_path", "symbol_id", "role"))
            representatives.setdefault(k, r)
        require(bag(list(representatives.values()), ENDPOINT_META) ==
                bag([r for r in registry if r["file_path"] == path], ENDPOINT_META),
                "native refreshed records not in completed registry")
    source = tagged(early, "constant-refresh")
    require(source.keys() == receipts.keys() == files.keys(),
            "missing checked Product early source inventory")
    requested = Counter()
    for path, row in source.items():
        facts = receipts[path]["contract_facts"]
        require(type(facts) is dict and
                same(seq(row["questions"]), seq(facts["Questions"])) and
                same(seq(row["raw_records"]), seq(facts["Records"])),
                "Product questions/raw records not checked")
        raw, answers = seq(row["raw_records"]), seq(row["answers_as_records"])
        questions = seq(row["questions"])
        # The native trace names a lookup, not its AST/question position.
        # More than one possible site for a name cannot establish site custody.
        prior = 0
        for q in questions:
            rec = q["Record"]
            require(q["Kind"] in {"go_route", "topic", "http_client"}
                    and type(q["Position"]) is int
                    and prior <= q["Position"] <= len(raw)
                    and rec["file_path"] == path and rec.get("repo_prefix", "") == ""
                    and type(q["Expression"]["Dereferenced"]) is bool,
                    "malformed checked endpoint question")
            prior = q["Position"]
            names = []
            resolved = ""
            for term in seq(q["Expression"]["Terms"]):
                name, literal = term["Name"], term["Literal"]
                require(type(name) is str and type(literal) is str
                        and bool(name) != bool(literal), "malformed term")
                if name:
                    key = (path, "", name)
                    require(key in product, "missing attempted constant name")
                    requested[key] += 1
                    names.append(key)
                    resolved = product[key][0][1]
                else:
                    resolved = literal
                if resolved:
                    break
            require(names, "question cannot be bound to any attempted name")
            matches = [a for a in answers if all(a[k] == rec[k] for k in
                       ("file_path", "line", "role", "type", "symbol_id"))]
            raw_matches = [r for r in raw if all(r[k] == rec[k] for k in
                           ("file_path", "line", "role", "type", "symbol_id"))]
            require(not raw_matches and len(matches) <= 1,
                    "ambiguous constant question/record site: add native site tag")
            require(not resolved or matches,
                    "resolved question has no unique endpoint record: site tag needed")
            require(resolved or not matches, "constant miss emitted endpoint")
            if matches and q["Kind"] in {"go_route", "http_client"}:
                meta = matches[0]["meta"]
                require(matches[0]["id"] == "http::" + meta["method"] +
                        "::" + meta["path"], "HTTP endpoint ID/path differs")
            if matches and q["Kind"] == "topic":
                meta = matches[0]["meta"]
                require(meta["topic"] == resolved and matches[0]["id"] ==
                        "topic::" + meta["broker"] + "::" + resolved,
                        "topic result does not bind the actual answer")
        if path in refresh:
            require(bag(refresh[path], ENDPOINT_META) == bag(answers, ENDPOINT_META),
                    "native/Product refreshed endpoint identity/site differs")
        else:
            require(not questions and same(raw, answers),
                    "unbound Product refresh work")
    require(requested == Counter({k: len(v) for k, v in product.items()})
            and all(n == 1 for n in requested.values()),
            "ambiguous or unmatched constant lookup sites: add native site tag")
    return len(requested)


def di_record(edge):
    meta = obj(edge["meta"])
    if edge["kind"] == "provides":
        binding = meta.get("binding")
        if binding in ("useClass", "bean"):
            token = meta.get("provides_for")
        elif binding in ("useValue", "useFactory", "useExisting"):
            token = meta.get("di_token")
        else:
            return None
        role, result_meta = "provider", {"binding": binding}
        if binding in ("useClass", "bean") and edge["to"]:
            result_meta[binding] = edge["to"]
    elif edge["kind"] == "consumes" and meta.get("via") == "@Inject":
        token, role, result_meta = meta.get("di_token"), "consumer", {"via": "@Inject"}
    else:
        return None
    if type(token) is not str or not token:
        return None
    return {"id": "di::" + token, "type": "di", "role": role,
            "symbol_id": edge["from"], "file_path": edge["file_path"],
            "line": edge["line"], "meta": result_meta, "confidence": 0.9}


def di_inventory(main):
    nodes, edges = main
    eligible, other = {}, {}
    for key, edge in edges.items():
        if edge["kind"] not in {"provides", "consumes"}:
            continue
        source = nodes.get(edge["from"])
        require(source is not None and source.get("repo_prefix", "") == "",
                "DI edge missing/foreign authorizing source node")
        require(type(edge["confidence_bits"]) is int and
                0 <= edge["confidence_bits"] < 2**64 and
                math.isfinite(struct.unpack(">d", struct.pack(
                    ">Q", edge["confidence_bits"]))[0]), "malformed DI bits")
        record = di_record(edge)
        if record is None:
            other[key] = edge
        else:
            eligible[key] = (edge, source, record)
    return eligible, other


def check_di(events, early, native_main, product_main, *, files=None):
    native, native_other = di_inventory(native_main)
    product, product_other = di_inventory(product_main)
    require(native.keys() == product.keys() and native_other.keys() ==
            product_other.keys(), "DI eligible/non-DI occurrence census differs")
    require(same(list(sorted(native_other.items())),
                 list(sorted(product_other.items()))), "non-DI row values differ")
    for key, (edge, source, rec) in native.items():
        if files is not None:
            require(edge["file_path"] in files and source["file_path"] in files,
                    "DI edge site/owner outside accepted source cohort")
        require(same(edge, product[key][0]) and same(source, product[key][1])
                and same(rec, product[key][2]), "DI edge/owner/record differs")
    # The old captured event shapes omit actual edge fields. Require the new
    # full logical edge envelope if any DI rows exist; never backfill from cut.
    for rows, label, expected in ((events, "k3-di-input", native),
                                  (early, "post-main-DI", product)):
        observed = {}
        for tag, raw_key, row in rows:
            if tag != label:
                continue
            key = tuple(row.get("edge_key", raw_key))
            require(key not in observed and key in expected,
                    "duplicate/foreign DI observation")
            edge, _, record = expected[key]
            observed[key] = row
            require("edge" in row and "meta" in row["edge"] and
                    "confidence_bits" in row["edge"],
                    "DI full actual edge payload absent (capture gap)")
            require(("confidence" not in row or
                     bits(row["confidence"]) == edge["confidence_bits"])
                    and same(row["edge"], edge)
                    and same(row["record"], record),
                    "DI actual edge/record custody differs")
        require(observed.keys() == expected.keys(), "missing DI occurrence")
    require(same(event(events, "k3-di-complete", "all"),
                 {"eligible": len(native)}) and
            same(event(early, "post-main-DI-complete", ""),
                 {"eligible": len(product)}), "DI completion count differs")
    cut = position(events, "graph-cut", "after-main")
    mount = position(events, "k3-supported-native-mount-pre", "all")
    n_done = position(events, "k3-di-complete", "all")
    p_done = position(early, "post-main-DI-complete", "")
    require(cut < n_done < mount and all(cut < i < n_done
            for i, (t, _, _) in enumerate(events) if t == "k3-di-input"),
            "native DI cut order")
    require(p_done < position(early, "pre-router-join", "") and
            all(i < p_done for i, (t, _, _) in enumerate(early)
                if t == "post-main-DI"), "Product DI order")
    return len(native), len(native_other)


def bucket_view(value, files):
    buckets = obj(value["buckets"])
    representatives = seq(value["records"])
    rep = {}
    for cid, bucket in buckets.items():
        require(type(cid) is str and bucket and type(bucket) is list,
                "empty/malformed ByID bucket")
        seen = set()
        for r in bucket:
            record_projection(r, ROUTE_META)
            require(r["id"] == cid and (r["file_path"] in files or
                    r["file_path"] == "go.mod" and r["type"] == "dependency"),
                    "foreign ByID occurrence")
            key = tuple(r[k] for k in ("id", "file_path", "symbol_id", "role"))
            if key not in seen:
                seen.add(key)
                rep[key] = r
    require(Counter(encoded(r) for r in representatives) ==
            Counter(encoded(r) for r in rep.values()),
            "Registry.All/ByID representative differs")
    return buckets, representatives


def cohort(nodes):
    out = set()
    for cid, node in nodes.items():
        if node["kind"] != "file" or node.get("repo_prefix", "") != "":
            continue
        path = node.get("file_path") or cid
        lang = node.get("language", "").lower()
        if lang in {"python", "typescript", "javascript"} or path.lower().endswith(
                (".py", ".ts", ".tsx", ".js", ".jsx")):
            require(path not in out, "ambiguous graph file census")
            out.add(path)
    return out


def router_source(row):
    return row["type"] == "http" and obj(row.get("meta")).get("framework") in ROUTERS


def gate(rows):
    return any(r["type"] == "http" and obj(r.get("meta")).get("framework")
               in GATE for r in rows)


def facts(value):
    require(type(value) is dict and set(value) == {"SelfPrefix", "MountPrefix",
            "MountParent", "ModulePrefix", "ControllerModule", "ControllerClass",
            "LineCount", "Lines"}, "malformed RouterFacts")
    normalized = dict(value)
    for name in ("SelfPrefix", "MountPrefix", "MountParent", "ModulePrefix",
                 "ControllerModule"):
        normalized[name] = obj(value[name])
        require(all(type(k) is str and type(v) is str for k, v in
                    normalized[name].items()), "malformed router map")
    require(type(value["ControllerClass"]) is str and
            type(value["LineCount"]) is int and value["LineCount"] >= 0,
            "malformed router line count")
    lines = []
    prior = 0
    for line in seq(value["Lines"]):
        require(set(line) == {"Line", "Receivers", "NestPrefix", "SpringPrefix",
                "RailsPrefix", "LaravelPrefix", "VaporPrefix"} and
                type(line["Line"]) is int and prior < line["Line"] <= value["LineCount"]
                and all(type(line[k]) is str for k in line if k.endswith("Prefix")),
                "malformed router line facts")
        prior = line["Line"]
        receivers = obj(line["Receivers"])
        require(all(type(v) is str for v in receivers.values()), "router receivers")
        lines.append(line | {"Receivers": receivers})
    normalized["Lines"] = lines
    return normalized


def bucket_bags(buckets):
    return {cid: bag(rows, ROUTE_META) for cid, rows in buckets.items()}


def check_mount(events, early, inputs, order, manifest, files, receipts,
                native_main, product_main, ids):
    npre = event(events, "k3-supported-native-mount-pre", "all")
    npost = event(events, "k3-supported-native-mount-post", "all")
    ppre = event(inputs, "mount-before", "all")
    ppost = event(inputs, "mount-after", "all")
    n_before, n_reps = bucket_view(npre, files)
    p_before, p_reps = bucket_view(ppre, files)
    n_after, _ = bucket_view(npost, files)
    p_after, _ = bucket_view(ppost, files)
    before = event(early, "pre-router-join", "")
    after = event(early, "post-router-join", "")
    require(bag(before["records"], ROUTE_META) == bag(ppre["records"], ROUTE_META) and
            bag(after["records"], ROUTE_META) == bag(ppost["records"], ROUTE_META)
            and same(after["overlap"], ppost["overlap"]),
            "Product mount event/early registry differs")
    require(bucket_bags(n_before) == bucket_bags(p_before),
            "native/Product pre-mount buckets differ")
    enabled = gate(n_reps)
    require(gate(p_reps) == enabled and ppre["enabled"] is enabled,
            "mount scan gate differs")
    native_scan = cohort(native_main[0]) if enabled else set()
    product_scan = cohort(product_main[0]) if enabled else set()
    scan = seq(npre["scan"])
    pc = event(inputs, "mount-cohort", "all")
    pscan = seq(pc.get("scan_files"))
    require(set(scan) == native_scan == product_scan == set(pscan)
            and len(scan) == len(native_scan) == len(pscan)
            and pc["scan"] is bool(product_scan) and not seq(pc["missing"]),
            "mount scan census differs")
    union = native_scan | {r["file_path"] for r in n_reps if router_source(r)}
    if not native_scan:
        # Native does not call JoinRouterPrefixes at all on an empty scan.
        union = set()
    native_facts = tagged(events, "k3-supported-native-mount-fact")
    selected = obj(pc["selected"])
    available = obj(before["facts"])
    checked = {path: r["contract_facts"]["Router"] for path, r in receipts.items()
               if r["contract_facts"]["Router"] is not None}
    require(available.keys() == checked.keys() and all(same(facts(v), facts(checked[p]))
            for p, v in available.items()), "mount facts not checked by parse receipts")
    expected_selected = (product_scan | {r["file_path"] for r in p_reps
                         if router_source(r)}) if enabled else set()
    require(native_facts.keys() == union and
            selected.keys() == expected_selected and
            selected.keys() <= checked.keys(),
            "missing/foreign mount fact or mount-only file")
    for path in selected:
        require(path in files and path in available and
                same(facts(selected[path]), facts(available[path])),
                "Product selected mount facts are not checked")
    for path in union:
        row = native_facts[path]
        require(path in files and row["source_present"] is True
                and row["sha256"] == files[path] == manifest["files"][path]
                and path in available and same(facts(row["facts"]), facts(selected[path]))
                and same(facts(selected[path]), facts(available[path])),
                "mount source/checked fact differs")
    require(position(events, "k3-supported-native-mount-pre", "all") <
            position(events, "k3-supported-native-mount-post", "all")
            < position(events, "graph-cut", "pre-framework-1"), "native mount cut order")
    require(position(inputs, "mount-before", "all") < position(inputs, "mount-cohort", "all")
            < position(inputs, "mount-after", "all"), "Product mount cut order")
    # Replay actual EI2 clear/append events on the native pre-buckets. A
    # competing rewrite order is not itself an exemption; owner must prove
    # its exact approved class separately, so this checker refuses overlap.
    state = {cid: list(rs) for cid, rs in n_before.items()}
    seen = set()
    for item in order:
        if item["class"] != "EI2":
            continue
        old, v = item["key"], item["value"]
        require(native_scan and item["event"] == "apply" and
                item["last_cut"] == "after-main" and item["native_path_selected"] is True
                and old not in seen and old in state and
                same(v["clear"], state[old]), "unsupported EI2 clear/ordering")
        seen.add(old)
        appended = seq(v["append"])
        require(len(appended) == len(state[old]), "EI2 occurrence count differs")
        for old_row, new in zip(state[old], appended):
            require(all(old_row[k] == new[k] for k in RECORD if k != "id"),
                    "EI2 changed route site/owner")
            if not same(old_row, new):
                meta, old_meta = new["meta"], old_row["meta"]
                require(router_source(old_row) and not old_meta.get("route_prefix_joined")
                        and meta["route_prefix_joined"] is True and
                        new["id"] == "http::" + (meta.get("method") or "ANY") + "::" + meta["path"],
                        "invalid EI2 route rewrite")
                require(all(same(old_meta.get(k), meta.get(k)) for k in
                            old_meta.keys() | meta.keys() if k not in
                            {"path", "original_path", "route_kind", "path_param_names",
                             "route_prefix_joined"}), "EI2 unrelated metadata changed")
        require(any(not same(a, b) for a, b in zip(state[old], appended)),
                "EI2 clear/append has no actual rewrite")
        del state[old]
        for record in appended:
            state.setdefault(record["id"], []).append(record)
    require(same(state, n_after), "EI2 replay differs from native post buckets")
    require(not seq(ppost["overlap"]), "EI2 overlap requires separately proved D92 class")
    require(bucket_bags(n_after) == bucket_bags(p_after),
            "native/Product post-mount buckets differ")
    require({cid: min(r["file_path"] for r in rs) for cid, rs in n_after.items()} == ids,
            "mount post owner election differs from native registry")
    if not native_scan:
        require(same(n_before, n_after) and same(p_before, p_after),
                "mount no-work gate changed registry")
    return len(union), len(seen)


def check_stage_order(rows):
    stages = ("readRebuildEarlyContractFacts", "runRebuildFrozenMain",
              "finish", "BeginRebuildContractOverlay")
    ordered = []
    for stage in stages:
        selected = [r for r in rows if r["stage"] == stage and
                    r["event"] in {"entry", "exit"}]
        require([r["event"] for r in selected] == ["entry", "exit"]
                and all(r["error"] == "" and type(r["time_ns"]) is int
                        for r in selected), "missing/failed Product stage " + stage)
        ordered.extend(selected)
    require(len({r["pid"] for r in ordered}) == 1 and
            all(a["time_ns"] < b["time_ns"] for a, b in
                zip(ordered, ordered[1:])), "Product four-source stage order")


def check_sources(run, native, manifest, arm, ids):
    """Run the exact four-input joins for one already validated arm.

    native is the check_native return tuple from k3-supported.py; run is
    SealedRun. This uses only its hash-checked rows/native/one methods. All
    streams listed here are required. The caller must invoke both arms.
    """
    require(arm in ARMS, "foreign arm")
    receipt, files, langs, _, _, native_ids, _, events = native
    require(ids == native_ids, "foreign elected owner map")
    require(receipt["revision"] == "1a742a090f940dfcd9469f7bebda56352fc5edf3"
            and manifest["scope"] == "supported" and manifest["corpus"] == "gortex"
            and manifest["commit"] == "bac1db5d89d0b8fa2fa4a73628cefa98293e1e69",
            "foreign native/corpus pin")
    def product(name):
        return list(run.rows(f"{arm}/{name}"))
    early = product("holdout-early-sources.ndjson")
    inputs = product("k3-supported-inputs.ndjson")
    require(all(t in {"root", "constant-begin", "constant-candidate", "constant",
                      "mount-before", "mount-cohort", "mount-after"} for t, _, _
                in inputs), "unknown supported Product event")
    check_stage_order(product("stage-samples.ndjson"))
    owner = product("frozen-inputs.ndjson.gz")
    req = run.one(f"{arm}/product-input.ndjson")["request"]
    receipts = index(((r["input"]["Path"], r) for r in
                      product("parse-receipts.ndjson")), "Product parse receipt")
    native_main = graph(run.native(receipt, "after-main"))
    product_main = graph(product("after-main.ndjson"))
    native_raw = graph(run.native(receipt, "native-raw-live"))
    # The actual early receipt reader skips D72 held paths before loading
    # any facts (rebuild_contract_receipt.go:93-104). A held receipt is
    # checked for custody separately, never reopened as an input to C3.
    live = {p: lang for p, lang in langs.items()
            if lang in {"go", "javascript", "typescript"}}
    require(receipts.keys() == files.keys() == langs.keys(),
            "incomplete checked receipt inventory")
    selected = {p: receipts[p] for p in live}
    selected_files = {p: files[p] for p in live}
    product_raw = graph(product("post-isolation.ndjson"))
    root = check_root(events, early, inputs, manifest, owner, req, native_main, product_main)
    constants = check_constants(events, early, inputs, selected_files, live,
                                selected, native_raw, product_raw)
    di = check_di(events, early, native_main, product_main, files=selected_files)
    mount = check_mount(events, early, inputs, list(run.native(receipt, "native-order")),
                        manifest, selected_files, selected, native_main, product_main, ids)
    return {"root_occurrences": root, "constant_lookups": constants,
            "di_occurrences": di[0], "non_di_provides_consumes": di[1],
            "mount_facts": mount[0], "mount_rewrites": mount[1]}
