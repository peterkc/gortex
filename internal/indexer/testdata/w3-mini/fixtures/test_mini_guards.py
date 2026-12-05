"""Offline guards for the mixed FR-47 mini and exact fallback rehearsal."""
from pathlib import Path
import runpy
import shutil
import sys
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import mini
import exact_rehearsal
from capture import (
    FALLBACK_STAGES, FALLBACK_TERMINAL, check_fallback_receipts,
    decode, match_physical, parse_refusal, save, sha,
)

# Fixed protocol inventory, independent of the validator's FALLBACK_KEYS.
TIERS = ("V1", "V2", "V3", "V4", "V5", "V6", "V7", "V8", "V10")
WRITERS = (
    "pending", "relations", "call_moves", "factory_chain", "value_refs",
    "django", "grpc", "external_calls", "fn_value", "restore", "contracts",
    "observer", "lineage_encoder",
)
TERMINAL_ACCOUNTING = {
    "lineage_limit_bytes": 134217728,
    "checked_writes_by_writer": (dict.fromkeys(WRITERS, 0)
                                 | {"pending": 129, "external_calls": 3}),
    "evaluated_writes_by_writer": (dict.fromkeys(WRITERS, 0)
                                   | {"pending": 129, "external_calls": 3}),
    "after_latch_writes_by_writer": dict.fromkeys(WRITERS, 0),
    "v2_reasserted_by_writer": (dict.fromkeys(WRITERS, 0)
                                | {"external_calls": 1}),
}
BYTE_ACCOUNTING = {
    "high_water_bytes": 2000, "budget_bytes": 134217728,
    "tier_high_water_bytes": dict.fromkeys(TIERS, 0) | {"V7": 1400},
    "shared_high_water_bytes": 1000,
}


class MiniGuardTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(TemporaryDirectory())).resolve()
        self.anchors = decode((mini.HERE / "anchors.json").read_bytes())
        path = mini.HERE / "fr47-policy.template.json"
        self.template = decode(path.read_bytes())
        self.identity = dict(
            self.template["identity"],
            overlay_sha256=self.anchors["overlay_sha256"],
        )

    def test_mini_policy_does_not_launch_batch(self):
        adapter, path = mini.fr47_policy(
            self.root, self.anchors, self.identity, "a" * 64,
        )
        self.assertTrue(callable(adapter))
        self.assertIs(decode(path.read_bytes())["launchable"], False)
        batch = runpy.run_path(str(mini.HERE / mini.FR47_INPUTS[0]))
        for policy in (self.template, decode(path.read_bytes())):
            with self.assertRaisesRegex(
                ValueError, "wrong FR-47 policy launch",
            ):
                batch["check_policy"](policy)

    def test_policy_refuses_prebound_fields_and_foreign_fixture(self):
        for change, message in (
            ({"binary_sha256": "b" * 64}, "late-bound fields"),
            ({"identity": self.identity}, "late-bound fields"),
            ({"identity": dict(self.template["identity"],
                               recipe_sha256="b" * 64)},
             "fixture or recipe differs"),
            ({"identity": dict(self.template["identity"], scope="supported")},
             "mixed only"),
        ):
            with self.subTest(change=change), TemporaryDirectory() as name:
                packet = Path(name).resolve()
                for member in (*mini.FR47_INPUTS, "anchors.json"):
                    dest = packet / member
                    dest.parent.mkdir(parents=True, exist_ok=True)
                    shutil.copyfile(mini.HERE / member, dest)
                path = packet / "fr47-policy.template.json"
                path.unlink()
                save(path, dict(self.template, **change))
                # Re-pin the edited template to reach semantic checks.
                runtime = dict(self.anchors["runtime"])
                runtime[path.name] = sha(path)
                anchors = dict(self.anchors, runtime=runtime)
                identity = dict(self.identity)
                if message == "mixed only":
                    identity["scope"] = "supported"
                with patch.object(mini, "HERE", packet):
                    with self.assertRaisesRegex(ValueError, message):
                        mini.fr47_policy(
                            self.root, anchors, identity, "a" * 64,
                        )
                self.assertFalse((self.root / "fr47-policy.json").exists())

    def check_pair(self, arm, decision, *, streams=None):
        name = self.enterContext(TemporaryDirectory(dir=self.root))
        owner = Path(name)
        producer = owner / "producer.json"
        save(producer, {"streams": streams or {}})
        adapter = Mock(return_value=decision)
        try:
            mini.check_fr47_pair(
                {arm: owner}, {arm: sha(producer)}, adapter,
                self.root / "policy.json", mini.MiniMonitor(float("inf")),
            )
        except ValueError:
            self.assertFalse((owner / "fr47.json").exists())
            raise
        return decode((owner / "fr47.json").read_bytes())

    def test_pair_refuses_u5_and_foreign_decisions(self):
        arm = "PRODUCT"
        valid = {"arm": arm, "decision": "CONTINUE_NONCREDIT"}
        with self.assertRaisesRegex(ValueError, "unexpected supported U5"):
            streams = {"u5-fnvalue-visits.ndjson": {}}
            self.check_pair(arm, valid, streams=streams)
        changes = ({"arm": "PRODUCT-1"}, {"u5": {}}, {"decision": "PASS"})
        for change in changes:
            with self.subTest(change=change):
                with self.assertRaisesRegex(
                    ValueError, "foreign or unexpected",
                ):
                    self.check_pair(arm, dict(valid, **change))

    def test_low_candidate_page_required_but_high_arm_can_have_no_pages(self):
        def decision(arm, **page):
            return {"arm": arm, "decision": "CONTINUE_NONCREDIT",
                    "option_a": {"v3_candidate_page": page}}

        low = "PRODUCT-1"
        valid = dict(pages=1, observed_threshold_bytes=286721,
                     threshold_mismatch=False)
        for change in ({"pages": 0}, {"observed_threshold_bytes": 1},
                       {"threshold_mismatch": True}):
            with self.subTest(change=change):
                with self.assertRaisesRegex(ValueError, "low FR-47 V3 page"):
                    self.check_pair(low, decision(low, **(valid | change)))
        good = decision(low, **valid)
        self.assertEqual(self.check_pair(low, good), good)
        high = decision("PRODUCT", pages=0, observed_threshold_bytes=0,
                        threshold_mismatch=False)
        self.assertEqual(self.check_pair("PRODUCT", high), high)

    def test_real_adapter_refuses_missing_and_foreign_worker_evidence(self):
        adapter, policy = mini.fr47_policy(
            self.root, self.anchors, self.identity, "a" * 64,
        )
        streams = self.root / "streams"
        streams.mkdir()
        worker = streams / "fr47-worker.ndjson"
        producer = self.root / "producer.json"
        foreign = {"pid": 7, "source_commit": "b" * 40,
                   "binding_sha256": self.template["source_binding_sha256"],
                   "spill_threshold": 1}
        for doc, message in ((None, "missing or repeated FR-47 worker"),
                             (foreign, "foreign FR-47 worker")):
            with self.subTest(doc=doc):
                if doc is None:
                    worker.touch()
                else:
                    worker.unlink()
                    save(worker, doc)
                producer.unlink(missing_ok=True)
                receipt = {
                    "schema": "b2-product-producer/2", "status": "CAPTURED",
                    "exit": 0, "failed_count": 0, "first_failures": [],
                    "binary_sha256": "a" * 64,
                    "expected_binary_sha256": "a" * 64,
                    "identity": self.identity, "arm": "PRODUCT-1",
                    "threshold": 1,
                    "streams": {worker.name: {
                        "size": worker.stat().st_size, "sha256": sha(worker),
                    }},
                }
                save(producer, receipt)
                with self.assertRaisesRegex(ValueError, message):
                    mini.check_fr47_pair(
                        {"PRODUCT-1": self.root}, {"PRODUCT-1": sha(producer)},
                        adapter, policy, mini.MiniMonitor(float("inf")),
                    )
                self.assertFalse((self.root / "fr47.json").exists())

    def test_f8_worker_count_comparison_uses_revalidated_digest(self):
        (self.root / "fallback").mkdir()
        path = self.root / "fallback/worker.json"
        counts = dict.fromkeys(TIERS, 0) | {"V7": 1}
        save(path, {"report": {"Counts": counts}})
        result = {"counts": counts, "sidecars": {
            "fallback/worker.json": {"sha256": sha(path)},
        }}
        exact_rehearsal.check_worker_counts(self.root, result)
        path.unlink()
        save(path, {"report": {"Counts": counts}, "foreign": True})
        # The counts alone would still compare equal on the substituted bytes.
        with self.assertRaisesRegex(ValueError, "SHA mismatch: worker.json"):
            exact_rehearsal.check_worker_counts(self.root, result)
        result["sidecars"]["fallback/worker.json"]["sha256"] = sha(path)
        with self.assertRaisesRegex(ValueError, "worker count unit differs"):
            exact_rehearsal.check_worker_counts(
                self.root, dict(result, counts=counts | {"V2": 1}),
            )

    def test_contract_source_single_record_drain(self):
        spill = runpy.run_path(str(mini.HERE / "item3/precedent/verify.py"))["spill_diagnostic"]
        singleton = {"Records": 1, "PeakBatchBytes": 122, "SpillRuns": 0, "SpillBytes": 0}
        reason = "single record; no threshold crossing possible; no positive spill proof credited"
        self.assertEqual(spill("captureLateContractSources", 1, singleton), reason)
        for invalid in (dict(singleton, Records=2), dict(singleton, PeakBatchBytes=55),
                        dict(singleton, PeakBatchBytes=(64 << 20) + 1)):
            with self.subTest(invalid=invalid), self.assertRaisesRegex(ValueError, "zero physical threshold spill"):
                spill("captureLateContractSources", 1, invalid)

    def test_worker_diagnostics_and_byte_accounting(self):
        toggle = "a" * 64
        sealed = {"sha256": "b" * 64}
        lineage = {"size": 134217728, "sha256": "c" * 64}
        names = (*FALLBACK_STAGES, FALLBACK_TERMINAL)
        streams = dict.fromkeys(names, sealed)
        owner = {"schema": "b2-fallback-exact-owner/1",
                 "toggle_sha256": toggle,
                 "pid": 7, "lease": "/lease", "child_exit": 0,
                 "stage_sha256": dict.fromkeys(FALLBACK_STAGES, "b" * 64),
                 "terminal_sha256": sealed["sha256"],
                 "worker_sha256": sealed["sha256"]}
        counts = dict.fromkeys(TIERS, 0)
        diagnostics = counts | {"V2": 2}
        worker = {"schema": "b2-fallback-exact-worker/4",
                  "toggle_sha256": toggle, "pid": 7, "lease": "/lease",
                  "report": {"Counts": counts, "Invalid": {}, "Finished": True,
                             "Completed": dict.fromkeys(TIERS, True)},
                  "lineage_sha256": "c" * 64,
                  "chooser_event_diagnostics": diagnostics,
                  "lineage_encoded_bytes": 134217728,
                  **BYTE_ACCOUNTING, **TERMINAL_ACCOUNTING}
        self.assertEqual(
            check_fallback_receipts(
                owner, worker, sealed, lineage, toggle, streams,
            ),
            "c" * 64,
        )
        for invalid, reason in (
            ({k: v for k, v in diagnostics.items() if k != "V7"},
             "wrong fields: chooser event diagnostics"),
            (diagnostics | {"V9": 0},
             "wrong fields: chooser event diagnostics"),
            (diagnostics | {"V2": True}, "invalid chooser event diagnostics"),
            (diagnostics | {"V2": -1}, "invalid chooser event diagnostics"),
            (diagnostics | {"V2": 1 << 64},
             "invalid chooser event diagnostics"),
        ):
            with self.subTest(diagnostics=invalid):
                with self.assertRaisesRegex(ValueError, reason):
                    check_fallback_receipts(
                        owner, dict(worker, chooser_event_diagnostics=invalid),
                        sealed, lineage, toggle, streams,
                    )

        bare_worker = {key: value for key, value in worker.items()
                       if key not in BYTE_ACCOUNTING}
        metrics = {**BYTE_ACCOUNTING, "high_water_bytes": 134217728}
        self.assertEqual(check_fallback_receipts(
            owner, bare_worker | metrics, sealed, lineage, toggle, streams,
        ), "c" * 64)
        for invalid in (
            {},
            metrics | {"budget_bytes": 1 << 30},
            metrics | {"high_water_bytes": 134217729},
            metrics | {"tier_high_water_bytes": dict.fromkeys(TIERS[:-1], 0)},
            metrics | {"shared_high_water_bytes": -1},
        ):
            with self.subTest(metrics=invalid), self.assertRaises(ValueError):
                check_fallback_receipts(
                    owner, bare_worker | invalid, sealed, lineage, toggle,
                    streams)

        writes = worker["checked_writes_by_writer"]
        without_observer = {k: n for k, n in writes.items() if k != "observer"}
        for changes, size in (
            ({"lineage_encoded_bytes": 134217729}, 134217729),
            ({"lineage_encoded_bytes": 3}, 4),
            ({"lineage_encoded_bytes": True}, 1),
            ({"checked_writes_by_writer": without_observer}, 134217728),
            ({"checked_writes_by_writer": writes | {"pending": True}},
             134217728),
            ({"lineage_limit_bytes": 64 << 20}, 134217728),
            ({"schema": "b2-fallback-exact-worker/3"}, 134217728),
            ({"evaluated_writes_by_writer": writes | {"pending": 128}},
             134217728),
            ({"after_latch_writes_by_writer": without_observer}, 134217728),
            ({"v2_reasserted_by_writer": dict.fromkeys(WRITERS, 0)
              | {"external_calls": 4}}, 134217728),
        ):
            with self.subTest(changes=changes), self.assertRaises(ValueError):
                check_fallback_receipts(
                    owner, worker | changes, sealed, lineage | {"size": size},
                    toggle, streams,
                )

    def test_physical_read_limit_stays_64_mib(self):
        stream = Mock()
        stream.readline.return_value = b""
        match_physical(stream, {}, Mock())
        stream.readline.assert_called_once_with((64 << 20) + 1)

    def test_refusal_requires_exact_serializer_size_and_provenance(self):
        path = self.root / "refusal.json"
        toggle = "a" * 64
        refusal = {
            "schema": "b2-fallback-exact-refusal/3", "toggle_sha256": toggle,
            "pid": 7, "reason": "serializer_limit", "site": "lineage_limit",
            "writer": "lineage_encoder", "tier": "observer", "tiers": [],
            "elapsed_ns": 28_800_000_000_000,
            "lineage_encoded_bytes": 134217729,
            "delete_origin": "none", "delete_writer": "",
            **BYTE_ACCOUNTING, **TERMINAL_ACCOUNTING,
        }
        save(path, refusal)
        self.assertEqual(parse_refusal(path.read_bytes(), toggle), refusal)
        writes = refusal["checked_writes_by_writer"]
        for changes in (
            {"lineage_encoded_bytes": 134217728},
            {"elapsed_ns": 28_800_000_000_001},
            {"site": "worker_not_finished"},
            {"writer": "observer"}, {"tiers": ["V7"]},
            {"checked_writes_by_writer": {k: writes[k] for k in WRITERS[:-1]}},
        ):
            with self.subTest(changes=changes):
                path.unlink()
                save(path, refusal | changes)
                with self.assertRaises(ValueError):
                    parse_refusal(path.read_bytes(), toggle)


    def test_refusal_requires_normalized_delete_provenance(self):
        toggle = "a" * 64
        refusal = {
            "schema": "b2-fallback-exact-refusal/3", "toggle_sha256": toggle,
            "pid": 7, "reason": "invalid_tier", "site": "untagged_overwrite",
            "writer": "external_calls", "tier": "V2", "tiers": ["V2"],
            "delete_origin": "unknown", "delete_writer": "pending",
            "elapsed_ns": 0, "lineage_encoded_bytes": None,
            **BYTE_ACCOUNTING, **TERMINAL_ACCOUNTING,
        }
        path = self.root / "refusal.json"
        save(path, refusal)
        self.assertEqual(parse_refusal(path.read_bytes(), toggle), refusal)
        base = {k: v for k, v in refusal.items() if k != "delete_origin"}
        for invalid in (
            base, refusal | {"schema": "b2-fallback-exact-refusal/2"},
            refusal | {"delete_origin": "future_origin"},
            refusal | {"delete_origin": "none"},
            refusal | {"delete_writer": ""},
            refusal | {"delete_writer": "custom_writer"},
            refusal | {"v2_reasserted_by_writer": dict.fromkeys(WRITERS, 0)
                       | {"relations": 1}},
        ):
            with self.subTest(invalid=invalid):
                path.unlink()
                save(path, invalid)
                with self.assertRaises(ValueError):
                    parse_refusal(path.read_bytes(), toggle)


if __name__ == "__main__":
    unittest.main()
