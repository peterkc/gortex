"""Evaluate worker memory and spill evidence; row parity is a separate check."""
import argparse
import hashlib
import json
import re
import sys
from collections import Counter, defaultdict
from pathlib import Path


HERE = Path(__file__).resolve().parent
MIB = 1 << 20
THRESHOLDS = (1, MIB)
CANDIDATE_LOW = 286721
TICK_NS = 100_000_000
# The ticker is fixed at 100 ms. Allow one missed tick plus jitter; a wider
# interval is an evidence gap, not a different product limit.
MAX_SAMPLE_GAP_NS = 250_000_000
PENDING = {"block_cache_bytes": 32 * MIB, "memtable_bytes": 4 * MIB, "memtables": 2,
           "source": ["internal/graph/store_pebble/options.go:10",
                      "internal/graph/store_pebble/pending.go:30-34"]}


# D89, FR-57, AC-63 and AC-71: process RSS is observation, not the
# refusing per-tail resource limit. Source paths refer to the pinned overlay.
TAIL_LIMITS = {
    "RunRebuildTemporal": {
        "resource": "encoded key + value bytes in the Temporal add buffer",
        "row_max_bytes": 16 * MIB,
        "source": ["internal/graph/store_pebble/rebuild_temporal.go:25,87,126-129,484-497,502-522"],
    },
    "RebuildCapabilities": {
        "resource": "charged key + value + 48 bytes in one receiver sort",
        "row_max_bytes": 64 << 10, "combined_sorted_index_max_bytes": 128 * MIB,
        "source": ["internal/graph/store_pebble/rebuild_receiver_mutations.go:25,71,143-146,155-168,184-210,225"],
    },
    "captureLateContractSources": {
        "resource": "charged ordinal key + encoded record + 48 bytes in one source batch",
        "record_max_bytes": 64 * MIB,
        "source": ["internal/graph/store_pebble/rebuild_contract_sources.go:48,106-136",
                   "internal/graph/store_pebble/gold.go:19"],
    },
}


def spill_diagnostic(tag, threshold, result):
    """Return a D99 noncredit reason, or None for a positive spill.

    The same structured predicate is checked by the arm/pair continuation.
    Zero counters or elapsed time alone cannot establish a diagnostic.
    """
    if not isinstance(result, dict) or not nonnegative(result.get("SpillBytes")):
        raise ValueError("missing or invalid physical threshold spill result")
    spill = result["SpillBytes"]
    if tag == "RunRebuildTemporal":
        decision = result.get("InputDecision")
        charge, runs = (result.get(k) for k in ("PeakAddChargeBytes", "SpillRuns"))
        counters = [result.get(k) for k in ("Moves", "Resolved", "Wrappers", "WrapperRounds")]
        if decision == "no-dispatch":
            raise ValueError("Temporal entered reducer but did not reach second dispatch; no absence proof")
        if (decision not in ("not-selected", "inactive", "active")
                or not all(nonnegative(v) for v in (charge, runs, *counters))
                or type(result.get("WrapperCapped")) is not bool
                or (runs == 0) != (spill == 0)):
            raise ValueError("missing or inconsistent Temporal input decision or charge")
        if decision != "active":
            # An inactive driver probe proves no active work selected, not just zero output.
            if charge or runs or spill or any(counters) or result["WrapperCapped"]:
                raise ValueError("inactive Temporal decision contradicts recorded work")
            return "no work; no positive spill proof credited"
        if spill:
            if charge < threshold or charge > threshold + 16 * MIB:
                raise ValueError("invalid Temporal threshold crossing charge")
            return None
        if 0 < charge < threshold:
            return "below threshold; no positive spill proof credited"
    elif tag == "captureLateContractSources":
        records, peak, runs = (result.get(k) for k in ("Records", "PeakBatchBytes", "SpillRuns"))
        if (not all(nonnegative(v) for v in (records, peak, runs))
                or (runs == 0) != (spill == 0)):
            raise ValueError("missing or invalid contract source charge or run count")
        if spill:
            return None  # tail_evidence checks the positive run/record relationship.
        if records == 0 and peak == 0:
            return "no work; no positive spill proof credited"
        if records == 1 and runs == 0 and spill == 0 and 56 <= peak <= 64 * MIB:
            return "single record; no threshold crossing possible; no positive spill proof credited"
        # Each ordinal key charges eight bytes and each row another 48,
        # before its encoded payload. Zero runs means no batch reset.
        if records > 0 and 56 * records <= peak <= threshold:
            return "below threshold; no positive spill proof credited"
    elif spill:
        return None
    raise ValueError("zero physical threshold spill bytes without proved no work or below-threshold charge")


def tail_evidence(tag, threshold, pid, result):
    """Bind positive spill to the worker's refusing limit and charged resource."""
    if (tag not in TAIL_LIMITS or not isinstance(result, dict)
            or not nonnegative(result.get("SpillBytes")) or result["SpillBytes"] == 0):
        return None
    if not nonnegative(pid) or not pid or not nonnegative(threshold) or threshold not in THRESHOLDS:
        raise ValueError("foreign worker or threshold for physical spill")
    spill = result["SpillBytes"]
    if tag == "RebuildCapabilities":
        same_sort = result.get("MaxSpilledSortInputBytes")
        peak = result.get("MaxChargedSortBytes")
        physical = result.get("MaxSpilledSortPhysicalBytes")
        if (not all(nonnegative(v) for v in (same_sort, peak, physical))
                or not threshold < same_sort <= peak or not 0 < physical <= spill):
            raise ValueError("unbound receiver same-sort charged input or physical spill")
        charge = {"same_sort_input_bytes": same_sort, "same_sort_physical_bytes": physical}
    elif tag == "captureLateContractSources":
        peak, runs, records = (result.get(k) for k in ("PeakBatchBytes", "SpillRuns", "Records"))
        if (not all(nonnegative(v) for v in (peak, runs, records))
                or not 0 < runs < records or not 0 < peak <= 64 * MIB):
            raise ValueError("unbound contract source batch charge or physical spill")
        charge = {"peak_charged_batch_bytes": peak, "threshold_runs": runs, "records": records}
    else:
        spill_diagnostic(tag, threshold, result)
        charge = {"closed_threshold_sst_bytes": spill,
                  "peak_charged_append_bytes": result["PeakAddChargeBytes"],
                  "threshold_runs": result["SpillRuns"]}
    return {**TAIL_LIMITS[tag], "pid": pid, "effective_threshold_bytes": threshold,
            "physical_threshold_spill_bytes": spill, "charge": charge}


def load_json(path):
    return json.loads(path.read_text())


def book():
    registry = [row for name in ("bounds-01-25.json", "bounds-26-99.json")
                for row in load_json(HERE / name)]
    positions = [str(i) for i in [*range(1, 50), *range(95, 100)]]
    if [row["position"] for row in registry] != positions:
        raise ValueError("FR47 incomplete or unordered registry")
    supplemental = load_json(HERE / "bounds-worker.json")
    for row in registry:
        row["registry"] = True
        row["spill"] = row["tag"] if row["spills"] else None
    stages = registry + supplemental["stages"]
    tags = [r["tag"] for r in stages if r["tag"]]
    if len(tags) != len(set(tags)):
        raise ValueError("FR47 repeated stage tag")
    return stages, supplemental["fr57"]


def ndjson(path):
    if not path.is_file():
        return []
    with path.open() as stream:
        return [json.loads(line) for line in stream]


def one(path):
    rows = ndjson(path)
    if len(rows) != 1:
        raise ValueError(f"expected one evidence record: {path.name}")
    return rows[0]


def nonnegative(value):
    return type(value) is int and value >= 0



def effective_thresholds(selector):
    if type(selector) is not int or selector not in THRESHOLDS:
        raise ValueError("unknown Option A selector threshold")
    return {
        "import_directory_census": selector,
        "cross_package_guard": selector,
        "placeholder_sources": selector,
        "go_builtins_placeholder_sources": selector,
        "contract_source_capture": selector,
        "temporal": selector,
        "v3_candidate_page": CANDIDATE_LOW if selector == 1 else MIB,
        "receiver_mutation_sort": MIB,
    }


def stage_threshold(tag, selector):
    return MIB if tag == "RebuildCapabilities" else selector


def strict_record(path):
    def unique(pairs):
        out = {}
        for key, value in pairs:
            if key in out:
                raise ValueError(f"duplicate Option A field: {key}")
            out[key] = value
        return out

    with path.open() as stream:
        rows = [json.loads(line, object_pairs_hook=unique) for line in stream]
    if len(rows) != 1:
        raise ValueError(f"expected one Option A record: {path.name}")
    return rows[0]


def option_a(receipt, selector, pid, receiver_result=None):
    """Require exact D103/D104 evidence, not pending flush or simulated SSTs."""
    want = effective_thresholds(selector)
    if (not isinstance(receipt, dict) or set(receipt) != {
            "pid", "selector_threshold_bytes", "effective_stage_threshold_bytes",
            "v3_candidate_page", "receiver_mutation_sort"}
            or not nonnegative(receipt["pid"]) or receipt["pid"] != pid
            or not nonnegative(receipt["selector_threshold_bytes"])
            or receipt["selector_threshold_bytes"] != selector):
        raise ValueError("wrong Option A receipt identity")
    reported = receipt["effective_stage_threshold_bytes"]
    if (not isinstance(reported, dict) or reported != want
            or not all(nonnegative(n) for n in reported.values())):
        raise ValueError("wrong Option A effective threshold inventory")
    candidate = receipt["v3_candidate_page"]
    caps = {"max_requests": 4096, "max_request_wire_bytes": 2 << 20,
            "max_result_rows": 1 << 18, "max_result_bytes": 128 << 20,
            "max_record_bytes": 16 << 20, "max_logical_runs": 1024}
    fields = {*caps, "effective_threshold_bytes", "observed_threshold_bytes",
              "max_charged_page_bytes", "max_page_result_rows",
              "max_page_result_bytes", "logical_run_upper_bound_at_max",
              "pages", "pages_above_threshold", "physical_spill_bytes"}
    if (not isinstance(candidate, dict)
            or set(candidate) != fields | {"threshold_mismatch"}
            or not all(nonnegative(candidate[f]) for f in fields)
            or candidate["threshold_mismatch"] is not False
            or any(candidate[k] != v for k, v in caps.items())):
        raise ValueError("invalid V3 candidate page fields or source caps")
    threshold = want["v3_candidate_page"]
    pages = candidate["pages"]
    crossed = candidate["pages_above_threshold"]
    charged = candidate["max_charged_page_bytes"]
    rows = candidate["max_page_result_rows"]
    raw = candidate["max_page_result_bytes"]
    logical = candidate["logical_run_upper_bound_at_max"]
    if (candidate["effective_threshold_bytes"] != threshold
            or candidate["observed_threshold_bytes"] != (threshold if pages else 0)
            or crossed > pages or bool(crossed) != (charged > threshold)
            or (not pages and charged != 0)
            or rows > caps["max_result_rows"] or raw > caps["max_result_bytes"]
            or bool(rows) != bool(raw) or charged != raw + 48 * rows
            or logical != min(rows, 2 * charged // threshold + 1)
            or logical > caps["max_logical_runs"]
            or candidate["physical_spill_bytes"] != 0):
        raise ValueError("inconsistent V3 candidate page crossing or bounds")
    if selector == 1 and not crossed:
        raise ValueError("STOP D104: missing above-threshold V3 page")
    receiver = receipt["receiver_mutation_sort"]
    if (not isinstance(receiver, dict) or set(receiver) != {
            "effective_threshold_bytes", "charged_input_bytes",
            "max_charged_sort_bytes", "physical_spill_bytes"}
            or not all(nonnegative(n) for n in receiver.values())
            or receiver["effective_threshold_bytes"] != MIB
            or receiver["charged_input_bytes"] <= MIB
            or receiver["max_charged_sort_bytes"] < receiver["charged_input_bytes"]
            or not receiver["physical_spill_bytes"]):
        raise ValueError("STOP D103: missing same-sort receiver threshold spill")
    if receiver_result is not None:
        expected = {"MaxChargedSortBytes": receiver["max_charged_sort_bytes"],
                    "MaxSpilledSortInputBytes": receiver["charged_input_bytes"],
                    "MaxSpilledSortPhysicalBytes": receiver["physical_spill_bytes"]}
        if (not isinstance(receiver_result, dict)
                or any(not nonnegative(receiver_result.get(k))
                       or receiver_result[k] != v for k, v in expected.items())
                or not nonnegative(receiver_result.get("SpillBytes"))
                or receiver_result["SpillBytes"] < receiver["physical_spill_bytes"]):
            raise ValueError("receiver stage result and same-sort receipt differ")
    return receipt


def rss_window(samples, pid):
    if not samples:
        return None, "stage not observed"
    events = [s.get("event") for s in samples]
    if len(events) < 2 or events[0] != "entry" or events[-1] != "exit" or any(
        event != "sample" for event in events[1:-1]
    ):
        return None, "missing or repeated entry/exit"
    if any(s.get("pid") != pid or not all(nonnegative(s.get(k)) for k in
           ("rss_bytes", "hwm_bytes", "time_ns", "elapsed_ns"))
           or not isinstance(s.get("error"), str) for s in samples):
        return None, "invalid process or sample fields"
    elapsed = [s["elapsed_ns"] for s in samples]
    wall = [s["time_ns"] for s in samples]
    if elapsed[0] != 0 or any(b < a for a, b in zip(elapsed, elapsed[1:])) or any(
        b < a for a, b in zip(wall, wall[1:])
    ):
        return None, "invalid sample order"
    entry = samples[0]["rss_bytes"]
    peak = max(s["rss_bytes"] for s in samples)
    longest = max(b - a for a, b in zip(elapsed, elapsed[1:]))
    report = {"pid": pid, "entry_rss_bytes": entry, "exit_rss_bytes": samples[-1]["rss_bytes"],
              "peak_sampled_rss_bytes": peak, "rss_increase_bytes": peak - entry,
              "entry_hwm_bytes": samples[0]["hwm_bytes"], "exit_hwm_bytes": samples[-1]["hwm_bytes"],
              "peak_process_hwm_bytes": max(s["hwm_bytes"] for s in samples),
              "elapsed_ns": elapsed[-1], "sample_count": len(samples),
              "longest_sample_gap_ns": longest,
              "errors": [s["error"] for s in samples if s["error"]]}
    return report, "fixed-interval evidence gap" if longest > MAX_SAMPLE_GAP_NS else None


def components(row, threshold):
    tag = row["tag"]
    pending_stages = {"RunRebuildTemporal", "RebuildCapabilities"}
    threshold = stage_threshold(tag, threshold)
    budget = {}
    if row["overlay_only"] or tag in pending_stages:
        budget = {"pending block cache": PENDING["block_cache_bytes"],
                  "pending configured memtables": PENDING["memtable_bytes"] * PENDING["memtables"]}
    if tag == "RunRebuildTemporal":
        # QueueAdd drains before exceeding the threshold, but permits one row
        # larger than it. Do not call a 1-byte threshold a 1-byte row cap.
        budget["one Temporal add buffer (threshold or permitted row)"] = max(threshold, 16 * MIB)
    if tag == "RebuildCapabilities":
        budget.update({"one charged receiver sorted run buffer": max(threshold, (64 << 10) + 48),
                       "charged receiver merged table": 16 * MIB,
                       "receiver combined run index charge": 128 * MIB})
    return budget


def positive_counter(value):
    # Existing resolver wrappers return a zero value when no family/selection
    # applies. A nonzero integer stat means the call did more than return zero.
    if isinstance(value, dict):
        return any(positive_counter(v) for v in value.values())
    return type(value) is int and value > 0


def stage(row, threshold, pid, samples, results, flushes):
    tag = row["tag"]
    observed, sample_gap = rss_window(samples, pid)
    budget = components(row, threshold)
    bound = sum(budget.values()) if budget else None
    failures, gaps = [], []
    if observed and observed["errors"]:
        failures.append("real stage or instrumentation error")
    if sample_gap:
        gaps.append(sample_gap)
    if bound is None:
        gaps.append("no enforced stage comparison budget traced")
    elif observed and observed["rss_increase_bytes"] > bound:
        failures.append("sampled stage RSS increase exceeds assigned budget")

    result = None
    effective = stage_threshold(tag, threshold)
    if (len(results) == 1
            and nonnegative(results[0].get("spill_threshold"))
            and results[0]["spill_threshold"] == threshold
            and (not row["spill"] or
                 (nonnegative(results[0].get("effective_spill_threshold_bytes"))
                  and results[0]["effective_spill_threshold_bytes"] == effective))):
        result = results[0].get("value")
    spill = None
    diagnostic = None
    spill_valid = True
    if row["spill"]:
        if isinstance(result, dict) and nonnegative(result.get("SpillBytes")):
            spill = result["SpillBytes"]
            try:
                diagnostic = spill_diagnostic(tag, effective, result)
                if diagnostic:
                    if sample_gap or not observed or observed["errors"]:
                        raise ValueError("diagnostic spill requires complete error-free samples")
                    gaps.append(diagnostic)
            except ValueError as exc:
                spill_valid = False
                failures.append(str(exc))
        else:
            gaps.append("missing or invalid physical threshold spill result")
    if row.get("registry") and row["required"] and not diagnostic and not positive_counter(result):
        gaps.append("no positive reducer work counter; wrapper timing alone is not a witness")
    flush = None
    if len(flushes) == 1:
        f = flushes[0]
        before, after = f.get("before_bytes"), f.get("after_bytes")
        if (f.get("pid") == pid and f.get("spill_threshold") == threshold and
                nonnegative(before) and nonnegative(after) and after >= before):
            flush = after - before
    if row.get("registry") and row["overlay_only"] and row["required"] and flush is None:
        gaps.append("missing pending DB flush observation; not a threshold spill counter")
    if row.get("registry") and not row["required"]:
        gaps.append("deferred or no dispatch; no proof credited")
    try:
        tail = tail_evidence(tag, effective, pid, result) if spill_valid else None
    except ValueError as exc:
        failures.append(str(exc))
        tail = None
    return {"position": row["position"], "name": row["name"], "stage": tag,
            "tail_limit": tail,
            "required": row["required"], "source": row["source"], "caps": row["cap_bytes"],
            "source_note": row["note"], "bound_components_bytes": budget,
            "bound_bytes": bound, "observed": observed, "physical_threshold_spill_bytes": spill,
            "effective_spill_threshold_bytes": effective if row["spill"] else None,
            "pending_l0_flush_delta_bytes_not_spill": flush, "result": result,
            "verdict": "fail" if failures else "gap" if gaps else "pass", "reasons": failures + gaps}


def by_stage(rows):
    grouped = defaultdict(list)
    for row in rows:
        grouped[row["stage"]].append(row)
    return grouped


def verdict(rows):
    return "fail" if any(r["verdict"] == "fail" for r in rows) else (
        "gap" if any(r["required"] and r["verdict"] != "pass" for r in rows) else "pass"
    )


def binding_sha():
    return hashlib.sha256((HERE / "source-binding.json").read_bytes()).hexdigest()


def arm(path, threshold):
    stages, fr57 = book()
    ident = one(path / "fr47-worker.ndjson")
    product = one(path / "product-input.ndjson")
    pid = ident.get("pid")
    if (not nonnegative(pid) or pid == 0 or ident.get("spill_threshold") != threshold or
            ident.get("binding_sha256") != binding_sha() or
            ident.get("source_commit") != load_json(HERE / "source-binding.json")["traced_from"]):
        raise ValueError("wrong worker identity, threshold, or source binding")
    corpus = product["corpus"]
    scope = product["scope"]
    inputs = product["manifest_sha256"]
    if not re.fullmatch(r"[0-9a-f]{64}", inputs):
        raise ValueError("wrong input manifest digest")
    samples = by_stage(ndjson(path / "stage-samples.ndjson"))
    results = by_stage(ndjson(path / "stage-results.ndjson"))
    flush = by_stage(ndjson(path / "fr47-pending-flush.ndjson"))
    rows = [stage(r, threshold, pid, samples[r["tag"]], results[r["spill"] or r["tag"]],
                  flush[r["tag"]]) for r in stages]
    known = {r["stage"] for r in rows}
    receiver = next(r for r in rows if r["stage"] == "RebuildCapabilities")
    if not isinstance(receiver["result"], dict):
        raise ValueError("missing receiver stage result at effective threshold")
    receipt = option_a(strict_record(path / "fr47-option-a.ndjson"),
                       threshold, pid, receiver["result"])
    return {"schema": "w3-fr47-arm/2", "worker": ident,
            "option_a": receipt,
            "input": {"corpus": corpus, "scope": scope, "manifest_sha256": inputs,
                      "profile": product["request"]["Witness"]["Profile"]},
            "sample_interval_ns": TICK_NS, "pending_budget": PENDING,
            "fr57_input_caps": fr57, "unclassified_timing_tags": sorted(set(samples) - known),
            "stage_counts": dict(Counter(r["verdict"] for r in rows)),
            "stages": rows, "verdict": verdict(rows)}


def pair(low, high):
    stages, _ = book()
    positions = [r["position"] for r in stages]
    for doc, threshold in zip((low, high), THRESHOLDS):
        if (doc.get("schema") != "w3-fr47-arm/2" or doc["worker"]["spill_threshold"] != threshold or
                not nonnegative(doc["worker"]["spill_threshold"]) or
                not nonnegative(doc["worker"]["pid"]) or not doc["worker"]["pid"] or
                doc["worker"]["source_commit"] != load_json(HERE / "source-binding.json")["traced_from"] or
                doc["worker"]["binding_sha256"] != binding_sha() or
                [r["position"] for r in doc["stages"]] != positions or
                doc["verdict"] != verdict(doc["stages"])):
            raise ValueError("two complete source-bound arms required in 1 B, 1 MiB order")
        receiver = next(row for row in doc["stages"]
                        if row["stage"] == "RebuildCapabilities")
        if not isinstance(receiver["result"], dict):
            raise ValueError("missing receiver stage result")
        option_a(doc["option_a"], threshold, doc["worker"]["pid"], receiver["result"])
    if low["worker"]["source_commit"] != high["worker"]["source_commit"]:
        raise ValueError("arms use different product commits")
    for field in ("corpus", "scope", "manifest_sha256", "profile"):
        if low["input"][field] != high["input"][field]:
            raise ValueError(f"arms use different {field}")
    rows = []
    for expected, a, b in zip(stages, low["stages"], high["stages"]):
        if any(r["required"] != expected["required"] or r["stage"] != expected["tag"] or
               r["verdict"] not in {"fail", "gap", "pass"} for r in (a, b)):
            raise ValueError(f"arm stage changed identity: {expected['position']}")
        for threshold, stage_row in zip(THRESHOLDS, (a, b)):
            reported = stage_row["effective_spill_threshold_bytes"]
            if expected["spill"]:
                if (not nonnegative(reported)
                        or reported != stage_threshold(expected["tag"], threshold)):
                    raise ValueError("arm stage effective threshold changed")
            elif reported is not None:
                raise ValueError("unexpected threshold on non-spill stage")
            want_tail = tail_evidence(expected["tag"], reported,
                                      (low if threshold == 1 else high)["worker"]["pid"],
                                      stage_row["result"])
            if stage_row["tail_limit"] != want_tail:
                raise ValueError("arm stage limit or charged resource changed")
        flags = {a["verdict"], b["verdict"]}
        rows.append({"position": a["position"], "stage": a["stage"], "required": a["required"],
                     "arms": {str(t): {k: r[k] for k in ("verdict", "reasons", "bound_bytes", "observed",
                                                        "physical_threshold_spill_bytes",
                                                        "effective_spill_threshold_bytes", "tail_limit")}
                                       | ({"result": r["result"]} if expected["spill"] else {})
                              for t, r in zip(THRESHOLDS, (a, b))},
                     "verdict": "fail" if "fail" in flags else "gap" if "gap" in flags else "pass"})
    return {"schema": "w3-fr47-pair/2", "thresholds_bytes": THRESHOLDS,
            "option_a": {str(t): d["option_a"] for t, d in zip(THRESHOLDS, (low, high))},
            "source_commit": low["worker"]["source_commit"],
            "input": {k: low["input"][k] for k in ("corpus", "scope", "manifest_sha256", "profile")},
            "stage_counts": dict(Counter(r["verdict"] for r in rows)),
            "stages": rows, "verdict": verdict(rows)}


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    subs = parser.add_subparsers(dest="command", required=True)
    per_arm = subs.add_parser("arm")
    per_arm.add_argument("output", type=Path)
    per_arm.add_argument("threshold", type=int, choices=THRESHOLDS)
    both = subs.add_parser("pair")
    both.add_argument("one_byte_arm", type=Path)
    both.add_argument("one_mib_arm", type=Path)
    args = parser.parse_args(argv)
    try:
        result = arm(args.output, args.threshold) if args.command == "arm" else pair(
            load_json(args.one_byte_arm), load_json(args.one_mib_arm))
    except (OSError, ValueError, TypeError, KeyError) as error:
        result = {"verdict": "gap", "evidence_error": str(error)}
    result["disposition"] = {"pass": "memory-and-spill evidence only",
                             "fail": "STOP: take failed stages to user",
                             "gap": "STOP certification: incomplete FR47 evidence"}[result["verdict"]]
    print(json.dumps(result, indent=2, sort_keys=True))
    return {"pass": 0, "fail": 1, "gap": 2}[result["verdict"]]


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
