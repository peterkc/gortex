"""Tests for verify.py's pure checks (run: python3 -m unittest)."""

import dataclasses
import hashlib
import io
import json
import unittest
import zipfile

import verify

HEAD = "a" * 40
RUN_SHA = "b" * 40
BLOB = "c" * 40
INVENTORY_TEXT = b"# probe\nsmall.txt\nsub/big.bin\n"
INVENTORY = ("small.txt", "sub/big.bin")
FILES = {"small.txt": b"hello\n", "sub/big.bin": bytes(range(256)) * 9000}


def sha(data):
    return hashlib.sha256(data).hexdigest()


def expected(**changes):
    base = verify.Expected(
        repository="peterkc/gortex", run_id=7, run_attempt=1,
        job_name="test (ubuntu-24.04-arm, group 0)",
        runner="ubuntu-24.04-arm", group=0, head=HEAD,
        workflow_commit=RUN_SHA, inventory=INVENTORY,
        inventory_sha256=sha(INVENTORY_TEXT))
    return dataclasses.replace(base, **changes)


def manifest_body(files=FILES, **changes):
    exp = expected()
    body = {
        "schema": verify.SCHEMA, "repository": exp.repository,
        "run_id": exp.run_id, "run_attempt": exp.run_attempt,
        "job": exp.job_name, "runner": exp.runner, "group": exp.group,
        "head_under_test": HEAD, "workflow_commit": RUN_SHA,
        "ref": "refs/heads/ci/x", "inventory_path": "inv.txt",
        "inventory_sha256": exp.inventory_sha256,
        "files": [{"path": p, "size": len(d), "sha256": sha(d)}
                  for p, d in sorted(files.items())],
    }
    body.update(changes)
    return body


def manifest_bytes(files=FILES, **changes):
    return json.dumps(manifest_body(files, **changes), indent=2).encode()


def make_zip(manifest, files=FILES, extra=()):
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w", zipfile.ZIP_DEFLATED) as z:
        z.writestr("MANIFEST.json", manifest)
        for path, data in files.items():
            z.writestr(f"files/{path}", data)
        for name, data in extra:
            z.writestr(name, data)
    return buf.getvalue()


def markers(zip_bytes, manifest, head=HEAD):
    return verify.Markers(artifact_id=99, artifact_digest=sha(zip_bytes),
                          manifest_sha256=sha(manifest), head=head)


def reasons(zip_bytes, mk=None, api_digest=None, exp=None, manifest=None):
    manifest = manifest or manifest_bytes()
    mk = mk or markers(zip_bytes, manifest)
    api = api_digest or "sha256:" + sha(zip_bytes)
    return verify.check_archive(zip_bytes, mk, api, exp or expected())


def any_has(got, text):
    return any(text in r for r in got)


class CheckArchive(unittest.TestCase):
    def test_good_archive_verifies(self):
        m = manifest_bytes()
        self.assertEqual(reasons(make_zip(m), manifest=m), [])

    def test_truncated_zip_is_refused(self):
        m = manifest_bytes()
        good = make_zip(m)
        mk = markers(good, m)
        got = verify.check_archive(good[:-100], mk, "sha256:" + sha(good),
                                   expected())
        self.assertIn("zip sha256 differs from the API digest", got)
        self.assertIn("zip sha256 differs from the digest in the job log",
                      got)

    def test_each_identity_field_is_checked(self):
        fields = {"schema": "x", "repository": "o/r", "run_id": 8,
                  "run_attempt": 2, "job": "test (x, group 0)",
                  "runner": "x", "group": 1, "head_under_test": "d" * 40,
                  "workflow_commit": "e" * 40, "inventory_sha256": "0" * 64}
        for key, value in fields.items():
            with self.subTest(key=key):
                m = manifest_bytes(**{key: value})
                got = reasons(make_zip(m), manifest=m)
                self.assertTrue(any_has(got, f"manifest {key} "), got)

    def test_logged_manifest_sha_mismatch_is_refused(self):
        m = manifest_bytes()
        z = make_zip(m)
        mk = dataclasses.replace(markers(z, m), manifest_sha256="0" * 64)
        self.assertIn("MANIFEST.json sha256 differs from the job log",
                      reasons(z, mk=mk, manifest=m))

    def test_extra_entry_is_refused(self):
        m = manifest_bytes()
        z = make_zip(m, extra=[("files/extra.txt", b"x")])
        self.assertTrue(any_has(reasons(z, manifest=m),
                                "zip entries differ"))

    def test_missing_entry_is_refused(self):
        m = manifest_bytes()
        z = make_zip(m, files={"small.txt": FILES["small.txt"]})
        self.assertTrue(any_has(reasons(z, manifest=m),
                                "zip entries differ"))

    def test_duplicate_name_is_refused(self):
        m = manifest_bytes()
        z = make_zip(m, extra=[("files/small.txt", b"other\n")])
        self.assertIn("zip holds a name twice", reasons(z, manifest=m))

    def test_manifest_not_an_object_is_refused(self):
        m = b"[1, 2]"
        self.assertIn("MANIFEST.json is not an object",
                      reasons(make_zip(m), manifest=m))

    def test_manifest_not_json_is_refused(self):
        m = b"{not json"
        self.assertTrue(any_has(reasons(make_zip(m), manifest=m),
                                "zip cannot be read"))

    def test_manifest_file_list_must_equal_inventory(self):
        body = manifest_body()
        body["files"] = body["files"][:1]
        m = json.dumps(body).encode()
        self.assertIn("manifest file list differs from the inventory",
                      reasons(make_zip(m), manifest=m))

    def test_size_is_checked_before_bytes(self):
        body = manifest_body()
        body["files"][0]["size"] += 1
        m = json.dumps(body).encode()
        got = reasons(make_zip(m), manifest=m)
        self.assertIn("size differs for small.txt", got)
        self.assertFalse(any_has(got, "sha256 differs for small.txt"))

    def test_changed_file_bytes_are_refused(self):
        m = manifest_bytes()
        z = make_zip(m, files=dict(FILES, **{"small.txt": b"HELLO\n"}))
        self.assertIn("sha256 differs for small.txt", reasons(z, manifest=m))

    def test_wrong_head_in_log_is_refused(self):
        m = manifest_bytes()
        z = make_zip(m)
        self.assertIn("job log names a different head under test",
                      reasons(z, mk=markers(z, m, head="d" * 40),
                              manifest=m))

    def test_not_a_zip_is_refused(self):
        self.assertTrue(any_has(reasons(b"not a zip"), "zip cannot be read"))

    def test_corrupt_entry_is_a_refusal_not_a_crash(self):
        m = manifest_bytes()
        z = bytearray(make_zip(m))
        at = bytes(z).find(b"files/sub/big.bin") + len("files/sub/big.bin")
        z[at + 5:at + 40] = b"\xff" * 35
        self.assertNotEqual(reasons(bytes(z), manifest=m), [])


def log(check=None, record=None, before=()):
    check = [f"EVIDENCE_HEAD_UNDER_TEST: {HEAD}",
             f"EVIDENCE_MANIFEST_SHA256: {'1' * 64}"] if check is None \
        else check
    record = ["EVIDENCE_ARTIFACT_ID: 12345",
              f"EVIDENCE_ARTIFACT_DIGEST: sha256:{'2' * 64}"] \
        if record is None else record
    lines = ["\ufeffCurrent runner version", *before,
             f"##[group]Run {verify.CHECK_STEP}",
             '\x1b[36;1mecho "EVIDENCE_HEAD_UNDER_TEST: $X"\x1b[0m',
             "##[endgroup]", *check,
             "##[group]Run actions/upload-artifact@cf43",
             f"##[group]Run {verify.RECORD_STEP}", "##[endgroup]", *record,
             "Post job cleanup."]
    return "\n".join(f"2026-12-03T01:00:00.{i}Z {line}"
                     for i, line in enumerate(lines))


class ParseMarkers(unittest.TestCase):
    def test_reads_each_marker_once(self):
        self.assertEqual(verify.parse_markers(log()),
                         verify.Markers(12345, "2" * 64, "1" * 64, HEAD))

    def test_duplicate_marker_is_refused(self):
        bad = log(record=["EVIDENCE_ARTIFACT_ID: 1",
                          "EVIDENCE_ARTIFACT_ID: 2",
                          f"EVIDENCE_ARTIFACT_DIGEST: {'2' * 64}"])
        self.assertIsInstance(verify.parse_markers(bad), str)

    def test_missing_marker_is_refused(self):
        bad = log(record=["EVIDENCE_ARTIFACT_ID: 1"])
        self.assertIsInstance(verify.parse_markers(bad), str)

    def test_malformed_and_masked_values_are_refused(self):
        for value in ["***", "12x", ""]:
            with self.subTest(value=value):
                bad = log(record=[f"EVIDENCE_ARTIFACT_ID: {value}",
                                  f"EVIDENCE_ARTIFACT_DIGEST: {'2' * 64}"])
                self.assertIsInstance(verify.parse_markers(bad), str)

    def test_masked_marker_names_are_refused(self):
        bad = log(check=[f"***: {HEAD}", f"***: {'1' * 64}"])
        self.assertIsInstance(verify.parse_markers(bad), str)

    def test_markers_outside_the_steps_are_ignored(self):
        fake = [f"EVIDENCE_HEAD_UNDER_TEST: {'d' * 40}",
                f"EVIDENCE_MANIFEST_SHA256: {'9' * 64}"]
        got = verify.parse_markers(log(before=fake))
        self.assertEqual(got.head, HEAD)

    def test_forged_step_header_in_test_output_is_not_used(self):
        forged = [f"##[group]Run {verify.CHECK_STEP}",
                  f"EVIDENCE_HEAD_UNDER_TEST: {'d' * 40}",
                  f"EVIDENCE_MANIFEST_SHA256: {'9' * 64}"]
        got = verify.parse_markers(log(before=forged))
        self.assertEqual(got.head, HEAD)


def job(conclusion="success", test="success"):
    return {"id": 5, "name": "test (ubuntu-24.04-arm, group 0)",
            "conclusion": conclusion,
            "steps": [{"name": "go test", "conclusion": test}]}


ART = {"id": 12345, "name": "evidence-a1-ubuntu-24.04-arm-g0",
       "expired": False}
MK = verify.Markers(12345, "2" * 64, "1" * 64, HEAD)


class CheckJob(unittest.TestCase):
    def call(self, j=None, arts=(ART,), mk=MK, allow=False):
        return verify.check_job(j or job(), arts, ART["name"], mk,
                                allow_failed_test=allow)

    def test_success_job_passes(self):
        self.assertEqual(self.call(), ([], ART))

    def test_failed_job_or_test_is_refused_without_flag(self):
        for j in [job("failure", "failure"), job("success", "failure"),
                  job("cancelled", "success")]:
            with self.subTest(j=j):
                got, _ = self.call(j)
                self.assertNotEqual(got, [])
                got, _ = self.call(j, allow=True)
                self.assertEqual(got, [])

    def test_artifact_count_must_be_one(self):
        for arts in [(), (ART, ART)]:
            with self.subTest(n=len(arts)):
                got, art = self.call(arts=arts)
                self.assertIsNone(art)
                self.assertTrue(any_has(got, "artifacts named"))

    def test_expired_artifact_is_refused(self):
        got, art = self.call(arts=(dict(ART, expired=True),))
        self.assertIn("artifact expired", got)
        self.assertIsNone(art)

    def test_logged_artifact_id_must_match(self):
        got, _ = self.call(mk=dataclasses.replace(MK, artifact_id=1))
        self.assertIn("artifact ID differs from the job log", got)

    def test_marker_problem_is_a_reason(self):
        got, _ = self.call(mk="EVIDENCE_ARTIFACT_ID appears 0 times")
        self.assertIn("EVIDENCE_ARTIFACT_ID appears 0 times", got)


def run(**changes):
    base = verify.RunFacts(7, 1, verify.WORKFLOW, RUN_SHA, (HEAD,), BLOB)
    return dataclasses.replace(base, **changes)


class CheckRun(unittest.TestCase):
    def test_reviewed_run_passes(self):
        self.assertEqual(verify.check_run(run(), HEAD, BLOB), [])

    def test_each_run_guard(self):
        for change in [{"path": ".github/workflows/other.yml"},
                       {"parents": ("d" * 40,)},
                       {"parents": (HEAD, "d" * 40)},
                       {"workflow_blob": "d" * 40},
                       {"workflow_blob": None}]:
            with self.subTest(change=change):
                self.assertNotEqual(
                    verify.check_run(run(**change), HEAD, BLOB), [])


class Verdict(unittest.TestCase):
    def test_no_job_is_refused(self):
        self.assertEqual(verify.verdict([]), "refused")

    def test_any_refusal_wins(self):
        self.assertEqual(verify.verdict([{"verdict": "verified"},
                                         {"verdict": "refused"}]),
                         "refused")

    def test_failed_test_is_named(self):
        got = verify.verdict([{"verdict": "verified"},
                              {"verdict": "verified-with-failed-test"}])
        self.assertEqual(got, "verified-with-failed-test")


class ParseInventory(unittest.TestCase):
    def test_sorted_paths(self):
        self.assertEqual(verify.parse_inventory(b"b\r\na/c # x\n\n"),
                         ("a/c", "b"))

    def test_rejections(self):
        too_many = "\n".join(f"f{i}" for i in range(1001)).encode()
        for data in [b"", b"../x", b"/abs", b".hidden", b"a b", b"a\na",
                     b"a\na/b", b"x/-y", b"\xff", too_many]:
            with self.subTest(data=data[:20]):
                self.assertIsInstance(verify.parse_inventory(data), str)

    def test_thousand_paths_are_allowed(self):
        data = "\n".join(f"f{i}" for i in range(1000)).encode()
        self.assertIsInstance(verify.parse_inventory(data), tuple)


if __name__ == "__main__":
    unittest.main()
