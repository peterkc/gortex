#!/usr/bin/env bash
set -euo pipefail
umask 077
export LC_ALL=C GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
export GIT_NO_REPLACE_OBJECTS=1 GIT_OPTIONAL_LOCKS=0 GIT_NO_LAZY_FETCH=1

readonly label='diagnostic: no proof credit'
readonly corpus_pin=ae2ff905c33dbbfb5f758f66bc1c4f571e662a77
readonly tree_pin=4e6c8de464b98894ead4b472182310f9044e12e5
readonly old_manifest_sha=66a68a5eb8cadde3353e85791ae1dbf33b750fa1e55331ae3cb0fc443b87e3f0
readonly test_path=internal/indexer/ac89_product_proof_test.go
bundle=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
fail() { refusal=$*; printf 'Pre-check: %s\n' "$refusal" >&2; exit 1; }

[[ $# == 3 ]] || fail 'usage: ac89-arm1.sh <X checkout> <work dir> <full expected X>'
[[ $3 =~ ^[0-9a-f]{40}$ ]] || fail 'expected X must be a full commit OID'
hut=$(realpath -e -- "$1")
work=$(realpath -e -- "$2")
work_arg=$(realpath -es -- "$2")
[[ $hut != / && $work != / && $work != "$hut" && $work != "$hut/"* && $hut != "$work/"* ]] ||
    fail 'X checkout and work dir must be separate'
[[ -d $work && -r $work && -w $work && -x $work && ! -L $work_arg ]] ||
    fail 'work dir must be an accessible writable directory, not a symlink'
readonly stage="$work/stage" driver="$work/driver" corpus="$work/corpus"

# No diagnostic file is created before corpus identity is checked, except a
# failure report if we exit during preparation. The fetch itself writes .git.
phase=prepare
x='' x_tree='' driver_oid='' corpus_commit='' corpus_tree='' manifest_sha='' go_version='' arch='' refusal=''
finish() {
    local rc=$?
    trap - EXIT
    [[ $work_fresh == 1 ]] || exit "$rc"
    /usr/bin/python3 -I - "$work" "$rc" "$phase" "$refusal" "$x" "$x_tree" "$driver_oid" \
        "$corpus_commit" "$corpus_tree" "$manifest_sha" "$go_version" "$arch" "$label" <<'PY'
import json
import os
import re
import sys
from pathlib import Path

(work, rc, phase, refusal, head, tree, driver_oid, corpus_commit, corpus_tree,
 manifest_sha, go, arch, label) = sys.argv[1:]
work = Path(work)
arm_dir = Path('stage/output/PRODUCT')
receipt_path = None
arm, worker = {}, {}
for path in [arm_dir / 'seal.json', arm_dir / 'output/arm.json', arm_dir / 'output/worker.json']:
    try:
        obj = json.loads((work / path).read_bytes())
    except (OSError, ValueError):
        continue
    receipt_path = str(path)
    if path.name == 'seal.json':
        arm = obj['arm']
        worker = arm['worker']
    elif path.name == 'arm.json':
        arm = obj
        worker = arm['worker']
    else:
        worker = obj
    break

# Match the wrapper's failure prefix, testify's Error: field, Go tool/compiler
# diagnostics and panics. The stage log retains the unfiltered output.
if int(rc) and not refusal:
    log = work / f'{phase}.log'
    if log.is_file():
        pattern = re.compile(r'^\s*(?:AC-89 preflight:|Error:|panic:|fatal error:|go:|.+:\d+:\d+:)')
        with log.open(errors='replace') as lines:
            for line in lines:
                if pattern.match(line):
                    refusal = line.strip()
                    if refusal.startswith('Error:'):
                        parts = [refusal]
                        for continuation in lines:
                            if not continuation.startswith((' ', '\t')) or re.match(
                                    r'^\s*(?:Test:|Messages:|Error Trace:)', continuation):
                                break
                            parts.append(continuation.strip())
                        refusal = ' | '.join(parts)
                    break
    refusal = refusal or f'{phase} exited {rc}; see job log'

owner_rss = arm.get('owner_peak_rss_bytes')
worker_rss = worker.get('peak_rss_bytes')
result = {
    'label': label,
    'x': head or None,
    'tree': tree or None,
    'reviewed_driver': '42e56bb6f579e9d256d7ae13c0892922ed9510dd',
    'diagnostic_driver_commit': driver_oid or None,
    'corpus_commit': corpus_commit or None,
    'corpus_tree': corpus_tree or None,
    'manifest_sha256': manifest_sha or None,
    'runner': {'ImageOS': os.getenv('ImageOS'), 'ImageVersion': os.getenv('ImageVersion'),
               'arch': arch or None, 'go_version': go or None},
    'phase': phase,
    'exit_code': int(rc),
    'first_refusal': refusal or None,
    'receipt_path': receipt_path,
    'peak_rss_bytes': max((v for v in (owner_rss, worker_rss) if v is not None), default=None),
    'owner_peak_rss_bytes': owner_rss,
    'worker_peak_rss_bytes': worker_rss,
    'build_elapsed_ns': arm.get('build_elapsed_ns'),
    'store_allocated_bytes': arm.get('store_allocated_bytes'),
}
text = json.dumps(result, indent=2) + '\n'
(work / 'result.json').write_text(text)
print(text, end='')
PY
    exit "$rc"
}
# Allow a receipt only after checking freshness, including hidden entries.
work_fresh=0
trap finish EXIT
shopt -s nullglob dotglob
work_entries=("$work"/*)
[[ ${#work_entries[@]} == 0 || ( ${#work_entries[@]} == 1 && ${work_entries[0]} == "$stage" &&
    -d $stage && ! -L $stage && -r $stage && -x $stage ) ]] ||
    fail 'work dir must be fresh except for stage/gomodcache'
stage_entries=("$stage"/*)
[[ ${#stage_entries[@]} == 0 || ( ${#stage_entries[@]} == 1 && ${stage_entries[0]} == "$stage/gomodcache" ) ]] ||
    fail 'work dir must be fresh except for stage/gomodcache'
shopt -u nullglob dotglob
work_fresh=1
[[ -d $stage/gomodcache && ! -L $stage && ! -L $stage/gomodcache && -w $stage/gomodcache ]] ||
    fail 'provision a writable work/stage/gomodcache before running the entry'
printf '%s\n' "$label"
arch=$(uname -m)
[[ $(uname -s) == Linux && $arch == aarch64 ]] || fail 'expected an Arm Linux runner'
[[ ${GOPROXY:-} == off ]] || fail 'workflow must set GOPROXY=off'
[[ $(git -C "$hut" rev-parse --show-toplevel) == "$hut" ]] || fail 'X checkout is not a Git root'
x=$(git -C "$hut" rev-parse --verify 'HEAD^{commit}')
[[ $x == "$3" ]] || fail 'checkout HEAD differs from expected X'
x_tree=$(git -C "$hut" rev-parse --verify 'HEAD^{tree}')
git -C "$hut" rev-parse --verify 'HEAD^1^{commit}' >/dev/null || fail 'X checkout must have its parent available'
hut_status=$(git -C "$hut" status --porcelain=v1 --untracked-files=all --ignored=matching)
[[ -z $hut_status ]] || fail 'X checkout is not clean'
printf 'X=%s\nX_TREE=%s\nImageOS=%s ImageVersion=%s arch=%s\n' "$x" "$x_tree" "${ImageOS:-}" "${ImageVersion:-}" "$arch"

# These are the review inputs, not new pins from the candidate.
(
    cd "$bundle"
    printf '%s\n' \
        '51884c461138915685bfaa3bee45f1d3f36734a7376e9626ae2ed7947e2406eb  driver.patch' \
        '68c3d9f3d8890f1491e471f856040c76686eec640e2047a9d224b60306e8645c  ac89-wrapper.sh' \
        "$old_manifest_sha  input-prime-agent-manifest.json" | sha256sum --check --strict
) || fail 'reviewed input checksum differs'

phase=corpus
# Fetch anonymously into a new object store. Check the fetched objects before
# checking out a single corpus file or creating driver/stage output.
env -i PATH=/usr/bin:/bin LC_ALL=C HOME=/nonexistent \
    GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null git init -q --template= "$corpus"
env -i PATH=/usr/bin:/bin LC_ALL=C HOME=/nonexistent GIT_TERMINAL_PROMPT=0 \
    GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_ALLOW_PROTOCOL=https \
    git -C "$corpus" fetch --no-tags --depth=1 https://github.com/PrimeIntellect-ai/prime-agent "$corpus_pin" ||
    fail 'shallow fetch of pinned public corpus failed'
corpus_commit=$(git -C "$corpus" rev-parse --verify 'FETCH_HEAD^{commit}')
corpus_tree=$(git -C "$corpus" rev-parse --verify 'FETCH_HEAD^{tree}')
[[ $corpus_commit == "$corpus_pin" && $corpus_tree == "$tree_pin" ]] || fail 'fetched corpus commit or tree differs from the manifest'
printf 'CORPUS_COMMIT=%s\nCORPUS_TREE=%s\n' "$corpus_commit" "$corpus_tree"
git -C "$corpus" -c core.autocrlf=false checkout -q --detach "$corpus_commit"

phase=prepare
for path in output gocache gopath tmp home; do mkdir -- "$stage/$path"; done
# Pin the workflow's Go binary but keep the rest of the wrapper PATH to system
# tools. Compile and product receive the same minimal setup digest inputs.
go_bin=$(type -P go) || fail 'workflow did not install Go on PATH'
go_bin=$(realpath -e -- "$go_bin")
wrapper_env=(env -i "PATH=$(dirname -- "$go_bin"):/usr/bin:/bin" LC_ALL=C
    "HOME=$stage/home" "TMPDIR=$stage/tmp" GOPROXY=off GOTOOLCHAIN=local GOENV=off GOWORK=off
    'AC89_SESSION_ID=fork-precheck' AC89_TEST_TIMEOUT=290m AC89_MAX_TEST_SECONDS=17400
    "AC89_STAGE_DIR=$stage" "GORTEX_HUT_CHECKOUT=$hut" "GORTEX_TEST_CHECKOUT=$driver"
    "CORPUS_CHECKOUT=$corpus" "SEALED_MANIFEST=$work/manifest.json")
go_version=$("${wrapper_env[@]}" go version) || fail 'Go version check failed'
printf '%s\n' "$go_version"

phase=driver
# Use a private CI checkout, with its own index and refs. Never commit to X's checkout.
GIT_ALLOW_PROTOCOL='file' git clone -q --template= --shared --no-checkout -- "$hut" "$driver"
git -C "$driver" -c core.autocrlf=false checkout -q --detach "$x"
git -C "$driver" apply --index "$bundle/driver.patch" || fail 'reviewed driver patch does not apply to X'
git -C "$driver" hash-object "$test_path" | grep -qx 4457f26ede8c91c2083bf41694f171ff905e2839 ||
    fail 'patched Go test does not match the reviewed driver blob'

rewrite() {
    /usr/bin/python3 -I - "$1" "$bundle" "$work" "$x" "$x_tree" "$driver_oid" "$test_path" <<'PY'
import difflib
import hashlib
import json
import subprocess
import sys
from pathlib import Path

mode, bundle, work, x, tree, driver_oid, test_path = sys.argv[1:]
bundle, work = Path(bundle), Path(work)
base_head = b'f90a867032a1820cfcfb46b46837bea10f961a52'
base_tree = b'eeab8e570905dc4731115efa1d06162cadc15b12'


def rewrite_lines(raw, pins):
    lines = raw.splitlines(keepends=True)
    for prefix, old, new, suffix in pins:
        line = prefix + old + suffix + b'\n'
        if lines.count(line) != 1:
            raise SystemExit(f'expected exactly one reviewed line for {prefix!r}')
        lines[lines.index(line)] = prefix + new + suffix + b'\n'
    return b''.join(lines)


def go_variant(raw):
    return rewrite_lines(raw, [
        (b'\tac89H          = "', base_head, x.encode(), b'"'),
        (b'\tac89HTree      = "', base_tree, tree.encode(), b'"'),
        (b'\tconst hut = "', base_head, x.encode(), b'"'),
        (b'\tconst tree = "', base_tree, tree.encode(), b'"'),
    ])


def show_diff(before, after, name):
    print(''.join(difflib.unified_diff(before.decode().splitlines(keepends=True),
                                    after.decode().splitlines(keepends=True),
                                    f'reviewed/{name}', f'diagnostic/{name}')),
          end='', flush=True)


go_path = work / 'driver' / test_path
if mode == 'driver':
    before = go_path.read_bytes()
    (work / 'reviewed-driver.go').write_bytes(before)
    go_path.write_bytes(go_variant(before))
else:
    before = (work / 'reviewed-driver.go').read_bytes()
    committed = subprocess.check_output(['git', '-C', str(work / 'driver'), 'show', f'{driver_oid}:{test_path}'])
    if committed != go_variant(before):
        raise SystemExit('committed Go test differs from reviewed driver outside the four identity lines')
    print('Go test diff versus reviewed driver 42e56bb6f579e9d256d7ae13c0892922ed9510dd:')
    show_diff(before, committed, test_path)
    if before == committed:
        print('(no difference: X is the reviewed head and tree)')

    before = (bundle / 'input-prime-agent-manifest.json').read_bytes()
    after = rewrite_lines(before, [(b'  "hut": "', base_head, x.encode(), b'",')])
    old, new = json.loads(before), json.loads(after)
    changes = {key: (old.get(key), new.get(key)) for key in old.keys() | new.keys() if old.get(key) != new.get(key)}
    if changes != ({'hut': (base_head.decode(), x)} if x != base_head.decode() else {}):
        raise SystemExit('manifest field change is not exactly the expected HUT substitution')
    (work / 'manifest.json').write_bytes(after)
    old_sha, new_sha = (hashlib.sha256(raw).hexdigest() for raw in (before, after))
    print(f'Manifest SHA-256: input={old_sha} substituted={new_sha}')
    print(f'Manifest field diff (before, after): {json.dumps(changes)}')

    before = (bundle / 'ac89-wrapper.sh').read_bytes()
    pins = [
        (b'readonly HUT=', base_head, x.encode(), b''),
        (b'readonly HUT_TREE=', base_tree, tree.encode(), b''),
        (b'readonly DRIVER_OID=', b'42e56bb6f579e9d256d7ae13c0892922ed9510dd', driver_oid.encode(), b''),
        (b'declare -rx AC89_MANIFEST_SHA256=', old_sha.encode(), new_sha.encode(), b''),
    ]
    after = rewrite_lines(before, pins)
    path = work / 'ac89-wrapper.sh'
    path.write_bytes(after)
    if rewrite_lines(path.read_bytes(), [(p, n, o, s) for p, o, n, s in pins]) != before:
        raise SystemExit('wrapper copy differs outside the four pins')
    show_diff(before, after, 'ac89-wrapper.sh')
PY
}
rewrite driver
git -C "$driver" add -- "$test_path"
git -C "$driver" -c user.name='Pre-check' -c user.email='ci@example.invalid' \
    commit -q --no-gpg-sign -m 'Throwaway diagnostic driver commit'
driver_oid=$(git -C "$driver" rev-parse --verify 'HEAD^{commit}')
[[ $(git -C "$driver" rev-list --parents -n1 HEAD) == "$driver_oid $x" ]] || fail 'unexpected throwaway commit lineage'
rewrite packet
manifest_digest=$(sha256sum < "$work/manifest.json")
manifest_sha=${manifest_digest%% *}

phase=compile
"${wrapper_env[@]}" AC89_STAGE=compile /bin/bash --noprofile --norc "$work/ac89-wrapper.sh" 2>&1 | tee "$work/compile.log"
binary_pin=$(sed -n 's/^AC89_BINARY_SHA256=//p' "$work/compile.log")
[[ $binary_pin =~ ^[0-9a-f]{64}$ ]] || fail 'compile did not emit exactly one binary SHA-256'

phase=product
"${wrapper_env[@]}" AC89_STAGE=product "AC89_BINARY_SHA256=$binary_pin" \
    /bin/bash --noprofile --norc "$work/ac89-wrapper.sh" 2>&1 | tee "$work/product.log"
grep -Eq '^--- PASS: TestAC89ProductFullProof \(' "$work/product.log" || fail 'named product test did not pass'
