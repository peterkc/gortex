'''Compare W3 AC-69 evidence. Missing, malformed or unclassified evidence is STOP.'''
import argparse
import base64
from collections import Counter, defaultdict
from contextlib import closing
from decimal import Decimal
import gzip
import hashlib
import json
import runpy
from pathlib import Path
import sqlite3


MAP = 'map[string]interface {}'
SEQ = {'[]interface {}', '[]map[string]interface {}'}
QUERIES = {'main', 'OverlayFile', 'GET', 'POST', 'http'}
OWNER = {'provides', 'consumes', 'handles_route'}
CONTROL = [
    'TestRebuildContractFactsNativeParity',
    'TestRebuildContractTransformedHandlerPrecomputation',
    'TestRebuildContractReceiptRefusesMissingOrMismatchedAcceptedBytes',
    'TestRebuildEarlyContractReceiptRefusals',
    'TestRebuildEndpointConstantCandidateLimit',
    'TestRebuildProviderBodyCheckedReplay',
    'TestRebuildContractProducerNativeSeal',
    'TestRebuildContractFactsNoHiddenFallback',
]
MISSING = object()


def unique_pairs(items):
    result = {}
    for k, value in items:
        if k in result:
            raise ValueError(f'duplicate JSON key: {k}')
        result[k] = value
    return result


def read_json(text):
    def invalid(value):
        raise ValueError(f'unsupported JSON number: {value}')
    return json.loads(text, object_pairs_hook=unique_pairs, parse_float=Decimal, parse_constant=invalid)


def rows(path):
    op = gzip.open if path.suffix == '.gz' else open
    with op(path, 'rt', encoding='utf-8') as f:
        for line, text in enumerate(f, 1):
            try:
                yield read_json(text)
            except ValueError as e:
                raise ValueError(f'{path.name}:{line}: {e}') from e


def triple(path):
    for row in rows(path):
        if not isinstance(row, list) or len(row) != 3 or not isinstance(row[0], str):
            raise ValueError(f'malformed triple in {path.name}')
        family, key, value = row
        yield family, tuple(key) if isinstance(key, list) else key, value


def put(dst, key, value):
    if key in dst:
        raise ValueError(f'duplicate evidence key: {key!r}')
    dst[key] = value


def same(x, y, proved=None, path=()):
    if proved and path in proved and same((x, y), proved[path]):
        return True
    # Python treats True, 1, and Decimal('1.0') as equal. Do not do that.
    if type(x) is not type(y):
        return False
    if isinstance(x, dict):
        return x.keys() == y.keys() and all(same(x[k], y[k], proved, path + (k,)) for k in x)
    if isinstance(x, (tuple, list)):
        return len(x) == len(y) and all(same(a, b, proved, path + (i,)) for i, (a, b) in enumerate(zip(x, y)))
    return x == y


def jsonable(value):
    if value is MISSING:
        return {'missing': True}
    if isinstance(value, Decimal):
        return {'json_decimal': str(value)}
    if isinstance(value, dict):
        return {k: jsonable(v) for k, v in value.items()}
    if isinstance(value, (list, tuple)):
        return [jsonable(v) for v in value]
    return value


class Report:
    def __init__(self, f):
        self.f = f
        self.diffs = Counter()
        self.checked = Counter()
        self.classified = Counter()

    def check(self, label, key, native, product, *, proved=None):
        self.checked[label] += 1
        if not same(native, product, proved):
            self.emit(label, key, native, product, stop=True)

    def emit(self, label, key, native, product, *, stop):
        if stop:
            self.diffs[label] += 1
        else:
            self.classified[label] += 1
        self.f.write(json.dumps(jsonable([label, key, native, product]), sort_keys=True) + '\n')

    def compare(self, label, native, product):
        for key in sorted(native.keys() | product.keys(), key=repr):
            self.check(label, key, native.get(key, MISSING), product.get(key, MISSING))


def require(ok, message):
    if not ok:
        raise ValueError(message)


def connect(path):
    return sqlite3.connect(path.resolve(strict=True).as_uri() + '?mode=ro')


def typed_fields(typed):
    require(isinstance(typed, list) and typed and typed[0] == MAP and len(typed) == 3
            and type(typed[1]) is bool and isinstance(typed[2], dict), f'invalid typed map: {typed!r}')
    return typed[2]


def codec_loss(raw, persisted, blob, path=()):
    # Exact, narrow case from meta_json.go:301–309. The actual persisted
    # JSON BLOB must still contain the raw integers. Top-level integers and
    # wrong scalar types are not this case. Every other field must
    # still be compared. Empty / null / missing are not interchangeable.
    if (len(path) > 1 and path[-1] == 'status_codes'
            and isinstance(raw, list) and len(raw) == 2 and raw[0] == '[]int'
            and isinstance(raw[1], list) and raw[1] and all(type(n) is int for n in raw[1])
            and same(persisted, ['[]string', []]) and same(blob, raw[1])):
        yield path, raw, persisted
    elif isinstance(raw, list) and isinstance(persisted, list) and raw and persisted and raw[0] == persisted[0]:
        if raw[0] == MAP and isinstance(blob, dict):
            for k, v in typed_fields(raw).items():
                if k in blob and k in typed_fields(persisted):
                    yield from codec_loss(v, typed_fields(persisted)[k], blob[k], path + (k,))
        elif raw[0] in SEQ and isinstance(blob, list) and len(raw) == len(persisted) == 3:
            for i, (r, p, b) in enumerate(zip(raw[2], persisted[2], blob)):
                yield from codec_loss(r, p, b, path + (i,))


def status_control(base, report):
    # Capture first, compare second. A native error is not a generic codec
    # exception. Only the observed integer-top decode error and exact nested
    # integer loss are accounted for; the flat codec accepts the wrong scalar.
    fixtures = {
        'missing': {'keeper': 'missing'},
        'empty': {'keeper': 'empty', 'status_codes': []},
        'strings': {'keeper': 'strings', 'status_codes': ['201', '204']},
        'integer_top': {'keeper': 'integer_top', 'status_codes': [201, 204]},
        'integer_nested': {'keeper': 'top', 'contract_meta': {'keeper': 'nested', 'status_codes': [201, 204]}},
        'wrong': {'keeper': 'wrong', 'status_codes': '201'},
    }
    outcomes = {'sqlite-decoded', 'sqlite-read-error', 'sqlite-row-absent'}
    node_types = defaultdict(dict)
    for action, key, value in triple(base / 'native-typed-status.ndjson'):
        require(action in {'before-write', 'sqlite-decoded'} and value['field'] == 'status_codes',
                f'invalid native status type evidence: {key}')
        put(node_types[(action, key)], tuple(value.get('container_path', [])), value)

    def typed(meta):
        return [MAP, False, {k: typed(v) if isinstance(v, dict) else [
            'string' if isinstance(v, str) else '[]int' if v and type(v[0]) is int else '[]string', v]
            for k, v in meta.items()}]

    def check_node_types(action, key, meta):
        fields = {(): typed_fields(typed(meta)).get('status_codes', ['<nil>', None])}
        if 'contract_meta' in meta:
            fields[('contract_meta',)] = typed_fields(typed(meta['contract_meta']))['status_codes']
        want = {path: dict(field='status_codes', exists=tag[0] != '<nil>', go_type=tag[0], value=tag[1],
                           **({'container_path': list(path)} if path else {})) for path, tag in fields.items()}
        got = node_types.pop((action, key), {})
        report.check('status-control-node-types', [action, key], sorted(want.items()), sorted(got.items()))

    blobs = {}
    for name, suffix in [('native-status-control', {'contract', 'function'}),
                         ('c5-edge-status-control', {'contract'})]:
        cases = defaultdict(dict)
        for action, key, value in triple(base / (name + '.ndjson')):
            put(cases[key], action, value)
        wanted = {f'status.go::{case}::{kind}' for case in fixtures for kind in suffix}
        ids = set()
        for key, observed in cases.items():
            edge = name == 'c5-edge-status-control'
            id_ = key[2] if edge and isinstance(key, tuple) and len(key) == 5 else key
            require(id_ in wanted and id_ not in ids, f'invalid or duplicate status-control identity: {key}')
            if edge:
                require(key == ('status.go::owner', 'provides', id_, 'status.go', 1), f'invalid edge control: {key}')
            ids.add(id_)
            case = id_.split('::')[1]
            actual = observed.keys() & outcomes
            require(len(actual) == 1 and observed.keys() == {'before-write', 'sqlite-meta-blob'} | actual,
                    f'incomplete or ambiguous status control: {key}')
            outcome = next(iter(actual))
            before = observed['before-write']
            meta = fixtures[case]
            if edge:
                report.check('status-control-input', key, typed(meta), before)
            else:
                report.check('status-control-input', key, meta, before['meta'])
                report.check('status-control-input-id', key, id_, before['id'])
                check_node_types('before-write', key, meta)
            blob = base64.b64decode(observed['sqlite-meta-blob'], validate=True)
            require(blob, f'missing status BLOB: {key}')
            report.check('status-control-blob', key, blobs.setdefault(case, blob.hex()), blob.hex())
            if case in {'integer_top', 'integer_nested'}:
                report.check('status-control-json', key, meta, read_json(blob))
            else:
                require(blob.startswith(b'\x00'), f'expected measured flat status BLOB: {key}')

            if outcome == 'sqlite-read-error':
                error = 'unexpected EOF' if edge else 'scan node by id: unexpected EOF'
                if case == 'integer_top' and observed[outcome] == error:
                    report.checked['status-control-observed-integer-top-error'] += 1
                else:
                    report.emit('status-control-unexplained-error', key, meta, observed[outcome], stop=True)
                continue
            if outcome == 'sqlite-row-absent':
                report.emit('status-control-row-absent', key, before, observed[outcome], stop=True)
                continue
            expected = meta if case != 'integer_nested' else {
                'keeper': 'top', 'contract_meta': {'keeper': 'nested', 'status_codes': []}}
            decoded = observed[outcome]
            if edge:
                report.check('status-control-decoded', key, typed(expected), decoded)
                if case == 'integer_nested':
                    losses = list(codec_loss(before, decoded, read_json(blob)))
                    report.check('nested-status-control', key, [('contract_meta', 'status_codes')], [x[0] for x in losses])
            else:
                report.check('status-control-decoded', key, dict(before, meta=expected), decoded)
                check_node_types(outcome, key, expected)
        report.check('status-control-coverage', name, sorted(wanted), sorted(ids))
    require(not node_types, 'unmatched native status type evidence')

def product_local(path, report, arm):
    done = list(rows(path / 'product-complete.ndjson'))
    require(len(done) == 1 and done[0]['complete'] is True, f'{arm}: product did not complete')
    cuts = list(rows(path / 'c5-source-cut.ndjson'))
    require(len(cuts) == 1 and cuts[0][0] == 'file_graph' and type(cuts[0][1]) is int and cuts[0][1] > 0,
            f'{arm}: missing FileGraph source cut')
    counts = Counter()
    for r in rows(path / 'source-extraction-events.ndjson'):
        require(r['pid'] == cuts[0][1], f'{arm}: wrong source-extraction PID')
        counts[r['event']] += 1
    require(counts['readFrozenRebuildInput'] > 0 and counts['extract'] > 0, f'{arm}: no positive source/extract control')
    late = path / 'c5-late-read.ndjson'
    if late.exists():
        for i, event in enumerate(rows(late), 1):
            report.check(arm + ':late-source-access', i, None, event)
        require(late.stat().st_size > 0, f'{arm}: empty late-read receipt')


def contract_pub(path):
    out = {}
    for family, key, value in triple(path / 'publication.ndjson'):
        if family == 'N' and value['kind'] == 'contract' or family == 'E' and key[1] in OWNER:
            put(out, (family, key), value)
    return out


def uvarint(n):
    buf = bytearray()
    while n >= 128:
        buf.append((n & 127) | 128)
        n >>= 7
    buf.append(n)
    return bytes(buf)


def registry_scope(key, row):
    # Mirror rebuildContractRecordOmission and the native graph emitter.
    family, id_ = key
    meta = row.get('meta', {})
    if family == 'N':
        if row.get('kind') != 'contract' or row.get('language') != 'contract' or row.get('id') != id_:
            return None
        repo, file = row.get('repo_prefix', ''), row['file_path']
        kind, sym, role, line = (meta[n] for n in ('type', 'symbol_id', 'role', 'line'))
    else:
        from_, edge_kind, id_, file, line = id_
        if edge_kind not in OWNER:
            return None
        require(same([row[n] for n in ('from', 'kind', 'to', 'file_path', 'line')],
                     [from_, edge_kind, id_, file, line]), 'D83 owner row differs from key')
        repo, kind, sym = (meta[n] for n in ('contract_owner_repo_prefix', 'contract_owner_type',
                                            'contract_owner_symbol_id'))
        role = 'consumer' if edge_kind == 'consumes' else 'provider'
    require(all(type(s) is str for s in (repo, file, sym, id_, role, kind))
            and file and id_ and kind and role in {'provider', 'consumer'}
            and type(line) is int and -(1 << 63) <= line < 1 << 63,
            'invalid D83 registry producer identity')
    bind = bytearray()
    for field in (repo, file, sym, id_, role):
        data = field.encode('utf-8')
        bind += uvarint(len(data)) + data
    bind += uvarint((line << 1) ^ (line >> 63))
    return dict(RepoPrefix=repo, FilePath=file, Type=kind, ID=id_, RecordKey=list(hashlib.sha256(bind).digest()))


O_SCOPE_CLASS = 'D83 sealed empty-ID scope'
O_FIELDS = ('RepoPrefix', 'FilePath', 'Type', 'ID', 'RecordKey')


def sealed_empty_scopes(path):
    # Reuse the primary comparator's serving-snapshot receipt check, including
    # the count and witness. Join it to the decoded C5 scope at the same cut.
    read_sealed = runpy.run_path(str(Path(__file__).resolve().parent.parent / 'compare.py'))['read_sealed']
    contracts = read_sealed(path, 'published-contracts')
    final = read_sealed(path, 'publication')
    cw, fw = contracts[0], final[0]
    require(cw['Stage'] == 6 and fw['Stage'] == 5 and cw['Contracts'] is not None
            and all(same(cw[field], fw[field]) for field in ('Input', 'Recipe', 'Profile', 'Contracts'))
            and contracts[3] == final[3], 'contract omission rows changed after Contracts')
    observed = {}
    for family, key, value in triple(path / 'publication-families.ndjson.gz'):
        if family != 'omission':
            continue
        require(same(list(key), [value[f] for f in O_FIELDS]), 'C5 omission key differs from row')
        put(observed, (*key[:4], bytes(key[4])), value)
    require(observed.keys() == final[3].keys(), 'C5 omission rows differ from serving receipt')
    by_scope = defaultdict(list)
    for key, proof in observed.items():
        if key[3] == '':
            by_scope[key[:3]].append(proof)
    return dict(by_scope)


def registry_scope_tuple(key, row):
    # Match only registry output. Parse/framework owner edges are not enough.
    family, id_ = key
    meta = row.get('meta')
    if not isinstance(meta, dict):
        return None
    if family == 'N' and row.get('kind') == 'contract' and row.get('language') == 'contract' and row.get('id') == id_:
        scope = (row.get('repo_prefix', ''), row.get('file_path'), meta.get('type'))
    elif family == 'E' and id_[1] in OWNER and same(
            tuple(row.get(k) for k in ('from', 'kind', 'to', 'file_path', 'line')), id_):
        scope = (meta.get('contract_owner_repo_prefix'), id_[3], meta.get('contract_owner_type'))
    else:
        return None
    return scope if all(type(part) is str for part in scope) and scope[1] and scope[2] else None


def contract_scope_match(scopes, key, *present):
    proofs = []
    for row in present:
        matches = scopes.get(registry_scope_tuple(key, row))
        if not matches:
            return None
        proofs.extend(matches)
    return proofs or None


def scoped_difference(report, label, key, native, product, proofs):
    if not same(native, product) and proofs:
        report.checked[label] += 1
        report.emit(label + ':' + O_SCOPE_CLASS, key,
                    {'value': native, 'sealed_scopes': proofs}, product, stop=False)
        return True
    return False


def shape_reference_types(raw):
    by_id = defaultdict(set)
    for key, proposals in raw.items():
        for row, _ in proposals:
            if registry_scope_tuple(key, row) is None:
                continue
            meta = row['meta']
            if key[0] == 'N':
                kind, facts = meta['type'], meta.get('contract_meta')
            else:
                kind, facts = meta['contract_owner_type'], meta.get('contract_owner_meta')
            if not isinstance(facts, dict):
                continue
            refs = [facts.get('request_type'), facts.get('response_type')]
            refs.extend(item.get('type') for item in (facts.get('response_envelope') or []) if isinstance(item, dict))
            for id_ in refs:
                if isinstance(id_, str) and '::' in id_:
                    by_id[id_].add(kind)
    return by_id


def shape_scope_match(scopes, id_, *sides):
    proofs = []
    for owner, refs in sides:
        if (owner.get('id') != id_ or owner.get('kind') not in {'type', 'interface'}
                or not owner.get('file_path')):
            return None
        matches = [proof for kind in sorted(refs.get(id_, ())) for proof in
                   scopes.get((owner.get('repo_prefix', ''), owner['file_path'], kind), ())]
        if not matches:
            return None
        proofs.extend(matches)
    return proofs or None


def shape_compare(report, label, id_, native, product, proofs):
    if not scoped_difference(report, label, id_, native, product, proofs):
        report.check(label, id_, native, product)


def publication_omissions(path, corpus, product_dir, native, product, raw, native_types, product_types):
    """Join already validated AC-54 publication evidence; do not classify new differences."""
    if path is None:
        return {}
    candidates = {}
    fields = ('scope', 'corpus', 'cut', 'family', 'key', 'native', 'rebuild')
    with path.open(encoding='utf-8') as stream:
        for text in stream:
            row = read_json(text)
            require(same([row[f] for f in fields[:3]], ['mixed', corpus, 'publication']),
                    'AC-54 ledger is not this mixed publication cut')
            require(row['class_'] != 'unknown discrepancy', 'AC-54 publication ledger contains unknown differences')
            if row['class_'] != 'D83 sealed omission':
                continue
            f, k = row['family'], row['key']
            if f == 'N':
                require(type(k) is str, 'invalid D83 node key')
            elif f == 'E':
                require(isinstance(k, list) and len(k) == 5 and all(type(x) is str for x in k[:4])
                        and type(k[4]) is int, 'invalid D83 edge key')
                k = tuple(k)
            else:
                continue
            key = (f, k)
            if f == 'E' and k[1] not in OWNER or f == 'N' and key not in native:
                continue  # The primary checker owns direct config rows and other families.
            require(key in native and key not in product and k not in product_types[f]
                    and k in native_types[f] and same(row['native'], [native[key]]) and same(row['rebuild'], []),
                    f'AC-54 D83 ledger differs from C5 publication: {key!r}')
            scope = registry_scope(key, native[key])
            if scope is None:
                continue  # E.g. parser-only GoFrame KindContract node.
            proof = row['proof']
            require(isinstance(proof, dict) and proof.get('exact_sealed_omission') is True
                    and same(proof.get('scope'), scope),
                    f'AC-54 D83 scope differs from C5 registry identity: {key!r}')
            require(any(same(registry_scope(key, r[0]), scope) for r in raw.get(key, [])),
                    f'AC-54 D83 row has no matching native registry producer: {key!r}')
            # Canonical hashing follows the primary comparator's native JSON
            # encoding. Full value equality above uses Decimal, not float.
            primary = json.loads(text)
            encoded = json.dumps({f: primary[f] for f in fields}, sort_keys=True,
                                 allow_nan=False, ensure_ascii=False, separators=(',', ':')).encode('utf-8')
            require(row['difference_sha256'] == hashlib.sha256(encoded).hexdigest(),
                    f'AC-54 D83 ledger row digest differs: {key!r}')
            put(candidates, key, row)
    if candidates:
        sealed = set()
        for f, key, value in triple(product_dir / 'publication-families.ndjson.gz'):
            if f != 'omission':
                continue
            require(same(list(key), [value[k] for k in ('RepoPrefix', 'FilePath', 'Type', 'ID', 'RecordKey')]),
                    'published O key differs from decoded row')
            identity = (*key[:4], tuple(key[4]))
            require(identity not in sealed, 'duplicate published O row')
            sealed.add(identity)
        for key, row in candidates.items():
            scope = row['proof']['scope']
            require((scope['RepoPrefix'], scope['FilePath'], scope['Type'], scope['ID'], tuple(scope['RecordKey'])) in sealed,
                    f'AC-54 D83 scope absent from current product publication: {key!r}')
    return candidates


def compare_raw_contracts(report, label, native, product, persisted, typed, omissions, scopes=None):
    for key in sorted(native.keys() | product.keys(), key=repr):
        a, b = native.get(key, MISSING), product.get(key, MISSING)
        f, k = key
        # The primary ledger has only persisted values. It can authorize a raw
        # omission only when all native pre-persist values were preserved and
        # exactly one raw producer matches, with no product raw claimant.
        if key in omissions and b is MISSING and same(a, [[persisted[key], typed[f][k]]]):
            report.emit(label + ':D83 sealed omission', key,
                        {'raw': a, 'publication_ledger': omissions[key]}, b, stop=False)
        elif scopes and not same(a, b) and scoped_difference(report, label, key, a, b, contract_scope_match(
                scopes, key, *(row for group in (a, b) if group is not MISSING for row, _ in group))):
            continue
        else:
            report.check(label, key, a, b)


def native_raw(path):
    out = defaultdict(list)
    count = Counter()
    declared = None
    for family, key, value in triple(path / 'c5-native-raw.ndjson'):
        if family == 'batch':
            require(declared is None and key == 'ordered', 'invalid native pre-persist batch declaration')
            declared = value
        elif family in {'N', 'E'}:
            count[family] += 1
            typed_fields(value[1])
            out[(family, key)].append(value)
        else:
            raise ValueError(f'unexpected native raw family: {family}')
    require(same(declared, [count['N'], count['E']]), 'native raw batch count differs')
    return dict(out)


def product_raw(path):
    out = defaultdict(list)
    for family, key, value in triple(path / 'contract-batches.ndjson'):
        if family == 'N' and value['node']['kind'] == 'contract' or family == 'E' and key[1] in OWNER:
            row = value['node' if family == 'N' else 'edge']
            if family == 'E':
                require(type(row.get('confidence_bits')) is int, 'product raw confidence bits missing')
            typed_fields(value['meta_types'])
            out[(family, key)].append([row, value['meta_types']])
    return dict(out)


def tags(path, wanted):
    result = defaultdict(dict)
    for f, key, value in triple(path):
        if f in wanted:
            put(result[f], key, value)
    return result


def raw_blob(db, identity):
    kind, key = identity
    if kind == 'N':
        row = db.execute('SELECT meta FROM nodes WHERE id=? AND view_gen=0', (key,)).fetchone()
    else:
        row = db.execute('SELECT meta FROM edges WHERE from_id=? AND kind=? AND to_id=? AND file_path=? AND line=? AND view_gen=0', key).fetchone()
    if row and row[0] and row[0].startswith(b'{'):
        return row[0], read_json(row[0])
    return None, None


def path_value(row, path):
    for part in path:
        try:
            row = row[part]
        except (IndexError, KeyError, TypeError):
            return MISSING
    return row


def persisted_contract(report, label, key, raw, native, native_typed, product, product_typed, db):
    # Only accept a codec loss if the exact cell is proved by the unique raw
    # producer, the stored JSON BLOB, the decoded native tag and the product
    # retaining the exact raw value. Compare the rest of both full rows.
    if (native is MISSING or product is MISSING or native_typed is MISSING or product_typed is MISSING):
        report.check(label, key, [native, native_typed], [product, product_typed])
        return
    proved = {}
    if not same(native_typed, product_typed) and len(raw) == 1:
        blob, value = raw_blob(db, key)
        for path, before, after in codec_loss(raw[0][1], native_typed, value):
            typed_path = tuple(item for part in path for item in (2, part))
            full = ('meta', *path)
            if not (same(path_value(product_typed, typed_path), before)
                    and same(path_value(native, full), after[1]) and same(path_value(product, full), before[1])):
                continue
            proved[(0, *full)] = (after[1], before[1])
            proved[(1, *typed_path)] = (after, before)
            report.emit('sqlite-nested-status-codes-loss', [key, path],
                        [after, base64.b64encode(blob).decode('ascii')], before, stop=False)
    report.check(label, key, [native, native_typed], [product, product_typed], proved=proved)


def shape_receipts(path):
    out = defaultdict(list)
    count = 0
    for r in rows(path / 'parse-receipts.ndjson'):
        count += 1
        facts = r['contract_facts']
        if facts:
            for key, shape in (facts['Shapes'] or {}).items():
                out[key].append(shape)
    require(count > 0, 'no parse receipts')
    return dict(out)


def shape_bytes(path, ids, *, split):
    # The physical key is the single sortable key string after the N/T byte.
    key_for = {(b'T' if split else b'N') + s.encode().replace(b'\x00', b'\x00\xff') + b'\x00\x00': s for s in ids}
    out = {}
    for encoded, value in rows(path):
        key = bytes.fromhex(encoded)
        id_ = key_for.get(key)
        if id_ is not None:
            require(base64.b64decode(value, validate=True), f'empty physical row {id_}')
            put(out, id_, value)
    return out


def check_shapes(path, a, native, report, arm, scopes, native_refs, product_refs):
    shapes = a['shape']
    selected = set(shapes)
    report.check(arm + ':shape-owner-ids', 'all', sorted(selected), sorted(a['shape-owner-full-N']))
    report.check(arm + ':shape-type-ids', 'all', sorted(selected), sorted(a['shape-owner-meta']))
    receipts = shape_receipts(path)
    for key, value in shapes.items():
        require(value is not None, f'nil stored shape {key}')
        got = receipts.get(key, [])
        report.check(arm + ':shape-from-receipt', key, True, any(same(value, candidate) for candidate in got))
        node = a['shape-owner-full-N'][key]
        report.check(arm + ':full-shape', key, value, node['meta']['shape'])
        report.check(arm + ':full-shape-type', key, ['*contracts.Shape', value], typed_fields(a['shape-owner-meta'][key])['shape'])
    before = shape_bytes(path / 'published-relations-physical.ndjson.gz', selected, split=False)
    after = shape_bytes(path / 'publication-physical.ndjson.gz', selected, split=False)
    physical = shape_bytes(path / 'publication-physical.ndjson.gz', selected, split=True)
    report.check(arm + ':physical-shape-coverage', 'all', sorted(selected), sorted(physical))
    report.check(arm + ':physical-node-coverage', 'all', sorted(selected), sorted(before))
    report.compare(arm + ':unchanged-ordinary-type-bytes', before, after)
    lazy = dict()
    for f, key, v in triple(native / 'native-events.ndjson'):
        if f == 'native-lazy-shape':
            put(lazy, key, v)
    native_rows = tags(native / 'native-split-shapes.ndjson', {'shape'})['shape']
    owners_n = {k: v['logical_node'] for k, v in native_rows.items()}
    owners_p = a['shape-owner-full-N']
    shape_proofs = {}
    if scopes:
        for k in owners_n.keys() | owners_p.keys():
            shape_proofs[k] = shape_scope_match(scopes, k,
                *((owners[k], refs) for owners, refs in ((owners_n, native_refs), (owners_p, product_refs)) if k in owners))
    for key, value in lazy.items():
        # nil is an examined, absent shape, not an elided observation.
        shape_compare(report, arm + ':same-native-lazy-shape', key, value, shapes.get(key), shape_proofs.get(key))
        if key in selected:
            shape_compare(report, arm + ':lazy-shape-from-receipt', key, True,
                          any(same(value, candidate) for candidate in receipts.get(key, [])), shape_proofs.get(key))
    native_meta = tags(native / 'c5-native-shape-owner.ndjson', {'shape-owner-meta'})['shape-owner-meta']
    report.check(arm + ':native-shape-type-ids', 'all', sorted(owners_n), sorted(native_meta))
    for key in sorted(owners_n.keys() | owners_p.keys() | shapes.keys() | native_meta.keys() | a['shape-owner-meta'].keys()):
        proof = shape_proofs.get(key)
        native_shape = native_rows[key]['value'] if key in native_rows else MISSING
        if key in native_rows:
            report.check(arm + ':native-full-shape', key, native_shape, owners_n[key]['meta']['shape'])
            report.check(arm + ':native-full-shape-type', key, ['*contracts.Shape', native_shape],
                         typed_fields(native_meta[key]).get('shape', MISSING))
        product_shape = shapes.get(key, MISSING)
        shape_compare(report, arm + ':split-shape-value', key, native_shape, product_shape, proof)
        # Scope covers the shape, not an unrelated change to ordinary node fields.
        a_, b_ = owners_n.get(key, MISSING), owners_p.get(key, MISSING)
        full_proof = proof if not same(native_shape, product_shape) else None
        if full_proof and a_ is not MISSING and b_ is not MISSING:
            def ordinary(node):
                return {**node, 'meta': {k: v for k, v in node['meta'].items() if k != 'shape'}}
            if not same(ordinary(a_), ordinary(b_)):
                full_proof = None
        shape_compare(report, arm + ':reconstructed-full-node', key, a_, b_, full_proof)
        a_, b_ = native_meta.get(key, MISSING), a['shape-owner-meta'].get(key, MISSING)
        if ((key in owners_n) != (a_ is not MISSING) or (key in owners_p) != (b_ is not MISSING)):
            full_proof = None
        elif full_proof and a_ is not MISSING and b_ is not MISSING:
            if not same({k: v for k, v in typed_fields(a_).items() if k != 'shape'},
                        {k: v for k, v in typed_fields(b_).items() if k != 'shape'}):
                full_proof = None
        shape_compare(report, arm + ':reconstructed-typed-meta', key, a_, b_, full_proof)
    return physical


def rank(path, *, native=False):
    observed = tags(path / 'c5-rank.ndjson', {'hits', 'prefix-counts', 'totals'})
    got = observed['hits']
    require(observed['prefix-counts'].keys() == QUERIES, f'incomplete prefix counts: {path}')
    require(observed['totals'].keys() == (QUERIES if native else set()), f'unexpected rank totals: {path}')
    require(got.keys() == QUERIES, f'incomplete ordered rank queries: {path}')
    for hits in got.values():
        require(isinstance(hits, list) and len(hits) <= 50, 'invalid hit list')
        for id_, bits in hits:
            require(isinstance(id_, str) and id_ and type(bits) is int and 0 <= bits < 1 << 64, 'invalid rank hit')
    return got, observed['prefix-counts'], observed['totals']


def search_native(db, path, ids):
    db.execute('CREATE VIRTUAL TABLE temp.c5_vocab USING fts5vocab(main, symbol_fts, instance)')
    docs, ranked, global_df, length = {}, {}, Counter(), Counter()
    selected_rowids = {}
    repos = set()
    actual = db.execute('SELECT rowid, node_id, repo_prefix, tokens FROM symbol_fts ORDER BY rowid')
    for f, id_, v in triple(path / 'native-search-documents.ndjson'):
        require(f == 'symbol_fts', 'expected native symbol_fts stream')
        rid = v['rowid']
        repo = v['repo_prefix']['String'] if v['repo_prefix']['Valid'] else None
        tokens = v['tokens']['String'] if v['tokens']['Valid'] else None
        require(same(actual.fetchone(), (rid, id_, repo, tokens)), f'SQLite search document receipt drift: {id_}')
        repos.add(repo)
        if id_ in ids:
            put(docs, id_, [rid, repo, tokens])
            put(selected_rowids, rid, id_)
    require(actual.fetchone() is None, 'truncated native search document stream')
    for doc, term, count in db.execute('SELECT doc, term, count(*) FROM temp.c5_vocab GROUP BY doc, term ORDER BY doc, term'):
        global_df[term] += 1
        length[doc] += count
        if doc in selected_rowids:
            ranked.setdefault(selected_rowids[doc], []).append({'Text': term, 'Freq': count})
    out = {id_: [rid, repo, tokens, length[rid], ranked.get(id_, [])] for id_, (rid, repo, tokens) in docs.items()}
    count = db.execute('SELECT count(*) FROM symbol_fts').fetchone()[0]
    return out, [count, sum(length.values()), count, sorted(repos, key=repr)], global_df


def search_product(path, a, ids):
    df, docs = Counter(), {}
    tokens = tags(path / 'search-inputs.ndjson.gz', {'search-text'})['search-text']
    expected = ids & tokens.keys()
    require(expected == ids & a['search-doc'].keys(), 'product contract document coverage differs from search inputs')
    for id_, d in a['search-doc'].items():
        terms = d['Terms'] or []
        df.update(t['Text'] for t in terms)
        if id_ in ids:
            require(d['NodePresent'] is True and d['ID'] == id_ and d['Kind'] == 'contract',
                    f'bad product document identity: {id_}')
            docs[id_] = [d['Rowid'], d['Repo'], tokens[id_], d['Length'], terms]
    stats = a['search-stats']['global']
    return docs, [stats['Rows'], stats['Tokens'], stats['Count'], stats['Repos']], df


def compare(args, report, *, open_native=connect):
    native = args.native
    ledger, low_ledger = args.ac54_publication_ledger, args.ac54_low_publication_ledger
    require((ledger is None) == (low_ledger is None), 'AC-54 publication ledgers must be supplied as a pair')
    if ledger is not None:
        require(args.scope == 'mixed' and not ledger.samefile(low_ledger),
                'AC-54 publication ledgers require mixed scope and separate arms')
    root = native.parent.parent
    status_control(root / 'native-status-codes', report)
    report.check('product-facts-controls', 'tests', [CONTROL],
                 list(rows(root / 'product-c5-controls' / 'c5-product-controls.ndjson')))
    recipe = read_json((native / 'native-receipt.json').read_bytes())
    require(recipe['corpus'] == args.corpus and recipe['scope'] == args.scope, 'native corpus/scope mismatch')
    nraw = native_raw(native)
    npub = contract_pub(native)
    ntags = tags(native / 'c5-native-sqlite.ndjson', {'N', 'E'})
    nhits, ncounts, ntotals = rank(native, native=True)
    arms = []
    for label, path, cut_ledger in [('product', args.product, ledger),
                                    ('product-low-spill', args.product_low_spill, low_ledger)]:
        product_local(path, report, label)
        recipe_p = list(rows(path / 'product-input.ndjson'))
        require(len(recipe_p) == 1 and all(same(recipe_p[0][f], recipe[f]) for f in ('corpus', 'scope', 'commit', 'manifest_sha256')),
                f'{label}: product corpus/scope/pin mismatch')
        praw, ppub = product_raw(path), contract_pub(path)
        a = tags(path / 'publication-families.ndjson.gz', {'shape', 'shape-owner-full-N', 'shape-owner-meta',
                 'typed-N-meta', 'typed-E-meta', 'search-doc', 'search-stats'})
        phits, pcounts, _ = rank(path)
        ptags = {f: a['typed-' + f + '-meta'] for f in ('N', 'E')}
        omissions = publication_omissions(cut_ledger, args.corpus, path, npub, ppub, nraw, ntags, ptags)
        scopes = sealed_empty_scopes(path) if args.scope == 'mixed' else {}
        arms.append((label, path, praw, ppub, a, phits, pcounts, omissions, scopes))
    ids = {key for family, key in (npub.keys() | arms[0][3].keys() | arms[1][3].keys()) if family == 'N'}
    with closing(open_native(native / 'native.sqlite')) as db:
        ndoc, nstats, ndf = search_native(db, native, ids)
        cold = []
        for query, total in ntotals.items():
            report.check('native-rank-corpus-totals', query, nstats[:2], total)
        for arm, path, praw, ppub, a, phits, pcounts, omissions, scopes in arms:
            compare_raw_contracts(report, arm + ':raw-pre-persist', nraw, praw, npub, ntags, omissions, scopes)
            for k in sorted(npub.keys() | ppub.keys(), key=repr):
                family, key = k
                if k in omissions:
                    report.emit(arm + ':persisted-contract:D83 sealed omission', k,
                                {'native_typed_meta': ntags[family][key], 'publication_ledger': omissions[k]},
                                MISSING, stop=False)
                    continue
                nv, pv = npub.get(k, MISSING), ppub.get(k, MISSING)
                nt = ntags[family].get(key, MISSING)
                pt = a['typed-' + family + '-meta'].get(key, MISSING)
                if (scopes and not same([nv, nt], [pv, pt])
                        and (nv is MISSING) == (nt is MISSING) and (pv is MISSING) == (pt is MISSING)):
                    proof = contract_scope_match(scopes, k, *(v for v in (nv, pv) if v is not MISSING))
                    if scoped_difference(report, arm + ':persisted-contract', k, [nv, nt], [pv, pt], proof):
                        continue
                persisted_contract(report, arm + ':persisted-contract', k, nraw.get(k, []),
                    npub.get(k, MISSING), ntags[family].get(key, MISSING),
                    ppub.get(k, MISSING), a['typed-' + family + '-meta'].get(key, MISSING), db)
            physical = check_shapes(path, a, native, report, arm, scopes,
                                    shape_reference_types(nraw) if scopes else {},
                                    shape_reference_types(praw) if scopes else {})
            pdoc, pstats, pdf = search_product(path, a, ids)
            report.compare(arm + ':contract-search-doc', ndoc, pdoc)
            report.check(arm + ':search-global-stats', 'all', nstats, pstats)
            relevant = {term['Text'] for d in list(ndoc.values()) + list(pdoc.values()) for term in d[4]}
            report.compare(arm + ':search-doc-frequency', {k: ndf[k] for k in relevant}, {k: pdf[k] for k in relevant})
            report.compare(arm + ':search-prefix-document-counts', ncounts, pcounts)
            report.compare(arm + ':search-hit-order-and-score-bits', nhits, phits)
            cold.append((praw, ppub, a['shape'], physical, pdoc, phits, pcounts))
        for i, family in enumerate(('raw', 'contract-publication', 'shape', 'shape-bytes', 'search-doc', 'ranks', 'prefix-counts')):
            report.compare('cold:' + family, cold[0][i], cold[1][i])


def main(argv=None, *, open_native=connect):
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument('--corpus', required=True, choices=['gortex', 'prime-agent', 'gh-stack'])
    cli.add_argument('--scope', required=True, choices=['supported', 'mixed'])
    for arg in ('native', 'product', 'product-low-spill', 'receipt-dir'):
        cli.add_argument('--' + arg, type=Path, required=True)
    cli.add_argument('--ac54-publication-ledger', type=Path, help='validated mixed native vs product publication ledger')
    cli.add_argument('--ac54-low-publication-ledger', type=Path, help='validated mixed native vs 1-byte product publication ledger')
    args = cli.parse_args(argv)
    out = args.receipt_dir
    try:
        out.mkdir(exist_ok=True)
        require(out.is_dir() and not out.is_symlink() and not any(out.iterdir()), 'receipt directory must be fresh')
        with (out / 'differences.ndjson').open('x', encoding='utf-8') as f:
            report = Report(f)
            try:
                compare(args, report, open_native=open_native)
            except (OSError, ValueError, sqlite3.Error, KeyError, IndexError, TypeError) as e:
                report.emit('invalid-or-missing-evidence', 'STOP', None, str(e), stop=True)
        ledger_used = any(k.endswith((':D83 sealed omission', ':' + O_SCOPE_CLASS)) for k in report.classified)
        status = 'STOP' if report.diffs else ('classified-differences' if ledger_used else 'exact-or-proven-codec-loss')
        result = {'status': status, 'corpus': args.corpus, 'scope': args.scope, 'differences': report.diffs,
                  'checked': report.checked, 'classified': report.classified}
        with (out / 'summary.json').open('x', encoding='utf-8') as f:
            f.write(json.dumps(result, sort_keys=True) + '\n')
        print(json.dumps(result, sort_keys=True))
        return int(bool(report.diffs))
    except (OSError, ValueError) as e:
        print(f'STOP: {e}')
        return 1


if __name__ == '__main__':
    raise SystemExit(main())
