"""Native Python integration controls; use verify_in_ci.py for actual Go."""
from contextlib import redirect_stdout
import io
from pathlib import Path
import runpy
import tempfile
import sys
import unittest

HERE = Path(__file__).resolve().parent
B = runpy.run_path(str(HERE / "build_fixture.py"))
W = runpy.run_path(str(HERE / "light_wire.py"))
J = B["J"]


class JoinedFixtureTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(dir=HERE)
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.binary = self.root / "synthetic-codec"
        source = (HERE / "fake_codec.py").read_text()
        self.binary.write_text("#!" + sys.executable + "\n" +
                               source.split("\n", 1)[1])
        self.binary.chmod(0o700)
        self.binary_sha = B["sha"](self.binary.read_bytes())
        self.guest, self.seal = B["make"](self.root / "guest", emit_wire=W["emit"])
        self.scope = self.guest.parent / B["F"]["SCOPE"]
        self.out = self.root / "proof"

    def reseal(self):
        self.guest, self.seal = B["reseal"](self.guest.parent)

    def run_fixture(self):
        return J["_join"](self.guest, self.seal, self.out, self.binary,
                          self.binary_sha, fixture_only=True)

    def mutate_rows(self, arm, name, change):
        path = self.scope / arm / name
        rows = B["read"](path)
        change(rows)
        B["ndjson"](path, rows)

    def refusal(self, reason):
        with self.assertRaisesRegex((ValueError, OSError), reason):
            self.run_fixture()
        self.assertFalse((self.out / "summary.json").exists())

    def test_complete_no_copy_two_arms_and_retained_strict_stop(self):
        # Given an exact same-seal synthetic observation, when every Python
        # proof runs, then it returns all joined receipts without corpus credit.
        before = {p: B["sha"](p.read_bytes()) for p in
                  self.guest.parent.glob("**/*") if p.is_file()}
        for p in before:
            p.chmod(0o400)
        got = self.run_fixture()
        self.assertEqual(got["status"], "synthetic-joined-control")
        self.assertTrue(got["fixture_only"])
        self.assertTrue(got["strict_after_main_stop"])
        self.assertFalse(got["serving_credit"])
        self.assertFalse(got["readiness_credit"])
        self.assertEqual(got["c5"]["exit"], 0)
        self.assertEqual(got["four_sources"], dict.fromkeys(B["ARMS"], {
            "root_occurrences": 1, "constant_lookups": 0,
            "di_occurrences": 0, "non_di_provides_consumes": 0,
            "mount_facts": 0, "mount_rewrites": 0}))
        for arm in B["ARMS"]:
            checked = got["ordinary"][arm + "-after-main"]
            self.assertEqual(checked["status"], "STOP")
            self.assertEqual(checked["exit"], 1)
            self.assertEqual(len(checked["private_absence"]), 8)
            self.assertEqual(got["ordinary"][arm + "-publication"]["exit"], 0)
            self.assertEqual(got["d72_coverage"][arm]["scope_calls"], 6)
            self.assertEqual(got["serving"][arm]["spring"]["origins"], 11)
            for d in got["serving"][arm]["generated"]:
                self.assertEqual(Path(d["path"]).parent,
                                 self.out / "generated" / arm)
            self.assertTrue((self.out / "checks" / (arm + "-after-main") /
                             "strict-summary.json").is_file())
        after = {p: B["sha"](p.read_bytes()) for p in
                 self.guest.parent.glob("**/*") if p.is_file()}
        self.assertEqual(before, after)
        self.assertFalse(any(p.name.startswith("native.sqlite")
                             for p in self.out.glob("**/*")))
        with self.assertRaises(FileExistsError):
            self.run_fixture()

    def test_spring_input_matches_observer_json_order(self):
        fields = {
            "product-input.ndjson": ("admitted", "commit", "config", "corpus",
                                     "manifest_sha256", "request", "scope"),
            "product-complete.ndjson": ("complete", "owner_elapsed_ns", "stages"),
            "stage-results.ndjson": ("spill_threshold", "stage", "value"),
            "census.ndjson": ("admitted", "by_id", "by_path", "origins"),
        }
        for arm in B["ARMS"]:
            with self.subTest(arm=arm):
                target = self.scope / arm
                for name, order in fields.items():
                    row, = B["read"](target / name)
                    self.assertEqual(tuple(row), order, name)
                census, = B["read"](target / "census.ndjson")
                for name in ("by_id", "by_path", "origins"):
                    self.assertEqual(list(census[name]), sorted(census[name]))
                batch, = B["read"](target / "contract-batches.ndjson")
                self.assertEqual(tuple(batch[2]), ("meta_types", "node"))
                self.assertEqual(list(batch[2]["meta_types"][2]),
                                 sorted(batch[2]["meta_types"][2]))
                terminal = next(r for r in B["read"](target / "publication.ndjson")
                                if r[:2] == batch[:2])
                self.assertEqual(B["wire"](batch[2]["node"]), B["wire"](terminal[2]))

    def test_codec_failure_diagnostic_is_bounded(self):
        emit = runpy.run_path(str(HERE / "verify_in_ci.py"))["print_failed_codecs"]
        failed = self.out / "generated" / "PRODUCT"
        failed.mkdir(parents=True)
        (failed / "spring-exit.txt").write_text("1\n")
        (failed / "spring-stdout.log").write_bytes(
            b"X" * (32 * 1024) + b"\n" + b"old line\n" * 200
            + b"recent line\n" * 199 + b"deciding failure\n")
        (failed / "publication-exit.txt").write_text("0\n")
        (failed / "publication-stdout.log").write_bytes(b"unrelated success\n")
        output = io.StringIO()
        with redirect_stdout(output):
            emit(self.out)
        lines = output.getvalue().splitlines()
        self.assertIn("PRODUCT/spring-stdout.log: child exit 1", lines[0])
        self.assertEqual(lines[1:], ["recent line"] * 199 + ["deciding failure"])

    def test_authenticated_outer_sha_not_self_supplied(self):
        self.seal = "0" * 64
        self.refusal("wrong outer guest seal")

    def test_changed_source_after_authentication(self):
        with (self.scope / "PRODUCT/census.ndjson").open("ab") as f:
            f.write(b"changed")
        self.refusal("sealed input changed")

    def test_missing_source_even_when_other_arm_has_it(self):
        (self.scope / "PRODUCT/census.ndjson").unlink()
        self.reseal()
        self.refusal("missing required files")

    def test_alias_source_even_with_same_hash(self):
        source = self.scope / "PRODUCT/census.ndjson"
        target = self.root / "outside.ndjson"
        target.write_bytes(source.read_bytes())
        source.unlink()
        source.symlink_to(target)
        self.reseal()
        self.refusal("wrong input path")

    def test_foreign_coverage_not_scoped_parity(self):
        for arm in B["ARMS"]:
            self.mutate_rows(arm, "d72-coverage.ndjson",
                             lambda r: r[0]["all"].update(complete=True))
        self.reseal()
        self.refusal("incorrect coverage result")

    def test_d72_private_source_reopened_same_both_arms(self):
        for arm in B["ARMS"]:
            self.mutate_rows(arm, "holdout-early-sources.ndjson",
                lambda r: r.append(["constant-refresh", ".gitignore", {
                    "raw_records": [], "questions": [], "answers_as_records": []}]))
        self.reseal()
        self.refusal("missing checked Product early source inventory")

    def test_same_wrong_main_nonheld_value_refuses(self):
        def wrong(rows):
            for row in rows:
                if row[0:2] == ["N", B["FN"]]:
                    row[2]["name"] = "foreign"
        for arm in B["ARMS"]:
            self.mutate_rows(arm, "after-main.ndjson", wrong)
        self.reseal()
        self.refusal("strict after-main has an unbound discrepancy")

    def test_same_wrong_typed_c5_fails_even_native_logical_rows_match(self):
        def wrong(rows):
            rows[0][2][2]["type"] = ["string", "foreign"]
        for arm in B["ARMS"]:
            self.mutate_rows(arm, "publication-families.ndjson.gz", wrong)
        self.reseal()
        self.refusal("offline C5 STOP")

    def test_sqlite_targeted_copy_refuses_nonempty_wal(self):
        (self.scope / "ORACLE/native.sqlite-wal").write_bytes(b"uncheckpointed")
        self.reseal()
        self.refusal("nonempty WAL")

    def test_codec_execution_bound_to_authenticated_executable(self):
        self.binary_sha = "0" * 64
        self.refusal("untrusted codec executable")

    def test_no_output_inside_guest(self):
        self.out = self.guest.parent / "foreign-proof"
        self.refusal("proof output must be separate")
        self.assertFalse(self.out.exists())


if __name__ == "__main__":
    unittest.main(verbosity=2)
