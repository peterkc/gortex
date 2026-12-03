"""Tests for verify.py's pure checks (run: python3 -m unittest)."""

import hashlib
import io
import json
import unittest
import zipfile

import verify

HEAD = "a" * 40
INVENTORY_TEXT = "# probe\nsmall.txt\nsub/big.bin\n"
INVENTORY = ("small.txt", "sub/big.bin")
FILES = {"small.txt": b"hello\n", "sub/big.bin": bytes(range(256)) * 9000}


def sha(data):
    return hashlib.sha256(data).hexdigest()


def expected(**changes):
    base = verify.Expected(
        repository="peterkc/gortex", run_id=7, run_attempt=1,
        job_name="test (ubuntu-24.04-arm, group 0)",
        runner="ubuntu-24.04-arm", group=0, head=HEAD,
        inventory=INVENTORY,
        inventory_sha256=sha(INVENTORY_TEXT.encode()))
    return verify.dataclasses.replace(base, **changes)


def manifest_bytes(files=FILES, **changes):
    exp = expected()
    body = {
        "schema": verify.SCHEMA, "repository": exp.repository,
        "run_id": exp.run_id, "run_attempt": exp.run_attempt,
        "job": exp.job_name, "runner": exp.runner, "group": exp.group,
        "head_under_test": HEAD, "workflow_commit": "b" * 40,
        "ref": "refs/heads/ci/x", "inventory_path": "inv.txt",
        "inventory_sha256": exp.inventory_sha256,
        "files": [{"path": p, "size": len(d), "sha256": sha(d)}
                  for p, d in sorted(files.items())],
    }
    body.update(changes)
    return json.dumps(body, indent=2).encode()


def make_zip(manifest, files=FILES, extra=None):
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w") as z:
        z.writestr("MANIFEST.json", manifest)
        for path, data in files.items():
            z.writestr(f"files/{path}", data)
        for name, data in (extra or {}).items():
            z.writestr(name, data)
    return buf.getvalue()


def markers(zip_bytes, manifest, head=HEAD):
    return verify.Markers(artifact_id=99, artifact_digest=sha(zip_bytes),
                          manifest_sha256=sha(manifest), head=head)


def reasons(zip_bytes, mk=None, api_digest=None, exp=None,
            manifest=None):
    manifest = manifest or manifest_bytes()
    mk = mk or markers(zip_bytes, manifest)
    api = api_digest or "sha256:" + sha(zip_bytes)
    return verify.check_archive(zip_bytes, mk, api, exp or expected())


class CheckArchive(unittest.TestCase):
    def test_good_archive_verifies(self):
        m = manifest_bytes()
        self.assertEqual(reasons(make_zip(m), manifest=m), [])

    def test_truncated_zip_is_refused(self):
        m = manifest_bytes()
        good = make_zip(m)
        mk = markers(good, m)
        bad = good[:-100]
        got = verify.check_archive(bad, mk, "sha256:" + sha(good),
                                   expected())
        self.assertIn("zip sha256 differs from the API digest", got)
        self.assertIn("zip sha256 differs from the digest in the job log",
                      got)

    def test_swapped_zip_from_another_run_is_refused(self):
        other = manifest_bytes(run_id=8)
        z = make_zip(other)
        mk = markers(z, other)
        got = verify.check_archive(z, mk, "sha256:" + sha(z), expected())
        self.assertTrue(any("run_id" in r for r in got), got)

    def test_logged_manifest_sha_mismatch_is_refused(self):
        m = manifest_bytes()
        z = make_zip(m)
        mk = verify.dataclasses.replace(markers(z, m),
                                        manifest_sha256="0" * 64)
        self.assertIn("MANIFEST.json sha256 differs from the job log",
                      reasons(z, mk=mk, manifest=m))

    def test_extra_entry_is_refused(self):
        m = manifest_bytes()
        z = make_zip(m, extra={"files/extra.txt": b"x"})
        got = reasons(z, manifest=m)
        self.assertTrue(any("zip entries differ" in r for r in got), got)

    def test_missing_entry_is_refused(self):
        m = manifest_bytes()
        z = make_zip(m, files={"small.txt": FILES["small.txt"]})
        got = reasons(z, manifest=m)
        self.assertTrue(any("zip entries differ" in r for r in got), got)

    def test_changed_file_bytes_are_refused(self):
        m = manifest_bytes()
        changed = dict(FILES, **{"small.txt": b"HELLO\n"})
        z = make_zip(m, files=changed)
        got = reasons(z, manifest=m)
        self.assertIn("sha256 differs for small.txt", got)

    def test_wrong_head_in_log_is_refused(self):
        m = manifest_bytes()
        z = make_zip(m)
        mk = markers(z, m, head="c" * 40)
        self.assertIn("job log names a different head under test",
                      reasons(z, mk=mk, manifest=m))

    def test_other_inventory_is_refused(self):
        m = manifest_bytes()
        z = make_zip(m)
        got = reasons(z, manifest=m,
                      exp=expected(inventory_sha256="0" * 64))
        self.assertTrue(any("inventory_sha256" in r for r in got), got)

    def test_not_a_zip_is_refused(self):
        got = reasons(b"not a zip")
        self.assertTrue(any("zip cannot be read" in r for r in got), got)


class ParseMarkers(unittest.TestCase):
    LOG = ("\ufeff2026-12-03T01:00:00.1Z Current runner version\n"
           "2026-12-03T01:00:01.1Z \x1b[36;1mecho "
           "\"EVIDENCE_ARTIFACT_ID: $ARTIFACT_ID\"\x1b[0m\n"
           f"2026-12-03T01:00:02.1Z EVIDENCE_HEAD_UNDER_TEST: {HEAD}\n"
           f"2026-12-03T01:00:02.2Z EVIDENCE_MANIFEST_SHA256: {'1' * 64}\n"
           "2026-12-03T01:00:03.1Z EVIDENCE_ARTIFACT_ID: 12345\n"
           f"2026-12-03T01:00:03.2Z EVIDENCE_ARTIFACT_DIGEST: "
           f"sha256:{'2' * 64}\n")

    def test_reads_each_marker_once(self):
        got = verify.parse_markers(self.LOG)
        self.assertEqual(got, verify.Markers(12345, "2" * 64, "1" * 64,
                                             HEAD))

    def test_duplicate_marker_is_refused(self):
        log = self.LOG + "2026-12-03T01:00:04.1Z EVIDENCE_ARTIFACT_ID: 1\n"
        self.assertIsInstance(verify.parse_markers(log), str)

    def test_missing_marker_is_refused(self):
        log = "\n".join(line for line in self.LOG.splitlines()
                        if "ARTIFACT_DIGEST" not in line)
        self.assertIsInstance(verify.parse_markers(log), str)


class ParseInventory(unittest.TestCase):
    def test_sorted_paths(self):
        self.assertEqual(verify.parse_inventory("b\r\na/c # x\n\n"),
                         ("a/c", "b"))

    def test_rejections(self):
        for text in ["", "../x", "/abs", ".hidden", "a b", "a\na",
                     "a\na/b", "x/-y"]:
            with self.subTest(text=text):
                self.assertIsInstance(verify.parse_inventory(text), str)


if __name__ == "__main__":
    unittest.main()
