#!/usr/bin/env bash
# Review input for one fork CI job. Do not run locally or dispatch from here.
set -euo pipefail
export LC_ALL=C
umask 077

P2_DIR=internal/indexer/testdata/p2-link-truth
export P2_ROSTER="$PWD/$P2_DIR/roster"
export P2_SLICE="${P2_SLICE:?core or all}"
[[ "$P2_SLICE" = core || "$P2_SLICE" = all ]]
[[ "$(uname -s)" = Linux ]]
[[ "$(git rev-parse HEAD)" = "${P2_EXECUTION:?}" ]]
[[ "$(git rev-parse "${P2_H:?}^{tree}")" = "${P2_TREE:?}" ]]
[[ "$(git rev-list --parents -n1 "$P2_EXECUTION")" = "$P2_EXECUTION ${P2_HARNESS:?}" ]]
[[ "$(git rev-list --parents -n1 "$P2_HARNESS")" = "$P2_HARNESS $P2_H" ]]
git diff --exit-code "$P2_HARNESS" "$P2_EXECUTION" -- internal go.mod go.sum
[[ -z "$(git status --porcelain=v1 --untracked-files=all)" ]]
python3 -B -c 'import sys; sys.exit(sys.version_info < (3, 10))'
[[ "$(sha256sum "$P2_DIR/fork-job.sh" | cut -d' ' -f1)" = "${P2_RECIPE_SHA:?}" ]]
(cd "$P2_ROSTER" && sha256sum --strict --check SHA256SUMS)
# Exact project recipe and build-input format sources for this probe.
printf '%s\n' '44984c7e440dbb8594a9168be3c7ac816ab3ab95e7b9d4f1ec4b7e4089d1ede4  internal/indexer/rebuild_project_name.go' 'df906fd8cc8567f850735ea3c73af7a3d00c1780433b7f4c974e917ab8734293  internal/indexer/rebuild_input_sidecar.go' | sha256sum --strict --check

export GOTOOLCHAIN=local GOENV=off GOWORK=off GOMAXPROCS=2 PYTHONDONTWRITEBYTECODE=1
[[ "$(go env GOVERSION)" = go1.27.3 ]]
[[ -z "${GOFLAGS:-}" ]]
export CGO_CFLAGS='-O2 -g -fno-strict-aliasing'
export CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'

# P2_OUTPUT and the supplied run/job identity are pinned by the reviewed
# wrapper. Never upload, truncate, or auto-retry anything in this recipe.
mkdir "${P2_OUTPUT:?fresh absolute job output directory}"
export P2_GO_FACTS_DIR="$P2_OUTPUT/go-facts"
export P2_PRODUCT_DIR="$P2_OUTPUT/product"
mkdir "$P2_GO_FACTS_DIR" "$P2_PRODUCT_DIR"
python3 -B -m unittest discover -s "$P2_DIR" -p test_score.py -v
fixture_tmp="$(mktemp -d "${RUNNER_TEMP:?}/p2-fixtures.XXXXXXXX")"
trap 'rm -rf -- "$fixture_tmp" "${tools:-}"' EXIT
export P2_FIXTURES="$fixture_tmp/fixtures"
PYTHONPATH="$PWD/$P2_DIR" python3 -B -c '
from pathlib import Path
import sys
from score import materialize_fixtures
materialize_fixtures(*(Path(arg) for arg in sys.argv[1:]))
' "$P2_ROSTER" "$P2_FIXTURES"

go test -p=1 -count=1 -v -timeout=3m -run '^TestP2CompilerFacts$' ./internal/p2oracle
truth_args=("$P2_ROSTER" "$P2_GO_FACTS_DIR" --slice "$P2_SLICE")
if [[ "$P2_SLICE" = all ]]; then
    case "$(uname -m)" in
        x86_64) arch=x64 ;;
        aarch64) arch=arm64 ;;
        *) exit 2 ;;
    esac
    tools="$(mktemp -d "${RUNNER_TEMP:?}/p2-tools.XXXXXXXX")"
    node="node-v26.13.1-linux-$arch.tar.xz"
    ts=typescript-6.0.3.tgz
    curl --fail --silent --show-error --proto '=https' --tlsv1.2 --max-time 180 \
        --max-filesize 67108864 --output "$tools/$node" \
        "https://nodejs.org/dist/v26.13.1/$node"
    curl --fail --silent --show-error --proto '=https' --tlsv1.2 --max-time 180 \
        --max-filesize 4515854 --output "$tools/$ts" \
        "https://registry.npmjs.org/typescript/-/$ts"
    python3 -B "$P2_DIR/pin-typescript.py" "$P2_ROSTER" "$tools/$node" \
        "$tools/$ts" "$tools/verified"
    env -u NODE_OPTIONS -u NODE_PATH "$tools/verified/node" \
        "$P2_DIR/typescript-facts.cjs" "$P2_ROSTER" "$tools/verified" \
        "$tools/ts-facts.raw.json"
    # Bind the compiler output to this run before it enters the evidence set.
    python3 -B -c '
import json
import os
import sys
with open(sys.argv[1]) as source:
    doc = json.load(source)
if doc.get("schema") != "p2-ts-facts/v1" or "identity" in doc:
    sys.exit("unexpected raw TS receipt")
keys = ("P2_REPOSITORY", "P2_RUN", "P2_ATTEMPT", "P2_JOB", "P2_H",
        "P2_TREE", "P2_EXECUTION", "P2_RECIPE_SHA")
identity = {key: os.environ[key] for key in keys}
if not all(identity.values()):
    sys.exit("incomplete TS run identity")
doc.update(schema="p2-ts-facts/v2", identity=identity)
with open(sys.argv[2], "x") as result:
    json.dump(doc, result, sort_keys=True, separators=(",", ":"))
    result.write("\n")
' "$tools/ts-facts.raw.json" "$P2_OUTPUT/ts-facts.json"
    truth_args+=(--ts-file "$P2_OUTPUT/ts-facts.json")
    witness="$PWD/$P2_DIR/closure-witness"
    [[ "$(sha256sum "$witness/SHA256SUMS" | cut -d' ' -f1)" == "ce322b18961e2504063ffee28f4ef5e2ec3beaf34d4e639c4937ffb4146e0e1b" ]]
    (cd "$witness" && sha256sum --strict --check SHA256SUMS)
    [[ "$(sha256sum internal/resolver/rebuild_link_jsts_calls_test.go | cut -d' ' -f1)" == "dbcace6de87a47c4c5199a626be34eb147bc5dbc3731cd5265b78362aa4c293b" ]]
    [[ "$(sha256sum internal/indexer/rebuild_jsts_checkout_test.go | cut -d' ' -f1)" == "d23d56d235a9ff07cd41c2404c2b9915e7ea13a2060235488cd8c96af2b2c19f" ]]
    python3 -B -c '
import json
import re
import sys

with open(sys.argv[1], encoding="utf-8") as source:
    index = json.load(source)
names = [case["name"] for case in index["cases"]]
if len(names) != 67 or len(set(names)) != 67 or not all(
    re.fullmatch(r"[A-Za-z0-9_-]+", name) for name in names
):
    sys.exit("invalid closure compiler case index")
print(*sorted(names), sep="\n")
' "$witness/compiler-case-index.json" > "$tools/cases.txt"
    mkdir "$P2_OUTPUT/closure-facts"
    while IFS= read -r name; do
        env -u NODE_OPTIONS -u NODE_PATH "$tools/verified/node" \
            "$witness/typescript-binding-facts.cjs" "$witness/compiler-fixtures/$name" \
            "$tools/verified" "$P2_OUTPUT/closure-facts/$name.json"
    done < "$tools/cases.txt"
fi
python3 -B "$P2_DIR/score.py" "${truth_args[@]}" > "$P2_OUTPUT/truth-check.json"
# This local consistency check precedes Product output. It is not verified
# evidence until the independent custody record pins the compiler receipts.
go test -p=1 -count=1 -v -timeout=30m -run '^TestP2ProductCapture$' ./internal/indexer

# Keep focused controls in job logs, separate from the staged roster score.
go test -p=1 -count=1 -v -timeout=3m -run '^TestRebuild(Lane209FieldTargets|MissingReceiverProduct(Controls|RetainsOwnerEdge|RemoveAndReadd))$' ./internal/indexer
if [[ "$P2_SLICE" == all ]]; then
    go test -p=1 -count=1 -v -timeout=3m -run '^TestRebuild(JSTSCheckout(CoScope|RelativeMiss|RelativeRootMiss|BuiltinReceiverScope|WildcardAlias)|FrozenBuiltinReceiverAncestry|RelationImportObserverAliasProof|JSTSRecipeIdentity|ProjectRecipeIsolationVersion|InputSidecar)' ./internal/indexer
    go test -p=1 -count=1 -v -timeout=3m -run '^TestRebuild(JSTSBindings|JSTSClosureHeldHop|JSTSValueCacheOrder)$' ./internal/resolver
    go test -p=1 -count=1 -v -timeout=3m -run '^TestFrozenAlias(ProbeOrder|ProbeSpecifiers|UnrepresentableCandidate)$' ./internal/parser/tsalias
fi
