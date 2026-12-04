"""Bind the canonical clean-cold Product pair to the unchanged AC-84 export."""

import os
import runpy
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / 'item1'))
from capture import decode, need, pin, regular, rows, save, sha

SELECTION = '5fd39ec20ea1714c4daa5e7bdef065629f3f15e2609b8f7fd25d068c1664b821'
EXPORTER = '80db98896f17abde8dd51a257e20ffdaaca442390b858d1952726a77e00fcb84'
CUTS = ('accepted-inputs', 'raw-admission', 'publication')
W3 = 'receipts/U5/gortex-supported/PRODUCT'
FILES = {'selected.ndjson', 'verdict.json', 'SHA256SUMS'}
CAP = 512 << 10
COPY_DIR = Path("receipts/ac84")
TRANSFER = runpy.run_path(str(HERE / "postrun-transfer.py"))


def pair_identity(pair, run_id, producer_pins, producers):
    need(pair['schema'] == 'b2-product-clean-cold/2' and
         pair['run'] == run_id and pair['verdict'] == 'PASS' and pair['exit'] == 0 and
         set(pair['arms']) == {'PRODUCT', 'PRODUCT-1'}, 'wrong or unsuccessful pair')
    for arm, threshold in (('PRODUCT', 1048576), ('PRODUCT-1', 1)):
        receipt = pair['arms'][arm]
        actual = producers[arm]
        need(receipt['producer_sha256'] == producer_pins[arm] and receipt['exit'] == 0 and
             actual['schema'] == 'b2-product-producer/2' and
             actual['identity'] == pair['identity'] and actual['arm'] == arm and
             actual['status'] == 'CAPTURED' and actual['exit'] == 0 and
             actual['threshold'] == threshold, f'wrong or incomplete {arm} producer')
    need(producers['PRODUCT']['binary_sha256'] == producers['PRODUCT-1']['binary_sha256'],
         'cross-arm Product binary mismatch')
    identity = pair['identity']
    need((identity['corpus'], identity['scope'], identity['profile']) ==
         ('gortex', 'supported', 'full'), 'AC-84 requires D26 supported full')
    return identity

def check_bundle(root, identity, pins_sha):
    need({p.name for p in root.iterdir()} == FILES, 'wrong AC-84 copied files')
    size = sum(regular(root / n).stat().st_size for n in FILES)
    need(size <= CAP, 'AC-84 inclusive cap exceeded')
    expected = ''.join(f'{sha(root / n)}  {n}\n' for n in ('selected.ndjson', 'verdict.json'))
    need((root / 'SHA256SUMS').read_text() == expected, 'bad AC-84 guest export seal')
    actual = decode((root / 'verdict.json').read_bytes())
    need(actual['state'] == 'EXPORTED' and actual['exit_code'] == 0 and
         actual['identity'] == identity and actual['role'] == 'product' and
         actual['selection_sha256'] == SELECTION and actual['pins_sha256'] == pins_sha and
         actual['script_sha256'] == EXPORTER, 'foreign AC-84 exporter verdict')
    roster = decode(pin(HERE / 'final-selection.json', SELECTION).read_bytes())
    records = list(rows(root / 'selected.ndjson'))
    counts = dict(selected=len(records), found=0, absent=0, rows=0)
    for case, record in zip(roster['cases'], records, strict=True):
        need(all(record[k] == case[k] for k in ('id', 'cut', 'family', 'selector')),
             'AC-84 selected site differs from sealed roster')
        values = record['rows']
        need(isinstance(values, list) and record['row_count'] == len(values) and
             record['state'] == ('found' if values else 'checked-absence'),
             'AC-84 site state or row count differs')
        counts['found' if values else 'absent'] += 1
        counts['rows'] += len(values)
    need(actual['counts'] == counts and counts['selected'] == 30 and
         actual['selected_ndjson_bytes'] == (root / 'selected.ndjson').stat().st_size,
         'AC-84 denominators do not reconcile')
    return size


def export(run, run_id, pair_path, pair_sha, producer_pins, evidence_root, timeout):
    """Only called by an already verified and stopped-pair controller."""
    target = evidence_root / COPY_DIR
    TRANSFER['private_root'](evidence_root)
    TRANSFER['private_directory'](target.parent)
    need(not os.path.lexists(target), 'AC-84 target already exists')
    high_root = run / 'PRODUCT-owner'
    need(set(producer_pins) == {'PRODUCT', 'PRODUCT-1'}, 'need both Product producer pins')
    producers = {arm: decode(pin(run / f'{arm}-owner/producer.json', digest).read_bytes())
                 for arm, digest in producer_pins.items()}
    high = producers['PRODUCT']
    pair = decode(pin(pair_path, pair_sha).read_bytes())
    ctx = pair_identity(pair, run_id, producer_pins, producers)
    select = pin(HERE / 'final-selection.json', SELECTION)
    roster = decode(select.read_bytes())
    for key, value in (('manifest_sha256', ctx['manifest_sha256']),
                       ('corpus_commit', ctx['commit'])):
        need(roster[key] == value, f'foreign AC-84 {key}')
    exporter = pin(HERE / 'export-sites.py', EXPORTER)
    identity = {'head': ctx['head'], 'source_oid': ctx['head'], 'tree': ctx['tree'],
                'overlay_tree': ctx['overlay_tree'], 'run': pair['run'],
                'binary_sha256': high['binary_sha256'], 'recipe_sha256': ctx['recipe_sha256'],
                'verdict_sha256': pair_sha, 'profile': ctx['profile'], 'arm': high['arm'],
                'corpus': ctx['corpus'], 'scope': ctx['scope'], 'corpus_commit': ctx['commit'],
                'manifest_sha256': ctx['manifest_sha256']}
    with TemporaryDirectory(prefix='.ac84-', dir=run) as work:
        scratch = Path(work)
        (scratch / W3).mkdir(mode=0o700, parents=True)
        streams = {}
        for cut in CUTS:
            name = cut + '.ndjson'
            source = regular(high_root / 'streams' / name)
            recorded = high['streams'][name]
            need(source.stat().st_size == recorded['size'], 'AC-84 source size mismatch')
            path = f'{W3}/{name}'
            # No full-corpus duplicate. This is a private directory on the
            # same filesystem; the unchanged exporter hashes while reading.
            os.link(source, scratch / path, follow_symlinks=False)
            streams[cut] = dict(recorded, path=path)
        pins_path = scratch / 'pins.json'
        save(pins_path, dict(role='product', streams=streams, identity=identity))
        pins_sha = sha(pins_path)
        args = [sys.executable, '-I', '-B', str(exporter), '--root', str(scratch),
                '--pins', str(pins_path), '--pins-sha', pins_sha, '--selection', str(select),
                '--selection-sha', SELECTION, '--out', str(scratch / 'out')]
        subprocess.run(args, check=True, timeout=timeout, stdin=subprocess.DEVNULL)
        size = check_bundle(scratch / 'out', identity, pins_sha)
        need(not os.path.lexists(target), 'AC-84 target already exists')
        (scratch / 'out').rename(target)
    return {'copy_bytes': size, 'ac84_seal_sha256': sha(target / 'SHA256SUMS'),
            'identity': identity, 'pins_sha256': pins_sha}


def check_copy_spec(path, spec_sha):
    selected, _ = TRANSFER['read_spec'](pin(path, spec_sha))
    actual = {p for p in selected if p.startswith('receipts/ac84/')}
    need(actual == {(COPY_DIR / name).as_posix() for name in FILES},
         '128 MiB copy selection must include exactly the three AC-84 files')


def check_export_anchor(root, ac84):
    bundle = root / COPY_DIR
    checked = check_bundle(bundle, ac84['identity'], ac84['pins_sha256'])
    need(checked == ac84['copy_bytes'] and
         sha(bundle / 'SHA256SUMS') == ac84['ac84_seal_sha256'],
         'AC-84 copy differs from guest export anchor')


def prepare_transfer(root, spec, spec_sha, ac84):
    check_copy_spec(spec, spec_sha)
    check_export_anchor(root, ac84)
    TRANSFER['prepare'](root, spec)


def verify_copy(dest, spec, spec_sha, full_sha, subset_sha, copy_bytes, ac84):
    check_copy_spec(spec, spec_sha)
    check_export_anchor(dest, ac84)
    TRANSFER['verify'](dest, full_sha, subset_sha, spec, copy_bytes)

