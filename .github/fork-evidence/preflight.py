#!/usr/bin/env python3
"""Run the Gortex preflight checks before a commit or a review request.

Run it in a Gortex checkout with the branch's base commit, the commit the
upstream PR targets:

    python3 preflight.py --base <base-commit> [--repo <checkout>]

It checks the committed range from the merge base to HEAD plus uncommitted
changes. Each check is a Git or Go tool judged by its exit code; the script
parses no diff text beyond hunk header lines. Untracked files fail the run:
add them with `git add -N <path>` so every check sees them. Each Go step
runs alone with GOMAXPROCS=2, so the preflight counts as one Go process
under dev-resource-sop.md. It changes no file in the checkout. Exit status:
0 when nothing fails, 1 when a check fails, 2 for a usage or Git error. It
needs Python 3.10 or later.
"""

import argparse
from collections.abc import Sequence
from dataclasses import dataclass
import os
import re
import subprocess
import sys
import time
from typing import Literal

GO_ENV = {"GOMAXPROCS": "2"}
NEW_START = re.compile(r"^@@ -\S+ \+(\d+)")
# Git diff options that ignore user config which changes the output. Add
# -M (renames as edits) or --no-renames (both paths listed) to each call.
PLAIN_DIFF = ("diff", "--no-color", "--no-ext-diff", "--no-textconv")

Status = Literal["PASS", "FAIL", "SKIP"]


@dataclass(frozen=True, slots=True)
class Result:
    status: Status
    name: str
    detail: str = ""


@dataclass(frozen=True, slots=True)
class Targets:
    """Root-module packages to vet and lint, and nested modules to name."""
    packages: tuple[str, ...]
    nested: tuple[str, ...]


def run(cmd, cwd, extra_env=None):
    """Run cmd in cwd and return (exit code, combined output)."""
    env = dict(os.environ, **(extra_env or {}))
    try:
        proc = subprocess.run(
            cmd, cwd=cwd, env=env, stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT, text=True)
    except OSError as err:
        return 127, "cannot run %s: %s" % (cmd[0], err)
    return proc.returncode, proc.stdout


def git(repo, *args):
    code, out = run(["git", "-C", repo, *args], repo)
    if code != 0:
        raise RuntimeError("git %s failed: %s" % (" ".join(args), out))
    return out


def split_nul(text: str) -> list[str]:
    return [p for p in text.split("\0") if p]


def is_go_input(path: str) -> bool:
    """Whether a path, deleted ones included, can change the Go build."""
    return path.endswith(".go") or os.path.basename(path) in ("go.mod",
                                                              "go.sum")


def go_file_diffs(repo, merge_base) -> list[tuple[str, ...]]:
    """The paths of each changed Go file, old path first for a rename.

    Diffing both paths of a rename lets Git show it as an edit.
    """
    fields = split_nul(git(repo, *PLAIN_DIFF, "-M", "-z", "--name-status",
                           merge_base, "--", "*.go"))
    diffs, i = [], 0
    while i < len(fields):
        count = 2 if fields[i][:1] in "RC" else 1
        diffs.append(tuple(fields[i + 1:i + 1 + count]))
        i += 1 + count
    return diffs


def hunk_headers(repo, merge_base, paths, *flags) -> list[str]:
    """The @@ header lines of one file's -U0 diff from the merge base.

    Body lines start with +, - or a space, so only headers start with @@.
    """
    out = git(repo, *PLAIN_DIFF, "-M", "-U0", "--inter-hunk-context=0",
              *flags, merge_base, "--", *paths)
    return [line for line in out.splitlines() if line.startswith("@@ ")]


def blank_only_hunks(repo, merge_base) -> list[str]:
    """Rule G9: Go hunks that only add or remove blank lines.

    --ignore-blank-lines drops exactly those hunks, so they are the
    headers that disappear with it.
    """
    found = []
    for paths in go_file_diffs(repo, merge_base):
        path = paths[-1]
        kept = set(hunk_headers(repo, merge_base, paths,
                                "--ignore-blank-lines"))
        for header in hunk_headers(repo, merge_base, paths):
            if header not in kept:
                match = NEW_START.match(header)
                found.append("%s:%s" % (path, match.group(1) if match
                                        else "?"))
    return found


def go_targets(changed: Sequence[str], is_package_dir,
               nested_roots: Sequence[str]) -> Targets:
    """Where changed Go inputs live.

    A changed or deleted .go file names its folder when that folder still
    holds a package; a deleted file can break the rest of its package.
    The go tool skips testdata and folders starting with "." or "_", so
    they are not packages. A nested module (a folder with its own go.mod)
    cannot be loaded from the root module, so it is named instead.
    """
    packages, nested = set(), set()
    for path in changed:
        if not is_go_input(path):
            continue
        folder = os.path.dirname(path) or "."
        root = next((r for r in nested_roots
                     if folder == r or folder.startswith(r + "/")), None)
        if root:
            nested.add(root)
            continue
        parts = folder.split("/")
        if (path.endswith(".go") and is_package_dir(folder) and
                not any(p == "testdata" or p[:1] in "._"
                        for p in parts if p != ".")):
            packages.add(folder if folder == "." else "./" + folder)
    return Targets(tuple(sorted(packages)), tuple(sorted(nested)))


def has_go_files(repo):
    def check(folder):
        try:
            return any(f.endswith(".go")
                       for f in os.listdir(os.path.join(repo, folder)))
        except OSError:
            return False
    return check


def text_checks(repo, merge_base, changed, untracked) -> list[Result]:
    """Checks that need no Go toolchain."""
    results = [Result("FAIL" if untracked else "PASS",
                      "untracked files (run git add -N on each)",
                      "\n".join(untracked))]
    code, out = run(["git", *PLAIN_DIFF, "-M", "--check", merge_base], repo)
    results.append(Result("FAIL" if code else "PASS", "git diff --check",
                          out.strip()))
    go_files = [f for f in changed if f.endswith(".go")]
    blank = blank_only_hunks(repo, merge_base)
    results.append(Result("FAIL" if blank else "PASS",
                          "G9 blank-line-only hunks in Go files",
                          "\n".join(blank)))
    existing = [f for f in go_files if os.path.exists(os.path.join(repo, f))]
    if existing:
        code, out = run(["gofmt", "-s", "-l", *existing], repo)
        results.append(Result("FAIL" if code or out.strip() else "PASS",
                              "gofmt -s -l", out.strip()))
    return results


def go_checks(repo, merge_base, targets: Targets, skip_lint) -> list[Result]:
    """Go toolchain checks, one process at a time.

    vet and lint need changed root-module packages; build and tidy always
    run.
    """
    results = []
    if targets.nested:
        results.append(Result(
            "SKIP", "nested modules (check them from their own folder)",
            "\n".join(targets.nested)))
    steps = []
    if targets.packages:
        steps.append(("go vet", ["go", "vet", "-p=1", *targets.packages]))
    if os.path.isdir(os.path.join(repo, "cmd", "gortex")):
        steps.append(("go build", ["go", "build", "-p=1", "-o",
                                   os.devnull, "./cmd/gortex/"]))
    steps.append(("go mod tidy -diff", ["go", "mod", "tidy", "-diff"]))
    if targets.packages and skip_lint:
        results.append(Result("SKIP", "golangci-lint (--skip-lint)"))
    elif targets.packages:
        steps.append(("golangci-lint", [
            "golangci-lint", "run", "--timeout=10m", "-j", "2",
            "--new-from-rev=" + merge_base, *targets.packages]))
    for name, cmd in steps:
        started = time.monotonic()
        code, out = run(cmd, repo, GO_ENV)
        took = "%s (%.0f s)" % (name, time.monotonic() - started)
        tail = "\n".join(out.strip().splitlines()[-30:])
        results.append(Result("FAIL" if code else "PASS", took, tail))
    return results


def report(head, merge_base, results: Sequence[Result], dirty):
    """Return the summary text and the number of failing checks."""
    lines = ["Gortex preflight",
             "head: %s%s" % (head, " + uncommitted changes" if dirty else ""),
             "merge base: %s" % merge_base]
    for r in results:
        lines.append("%-4s  %s" % (r.status, r.name))
        if r.detail and r.status != "PASS":
            lines.extend("      " + d for d in r.detail.splitlines())
    fails = sum(1 for r in results if r.status == "FAIL")
    lines.append("Result: %s (%d failing)"
                 % ("FAIL" if fails else "PASS", fails))
    return "\n".join(lines), fails


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--base", required=True,
                        help="commit the upstream PR targets")
    parser.add_argument("--repo", default=".", help="Gortex checkout")
    parser.add_argument("--skip-lint", action="store_true",
                        help="skip golangci-lint (say so when you report)")
    args = parser.parse_args(argv)
    try:
        repo = git(os.path.abspath(args.repo), "rev-parse",
                   "--show-toplevel").strip()
        merge_base = git(repo, "merge-base", args.base, "HEAD").strip()
        changed = split_nul(git(repo, *PLAIN_DIFF, "--no-renames", "-z",
                                "--name-only", merge_base))
        untracked = split_nul(git(repo, "ls-files", "-z", "--others",
                                  "--exclude-standard"))
        nested_roots = [os.path.dirname(p) for p in split_nul(
            git(repo, "ls-files", "-z", "--", "*go.mod")) if "/" in p]
        dirty = bool(git(repo, "status", "--porcelain").strip())
        head = git(repo, "rev-parse", "HEAD").strip()
        results = text_checks(repo, merge_base, changed, untracked)
    except RuntimeError as err:
        print(err, file=sys.stderr)
        return 2
    if any(is_go_input(p) for p in changed):
        targets = go_targets(changed, has_go_files(repo), nested_roots)
        results += go_checks(repo, merge_base, targets, args.skip_lint)
    else:
        results.append(Result("SKIP", "Go checks (no Go or go.mod changes)"))
    text, fails = report(head, merge_base, results, dirty)
    print(text)
    return 1 if fails else 0


if __name__ == "__main__":
    sys.exit(main())
