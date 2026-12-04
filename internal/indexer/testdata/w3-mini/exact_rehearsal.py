"""Run the sealed small Product fixture with and without exact observation."""
from pathlib import Path
import shutil

from capture import (
    FALLBACK_CONTRACTS, FALLBACK_FINAL, FALLBACK_KEYS, FALLBACK_LIMIT,
    capture, decode, need, pinned_doc, revalidate_fallback, rows, save, sha,
)
from join import compare_physical
from fixtures.mini_fixture import git, write_source


def prepare(run, fixture, recipe_authority, binary, anchors, enabled):
    run.mkdir()
    root = run / "corpus"
    root.mkdir()
    write_source(root, fixture["sources"])
    git(root, "init", "-q", "--template=", "--object-format=sha1", "--initial-branch=mini")
    git(root, "add", "--", ".")
    git(root, "commit", "-qm", "W3 exact fallback rehearsal")
    need(git(root, "rev-parse", "HEAD") == fixture["commit"] and
         git(root, "rev-parse", "HEAD^{tree}") == fixture["tree"] and
         git(root, "status", "--porcelain") == "", "wrong exact mini fixture checkout")
    files = {name: sha(root / name) for name in fixture["sources"]}
    accepted, skips = fixture["admitted"], fixture["skips"]
    need(set(files) == accepted.keys() | skips.keys() and
         not (accepted.keys() & skips.keys()) and
         all(files[name] == digest for name, digest in accepted.items()),
         "wrong exact mini fixture admission inventory")
    save(run / "manifest.json", {"corpus": "gortex", "scope": "mixed", "commit": fixture["commit"], "files": files})
    recipe = recipe_authority(run, binary, "full", {"files": accepted,
                              "sizes": {name: len(fixture["sources"][name].encode()) for name in accepted}})
    identity = {"head": anchors["base_commit"], "tree": anchors["base_tree"],
                "overlay_sha256": anchors["overlay_sha256"],
                "commit": fixture["commit"], "corpus": "gortex", "scope": "mixed", "profile": "full",
                "recipe_sha256": recipe, "manifest_sha256": sha(run / "manifest.json")}
    tools = run / "tools"
    tools.mkdir()
    shutil.copyfile(binary, tools / "product.test")
    (tools / "product.test").chmod(0o700)
    shutil.copyfile(Path(__file__).parent / "fixtures/queries.json", tools / "queries.json")
    save(run / "accepted.json", {"identity": identity, "files": accepted, "skips": skips})
    spec = {"identity": identity, "run_id": run.name, "attempt": 1,
            "packet_sha256": anchors["packet_sha256"], "binary_sha256": sha(binary),
            "queries_sha256": sha(tools / "queries.json"), "accepted_sha256": sha(run / "accepted.json")}
    if enabled:
        save(run / "fallback-toggle.json", {**identity, "schema": "b2-fallback-exact-toggle/1", "arm": "PRODUCT",
             "run_id": run.name, "attempt": spec["attempt"], "binary_sha256": spec["binary_sha256"]})
        spec["fallback_audit_sha256"] = sha(run / "fallback-toggle.json")
    save(run / "capture-spec.json", spec)
    return identity, sha(run / "capture-spec.json")


def check_expected(result, lineage, field):
    counts = result["counts"]
    need(result["status"] == "QUALIFIED" and set(counts) == FALLBACK_KEYS and counts["V7"] == 1,
         "exact mini requires nine qualified tiers and one V7 decision")
    claims = [claim for row in rows(lineage) for claim in row.get("fields", [])]
    need(claims and all(claim == field for claim in claims), "exact mini V7 field identity differs")


def check_worker_counts(owner, result):
    name = "fallback/worker.json"
    worker, _ = pinned_doc(owner / name, result["sidecars"][name]["sha256"],
                           FALLBACK_LIMIT)
    need(worker["report"]["Counts"] == result["counts"],
         "exact mini worker count unit differs from physical lineage")


def run_exact(work, binary, anchors, deadline, recipe_authority, monitor):
    fixture = decode(Path(__file__).with_name("exact-fixture.json").read_bytes())
    need(fixture["schema"] == "w3-exact-fixture/1", "wrong exact mini fixture schema")
    prior = None
    for on in (False, True):
        run = work / ("exact-on" if on else "exact-off")
        identity, spec_sha = prepare(run, fixture, recipe_authority, binary, anchors, on)
        capture(run, "PRODUCT", spec_sha, monitor(deadline))
        owner = run / "PRODUCT-owner"
        if not on:
            prior = (identity, owner)
            need(not (owner / "fallback").exists(), "fallback auditor ran without a toggle")
            continue
        need(prior[0] == identity, "observer equality fixture identity changed")
        producer_sha = sha(owner / "producer.json")
        guard = lambda: monitor(deadline).require_room(0)
        result = revalidate_fallback(run, producer_sha, spec_sha, guard=guard)
        check_expected(result, owner / "fallback/lineage.ndjson", fixture["expected_field"])
        check_worker_counts(owner, result)
        files = (FALLBACK_CONTRACTS, FALLBACK_FINAL)
        parity = {name: compare_physical(prior[1] / "streams", owner / "streams", name, True)
                  for name in files}
        save(run / "exact-rehearsal.json", {
            "schema": "w3-exact-rehearsal/1", "status": "PASS", "scope": "synthetic fixture only",
            "identity": identity, "producer_sha256": producer_sha, "spec_sha256": spec_sha,
            "matched_physical_streams": list(files), "off_on_row_totals": parity,
            "qualified_tiers": sorted(result["counts"]), "verified_v7_fixture_decisions": 1,
        })
