#!/usr/bin/env bash
# CI only: both roots have the corresponding U5 patches already applied.
set -euo pipefail
umask 077
if [[ $# != 4 ]]; then
    echo 'usage: run-controls.sh NATIVE_ROOT PRODUCT_ROOT NEW_RECEIPTS_DIR CASE' >&2
    exit 2
fi
native=$(cd "$1" && pwd -P)
product=$(cd "$2" && pwd -P)
fixtures=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)
receipts="$(cd "$(dirname "$3")" && pwd -P)/$(basename "$3")"
if [[ "$native" == "$product" || "$receipts" == "$native"/* ||
      "$receipts" == "$product"/* || -e "$receipts" || -L "$receipts" ]]; then
    echo 'need two separate roots and a fresh receipts directory outside them' >&2
    exit 2
fi
: "${GOMODCACHE:?set the pre-provisioned module cache}"
: "${GOCACHE:?set the build cache}"
[[ "$GOMODCACHE" == /* && "$GOCACHE" == /* ]]
mkdir "$receipts"
mkdir "$receipts"/{home,config,data,state,tmp,cache}
clean=(env -i "PATH=$PATH" LC_ALL=C "HOME=$receipts/home"
    "XDG_CONFIG_HOME=$receipts/config" "XDG_DATA_HOME=$receipts/data"
    "XDG_STATE_HOME=$receipts/state" "XDG_CACHE_HOME=$receipts/cache"
    "TMPDIR=$receipts/tmp" "GOTMPDIR=$receipts/tmp"
    GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_NO_REPLACE_OBJECTS=1
    GIT_TERMINAL_PROMPT=0 GIT_ALLOW_PROTOCOL=file
    "GOMODCACHE=$GOMODCACHE" "GOCACHE=$GOCACHE" GOENV=off GOWORK=off
    GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off GOVCS='*:off'
    GOMAXPROCS=8 CGO_ENABLED=1 'CGO_CFLAGS=-O2 -g -fno-strict-aliasing'
    'CGO_CXXFLAGS=-O2 -g -fno-strict-aliasing' GORTEX_PARSER_ISOLATION=0)

run() (
    local root=$1 dest=$2 package=$3 selector=$4 pass_name=$5
    shift 5
    cd "$root"
    local state="$dest-state"
    mkdir "$dest" "$state"
    mkdir "$state"/{home,config,data,state,tmp,cache}
    "${clean[@]}" "HOME=$state/home" "XDG_CONFIG_HOME=$state/config" \
        "XDG_DATA_HOME=$state/data" "XDG_STATE_HOME=$state/state" \
        "XDG_CACHE_HOME=$state/cache" "TMPDIR=$state/tmp" "GOTMPDIR=$state/tmp" \
        "W3_OUT=$dest" "$@" go test -mod=readonly -p 2 -v -count=1 \
        -timeout=10m "-run=$selector" "$package" 2>&1 | tee "$dest.log"
    grep -Fq -- "--- PASS: $pass_name (" "$dest.log"
)

run_holdout() {
    local which=$1 scope=supported fixture="$receipts/fixture"
    [[ "$which" != mixed-deciding ]] || scope=mixed
    "${clean[@]}" python3 -I "$fixtures/w3-holdout-check.py" fixture "$which" "$fixture"
    local checkout="$fixture/checkout" commit
    "${clean[@]}" git init -q --template= "$checkout"
    "${clean[@]}" git -C "$checkout" add -- .
    "${clean[@]}" GIT_AUTHOR_DATE=2026-11-27T00:00:00Z GIT_COMMITTER_DATE=2026-11-27T00:00:00Z \
        git -C "$checkout" -c user.name='W3 fixture' -c user.email=w3-fixture@invalid.example \
        -c core.hooksPath=/dev/null -c commit.gpgsign=false commit -qm 'W3 holdout control'
    commit=$("${clean[@]}" git -C "$checkout" rev-parse HEAD)
    "${clean[@]}" python3 -I -c 'import json,sys; obj=json.load(open(sys.argv[1])); obj["commit"]=sys.argv[2]; print(json.dumps(obj,sort_keys=True))' \
        "$fixture/manifest.unbound.json" "$commit" > "$fixture/manifest.json"
    local common=("W3_ROOT=$checkout" "W3_MANIFEST=$fixture/manifest.json" W3_CORPUS=gh-stack
        "W3_SCOPE=$scope" W3_NATIVE_PATH=auto W3_PROFILE=full W3_SPILL_BYTES=1
        "W3_PROFILE_QUERIES=$fixtures/w3-profile-queries.json")
    run "$native" "$receipts/ORACLE" ./internal/indexer \
        '^TestRebuildNativeLanguageProjection$' TestRebuildNativeLanguageProjection "${common[@]}"
    run "$product" "$receipts/PRODUCT" ./internal/indexer \
        '^TestW3ProductProjection$' TestW3ProductProjection "${common[@]}"
    "${clean[@]}" python3 -I "$fixtures/w3-holdout-check.py" check "$receipts/PRODUCT" \
        --native "$receipts/ORACLE" --fixture "$which" > "$receipts/summary.json"
}

run_rank() {
    local profile=$1
    local common=("W3_PROFILE=$profile" "W3_PROFILE_QUERIES=$fixtures/w3-profile-queries.json")
    run "$native" "$receipts/ORACLE" ./internal/graph/store_sqlite \
        '^TestW3NativeFourKindRank$' TestW3NativeFourKindRank "${common[@]}"
    run "$product" "$receipts/PRODUCT" ./internal/graph/store_pebble \
        "^TestRebuildSearchStageMatchesLegacySeal$/^$profile\$" "TestRebuildSearchStageMatchesLegacySeal/$profile" "${common[@]}"
    "${clean[@]}" python3 -I "$fixtures/w3-profile-check-ranks.py" "fixture-$profile" \
        "$receipts/ORACLE" "$receipts/PRODUCT" "$receipts/ranks.ndjson"
    "${clean[@]}" python3 -I "$fixtures/w3-profile-logical.py" native "$receipts/ORACLE" \
        "$receipts/native-logical.ndjson" --search-only-fixture
    "${clean[@]}" python3 -I "$fixtures/w3-profile-logical.py" product "$receipts/PRODUCT" \
        "$receipts/product-logical.ndjson" --search-only-fixture
    "${clean[@]}" python3 -I "$fixtures/compare.py" clean-cold gortex "four-kind-$profile" \
        "$receipts/native-logical.ndjson" "$receipts/product-logical.ndjson" \
        "$receipts/compare.sqlite" "$receipts/diff.ndjson" \
        --required-family=doc --required-family=stats --required-family=posting > "$receipts/summary.json"
    rm "$receipts/compare.sqlite"
}

case "$4" in
    native-stored-facts)
        run "$native" "$receipts/ORACLE" ./internal/indexer \
            '^TestW3NativeStoredFacts$' TestW3NativeStoredFacts;;
    native-status-codes)
        run "$native" "$receipts/ORACLE" ./internal/indexer \
            '^TestW3NativeStatusCodes$' TestW3NativeStatusCodes;;
    product-c5-facts)
        run "$product" "$receipts/PRODUCT" ./internal/indexer \
            '^TestW3C5FactsControls$' TestW3C5FactsControls;;
    receiver-ceiling)
        run "$product" "$receipts/PRODUCT" ./internal/indexer \
            '^TestRebuildReceiverMutationsRefusesAndCleans$/^ceiling$' TestRebuildReceiverMutationsRefusesAndCleans/ceiling;;
    holdout-built-empty|holdout-isolated-control|holdout-mixed-deciding)
        run_holdout "${4#holdout-}";;
    rank-full|rank-default)
        run_rank "${4#rank-}";;
    *) echo "unknown U5 case: $4" >&2; exit 2;;
esac
