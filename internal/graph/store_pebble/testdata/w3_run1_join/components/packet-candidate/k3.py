"""K3 private-cut row comparison, with separate historical diagnostics."""

from collections import Counter
from collections.abc import Mapping, Sequence
from dataclasses import dataclass
import hashlib
import json
from pathlib import Path


CUTS = ("pre-framework-1", "post-frameworks", "post-external-calls")
CLASS = "K3 early ID overlay"
LEGACY_MANIFEST = (
    "3beacaffa7c2b9add8cab5edcf0e4e3e4c52ffcb43d70dc3c5cabb0f05da669e"
)
ARMS = ("ORACLE", "PRODUCT", "ORACLE-DIRECT")
NATIVE_BATCH = "native-contracts-before-write"
SELECTOR_GAP = "no independent complete D72-selected native registry"


class K3Refusal(ValueError):
    """Incomplete or inconsistent K3 evidence."""


def require(ok: bool, why: str) -> None:
    if not ok:
        raise K3Refusal(f"K3: {why}")


def unique(pairs):
    out = {}
    for key, value in pairs:
        require(key not in out, f"duplicate witness key {key!r}")
        out[key] = value
    return out


def encode(value) -> str:
    # Keep absent/null, bool/int, and array order distinct.
    return json.dumps(value, sort_keys=True, allow_nan=False)


def same(left, right) -> bool:
    return encode(left) == encode(right)


def overlay(id_: str, owner: str) -> dict:
    return {"id": id_, "kind": "contract", "name": id_,
            "file_path": owner, "start_line": 0, "language": "contract",
            "fetched_at": "0001-01-01T00:00:00Z"}


def _key(family: str, key):
    return tuple(key) if family == "E" else key


def graph(rows: Sequence, *, product: bool = False) -> dict:
    result = []
    for family, key, value in rows:
        if product and family in ("shape", "omission"):
            continue
        if family == "N":
            val = value["node"] if product else value
            meta = val["meta"]
            expect = overlay(key, val["file_path"])
            require(isinstance(meta, dict) and set(val) == {*expect, "meta"}
                    and all(same(val[k], v) for k, v in expect.items()),
                    f"invalid full contract node {key!r}")
        elif family == "E":
            val = value["edge"] if product else value
            fields = ("from", "kind", "to", "file_path", "line")
            require(same(list(key), [val[k] for k in fields])
                    and key[1] in {"consumes", "provides", "handles_route"}
                    and type(key[4]) is int and val["confidence_bits"] == 0
                    and isinstance(val["meta"], dict)
                    and {"contract_owner_type", "contract_owner_symbol_id",
                         "contract_owner_meta"} <= val["meta"].keys(),
                    f"invalid contract ownership edge {key!r}")
        else:
            raise K3Refusal(f"K3: unexpected batch family {family!r}")
        result.append(((family, _key(family, key)), val))
    indexed = unique(result)
    ids = set(_ids(indexed))
    require(all(key[2] in ids for family, key in indexed if family == "E"),
            "owner edge without contract target")
    return indexed


def _ids(rows: Mapping) -> dict:
    return {key: v["file_path"] for (family, key), v in rows.items()
            if family == "N"}


def id_set(rows: Sequence) -> set:
    indexed = unique((key, value) for family, key, value in rows
                     if family == "contract-ID" and key == value)
    require(len(indexed) == len(rows), "malformed late ID stream")
    return set(indexed)


def verify_boundaries(expected: Mapping, *, clone: Mapping,
                      position_one: Mapping, observed: Mapping,
                      late_complete: set, late_selected: set,
                      sealed_ids: set) -> None:
    require(set(CUTS) == set(observed),
            "missing or unsupported overlay cut")
    require(expected == clone == position_one
            and all(cut_map == expected for cut_map in observed.values()),
            "overlay owner/ID sets differ across boundaries")
    require(set(expected) == late_complete, "early vs complete late IDs")
    require(late_selected == sealed_ids and late_selected <= late_complete,
            "selected vs sealed late IDs")


@dataclass(frozen=True, slots=True)
class K3Cut:
    cut: str
    expected: Mapping
    exact_selector: bool

    def annotate(self, row: Mapping) -> dict | None:
        """Check an exact raw group without mutating it or its proof."""
        if row["cut"] != self.cut or row["family"] not in {"N", "E"}:
            return None
        family = row["family"]
        key = _key(family, row["key"])
        match = self.expected.get((family, key))
        if match is None:
            return None
        lhs, rhs, reason = match
        if encode(row["native"]) != lhs or encode(row["rebuild"]) != rhs:
            return None
        proved = self.exact_selector and reason in {
            "node-overlay", "edge-stage-timing"
        }
        blocker = None
        if reason in {"held-node", "held-edge", "shared-held-owner"}:
            blocker = "requires separate D72/D83 proof"
        elif not proved:
            blocker = SELECTOR_GAP
        return {"class": CLASS, "component": reason, "proved": proved,
                "exact": False, "blocker": blocker}

    def counts(self) -> dict:
        return dict(Counter(reason for _, _, reason in self.expected.values()))


def _projection(native: Mapping, selected: Mapping, held: set) -> dict:
    matches = {}
    require(selected.keys() <= native.keys(), "extra selected contract row")
    for ident, before in native.items():
        after = selected.get(ident)
        family, key = ident
        if after is None:
            require(before["file_path"] in held,
                    f"unproved absent contract row {ident!r}")
            reason = "held-node" if family == "N" else "held-edge"
            rhs = []
        elif family == "N":
            rhs = [overlay(key, after["file_path"])]
            if before["file_path"] == after["file_path"]:
                require(same(before, after), f"changed retained node {key!r}")
                reason = "node-overlay"
            else:
                require(before["file_path"] in held
                        and after["file_path"] not in held,
                        f"unproved owner shift {key!r}")
                reason = "shared-held-owner"
        else:
            require(same(before, after), f"changed retained edge {key!r}")
            rhs = []
            reason = "edge-stage-timing"
        matches[ident] = (encode([before]), encode(rhs), reason)
    return matches


def prove_k3(cut: str, *, native_rows: Sequence,
             isolated_native_rows: Sequence | None, product_batch: Sequence,
             held: set, clone: Mapping, position_one: Mapping,
             observed: Mapping, late_complete: set, late_selected: set,
             product_sealed_rows: Sequence) -> K3Cut:
    """Pure predicate for custody-checked, independent native selector rows.

    `observed` holds complete Product C3 N/E triples by cut. The caller
    owns selector provenance and physical/query closure. Do not adapt
    this to take a candidate digest or Product router output as native.
    """
    require(cut in CUTS, f"unsupported cut {cut!r}")
    require(isolated_native_rows is not None, SELECTOR_GAP)
    native = graph(native_rows)
    independent = graph(isolated_native_rows)
    selected = graph(product_batch, product=True)
    require(same_rows(independent, selected),
            "selected full N/E batch differs")
    require(not any(v["file_path"] in held for v in independent.values()),
            "held owner in isolated native selector")
    ids = _ids(independent)
    wanted = {("N", id_): overlay(id_, path) for id_, path in ids.items()}
    observed_ids = {}
    for at, rows in observed.items():
        actual = unique(((fam, _key(fam, key)), v) for fam, key, v in rows)
        require(same_rows(actual, wanted), f"wrong private overlay at {at}")
        observed_ids[at] = _ids(actual)
    sealed = graph(product_sealed_rows)
    verify_boundaries(ids, clone=clone, position_one=position_one,
                      observed=observed_ids, late_complete=late_complete,
                      late_selected=late_selected,
                      sealed_ids=set(_ids(sealed)))
    require(same_rows(sealed, selected), "batch vs sealed full N/E differs")
    return K3Cut(cut, _projection(native, independent, held), True)


def same_rows(left: Mapping, right: Mapping) -> bool:
    return left.keys() == right.keys() and all(
        same(value, right[key]) for key, value in left.items()
    )


def _seal(guest_manifest: Path) -> dict:
    raw = guest_manifest.read_bytes()
    require(hashlib.sha256(raw).hexdigest() == LEGACY_MANIFEST,
            "wrong legacy Guest manifest")
    prefix = "receipts/U5/gortex-mixed/"
    return unique((name[len(prefix):], digest)
                  for digest, name in (line.split("  ", 1)
                                       for line in raw.decode().splitlines())
                  if name.startswith(prefix))


def _read(root: Path, seals: Mapping, arm: str, filename: str) -> list:
    relative = f"{arm}/{filename}.ndjson"
    path = root / relative
    require(path.is_file() and not path.is_symlink()
            and not path.parent.is_symlink(),
            f"missing or symlinked sealed stream {relative}")
    limit = 4 * 1024 * 1024  # Only small #49 witness streams, not graph cuts.
    with path.open("rb") as stream:
        raw = stream.read(limit + 1)
    require(len(raw) <= limit, f"oversized sealed stream {relative}")
    require(hashlib.sha256(raw).hexdigest() == seals.get(relative),
            f"wrong sealed stream {relative}")
    return [json.loads(line, object_pairs_hook=unique)
            for line in raw.splitlines()]


@dataclass(frozen=True, slots=True)
class LegacyK3:
    seals: Mapping
    expected: Mapping

    def for_cut(self, cut: str, *, native_sha256: str, rebuild_sha256: str,
                direct_sha256: str) -> K3Cut:
        """Bind to the actual full-input hashes computed by the comparator."""
        require(cut in CUTS, f"unsupported cut {cut!r}")
        actual = (native_sha256, rebuild_sha256, direct_sha256)
        bound = tuple(self.seals[f"{arm}/{cut}.ndjson"] for arm in ARMS)
        require(actual == bound, f"unbound legacy {cut} streams")
        return K3Cut(cut, self.expected, False)


def _record_order(record: Mapping) -> tuple:
    return tuple(record[k] for k in ("id", "file_path", "symbol_id", "role",
                                    "line"))


def _check_election(trace: Sequence, selected: Mapping) -> None:
    records = unique((_record_order(r["value"]["record"]), r["value"])
                     for r in trace if r["tag"] == "record-election")
    require(len(records) == len(trace), "unknown election event")
    winners = {}
    for order, election in sorted(records.items()):
        id_, path, symbol, role, line = order
        first = id_ not in winners
        require(election["keep"] is True and election["winner"] is first,
                f"unexpected Product election at {order!r}")
        if first:
            node = selected["N", id_]
            record = election["record"]
            meta = node["meta"]
            require(node["file_path"] == path
                    and (meta["symbol_id"], meta["role"], meta["line"])
                    == (symbol, role, line)
                    and meta["type"] == record["type"]
                    and same(meta["confidence"], record["confidence"])
                    and same(meta["contract_meta"], record.get("meta")),
                    f"winner differs from late Product node {id_!r}")
            winners[id_] = path
    require(winners == _ids(selected), "incomplete Product election")


def _check_sources(rows: Sequence, expected: Mapping, held: set) -> None:
    kinds = {"root-dependencies", "constant-refresh", "post-main-DI",
             "pre-router-join", "post-router-join"}
    require({r[0] for r in rows} == kinds, "incomplete four-input capture")
    pre, = [(key, value) for tag, key, value in rows
            if tag == "pre-router-join"]
    post, = [(key, value) for tag, key, value in rows
             if tag == "post-router-join"]
    require(pre[0] == post[0] == "" and pre[1]["facts"],
            "mixed or missing router capture")
    selected = {}
    for record in sorted(post[1]["records"], key=_record_order):
        path = record["file_path"]
        require(path not in held, f"held early record {path!r}")
        selected.setdefault(record["id"], path)
    require(selected == expected, "post-router Product owner set differs")
    (modules,) = [value for tag, key, value in rows
                  if tag == "root-dependencies" and key == "go.mod"]
    require(len(set(modules)) == len(modules)
            and {f"dep::{module}" for module in modules}
            == {id_ for id_, path in expected.items() if path == "go.mod"},
            "root dependencies differ")
    constants = unique((key, value) for tag, key, value in rows
                       if tag == "constant-refresh")
    require(not constants.keys() & held, "held constant refresh")
    for tag, key, value in rows:
        if tag == "post-main-DI":
            record = value["record"]
            require(record["id"] == key and record["file_path"] not in held,
                    f"invalid post-main DI source {key!r}")


def _held_paths(census: Mapping, receipts: Sequence,
                opens: Sequence, inputs: Mapping) -> set:
    held = unique((path, val) for tag, path, val in receipts
                  if tag == "held-receipt")
    used = unique(((tag, path), val) for tag, path, val in opens)
    require(len(receipts) == len(held) and len(used) == 2 * len(held),
            "incomplete held receipt opens")
    for path, val in held.items():
        require(census["by_path"][path] == val["extractor"]
                and inputs[path] == val["input"]
                and val["input"]["Path"] == path
                and all(used[tag, path]["key"] == val["key"] for tag in (
                    "D83-raw-omission-open", "D83-raw-omission-checked")),
                f"held receipt custody differs for {path!r}")
    return {path for path, origin in census["origins"].items()
            if origin in held}


def load_legacy_k3(receipt: Path, guest_manifest: Path) -> LegacyK3:
    """Reconcilable #49 observations. Never emits an acceptance proof."""
    seals = _seal(guest_manifest)

    def read(name, arm="PRODUCT"):
        return _read(receipt, seals, arm, name)

    accepted = unique((path, sha) for tag, path, sha in read("accepted-inputs")
                      if tag == "file")
    inputs = unique((r["input"]["Path"], r) for r in read("owner-inputs"))
    (census,) = read("census")
    require({path: r["sha256"] for path, r in inputs.items()} == accepted
            and set(census["by_path"]) == accepted.keys()
            and set(census["origins"].values()) == accepted.keys(),
            "Product census/accepted inputs differ")
    held = _held_paths(census, read("holdout-checked-receipts"),
                       read("holdout-receipt-opens"),
                       {path: r["input"] for path, r in inputs.items()})
    arms = []
    for arm in ("ORACLE", "ORACLE-DIRECT"):
        admitted = unique((path, sha) for tag, path, sha in
                          read("accepted-inputs", arm) if tag == "file")
        require(admitted == accepted, f"{arm} accepted inputs differ")
        facts = unique(((tag, path), val) for tag, path, val in
                       read("native-parse-facts", arm))
        require({p for (tag, p) in facts if tag == "raw-parse-sidecar"}
                == accepted.keys() and all(
                    accepted[p] == v["sha256"]
                    for (tag, p), v in facts.items()
                    if tag == "prepared-source"
                ), f"{arm} native raw parse custody differs")
        arms.append(graph(read(NATIVE_BATCH, arm)))
    native, direct = arms
    require(same_rows(native, direct), "native before-write arms differ")

    selected = graph(read("contract-batches"), product=True)
    expected = _ids(selected)
    _check_election(read("contract-trace"), selected)
    _check_sources(read("holdout-early-sources"), expected, held)
    events = unique((r["cut"], r["ids"]) for r in read("early-contract-ids"))
    (clone,) = read("holdout-clone-ids")
    (position_one,) = read("holdout-position-1-ids")
    (dispatch,) = read("holdout-position-1-dispatch")
    require(set(events) == {"before-clones", CUTS[0]}
            and events["before-clones"] == events[CUTS[0]] == expected
            and clone == position_one == dispatch["ids"] == expected
            and dispatch["selected"] is True, "legacy early owner maps differ")
    require(id_set(read("late-complete-ids")) == set(expected),
            "legacy early vs complete late IDs differ")
    require(id_set(read("late-selected-ids")) == set(expected),
            "legacy selected late IDs vs batch differ")
    return LegacyK3(seals, _projection(native, selected, held))
