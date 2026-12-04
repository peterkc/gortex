"""Batch FR-47 decision from pinned Product raw observations.

Deployment: item5-batch/fr47-batch.py, with sealed sibling item3 inputs.
D20 and strict pair equality remain the responsibility of batch.
"""
from math import isfinite
import re
import runpy
import sys
import time
from pathlib import Path

HERE = Path(__file__).resolve().parent
RAW_ROOT = HERE.parent / "item3"
# The unsealed source resides one directory deeper than the deployed copy.
if HERE.name == "policy":
    RAW_ROOT = HERE.parent.parent / "item3"
THRESHOLDS = {"PRODUCT": 1 << 20, "PRODUCT-1": 1}
MIB = 1 << 20
TRACE_SHA = '929964d30fdddfc92dc963bbcdf0c97dcb191278093780592f2879ca28e5cc2d'
COHORT = '302b30b5bd7a7fbf80d8b58f001a58811fc34d989cb3ae2854693fabec545497'

# From the revised 32-row trace, not from a Product receipt.
STAGES = {
    'RunRebuildGRPC': 'C',
    'RunRebuildTemporal': 'A',
    'RunRebuildEventChannel': 'B',
    'RunRebuildReactNativeBridge': 'B',
    'RunRebuildObserver': 'B',
    'RunRebuildReactSetState': 'B',
    'RunRebuildFlutterSetState': 'B',
    'RunRebuildStoreFactory': 'B',
    'RunRebuildReduxThunk': 'B',
    'RunRebuildNgRxEffect': 'B',
    'RunRebuildObjectRegistry': 'B',
    'RunRebuildRTKQuery': 'B',
    'RunRebuildVuexDispatch': 'B',
    'RunRebuildGinMiddleware': 'B',
    'RunRebuildExpress': 'B',
    'RunRebuildReactResolve': 'B',
    'RunRebuildGoFrame': 'B',
    'RunRebuildSvelteKitLoad': 'B',
    'RunRebuildFactoryChain': 'B',
    'RunRebuildFnValueCallbacks': 'B',
    'RunRebuildValueRefs': 'B',
    'RunRebuildFrameworkFamilyGate': 'B',
    'RunRebuildDjangoDescriptor': 'B',
    'RunRebuildExternalCallSynthesis': 'B',
    'RebuildCapabilities': 'A',
    'captureLateContractSources': 'A',
    'replayContractSources': 'C',
    'captureContractOutput': 'C',
    'sealContracts': 'C',
    'readRebuildEarlyContractFacts': 'C',
    'finish': 'C',
    'applyRebuildCloneRelations': 'C',
}
SCOPE_NONCREDIT = [
    'FR47-RECEIPT-LOCAL-NOCREDIT',
    'FR47-EARLY-FACTS-AND-IDS-NOCREDIT',
    'FR47-CONTRACT-SEAL-MERGE-NOCREDIT',
]

# These are local resource predicates, not sampled RSS ceilings.
# Other named Product guards refuse in Product itself; the policy must
# retain their reviewed source descriptions and exact scope.
SPILL_LIMITS = {
    "RunRebuildTemporal": {"row_max_bytes": 16 * MIB},
    "RebuildCapabilities": {"row_max_bytes": 64 << 10,
                            "combined_sorted_index_max_bytes": 128 * MIB,
                            "merged_table_max_bytes": 16 * MIB},
    "captureLateContractSources": {"record_max_bytes": 64 * MIB},
}
LOCAL_LIMITS = {
    **{tag: {"guarded_row_max_bytes": 16 * MIB}
       for tag, classification in STAGES.items() if classification == "B"},
    "RunRebuildGRPC": {"guarded_row_max_bytes": 16 * MIB},
    "replayContractSources": {"record_max_bytes": 64 * MIB},
    "captureContractOutput": {"record_max_bytes": 64 * MIB,
                              "router_prefix_group_max_bytes": 64 * MIB},
    # The sorter target is not a refusing singleton cap.
    "sealContracts": {"max_runs": 1024, "max_data_tables": 1023},
    "readRebuildEarlyContractFacts": {"endpoint_group_max_rows": 65536},
    "applyRebuildCloneRelations": {"claim_scratch_max_bytes": 512 * MIB,
                                   "claim_row_max_bytes": 16 * MIB,
                                   "posting_id_max_bytes": 64 << 10},
    "finish": {},
    **SPILL_LIMITS,
}
LOCAL_LIMITS["RunRebuildFactoryChain"] = {
    "guarded_row_max_bytes": 16 * MIB, "election_max_bytes": 16 * MIB,
}

SPILL_TAGS = {
    "RunRebuildTemporal": "RunRebuildTemporal",
    "RebuildCapabilities": "RebuildCapabilities",
    "captureLateContractSources": "contractSourceCapture",
}

def need(ok, message):
    if not ok:
        raise ValueError(message)


def count(value):
    return type(value) is int and value >= 0


def digest(value, width=64):
    return isinstance(value, str) and re.fullmatch(
        f"[0-9a-f]{{{width}}}", value) is not None


def check_policy(policy, *, checkpoint=None, mini=False):
    need(policy["schema"] == "b2-fr47-policy/1" and
         policy["launchable"] is (not mini), "wrong FR-47 policy launch mode")
    need(policy["trace_sha256"] == TRACE_SHA and
         policy["scope_noncredit"] == SCOPE_NONCREDIT and
         policy["cohort_sha256"] == COHORT, "foreign FR-47 scope or roster")
    ctx = policy["identity"]
    need(all(digest(ctx[k], 40) for k in
             ("head", "tree", "overlay_tree", "commit")) and
         all(digest(ctx[k]) for k in
             ("overlay_sha256", "manifest_sha256", "recipe_sha256")) and
         ctx["corpus"] in ("gortex", "gh-stack") and
         ctx["scope"] in ("supported", "mixed") and
         ctx["profile"] in ("full", "default"), "unbound final identity")
    need(all(digest(policy[k]) for k in ("binary_sha256", "source_binding_sha256")) and
         (policy["final_source_review_sha256"] is None if mini else
          digest(policy["final_source_review_sha256"])),
         "missing exact FR-47 source binding")
    need(set(policy["stages"]) == set(STAGES), "incomplete FR-47 inventory")
    for tag, spec in policy["stages"].items():
        if checkpoint is not None:
            checkpoint()
        need(spec["class"] == STAGES[tag] and
             isinstance(spec["source_refs"], list) and spec["source_refs"] and
             all(isinstance(ref, str) and ref for ref in spec["source_refs"]),
             f"{tag}: missing reviewed source refs/class")
        # Source-reviewed receipt flags must be explicit. The charged paths
        # are mandatory; their identity is not selected by the raw receipt.
        expected_result = SPILL_TAGS.get(tag, tag if tag.startswith(
            "RunRebuild") or tag == "applyRebuildCloneRelations" else None)
        need(spec["result_tag"] == expected_result and
             spec["pending_flush"] is (STAGES[tag] == "B"),
             f"{tag}: wrong receipt flags")
        limits = spec["enforced_limits"]
        need(isinstance(limits, dict) and all(
            isinstance(key, str) and key and count(value) and value > 0
            for key, value in limits.items()),
             f"{tag}: missing scoped enforced-limit binding")
        need(limits == LOCAL_LIMITS[tag],
             f"{tag}: missing required scoped enforced limit")
        fields = spec["result_fields"]
        need((fields is None and expected_result is None) or
             (expected_result is not None and isinstance(fields, list) and
              fields and all(isinstance(k, str) and k for k in fields) and
              len(set(fields)) == len(fields)),
             f"{tag}: missing reviewed result fields")


def one(rows, label):
    need(len(rows) == 1, f"missing or repeated {label}")
    return rows[0]


def read_stream(owner, producer, name, raw):
    record = producer["streams"][name]
    path = raw["pin"](owner / "streams" / name, record["sha256"])
    need(count(record["size"]) and path.stat().st_size == record["size"],
         f"invalid stream length: {name}")
    return list(raw["rows"](path))


def spill_result(tag, value, threshold, pid, raw):
    v = raw["V"]
    effective = v["stage_threshold"](tag, threshold)
    if tag == "RunRebuildTemporal" and raw["temporal_unproved"](value):
        return None, "unproved-no-work"
    if tag == "RebuildCapabilities":
        same, peak, spill, total = [value[k] for k in (
            "MaxSpilledSortInputBytes", "MaxChargedSortBytes",
            "MaxSpilledSortPhysicalBytes", "SpillBytes")]
        need(all(count(n) for n in (same, peak, spill, total)) and
             same <= peak and spill <= total,
             "malformed receiver charge/spill")
        if peak <= effective and not any((same, spill, total)):
            return None, "receiver below threshold; separate D103 proof needed"
        # A crossing without bound same-sort physical spill is a hard stop.
        evidence = v["tail_evidence"](tag, effective, pid, value)
        need(evidence is not None, "receiver crossing without physical spill")
        return evidence, None
    reason = v["spill_diagnostic"](tag, effective, value)
    if reason:
        return None, reason
    evidence = v["tail_evidence"](tag, effective, pid, value)
    need(evidence is not None, f"{tag}: missing bound physical spill")
    return evidence, None


def check_stage(tag, spec, samples, results, flushes, threshold, pid, raw,
                guarded_records):
    need(all(type(row["pid"]) is int for row in guarded_records(samples)),
         f"{tag}: invalid sample PID")
    observed, gap = raw["match_samples"](samples, pid)
    reasons = ["sample-gap"] if gap else []
    result, positive, value = None, None, None
    if spec["result_tag"] is not None:
        result = one(results, f"{tag} stage result")
        need(type(result["spill_threshold"]) is int and
             result["spill_threshold"] == threshold and
             isinstance(result["value"], dict), f"{tag}: foreign result")
        value = result["value"]
        need(set(value) == set(spec["result_fields"]),
             f"{tag}: malformed or incomplete reducer fields")
        if tag in SPILL_TAGS:
            effective = raw["V"]["stage_threshold"](tag, threshold)
            need(type(result["effective_spill_threshold_bytes"]) is int and
                 result["effective_spill_threshold_bytes"] == effective,
                 f"{tag}: wrong effective threshold")
            positive, reason = spill_result(tag, value, threshold, pid, raw)
            if reason:
                reasons.append(reason)
        elif not raw["V"]["positive_counter"](value):
            reasons.append("no positive reducer counter")
    flush_delta = None
    if spec["pending_flush"]:
        flush = one(flushes, f"{tag} pending flush")
        need(type(flush["pid"]) is int and flush["pid"] == pid and
             type(flush["spill_threshold"]) is int and
             flush["spill_threshold"] == threshold and
             count(flush["before_bytes"]) and count(flush["after_bytes"]) and
             flush["after_bytes"] >= flush["before_bytes"],
             f"{tag}: invalid pending flush")
        flush_delta = flush["after_bytes"] - flush["before_bytes"]
    return {"stage": tag, "class": spec["class"], "observed": observed,
            "enforced_limits": spec["enforced_limits"], "source_refs":
            spec["source_refs"], "value": value, "noncredit": reasons,
            "positive_tail": None if reasons else positive,
            "pending_l0_flush_delta_bytes_not_spill": flush_delta}


def option_a(receipt, threshold, pid, receiver, raw):
    # Same receipt shape as the precedent, but a valid below-threshold
    # observation is noncredit; it is not a substitute for a positive control.
    want = raw["V"]["effective_thresholds"](threshold)
    need(set(receipt) == {"pid", "selector_threshold_bytes",
                         "effective_stage_threshold_bytes",
                         "receiver_mutation_sort", "v3_candidate_page"} and
         type(receipt["pid"]) is int and receipt["pid"] == pid and
         type(receipt["selector_threshold_bytes"]) is int and
         receipt["selector_threshold_bytes"] == threshold and
         receipt["effective_stage_threshold_bytes"] == want and
         all(count(n) for n in receipt[
             "effective_stage_threshold_bytes"].values()),
         "foreign Option A receipt")
    r = receipt["receiver_mutation_sort"]
    fields = {"charged_input_bytes": "MaxSpilledSortInputBytes",
              "max_charged_sort_bytes": "MaxChargedSortBytes",
              "physical_spill_bytes": "MaxSpilledSortPhysicalBytes"}
    need(set(r) == set(fields) | {"effective_threshold_bytes"} and
         all(count(x) for x in r.values()) and
         r["effective_threshold_bytes"] == MIB and
         all(r[k] == receiver[v] for k, v in fields.items()),
         "receiver receipt disagrees with stage result")
    page = receipt["v3_candidate_page"]
    caps = {"max_requests": 4096, "max_request_wire_bytes": 2 << 20,
            "max_result_rows": 1 << 18, "max_result_bytes": 128 << 20,
            "max_record_bytes": 16 << 20, "max_logical_runs": 1024}
    keys = ("effective_threshold_bytes", "observed_threshold_bytes",
            "max_charged_page_bytes", "max_page_result_rows",
            "max_page_result_bytes", "logical_run_upper_bound_at_max",
            "pages", "pages_above_threshold", "physical_spill_bytes")
    need(set(page) == set(caps) | set(keys) | {"threshold_mismatch"} and
         all(count(page[k]) for k in (*caps, *keys)) and
         all(page[k] == v for k, v in caps.items()) and
         page["threshold_mismatch"] is False, "malformed V3 page or caps")
    effective, obs, charge, rows, size, logical, pages, crossed, spill = (
        page[k] for k in keys)
    need(effective == want["v3_candidate_page"] and
         obs == (effective if pages else 0) and crossed <= pages and
         bool(crossed) == (charge > effective) and (pages or charge == 0) and
         rows <= caps["max_result_rows"] and size <= caps["max_result_bytes"]
         and bool(rows) == bool(size) and charge == size + 48 * rows and
         logical == min(rows, 2 * charge // effective + 1) and
         logical <= caps["max_logical_runs"] and spill == 0,
         "V3 page crossing is not a bounded logical-only witness")
    reasons = []
    if not r["physical_spill_bytes"]:
        reasons.append("D103 independent receiver positive still required")
    if threshold == 1 and not crossed:
        reasons.append("D104 independent low V3 positive still required")
    return reasons


def guarded_raw(checkpoint):
    """Keep legacy checks; supply checkpoints at their raw I/O boundary."""
    paths = sys.path[:]
    try:
        raw = runpy.run_path(str(RAW_ROOT / "verify_raw.py"))
    finally:
        sys.path[:] = paths
    from capture import regular, sha

    decode, rows = raw["decode"], raw["rows"]

    def checked_decode(data):
        checkpoint()
        value = decode(data)
        checkpoint()
        return value

    def checked_pin(path, digest):
        checkpoint()
        need(re.fullmatch(r"[a-f0-9]{64}", digest) is not None and
             sha(regular(path), guard=checkpoint) == digest,
             f"SHA mismatch: {path.name}")
        checkpoint()
        return path

    def checked_rows(path):
        checkpoint()
        for row in rows(path):
            checkpoint()
            yield row
            checkpoint()

    # run_path returns a copy; the raw functions resolve their own globals.
    # This namespace is private to this invocation, not the capture module.
    checks = dict(pin=checked_pin, rows=checked_rows, decode=checked_decode)
    raw["bound_observations"].__globals__.update(checks)
    raw.update(checks)
    checkpoint()
    return raw


def check_arm(owner, producer_sha, producer, policy_path, *, timeout, guard, mini=False):
    """Return a pinned arm decision or raise. No writes or Product dispatch."""
    if (type(timeout) not in (int, float) or not isfinite(timeout)
            or timeout <= 0):
        raise TimeoutError("FR-47 deadline exhausted or invalid")
    deadline = time.monotonic() + timeout
    next_guard = 0.0

    def checkpoint(*, force=False):
        nonlocal next_guard
        now = time.monotonic()
        if now >= deadline:
            raise TimeoutError("FR-47 deadline exhausted")
        # Match the batch comparator's monitor sampling cadence. Check the
        # deadline at every checkpoint even when not sampling resources.
        if force or now >= next_guard:
            guard()
            now = time.monotonic()
            if now >= deadline:
                raise TimeoutError("FR-47 deadline exhausted")
            next_guard = now + 0.1

    checkpoint(force=True)
    raw = guarded_raw(checkpoint)
    def read_document(path):
        content = bytearray()
        checkpoint()
        with path.open("rb") as stream:
            while chunk := stream.read(16 << 20):
                checkpoint()
                content.extend(chunk)
        return raw["decode"](content)

    doc = read_document(raw["pin"](owner / "producer.json", producer_sha))
    need(doc == producer, "producer object differs from pinned receipt")
    need(doc["schema"] == "b2-product-producer/2" and
         doc["status"] == "CAPTURED" and type(doc["exit"]) is int and
         doc["exit"] == 0 and type(doc["failed_count"]) is int and
         doc["failed_count"] == 0 and doc["first_failures"] == [],
         "actual Product refusal or incomplete capture")
    # Batch already pins policy_path by its independent spec SHA.
    policy = read_document(policy_path)
    check_policy(policy, checkpoint=checkpoint, mini=mini)
    checkpoint()
    ctx = doc["identity"]
    need(ctx == policy["identity"] and
         doc["binary_sha256"] == policy["binary_sha256"] and
         doc["expected_binary_sha256"] == policy["binary_sha256"],
         "foreign producer source or binary")
    if "fr47_binding_sha256" in ctx:
        need(ctx["fr47_binding_sha256"] == policy["source_binding_sha256"],
             "foreign identity source-binding SHA")
    arm, threshold = doc["arm"], doc["threshold"]
    need(type(threshold) is int and THRESHOLDS.get(arm) == threshold,
         "foreign arm or selector")

    def stream(name):
        return read_stream(owner, doc, name, raw)

    worker = one(stream("fr47-worker.ndjson"), "FR-47 worker")
    pid = worker["pid"]
    need(count(pid) and pid > 0 and worker["source_commit"] == ctx["head"] and
         worker["binding_sha256"] == policy["source_binding_sha256"] and
         type(worker["spill_threshold"]) is int and
         worker["spill_threshold"] == threshold, "foreign FR-47 worker")
    cohort = RAW_ROOT / "u5-fnvalue-keys.ndjson"
    if (ctx["corpus"], ctx["scope"]) == ("gortex", "supported"):
        # Do not let absence of the required 729 visits degrade to noncredit.
        need("u5-fnvalue-visits.ndjson" in doc["streams"],
             "STOP D26: no exact 729-key FnValue proof")
        for key, refused in stream("u5-fnvalue-visits.ndjson"):
            need(type(refused) is bool and refused is False,
                 "STOP D26: original FnValue refusal or malformed visit")
    observations = raw["bound_observations"](owner, producer_sha, cohort)
    checkpoint()
    need(observations["rss"]["worker_pid"] == pid,
         "worker HWM and FR-47 process differ")
    if (ctx["corpus"], ctx["scope"]) == ("gortex", "supported"):
        need(observations["u5"]["visited"] == 729,
             "STOP D26: incomplete exact cohort")
    def guarded_records(records):
        for row in records:
            checkpoint()
            yield row

    def groups(name):
        return raw["stage_groups"](guarded_records(stream(name)))

    samples = groups("stage-samples.ndjson")
    results = groups("stage-results.ndjson")
    flushes = groups("fr47-pending-flush.ndjson")
    output = {}
    for tag, spec in policy["stages"].items():
        checkpoint()
        output[tag] = check_stage(tag, spec, samples.get(tag, []),
                                  results.get(spec["result_tag"], []),
                                  flushes.get(tag, []), threshold, pid, raw,
                                  guarded_records)
    # Errors on additional timed stages must not be ignored, even when no
    # FR-47 byte-bound credit is assigned to those stages.
    for tag, records in samples.items():
        need(all(type(row["pid"]) is int and row["pid"] == pid and
                 row["error"] == "" for row in guarded_records(records)),
             f"{tag}: real stage error or foreign process")
    opts = one(stream("fr47-option-a.ndjson"), "Option A receipt")
    reasons = option_a(opts, threshold, pid,
                       output["RebuildCapabilities"]["value"], raw)
    reasons.extend(f"{tag}: {r}" for tag, row in output.items()
                   for r in row["noncredit"])
    # These scope exemptions never award a whole-stage byte-bound pass.
    reasons.extend(policy["scope_noncredit"])
    checkpoint(force=True)
    return {"decision": "CONTINUE_NONCREDIT" if reasons else "PASS",
            "arm": arm, "producer_sha256": producer_sha,
            "identity": ctx, "source_binding_sha256":
            policy["source_binding_sha256"], "stages": output,
            "option_a": opts, "noncredit": reasons,
            "class_b_scope": "22 configured/scoped rows only; no byte cap",
            **observations}
