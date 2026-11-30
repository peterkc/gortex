"""Compare one complete logical cut. Inputs remain the source of raw order."""
import argparse
import hashlib
import itertools
import json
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


def load_rows(db, tab, path):
    counts = Counter()

    def rows(stream):
        for i, line in enumerate(stream, 1):
            row = json.loads(line, object_pairs_hook=unique_fields)
            if not isinstance(row, list) or len(row) != 3:
                raise ValueError(f"{path}:{i}: expected [family,key,value]")
            family, key, value = row
            if not isinstance(family, str) or not family or key is None:
                raise ValueError(f"{path}:{i}: invalid family or key")
            counts[family] += 1
            yield family, encode(key), i, encode(value)

    db.execute(f"CREATE TABLE {tab}(family, key, ord, value, "
               "PRIMARY KEY (family, key, ord)) WITHOUT ROWID")
    with path.open(encoding="utf-8") as stream:
        db.executemany(f"INSERT INTO {tab} VALUES (?,?,?,?)", rows(stream))
    if not counts:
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

    def classify(self, db, cut, family, key, lhs, rhs):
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
            for scope, trace in self.held.get(encode(key), ()):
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
            return self.held_scope(db, cut, family, key, lhs, rhs)
        if len(by_cause) != 1:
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


def compare(args):
    proofs = load_proofs(args.proofs)
    mixed = None
    if args.ac54_manifest:
        require(args.scope == "mixed" and args.cut in AC54_CUTS and not args.strict
                and not proofs, "sealed scopes are only for mixed native-v-product cuts")
        mixed = MixedScopes(args)
    allowed = (K1 | NATIVE | ISOLATION
               if args.scope == "mixed" and not args.strict else frozenset())
    family_stop = []
    totals = Counter()
    by_cause_family = Counter()
    exact_groups = 0
    input_hashes = {arm: digest_file(path) for arm, path in
                    [("native", args.native), ("rebuild", args.rebuild)]}
    with sqlite3.connect(args.scratch) as db, args.ledger.open("x") as out:
        ns = load_rows(db, "native", args.native)
        rs = load_rows(db, "rebuild", args.rebuild)
        for arm, counts in [("native", ns), ("rebuild", rs)]:
            missing = set(args.required_family) - counts.keys()
            if missing:
                family_stop.append({"arm": arm, "missing": sorted(missing)})
        for (family, key), lhs, rhs in differences(db, include_identical=True):
            if lhs == rhs:
                exact_groups += 1
                continue
            row = {"scope": args.scope, "corpus": args.corpus,
                   "cut": args.cut, "family": family, "key": json.loads(key),
                   "native": list(map(json.loads, lhs)),
                   "rebuild": list(map(json.loads, rhs))}
            ident = hashlib.sha256(encode(row).encode()).hexdigest()
            if mixed and mixed.held_scope_files:
                mixed.held_scope_changed.update(mixed.affected_files(
                    db, family, row["key"], row["native"], row["rebuild"]) & mixed.held_scope_files)
            proof = (mixed.classify(db, args.cut, family, row["key"], row["native"], row["rebuild"])
                     if mixed else proofs.pop(ident, None))
            named = None if proof is None else proof["class"]
            eligible = (named in allowed and
                        not proof.get("sentinel_changes_framework_output")
                        and (named != "D83 sealed omission"
                             or proof.get("exact_sealed_omission") is True))
            classification = named if eligible else "unknown discrepancy"
            totals[classification] += 1
            by_cause_family[((proof.get("cause") or classification) if eligible else classification,
                             family)] += 1
            out.write(encode(dict(row, class_=classification,
                                  difference_sha256=ident, proof=proof)))
            out.write("\n")
    total_groups = exact_groups + sum(totals.values())
    stop = bool(totals["unknown discrepancy"] or len(proofs) or family_stop)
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
                  "input_sha256": input_hashes, "native_counts": ns,
                  "rebuild_counts": rs, "classes": dict(totals),
                  "compared_key_groups": total_groups, "identical_key_groups": exact_groups,
                  "different_key_groups": sum(totals.values()),
                  "by_cause_family": [{"cause": cause, "family": family, "count": count}
                                      for (cause, family), count in sorted(by_cause_family.items())],
                  "unmatched_proofs": sorted(proofs)}))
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
    parser.add_argument("--strict", action="store_true")
    parser.add_argument("--required-family", action="append", required=True)
    try:
        return compare(parser.parse_args())
    except (ValueError, OSError, KeyError, TypeError, OverflowError, IndexError, sqlite3.Error) as err:
        print(f"STOP: {err}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
