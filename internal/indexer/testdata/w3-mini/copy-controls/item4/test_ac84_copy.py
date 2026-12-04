"""Exercise the unchanged exporter and W3 transport with synthetic Product data."""
import contextlib
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
from ac84_copy import CAP, COPY_DIR, FILES, TRANSFER, check_bundle, export
from ac84_copy import prepare_transfer, verify_copy
from capture import decode, save, sha


def write_rows(path, values):
    path.write_text(''.join(json.dumps(row) + '\n' for row in values))


class CopyTests(unittest.TestCase):
    def setUp(self):
        tmp = TemporaryDirectory(dir=HERE)
        self.addCleanup(tmp.cleanup)
        self.addCleanup(os.umask, os.umask(0o077))
        self.root = Path(tmp.name)
        self.guest = self.root / 'guest'
        (self.guest / 'receipts').mkdir(parents=True, mode=0o700)
        (self.guest / 'operator').mkdir()
        self.run_root = self.root / 'run'
        self.run_root.mkdir()
        roster = decode((HERE / 'final-selection.json').read_bytes())
        self.ctx = {'head': '1' * 40, 'tree': '2' * 40, 'overlay_tree': '3' * 40,
                    'commit': roster['corpus_commit'], 'manifest_sha256': roster['manifest_sha256'],
                    'corpus': 'gortex', 'scope': 'supported', 'profile': 'full',
                    'recipe_sha256': '4' * 64}
        arm_pins = {}
        for arm, threshold in (('PRODUCT', 1048576), ('PRODUCT-1', 1)):
            owner = self.run_root / f'{arm}-owner'
            streams = owner / 'streams'
            streams.mkdir(parents=True)
            write_rows(streams / 'accepted-inputs.ndjson',
                       (['file', p, h] for p, h in roster['source_hashes'].items()))
            for cut in ('raw-admission', 'publication'):
                records = []
                for i, case in enumerate(roster['cases']):
                    if case['cut'] != cut or i % 6 == 0:
                        continue
                    name, kind, file, line = case['selector']
                    for occurrence in range(2):
                        key = [name, kind, 'synthetic-target', file, line]
                        value = dict(zip(('from', 'kind', 'to', 'file_path', 'line'), key))
                        value['meta'] = {'occurrence': occurrence}
                        records.append(['E', key, value])
                write_rows(streams / (cut + '.ndjson'), records)
            pins = {p.name: {'size': p.stat().st_size, 'sha256': sha(p)} for p in streams.iterdir()}
            receipt = owner / 'producer.json'
            save(receipt, dict(schema='b2-product-producer/2', identity=self.ctx,
                 status='CAPTURED', arm=arm, exit=0, threshold=threshold,
                 binary_sha256='5' * 64, streams=pins))
            arm_pins[arm] = sha(receipt)
        self.producers = arm_pins
        self.pair = self.guest / 'receipts/postrun/pair/verdict.json'
        self.pair.parent.mkdir(parents=True)
        self.pair_doc = dict(schema='b2-product-clean-cold/2', run='synthetic-run',
                             verdict='PASS', exit=0, identity=self.ctx,
                             arms={key: dict(exit=0, producer_sha256=digest)
                                   for key, digest in self.producers.items()})
        save(self.pair, self.pair_doc)
        self.pair_sha = sha(self.pair)
        self.target = self.guest / COPY_DIR

    def emit(self, run_id='synthetic-run', pair_sha=None):
        return export(self.run_root, run_id, self.pair, pair_sha or self.pair_sha,
                      self.producers, self.guest, 15)

    def make_copy_spec(self, members=FILES):
        producer = self.guest / TRANSFER['PRODUCER']
        producer.parent.mkdir(exist_ok=True)
        producer.touch(exist_ok=True)
        records = {p.relative_to(self.guest).as_posix(): sha(p)
                   for p in (self.pair, producer, *(self.target / f for f in FILES))}
        (self.guest / TRANSFER['FULL']).write_bytes(TRANSFER['render_manifest'](records))
        spec = self.root / 'copy.json'
        save(spec, {'proofs': [{'id': 'pair'}], 'copy': [TRANSFER['PRODUCER'],
                     *((COPY_DIR / n).as_posix() for n in sorted(members))]})
        return spec

    def test_green_unchanged_exporter_and_w3_copy_transport(self):
        ac84 = self.emit()
        self.assertEqual({p.name for p in self.target.iterdir()}, FILES)
        got = decode((self.target / 'verdict.json').read_bytes())
        self.assertEqual(got['counts'], dict(selected=30, found=25, absent=5, rows=50))
        self.assertEqual(ac84['copy_bytes'], sum(p.stat().st_size for p in self.target.iterdir()))
        spec = self.make_copy_spec()
        log = io.StringIO()
        with contextlib.redirect_stdout(log):
            prepare_transfer(self.guest, spec, sha(spec), ac84)
        _, full, subset, size = log.getvalue().split()
        dest = self.root / 'copied'
        shutil.copytree(self.guest / TRANSFER['STAGE'], dest)
        self.assertGreater(int(size), ac84['copy_bytes'])
        verify_copy(dest, spec, sha(spec), full, subset, int(size), ac84)
        self.assertTrue(dest.with_name('copied.postrun-verification.json').exists())
        self.assertEqual((dest / COPY_DIR / 'selected.ndjson').read_bytes(),
                         (self.target / 'selected.ndjson').read_bytes())

    def test_red_foreign_run_and_low_producer(self):
        with self.assertRaisesRegex(ValueError, 'unsuccessful pair'):
            self.emit('wrong-run')
        self.pair_doc['arms']['PRODUCT-1']['producer_sha256'] = '6' * 64
        self.pair.write_text(json.dumps(self.pair_doc))
        with self.assertRaisesRegex(ValueError, 'incomplete PRODUCT-1'):
            self.emit(pair_sha=sha(self.pair))
        self.assertFalse(self.target.exists())

    def test_red_source_sha_and_no_output(self):
        source = self.run_root / 'PRODUCT-owner/streams/raw-admission.ndjson'
        raw = source.read_bytes()
        self.assertIn(b'synthetic-target', raw)
        source.write_bytes(raw.replace(b'synthetic-target', b'corrupted-target'))
        self.assertEqual(source.stat().st_size, len(raw))
        with self.assertRaises(subprocess.CalledProcessError):
            self.emit()
        self.assertFalse(self.target.exists())
        self.assertEqual(source.stat().st_nlink, 1)

    def test_red_copy_spec_without_all_ac84_members(self):
        ac84 = self.emit()
        spec = self.make_copy_spec(FILES - {'selected.ndjson'})
        with self.assertRaisesRegex(ValueError, 'exactly the three AC-84 files'):
            prepare_transfer(self.guest, spec, sha(spec), ac84)
        self.assertFalse((self.guest / TRANSFER['STAGE']).exists())

    def test_red_foreign_export_anchor_never_stages_copy(self):
        ac84 = self.emit()
        spec = self.make_copy_spec()
        with self.assertRaisesRegex(ValueError, 'guest export anchor'):
            prepare_transfer(self.guest, spec, sha(spec),
                             dict(ac84, ac84_seal_sha256='0' * 64))
        self.assertFalse((self.guest / TRANSFER['STAGE']).exists())

    def test_total_budget_charges_ac84_and_manifests_together(self):
        ac84 = self.emit()
        spec = self.make_copy_spec()
        # Reduce the existing transport allowance to the three-file bundle
        # size. AC-84 alone fits, but the total copy cannot.
        settings = TRANSFER['prepare'].__globals__
        original = settings['MAX_BYTES']
        settings['MAX_BYTES'] = ac84['copy_bytes']
        try:
            with self.assertRaisesRegex(ValueError, 'logical copy byte limit'):
                prepare_transfer(self.guest, spec, sha(spec), ac84)
        finally:
            settings['MAX_BYTES'] = original
        self.assertFalse((self.guest / TRANSFER['STAGE']).exists())

    def test_cap_exact_and_one_byte_over(self):
        ac84 = self.emit()
        verdict = self.target / 'verdict.json'
        seal = self.target / 'SHA256SUMS'
        size = ac84['copy_bytes']
        with verdict.open('ab') as stream:
            stream.write(b' ' * (CAP - size))
        seal.write_text(''.join(f'{sha(self.target / n)}  {n}\n'
                                for n in ('selected.ndjson', 'verdict.json')))
        self.assertEqual(check_bundle(self.target, ac84['identity'], ac84['pins_sha256']), CAP)
        with verdict.open('ab') as stream:
            stream.write(b' ')
        with self.assertRaisesRegex(ValueError, 'inclusive cap exceeded'):
            check_bundle(self.target, ac84['identity'], ac84['pins_sha256'])


if __name__ == '__main__':
    unittest.main(verbosity=2)
