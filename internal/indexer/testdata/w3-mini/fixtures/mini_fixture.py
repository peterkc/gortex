"""Materialize source-only W3 mini fixtures and check Product witnesses."""
import argparse
import gzip
from hashlib import sha256
import json
from pathlib import Path
import re
import subprocess
import sys


ROOT = Path(__file__).resolve().parent
CASES = ("built-empty", "isolated-control", "mixed-deciding", "profile")
PROFILES = ("full", "default")
REVISIONS = ("prior", "tip")


def need(ok, message):
    if not ok:
        raise ValueError(message)


def load(path):
    return json.loads(path.read_text(encoding="utf-8"))


def expectation(case, revision="tip"):
    return load(ROOT / "expectations.json")[revision][case]


def save(path, doc):
    with path.open("x", encoding="utf-8") as stream:
        json.dump(doc, stream, sort_keys=True)
        stream.write("\n")


def source(case, revision):
    files = load(ROOT / "sources.json")[revision][case]
    expected = expectation(case, revision)
    actual = {p: sha256(v.encode()).hexdigest() for p, v in files.items()}
    need(actual == expected["manifest_files"], "source/manifest mismatch")
    need({p: len(files[p].encode()) for p in expected["files"]}
         == expected["sizes"], "source/accepted size mismatch")
    return files


def write_source(corpus, files):
    for name, text in files.items():
        path = corpus / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(text.encode())
        path.chmod(0o644)


def git(corpus, *args, date="2026-11-27T00:00:00Z"):
    # Invoked only in the authorized Linux CI fixture setup, never locally.
    need(sys.platform == "linux", "Git fixture setup is Linux-only")
    env = {"PATH": "/usr/bin:/bin", "LC_ALL": "C", "HOME": "/dev/null",
           "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null",
           "GIT_NO_REPLACE_OBJECTS": "1", "GIT_TERMINAL_PROMPT": "0",
           "GIT_AUTHOR_DATE": date, "GIT_COMMITTER_DATE": date}
    command = ["git", "-C", str(corpus), "-c", "user.name=W3 fixture",
               "-c", "user.email=w3-fixture@invalid.example", "-c",
               "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false",
               "-c", "core.autocrlf=false", *args]
    return subprocess.run(command, check=True, env=env, text=True,
                          stdout=subprocess.PIPE).stdout.strip()


def create_history(case, corpus, revision):
    git(corpus, "init", "-q", "--template=", "--object-format=sha1",
        "--initial-branch=mini")
    commits = {}
    for rev in REVISIONS:
        write_source(corpus, source(case, rev))
        git(corpus, "add", "--", ".")
        message = ("W3 holdout control" if rev == "tip"
                   else "W3 prior control")
        git(corpus, "commit", "-qm", message)
        commits[rev] = git(corpus, "rev-parse", "HEAD")
        need(re.fullmatch("[0-9a-f]{40}", commits[rev]), "invalid commit")
    need(commits["prior"] != commits["tip"], "history did not change")
    if revision == "prior":
        git(corpus, "checkout", "--detach", "-q", commits[revision])
    need(git(corpus, "rev-parse", "HEAD") == commits[revision],
         "wrong fixture HEAD")
    need(git(corpus, "status", "--porcelain") == "", "dirty fixture")
    return commits


def materialize(case, dest, revision="tip", *, with_git=False):
    if with_git:
        need(sys.platform == "linux", "Git fixture setup is Linux-only")
    expected = expectation(case, revision)
    files = source(case, revision)
    dest.mkdir()
    corpus = dest / "corpus"
    corpus.mkdir()
    manifest = {"corpus": expected["corpus"], "scope": expected["scope"],
                "files": expected["manifest_files"]}
    save(dest / "expectation.json", expected)
    save(dest / "manifest.unbound.json", manifest)
    if with_git:
        commits = create_history(case, corpus, revision)
        need(commits == expected["commits"], "unexpected fixture Git identity")
        save(dest / "history.json", commits)
        save(dest / "manifest.json", {**manifest, "commit": commits[revision]})
    else:
        write_source(corpus, files)
    for name, text in files.items():
        need((corpus / name).read_bytes() == text.encode(),
             f"materialized bytes differ: {name}")


def rows(path):
    opener = gzip.open if path.suffix == ".gz" else open
    with opener(path, "rt", encoding="utf-8") as stream:
        for line in stream:
            yield json.loads(line)


def singleton(path):
    row, = rows(path)
    return row


def unique(pairs):
    result = {}
    for key, value in pairs:
        need(key not in result, f"duplicate witness: {key}")
        result[key] = value
    return result


def contracts(nodes):
    return {key: val["file_path"] for key, val in nodes.items()
            if val["kind"] == "contract" and val["language"] == "contract"}


def graph_rows(out, name):
    nodes = {}
    edges = {}
    for family, key, value in rows(out / (name + ".ndjson")):
        need(family in ("N", "E"), f"bad graph family: {family}")
        target, ident = (nodes, key) if family == "N" else (edges, tuple(key))
        need(ident not in target, f"repeated graph identity: {ident}")
        target[ident] = value
    return nodes, edges


def check_contracts(out, graph, witnesses):
    want = witnesses["contracts"]
    need(singleton(out / "holdout-clone-ids.ndjson") == want,
         "wrong independent early ID/owner map")
    dispatch = singleton(out / "holdout-position-1-dispatch.ndjson")
    need(dispatch["ids"] == want and type(dispatch["selected"]) is bool,
         "wrong position-one dispatch")
    path = out / "holdout-position-1-ids.ndjson"
    if dispatch["selected"]:
        need(singleton(path) == want, "wrong position-one read")
    else:
        need(not path.exists(), "unselected position-one read")
    for name in ("late-complete-ids", "late-selected-ids"):
        actual = unique((key, value) for family, key, value in
                        rows(out / (name + ".ndjson"))
                        if family == "contract-ID")
        need(actual == {k: k for k in want}, f"wrong private IDs: {name}")
    for cut in ("published-contracts", "published-derived", "publication"):
        need(contracts(graph[cut][0]) == want, f"wrong contracts: {cut}")
    for cut in ("published-manifest", "published-file_graph",
                "published-relations"):
        need(not contracts(graph[cut][0]), f"early published contracts: {cut}")


def check_held(out, graph, witnesses):
    held = unique((key, val) for family, key, val in
                  rows(out / "holdout-checked-receipts.ndjson")
                  if family == "held-receipt")
    need(set(held) == set(witnesses["held_paths"]), "wrong held path set")
    need(all(val["extractor"] == "python" for val in held.values()),
         "wrong held extractor")
    opens_path = out / "holdout-receipt-opens.ndjson"
    opens = unique(((tag, path), value) for tag, path, value in
                   rows(opens_path)) if opens_path.exists() else {}
    tags = ("D83-raw-omission-open", "D83-raw-omission-checked")
    need(set(opens) == {(tag, path) for tag in tags for path in held},
         "wrong held receipt read inventory")
    if held:
        receipts = unique((row["key"], row["sha256"]) for row in
                          rows(out / "parse-receipts.ndjson"))
        for path, value in held.items():
            key = value["key"]
            need(all(opens[tag, path]["key"] == key for tag in tags),
                 f"wrong held receipt key: {path}")
            checked = opens[tags[1], path]["payload_sha256"]
            need(checked == receipts[key],
                 f"changed held receipt payload: {path}")
    raw = list(rows(out / "holdout-raw-winners.ndjson.gz"))

    def identity(row):
        return row["family"], (tuple(row["key"]) if row["family"] == "E"
                               else row["key"])
    raw_by_id = unique((identity(row), row) for row in raw)
    need(bool(raw) == bool(held), "wrong raw held presence")
    restored_rows = list(rows(out / "holdout-restored.ndjson.gz"))
    need(restored_rows and restored_rows[-1][:2] ==
         ["restore-summary", "primary-N/E"], "missing restore summary")
    restored = unique(((fam, tuple(key) if fam == "E" else key), val)
                      for fam, key, val in restored_rows[:-1])
    need(restored.keys() == raw_by_id.keys(), "raw/restored key mismatch")
    additions = 0
    for ident, row in raw_by_id.items():
        item = restored[ident]
        need(item["raw"] == row, f"raw binding differs: {ident}")
        if item["manifest_retained"]:
            need(item["before_bytes"] == item["after_bytes"]
                 == item["manifest_proof"] and
                 item["manifest_proof"] is not None,
                 f"retained manifest bytes differ: {ident}")
        elif row["restore"]:
            need(item["manifest_proof"] is None and
                 item["before_bytes"] is None and
                 item["after_bytes"] == row["bytes"] and row["bytes"],
                 f"missing restore bytes: {ident}")
            additions += 1
    need(restored_rows[-1][2] == {"additions": additions},
         "wrong restore count")
    functions = witnesses["held_functions"]
    for key, path in functions.items():
        ident = "N", key
        row = raw_by_id[ident]
        need(row["value"]["file_path"] == row["receipt"] == path and
             row["value"]["kind"] == "function" and row["restore"] is True,
             f"wrong held declaration: {key}")
        need(restored[ident]["manifest_retained"] is False,
             f"held declaration escaped restoration: {key}")
        for cut in ("published-file_graph", "published-relations",
                    "published-contracts", "published-derived",
                    "publication"):
            need(graph[cut][0].get(key) == row["value"],
                 f"missing/changed restored declaration: {cut}: {key}")
    need(bool(additions) == bool(functions), "wrong restoration presence")
    for target in witnesses["omitted_calls"]:
        for cut in ("published-relations", "published-contracts",
                    "published-derived", "publication"):
            need(not any(list(key[:3]) == target for key in graph[cut][1]),
                 f"held dependent call leaked: {cut}")
    return additions


def check_profile(out, profile, graph, witnesses):
    members = witnesses["profile_members"]
    if not members:
        return
    omitted = {"local", "param", "generic_param", "closure"}
    want = {key: kind for key, kind in members.items()
            if profile == "full" or kind not in omitted}
    for cut in ("published-file_graph", "published-relations",
                "publication"):
        actual = {key: val["kind"] for key, val in graph[cut][0].items()
                  if val["kind"] in omitted | {"function"}}
        need(actual == want, f"wrong profile graph membership: {cut}")
    family = list(rows(out / "profile-families.ndjson.gz"))
    counters = unique((tuple(key), val) for tag, key, val in family
                      if tag == "counter")
    for kind, count in witnesses["counters"][profile].items():
        key = ("node kind", kind)
        need(counters.get(key, 0) == count and
             (key not in counters or type(counters[key]) is int),
             f"wrong typed kind counter: {kind}")
    docs = unique((key, val) for tag, key, val in family if tag == "doc")
    for key, kind in members.items():
        selected = key in want and kind != "local"
        need((key in docs) == selected, f"wrong search document: {key}")
        if selected:
            need(docs[key]["NodePresent"] is True and
                 docs[key]["Kind"] == kind,
                 f"wrong typed search document: {key}")
    ranks = unique((key, val) for tag, key, val in
                   rows(out / "profile-ranks.ndjson") if tag == "rank-ordered")
    for query, ids in witnesses["ranks"][profile].items():
        hits = ranks[query]
        need([hit[0] for hit in hits] == ids, f"wrong ordered ranks: {query}")
        need(all(re.fullmatch("[0-9a-f]{16}", hit[1]) for hit in hits),
             f"malformed score bits: {query}")


def check(case, profile, out, revision="tip"):
    expected = expectation(case, revision)
    witnesses = expected["witnesses"]
    census = singleton(out / "census.ndjson")
    need(census["by_path"] == expected["languages"] and
         census["admitted"] == len(expected["files"]),
         "wrong census language map")
    graph = {cut: graph_rows(out, cut) for cut in
             ("published-manifest", "published-file_graph",
              "published-relations",
              "published-contracts", "published-derived", "publication")}
    check_contracts(out, graph, witnesses)
    additions = check_held(out, graph, witnesses)
    check_profile(out, profile, graph, witnesses)
    return {"case": case, "profile": profile, "revision": revision,
            "held_paths": len(witnesses["held_paths"]), "restored": additions,
            "contracts": witnesses["contracts"]}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    subs = parser.add_subparsers(dest="command", required=True)
    build = subs.add_parser("materialize")
    build.add_argument("case", choices=CASES)
    build.add_argument("destination", type=Path)
    build.add_argument("--git", action="store_true")
    verify = subs.add_parser("check")
    verify.add_argument("case", choices=CASES)
    verify.add_argument("profile", choices=PROFILES)
    verify.add_argument("streams", type=Path)
    for sub in (build, verify):
        sub.add_argument("--revision", choices=REVISIONS, default="tip")
    args = parser.parse_args()
    if args.command == "materialize":
        materialize(args.case, args.destination, args.revision,
                    with_git=args.git)
    else:
        print(json.dumps(check(args.case, args.profile, args.streams,
                               args.revision), sort_keys=True))


if __name__ == "__main__":
    main()
