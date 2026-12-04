"""D127 on raw, source-bound arm receipts, not a legacy verifier exit class."""

import runpy
from pathlib import Path
import sys

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / 'item1'))
from capture import decode, need, pin, rows

V = runpy.run_path(str(HERE / 'precedent/verify.py'))
COHORT = '302b30b5bd7a7fbf80d8b58f001a58811fc34d989cb3ae2854693fabec545497'


def safe_count(v):
    return type(v) is int and v >= 0


def match_samples(samples, pid):
    observed, gap = V['rss_window'](samples, pid)
    need(observed is not None, f'FR-47 missing or malformed samples: {gap}')
    need(not observed['errors'], 'FR-47 stage error on sample stream')
    need(all(row['rss_bytes'] <= row['hwm_bytes'] for row in samples),
         'FR-47 RSS exceeds process HWM')
    return observed, gap


def temporal_unproved(data):
    # A shape with no observed work can be noncredit; missing numeric charge
    # or inconsistent run counters cannot. Other cut-offs across stages are
    # not redefined here.
    keys = ('PeakAddChargeBytes', 'SpillRuns', 'SpillBytes', 'Moves',
            'Resolved', 'Wrappers', 'WrapperRounds')
    return (data.get('InputDecision') in ('no-dispatch', 'active') and
            all(type(data.get(k)) is int and data[k] == 0 for k in keys) and
            data.get('WrapperCapped') is False)


def tail_stage(spec, samples, results, flush, pid, threshold):
    tag = spec['tag']
    observed, gap = match_samples(samples, pid)
    budget = V['components'](spec, threshold)
    need(bool(budget) and all(type(v) is int and v > 0 for v in budget.values()),
         f'{tag}: missing enforced stage-limit binding')
    bound = sum(budget.values())
    need(observed['rss_increase_bytes'] <= bound, f'{tag}: sampled growth exceeds bound')
    result, = results
    need(type(result['spill_threshold']) is int and result['spill_threshold'] == threshold,
         f'{tag}: foreign spill selector')
    data = result['value']
    need(isinstance(data, dict), f'{tag}: malformed charged result')
    reasons = []
    if gap:
        need(gap == 'fixed-interval evidence gap', f'{tag}: malformed samples')
        reasons.append('sample-gap')
    evidence = None
    if spec['spill']:
        effective = V['stage_threshold'](tag, threshold)
        need(type(result['effective_spill_threshold_bytes']) is int and
             result['effective_spill_threshold_bytes'] == effective and
             safe_count(data.get('SpillBytes')), f'{tag}: wrong effective threshold or spill')
        if tag == 'RunRebuildTemporal' and temporal_unproved(data):
            reasons.append('unproved-no-work')
        else:
            diagnostic = V['spill_diagnostic'](tag, effective, data)
            if diagnostic:
                reasons.append(diagnostic)
            else:
                evidence = V['tail_evidence'](tag, effective, pid, data)
                need(evidence is not None, f'{tag}: no refusing limit on positive spill')
    else:
        need(V['positive_counter'](data), f'{tag}: no valid positive reducer evidence')
    if spec['overlay_only']:
        pending, = flush
        need(pending['pid'] == pid and pending['spill_threshold'] == threshold and
             safe_count(pending['before_bytes']) and safe_count(pending['after_bytes']) and
             pending['after_bytes'] >= pending['before_bytes'],
             f'{tag}: missing or inconsistent pending DB flush observation')
    return {'stage': tag, 'observed': observed, 'rss_budget_components': budget,
            'noncredit': reasons, 'positive_tail': None if reasons else evidence}


def stage_groups(raw):
    groups = {}
    for row in raw:
        need(isinstance(row['stage'], str) and row['stage'], 'missing stage tag')
        groups.setdefault(row['stage'], []).append(row)
    return groups


def verify_arm(owner, binding_path, binding_sha):
    producer = decode((owner / 'producer.json').read_bytes())
    need(producer['schema'] == 'b2-product-producer/2' and producer['status'] == 'CAPTURED',
         'not a successful bound Product capture')
    binding = decode(pin(binding_path, binding_sha).read_bytes())
    need(binding['traced_from'] == producer['identity']['head'] and
         producer['identity']['fr47_binding_sha256'] == binding_sha,
         'FR-47 source binding differs from producer')

    def raw(name):
        record = producer['streams'][name]
        return list(rows(pin(owner / 'streams' / name, record['sha256'])))

    worker, = raw('fr47-worker.ndjson')
    pid = worker['pid']
    threshold = producer['threshold']
    need(type(pid) is int and pid > 0 and worker['source_commit'] == binding['traced_from'] and
         worker['binding_sha256'] == binding_sha and worker['spill_threshold'] == threshold,
         'foreign FR-47 worker, source or selector')
    need(type(threshold) is int and threshold in V['THRESHOLDS'], 'unknown FR-47 selector')
    samples = stage_groups(raw('stage-samples.ndjson'))
    results = stage_groups(raw('stage-results.ndjson'))
    flush = stage_groups(raw('fr47-pending-flush.ndjson'))
    # The independently reviewed active stage inventory is part of the
    # overlay/source binding, not requested by the evidence under test.
    specs = {r['tag']: r for r in V['book']()[0] if r['tag']}
    required = binding['bound_stage_tags']
    need(required and len(set(required)) == len(required), 'invalid bound-stage inventory')
    output = []
    for tag in required:
        spec = specs[tag]
        output.append(tail_stage(spec, samples[tag], results[spec['spill'] or tag],
                                 flush.get(tag, []), pid, threshold))
    return {'state': 'CONTINUE', 'identity': producer['identity'], 'pid': pid,
            'threshold': threshold, 'source_binding_sha256': binding_sha, 'stages': output}


def positive_fixture(path, sha, producer, pid, kind, receiver_result=None):
    # The fixture is separately captured and pinned; no credit transfers to
    # a corpus nonpass. V3 and receiver positives need not occur in one run.
    doc = decode(pin(path, sha).read_bytes())
    selector = producer['threshold']
    raw = doc['option_a']
    need(doc['identity'] == producer['identity'] and raw['pid'] == pid and
         raw['selector_threshold_bytes'] == selector and
         raw['effective_stage_threshold_bytes'] == V['effective_thresholds'](selector),
         'foreign positive-control arm receipt')
    if kind == 'receiver':
        receipt = raw['receiver_mutation_sort']
        vals = (receipt['charged_input_bytes'], receipt['max_charged_sort_bytes'],
                receipt['physical_spill_bytes'])
        need(all(safe_count(v) for v in vals) and receipt['effective_threshold_bytes'] == 1 << 20 and
             (1 << 20) < vals[0] <= vals[1] and vals[2] > 0,
             'D103 receiver needs same-sort charged crossing and physical spill')
        expected = dict(zip(('MaxSpilledSortInputBytes', 'MaxChargedSortBytes',
                             'MaxSpilledSortPhysicalBytes'), vals))
        need(receiver_result is not None and all(receiver_result[k] == v for k, v in expected.items()),
             'receiver capture disagrees with reducer result')
        return V['tail_evidence']('RebuildCapabilities', 1 << 20, pid, receiver_result)
    need(kind == 'v3' and selector == 1, 'D104 requires an independent low-selector V3 fixture')
    page = raw['v3_candidate_page']
    caps = {'max_requests': 4096, 'max_request_wire_bytes': 2 << 20,
            'max_result_rows': 1 << 18, 'max_result_bytes': 128 << 20,
            'max_record_bytes': 16 << 20, 'max_logical_runs': 1024}
    need(all(safe_count(page[k]) and page[k] == value for k, value in caps.items()),
         'V3 refusing caps differ')
    keys = ('max_charged_page_bytes', 'max_page_result_rows', 'max_page_result_bytes',
            'logical_run_upper_bound_at_max', 'pages_above_threshold', 'pages')
    charged, rows_, size, logical, crossed, pages = [page[k] for k in keys]
    need(all(safe_count(page[k]) for k in keys) and page['threshold_mismatch'] is False and
         page['effective_threshold_bytes'] == page['observed_threshold_bytes'] == 286721 and
         0 < crossed <= pages and 0 < rows_ <= caps['max_result_rows'] and
         0 < size <= caps['max_result_bytes'] and charged == size + 48 * rows_ and
         charged > 286721 and logical == min(rows_, 2 * charged // 286721 + 1) and
         logical <= caps['max_logical_runs'] and type(page['physical_spill_bytes']) is int and
         page['physical_spill_bytes'] == 0,
         'D104 V3 crossing is not a bounded logical-only witness')
    return page

def cohort_keys(path):
    result = set()
    for row in rows(pin(path, COHORT)):
        key = tuple(row)
        need(len(key) == 5 and key[1] == 'references' and key not in result,
             'unexpected/duplicate U5 predeclared key')
        result.add(key)
    need(len(result) == 729, 'wrong U5 input count')
    return result


def no_refusal(roster, visited):
    expected = cohort_keys(roster)
    seen = set()
    for key, refused in visited:
        token = tuple(key)
        if token not in expected:
            continue
        need(token not in seen, 'duplicate U5 FnValue observation')
        need(refused is False, f'original FnValue refusal at {key}')
        seen.add(token)
    need(seen == expected, f'U5 FnValue input not reached: {len(expected - seen)} of 729')
    return {'visited': len(seen), 'refused': 0, 'cohort_sha256': COHORT}


def worker_rss(events, expected_worker):
    started = {}
    exited = {}
    for record in events:
        role, pid, parent = (record[k] for k in ('role', 'pid', 'owner_pid'))
        need(role in ('build', 'parse') and safe_count(pid) and pid > 0 and
             safe_count(parent) and parent > 0 and parent != pid, 'bad process identity')
        token = role, pid, parent
        event = record['event']
        if event == 'start':
            need(token not in started, 'repeated process start')
            started[token] = record
        else:
            need(event == 'exit' and token in started and token not in exited,
                 'missing or repeated process start/exit')
            need(safe_count(record['peak_rss_bytes']) and record['peak_rss_bytes'] > 0 and
                 type(record['exit_code']) is int, 'missing process exit RSS')
            exited[token] = record
    need(started.keys() == exited.keys(), 'process not reaped or RSS unavailable')
    build, = (row for key, row in exited.items() if key[0] == 'build')
    need(build['pid'] == expected_worker and build['exit_code'] == 0,
         'foreign or unsuccessful build exit')
    children = [row for key, row in exited.items() if key[0] == 'parse']
    need(all(row['owner_pid'] in (build['pid'], build['owner_pid']) for row in children),
         'foreign pending parse process')
    return {'worker_pid': build['pid'], 'worker_exited': True,
            'worker_peak_rss_bytes': build['peak_rss_bytes'], 'pending_child_count': len(children),
            'pending_child_peak_rss_bytes': max((r['peak_rss_bytes'] for r in children), default=0),
            'children': children}


def bound_observations(owner, producer_sha, cohort):
    producer = decode(pin(owner / 'producer.json', producer_sha).read_bytes())
    need(producer['schema'] == 'b2-product-producer/2' and producer['status'] == 'CAPTURED' and
         producer['exit'] == 0, 'not a successful Product producer')

    def stream(name):
        fact = producer['streams'][name]
        source = pin(owner / 'streams' / name, fact['sha256'])
        need(source.stat().st_size == fact['size'], f'producer length mismatch: {name}')
        return rows(source)

    hwm, = stream('worker-hwm.ndjson')
    need(safe_count(hwm['peak_rss_bytes']) and hwm['peak_rss_bytes'] > 0,
         'missing actual worker high-water mark')
    rss = worker_rss(stream('process-rss.ndjson'), hwm['pid'])
    rss['reaped_wait4_peak_rss_bytes'] = rss['worker_peak_rss_bytes']
    rss['worker_peak_rss_bytes'] = hwm['peak_rss_bytes']
    rss['build_rss_source'] = '/proc/self/status final VmHWM'
    rss['pending_rss_source'] = 'wait4 on separately tracked/reaped crashpool children'
    result = {'rss': rss, 'identity': producer['identity']}
    if (producer['identity']['corpus'], producer['identity']['scope']) == ('gortex', 'supported'):
        result['u5'] = no_refusal(cohort, stream('u5-fnvalue-visits.ndjson'))
    return result
