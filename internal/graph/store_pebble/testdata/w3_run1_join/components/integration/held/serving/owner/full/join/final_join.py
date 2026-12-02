"""Run1 no-copy descriptor and receipt joins (v6 successor)."""

from collections import Counter
import hashlib
import json
from pathlib import Path
import re
import runpy
import unicodedata


HERE = Path(__file__).resolve().parent
BASE = HERE.parent
PUB = runpy.run_path(str(BASE / "publication-join/publication_join.py"))
L = runpy.run_path(str(HERE / "k3-supported-join-v2.py"))
D = PUB["D72"]
ARMS = PUB["ARMS"]
PINS = PUB["PINS"]
SCOPE = PUB["SCOPE"]
require = PUB["require"]
sha = PUB["sha"]
same = PUB["same"]
C5 = PUB["C5"]
PHYS = PUB["PHYS"]
P = PUB["PUB"]
CUTS = ("published-relations", "publication")
SPRING_CUTS = ("after-main", "pre-framework-1", "published-relations",
               "published-contracts", "publication")
SPRING_FIELDS = {
    "product_input": "product-input.ndjson",
    "stage_results": "stage-results.ndjson",
    "product_complete": "product-complete.ndjson",
    "contract_batches": "contract-batches.ndjson",
    "early_contract_ids": "early-contract-ids.ndjson",
    "census": "census.ndjson",
    "frozen_inputs": "frozen-inputs.ndjson.gz",
}
EXTRA_PRODUCT = (
    "contract-trace.ndjson", "holdout-early-sources.ndjson",
    "k3-supported-inputs.ndjson", "stage-samples.ndjson",
    *(f"k3-{cut}-queries.ndjson" for cut in L["CUTS"]),
    *SPRING_FIELDS.values(),
)
EXTRA_NATIVE = ("native-parse-facts", "native-k3-trace",
                "native-k3-typed", L["NATIVE_QUERIES"], "native-order",
                L["K3"]["NATIVE_BATCH"])
STOP = "STOP: no qualified real supported corpus and approved codec runtime"


def load(*args, **kwargs):
    """No caller can turn fixture results into a real acceptance class."""
    raise ValueError(STOP)


def input_descriptor(path, expected=None):
    require(path.is_absolute() and path.is_file() and
            path.resolve(strict=True) == path, f"wrong input path: {path}")
    result = {"path": str(path), "sha256": sha(path),
              "size": path.stat().st_size}
    require(expected is None or expected == (result["sha256"],
                                             result["size"]),
            f"foreign staged input: {path}")
    return result


def sealed_descriptor(path, name, seal):
    relative = f"{path.name}/{name}"
    require(relative in seal, f"missing descriptor seal: {relative}")
    return input_descriptor(path / name, seal[relative])


def write_generated(path, data):
    require(not path.exists() and not path.is_symlink(),
            f"generated path already exists: {path}")
    with path.open("xb") as stream:
        stream.write(data)
    path.chmod(0o400)
    return input_descriptor(path)


def projection_spec(path, seal, cut, owner, generated):
    require(path.name in ARMS and cut in CUTS, "foreign projection request")
    desc = lambda name: sealed_descriptor(path, name, seal)
    return {"generated_dir": str(generated),
            "arm": path.name, "cut": cut,
            "spill_threshold": ARMS[path.name],
            "logical": desc(cut + ".ndjson"),
            "physical": desc(cut + "-physical.ndjson.gz"),
            "post_restore_physical": desc("post-restore-physical.ndjson.gz"),
            "witness": desc(cut + "-witness.ndjson"),
            "qualified_edge_owners": owner,
            "contract_batches": (desc("contract-batches.ndjson")
                                 if cut == "publication" else None),
            "qualified_absence_of_contract_batches": False}


def spring_spec(path, seal, guest_sha, manifest_sha, cohort, generated):
    require(path.name in ARMS, "foreign Spring request")
    desc = lambda name: sealed_descriptor(path, name, seal)
    epoch = {"arm": path.name, "spill_threshold": ARMS[path.name],
             "product": PINS["HEAD"][0], "tree": PINS["HEAD"][1],
             "manifest_sha256": manifest_sha, "guest_sha256": guest_sha}
    # Re-open generated cohort, bind its exact arm and each checked source.
    # Ordinarily this file can be made only by the independent exporter.
    require(cohort == input_descriptor(generated / "qualified-spring-cohort.ndjson"),
            "wrong generated cohort descriptor")
    value, = C5["rows"](generated / "qualified-spring-cohort.ndjson")
    require(all(same(value.get(k), v) for k, v in epoch.items()),
            "foreign generated cohort epoch")
    sources = value["checked_sources"]
    required = {*SPRING_FIELDS.values()} - {
        "contract-batches.ndjson", "early-contract-ids.ndjson"}
    required |= {"owner-inputs.ndjson", "parse-receipts.ndjson",
                 "raw-admission-physical.ndjson.gz",
                 "post-isolation-physical.ndjson.gz",
                 "before-restore-held.ndjson.gz",
                 "before-restore-holdout-scopes.ndjson",
                 "post-restore-physical.ndjson.gz", "holdout-restored.ndjson.gz"}
    require(type(sources) is dict and required <= sources.keys(),
            "incomplete cohort source bindings")
    for name, digest in sources.items():
        require(Path(name).name == name and digest == desc(name)["sha256"],
                f"foreign checked cohort source: {name}")
    spec = dict(epoch, qualified_cohort=cohort, generated_dir=str(generated))
    spec.update({key: desc(name) for key, name in SPRING_FIELDS.items()})
    for i, cut in enumerate(SPRING_CUTS):
        value = {"logical": desc(cut + ".ndjson"),
                 "physical": desc(cut + "-physical.ndjson.gz")}
        if i >= 2:
            value["witness"] = desc(cut + "-witness.ndjson")
        spec[cut.replace("-", "_")] = value
    return spec


def qualified_origins(generated, cohort):
    require(cohort == input_descriptor(generated / "qualified-spring-cohort.ndjson"),
            "foreign qualified origin descriptor")
    value, = C5["rows"](generated / "qualified-spring-cohort.ndjson")
    origins = value["origins"]
    require(type(origins) is dict and origins, "missing complete origins")
    # pathkey.Normalize is NFC only. Preserve literal source spellings.
    pairs = []
    for literal, fact in origins.items():
        status = fact["status"]
        require(type(literal) is str and literal and status in {
            "parsed-live", "parsed-held", "skip-live", "nonparse"},
            "unknown or held-skip origin")
        if status != "nonparse":
            pairs.append((unicodedata.normalize("NFC", literal), literal))
    return L["unique"](pairs)


def nonnegative(count):
    return type(count) is int and count >= 0


def exact_counts(value, length):
    return type(value) is list and len(value) == length and all(
        nonnegative(n) for n in value)


def parse_receipt(stdout, marker, spec):
    # Go output has one marker and ordinary verbose test status. Require
    # fresh success in the caller; a second marker is not an acknowledgement.
    rows = [line[len(marker) + 1:] for line in stdout.splitlines()
            if line.startswith(marker + b" ")]
    require(len(rows) == 1, "missing or duplicate codec result")
    value = L["parse"](rows[0])
    require(type(value) is dict and same(value.get("input"), spec),
            "foreign/replayed codec input")
    require(type(value.get("result")) is dict, "missing codec result")
    return value


def validate_projection(value, owners, carried, logical):
    require(value.keys() == {"input", "result", "status", "serving_credit"}
            and value["status"] == "ordinary-serving-codec-only"
            and value["serving_credit"] is False, "wrong projection envelope")
    result = value["result"]
    require(result.keys() == {"checked_rows", "e1_e2_e3_e4_e5",
                             "exceptional_owners", "delegated_carried_c_rows",
                             "charged_projection_bytes"},
            "incomplete projection result")
    checked = result["checked_rows"]
    require(type(checked) is dict and checked.keys() == set("NFMRKECTW")
            and all(nonnegative(n) for n in checked.values()),
            "incomplete projection families")
    e = result["e1_e2_e3_e4_e5"]
    require(exact_counts(e, 5) and checked["E"] == sum(e)
            and e[0] == e[1] == e[3] == e[4] == logical["E"]
            and e[2] <= e[0] and checked["N"] == logical["N"]
            and checked["F"] == checked["R"] == checked["K"] == checked["N"]
            and checked["W"] == 1, "incomplete projection row coverage")
    require(nonnegative(result["exceptional_owners"])
            and result["exceptional_owners"] == owners
            and nonnegative(result["delegated_carried_c_rows"])
            and result["delegated_carried_c_rows"] == carried
            and nonnegative(result["charged_projection_bytes"])
            and 0 < result["charged_projection_bytes"] <= 6 << 30,
            "projection owner/counter/resource result differs")
    return result


def logical_counts(path):
    return Counter(row[0] for row in C5["rows"](path))


def validate_spring(value, cohort, private, early, batch, calls):
    require(value.keys() == {"input", "result"}, "wrong Spring envelope")
    result = value["result"]
    require(result.keys() == {"status", "fixture_only", "serving_credit",
                             "private_nodes", "private_edges",
                             "old_node_journal_rows", "origins",
                             "manifest_artifacts", "projected_files",
                             "ordinary_prewrite_n_e_t",
                             "unchanged_ordinary_calls", "spring_roles"},
            "incomplete Spring result")
    require(result["status"] == "spring-absence-codec-only"
            and result["fixture_only"] is True
            and result["serving_credit"] is False
            and same(result["spring_roles"], dict.fromkeys(
                ("config_key", "reads_config", "spring.Bean"), 0)),
            "wrong Spring status or role counts")
    for field in ("origins", "old_node_journal_rows", "manifest_artifacts",
                  "projected_files", "unchanged_ordinary_calls"):
        require(nonnegative(result[field]), f"invalid Spring {field}")
    require(exact_counts(result["private_nodes"], 2)
            and exact_counts(result["private_edges"], 2)
            and exact_counts(result["ordinary_prewrite_n_e_t"], 3)
            and same(result["private_nodes"], [n["N"] for n in private])
            and same(result["private_edges"], [n["E"] for n in private])
            and same(result["ordinary_prewrite_n_e_t"], [batch[n] for n in ("N", "E", "shape")])
            and result["origins"] == cohort
            and result["old_node_journal_rows"] == early
            and result["unchanged_ordinary_calls"] == calls,
            "Spring result differs from independent stream coverage")
    return result


def arm_results(run, path, seal, epoch, cohort, generated, *, owners_check,
                carried_check, invoke):
    """Join independently qualified Python receipts and exact Go responses.

    The caller owns the fixed, independently hash-bound offline codec.
    It returns the actual named process exit and bytes, never a pass dict.
    """
    arm = path.name
    owner_rows = owners_check(arm, path, seal=seal)
    require(owner_rows.keys() == set(CUTS), "incomplete owner cut coverage")
    counts = carried_check(arm, path, seal=seal)
    require(counts["status"] == "carried-counters-only"
            and counts["serving_credit"] is False and counts["arm"] == arm,
            "wrong independent carried counter result")
    expected = counts["counts"]
    require(expected.keys() == {"revisions", "external import endpoints",
                                "go dataflow source endpoints"}
            and all(nonnegative(n) for n in expected.values()),
            "missing independent carried counters")
    require(type(counts["inputs"]) is dict
            and counts["inputs"].keys() == set(L["COUNTERS"]["FILES"]),
            "incomplete carried input descriptors")
    for name, record in counts["inputs"].items():
        desc = sealed_descriptor(path, name, seal)
        require(record == {k: desc[k] for k in ("sha256", "size")},
                "foreign carried input")
    present = sum(n != 0 or k == "revisions" for k, n in expected.items())
    artifacts = []
    outputs = {}

    def check(selector, flag, marker, spec, name):
        descriptor = write_generated(generated / (name + "-spec.json"),
            (json.dumps(spec, separators=(",", ":")) + "\n").encode())
        artifacts.append(descriptor)
        code, stdout = invoke(selector, flag, descriptor)
        require(type(code) is int and type(stdout) is bytes,
                f"{arm}/{name}: malformed codec process receipt")
        (generated / (name + "-stdout.log")).write_bytes(stdout)
        (generated / (name + "-exit.txt")).write_text(f"{code}\n")
        require(code == 0, f"{arm}/{name}: codec process failed")
        value = parse_receipt(stdout, marker, spec)
        outputs[name] = hashlib.sha256(stdout).hexdigest()
        return value

    spec = spring_spec(path, seal, *epoch, cohort, generated)
    artifacts.append(cohort)
    value = check("TestW3K3SpringCodecReceipt", "w3-k3-spring-spec",
                  b"W3_K3_SPRING_ABSENCE", spec, "spring")
    qualified, = C5["rows"](generated / "qualified-spring-cohort.ndjson")
    private = [logical_counts(path / (cut + ".ndjson"))
               for cut in SPRING_CUTS[:2]]
    early = run.one(f"{arm}/product-input.ndjson")  # binds readable epoch
    require(early["manifest_sha256"] == epoch[1], "foreign arm manifest")
    early_rows = L["unique"]((r["cut"], r["ids"]) for r in run.rows(
        f"{arm}/early-contract-ids.ndjson"))
    require(set(early_rows) == {"before-clones", "pre-framework-1"}
            and same(early_rows["before-clones"],
                     early_rows["pre-framework-1"]), "foreign early ID map")
    batch = logical_counts(path / "contract-batches.ndjson")
    calls = sum(row[0] == "E" and row[2]["kind"] == "calls"
                for row in C5["rows"](path / "published-relations.ndjson"))
    spring = validate_spring(value, len(qualified["origins"]), private,
                             len(early_rows["before-clones"]), batch, calls)
    projection = {}
    for cut in CUTS:
        payload = owner_rows[cut]
        require(type(payload) is bytes, "invalid generated owner payload")
        qualified = write_generated(generated / (cut + "-qualified-edge-owners.ndjson"),
                                    payload)
        artifacts.append(qualified)
        spec = projection_spec(path, seal, cut, qualified, generated)
        value = check("TestW3K3ServingProjectionReceipt", "w3-k3-serving-spec",
                      b"W3_K3_SERVING_PROJECTION", spec, cut)
        projection[cut] = validate_projection(
            value, len(payload.splitlines()), present,
            logical_counts(path / (cut + ".ndjson")))
    for record in artifacts:
        require(record == input_descriptor(Path(record["path"])),
                "generated proof input changed")
    return {"arm": arm, "projection": projection, "spring": spring,
            "carried": counts, "stdout_sha256": outputs,
            "generated": artifacts, "serving_credit": False}


def private_checks(run, manifest, identity, custody, native_revision):
    _, _, held, nonparse = D["selection"](run, L["SELECTION"])
    native = L["check_native"](run, manifest, identity, native_revision,
                                held, nonparse)
    L["check_held_binding"](run, custody, held)
    receipt, _, _, logical, _, ids, cuts, _ = native
    for cut in L["CUTS"]:
        focus, counts = L["focus"](run.native(receipt, cut), ids)
        require(L["K3"]["same_rows"](logical, focus)
                and counts["N"] == cuts[cut]["nodes"]
                and counts["E"] == cuts[cut]["edges"],
                "wrong native cut contract projection")
    sources = {}
    for arm in ARMS:
        sources[arm] = L["SOURCES"]["check_sources"](
            run, native, manifest, arm, ids)
    require(same(sources["PRODUCT"], sources["PRODUCT-1"]),
            "four-source spill disagreement")
    return native, sources
