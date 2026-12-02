"""Existing standalone C5 synthetic status examples."""
from copy import deepcopy
import json

MAP = "map[string]interface {}"

def ndjson(path, rows):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text("".join(json.dumps(r) + "\n" for r in rows))

def status_controls(path):
    # Same pinned codec examples as c5/smoke.py, written as scratch fixtures.
    status = {
        'missing': {'keeper': 'missing'},
        'empty': {'keeper': 'empty', 'status_codes': []},
        'strings': {'keeper': 'strings', 'status_codes': ['201', '204']},
        'integer_top': {'keeper': 'integer_top', 'status_codes': [201, 204]},
        'integer_nested': {'keeper': 'top', 'contract_meta': {'keeper': 'nested', 'status_codes': [201, 204]}},
        'wrong': {'keeper': 'wrong', 'status_codes': '201'},
    }
    raw = {
        'missing': 'AAEBBmtlZXBlcgIHbWlzc2luZw==',
        'empty': 'AAECBmtlZXBlcgIFZW1wdHkMc3RhdHVzX2NvZGVzBwA=',
        'strings': 'AAECBmtlZXBlcgIHc3RyaW5ncwxzdGF0dXNfY29kZXMHAgMyMDEDMjA0',
        'integer_top': 'eyJrZWVwZXIiOiJpbnRlZ2VyX3RvcCIsInN0YXR1c19jb2RlcyI6WzIwMSwyMDRdfQ==',
        'integer_nested': 'eyJjb250cmFjdF9tZXRhIjp7ImtlZXBlciI6Im5lc3RlZCIsInN0YXR1c19jb2RlcyI6WzIwMSwyMDRdfSwia2VlcGVyIjoidG9wIn0=',
        'wrong': 'AAECBmtlZXBlcgIFd3JvbmcMc3RhdHVzX2NvZGVzAgMyMDE=',
    }
    native_rows, edge_rows, node_tags = [], [], []

    def typed(meta):
        return [MAP, False, {k: typed(v) if isinstance(v, dict) else [
            'string' if isinstance(v, str) else '[]int' if v and type(v[0]) is int else '[]string', v]
            for k, v in meta.items()}]

    def status_tag(action, key, meta):
        paths = [((), meta)]
        if 'contract_meta' in meta:
            paths.append((('contract_meta',), meta['contract_meta']))
        for path, fields in paths:
            t, v = typed(fields)[2].get('status_codes', ['<nil>', None])
            node_tags.append([action, key, dict(field='status_codes', exists=t != '<nil>', go_type=t, value=v,
                                                **({'container_path': list(path)} if path else {}))])

    for case, meta in status.items():
        after = deepcopy(meta)
        if case == 'integer_nested':
            after['contract_meta']['status_codes'] = []
        for kind in ('contract', 'function'):
            id_ = f'status.go::{case}::{kind}'
            n = dict(id=id_, kind=kind, name=case, meta=meta)
            native_rows.extend([['before-write', id_, n], ['sqlite-meta-blob', id_, raw[case]]])
            status_tag('before-write', id_, meta)
            if case == 'integer_top':
                native_rows.append(['sqlite-read-error', id_, 'scan node by id: unexpected EOF'])
            else:
                native_rows.append(['sqlite-decoded', id_, dict(n, meta=after)])
                status_tag('sqlite-decoded', id_, after)
        key = ['status.go::owner', 'provides', f'status.go::{case}::contract', 'status.go', 1]
        edge_rows.extend([['before-write', key, typed(meta)], ['sqlite-meta-blob', key, raw[case]]])
        edge_rows.append(['sqlite-read-error', key, 'unexpected EOF'] if case == 'integer_top'
                         else ['sqlite-decoded', key, typed(after)])

    ndjson(path / "native-status-control.ndjson", native_rows)
    ndjson(path / "c5-edge-status-control.ndjson", edge_rows)
    ndjson(path / "native-typed-status.ndjson", node_tags)
