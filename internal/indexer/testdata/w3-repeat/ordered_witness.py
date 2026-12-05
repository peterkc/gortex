"""W1-only exact ordered counts from authenticated arm-local streams."""

from collections import Counter
from contextlib import closing
import re

# The comparator supplies its shared helpers as pair via run_path.


AC54_STAGES = {
    "published-relations": 3, "published-contracts": 6, "publication": 5,
}
RULES = {
    **{f"{cut}-ac54.ndjson": f"{cut}-families-L-O"
       for cut in AC54_STAGES},
    "post-isolation-holdout-scopes.ndjson": "post-isolation-f-t-v",
    "before-restore-holdout-scopes.ndjson": "post-isolation-f-t-v",
    "holdout-raw-winners.ndjson.gz": "raw-admission-n-e",
}
RAW_SCOPE = "raw-admission-holdout-scopes.ndjson"
PROFILE = "profile-ranks.ndjson"
C5 = "c5-rank.ndjson"
C5_PREFIXES = {
    "main": {"main"}, "OverlayFile": {"overlay", "file"},
    "GET": {"get"}, "POST": {"post"}, "http": {"http"},
}
PROFILE_LIMITS = dict(zip(pair.RANKS, (160, 160, 400, 50, 50, 50, 50)))
RAW_PHYSICAL = "raw-admission-physical.ndjson.gz"
POST_PHYSICAL = "post-isolation-physical.ndjson.gz"
SCOPE_FIELDS = {"p", "f", "t", "v"}


def witness_rule(name, rule):
    """True for one exact variant; refuse misplaced or overridden variants."""
    pair.need(isinstance(rule, dict), name, "malformed ordered rule")
    if name in RULES:
        pair.need(rule == {"witness_rows": RULES[name]}, name,
                  "wrong exact witness-rule variant")
        return True
    pair.need("witness_rows" not in rule, name, "foreign witness-rule variant")
    return False


def validate_spec(spec):
    """Call during verify_spec, in addition to the existing ordinary checks."""
    ordered = spec["ordered"]
    for name in RULES:
        pair.need(name in ordered, name, "mandatory witness rule missing")
        witness_rule(name, ordered[name])
    for name, size in ((RAW_SCOPE, 1), (PROFILE, 7)):
        rule = ordered.get(name)
        pair.need(isinstance(rule, dict) and
                  all(type(n) is int for n in rule.values()) and
                  rule == {"min_rows": size, "max_rows": size},
                  name, "wrong mandatory static ordered count")
    pair.need(spec["logical"].get(C5) == {
        "prefix-counts": "positive", "hits": "positive"}, C5,
        "mandatory C5 logical families missing")
    for name, rule in ordered.items():
        witness_rule(name, rule)
    witnesses = {RAW_PHYSICAL, POST_PHYSICAL}
    witnesses.update(f"{cut}-witness.ndjson" for cut in AC54_STAGES)
    pair.need({RAW_PHYSICAL, POST_PHYSICAL} <= spec["physical"].keys(),
              "ordered witnesses", "physical witness not compared")
    for cut in AC54_STAGES:
        name = f"{cut}-witness.ndjson"
        pair.need(ordered.get(name) == {"min_rows": 1, "max_rows": 1},
                  name, "publication witness not compared exactly once")
        pair.need(f"{cut}-physical.ndjson.gz" in spec["physical"], name,
                  "publication physical witness not compared")
    witnesses.update(f"{cut}-physical.ndjson.gz" for cut in AC54_STAGES)
    required = set(RULES) | witnesses | {RAW_SCOPE, PROFILE, C5}
    for arm in pair.ARMS:
        pair.need(required <= set(spec["streams"][arm]), arm,
                  "missing mandatory ordered stream or witness")


def publication_rows(root, cut, limit, check):
    name = f"{cut}-witness.ndjson"
    pair.private_path(root / name)
    w = pair.one(root / name, limit, check)
    stage, families = w.get("Stage"), w.get("Families", False)
    pair.need(type(stage) is int and stage == AC54_STAGES[cut]
              and (families is None or isinstance(families, list)), name,
              "wrong witness cut or malformed Families")
    seen = set()
    counts = {}
    for record in families or ():
        pair.need(isinstance(record, dict) and set(record) == {
            "Family", "Count", "Digest"}, name, "malformed witness record")
        fam, size, digest = (record["Family"], record["Count"],
                             record["Digest"])
        pair.need(type(fam) is int and 0 <= fam <= 255 and fam not in seen
                  and type(size) is int and 0 <= size < 1 << 64
                  and isinstance(digest, list) and len(digest) == 32
                  and all(type(n) is int and 0 <= n <= 255 for n in digest),
                  name, "invalid or repeated witness family")
        seen.add(fam)
        counts[fam] = size
    pair.need(cut != "published-relations" or counts.get(79, 0) == 0,
              name, "O family before Contracts")
    return 1 + counts.get(76, 0) + counts.get(79, 0)


def holdout_counts(root, name, fields, limit, check):
    pair.private_path(root / name)
    prefix = {b"g!" + field.encode(): field for field in fields}
    counts = Counter({field: 0 for field in fields})
    with closing(pair.physical_rows(root / name, limit, check)) as source:
        for key, value in source:
            if key[:3] in prefix:
                pair.need(len(key) > 3, name, "bare holdout marker")
                counts[prefix[key[:3]]] += 1
    return counts


def scope_rows(root, name, want, limit, check):
    pair.private_path(root / name)
    observed = Counter({field: 0 for field in SCOPE_FIELDS})
    footer = None
    previous = ""
    with closing(pair.rows(root / name, limit, check)) as source:
        for row in source:
            pair.need(footer is None, name, "row after holdout footer")
            if isinstance(row, dict):
                footer = row
                continue
            pair.need(isinstance(row, list) and len(row) in (3, 4)
                      and type(row[0]) is str and row[0] in "ftv"
                      and len(row[0]) == 1 and row[0] >= previous
                      and ((row[0] == "t") == (len(row) == 3)), name,
                      "wrong holdout row shape or family order")
            previous = row[0]
            observed[row[0]] += 1
    pair.need(isinstance(footer, dict) and set(footer) == SCOPE_FIELDS
              and all(type(n) is int and n >= 0 for n in footer.values()),
              name, "missing or malformed holdout footer")
    observed["p"] = want["p"]  # p is counted, never emitted as a data row.
    pair.need(footer == dict(want) == dict(observed), name,
              "holdout rows/footer differ from physical witness")


def arm_bounds(root, limit, check):
    raw = holdout_counts(root, RAW_PHYSICAL, "pneftv", limit, check)
    pair.need(not any(raw[f] for f in "ftv"), RAW_PHYSICAL,
              "framework marker before isolation")
    post = holdout_counts(root, POST_PHYSICAL, "pftv", limit, check)
    pair.need(post["p"] == 0, POST_PHYSICAL, "p survived isolation")
    scope_rows(root, RAW_SCOPE,
               {"p": raw["p"], "f": 0, "t": 0, "v": 0}, limit, check)
    expected = {f"{cut}-ac54.ndjson": publication_rows(
        root, cut, limit, check) for cut in AC54_STAGES}
    for cut in ("post-isolation", "before-restore"):
        name = f"{cut}-holdout-scopes.ndjson"
        scope_rows(root, name, post, limit, check)
        expected[name] = 1 + post["f"] + post["t"] + post["v"]
    scope_size = expected["post-isolation-holdout-scopes.ndjson"]
    pair.ordered(root / "post-isolation-holdout-scopes.ndjson",
                 root / "before-restore-holdout-scopes.ndjson",
                 {"min_rows": scope_size, "max_rows": scope_size},
                 limit, check)
    expected["holdout-raw-winners.ndjson.gz"] = raw["n"] + raw["e"]
    return expected


def resolve_bounds(run, streams, spec, limit, check):
    """After verify_arm; never accept counts from the target stream itself."""
    validate_spec(spec)
    pair.need(set(streams) == set(pair.ARMS), "ordered witnesses",
              "missing or foreign arm")
    expected_by_arm = {}
    for arm in pair.ARMS:
        root = streams[arm]
        pair.need(root == run / f"{arm}-owner" / "streams", arm,
                  "wrong arm witness root")
        pair.private_path(root, directory=True)
        expected_by_arm[arm] = arm_bounds(root, limit, check)
    high, low = (expected_by_arm[arm] for arm in pair.ARMS)
    pair.need(high == low, "ordered witnesses", "arm witness counts differ")
    return {name: {"min_rows": high[name], "max_rows": high[name]}
            for name in RULES}


def check_ranks(root, limit, check):
    """Independent exact shape inventory, not measured score qualification."""
    observed = set()
    with closing(pair.rows(root / C5, limit, check)) as source:
        for row in source:
            pair.need(isinstance(row, list) and len(row) == 3
                      and type(row[0]) is str and type(row[1]) is str, C5,
                      "malformed C5 rank row")
            family, query, value = row
            key = family, query
            pair.need(family in ("prefix-counts", "hits")
                      and query in C5_PREFIXES and key not in observed, C5,
                      "foreign or duplicate C5 rank query")
            observed.add(key)
            if family == "prefix-counts":
                pair.need(isinstance(value, dict)
                          and set(value) == C5_PREFIXES[query]
                          and all(type(n) is int and 0 < n < 1 << 63
                                  for n in value.values()), C5,
                          "wrong C5 prefix-count shape")
            else:
                pair.need(isinstance(value, list) and len(value) <= 50
                          and all(isinstance(h, list) and len(h) == 2
                                  and isinstance(h[0], str) and h[0]
                                  and type(h[1]) is int and 0 <= h[1] < 1 << 64
                                  for h in value), C5,
                          "wrong C5 hit shape or score bits")
    pair.need(observed == {(f, q) for f in ("prefix-counts", "hits")
                           for q in C5_PREFIXES}, C5,
              "missing C5 rank query rows")
    count = 0
    with closing(pair.rows(root / PROFILE, limit, check)) as source:
        for count, row in enumerate(source, 1):
            pair.need(count <= len(pair.RANKS) and isinstance(row, list)
                      and len(row) == 3 and row[:2] == [
                          "rank-ordered", pair.RANKS[count - 1]]
                      and isinstance(row[2], list)
                      and len(row[2]) <= PROFILE_LIMITS[row[1]]
                      and all(isinstance(h, list) and len(h) == 2
                              and isinstance(h[0], str) and h[0]
                              and isinstance(h[1], str)
                              and re.fullmatch(r"[0-9a-f]{16}", h[1])
                              for h in row[2]), PROFILE,
                      "wrong profile rank row shape or query")
    pair.need(count == len(pair.RANKS), PROFILE, "missing profile rank rows")
