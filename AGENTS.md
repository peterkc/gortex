# Gortex (rebuild branch `next`)

Gortex is a code intelligence engine written in Go. It indexes repositories
into a knowledge graph and serves it through a CLI and an MCP server.

`next` is the integration branch of the storage rebuild. The rebuild writes the
graph into a Pebble store (`internal/graph/store_pebble`). SQLite
(`internal/graph/store_sqlite`) stays the runtime store until the rebuild's
last phase, under a freeze: fixes only, no new features.

This file is for coding agents working on `next`. The rebuild follows a
private plan. Ask the repository owner about it; do not copy it into this
repository.

## Build

```bash
CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing" \
  go build -o gortex ./cmd/gortex/   # CGO is required (tree-sitter C bindings)
```

Gcc builds must disable strict aliasing in C and C++ dependency packages to
avoid [tree-sitter heap corruption (#821)](https://github.com/zzet/gortex/issues/821).
The flags above keep Go's default `-O2 -g`; `make build` sets them for you.
Building with clang (`CC=clang CXX=clang++`) also works. The Pebble code needs
no extra build tags or flags.

## Test locally

```bash
go test -count=1 ./internal/<pkg>/...   # each touched package and its subpackages, race off
```

- Run each touched package and its subpackages in full. A `-run` filter is
  fine while you work, but not as the evidence for a review.
- Do not run `make test` or `go test -race` locally: `make test` adds `-race`.
  Race runs happen in CI only.
- The rebuild's main packages are `./internal/graph/store_pebble`,
  `./internal/graph/storetest`, `./internal/indexer` and `./internal/resolver`.

## CI (planned)

The CI for `next` is designed but not built yet. When it lands, this section
names its workflow files. The plan:

- Every pull request into `next` builds and vets all packages, runs lint
  (golangci-lint, `go mod tidy` diff, gofmt), runs the changed packages and
  their reverse test dependents on Linux with race off, and runs the changed
  packages again with race on. One required check reports the result.
- macOS and Windows run when a pull request touches OS-specific files (for
  example `*_windows.go`, `*_darwin.go`, the vendored fsnotify, watcher, process
  or path code) or carries the label `ci:cross-os`. Every push to `next` runs
  the full suite on all three systems with race on, and a nightly run adds
  shuffled order and stress tests.
- No rerun changes a verdict. A failed test is rerun once only to label it as
  repeatable or flaky; the job stays red. Do not re-trigger CI to get a green
  run.
- When a test fails in a way that looks unrelated to your change, show that
  the change cannot reach the test, look for earlier sightings and file an
  issue. The CI owner then decides on one rerun.
- Agents never push `ci/*`, `lint/*` or `probe/*` refs, never edit the fork's
  test workflows and never touch CI caches. The CI owner starts fork CI runs.

## Writing tests

- A fix comes with a test that fails on the old code and passes on the new
  code. The old code must fail on the test's own assertion, not on a build
  error, a setup step or a missing fixture input. Read where it failed. When
  the test needs a new API, keep the API on the old code and remove only the
  new behavior (the guard or branch), and show the assertion failing.
- Every new guard, branch or condition gets a case that must pass and a case
  that must fail. Remove the guard on purpose and name the test that then
  fails. The fixture must make the guard matter.
- Keep positive controls: when you narrow a rule, also test that a real case is
  still caught.
- Test each graph backend the approved plan scopes for the code you change.
  Shared store behavior belongs in `internal/graph/storetest`. A shared case
  keeps its existing SQLite run; do not delete or skip it without a stated
  reason.
- Test every parallel path of a change, for example `*Graph` and
  `DeltaWriter`, or the full resolver and the edit-delta resolver.
- No wall-clock timing. Use a fake clock or `testing/synctest`, and wait on an
  event, not a sleep. Tests must hold on every OS: check symlinks, CRLF, path
  separators and Windows' coarse file clock before you assert.
- Do not change a test's expected result to make a fix pass. If a test asserts
  the bug, rewrite it so it keeps its purpose, and name the test that covers
  the old case.
- Test helpers must give the code the same inputs as the real pipeline.
- Before you delete or skip a test, name the test that still covers its
  behavior, or state the coverage loss.
- Name tests after the behavior. Leave no stray `t.Logf`.

## Guards and results

- Never weaken a guard to get a run through. When a guard refuses, look for
  the cause in the product first.
- Keep one exact update path with a typed error. Add no fallback path; SQLite
  is not a runtime fallback.
- Never label an approximate result as exact. An unexplained difference stops
  the run; do not allow-list it.

## Code rules

- Store seam: the daemon reads and writes through `graph.Store`
  (`internal/graph/store.go`). The rebuild writes only through store_pebble's
  `BuildStore` (`OpenBuild`) and publishes only through `Head` (`OpenHead`,
  `PublishStage`); readers use its snapshot. Never open or write the Pebble
  database directly.
- Linking: Go and TypeScript/JavaScript links on supported-only input must
  equal native Gortex exactly. Files that depend on held (unsupported) files
  are refused with a typed error, never published as exact. The rule lives in
  `internal/resolver/rebuild_link_*.go`, `rebuild_relation_closure*.go` and
  `internal/graph/store_pebble/rebuild_link_isolation.go`.
- Change every copy of a piece of logic, or route the copies through one
  function, and list the copies in the review request.
- Daemon paths: no new per-file or per-edge syscalls, no file I/O under
  exclusive locks, and no work that grows with repository count. A change to a
  measured hot path carries before and after numbers from the function
  production calls.
- Versions: a change in go-types output raises `goanalysis.OutputVersion`; an
  extractor output change raises that extractor's version once per branch; a
  resolver output change raises `resolver.ResolutionSemanticsVersion`. A
  change to stored output needs the repository owner's approval.
- Do not move and change code in the same commit. Do not run a formatter the
  repository does not own.

## Finding code

Gortex's own graph tools and daemon are not required on this branch until the
rebuild can index it. Use `rg`, `ast-grep`, `go doc`, `go list`, `go vet` and
your editor's Go language server.

## Reviews, pushes and runs

- Every change is reviewed on its exact head before it is pushed. Push only
  after an approval on that head. On `next`, every non-trivial review finding
  blocks, including review bots' nitpicks. After a rebase, send a range-diff; the
  approval carries only when every commit is unchanged.
- A review request carries the branch, the full head and base commits, the
  intent, the Given/When/Then scenarios with the test for each, and evidence
  from that exact head: each named test exists in the commit (`git grep`),
  mutation results, whole-package runs, lint, and CI runs whose head is that
  commit.
- Benchmark and VM runs use only a tree that CI tested. Diagnose a failure
  before any rerun.
- Pull request text states the effects users see, the limits, the
  measurements and any version raise. It holds no local paths, private issue
  IDs or secrets.
- Posts to the upstream project (zzet/gortex) need the repository owner's
  approval of the exact text first.
