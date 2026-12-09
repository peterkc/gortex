# Review instructions

This fork of Gortex is a code intelligence engine in Go. It indexes
repositories into a graph and serves it through a CLI and an MCP server.
`main` carries the maintained fork. `next` carries the storage rebuild.

Review the exact head against the PR base in this fork. Read the owner files
from that base. Report one finding per defect, with the location, the trigger,
the observable effect and a focused fix. Name any files you skipped and why.
Flag only what the PR's diff, tests or CI output show.

## Severity

Gortex answers questions about code, so a wrong answer is worse than no answer.
Rank defects in this order:

1. **Wrong link:** a call, reference or import bound to the wrong target.
2. **Missed link:** a link the base finds that the head no longer finds.
3. **Cost:** unbounded reads, memory or time, or a lost refusal.
4. **Style:** naming and layout that `gofmt` and the linter do not cover.

Judge each finding against the PR base:

- **Blocking:** a defect the change introduces or worsens, a failed required
  check, or a broken safety, privacy or approval rule. State the impact as
  `critical`, `high`, `medium` or `low`.
- **Pre-existing:** the base behaves the same way. It does not block, unless it
  stops the change from meeting a requirement. The PR's Limits section must name
  it, and a follow-up issue tracks it.
- **Advisory:** optional tests, hardening or a smaller version that keeps
  behavior.

Claude Code Review markers: mark every Blocking finding **Important**, mark
Advisory findings **Nit** at most, and mark Pre-existing findings
**Pre-existing**.

## What to flag

- A fix without a test that fails on the base or on the earlier head. A new
  guard also needs a test that fails when the guard is removed.
- A deleted, skipped or weakened assertion, or a changed golden file, without a
  stated reason. A golden change must match what the new code produces and must
  say why the new output is more correct.
- A change to what resolution emits without a `ResolutionSemanticsVersion` bump
  in [internal/resolver/version.go](internal/resolver/version.go), or a parser
  output change without its extractor version raise. A PR that bumps the
  resolution version must state in its text that existing indexes keep earlier
  links in unchanged files until a full reindex.
- A bounded read that loses its cap or its visible refusal, or a fallback to an
  unbounded read.
- Tests that pass only after a retry or depend on timing. Check the changed
  tests, not just the CI result.
- Missing test coverage in the PR's Testing section: each touched package runs
  whole. A change to `internal/resolver` or `internal/indexer` also runs
  `internal/mcp`, because its search goldens show resolver output.
- Workstation paths, private issue IDs or secrets in new tracked content or PR
  text. Cite a secret's location without quoting its value.
- Fork-only files in a branch meant for upstream `zzet/gortex`: this file,
  `.github/fork-*` and `.github/workflows/fork-*.yml`. Upstream-bound branches
  start from upstream `main`.

## What to skip

- Generated output and testdata the PR does not change. Review changed goldens
  and fixtures: a fixture edit can drop a case while the test still passes.
- Formatting that `gofmt` or the linter in [.golangci.yaml](.golangci.yaml)
  already checks.
- History already on the base.

## Where the rules live

- [Build and test](AGENTS.md): build flags, `make test` and race settings.
- [CI test selection](docs/ci-testing.md): which packages a PR runs.
- Fork CI: [fork-test](.github/workflows/fork-test.yml) and the upstream
  [CI](.github/workflows/ci.yml). Read the base's workflows.
