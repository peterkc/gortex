"""Rule-3 negative cases for the unchanged item-4 adapter."""
import json
from pathlib import Path
import sys
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / "item4"))
import test_ac84_copy as baseline
from ac84_copy import check_bundle
from capture import decode, sha


class GuardTests(unittest.TestCase):
    def setUp(self):
        # Reuse the sealed tests' data shape. Keep all fixture writes in the delta.
        with patch.object(baseline, "TemporaryDirectory",
                          side_effect=lambda **_: TemporaryDirectory(dir=HERE)):
            baseline.CopyTests.setUp(self)

    emit = baseline.CopyTests.emit

    def write_pair(self):
        self.pair.write_text(json.dumps(self.pair_doc))
        self.pair_sha = sha(self.pair)

    def change_producer(self, arm, **fields):
        path = self.run_root / f"{arm}-owner/producer.json"
        doc = decode(path.read_bytes())
        path.write_text(json.dumps(dict(doc, **fields)))
        self.producers[arm] = sha(path)
        self.pair_doc["arms"][arm]["producer_sha256"] = self.producers[arm]
        self.write_pair()

    def check_export_refuses(self, reason):
        with self.assertRaisesRegex(ValueError, reason):
            self.emit()
        self.assertFalse(self.target.exists())

    def check_bundle_refuses(self, anchor, reason):
        # Re-seal the modified member so a bad member SHA cannot satisfy RED.
        (self.target / "SHA256SUMS").write_text("".join(
            f"{sha(self.target / name)}  {name}\n"
            for name in ("selected.ndjson", "verdict.json")))
        with self.assertRaisesRegex(ValueError, reason):
            check_bundle(self.target, anchor["identity"], anchor["pins_sha256"])

    def test_red_pair_verdict_must_be_pass(self):
        self.pair_doc["verdict"] = "STOP"
        self.write_pair()
        self.check_export_refuses("unsuccessful pair")

    def test_red_each_producer_threshold(self):
        for arm, valid, invalid in (("PRODUCT", 1048576, 1), ("PRODUCT-1", 1, 1048576)):
            with self.subTest(arm=arm):
                self.change_producer(arm, threshold=invalid)
                self.check_export_refuses(f"incomplete {arm} producer")
                self.change_producer(arm, threshold=valid)

    def test_red_cross_arm_binary(self):
        self.change_producer("PRODUCT-1", binary_sha256="6" * 64)
        self.check_export_refuses("cross-arm Product binary mismatch")

    def set_identity(self, identity):
        self.pair_doc["identity"] = identity
        for arm in ("PRODUCT", "PRODUCT-1"):
            self.change_producer(arm, identity=identity)

    def test_red_d26_supported_full_only(self):
        for field, invalid in (("corpus", "gh-stack"), ("scope", "mixed"), ("profile", "default")):
            with self.subTest(field=field):
                self.set_identity(dict(self.ctx, **{field: invalid}))
                self.check_export_refuses("requires D26 supported full")

    def test_red_roster_manifest_and_corpus_commit(self):
        for key, value, reason in (("manifest_sha256", "6" * 64, "manifest_sha256"),
                                   ("commit", "9" * 40, "corpus_commit")):
            with self.subTest(field=key):
                self.set_identity(dict(self.ctx, **{key: value}))
                self.check_export_refuses(f"foreign AC-84 {reason}")

    def test_red_roster_site(self):
        anchor = self.emit()
        path = self.target / "selected.ndjson"
        records = [decode(line) for line in path.read_bytes().splitlines()]
        self.assertNotEqual(records[0]["selector"], records[1]["selector"])
        records[0]["selector"] = records[1]["selector"]
        baseline.write_rows(path, records)
        # Correct count and byte size so only site custody fails.
        verdict = self.target / "verdict.json"
        doc = decode(verdict.read_bytes())
        doc["selected_ndjson_bytes"] = path.stat().st_size
        verdict.write_text(json.dumps(doc))
        self.check_bundle_refuses(anchor, "selected site differs from sealed roster")

    def test_red_counts_reconcile(self):
        anchor = self.emit()
        verdict = self.target / "verdict.json"
        doc = decode(verdict.read_bytes())
        doc["counts"]["rows"] += 1
        verdict.write_text(json.dumps(doc))
        self.check_bundle_refuses(anchor, "denominators do not reconcile")

    def test_red_exporter_identity_and_role(self):
        anchor = self.emit()
        verdict = self.target / "verdict.json"
        original = decode(verdict.read_bytes())
        for field, invalid in (("identity", dict(original["identity"], run="wrong-run")),
                               ("role", "native")):
            with self.subTest(field=field):
                verdict.write_text(json.dumps(dict(original, **{field: invalid})))
                self.check_bundle_refuses(anchor, "foreign AC-84 exporter verdict")

    def test_red_source_size(self):
        source = self.run_root / "PRODUCT-owner/streams/raw-admission.ndjson"
        with source.open("ab") as stream:
            stream.write(b"\n")
        self.check_export_refuses("AC-84 source size mismatch")
        self.assertEqual(source.stat().st_nlink, 1)


if __name__ == "__main__":
    unittest.main(verbosity=2)
