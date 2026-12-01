"""Compare one complete logical cut. Inputs remain the source of raw order."""
import argparse
import base64
import gzip
import hashlib
import itertools
import json
import re
import runpy
import sqlite3
import sys
from collections import Counter, defaultdict
from pathlib import Path


ISOLATION = frozenset({
    "omitted deferred-dependent output",
    "changed supported retained row",
    "promoted or newly emitted supported row due to isolation",
    "D83 sealed omission",
    "D83 sealed empty-ID scope",
    "held-scope over-label",
})
NATIVE = frozenset({
    "native write-path difference",
    "D92 native rowid or receipt-order difference",
    "capped Temporal native map-order difference",
    "setState native query-plan order difference",
    "native forced-relocation difference",
})
# FR-77 v22 receipts are collected in native-order.ndjson. The same-run causal
# row joins are offline after W1. DO NOT extend NATIVE or accept these strings
# as automatic difference proofs: until the full witness is adjudicated, STOP.
FR77_CAPTURE_CLASSES = frozenset({
    "EI2 router rewrite map order", "#30 function-pointer raw scan order",
    "#96 Django iterable descriptor claiming", "#47 function-value callbacks",
    "C3 call-return full type ID tier order", "Vue MC-3 configured-extractor vote",
})
K1 = frozenset({
    "K1 omitted builtin node", "K1 checked metadata or status",
    "K1 proved same-site retarget", "K1 exact derived index or counter delta",
})


def encode(value):
    return json.dumps(value, sort_keys=True, allow_nan=False,
                      ensure_ascii=False, separators=(",", ":"))


def digest_file(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def unique_fields(pairs):
    fields = dict(pairs)
    if len(fields) != len(pairs):
        raise ValueError("duplicate logical row fields")
    return fields


def load_rows(db, tab, path, *, accept=None, seal=None):
    counts = Counter()
    h = hashlib.sha256() if seal else None
    lines = 0

    def rows(stream):
        nonlocal lines
        for i, line in enumerate(stream, 1):
            lines = i
            if h is not None:
                h.update(line)
            row = json.loads(line, object_pairs_hook=unique_fields)
            if not isinstance(row, list) or len(row) != 3:
                raise ValueError(f"{path}:{i}: expected [family,key,value]")
            family, key, value = row
            if not isinstance(family, str) or not family or key is None:
                raise ValueError(f"{path}:{i}: invalid family or key")
            if accept is None or accept(family, key):
                counts[family] += 1
                yield family, encode(key), i, encode(value)

    db.execute(f"CREATE TABLE {tab}(family, key, ord, value, "
               "PRIMARY KEY (family, key, ord)) WITHOUT ROWID")
    with path.open("rb") if seal else path.open(encoding="utf-8") as stream:
        db.executemany(f"INSERT INTO {tab} VALUES (?,?,?,?)", rows(stream))
    if h is not None:
        write_path_require(seal == {"rows": lines, "sha256": h.hexdigest()},
                           f"{path.name}: stream receipt mismatch")
    if not counts and accept is None:
        raise ValueError(f"empty cut: {path}")
    return counts


def groups(db, tab):
    # Key alignment does not reorder values within a key. Order-sensitive
    # families key by query/case and retain the full ordered array as value.
    rows = db.execute(f"SELECT family,key,value FROM {tab} "
                      "ORDER BY family,key,ord")
    for key, vals in itertools.groupby(rows, key=lambda row: row[:2]):
        yield key, [value for _, _, value in vals]


def differences(db, *, include_identical=False):
    native = iter(groups(db, "native"))
    rebuild = iter(groups(db, "rebuild"))
    left, right = next(native, None), next(rebuild, None)
    while left or right:
        if right is None or (left is not None and left[0] < right[0]):
            yield left[0], left[1], []
            left = next(native, None)
        elif left is None or right[0] < left[0]:
            yield right[0], [], right[1]
            right = next(rebuild, None)
        else:
            if include_identical or left[1] != right[1]:
                yield left[0], left[1], right[1]
            left, right = next(native, None), next(rebuild, None)


def load_proofs(path):
    if path is None:
        return {}
    result = {}
    for proof in json.loads(path.read_text()):
        ident = proof["difference_sha256"]
        if ident in result or not proof["producer"] or not proof["trace"]:
            raise ValueError("duplicate or incomplete difference proof")
        for name in ("producer", "trace"):
            entry = proof[name]
            target = (path.parent / entry["path"]).resolve()
            if not target.is_relative_to(path.parent.resolve()):
                raise ValueError("difference proof is outside receipt dir")
            if digest_file(target) != entry["sha256"] or not entry["locator"]:
                raise ValueError("difference proof bytes or locator differ")
        result[ident] = proof
    return result



# AC-54 consumes the product observer's checked serving snapshot receipts,
# never a user's attribution list. A scope permits only the corresponding
# family and producer rule, not arbitrary diffs in the same file.
FRAMEWORK_CAUSES = {
    "rn-bridge": ("calls", "rn.bridge"), "expo-bridge": ("calls", "expo.bridge"),
    "fabric": ("references", "fabric.component"), "sveltekit-load": ("references", "sveltekit_load"),
}
COARSE_FRAMEWORK_CAUSES = frozenset({"event-channel", "sql-callsite", "vuex-dispatch"})
L_CAUSES = frozenset({"held-endpoint", "clone-corpus", "ts-alias", "npm-candidate", "held-scope", *FRAMEWORK_CAUSES, *COARSE_FRAMEWORK_CAUSES})
# Only graph link families, never raw containment, contract/shape output or
# a named coarse framework producer. Keep the positive list deliberately narrow.
HELD_SCOPE_RELATIONS = frozenset({"calls", "imports", "re_exports", "reads", "writes",
    "returns", "typed_as", "extends", "implements", "overrides", "instantiates", "composes",
    "member_of", "references", "renders_child", "aliases", "similar_to", "semantically_related",
    "emits", "listens_on", "accesses_field", "value_flow", "arg_of", "returns_to"})
COARSE_FRAMEWORK_VIAS = frozenset({"event.channel", "sql.callsite", "vuex-dispatch"})
LINKED = frozenset({"go", "javascript", "typescript"})
AC54_CUTS = frozenset({"raw-admission", "after-main", "pre-framework-1",
                       "post-frameworks", "publication"})
O_FIELDS = ("RepoPrefix", "FilePath", "Type", "ID", "RecordKey")


def ndjson(path):
    with path.open(encoding="utf-8") as stream:
        for line in stream:
            yield json.loads(line, object_pairs_hook=unique_fields)


def singleton(path):
    with path.open(encoding="utf-8") as stream:
        return json.load(stream, object_pairs_hook=unique_fields)


def require(condition, why):
    if not condition:
        raise ValueError(f"AC-54: {why}")


def key_strings(prefix, *fields):
    return prefix + b"".join(field.encode().replace(b"\0", b"\0\xff") + b"\0\0"
                             for field in fields)


def decode_scope(key, value):
    fields, field, i = [], bytearray(), 1
    while len(fields) < 4 and i < len(key):
        x = key[i]
        i += 1
        if x != 0:
            field.append(x)
            continue
        require(i < len(key) and key[i] in (0, 255), "invalid scope key escape")
        if key[i] == 0:
            fields.append(field.decode())
            field.clear()
        else:
            field.append(0)
        i += 1
    require(len(fields) == 4, "missing scope fields")
    if key[0] == ord("L"):
        file, supported, deferred, cause = fields
        require(file and supported in LINKED and deferred and deferred not in LINKED
                and all("\0" not in s for s in fields) and cause in L_CAUSES
                and len(key) == i and len(value) == 8 and int.from_bytes(value, "big") > 0,
                "invalid L scope")
        return tuple(fields), int.from_bytes(value, "big")
    require(key[0] == ord("O") and fields[1] and fields[2] and len(key) <= 65536
            and len(key) - i == 32 and any(key[i:]) and value == b"\x01", "invalid O scope")
    return tuple(fields + [key[i:]]), 1


def read_sealed(arm, tag):
    witness = singleton(arm / (tag + "-witness.ndjson"))
    l_rows, o_rows, expected, previous, digest = {}, {}, None, b"", hashlib.sha256()
    for item in ndjson(arm / (tag + "-ac54.ndjson")):
        require(expected is None, "rows after seal")
        if isinstance(item, dict):
            expected = item
            continue
        require(isinstance(item, list) and len(item) == 2, "invalid scope row")
        key, value = map(bytes.fromhex, item)
        require([key.hex(), value.hex()] == item and key > previous, "unordered scope rows")
        scope, count = decode_scope(key, value)
        (l_rows if key[0] == ord("L") else o_rows)[scope] = count
        digest.update((encode(item) + "\n").encode())
        previous = key
    require(expected == {"witness": witness, "rows": len(l_rows) + len(o_rows),
                         "sha256": digest.hexdigest()}, "scope bytes differ from serving receipt")
    families = witness["Families"] or []
    for name, rows in (("L", l_rows), ("O", o_rows)):
        matches = [f for f in families if f["Family"] == ord(name)]
        require(len(matches) == bool(rows) and (not rows or
                (matches[0]["Count"] == len(rows) and len(matches[0]["Digest"]) == 32
                 and any(matches[0]["Digest"]))), f"{name} count differs from witness")
    contract = witness.get("Contracts")
    require((contract or {}).get("OmittedRecords", 0) == len(o_rows), "O coverage count differs")
    relations = witness.get("Relations")
    require(relations and relations["IsolationChecked"], "relations coverage not checked")
    census = frozenset(relations["DeferredLanguages"] or [])
    dependencies = {(x["SupportedLanguage"], x["DeferredLanguage"])
                    for x in (relations["IsolationDependencies"] or [])}
    require(all(d in census for _, _, d, _ in l_rows) and
            dependencies == {(s, d) for _, s, d, _ in l_rows}, "L scope outside witness census")
    return witness, census, l_rows, o_rows


def family_witness(stage, tag):
    return next((f for f in stage[0]["Families"] or [] if f["Family"] == ord(tag)), None)


def uvarint(value):
    data = bytearray()
    while value >= 128:
        data.append((value & 127) | 128)
        value >>= 7
    data.append(value)
    return bytes(data)


def record_key(repo, file, symbol, id_, role, line):
    fields = [s.encode() for s in (repo, file, symbol, id_, role)]
    raw = b"".join(uvarint(len(s)) + s for s in fields)
    return hashlib.sha256(raw + uvarint(line * 2 if line >= 0 else -line * 2 - 1)).digest()


def direct_omission_key(key):
    line = key[4]
    return hashlib.sha256(key_strings(b"E\x01", *key[:4]) +
                          (line + (1 << 63)).to_bytes(8, "big")).digest()


class MixedScopes:
    def __init__(self, args):
        arm = args.rebuild.parent
        rel, con, final = (read_sealed(arm, tag) for tag in
                           ("published-relations", "published-contracts", "publication"))
        require(rel[1:3] == con[1:3] == final[1:3] and not rel[3]
                and con[3] == final[3]
                and family_witness(rel, "L") == family_witness(con, "L") == family_witness(final, "L")
                and family_witness(con, "O") == family_witness(final, "O")
                and con[0]["Contracts"] is not None
                and final[0]["Contracts"] is not None, "scope rows differ across stages")
        require([x[0]["Stage"] for x in (rel, con, final)] == [3, 6, 5]
                and all(x[0]["Input"] == final[0]["Input"] and
                        x[0]["Recipe"] == final[0]["Recipe"] and
                        x[0]["Profile"] == final[0]["Profile"] for x in (rel, con)),
                "scope stage identity differs")
        inp = singleton(arm / "product-input.ndjson")
        require(inp["corpus"] == args.corpus and inp["scope"] == "mixed"
                and inp["manifest_sha256"] == digest_file(args.ac54_manifest), "foreign arm")
        request = inp["request"]
        require(request["Witness"]["Input"] == final[0]["Input"] and
                request["Witness"]["Recipe"] == final[0]["Recipe"], "foreign witness")
        census = singleton(arm / "census.ndjson")
        self.paths = {**{dest: census["by_path"][src] for dest, src in (census["origins"] or {}).items()},
                      **census["by_path"]}
        self.deferred, self.l_rows, self.o_rows = final[1:]
        self.empty_id_scopes = defaultdict(list)
        for scope in sorted(self.o_rows):
            if scope[3] == "":
                self.empty_id_scopes[scope[:3]].append(scope)
        self.l_by_file = defaultdict(list)
        for scope in self.l_rows:
            f, s, d, _ = scope
            # R22 can name an owner-checked parser skip in the sealed deferred
            # census; it is not a parse receipt. Exact proof rules below still
            # require a receipt or corresponding live evidence for the row.
            require(self.paths.get(f) in (None, s) and d in self.deferred,
                    "L scope disagrees with the checked extractor census")
            self.l_by_file[f].append(scope)
        self.held_scope_files = {file for file, _, _, cause in self.l_rows if cause == "held-scope"}
        self.held_scope_changed = set()
        self.held_scope_classified = set()
        self.held = defaultdict(list)
        p = arm / "ac54-held-endpoints.ndjson"
        if p.exists():
            for trace in ndjson(p):
                scope = (trace["file"], trace["supported"], trace["deferred"], "held-endpoint")
                require(scope in self.l_rows and isinstance(trace["receipt"], str) and
                        isinstance(trace["key"], list) and len(trace["key"]) == 5,
                        "held-endpoint event outside L scope")
                self.held[encode(trace["key"])].append((scope, trace))
        self.candidates = defaultdict(list)
        p = arm / "ac54-import-sites.ndjson"
        if p.exists():
            for trace in ndjson(p):
                key = trace["key"]
                require(isinstance(key, list) and len(key) == 5 and key[1] == "imports"
                        and isinstance(trace["event"], str) and bool(trace["event"])
                        and trace["cause"] in {"ts-alias", "npm-candidate", "held-endpoint"},
                        "invalid import observation")
                scopes = [scope for scope in self.l_by_file[trace["file"]]
                          if scope[2:] == (trace["deferred"], trace["cause"])]
                require(len(scopes) == 1, "import event outside sealed L scope")
                self.candidates[tuple(key[:2] + key[3:])].append((scopes[0], trace))
        p = arm / "ac54-held-host.ndjson"
        if p.exists():
            for trace in ndjson(p):
                scope = tuple(trace[x] for x in ("file", "supported", "deferred", "cause"))
                require(scope in self.l_rows and isinstance(trace["event"], str) and bool(trace["event"]),
                        "held-host event outside sealed L scope")
        # Held-host observations are coarse unless a separate exact row proof exists.
        self.framework = defaultdict(list)
        p = arm / "ac54-framework.ndjson"
        if p.exists():
            for trace in ndjson(p):
                require(trace["pass"] in FRAMEWORK_CAUSES.keys() | COARSE_FRAMEWORK_CAUSES and
                        trace["cause"] in (trace["pass"], "held-endpoint") and
                        isinstance(trace["files"], list) and bool(trace["files"]),
                        "unknown or empty framework projection")
                scopes = [(file, self.paths.get(file), trace["deferred"], trace["cause"])
                          for file in trace["files"]]
                require(all(scope in self.l_rows for scope in scopes),
                        "framework projection outside sealed L scope")
                self.framework[encode(trace["key"])].append((scopes, trace))
        self.raw_contracts = defaultdict(list)
        self.arm = arm
        self.native_arm = args.native.parent
        self.raw_import_keys = None
        self.origins = census["origins"] or {}
        self.exclusions = None
        if args.cut == "publication" and (self.o_rows or self.held_scope_files):
            for family, key, value in ndjson(args.native.parent / "c5-native-raw.ndjson"):
                if family in ("N", "E"):
                    self.raw_contracts[family, encode(key)].append(value[0])

    @staticmethod
    def node(db, side, key):
        rows = db.execute(f"SELECT value FROM {side} WHERE family='N' AND key=? LIMIT 2",
                          (encode(key),)).fetchall()
        return json.loads(rows[0][0]) if len(rows) == 1 else {}

    def held_record_exclusion(self, db, repo, file, kind, id_, symbol, role, line):
        if self.exclusions is None:
            checked = defaultdict(list)
            opens = defaultdict(list)
            parsed = defaultdict(list)
            claims = set()
            arm = self.arm
            if singleton(arm / "product-complete.ndjson").get("complete") is not True:
                raise ValueError("AC-54: incomplete product publication")
            for family, path, val in ndjson(arm / "holdout-checked-receipts.ndjson"):
                require(family == "held-receipt", "unknown held-receipt row")
                checked[path].append(val)
            for family, path, val in ndjson(arm / "holdout-receipt-opens.ndjson"):
                require(family in {"D83-raw-omission-open", "D83-raw-omission-checked"}, "unexpected held receipt open")
                opens[path].append((family, val))
            target_ids = {scope[3] for scope in self.o_rows if scope[3]}
            for row in ndjson(arm / "parse-receipts.ndjson"):
                records = (row.get("contract_facts") or {}).get("Records") or []
                parsed[row["input"]["Path"]].append({
                    **{key: row[key] for key in ("input", "key", "sha256", "payload_bytes")},
                    "records": [r for r in records if r.get("id") in target_ids],
                })
            for trace in ndjson(arm / "contract-trace.ndjson"):
                if trace["tag"] == "record-election":
                    claims.add(trace["value"]["record"]["id"])
            for tag in ("late-complete-ids", "late-selected-ids"):
                for family, key, value in ndjson(arm / (tag + ".ndjson")):
                    require(family == "contract-ID" and key == value and isinstance(key, str), "invalid late ID row")
                    claims.add(key)
            candidates_by_id = defaultdict(list)
            for path, receipts in parsed.items():
                for receipt in receipts:
                    for record in receipt["records"]:
                        candidates_by_id[record["id"]].append((path, record))
            self.exclusions = checked, opens, parsed, claims, candidates_by_id
        checked, opens, parsed, claims, candidates_by_id = self.exclusions
        literal = self.origins.get(file, file)
        if id_ in claims or len(checked[literal]) != 1 or len(parsed[literal]) != 1:
            return None
        entry, receipt = checked[literal][0], parsed[literal][0]
        if (entry["key"] != receipt["key"] or entry["input"] != receipt["input"]
                or entry["extractor"] != self.paths.get(file) or entry["extractor"] not in self.deferred
                or len(opens[literal]) != 2):
            return None
        a, b = opens[literal]
        if (a != ("D83-raw-omission-open", {"key": receipt["key"]}) or
                b != ("D83-raw-omission-checked", {"key": receipt["key"],
                      "payload_sha256": receipt["sha256"], "payload_bytes": receipt["payload_bytes"]})):
            return None
        candidates = candidates_by_id[id_]
        # Exclude ambiguous held and admitted raw siblings, not just a differing winner.
        if len(candidates) != 1:
            return None
        candidate_path, record = candidates[0]
        if (candidate_path != literal or
                (record.get("repo_prefix", ""), record.get("file_path"), record.get("type"), record.get("id"),
                 record.get("symbol_id"), record.get("role"), record.get("line")) !=
                (repo, file, kind, id_, symbol, role, line)):
            return None
        # Native's pre-persist registry producer must also be unique by ID.
        native_registry = self.raw_contracts["N", encode(id_)]
        if len(native_registry) != 1 or self.node(db, "rebuild", id_):
            return None
        return {"record": record, "receipt_path": literal, "receipt_key": receipt["key"],
                "payload_sha256": receipt["sha256"], "payload_bytes": receipt["payload_bytes"],
                "admitted_id_claims": 0, "native_registry_producers": 1}

    def omission(self, db, family, key, native):
        hits = []
        # Direct ReadsConfig O is a key identity, not evidence that isolation
        # removed the reader or that target selection had no other cause.
        # Until a raw spring reader/target election trace is joined, STOP.
        raw = self.raw_contracts[family, encode(key)]
        if len(raw) == 1 and encode(raw[0]) == encode(native):
            value = raw[0]
            m = value.get("meta", {})
            if family == "N" and value.get("kind") == "contract" and value.get("language") == "contract":
                repo, file, kind, id_, symbol, role, line = (
                    value.get("repo_prefix", ""), value["file_path"], m.get("type"), key,
                    m.get("symbol_id"), m.get("role"), m.get("line"))
            elif family == "E" and key[1] in {"provides", "consumes", "handles_route"}:
                repo, file, kind, id_, symbol, role, line = (
                    m.get("contract_owner_repo_prefix", ""), key[3], m.get("contract_owner_type"),
                    key[2], m.get("contract_owner_symbol_id"),
                    "consumer" if key[1] == "consumes" else "provider", key[4])
                # Conservative owner join: do not infer a file-fallback or
                # a rewritten handler from the symbol alone.
                if key[0] != symbol or key[1] == "handles_route":
                    return hits
            else:
                return hits
            if (self.paths.get(file) in self.deferred and all(isinstance(x, str) for x in
                    (repo, file, kind, id_, symbol, role)) and id_ and kind
                    and role in {"provider", "consumer"} and type(line) is int):
                scope = (repo, file, kind, id_, record_key(repo, file, symbol, id_, role, line))
                if scope in self.o_rows:
                    exclusion = self.held_record_exclusion(db, repo, file, kind, id_, symbol, role, line)
                    if exclusion:
                        hits.append((scope, "held-contract-exact-record", exclusion))
        return hits

    def empty_id_omission(self, family, key, lhs, rhs):
        def identity(row):
            if not isinstance(row, dict) or not isinstance(row.get("meta"), dict):
                return None
            meta = row["meta"]
            if (family == "N" and type(key) is str and key and row.get("id") == key
                    and row.get("kind") == "contract" and row.get("language") == "contract"):
                scope = row.get("repo_prefix", ""), row.get("file_path"), meta.get("type")
            elif (family == "E" and isinstance(key, list) and len(key) == 5
                  and all(type(part) is str for part in key[:4]) and type(key[4]) is int
                  and key[1] in {"provides", "consumes", "handles_route"}
                  and [row.get(k) for k in ("from", "kind", "to", "file_path", "line")] == key
                  and type(row.get("line")) is int):
                scope = meta.get("contract_owner_repo_prefix"), key[3], meta.get("contract_owner_type")
            else:
                return None
            if all(type(part) is str for part in scope) and scope[1] and scope[2]:
                return scope
            return None

        side_scopes = {}
        for side, values in (("native", lhs), ("rebuild", rhs)):
            if not values:
                continue
            scopes = self.empty_id_scopes.get(identity(values[0]))
            if not scopes:
                return None
            side_scopes[side] = [dict(zip(O_FIELDS, (*scope[:4], list(scope[4])), strict=True))
                                 for scope in scopes]
        if not side_scopes:
            return None
        return {"class": "D83 sealed empty-ID scope", "cause": "D83 sealed empty-ID scope",
                "exact": False, "scope": next(iter(side_scopes.values()))[0],
                "side_scopes": side_scopes,
                "trace": "sealed exact repo/file/type scope only; no producer election proved"}

    def affected_files(self, db, family, key, lhs, rhs):
        files = {row.get("file_path") for row in (*lhs, *rhs) if isinstance(row, dict)}
        if family == "E" and isinstance(key, list) and len(key) == 5:
            files.add(key[3])
            for side in ("native", "rebuild"):
                for id_ in (key[0], key[2]):
                    files.add(self.node(db, side, id_).get("file_path"))
        return files

    def held_scope(self, db, cut, family, key, lhs, rhs):
        if (cut not in AC54_CUTS - {"raw-admission"} or family != "E" or
                not isinstance(key, list) or len(key) != 5 or key[1] not in HELD_SCOPE_RELATIONS):
            return None
        values = (*lhs, *rhs)
        if any(not isinstance(row, dict) or
               [row.get(k) for k in ("from", "kind", "to", "file_path", "line")] != key
               for row in values):
            return None
        for row in values:
            meta = row.get("meta") or {}
            if (meta.get("via") in COARSE_FRAMEWORK_VIAS or
                    meta.get("via") in {via for _, via in FRAMEWORK_CAUSES.values()} or
                    any(k.startswith("contract_") for k in meta)):
                return None
        nodes = [self.node(db, side, id_) for side in ("native", "rebuild") for id_ in (key[0], key[2])]
        if any(node.get("kind") in {"contract", "config_key"} or node.get("language") == "contract"
               for node in nodes):
            return None
        # Publication may add contract edges after Relations: do not use the
        # over-label for an edge absent from both relation cuts.
        if cut == "publication" and self.raw_contracts.get((family, encode(key))):
            return None
        files = self.affected_files(db, family, key, lhs, rhs)
        scopes = [scope for file in files & self.held_scope_files for scope in self.l_by_file[file]
                  if scope[3] == "held-scope" and self.paths.get(file) == scope[1]]
        # If the row names a held endpoint, require that extractor rather than
        # attributing it to another language's coarse label.
        deferred = {self.paths.get(node.get("file_path")) for node in nodes} & self.deferred
        if deferred:
            scopes = [scope for scope in scopes if scope[2] in deferred]
        if not scopes:
            return None
        self.held_scope_classified.update(scope[0] for scope in scopes)
        return {"class": "held-scope over-label", "cause": "held-scope", "exact": False,
                "scopes": [{"file": file, "supported": supported, "deferred": held,
                            "cause": cause, "events": self.l_rows[file, supported, held, cause]}
                           for file, supported, held, cause in sorted(scopes)],
                "trace": "sealed file/extractor scope only; no removal or election proved"}

    def classify(self, db, cut, family, key, lhs, rhs, *, coarse=True, held_endpoint=True):
        if cut == "raw-admission" or len(lhs) > 1 or len(rhs) > 1:
            return None
        if cut == "publication" and lhs and not rhs and family in {"N", "E"}:
            matches = self.omission(db, family, key, lhs[0])
            if len(matches) == 1:
                scope, cause, trace = matches[0]
                return {"class": "D83 sealed omission", "cause": cause,
                        "scope": dict(zip(O_FIELDS, (*scope[:4], list(scope[4])), strict=True)),
                        "exact_sealed_omission": True, "trace": trace}
            if matches:
                return None
        if cut == "publication" and self.empty_id_scopes:
            scoped = self.empty_id_omission(family, key, lhs, rhs)
            if scoped:
                return scoped
        if family != "E" or not isinstance(key, list) or len(key) != 5:
            return None
        matches = []
        if lhs and not rhs:
            for scope, trace in self.held.get(encode(key), ()) if held_endpoint else ():
                endpoint_paths = [self.node(db, "native", id_).get("file_path") for id_ in (key[0], key[2])]
                if ((self.paths.get(trace["receipt"]) == scope[2] or
                     any(self.paths.get(file) == scope[2] for file in endpoint_paths))
                        and encode(trace["row"]) == encode(lhs[0])):
                    matches.append((scope, trace))
            if cut in {"post-frameworks", "publication"}:
                # A matching projected key plus a held endpoint can prove
                # removal of that native pass's edge. A coarse election/group
                # mark without the actual held endpoint cannot prove a winner.
                endpoint_paths = [self.node(db, "native", id_).get("file_path") for id_ in (key[0], key[2])]
                for scopes, trace in self.framework.get(encode(key), ()):
                    if trace["pass"] not in FRAMEWORK_CAUSES:
                        continue  # SQL marks the input call, not an exact output identity.
                    kind, via = FRAMEWORK_CAUSES[trace["pass"]]
                    if (key[1] == kind and (lhs[0].get("meta") or {}).get("via") == via
                            and any(self.paths.get(file) == trace["deferred"] for file in endpoint_paths)):
                        for scope in scopes:
                            if scope[0] in (key[3], *endpoint_paths):
                                matches.append((scope, trace))
                                break
        # Alias/npm replay records exact before/after target files. Do not
        # infer a stem, follow another import, or use an entire file as a waiver.
        if key[1] == "imports" and (bool(lhs) != bool(rhs)):
            # The event binds the pre-move edge, not merely a module spec.
            # Only a unique native held target / exact live selected file pair
            # at the same raw site is eligible. A host probe or an unresolved
            # selection is not enough to authorize a replacement.
            for scope, trace in self.candidates.get(tuple(key[:2] + key[3:]), ()):
                if not trace["selected"] or self.paths.get(trace["selected"]) not in LINKED:
                    continue
                native_files = []
                prefix = encode(key[:2])[:-1] + ","
                for (raw,) in db.execute("SELECT key FROM native WHERE family='E' AND key>=? AND key<?",
                                         (prefix, prefix[:-1] + "-")):
                    k = json.loads(raw)
                    if k[3:] == key[3:]:
                        path = self.node(db, "native", k[2]).get("file_path")
                        if self.paths.get(path) == scope[2]:
                            native_files.append(path)
                if len(native_files) != 1:
                    continue
                held = native_files[0]
                side = "native" if lhs else "rebuild"
                target = self.node(db, side, key[2]).get("file_path")
                source = self.node(db, side, key[0]).get("file_path")
                if (source == scope[0] and target == (held if lhs else trace["selected"])
                        and self._import_site(db, "native", key, held)
                        and self._import_site(db, "rebuild", key, trace["selected"])
                        and self._raw_import_site(trace["key"])):
                    matches.append((scope, trace))
        if key[1] == "similar_to" and lhs and not rhs and cut in {"post-frameworks", "publication"}:
            side = "native"
            for scope in self.l_by_file.get(key[3], ()):
                if scope[3] != "clone-corpus":
                    continue
                source = self.node(db, side, key[0]); target = self.node(db, side, key[2])
                if (source.get("file_path") == scope[0] and target.get("file_path")
                        and self.paths.get(target["file_path"]) == scope[2]):
                    matches.append((scope, {"source_id": key[0], "target_id": key[2]}))
        # The same event may mark the caller and a selected endpoint. Coalesce
        # repeated marks for the same cause and deferred extractor; do not pick
        # between competing causes.
        by_cause = {}
        for scope, trace in matches:
            by_cause.setdefault((scope[2], scope[3]), (scope, trace))
        if not by_cause:
            return self.held_scope(db, cut, family, key, lhs, rhs) if coarse else None
        if len(by_cause) != 1:
            require(held_endpoint, "competing specific proofs for D72 raw winner")
            return None
        (file, supported, deferred, cause), trace = next(iter(by_cause.values()))
        label = ("changed supported retained row" if lhs and rhs else
                 "omitted deferred-dependent output" if lhs else
                 "promoted or newly emitted supported row due to isolation")
        return {"class": label, "cause": cause,
                "scope": {"file": file, "supported": supported, "deferred": deferred,
                          "cause": cause, "events": self.l_rows[file, supported, deferred, cause]},
                "trace": trace}

    def _raw_import_site(self, key):
        if self.raw_import_keys is None:
            streams = (self.arm / "raw-admission.ndjson", self.native_arm / "native-raw-live.ndjson")
            keys = []
            for path in streams:
                cnt = Counter(encode(k) for family, k, _ in ndjson(path)
                              if family == "E" and isinstance(k, list) and len(k) == 5 and k[1] == "imports")
                keys.append(cnt)
            self.raw_import_keys = {k for k, n in keys[0].items() if n == 1 and keys[1][k] == 1}
        return encode(key) in self.raw_import_keys

    def _import_site(self, db, side, key, file):
        # Use the ordered logical keys, not a same-file wildcard. Only one
        # exact old target at this source site is admissible for a new edge.
        lo = encode(key[:2])[:-1] + ","
        matches = 0
        opposite = "rebuild" if side == "native" else "native"
        for (raw,) in db.execute(f"SELECT key FROM {side} WHERE family='E' AND key>=? AND key<?",
                                 (lo, lo[:-1] + "-")):
            k = json.loads(raw)
            if k[3:] != key[3:] or self.node(db, side, k[2]).get("file_path") != file:
                continue
            if db.execute(f"SELECT 1 FROM {opposite} WHERE family='E' AND key=? LIMIT 1", (raw,)).fetchone():
                return False
            matches += 1
            if matches > 1:
                return False
        return matches == 1


# FR-77 write-path proof is generated here, never supplied through --proofs.
WRITE_PATH = "native write-path difference"
D26 = "bac1db5d89d0b8fa2fa4a73628cefa98293e1e69"
NATIVE_PIN = "1a742a090f940dfcd9469f7bebda56352fc5edf3"
EDGE_KEY = ("from", "kind", "to", "file_path", "line")
RAW_EXTERN = "unresolved::extern::"
LIVE_EXTERN = "dep::"
PACKAGE_EXTERN = "external-call::dep::"
PREDICTED = "duplicate payload refusal"
EDGE_RECORD_PREFIX = re.compile(rb'^\["E",\[(?:"(?:[^"\\]|\\.)*",){4}-?[0-9]+\],')


def write_path_require(condition, why):
    if not condition:
        raise ValueError(f"FR-77 native write path: {why}")


def call_key(key):
    return (isinstance(key, (list, tuple)) and len(key) == 5
            and all(type(part) is str and part for part in key[:4])
            and key[1] == "calls" and key[3].endswith(".go")
            and type(key[4]) is int and key[4] > 0)


def terminal_keys(key, symbol_target):
    if not call_key(key) or not isinstance(symbol_target, str):
        return None
    path, sep, symbol = symbol_target.removeprefix(LIVE_EXTERN).partition("::")
    if (not symbol_target.startswith(LIVE_EXTERN) or not sep or not symbol
            or "::" in symbol or "." not in path.split("/")[0]):
        return None
    src, kind, _, file, line = key
    return ((src, kind, RAW_EXTERN + path + sep + symbol, file, line),
            (src, kind, symbol_target, file, line),
            (src, kind, PACKAGE_EXTERN + path, file, line))


def complete_edge(key, row, *, nullable_meta=False):
    return (isinstance(row, dict) and tuple(row.get(k) for k in EDGE_KEY) == key
            and type(row.get("line")) is int
            and type(row.get("confidence_bits")) is int
            and 0 <= row["confidence_bits"] < 2**64
            and (isinstance(row.get("meta"), dict) or (nullable_meta and row.get("meta", False) is None)))


def write_delta(direct, shadow):
    # Do not erase unrelated metadata, missing fields, or JSON type changes.
    if not isinstance(direct.get("meta"), dict) or not isinstance(shadow.get("meta"), dict):
        return False
    dm, sm = direct["meta"], shadow["meta"]
    fields = {k for k in dm.keys() | sm.keys()
              if k not in dm or k not in sm or encode(dm[k]) != encode(sm[k])}
    return ("arg_names" in fields and fields <= {"arg_names", "callee"}
            and encode(dict(direct, meta=None)) == encode(dict(shadow, meta=None)))


def possible_write_delta(row):
    key = row["key"]
    if row["family"] != "E" or not call_key(key):
        return False
    if not key[2].startswith((RAW_EXTERN, LIVE_EXTERN, PACKAGE_EXTERN)):
        return False
    lhs, rhs = row["native"], row["rebuild"]
    return (len(lhs) == len(rhs) == 1 and isinstance(lhs[0], dict)
            and isinstance(rhs[0], dict) and write_delta(rhs[0], lhs[0]))


def package_edge(row, target):
    # Native external_calls.go applies these common changes; neither arm may
    # use synthesis to change the duplicate's unrelated payload or terminal.
    if {"external_call", "go_extern_target"} & row["meta"].keys():
        return None
    meta = {k: v for k, v in row["meta"].items()
            if k not in {"go_import", "npm_import"}}
    meta.update(external_call=True, go_extern_target=row["to"])
    return dict(row, to=target, origin="text_matched", confidence_label="INFERRED",
                confidence_bits=4602678819172646912, meta=meta)


def difference_row(args, family, key, native, rebuild):
    return {"scope": args.scope, "corpus": args.corpus, "cut": args.cut,
            "family": family, "key": key, "native": native, "rebuild": rebuild}


def difference_id(row):
    return hashlib.sha256(encode(row).encode()).hexdigest()


def replay_candidates(path, slot):
    historical = {}
    by_result = Counter()
    for row in ndjson(path):
        raw, live, package = keys = tuple(tuple(row[name]) for name in
                                         ("raw_key", "live_key", "package_key"))
        result = row["result"]
        write_path_require(raw not in historical and keys == terminal_keys(raw, live[2])
                           and type(row["raw_occurrences"]) is int
                           and row["raw_occurrences"] > 1
                           and result in {PREDICTED,
                                          "converging loser; no payload check",
                                          "identical duplicate; no refusal"},
                           "invalid or duplicate replay navigation row")
        historical[raw] = (keys[slot], result)
        by_result[result] += 1
    return {"sha256": digest_file(path), "candidates": len(historical),
            "by_result": dict(by_result)}, historical


def accepted_files(arm, manifest):
    files = {}
    for family, path, digest in ndjson(arm / "accepted-inputs.ndjson"):
        write_path_require(family == "file" and path not in files
                           and manifest["files"].get(path) == digest,
                           f"{arm.name}: invalid or duplicate accepted input")
        files[path] = digest
    write_path_require(files, f"{arm.name}: empty accepted inputs")
    return files


def check_native_receipt(arm, identity, mode, files):
    path = arm / "native-receipt.json"
    receipt = singleton(path)
    shadow = mode == "auto"
    write_path_require(all(receipt[k] == identity[k] for k in ("commit", "corpus", "scope"))
                       and receipt["revision"] == NATIVE_PIN
                       and receipt["requested_path"] == mode
                       and receipt["shadow"] is shadow
                       and type(receipt["drained_edges"]) is int
                       and (receipt["drained_edges"] > 0 if shadow
                            else receipt["drained_edges"] == 0)
                       and receipt["accepted_files"] == len(files),
                       f"{arm.name}: foreign native arm or write path")
    streams = receipt["streams"]
    for name in ("accepted-inputs", "native-events", "native-parse-facts"):
        target = arm / (name + ".ndjson")
        write_path_require(streams[name]["sha256"] == digest_file(target)
                           and streams[name]["rows"] > 0,
                           f"{arm.name}: unbound {name}")
    events = list(ndjson(arm / "native-events.ndjson"))
    recipes = [(i, value) for i, (tag, key, value) in enumerate(events, 1)
               if (tag, key) == ("recipe", "native")]
    selected = [(i, value) for i, (tag, key, value) in enumerate(events, 1)
                if (tag, key) == ("path-selected", "cold")]
    cuts = [key for tag, key, _ in events if tag == "graph-cut"]
    parsed = {}
    for i, (tag, key, value) in enumerate(events, 1):
        if tag == "parse-output":
            write_path_require(key not in parsed and key in files
                               and value["sha256"] == files[key],
                               f"{arm.name}: duplicate or unbound parse source")
            parsed[key] = {"line": i, "language": value["language"]}
    drains = [value for tag, key, value in events
              if (tag, key) == ("shadow-drain-edge-batch", "edges")]
    write_path_require(streams["accepted-inputs"]["rows"] == len(files)
                       and streams["native-events"]["rows"] == len(events)
                       and len(parsed) == receipt["parsed_files"]
                       and all(type(value) is int and value > 0 for value in drains)
                       and sum(drains) == receipt["drained_edges"]
                       and len(recipes) == len(selected) == 1
                       and recipes[0][0] < selected[0][0]
                       and selected[0][1]["shadow"] is shadow
                       and recipes[0][1]["requested_path"] == mode
                       and recipes[0][1]["revision"] == NATIVE_PIN
                       and recipes[0][1]["k1_c1"] is False
                       and recipes[0][1]["native_config"] is True
                       and all(recipes[0][1][k] == v for k, v in identity.items())
                       and cuts == ["native-raw-live", "after-main", "pre-framework-1",
                                    "post-frameworks", "post-external-calls", "publication"],
                       f"{arm.name}: unbound native recipe, route or cuts")
    recipe = recipes[0][1]
    return streams, {"arm": arm.name, "receipt_sha256": digest_file(path),
                     "recipe_line": recipes[0][0], "route_line": selected[0][0],
                     "events": streams["native-events"],
                     "parse_facts": streams["native-parse-facts"],
                     "accepted_inputs": streams["accepted-inputs"]}, recipe, parsed


def check_product_receipt(arm, identity, files):
    path = arm / "product-input.ndjson"
    receipt = singleton(path)
    complete = arm / "product-complete.ndjson"
    completion = singleton(complete)
    threshold = {"PRODUCT": 1048576, "PRODUCT-1": 1}[arm.name]
    stages = arm / "stage-results.ndjson"
    spills = {encode(row["spill_threshold"]) for row in ndjson(stages)}
    write_path_require(all(receipt[k] == v for k, v in identity.items())
                       and receipt["request"]["Witness"]["Profile"] == "full"
                       and receipt["admitted"] == len(files)
                       and spills == {encode(threshold)}
                       and completion["complete"] is True
                       and completion["stages"] == "AQIDBgQF",
                       f"{arm.name}: foreign or incomplete product arm")
    streams_path = arm / "stream-digests.ndjson"
    streams = {}
    for item in ndjson(streams_path):
        name = item["file"]
        write_path_require(name not in streams, f"{arm.name}: duplicate {name}")
        streams[name] = item
    names = {"accepted-inputs.ndjson", "parse-receipts.ndjson",
             "source-extraction-events.ndjson"}
    write_path_require(streams.keys() == names, f"{arm.name}: product streams differ")
    for name, item in streams.items():
        target = arm / name
        write_path_require(item["present"] is True and item["bytes"] > 0
                           and target.stat().st_size == item["bytes"]
                           and digest_file(target) == item["sha256"],
                           f"{arm.name}: unbound {name}")
    return {"arm": arm.name, "receipt_sha256": digest_file(path),
            "complete_sha256": digest_file(complete),
            "stage_results_sha256": digest_file(stages), "spill_threshold": threshold,
            "stream_index_sha256": digest_file(streams_path),
            "accepted_inputs": streams["accepted-inputs.ndjson"],
            "parse_facts": streams["parse-receipts.ndjson"]}


def edge_prefix(key):
    # Match the packet's compact Go JSON encoder for composite keys only.
    raw = encode(["E", key])[:-1] + ","
    escapes = {"<": r"\u003c", ">": r"\u003e", "&": r"\u0026",
               "\u2028": r"\u2028", "\u2029": r"\u2029"}
    return raw.translate(str.maketrans(escapes)).encode()


def selected_edges(path, keys, seal=None, *, all_raw=False):
    # One sequential stream read. Do not materialize a whole corpus cut.
    prefixes = {edge_prefix(key): key for key in keys}
    matches = defaultdict(list)
    line_no = 0
    digest = hashlib.sha256()
    compressed = path.suffix == ".gz"
    opener = gzip.open if compressed else open
    with opener(path, "rb") as stream:
        for line_no, line in enumerate(stream, 1):
            if not compressed:
                digest.update(line)
            if not all_raw and b',"calls","' not in line:
                continue
            match = EDGE_RECORD_PREFIX.match(line)
            if match is None:
                continue
            key = prefixes.get(match[0])
            if key is not None:
                value_bytes = line[match.end():].rstrip(b"\r\n")[:-1]
                value = json.loads(value_bytes, object_pairs_hook=unique_fields)
                matches[key].append({"line": line_no, "value": value,
                                     "value_sha256": hashlib.sha256(value_bytes).hexdigest()})
    actual = digest_file(path) if compressed else digest.hexdigest()
    write_path_require(seal is None or seal == {"rows": line_no, "sha256": actual},
                       f"{path.parent.name}/{path.name}: stream receipt mismatch")
    return matches, {"path": f"{path.parent.name}/{path.name}", "sha256": actual}


def raw_occurrences(arm, keys, streams, files, *, all_raw=False):
    tag = "raw-admission"
    raw, raw_file = selected_edges(arm / (tag + ".ndjson"), keys, streams[tag], all_raw=all_raw)
    tag = "native-raw-row-receipts"
    rec, receipt_file = selected_edges(arm / (tag + ".ndjson"), keys, streams[tag], all_raw=all_raw)
    bound = {}
    for key in keys:
        occurrences = []
        previous = -1
        for row, witness in zip(raw[key], rec[key], strict=True):
            value = witness["value"]
            ordinal = value["ordinal_in_file_family"]
            write_path_require(row["line"] == witness["line"] == value["raw_admission_line"]
                               and type(ordinal) is int and ordinal > previous
                               and value["path"] == key[3] and key[3] in files
                               and value["source_sha256"] == files[key[3]]
                               and value["value_sha256"] == row["value_sha256"]
                               and complete_edge(key, row["value"], nullable_meta=all_raw),
                               f"{arm.name}: unbound raw occurrence at line {row['line']}")
            previous = ordinal
            occurrences.append({"row": row, "receipt": witness})
        bound[key] = occurrences
    return bound, {"rows": raw_file, "receipts": receipt_file}


def cut_winner(db, table, key):
    # table is one of two internal comparator table names.
    rows = db.execute(f"SELECT ord,value FROM {table} WHERE family='E' AND key=? "
                      "ORDER BY ord LIMIT 2", (encode(key),)).fetchall()
    if len(rows) == 1:
        line, value = rows[0]
        return {"line": line, "value": json.loads(value)}
    return None


def cut_group(db, table, key):
    rows = db.execute(f"SELECT ord,value FROM {table} WHERE family='E' AND key=? ORDER BY ord",
                      (encode(key),))
    return [{"line": line, "value": json.loads(value)} for line, value in rows]


def only_row(groups, key):
    rows = groups[key]
    return rows[0] if len(rows) == 1 else None


def candidate_keys(db, cut, direct_path, seal):
    slot, prefix = ((0, RAW_EXTERN) if cut == "raw-admission" else
                    (2, PACKAGE_EXTERN) if cut in {"post-external-calls", "publication"}
                    else (1, LIVE_EXTERN))
    # The replay is never the candidate filter. Scan all direct external Go
    # calls, including keys for which product happened to equal shadow.
    marker = (',"calls","' + prefix).encode()
    direct_rows = defaultdict(list)
    digest = hashlib.sha256()
    line_no = 0
    with direct_path.open("rb") as stream:
        for line_no, line in enumerate(stream, 1):
            digest.update(line)
            if not line.startswith(b'["E",[') or marker not in line:
                continue
            family, raw, value = json.loads(line, object_pairs_hook=unique_fields)
            if not call_key(raw) or not raw[2].startswith(prefix):
                continue
            key = tuple(raw)
            direct_rows[key].append({"line": line_no, "value": value})
    file_hash = digest.hexdigest()
    write_path_require(seal == {"rows": line_no, "sha256": file_hash},
                       "direct cut stream receipt mismatch")
    candidates, failed = {}, set()
    for key, rows in direct_rows.items():
        shadow = cut_winner(db, "native", key)
        product = cut_winner(db, "rebuild", key)
        direct = only_row(direct_rows, key)
        if not (direct and shadow):
            # Multiplicity on a candidate key cannot prove one write winner.
            if len(rows) > 1 and shadow:
                failed.add(key)
            continue
        lhs, rhs = shadow["value"], direct["value"]
        if encode(lhs) == encode(rhs):
            continue
        target = (lhs.get("meta") or {}).get("go_extern_target") if slot == 2 else LIVE_EXTERN + key[2].removeprefix(prefix)
        keys = terminal_keys(key, target)
        if not (keys and keys[slot] == key and complete_edge(key, lhs)
                and complete_edge(key, rhs) and write_delta(rhs, lhs)):
            if encode((lhs.get("meta") or {}).get("arg_names")) != encode((rhs.get("meta") or {}).get("arg_names")):
                failed.add(key)
            continue  # other native defect classes need their own proof
        if not (product and encode(product["value"]) == encode(rhs)):
            failed.add(key)
            continue
        candidates[key] = keys, shadow, product, direct
    return (slot, candidates, failed, direct_rows,
            {"path": f"{direct_path.parent.name}/{direct_path.name}", "sha256": file_hash})


def pending_edge_key(key):
    return (key_strings(b"E\x01", *key[:4])
            + (key[4] ^ (1 << 63)).to_bytes(8, "big"))


def physical_custody(arm, cut, expected, *, languages=None):
    """Bind product logical winners to exact private primary keys and bytes."""
    path = arm / (cut + "-edge-custody.ndjson.gz")
    rows, custody_file = selected_edges(path, expected, all_raw=languages is not None)
    wanted = {}
    evidence = {}
    for key, (raw_key, edge) in expected.items():
        row = only_row(rows, key)
        if not row:
            continue
        value = row["value"]
        if languages is not None:
            lineage = cut == "raw-admission" and raw_custody_ok(key, value, languages[key])
        elif cut == "raw-admission":
            lineage = value["raw_key"] is None and value["recorder_bytes"] is None
        else:
            lineage = (value["raw_key"] == list(raw_key)
                       and base64.b64decode(value["recorder_bytes"], validate=True)
                       == pending_edge_key(raw_key))
        if (not lineage or (languages is None and (value["proof_code"] != 0 or value["proof_source"] != ""))
                or encode(value["edge"]) != encode(edge)):
            continue
        wanted[pending_edge_key(key).hex().encode()] = key, row
    if not wanted:
        return evidence
    physical = arm / (cut + "-physical.ndjson.gz")
    physical_file = {"path": f"{arm.name}/{physical.name}",
                     "sha256": digest_file(physical)}
    seen = set()
    with gzip.open(physical, "rb") as stream:
        for line_no, line in enumerate(stream, 1):
            if not line.startswith(b'["4501'):
                continue
            key_end = line.find(b'",', 6)
            match = wanted.get(line[2:key_end])
            if match is None:
                continue
            key, receipt = match
            physical_key, payload = json.loads(line)
            digest = hashlib.sha256(base64.b64decode(payload, validate=True)).hexdigest()
            write_path_require(key not in seen, "ambiguous product physical edge")
            seen.add(key)
            if receipt["value"]["sha256"] != digest:
                continue
            evidence[key] = {**custody_file, "row": receipt, "physical": {
                **physical_file, "line": line_no, "key_hex": physical_key,
                "value_sha256": digest}}
    return evidence


RAW_WRITE_KINDS = frozenset({"arg_of", "calls", "reads", "references", "returns",
                             "returns_to", "value_flow"})


def raw_write_key(key):
    return (isinstance(key, (list, tuple)) and len(key) == 5
            and all(type(part) is str and part for part in key[:4])
            and key[1] in RAW_WRITE_KINDS and type(key[4]) is int and key[4] > 0)


def raw_product_sites(arm, keys, files, product_receipt, census):
    """Join ordered, metadata-free receipt sites to the checked owner input."""
    owner_path = arm / "owner-inputs.ndjson"
    owner_sha = digest_file(owner_path)
    owners = {}
    for i, line in enumerate(ndjson(owner_path), 1):
        owner = line["input"]
        path = owner["Path"]
        write_path_require(path not in owners and files.get(path) == line["sha256"],
                           "duplicate or unbound raw Product owner")
        owners[path] = (i, owner)
    write_path_require(owners.keys() == files.keys(), "raw Product owner coverage differs")
    paths = {key[3] for key in keys}
    sites, paths_seen, keys_seen = defaultdict(list), set(), set()
    for i, record in enumerate(ndjson(arm / "parse-receipts.ndjson"), 1):
        inp, base, receipt_key = record["input"], record["base"], record["key"]
        path = inp["Path"]
        write_path_require(path not in paths_seen and receipt_key not in keys_seen
                           and path in owners and encode(inp) == encode(owners[path][1])
                           and base["File"]["FilePath"] == path
                           and census.get(path) == base["EffectiveLanguage"]
                           and all(type(s) is str and re.fullmatch(r"[0-9a-f]{64}", s)
                                   for s in (receipt_key, record["sha256"]))
                           and type(record["payload_bytes"]) is int and record["payload_bytes"] > 0,
                           "duplicate or unbound raw Product parse receipt")
        paths_seen.add(path)
        keys_seen.add(receipt_key)
        if path not in paths:
            continue
        for ordinal, edge in enumerate(base["Edges"] or ()):
            key = tuple(edge.get(field) for field in EDGE_KEY)
            if key in keys:
                write_path_require(path == key[3], "foreign raw Product edge owner")
                sites[key].append({"ordinal": ordinal, "receipt_line": i,
                                   "owner_line": owners[path][0], "receipt_key": receipt_key,
                                   "payload_sha256": record["sha256"],
                                   "payload_bytes": record["payload_bytes"]})
    write_path_require(paths_seen == files.keys() and digest_file(owner_path) == owner_sha
                       and digest_file(arm / "parse-receipts.ndjson") == product_receipt["parse_facts"]["sha256"],
                       "raw Product parse receipt coverage or bytes differ")
    product_receipt["owners_sha256"] = owner_sha
    return sites


def raw_custody_ok(key, value, language):
    if value["raw_key"] is not None or value["proof_source"] != "":
        return False
    code = value["proof_code"]
    if type(code) is not int:
        return False
    if code == 0:
        return value["recorder_bytes"] is None
    if code != 24 or language != "go":
        return False
    # Go dataflow source proof is stationary at raw, not proof of a later
    # target. Admit only the witnessed ASCII source and positive-site domain.
    src, kind = key[:2]
    prefix, sep, name = src.removeprefix(RAW_EXTERN).rpartition("::")
    origin = {"arg_of": "ast_inferred", "value_flow": "ast_resolved"}.get(kind)
    if src.startswith(RAW_EXTERN):
        source_ok = prefix and sep and re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", name)
    else:
        name = src.removeprefix("unresolved::").removeprefix("*.")
        source_ok = (kind == "value_flow" and src != "unresolved::_"
                     and src in ("unresolved::" + name, "unresolved::*." + name)
                     and re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", name))
    return (bool(source_ok) and origin is not None and value["edge"].get("origin") == origin
            and isinstance(value["recorder_bytes"], str)
            and base64.b64decode(value["recorder_bytes"], validate=True)
            == b"\x01\x18" + bytes.fromhex(value["sha256"]))


def raw_write_proofs(args, db, input_hashes, context):
    # Find direct/shadow differences independent of Product's winner and of
    # the historical dotted-external replay list.
    manifest, files, ss, ds, sw, dw, sp, dp, pw, census = context
    shadow, direct, product = args.native.parent, args.native_direct, args.rebuild.parent
    path = direct / "native-raw-live.ndjson"
    load_rows(db, "direct_raw", path, accept=lambda family, key: family == "E" and raw_write_key(key),
              seal=ds["native-raw-live"])
    candidates = {}
    for encoded, in db.execute("SELECT DISTINCT d.key FROM direct_raw d JOIN native s "
                               "ON s.family='E' AND d.key=s.key WHERE d.value != s.value"):
        key = tuple(json.loads(encoded))
        file = key[3]
        language = census.get(file)
        if language not in {"go", "python"} or (language == "python" and key[1] != "calls"):
            continue
        if any(parsed.get(file, {}).get("language") != language for parsed in (sp, dp)):
            continue
        candidates[key] = (language, *(cut_winner(db, tab, key)
                                       for tab in ("native", "direct_raw", "rebuild")))
    db.execute("DROP TABLE direct_raw")
    sr, sf = raw_occurrences(shadow, candidates, ss, files, all_raw=True)
    dr, df = raw_occurrences(direct, candidates, ds, files, all_raw=True)
    failed, eligible = set(), {}
    for key, (language, s, d, p) in candidates.items():
        seqs = [[(x["receipt"]["value"]["ordinal_in_file_family"], x["row"]["value"])
                 for x in rows[key]] for rows in (sr, dr)]
        if len(seqs[1]) < 2 or encode(seqs[0]) != encode(seqs[1]):
            continue
        first, last = seqs[1][0][1], seqs[1][-1][1]
        if encode(first) == encode(last):
            continue
        failed.add(key)
        if (not (s and d and p) or encode(d["value"]) != encode(first)
                or encode(s["value"]) != encode(last) or encode(p["value"]) != encode(first)):
            continue
        eligible[key] = (language, seqs[1], s, d, p)
    sites = raw_product_sites(product, eligible, files, pw, census) if eligible else {}
    custody = physical_custody(product, "raw-admission", {
        k: (k, p["value"]) for k, (_, _, _, _, p) in eligible.items()
    }, languages={k: v[0] for k, v in eligible.items()}) if eligible else {}
    proofs, proved = {}, set()
    for key, (language, seq, s, d, p) in eligible.items():
        if key not in custody or [x["ordinal"] for x in sites.get(key, ())] != [i for i, _ in seq]:
            continue
        row = difference_row(args, "E", key, [s["value"]], [p["value"]])
        ident = difference_id(row)
        proofs[ident] = {"class": WRITE_PATH, "cause": "direct first vs shadow last raw edge",
                         "difference_sha256": ident, "difference": row, "manifest": manifest,
                         "source": {"path": key[3], "sha256": files[key[3]], "language": language,
                                    "native_parse_lines": {"shadow": sp[key[3]]["line"],
                                                           "direct": dp[key[3]]["line"]}},
                         "arm_custody": {"direct": dw, "shadow": sw, "product": pw},
                         "raw": {"direct": {**df, "occurrences": dr[key]},
                                 "shadow": {**sf, "occurrences": sr[key]},
                                 "product": {"receipt_sites": sites[key],
                                             "row": p, "physical": custody[key]}},
                         "winners": {"direct": {"path": "ORACLE-DIRECT/native-raw-live.ndjson",
                                                "sha256": ds["native-raw-live"]["sha256"], "row": d},
                                     "shadow": {"path": "ORACLE/native-raw-live.ndjson",
                                                "sha256": input_hashes["native"], "row": s},
                                     "product": {"path": product.name + "/raw-admission.ndjson",
                                                 "sha256": input_hashes["rebuild"], "row": p}}}
        proved.add(key)
    # Keep the earlier dotted-candidate refusals on this cut, including ones
    # with no usable native raw occurrence. Only a new exact proof clears one.
    _, _, legacy_failed, _, _ = candidate_keys(db, args.cut, path, ds["native-raw-live"])
    replay, historical = replay_candidates(args.native_replay, 0)
    predicted = {raw for raw, (_, result) in historical.items() if result == PREDICTED}
    matched = proved & predicted
    replay.update(predicted=len(predicted), matched=len(matched), proved=len(proved),
                  missing=sorted(predicted - matched), extra=sorted(proved - predicted),
                  missing_evidence=[])
    return proofs, replay, (failed | legacy_failed) - proved


def generate_write_proofs(args, db, input_hashes):
    stage = args.native.parent
    direct, shadow, product = args.native_direct, stage, args.rebuild.parent
    manifest = singleton(args.ac54_manifest)
    cut = args.cut
    native_cut = "native-raw-live" if cut == "raw-admission" else cut
    run = shadow.parent
    write_path_require(shadow.name == "ORACLE" and direct == run / "ORACLE-DIRECT"
                       and product.parent == run and product.name in {"PRODUCT", "PRODUCT-1"}
                       and args.ac54_manifest == run / "manifest.json"
                       and args.native.name == native_cut + ".ndjson"
                       and args.rebuild.name == cut + ".ndjson"
                       and all(p.resolve() == p.absolute() for p in (direct, shadow, product))
                       and manifest["commit"] == D26 and manifest["scope"] == "mixed"
                       and manifest["corpus"] == "gortex", "foreign D26 manifest, arm or cut")
    identity = {k: manifest[k] for k in ("commit", "corpus", "scope")}
    identity["manifest_sha256"] = digest_file(args.ac54_manifest)
    files = accepted_files(shadow, manifest)
    write_path_require(files == accepted_files(direct, manifest) == accepted_files(product, manifest),
                       "accepted byte sets differ")
    ss, sw, shadow_recipe, shadow_parsed = check_native_receipt(shadow, identity, "auto", files)
    ds, dw, direct_recipe, direct_parsed = check_native_receipt(direct, identity, "direct", files)
    write_path_require(encode(dict(shadow_recipe, requested_path="direct")) == encode(direct_recipe)
                       and ss[native_cut]["sha256"] == input_hashes["native"],
                       "native recipes or cut bytes differ from their receipts")
    pw = check_product_receipt(product, identity, files)
    census_path = product / "census.ndjson"
    census = singleton(census_path)["by_path"]
    pw["census_sha256"] = digest_file(census_path)
    if cut == "raw-admission":
        return raw_write_proofs(args, db, input_hashes,
                                (identity, files, ss, ds, sw, dw, shadow_parsed, direct_parsed, pw, census))
    slot, candidates, failed, direct_cut, dc_file = candidate_keys(
        db, cut, direct / args.native.name, ds[native_cut])
    replay, historical = replay_candidates(args.native_replay, slot)
    proofs = {}
    proved = {}
    predicted = {key: cut_key for key, (cut_key, result) in historical.items() if result == PREDICTED}
    missing_evidence = []
    if candidates or (cut == "publication" and predicted):
        raw_keys = {keys[0] for keys, _, _, _ in candidates.values()}
        if cut == "publication":
            raw_keys.update(predicted)
        sr, sr_files = raw_occurrences(shadow, raw_keys, ss, files)
        dr, dr_files = raw_occurrences(direct, raw_keys, ds, files)
        raw_product, rp_file = selected_edges(product / "raw-admission.ndjson", raw_keys)
        custody_cut = "post-frameworks" if slot == 2 else cut
        if slot == 2:
            live_keys = {keys[1] for keys, _, _, _ in candidates.values()}
            if cut == "publication":
                live_keys.update(terminal_keys(key, LIVE_EXTERN + key[2].removeprefix(RAW_EXTERN))[1]
                                 for key in predicted)
            tag = "post-frameworks"
            shadow_live, sl_file = selected_edges(shadow / (tag + ".ndjson"), live_keys, ss[tag])
            direct_live, dl_file = selected_edges(direct / (tag + ".ndjson"), live_keys, ds[tag])
            product_live, pl_file = selected_edges(product / (tag + ".ndjson"), live_keys)
            if cut == "publication":
                tag = "post-external-calls"
                package_keys = candidates.keys() | set(predicted.values())
                shadow_ext, se_file = selected_edges(shadow / (tag + ".ndjson"), package_keys, ss[tag])
                direct_ext, de_file = selected_edges(direct / (tag + ".ndjson"), package_keys, ds[tag])
                product_ext, pe_file = selected_edges(product / (tag + ".ndjson"), package_keys)
        eligible = {}
        for key, ((raw_key, live_key, _), observed_shadow, observed_product,
                  d_winner) in candidates.items():
            file = raw_key[3]
            if any(parsed.get(file, {}).get("language") != "go"
                   for parsed in (direct_parsed, shadow_parsed)) or census.get(file) != "go":
                continue
            occurrences = dr[raw_key]
            direct_raw = [(r["receipt"]["value"]["ordinal_in_file_family"], r["row"]["value"])
                          for r in occurrences]
            shadow_raw = [(r["receipt"]["value"]["ordinal_in_file_family"], r["row"]["value"])
                          for r in sr[raw_key]]
            if len(direct_raw) < 2 or encode(direct_raw) != encode(shadow_raw):
                continue
            first, last = direct_raw[0][1], direct_raw[-1][1]
            if not write_delta(first, last):
                continue
            # Other occurrences must not introduce a second kind of drift.
            if any(encode(row) != encode(first) and not write_delta(first, row)
                   for _, row in direct_raw[1:]):
                continue
            raw_winner = only_row(raw_product, raw_key)
            if not (d_winner and raw_winner and encode(raw_winner["value"]) == encode(first)):
                continue
            prior = {}
            if slot == 2:
                d_live = only_row(direct_live, live_key)
                s_live = only_row(shadow_live, live_key)
                p_live = only_row(product_live, live_key)
                d_prior = dict(first, to=live_key[2])
                s_prior = dict(last, to=live_key[2])
                if not (d_live and s_live and p_live
                        and encode(d_live["value"]) == encode(p_live["value"]) == encode(d_prior)
                        and encode(s_live["value"]) == encode(s_prior)):
                    continue
                d_expected, s_expected = (package_edge(row, key[2]) for row in (d_prior, s_prior))
                prior = {"direct": {**dl_file, "row": d_live},
                         "shadow": {**sl_file, "row": s_live},
                         "product": {**pl_file, "row": p_live}}
                custody_key, custody_value = live_key, d_prior
                if cut == "publication":
                    d_ext = only_row(direct_ext, key)
                    s_ext = only_row(shadow_ext, key)
                    p_ext = only_row(product_ext, key)
                    if not (d_ext and s_ext and p_ext
                            and encode(d_ext["value"]) == encode(p_ext["value"]) == encode(d_expected)
                            and encode(s_ext["value"]) == encode(s_expected)):
                        continue
                    prior["post_external_calls"] = {
                        "direct": {**de_file, "row": d_ext},
                        "shadow": {**se_file, "row": s_ext},
                        "product": {**pe_file, "row": p_ext}}
            else:
                d_expected, s_expected = dict(first, to=key[2]), dict(last, to=key[2])
                custody_key, custody_value = key, d_expected
            if (encode(d_winner["value"]) != encode(d_expected)
                    or encode(observed_product["value"]) != encode(d_expected)
                    or encode(observed_shadow["value"]) != encode(s_expected)):
                continue
            eligible[key] = (raw_key, custody_key, custody_value, d_winner,
                             raw_winner, observed_shadow, observed_product, prior)
        expected = {item[1]: (item[0], item[2]) for item in eligible.values()}
        custody = physical_custody(product, custody_cut, expected) if expected else {}
        raw_custody = (custody if cut == "raw-admission" else
                       physical_custody(product, "raw-admission",
                                        {item[0]: (item[0], item[4]["value"])
                                         for item in eligible.values()}) if eligible else {})
        terminal_custody = (physical_custody(product, "post-external-calls",
                            {key: (item[0], item[6]["value"])
                             for key, item in eligible.items()}) if slot == 2 and eligible else {})
        for key, item in eligible.items():
            (raw_key, custody_key, _, d_winner, raw_winner,
             observed_shadow, observed_product, prior) = item
            if (custody_key not in custody or raw_key not in raw_custody
                    or (slot == 2 and key not in terminal_custody)):
                continue
            row = difference_row(args, "E", key, [observed_shadow["value"]],
                                 [observed_product["value"]])
            ident = difference_id(row)
            proof = {"class": WRITE_PATH, "cause": "direct first vs shadow later Go call",
                     "difference_sha256": ident, "difference": row, "manifest": identity,
                     "source": {"path": raw_key[3], "sha256": files[raw_key[3]], "language": "go",
                                "native_parse_lines": {"direct": direct_parsed[raw_key[3]]["line"],
                                                       "shadow": shadow_parsed[raw_key[3]]["line"]}},
                     "arm_custody": {"direct": dw, "shadow": sw, "product": pw},
                     "raw": {"direct": {**dr_files, "occurrences": dr[raw_key]},
                             "shadow": {**sr_files, "occurrences": sr[raw_key]},
                             "product": {**rp_file, "row": raw_winner,
                                         "physical": raw_custody[raw_key]}},
                     "winners": {"direct": {**dc_file, "row": d_winner},
                                 "shadow": {"path": f"{shadow.name}/{args.native.name}",
                                            "sha256": input_hashes["native"], "row": observed_shadow},
                                 "product": {"path": f"{product.name}/{args.rebuild.name}",
                                             "sha256": input_hashes["rebuild"], "row": observed_product}},
                     "live_before_publication": prior, "product_custody": custody[custody_key],
                     "post_external_custody": terminal_custody.get(key),
                     "keys": candidates[key][0]}
            write_path_require(ident not in proofs and raw_key not in proved,
                               "duplicate exact write-path proof")
            proofs[ident], proved[raw_key] = proof, key
        if cut == "publication":
            for raw_key in sorted(predicted.keys() - proved.keys()):
                key = predicted[raw_key]
                live_key = terminal_keys(raw_key, LIVE_EXTERN + raw_key[2].removeprefix(RAW_EXTERN))[1]
                # Read complete groups (not LIMIT 2) when a prediction fails.
                observed = {
                    "direct": direct_cut[key],
                    "shadow": cut_group(db, "native", key),
                    "product": cut_group(db, "rebuild", key),
                }
                raw_sides = {"direct": dr[raw_key], "shadow": sr[raw_key]}
                direct_raw = [r["row"]["value"] for r in dr[raw_key]]
                shadow_raw = [r["row"]["value"] for r in sr[raw_key]]
                named_rows = {"direct": direct_live[live_key], "shadow": shadow_live[live_key],
                              "product": product_live[live_key]}
                final_rows = {"direct": direct_ext[key], "shadow": shadow_ext[key],
                              "product": product_ext[key]}
                exact = False
                if len(direct_raw) >= 2 and encode(direct_raw) == encode(shadow_raw):
                    first = direct_raw[0]
                    prior_row = dict(first, to=live_key[2])
                    final_row = package_edge(prior_row, key[2])
                    exact = (final_row is not None and all(encode(row) == encode(first) for row in direct_raw)
                             and raw_product[raw_key] and len(raw_product[raw_key]) == 1
                             and encode(raw_product[raw_key][0]["value"]) == encode(first)
                             and all(len(rows) == 1 and encode(rows[0]["value"]) == encode(prior_row)
                                     for rows in named_rows.values())
                             and all(len(rows) == 1 and encode(rows[0]["value"]) == encode(final_row)
                                     for groups in (observed, final_rows) for rows in groups.values()))
                missing_evidence.append({"raw_key": raw_key, "cut_key": key,
                    "reason": "identical actual raw occurrences and terminal" if exact else "unproved missing prediction",
                    "raw": {"direct": {**dr_files, "occurrences": raw_sides["direct"]},
                            "shadow": {**sr_files, "occurrences": raw_sides["shadow"]}},
                    "product_raw": {**rp_file, "rows": raw_product[raw_key]},
                    "pre_external": {side: {**locator, "rows": named_rows[side]}
                                     for side, locator in (("direct", dl_file), ("shadow", sl_file), ("product", pl_file))},
                    "post_external": {side: {**locator, "rows": final_rows[side]}
                                      for side, locator in (("direct", de_file), ("shadow", se_file), ("product", pe_file))},
                    "publication": {"direct": {**dc_file, "rows": observed["direct"]},
                                    "shadow": {"path": "ORACLE/publication.ndjson", "sha256": input_hashes["native"], "rows": observed["shadow"]},
                                    "product": {"path": f"{product.name}/publication.ndjson", "sha256": input_hashes["rebuild"], "rows": observed["product"]}}})
                if not exact:
                    failed.add(key)
    failed.update(set(candidates) - set(proved.values()))
    matched = {key for key, cut_key in proved.items() if predicted.get(key) == cut_key}
    replay.update(predicted=len(predicted), matched=len(matched), proved=len(proved),
                  missing=[predicted[key] for key in sorted(predicted.keys() - matched)],
                  extra=[proved[key] for key in sorted(proved.keys() - matched)],
                  missing_evidence=missing_evidence)
    return proofs, replay, failed


def consume_write_proof(proofs, row, ident):
    proof = proofs.pop(ident, None)
    if proof is not None:
        write_path_require(proof["difference_sha256"] == ident == difference_id(row)
                           and encode(proof["difference"]) == encode(row),
                           "unbound exact write-path proof")
    return proof


# B3 represents one exact, pinned producer difference, not a native defect.
DOC_CONTENT_SPLIT = "D96 Doc content split"
DOC_CONTENT_CUTS = AC54_CUTS | {"post-external-calls"}
DOC_CONTENT_FIELDS = {"body", "file_path", "repo_prefix", "fts_rowid",
                      "view_gen", "ordinal"}


def doc_content_require(condition, why):
    if not condition:
        raise ValueError(f"{DOC_CONTENT_SPLIT}: {why}")


def valid_content_fts(value):
    return (isinstance(value, dict) and value.keys() == DOC_CONTENT_FIELDS
            and all(type(value[k]) is str for k in ("body", "file_path",
                                                   "repo_prefix"))
            and bool(value["file_path"]) and bool(value["body"])
            and type(value["fts_rowid"]) is int and value["fts_rowid"] > 0
            and type(value["view_gen"]) is int and value["view_gen"] >= 0
            and type(value["ordinal"]) is int and value["ordinal"] > 0)


def load_doc_admissions(path, seal):
    admitted = {}
    digest = hashlib.sha256()
    count = 0
    with path.open("rb") as stream:
        for count, line in enumerate(stream, 1):
            digest.update(line)
            tag, key, value = json.loads(line, object_pairs_hook=unique_fields)
            if tag == "walk-admitted":
                doc_content_require(type(key) is str and key and key not in admitted
                                    and isinstance(value, dict)
                                    and type(value.get("language")) is str,
                                    f"invalid walk admission at line {count}")
                admitted[key] = (value["language"], count)
    sha256 = digest.hexdigest()
    doc_content_require(type(seal["rows"]) is int and seal["rows"] == count > 0
                        and seal["sha256"] == sha256,
                        "native walk admissions differ from receipt")
    return admitted, sha256


def native_split_doc(node):
    return (isinstance(node, dict) and node.get("kind") == "doc"
            and node.get("language") == "text"
            and isinstance(node.get("meta"), dict)
            and node["meta"].get("data_class") == "content"
            and node["meta"].get("content_indexed") is True)


def load_doc_content_fts(args, native_sha256):
    cut = "native-raw-live" if args.cut == "raw-admission" else args.cut
    native, product = args.native.parent, args.rebuild.parent
    path = args.native_content_fts
    doc_content_require(
        args.scope == "mixed" and args.corpus == "gortex"
        and args.cut in DOC_CONTENT_CUTS
        and not args.strict and not args.proofs
        and native.name == "ORACLE" and product.parent == native.parent
        and product.name in {"PRODUCT", "PRODUCT-1"}
        and args.native.name == cut + ".ndjson"
        and args.rebuild.name == args.cut + ".ndjson"
        and path == native / "native-content-fts.ndjson"
        and all(p.resolve() == p.absolute() for p in
                (args.native, args.rebuild, path)),
        "only receipt-bound mixed D26 gortex native-v-product cuts")
    receipt_path = native / "native-receipt.json"
    receipt = singleton(receipt_path)
    identity = {"commit": D26, "corpus": args.corpus, "scope": args.scope}
    product_input = singleton(product / "product-input.ndjson")
    doc_content_require(
        receipt["revision"] == NATIVE_PIN
        and all(receipt[k] == product_input[k] == v
                for k, v in identity.items()),
        "foreign native or product receipt")
    native_seal = receipt["streams"][cut]
    doc_content_require(native_seal["sha256"] == native_sha256
                        and type(native_seal["rows"]) is int
                        and native_seal["rows"] > 0,
                        "native cut differs from receipt")
    candidates = defaultdict(list)
    digest = hashlib.sha256()
    count = 0
    with path.open("rb") as stream:
        for count, line in enumerate(stream, 1):
            digest.update(line)
            item = json.loads(line, object_pairs_hook=unique_fields)
            doc_content_require(isinstance(item, list) and len(item) == 3
                                and item[0] == "N" and type(item[1]) is str
                                and bool(item[1])
                                and valid_content_fts(item[2]),
                                f"invalid FTS witness at line {count}")
            candidates[item[1]].append((count, item[2]))
    seal = receipt["streams"]["native-content-fts"]
    source_sha256 = digest.hexdigest()
    doc_content_require(type(seal["rows"]) is int and seal["rows"] == count
                        and seal["sha256"] == source_sha256,
                        "native content FTS differs from receipt")
    admitted, admissions_sha256 = load_doc_admissions(
        native / "native-events.ndjson", receipt["streams"]["native-events"])
    return candidates, source_sha256, native_seal["rows"], admitted, admissions_sha256


def classify_doc_content_split(row, candidates, source_sha256):
    """Prove a pair against already verified FTS candidates for its node ID."""
    if (row["scope"] != "mixed" or row["corpus"] != "gortex"
            or row["cut"] not in DOC_CONTENT_CUTS or row["family"] != "N"
            or type(row["key"]) is not str or not row["key"]
            or len(row["native"]) != 1 or len(row["rebuild"]) != 1
            or len(candidates) != 1 or type(source_sha256) is not str
            or not re.fullmatch(r"[a-f0-9]{64}", source_sha256)):
        return None
    native, rebuild = row["native"][0], row["rebuild"][0]
    line, source = candidates[0]
    if (not valid_content_fts(source) or type(line) is not int or line < 1
            or not all(isinstance(node, dict) and node.get("kind") == "doc"
                       and node.get("id") == row["key"]
                       and node.get("language") == "text"
                       and node.get("file_path") == source["file_path"]
                       and node.get("repo_prefix", "") == source["repo_prefix"]
                       and isinstance(node.get("meta"), dict)
                       for node in (native, rebuild))):
        return None
    nm, rm = native["meta"], rebuild["meta"]
    body = source["body"]
    raw = body.encode("utf-8")
    # Pinned content_split.go calls leanContentNode only above the cap;
    # safeTruncate backs up to the beginning of a UTF-8 rune.
    if (len(raw) <= 240 or nm.get("data_class") != "content"
            or type(nm.get("ordinal")) is not int
            or nm["ordinal"] != source["ordinal"]
            or rm.get("section_text") != body
            or nm.get("content_indexed") is not True
            or "content_indexed" in rm):
        return None
    snippet = raw[:240].decode("utf-8", errors="ignore")
    expected = dict(rebuild, meta=dict(rm, section_text=snippet,
                                      content_indexed=True))
    # Canonical comparison also preserves missing fields and JSON types.
    if encode(native) != encode(expected):
        return None
    return {"class": DOC_CONTENT_SPLIT, "exact": False,
            "difference_sha256": difference_id(row),
            "producer": f"{NATIVE_PIN}:internal/indexer/content_split.go",
            "source": {"sha256": source_sha256, "line": line,
                       "node_id": row["key"], "file_path": source["file_path"],
                       "repo_prefix": source["repo_prefix"],
                       "fts_rowid": source["fts_rowid"],
                       "view_gen": source["view_gen"],
                       "ordinal": source["ordinal"],
                       "body_sha256": hashlib.sha256(raw).hexdigest()}}


D72_CUTS = AC54_CUTS | {"post-external-calls"}
D72_OMISSION = "omitted deferred-dependent output"


def held_id(family, key):
    if family == "N":
        require(type(key) is str and key, "invalid held declaration ID")
        return family, key
    require(family == "E" and isinstance(key, list) and len(key) == 5
            and all(type(v) is str and v for v in key[:4])
            and type(key[4]) is int, "invalid held edge key")
    return family, tuple(key)


def different_live_edge_at_site(db, key):
    # Nonrestore applies only to absence, not a changed target at the same site.
    prefix = encode(key[:2])[:-1] + ","
    rows = db.execute("""SELECT r.key FROM rebuild r WHERE r.family='E' AND r.key>=? AND r.key<?
                         AND NOT EXISTS (SELECT 1 FROM native n
                           WHERE n.family='E' AND n.key=r.key AND n.value=r.value)""",
                      (prefix, prefix[:-1] + "-"))
    return any(json.loads(candidate)[3:] == key[3:] for (candidate,) in rows)


class HeldDeclarations:
    """Check the observer's elected rows, independently of native/live equality."""

    def __init__(self, args, mixed):
        arm = args.rebuild.parent
        require(mixed is not None and args.cut in D72_CUTS
                and args.native.parent == arm.parent / "ORACLE"
                and arm.name in {"PRODUCT", "PRODUCT-1"}
                and args.ac54_manifest == arm.parent / "manifest.json"
                and args.rebuild == arm / (args.cut + ".ndjson")
                and args.native.name == ("native-raw-live" if args.cut == "raw-admission" else args.cut) + ".ndjson"
                and all(p.resolve() == p.absolute() for p in (args.rebuild, args.native, args.ac54_manifest)),
                "D72 needs the same mixed arm, manifest and cut")
        manifest = singleton(args.ac54_manifest)
        product = singleton(arm / "product-input.ndjson")
        require(all(product[k] == manifest[k] for k in ("commit", "corpus", "scope"))
                and product["request"]["Witness"]["Profile"] == "full",
                "D72 needs the same full-profile input")
        self.digests = {}

        def stream(name):
            path = arm / name
            require(path.resolve() == path.absolute(), f"foreign D72 stream {name}")
            self.digests[name] = digest_file(path)
            opener = gzip.open if path.suffix == ".gz" else open
            with opener(path, "rt", encoding="utf-8") as source:
                for line, data in enumerate(source, 1):
                    yield line, json.loads(data, object_pairs_hook=unique_fields)

        census = singleton(arm / "census.ndjson")
        require(type(census["admitted"]) is int and len(census["by_path"]) == census["admitted"],
                "incomplete checked D72 extractor census")
        self.paths = mixed.paths
        self.digests["census.ndjson"] = digest_file(arm / "census.ndjson")
        self.digests["published-relations-witness.ndjson"] = digest_file(arm / "published-relations-witness.ndjson")
        winners = {}
        for line, value in stream("holdout-raw-winners.ndjson.gz"):
            ident = held_id(value["family"], value["key"])
            require(ident not in winners, f"duplicate checked D72 raw winner: {ident}")
            winners[ident] = line, value
        self.winners = winners
        self.encoded_keys = {(ident[0], encode(value["key"])): ident
                             for ident, (_, value) in winners.items()}
        self.seen = set()
        self.sources = {}
        if not winners:
            return
        receipts, audit = {}, defaultdict(list)
        for line, (tag, path, entry) in stream("holdout-checked-receipts.ndjson"):
            require(tag == "held-receipt" and path not in receipts, "ambiguous D72 receipt selection")
            receipts[path] = line, entry
        if receipts or (arm / "holdout-receipt-opens.ndjson").exists():
            for line, (tag, path, entry) in stream("holdout-receipt-opens.ndjson"):
                audit[path].append((line, tag, entry))

        # Bind to the actual raw logical rows, not just the held ledger. The
        # complete stream also resolves the nonheld endpoint owners for L.
        endpoints = {node for (family, key) in winners if family == "E" for node in (key[0], key[2])}
        raw = {}
        for line, (family, key, value) in stream("raw-admission.ndjson"):
            if family == "N":
                ident = (family, key)
                if ident not in winners and key not in endpoints:
                    continue
            elif family == "E":
                ident = (family, tuple(key))
                if ident not in winners:
                    continue
            else:
                continue
            require(ident not in raw, f"duplicate D72 raw logical row: {ident}")
            raw[ident] = line, value

        # Edges have separate removal and restore records. A nonrestorable
        # edge must have the first and no restore record.
        held, restore = {}, {}
        if args.cut != "raw-admission":
            for line, (family, key, value) in stream("post-isolation-held.ndjson.gz"):
                target = restore if family == "restore-E" else held
                ident = held_id("E" if target is restore else family, key)
                require(ident in winners and ident not in target, f"foreign or duplicate D72 custody: {ident}")
                target[ident] = line, value
            require(held.keys() == winners.keys(), "D72 post-isolation custody differs from raw inventory")

        for ident, (line, winner) in winners.items():
            family, key = ident
            value, receipt = winner["value"], winner["receipt"]
            file = value["file_path"]
            origin = (census["origins"] or {}).get(file, file)
            evidence = {"scope": "mixed", "origin": origin, "raw_winner_line": line,
                        "raw_live_line": raw.get(ident, (None,))[0], "restore": winner["restore"]}
            if family == "N":
                primary = key_strings(b"N", key)
                restores = True
                require(value["id"] == key, f"D72 declaration ID differs: {ident}")
            else:
                primary = key_strings(b"E\x01", *key[:4]) + (key[4] + (1 << 63)).to_bytes(8, "big")
                require(tuple(value[k] for k in ("from", "kind", "to", "file_path", "line")) == key,
                        f"D72 edge identity differs: {ident}")
                restores = (key[1] in {"defines", "contains"} and bool(receipt)
                            and all(winners.get(("N", id_), (None, {}))[1].get("receipt") == receipt
                                    for id_ in (key[0], key[2])))
            require(ident in raw and encode(raw[ident][1]) == encode(value)
                    and base64.b64decode(winner["store_key"], validate=True) == primary
                    and bool(base64.b64decode(winner["bytes"], validate=True))
                    and winner["restore"] is restores, f"unbound D72 raw winner: {ident}")
            if receipt:
                extractor = census["by_path"].get(origin)
                require(receipt == file and origin in receipts, f"unbound D72 receipt path: {ident}")
                receipt_line, entry = receipts[origin]
                key_hex = entry["key"]
                checks = audit[origin]
                require(entry["extractor"] == extractor and entry["input"]["Path"] == origin
                        and re.fullmatch(r"[a-f0-9]{64}", key_hex)
                        and [tag for _, tag, _ in checks] == ["D83-raw-omission-open", "D83-raw-omission-checked"]
                        and all(event["key"] == key_hex for _, _, event in checks)
                        and re.fullmatch(r"[a-f0-9]{64}", checks[1][2]["payload_sha256"])
                        and type(checks[1][2]["payload_bytes"]) is int and checks[1][2]["payload_bytes"] > 0,
                        f"unbound D72 checked receipt: {ident}")
                evidence.update(receipt_key=key_hex, receipt_line=receipt_line,
                                receipt_audit_lines=[line for line, _, _ in checks])
            else:
                # The product observer checks the held 'n' winner bytes;
                # only AddRebuildHeldSkip can emit an empty receipt here.
                extractor = value.get("language")
                require(receipt == "" and family == "N" and value["kind"] == "file" and file == key
                        and origin not in census["by_path"] and origin not in receipts,
                        f"unproved D72 checked skip: {ident}")
                evidence["owner_checked_skip"] = True
            require(extractor in mixed.deferred and extractor not in LINKED,
                    f"extractor not in sealed deferred scope: {ident}")
            evidence["extractor"] = extractor

            if args.cut != "raw-admission":
                held_line, saved = held[ident]
                require(saved["receipt"] == receipt, f"D72 custody receipt differs: {ident}")
                evidence["post_isolation_line"] = held_line
                if family == "N":
                    require(saved["bytes"] == winner["bytes"] and encode(saved["node"]) == encode(value),
                            f"D72 held node bytes or value differ: {ident}")
                else:
                    require(saved["live_bytes"] is None and (ident in restore) == restores,
                            f"D72 edge removal or restore election differs: {ident}")
                    if restores:
                        restore_line, saved = restore[ident]
                        require(saved["bytes"] == winner["bytes"] and encode(saved["edge"]) == encode(value),
                                f"D72 restored edge bytes or value differ: {ident}")
                        evidence["restore_line"] = restore_line

                    supported = set()
                    for id_ in (key[0], key[2]):
                        node = "N", id_
                        if node not in raw or node in winners:
                            continue
                        endpoint = raw[node][1]
                        path = endpoint["file_path"]
                        language = self.paths.get(path, endpoint.get("language"))
                        if language in LINKED:
                            supported.add((path, language, extractor, "held-endpoint"))
                    traces = mixed.held.get(encode(winner["key"]), ())
                    matches = [(scope, trace) for scope, trace in traces
                               if trace["receipt"] == receipt and encode(trace["row"]) == encode(value)]
                    require({scope for scope, _ in matches} == supported
                            and len(matches) == len(traces) == len(supported),
                            f"missing, duplicate or conflicting exact D72 L evidence: {ident}")
                    if supported:
                        evidence["exact_L"] = [{"scope": scope, "trace": trace,
                                                "events": mixed.l_rows[scope]} for scope, trace in matches]
            self.sources[ident] = evidence

    def binding(self, ident):
        return {**self.sources[ident], "stream_sha256": self.digests}

    def expected_present(self, ident, cut):
        return cut == "raw-admission" or (cut == "publication" and self.sources[ident]["restore"])


def compare(args):
    proofs = load_proofs(args.proofs)
    write_path_require(not any(p["class"] == WRITE_PATH for p in proofs.values()),
                       "native write proof must be generated from captured arms")
    native_proofs = {}
    native_replay = None
    native_failed = set()
    proof_path = None
    enabled = args.native_direct is not None or args.native_replay is not None
    if enabled:
        write_path_require(args.native_direct is not None and args.native_replay is not None
                           and args.ac54_manifest is not None and args.scope == "mixed"
                           and args.corpus == "gortex" and not args.strict and not args.proofs
                           and args.cut in AC54_CUTS | {"post-external-calls"},
                           "proof is only for mixed D26 native-v-product cuts")
        proof_path = args.ledger.with_name(args.ledger.stem + "-native-write-proof.ndjson")
    mixed = None
    if args.ac54_manifest:
        require(args.scope == "mixed" and (args.cut in AC54_CUTS or enabled or
                                            (args.d72_held and args.cut in D72_CUTS))
                and not args.strict and not proofs,
                "sealed scopes are only for mixed native-v-product cuts")
        mixed = MixedScopes(args)
    held = HeldDeclarations(args, mixed) if args.d72_held else None
    allowed = (K1 | NATIVE | ISOLATION
               if args.scope == "mixed" and not args.strict else frozenset())
    family_stop = []
    totals = Counter()
    by_cause_family = Counter()
    exact_groups = 0
    input_hashes = {arm: digest_file(path) for arm, path in
                    [("native", args.native), ("rebuild", args.rebuild)]}
    k3_cut = None
    k3_count = Counter()
    k3_blocker = None
    if getattr(args, "k3_supported", None) is not None:
        loader = runpy.run_path(str(Path(__file__).with_name("k3-supported.py")))
        k3_cut = loader["for_comparator"](args, input_hashes, key_strings)
        k3_blocker = loader["BLOCKER"]
    if getattr(args, "k3_guest_manifest", None) is not None:
        require(enabled and args.d72_held and args.cut in {
            "pre-framework-1", "post-frameworks", "post-external-calls"},
            "K3 historical comparison requires the mixed D26 private cuts")
        k3 = runpy.run_path(str(Path(__file__).with_name("k3.py")))
        legacy = k3["load_legacy_k3"](args.native.parent.parent, args.k3_guest_manifest)
        k3_cut = legacy.for_cut(args.cut, native_sha256=input_hashes["native"],
                                rebuild_sha256=input_hashes["rebuild"],
                                direct_sha256=digest_file(args.native_direct / args.native.name))
    doc_fts = None
    required_docs = isolated_docs = 0
    if args.native_content_fts is not None:
        doc_content_require(held is not None, "requires checked D72 winners")
        doc_fts, source_sha256, native_rows, admitted, admissions_sha256 = load_doc_content_fts(
            args, input_hashes["native"])
        allowed |= {DOC_CONTENT_SPLIT}
    with sqlite3.connect(args.scratch) as db, args.ledger.open("x") as out:
        ns = load_rows(db, "native", args.native)
        rs = load_rows(db, "rebuild", args.rebuild)
        if doc_fts is not None:
            doc_content_require(sum(ns.values()) == native_rows,
                                "native cut row count differs from receipt")
        for arm, counts in [("native", ns), ("rebuild", rs)]:
            missing = set(args.required_family) - counts.keys()
            if missing:
                family_stop.append({"arm": arm, "missing": sorted(missing)})
        if enabled:
            native_proofs, native_replay, native_failed = generate_write_proofs(
                args, db, input_hashes)
            with proof_path.open("x") as proof_out:
                for proof in native_proofs.values():
                    proof_out.write(encode(proof) + "\n")
        for (family, key), lhs, rhs in differences(db, include_identical=True):
            ident = held.encoded_keys.get((family, key)) if held is not None else None
            elected = ident is not None
            left = list(map(json.loads, lhs)) if doc_fts is not None and family == "N" else None
            doc_required = left is not None and any(map(native_split_doc, left))
            if not elected and not doc_required and lhs == rhs:
                exact_groups += 1
                continue
            row = difference_row(args, family, json.loads(key),
                                 left if left is not None else list(map(json.loads, lhs)),
                                 list(map(json.loads, rhs)))
            difference = difference_id(row)
            if k3_cut is not None and (k3_note := k3_cut.annotate(row)):
                # These witnesses do not authorize a difference class.
                require(not k3_note["proved"], "unexpected K3 acceptance")
                if k3_blocker is not None:
                    k3_note["blocker"] = k3_blocker
                row["k3_candidate"] = k3_note
                k3_count[k3_note["component"]] += 1
            if mixed and mixed.held_scope_files and lhs != rhs:
                mixed.held_scope_changed.update(mixed.affected_files(
                    db, family, row["key"], row["native"], row["rebuild"]) & mixed.held_scope_files)
            native_proof = consume_write_proof(native_proofs, row, difference)
            blocked = (enabled and family == "E"
                       and (raw_write_key(row["key"]) if args.cut == "raw-admission" else call_key(row["key"]))
                       and tuple(row["key"]) in native_failed)
            suspected = enabled and possible_write_delta(row)
            proof = (mixed.classify(db, args.cut, family, row["key"], row["native"], row["rebuild"],
                                    coarse=not (elected or native_proof or blocked or suspected),
                                    held_endpoint=not elected)
                     if mixed and not blocked else proofs.pop(difference, None))
            if elected or doc_required:
                competing = proof is not None or native_proof is not None or blocked or suspected
                proof = None
                required_docs += doc_required
                if ident is not None:
                    held.seen.add(ident)
                    winner = held.winners[ident][1]["value"]
                    expected = [encode(winner)]
                    present = held.expected_present(ident, args.cut)
                    replaced = (family == "E" and not held.sources[ident]["restore"]
                                and not present and bool(lhs) and different_live_edge_at_site(db, row["key"]))
                    if not competing and not replaced and rhs == (expected if present else []):
                        if doc_required:
                            binding = held.binding(ident)
                            if binding["extractor"] == "text":
                                path = winner["file_path"]
                                language, line = admitted.get(path, (None, None))
                                if language == "text":
                                    raw_row = dict(row, rebuild=[winner])
                                    proof = classify_doc_content_split(raw_row, doc_fts.get(row["key"], ()),
                                                                       source_sha256)
                                    if proof:
                                        proof["source"]["path"] = args.native_content_fts.name
                                        proof["admission"] = {"path": "native-events.ndjson",
                                                              "sha256": admissions_sha256,
                                                              "line": line, "language": language}
                        elif lhs == expected:
                            if present:
                                exact_groups += 1
                                continue
                            proof = {}
                        if proof is not None:
                            proof["d72"] = held.binding(ident)
                            if not present:
                                proof["class"] = D72_OMISSION
                                proof.update(exact=False, cause="D72 checked raw winner",
                                             difference_sha256=difference)
                                isolated_docs += doc_required
            elif native_proof:
                # Coarse labels cannot prove a different winner.
                proof = None if proof else native_proof
            named = None if proof is None else proof["class"]
            eligible = (named in allowed and
                        not proof.get("sentinel_changes_framework_output")
                        and (named != "D83 sealed omission"
                             or proof.get("exact_sealed_omission") is True))
            classification = named if eligible else "unknown discrepancy"
            totals[classification] += 1
            by_cause_family[((proof.get("cause") or classification) if eligible else classification,
                             family)] += 1
            if doc_required:
                row["doc_content_required"] = True
            out.write(encode(dict(row, class_=classification,
                                  difference_sha256=difference, proof=proof)))
            out.write("\n")
    missing_live = ([list(ident) for ident in sorted(held.winners.keys() - held.seen)
                     if held.expected_present(ident, args.cut)] if held else [])
    total_groups = exact_groups + sum(totals.values())
    stop = bool(totals["unknown discrepancy"] or missing_live or proofs or native_proofs
                or native_failed or family_stop or k3_blocker is not None)
    scope_counts = None
    if mixed:
        pure = mixed.held_scope_files - mixed.held_scope_changed
        other = mixed.held_scope_changed - mixed.held_scope_classified
        scope_counts = {
            "labeled_files": len(mixed.held_scope_files),
            "files_with_classified_difference": len(mixed.held_scope_classified),
            "files_with_zero_differences": len(pure),
            "files_with_other_differences_only": len(other),
        }
        assert sum(scope_counts[k] for k in ("files_with_classified_difference", "files_with_zero_differences",
                                            "files_with_other_differences_only")) == scope_counts["labeled_files"]
    print(encode({"status": "STOP" if stop else "cut-compared", "held_scope_files": scope_counts,
                  "family_stop": family_stop, "cut": args.cut,
                  **({"doc_content_required": required_docs,
                      "doc_content_reconciled": totals[DOC_CONTENT_SPLIT],
                      "doc_content_isolated": isolated_docs}
                     if doc_fts is not None else {}),
                  **({"d72_missing_live_both_arms": missing_live} if held else {}),
                  "input_sha256": input_hashes, "native_counts": ns,
                  "rebuild_counts": rs, "classes": dict(totals),
                  "compared_key_groups": total_groups, "identical_key_groups": exact_groups,
                  "different_key_groups": sum(totals.values()),
                  "by_cause_family": [{"cause": cause, "family": family, "count": count}
                                      for (cause, family), count in sorted(by_cause_family.items())],
                  **({"k3_candidate_counts": dict(k3_count),
                      "k3_expected_diagnostic_rows": k3_cut.counts(),
                      "k3_credited": 0} if k3_cut else {}),
                  **({"k3_blocker": k3_blocker} if k3_blocker else {}),
                  "unmatched_proofs": sorted(proofs),
                  "native_write_proof": None if not enabled else {
                      "ledger": str(proof_path), "sha256": digest_file(proof_path),
                      "replay": native_replay, "unused": sorted(native_proofs),
                      "unbound": sorted(native_failed)}}))
    return 1 if stop else 0


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("scope", choices=("mixed", "supported", "clean-cold"))
    parser.add_argument("corpus")
    parser.add_argument("cut")
    for name in ("native", "rebuild", "scratch", "ledger"):
        parser.add_argument(name, type=Path)
    parser.add_argument("--proofs", type=Path)
    parser.add_argument("--ac54-manifest", type=Path)
    parser.add_argument("--native-direct", type=Path)
    parser.add_argument("--native-replay", type=Path)
    parser.add_argument("--native-content-fts", type=Path)
    parser.add_argument("--k3-guest-manifest", type=Path,
                        help="compare historical #49 early ID observations without granting credit")
    parser.add_argument(
        "--k3-supported", nargs=3,
        metavar=("GUEST_SEAL", "SEAL_SHA256", "NATIVE_REVISION"),
        help="check sealed supported D26 K3 without credit",
    )
    parser.add_argument("--d72-held", action="store_true")
    parser.add_argument("--strict", action="store_true")
    parser.add_argument("--required-family", action="append", required=True)
    try:
        return compare(parser.parse_args())
    except (ValueError, OSError, KeyError, TypeError, OverflowError, IndexError, sqlite3.Error) as err:
        print(f"STOP: {err}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
