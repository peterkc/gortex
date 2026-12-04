"""Run the exact fixture-only Product mini from fork-test on Linux ARM."""
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import runpy
import shutil
import subprocess
import sys
import tarfile
import time

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
sys.path.insert(0, str(HERE / "accepted"))
from capture import SAFE_ENV, artifact_files, capture, decode, need, pin, rows, save, sha
from join import ARMS, compare_cuts, compare_pair
from exact_rehearsal import run_exact
from window import supervised, usage, GIB

TEST = "TestW3ProductProjection"
FR47_INPUTS = (
    "item5-batch/fr47-batch.py",
    "item3/verify_raw.py",
    "item3/precedent/verify.py",
    "item3/u5-fnvalue-keys.ndjson",
    "fr47-policy.template.json",
)
FIXTURE = HERE / "fixtures/mini_fixture.py"


def command(args, **kwargs):
    return subprocess.run(args, check=True, stdin=subprocess.DEVNULL, **kwargs)


def fixture(*args):
    command([sys.executable, "-I", "-B", str(FIXTURE), *map(str, args)], timeout=45)


def env_for(run, profile):
    manifest = decode((run / "manifest.json").read_bytes())
    return dict(SAFE_ENV, HOME=str(run / "home"), TMPDIR=str(run / "tmp"),
                W3_ROOT=str(run / "corpus"), W3_OUT=str(run / "streams"),
                W3_MANIFEST=str(run / "manifest.json"), W3_CORPUS=manifest["corpus"],
                W3_SCOPE=manifest["scope"],
                W3_PROFILE=profile, W3_SPILL_BYTES="1048576",
                W3_PROFILE_QUERIES=str(HERE / "fixtures/queries.json"))


def run_named(binary, test, log, env, timeout, subtest=None):
    selector = f"^{test}$" + (f"/^{subtest}$" if subtest else "")
    args = [str(binary), "-test.v", "-test.count=1", f"-test.timeout={timeout}s", f"-test.run={selector}"]
    with log.open("xb") as stream:
        command(args, env=env, stdout=stream, stderr=subprocess.STDOUT, timeout=timeout + 10)
    require_named_pass(log, test)
    if subtest:
        require_named_pass(log, f"{test}/{subtest}")


def require_named_pass(log, test):
    marker = f"--- PASS: {test} (".encode()
    with log.open("rb") as stream:
        need(sum(line.lstrip().startswith(marker) for line in stream) == 1, f"missing/repeated named test PASS: {test}")


def recipe_authority(run, binary, profile, expected):
    for name in ("home", "tmp", "streams"):
        (run / name).mkdir(mode=0o700)
    env = dict(env_for(run, profile), W3_MINI_RECIPE_ONLY="1")
    run_named(binary, TEST, run / "recipe.log", env, 90)
    streams = run / "streams"
    runtime, = rows(streams / "product-input.ndjson")
    manifest = decode((run / "manifest.json").read_bytes())
    for key in ("commit", "scope", "corpus"):
        need(runtime[key] == manifest[key], f"recipe preflight identity differs: {key}")
    need(runtime["manifest_sha256"] == sha(run / "manifest.json"), "recipe manifest mismatch")
    req = runtime["request"]
    need(req["ProvidersOff"] is True and req["SkipPlaceholderSources"] is False and
         req["Witness"]["Profile"] == profile, "recipe preflight policy differs")
    base = hashlib.sha256(b"t180-h85-diagnostic").digest()
    need(req["BaseRecipe"] == list(base), "recipe preflight base seed differs")
    need(runtime["admitted"] == len(expected["files"]), "recipe preflight admitted count differs")
    observed = {}
    for row in rows(streams / "owner-inputs.ndjson"):
        entry = row["input"]
        path = entry["Path"]
        need(path not in observed and expected["sizes"].get(path) == entry["Size"],
             f"recipe preflight unknown/repeated file: {path}")
        observed[path] = row["sha256"]
    need(observed == expected["files"], "recipe preflight inputs differ from fixture truth")
    need(not (streams / "product-complete.ndjson").exists(), "recipe preflight ran Product worker")
    return hashlib.sha256(json.dumps(req["Witness"]["Recipe"], separators=(",", ":")).encode()).hexdigest()


class MiniMonitor:
    """Use the reviewed supervisor; a CI mini has no VM power or guest lock."""
    def __init__(self, deadline, extra=None):
        self.deadline = deadline
        self.extra = extra or {}

    def remaining(self):
        return min(150, self.deadline - time.monotonic())

    def require_room(self, _vm_floor):
        need(time.monotonic() < self.deadline, "mini job work cutoff")

    def run(self, cmd, owner, env, log, *, peak_gib, kept_gib):
        need((peak_gib, kept_gib) == (46, 16), "unexpected capture window parameters")
        rss_peak = 0
        free_min = usage(owner)[0]

        def guard():
            nonlocal rss_peak, free_min
            self.require_room(0)
            free_min = min(free_min, usage(owner)[0])
            sample = subprocess.check_output(["/usr/bin/ps", "-eo", "rss="],
                                             timeout=2, text=True, env=SAFE_ENV)
            rss = sum(int(line) * 1024 for line in sample.splitlines())
            need(rss <= 24 * GIB, "D20 aggregate RSS cap")
            rss_peak = max(rss_peak, rss)

        with log.open("xb") as stream:
            code = supervised(cmd, owner, dict(env, **self.extra), stream, guard)
        save(owner / "resources.json", {"peak_aggregate_rss": rss_peak,
                                        "min_free": free_min, "phase_end_ns": time.time_ns(),
                                        "scope": "mini-runner; not VM qualification"})
        return code


def make_case(root, case, profile, revision, binary, anchors):
    fixture("materialize", case, root, "--git", "--revision", revision)
    expect = decode((root / "expectation.json").read_bytes())
    manifest = decode((root / "manifest.json").read_bytes())
    need(manifest["files"] == expect["manifest_files"] and
         manifest["corpus"] == expect["corpus"] and manifest["scope"] == expect["scope"],
         "materialized fixture does not bind to independent truth")
    recipe = recipe_authority(root, binary, profile, expect)
    identity = {"head": anchors["base_commit"], "tree": anchors["base_tree"],
                "overlay_tree": anchors["overlay_tree"], "overlay_sha256": anchors["overlay_sha256"],
                "commit": manifest["commit"], "corpus": manifest["corpus"], "scope": manifest["scope"],
                "profile": profile, "recipe_sha256": recipe, "manifest_sha256": sha(root / "manifest.json")}
    (root / "tools").mkdir()
    shutil.copyfile(binary, root / "tools/product.test")
    (root / "tools/product.test").chmod(0o700)
    shutil.copyfile(HERE / "fixtures/queries.json", root / "tools/queries.json")
    save(root / "accepted.json", {"identity": identity, "files": expect["files"], "skips": expect["skips"]})
    save(root / "capture-spec.json", {"identity": identity, "run_id": root.name,
         "packet_sha256": anchors["packet_sha256"], "binary_sha256": sha(binary),
         "queries_sha256": sha(root / "tools/queries.json"), "accepted_sha256": sha(root / "accepted.json")})
    return identity


def fr47_policy(root, anchors, identity, binary_sha):
    # The installed packet pins the reviewed inputs before executing code.
    for name in FR47_INPUTS:
        pin(HERE / name, anchors["runtime"][name])
    template_path = HERE / "fr47-policy.template.json"
    template = decode(template_path.read_bytes())
    expected = template["identity"]
    need(expected["overlay_sha256"] is None and
         template["binary_sha256"] is None,
         "FR-47 template must leave only late-bound fields open")
    need(dict(expected, overlay_sha256=anchors["overlay_sha256"]) == identity,
         "FR-47 mini source, fixture or recipe differs from reviewed policy")
    need((identity["corpus"], identity["scope"], identity["profile"]) ==
         ("gh-stack", "mixed", "full"), "FR-47 mini is mixed only")
    policy = dict(template, identity=identity, binary_sha256=binary_sha)
    adapter = runpy.run_path(str(HERE / FR47_INPUTS[0]))
    adapter["check_policy"](policy, mini=True)
    shutil.copyfile(HERE / "anchors.json", root / "fr47-anchors.json")
    shutil.copyfile(template_path, root / "fr47-policy.template.json")
    path = root / "fr47-policy.json"
    save(path, policy)
    return adapter["check_arm"], path


def check_fr47_pair(owners, pins, adapter, policy_path, monitor):
    # compare_pair already checked the stopped owners and strict equality.
    for arm, owner in owners.items():
        producer = decode((owner / "producer.json").read_bytes())
        need("u5-fnvalue-visits.ndjson" not in producer["streams"],
             "unexpected supported U5 stream in mixed mini")
        decision = adapter(
            owner, pins[arm], producer, policy_path,
            timeout=monitor.remaining(), guard=lambda: monitor.require_room(0), mini=True,
        )
        need(decision["arm"] == arm and "u5" not in decision and
             decision["decision"] == "CONTINUE_NONCREDIT",
             "foreign or unexpected FR-47 mixed-mini decision")
        if arm == "PRODUCT-1":
            page = decision["option_a"]["v3_candidate_page"]
            need(page["pages"] >= 1 and
                 page["observed_threshold_bytes"] == 286721 and
                 page["threshold_mismatch"] is False,
                 "low FR-47 V3 page did not witness the 286721-byte selector")
        save(owner / "fr47.json", decision)


def run_pair(root, case, profile, binary, anchors, deadline):
    identity = make_case(root, case, profile, "tip", binary, anchors)
    spec = root / "capture-spec.json"
    spec_sha = sha(spec)
    fr47 = (case, profile) == ("mixed-deciding", "full")
    if fr47:
        binary_sha = decode(pin(spec, spec_sha).read_bytes())["binary_sha256"]
        adapter, policy_path = fr47_policy(root, anchors, identity, binary_sha)
    monitor = MiniMonitor(deadline)
    owners, pins = {}, {}
    for arm in ARMS:
        capture(root, arm, spec_sha, monitor)
        owner = root / f"{arm}-owner"
        fixture("check", case, profile, owner / "streams")
        owners[arm] = owner
        pins[arm] = sha(owner / "producer.json")
    save(root / "pair.json", compare_pair(owners, root.name, pins, identity))
    if fr47:
        check_fr47_pair(owners, pins, adapter, policy_path, monitor)


def arrival_and_relocation(work, binary, anchors, deadline):
    case, profile = "mixed-deciding", "full"
    original = work / f"{case}-{profile}"
    baseline = original / "PRODUCT-owner/streams"
    expected = decode((original / "expectation.json").read_bytes())
    orders = set()
    for label in (*range(5), "relocated"):
        run = work / f"control-{label}" / "different-location" if label == "relocated" else work / f"arrival-{label}"
        run.parent.mkdir(exist_ok=True)
        dest_ctx = make_case(run, case, profile, "tip", binary, anchors)
        source_ctx = decode((original / "capture-spec.json").read_bytes())["identity"]
        need(source_ctx == dest_ctx, f"unbound control fixture: {label}")
        spec_sha = sha(run / "capture-spec.json")
        extra = {"W3_ARRIVAL": str(label)} if type(label) is int else {}
        capture(run, "PRODUCT", spec_sha, MiniMonitor(deadline, extra))
        output = run / "PRODUCT-owner/streams"
        fixture("check", case, profile, output)
        if extra:
            order = list(rows(output / "arrival.ndjson"))
            need(all(family == "arrival" and i == idx for idx, (family, i, _) in enumerate(order)),
                 "bad arrival ordinals")
            paths = tuple(path for _, _, path in order)
            need(len(paths) == len(expected["files"]) and set(paths) == set(expected["files"]),
                 "wrong paths in actual arrival order")
            orders.add(paths)
        save(run / "compare.json", compare_cuts(baseline, output))
    need(len(orders) == 5, "five seeds did not produce five distinct arrival orders")


def parse_receipts(output, expected):
    found = {}
    for row in rows(output / "parse-receipts.ndjson"):
        path = row["input"]["Path"]
        need(path not in found and path in expected and type(row["reused"]) is bool,
             f"unexpected/duplicate history receipt: {path}")
        found[path] = row
    need(set(found) == set(expected), "history receipt input inventory differs")
    return found


def history_check(work, binary, anchors):
    case, profile = "mixed-deciding", "full"
    cache = work / "parse-history"
    previous = manifest = None
    for revision in ("prior", "tip"):
        run = work / f"history-{revision}"
        identity = make_case(run, case, profile, revision, binary, anchors)
        # A warm arm intentionally emits only the accepted-input *misses*.
        # Validate all inputs using the already checked owner preflight, the
        # recipe/profile of this run, and an exact parse receipt path join.
        shutil.rmtree(run / "streams")
        (run / "streams").mkdir()
        env = dict(env_for(run, profile), W3_HISTORY_PARSE_DIR=str(cache))
        run_named(binary, TEST, run / "history.log", env, 120)
        runtime, = rows(run / "streams/product-input.ndjson")
        req = runtime["request"]
        recipe = hashlib.sha256(json.dumps(req["Witness"]["Recipe"], separators=(",", ":")).encode()).hexdigest()
        need(all(runtime[k] == identity[k] for k in ("commit", "scope", "corpus", "manifest_sha256")) and
             req["Witness"]["Profile"] == profile and recipe == identity["recipe_sha256"],
             "history request identity differs")
        expected = decode((run / "expectation.json").read_bytes())["files"]
        current = parse_receipts(run / "streams", expected)
        if revision == "prior":
            need(all(not row["reused"] for row in current.values()), "prior history cache not cold")
        else:
            for path, row in current.items():
                unchanged = path in manifest and manifest[path] == expected[path]
                need(row["reused"] is unchanged, f"unexpected history cache decision: {path}")
                if unchanged:
                    need((row["key"], row["sha256"]) == (previous[path]["key"], previous[path]["sha256"]),
                         f"history reused wrong receipt bytes: {path}")
            baseline = work / f"{case}-{profile}/PRODUCT-owner/streams"
            save(run / "compare.json", compare_cuts(baseline, run / "streams"))
        previous, manifest = current, expected


def stage_evidence(work, out, status, started, error):
    allowed = {".json", ".ndjson", ".gz", ".log"}
    index = {}
    archive = out / "mini-receipts.tar.gz"
    total = 0
    with tarfile.open(archive, "x:gz") as tar:
        for current, dirs, names in os.walk(work):
            dirs[:] = sorted(d for d in dirs if d not in {
                "corpus", "tools", "home", "tmp", "cache", "state", "config", "data", "parse-history"})
            for leaf in sorted(names):
                path = Path(current) / leaf
                if path.suffix not in allowed:
                    continue
                need(not path.is_symlink(), "aliased mini evidence")
                name = path.relative_to(work).as_posix()
                size = path.stat().st_size
                total += size
                need(total <= 128 << 20, "mini artifact evidence exceeds 128 MiB before compression")
                index[name] = {"size": size, "sha256": sha(path)}
                tar.add(path, arcname=name, recursive=False)
    save(out / "mini-verdict.json", {"schema": "b2-product-ci-mini/2",
         "status": status,
         "exit": 0 if status == "PASS" else 1, "first_failure": error, "started_ns": started,
         "ended_ns": time.time_ns(), "go": os.environ.get("W3_MINI_GO_VERSION"), "python": sys.version,
         "host": platform.node(), "machine": platform.machine(), "files": index,
         "archive_sha256": sha(archive)})


def main(binary, out):
    need(platform.system() == "Linux" and platform.machine() == "aarch64" and
         os.environ.get("W3_MINI_GO_VERSION") == "go1.27.3", "mini must run in pinned fork-test Linux/ARM64")
    need(out.is_absolute() and out.is_dir() and not out.is_symlink() and
         {p.name for p in out.iterdir()} <= {"v3-d104-logical-positive.ndjson"},
         "wrong or occupied fork-test evidence root")
    need(binary.is_absolute() and binary.is_file(), "missing current Product test binary")
    started = time.time_ns()
    deadline = time.monotonic() + 32 * 60
    anchors = decode((HERE / "anchors.json").read_bytes())
    for name, digest in anchors["runtime"].items():
        pin(HERE / name, digest)
    from tempfile import TemporaryDirectory
    with TemporaryDirectory(prefix="w3-mini-") as name:
        work = Path(name)
        try:
            for case, profile in (("built-empty", "full"), ("isolated-control", "full"),
                                  ("mixed-deciding", "full"), ("profile", "full"), ("profile", "default")):
                run_pair(work / f"{case}-{profile}", case, profile, binary, anchors, deadline)
            run_exact(work, binary, anchors, deadline, recipe_authority, MiniMonitor)
            arrival_and_relocation(work, binary, anchors, deadline)
            history_check(work, binary, anchors)
            controls = work / "controls"
            controls.mkdir()
            guard_test = HERE / "fixtures/test_mini_guards.py"
            with (controls / "mini-guards.log").open("xb") as log:
                command([sys.executable, "-I", "-B", str(guard_test)],
                        env=SAFE_ENV, stdout=log, stderr=subprocess.STDOUT,
                        timeout=90)
            copy_cmd = [sys.executable, "-I", "-B", str(HERE / "copy-controls/item4-tests/test_ac84_review_delta.py")]
            with (controls / "ac84-synthetic.log").open("xb") as log:
                command(copy_cmd, env=SAFE_ENV, stdout=log, stderr=subprocess.STDOUT, timeout=90)
            run_named(binary, "TestW3C5FactsControls", controls / "c5.log",
                      dict(SAFE_ENV, W3_OUT=str(controls)), 120)
            run_named(binary, "TestW3ReceiverSpillPositive", controls / "receiver-positive.log",
                      dict(SAFE_ENV, W3_OUT=str(controls)), 120)
            receiver, = rows(controls / "receiver-spill-positive.ndjson")
            keys = ("pid", "effective_threshold_bytes", "charged_input_bytes",
                    "max_charged_sort_bytes", "physical_spill_bytes", "spill_bytes",
                    "facts", "rounds", "round_bound", "emitted")
            need(all(type(receiver[key]) is int for key in keys) and receiver["pid"] > 0 and
                 receiver["effective_threshold_bytes"] == 1 << 20 and
                 1 << 20 < receiver["charged_input_bytes"] <= receiver["max_charged_sort_bytes"] and
                 0 < receiver["physical_spill_bytes"] <= receiver["spill_bytes"] and
                 tuple(receiver[key] for key in keys[-4:]) == (6, 3, 12, 6),
                 "receiver lacks the bounded same-sort physical spill witness")
            run_named(binary, "TestRebuildReceiverMutationsRefusesAndCleans",
                      controls / "receiver-ceiling.log", SAFE_ENV, 120, subtest="ceiling")
        except Exception as err:
            stage_evidence(work, out, "ERROR", started, f"{type(err).__name__}: {err}"[:2048])
            raise
        stage_evidence(work, out, "PASS", started, None)


if __name__ == "__main__":
    main(*(Path(arg) for arg in sys.argv[1:]))
