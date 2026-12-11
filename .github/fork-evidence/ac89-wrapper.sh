set -euo pipefail
umask 077

fail() { printf 'AC-89 preflight: %s\n' "$*" >&2; exit 1; }
canonical() {
    local label=$1 path=$2 resolved
    [[ $path == /* && $path != / ]] || fail "$label must be absolute and not /"
    resolved=$(realpath -e -- "$path") || fail "$label cannot be resolved"
    [[ $path == "$resolved" ]] || fail "$label must be canonical (no symlink aliases)"
}
separate() {
    local a=$1 b=$2
    [[ $a != "$b" && $a != "$b/"* && $b != "$a/"* ]]
}
clean_checkout() {
    local path=$1 label=$2 top status
    top=$(git -C "$path" rev-parse --show-toplevel) || fail "$label Git root check failed"
    [[ $top == "$path" ]] || fail "$label path is not the Git root"
    status=$(git -C "$path" -c core.fsmonitor=false -c core.untrackedCache=false \
        status --porcelain=v1 --untracked-files=all --ignored=matching) || fail "$label git status failed"
    [[ -z $status ]] || fail "$label checkout is not clean"
}

readonly HUT=f90a867032a1820cfcfb46b46837bea10f961a52
readonly HUT_TREE=eeab8e570905dc4731115efa1d06162cadc15b12
readonly DRIVER_OID=42e56bb6f579e9d256d7ae13c0892922ed9510dd
for oid in "$HUT" "$HUT_TREE" "$DRIVER_OID"; do
    [[ $oid =~ ^[0-9a-f]{40}$ ]] || fail 'reviewed packet OIDs must be complete'
done
export AC89_DRIVER_OID="$DRIVER_OID"
export AC89_SESSION_ID="${AC89_SESSION_ID:?}"
export AC89_STAGE="${AC89_STAGE:?}"
case $AC89_STAGE in
    compile|product|product-1|compare) ;;
    *) fail 'expected compile, product, product-1 or compare' ;;
esac
readonly test_path=internal/indexer/ac89_product_proof_test.go
readonly expected_paths=$'internal/graph/store_pebble/pebbletest/rows.go\ninternal/indexer/ac89_product_proof_test.go'
export AC89_ROOT="${CORPUS_CHECKOUT:?}"
export AC89_COMMIT=ae2ff905c33dbbfb5f758f66bc1c4f571e662a77
readonly corpus_tree=4e6c8de464b98894ead4b472182310f9044e12e5
export AC89_MANIFEST="${SEALED_MANIFEST:?}"
declare -rx AC89_MANIFEST_SHA256=66a68a5eb8cadde3353e85791ae1dbf33b750fa1e55331ae3cb0fc443b87e3f0
export AC89_PROFILE=full
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
export GIT_NO_REPLACE_OBJECTS=1 GIT_OPTIONAL_LOCKS=0 GIT_NO_LAZY_FETCH=1
export GIT_ALLOW_PROTOCOL=

canonical corpus "$AC89_ROOT"
[[ -d $AC89_ROOT ]] || fail 'corpus must be a directory'
commit=$(git -C "$AC89_ROOT" rev-parse --verify 'HEAD^{commit}') || fail 'corpus commit lookup failed'
[[ $commit == "$AC89_COMMIT" ]] || fail 'corpus commit differs from the packet'
tree=$(git -C "$AC89_ROOT" rev-parse --verify 'HEAD^{tree}') || fail 'corpus tree lookup failed'
[[ $tree == "$corpus_tree" ]] || fail 'corpus tree differs from the packet'
clean_checkout "$AC89_ROOT" corpus

canonical driver "${GORTEX_TEST_CHECKOUT:?}"
cd "$GORTEX_TEST_CHECKOUT"
lineage=$(git rev-list --parents -n1 HEAD) || fail 'driver lineage lookup failed'
[[ $lineage == "$DRIVER_OID $HUT" ]] || fail 'driver OID/parent differs from the reviewed packet'
changed=$(git diff --name-only "$HUT" "$DRIVER_OID") || fail 'driver diff lookup failed'
[[ $changed == "$expected_paths" ]] || fail 'driver changed paths differ from the reviewed packet'
clean_checkout "$GORTEX_TEST_CHECKOUT" driver
canonical HUT "${GORTEX_HUT_CHECKOUT:?}"
separate "$GORTEX_HUT_CHECKOUT" "$GORTEX_TEST_CHECKOUT" || fail 'HUT and driver checkouts overlap'
hut_head=$(git -C "$GORTEX_HUT_CHECKOUT" rev-parse --verify 'HEAD^{commit}') || fail 'pristine HUT lookup failed'
hut_tree=$(git -C "$GORTEX_HUT_CHECKOUT" rev-parse --verify 'HEAD^{tree}') || fail 'pristine HUT tree lookup failed'
[[ $hut_head == "$HUT" && $hut_tree == "$HUT_TREE" ]] || fail 'pristine HUT commit or tree differs from the packet'
clean_checkout "$GORTEX_HUT_CHECKOUT" HUT

stage=${AC89_STAGE_DIR:?}
canonical staging "$stage"
for protected in "$AC89_ROOT" "$GORTEX_TEST_CHECKOUT" "${GORTEX_HUT_CHECKOUT:-}"; do
    [[ -z $protected ]] || separate "$stage" "$protected" || fail 'staging overlaps a protected checkout'
done
for child in output gocache gomodcache gopath tmp home; do
    canonical "staging/$child" "$stage/$child"
    [[ -d $stage/$child && -w $stage/$child ]] || fail "staging/$child must be a writable directory"
done
binary=$stage/indexer.test
export AC89_OUT="$stage/output"
if [[ $AC89_STAGE == compile || $AC89_STAGE == product ]]; then
    shopt -s nullglob dotglob
    for entry in "$AC89_OUT"/*; do fail 'AC89_OUT must be empty before the first arm'; done
fi
canonical manifest "$AC89_MANIFEST"
[[ -f $AC89_MANIFEST ]] || fail 'sealed manifest is not a regular file'
manifest_sha=$(sha256sum < "$AC89_MANIFEST") || fail 'sealed manifest hash failed'
[[ ${manifest_sha%% *} == "$AC89_MANIFEST_SHA256" ]] || fail 'sealed manifest SHA-256 differs'

timeout=${AC89_TEST_TIMEOUT:?}
max_seconds=${AC89_MAX_TEST_SECONDS:?}
[[ $timeout =~ ^([1-9][0-9]{0,4})(s|m)$ ]] || fail 'timeout must be a positive whole number of seconds or minutes'
seconds=${BASH_REMATCH[1]}
if [[ ${BASH_REMATCH[2]} == m ]]; then seconds=$((seconds * 60)); fi
[[ $max_seconds =~ ^[1-9][0-9]{0,4}$ ]] || fail 'approved maximum must be a positive whole number of seconds'
(( max_seconds <= 21600 && seconds <= max_seconds )) || fail 'timeout or approved maximum exceeds the bound'

printf 'Product HUT %s\nDriver %s\n' "$HUT" "$DRIVER_OID"
git show -s --format='%H %T %P' "$DRIVER_OID" "$HUT"
git rev-parse "$DRIVER_OID:$test_path"
if [[ $AC89_STAGE == compile ]]; then
    [[ ! -e $binary && ! -L $binary ]] || fail 'refuse to rebuild the pinned binary'
    export HOME="$stage/home" TMPDIR="$stage/tmp" GOTMPDIR="$stage/tmp"
    export GOPATH="$stage/gopath" GOCACHE="$stage/gocache" GOMODCACHE="$stage/gomodcache"
    export GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOENV=off GOWORK=off GOFLAGS=
    export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
    go_version=$(go version) || fail 'Go version check failed'
    [[ $go_version == 'go version go1.27.3 linux/'* ]] || fail "expected Linux Go 1.27.3, got: $go_version"

    printf '%s\n' "$go_version"
    go test -mod=readonly -c -o "$binary" ./internal/indexer
    go version -m "$binary"
    binary_sha=$(sha256sum < "$binary")
    printf 'AC89_BINARY_SHA256=%s\n' "${binary_sha%% *}"
    exit 0
fi

canonical 'test binary' "$binary"
[[ -f $binary && -x $binary ]] || fail 'pinned test binary is not executable'
export AC89_BINARY_SHA256="${AC89_BINARY_SHA256:?}"
binary_sha=$(sha256sum < "$binary") || fail 'test binary hash failed'
[[ ${binary_sha%% *} == "$AC89_BINARY_SHA256" ]] || fail 'test binary differs from the compile receipt'
if [[ $AC89_STAGE == product-1 || $AC89_STAGE == compare ]]; then
    export AC89_PRODUCT_SEAL_SHA256="${AC89_PRODUCT_SEAL_SHA256:?from the stop-2 record}"
fi
if [[ $AC89_STAGE == compare ]]; then
    export AC89_PRODUCT_1_SEAL_SHA256="${AC89_PRODUCT_1_SEAL_SHA256:?from the successful cold arm}"
    canonical 'D127 comparator' "${D127_COMPARATOR:?}"
    compare_sha=$(sha256sum < "$D127_COMPARATOR") || fail 'D127 comparator hash failed'
    [[ ${compare_sha%% *} == 0de210f747f427882e2ca1225e618dff54876e802547985f7baa199a04b25e0c ]] || fail 'D127 comparator SHA-256 differs'
fi

"$binary" -test.v -test.count=1 -test.timeout="$timeout" '-test.run=^TestAC89ProductFullProof$'
case $AC89_STAGE in
    product)
        seal=$AC89_OUT/PRODUCT/seal.json
        [[ -s $seal ]] || fail 'PRODUCT produced no successful seal'
        receipt_sha=$(sha256sum < "$seal")
        printf 'AC89_PRODUCT_SEAL_SHA256=%s\n' "${receipt_sha%% *}"
        ;;
    product-1)
        seal=$AC89_OUT/PRODUCT-1/seal.json
        [[ -s $seal ]] || fail 'PRODUCT-1 produced no successful seal'
        receipt_sha=$(sha256sum < "$seal")
        printf 'AC89_PRODUCT_1_SEAL_SHA256=%s\n' "${receipt_sha%% *}"
        ;;
    compare)
        [[ -s $AC89_OUT/compare/receipt.json ]] || fail 'Go comparison produced no successful receipt'
        /usr/bin/python3 -I "$D127_COMPARATOR" \
            "$AC89_OUT/PRODUCT/output" "$AC89_OUT/PRODUCT-1/output" "$AC89_OUT/compare/d127"
        /usr/bin/python3 -I -c 'import json, sys; sys.exit(json.load(open(sys.argv[1]))["status"] != "strict-byte-equal")' \
            "$AC89_OUT/compare/d127/summary.json"
        (
            cd "$AC89_OUT"
            set -C
            {
                printf 'Product HUT %s\nDriver %s\nSession %s\n' "$HUT" "$DRIVER_OID" "$AC89_SESSION_ID"
                sha256sum PRODUCT/seal.json PRODUCT-1/seal.json compare/receipt.json compare/d127/summary.json \
                    PRODUCT/output/{arm,worker}.json PRODUCT-1/output/{arm,worker}.json
            } > compare/receipt-identity.txt
        )
        ;;
esac
