#!/usr/bin/env python3
"""Run one exhaustive package/test partition without changing test budgets."""

import argparse
import json
import math
import os
import re
import subprocess
import sys
import time
import zipfile
from pathlib import Path
from statistics import median

RACE_SHARDS = {"store": 6, "indexer": 12, "mcp": 3}
RACE_TIMINGS_PATH = Path(__file__).with_name("ci-race-timings.json")
PLAIN_SHARDS = {"indexer": 3}
PLAIN_WINDOWS_SHARDS = {"indexer": 4}
PLAIN_TIMINGS_PATH = Path(__file__).with_name("ci-plain-timings.json")
NAME_BUNDLE = 32
WINDOWS_COMMAND_BUDGET = 30000
TEST_EXECUTION_BUDGET_SECONDS = 45 * 60
RACE_PACKAGES = {
    "store": "/internal/graph/store_sqlite",
    "indexer": "/internal/indexer",
    "mcp": "/internal/mcp",
}
PLAIN_PACKAGES = {
    "indexer": "/internal/indexer",
    "mcp": "/internal/mcp",
}


def capture(command):
    return subprocess.check_output(command, text=True, encoding="utf-8")


def test_names(output):
    names = []
    for line in output.splitlines():
        if line.startswith(("Test", "Example", "Fuzz")):
            if not line.isidentifier():
                raise ValueError(f"unexpected test census line: {line!r}")
            names.append(line)
    if not names or len(names) != len(set(names)):
        raise ValueError("compiled test census must be nonempty and unique")
    return sorted(names)


def exact_pattern(names):
    # Factoring shared prefixes keeps Windows' process command line below its
    # limit. Anchors apply only to top-level names; Go runs all their subtests.
    trie = {}
    for name in names:
        node = trie
        for char in name:
            node = node.setdefault(char, {})
        node[""] = {}

    def render(node):
        suffixes = {}
        for char, child in sorted(node.items()):
            if char:
                suffixes.setdefault(render(child), []).append(char)
        alternatives = []
        for suffix, chars in suffixes.items():
            prefix = (re.escape(chars[0]) if len(chars) == 1 else
                      "[" + "".join(re.escape(char) for char in chars) + "]")
            alternatives.append(prefix + suffix)
        if not alternatives:
            return ""
        body = alternatives[0] if len(alternatives) == 1 else "(?:" + "|".join(alternatives) + ")"
        return "(?:" + body + ")?" if "" in node else body

    return "^(?:" + render(trie) + ")$"


def plan_shards(names, bundle_size=NAME_BUNDLE, shard_count=3):
    # Small adjacent bundles share enough prefixes for Windows command lines,
    # while round-robin assignment spreads name families across every runner.
    # Capacity limits keep the top-level case counts balanced to one case.
    targets = [len(names) // shard_count + (index < len(names) % shard_count)
               for index in range(shard_count)]
    assignments = [[] for _ in range(shard_count)]
    index = 0
    for start in range(0, len(names), bundle_size):
        bundle = names[start:start + bundle_size]
        while bundle:
            count = min(len(bundle), targets[index] - len(assignments[index]))
            assignments[index].extend(bundle[:count])
            bundle = bundle[count:]
            index = (index + 1) % shard_count
    assignments = [sorted(assignment) for assignment in assignments]
    if any(not assignment for assignment in assignments):
        raise ValueError("every shard must have at least one compiled test")
    patterns = [exact_pattern(assignment) for assignment in assignments]
    # Fail closed on omissions, overlaps, or a regex that selects a different
    # shard. This also covers Example functions and Fuzz seed corpora.
    for name in names:
        matches = [index for index, pattern in enumerate(patterns)
                   if re.fullmatch(pattern, name)]
        expected = [index for index, assignment in enumerate(assignments)
                    if name in assignment]
        if len(matches) != 1 or matches != expected:
            raise ValueError(f"non-exhaustive or overlapping shard assignment: {name}")
    return assignments, patterns


def read_race_timings(path, package):
    try:
        timings = json.loads(path.read_text())
    except FileNotFoundError:
        return "missing timing file"
    except OSError as error:
        return f"unreadable timing file: {error.strerror}"
    except (ValueError, UnicodeError):
        return "malformed timing JSON"
    if not isinstance(timings, dict):
        return "wrong timing shape: expected package object"
    if package not in timings:
        return "no entry for package in timing file"
    entries = timings[package]
    if not isinstance(entries, dict) or not entries:
        return "wrong timing shape: expected nonempty test object"
    for seconds in entries.values():
        if (type(seconds) not in (int, float) or seconds < 0
                or seconds > sys.float_info.max
                or not math.isfinite(seconds)):
            return "wrong timing shape: expected finite nonnegative seconds"
    return entries


def plan_duration_shards(names, timings, shard_count):
    default_seconds = median(timings.values())
    # Go reports centiseconds; rounded-zero cases still need a weight.
    weights = {name: max(0.005, timings.get(name, default_seconds))
               for name in names}
    assignments = [[] for _ in range(shard_count)]
    predicted = [0.0] * shard_count
    for name in sorted(names, key=lambda name: (-weights[name], name)):
        index = min(range(shard_count),
                    key=lambda index: (predicted[index],
                                       len(assignments[index])))
        assignments[index].append(name)
        predicted[index] += weights[name]
    if any(not assignment for assignment in assignments):
        raise ValueError("every shard must have at least one compiled test")
    return [sorted(shard) for shard in assignments], predicted


def command_units(command):
    return len(subprocess.list2cmdline(command).encode("utf-16-le")) // 2


def planned_command_units(command):
    # Leave room for the longer remaining-budget flag used by split commands.
    return command_units(["-timeout=2700.000s" if arg == "-timeout=45m" else arg
                          for arg in command])


def plan_shard_commands(names, census_prefix, test_prefix, package,
                        windows_api=None, shard_count=3, timings=None):
    # Keep existing membership when it fits. Larger adjacent bundles retain
    # exact coverage and balance while factoring more shared name prefixes.
    if windows_api is None:
        windows_api = os.name == "nt"
    if timings is not None:
        assignments, predicted = plan_duration_shards(
            names, timings, shard_count)
        chunks = [
            bounded_patterns(shard, census_prefix, test_prefix, package)
            if windows_api else [exact_pattern(shard)]
            for shard in assignments
        ]
        return assignments, chunks, None, predicted
    bundle_size = NAME_BUNDLE
    while True:
        assignments, patterns = plan_shards(names, bundle_size, shard_count)
        commands = [prefix + [flag, pattern, package]
                    for pattern in patterns
                    for prefix, flag in ((census_prefix, "-list"), (test_prefix, "-run"))]
        if not windows_api or all(planned_command_units(command) <= WINDOWS_COMMAND_BUDGET
                                  for command in commands):
            return (assignments, [[pattern] for pattern in patterns],
                    bundle_size, None)
        if bundle_size >= len(names):
            # Preserve this balanced assignment. Splitting invocations does not
            # move tests between runners or increase their execution budget.
            chunks = [bounded_patterns(assignment, census_prefix, test_prefix, package)
                      for assignment in assignments]
            return assignments, chunks, bundle_size, None
        bundle_size = min(bundle_size * 2, len(names))


def bounded_patterns(names, census_prefix, test_prefix, package):
    pattern = exact_pattern(names)
    commands = [prefix + [flag, pattern, package]
                for prefix, flag in ((census_prefix, "-list"), (test_prefix, "-run"))]
    if all(planned_command_units(command) <= WINDOWS_COMMAND_BUDGET for command in commands):
        return [pattern]
    if len(names) == 1:
        raise ValueError("one compiled test cannot fit Windows command budget: " + names[0])
    middle = len(names) // 2
    return (bounded_patterns(names[:middle], census_prefix, test_prefix, package)
            + bounded_patterns(names[middle:], census_prefix, test_prefix, package))


def write_manifest(path, manifest):
    path.write_text(json.dumps(manifest, indent=2) + "\n")


def run_commands(commands, manifest, manifest_path):
    # Only oversized Windows shards have multiple commands. One deadline covers
    # all chunks, including Go startup between them; no chunk receives a new 45m.
    deadline = time.monotonic() + TEST_EXECUTION_BUDGET_SECONDS
    manifest["executed_commands"] = []
    try:
        for command in commands:
            actual = list(command)
            remaining = deadline - time.monotonic()
            if len(commands) > 1:
                if remaining <= 0:
                    raise ValueError("aggregate test execution budget exhausted")
                actual[actual.index("-timeout=45m")] = f"-timeout={remaining:.3f}s"
            units = guard_command(actual)
            manifest["executed_commands"].append({"command": actual, "utf16_units": units})
            write_manifest(manifest_path, manifest)
            if len(commands) > 1:
                subprocess.run(actual, check=True, timeout=remaining)
            else:
                subprocess.run(actual, check=True)
    finally:
        write_manifest(manifest_path, manifest)


def guard_command(command):
    # Reserve room for Go's own test-binary flags and path below CreateProcess's
    # 32,767 UTF-16 code-unit limit on Windows. Other platforms do not use
    # CreateProcess. Never drop names to make an argument fit.
    units = command_units(command)
    if os.name == "nt" and units > WINDOWS_COMMAND_BUDGET:
        raise ValueError(f"factored test command exceeds Windows budget: {units}")
    # Leave headroom below Linux's 128 KiB single-argument limit.
    if os.name != "nt" and "-run" in command:
        pattern = command[command.index("-run") + 1]
        size = len(os.fsencode(pattern))
        if size > 120 * 1024:
            raise ValueError(
                f"test -run argument exceeds 120 KiB budget: {size} bytes")
    return units


def parse_pass_durations(output):
    """Group top-level PASS durations by package, taking duplicate maxima."""
    packages = {}
    pending = {}
    for line in output.splitlines():
        # Actions prefixes each output line with an RFC3339 timestamp.
        text = re.sub(r"^\ufeff?\d{4}-\d\d-\d\dT\S+ ", "", line)
        passed = re.fullmatch(
            r"--- PASS: ((?:Test|Example|Fuzz)\w+) \((\d+(?:\.\d+)?)s\)",
            text)
        if passed:
            name, seconds = passed.groups()
            pending[name] = max(pending.get(name, 0.0), float(seconds))
        summary = re.match(r"^(ok|FAIL)[ \t]+(\S+)\t", text)
        if summary:
            status, package = summary.groups()
            if status == "ok":
                entries = packages.setdefault(package, {})
                for name, seconds in pending.items():
                    entries[name] = max(entries.get(name, 0.0), seconds)
            pending = {}
    return packages


def assemble_timing_refresh(logs, package_groups):
    """Use Linux race and Windows plain jobs; return JSON or an error."""
    jobs = {"race": {}, "plain": {}}
    for path, output in sorted(logs.items()):
        # Step folders duplicate the numbered, top-level full job logs.
        match = re.fullmatch(
            r"\d+_(test|test-platform) "
            r"\((ubuntu-latest|windows-latest), [^,]+, "
            r"([a-z]+(?:-\d+)?)\)\.txt", path)
        if not match:
            continue
        job_id, platform, partition = match.groups()
        if (job_id, platform) == ("test", "ubuntu-latest"):
            jobs["race"][partition] = output
        elif (job_id, platform) == ("test-platform", "windows-latest"):
            jobs["plain"][partition] = output

    refreshed = {}
    for mode, coverage in package_groups.items():
        selected = jobs[mode]
        if not selected:
            return f"logs zip has no needed {mode} test jobs"
        shards = RACE_SHARDS if mode == "race" else PLAIN_WINDOWS_SHARDS
        paths = RACE_PACKAGES if mode == "race" else PLAIN_PACKAGES
        expected = {f"{family}-{index}": paths[family]
                    for family, count in shards.items()
                    for index in range(count)}
        missing = expected.keys() - selected.keys()
        if missing:
            return f"{mode}: missing shard jobs: {', '.join(sorted(missing))}"
        packages = {package: {} for package in coverage}
        for partition, suffix in expected.items():
            parsed = parse_pass_durations(selected[partition])
            package = next(
                (name for name in coverage if name.endswith(suffix)), None)
            if package not in parsed:
                return f"{mode}: {partition} has no ok summary for {package}"
            for name, seconds in parsed[package].items():
                previous = packages[package].get(name, 0.0)
                packages[package][name] = max(previous, seconds)
        for package, entries in packages.items():
            if not entries:
                return f"{mode}: zero top-level PASS tests for {package}"
        refreshed[mode] = json.dumps(
            packages, indent=2, sort_keys=True, allow_nan=False) + "\n"
    return refreshed


def update_timings(logs_path):
    paths = {"race": RACE_TIMINGS_PATH, "plain": PLAIN_TIMINGS_PATH}
    coverage = {mode: json.loads(path.read_text(encoding="utf-8"))
                for mode, path in paths.items()}
    with zipfile.ZipFile(logs_path) as archive:
        logs = {name: archive.read(name).decode("utf-8-sig", errors="replace")
                for name in archive.namelist()
                if "/" not in name and name.endswith(".txt")}
    refreshed = assemble_timing_refresh(logs, coverage)
    if isinstance(refreshed, str):
        raise ValueError(refreshed)
    # Assemble and validate both files before writing either one.
    for mode, path in paths.items():
        path.write_text(refreshed[mode], encoding="utf-8")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--partition", default=os.environ.get("TEST_PARTITION"), required=False)
    parser.add_argument("--dry-run", action="store_true")
    parser.add_argument("--manifest", type=Path, default=Path("test-selection.json"))
    parser.add_argument("--update-timings", type=Path, metavar="LOGS.zip")
    args = parser.parse_args()
    if args.update_timings is not None:
        update_timings(args.update_timings)
        return
    windows = os.environ.get("TEST_WINDOWS", "false") == "true"
    race = (os.environ.get("TEST_RACE", "false" if windows else "true")
            == "true")
    plain_shards = PLAIN_WINDOWS_SHARDS if windows else PLAIN_SHARDS
    shards = RACE_SHARDS if race else plain_shards
    paths = RACE_PACKAGES if race else PLAIN_PACKAGES
    valid = ({"remaining"} | (paths.keys() - shards.keys())
             | {f"{family}-{index}" for family, count in shards.items()
                for index in range(count)})
    if args.partition not in valid:
        parser.error(f"partition must be one of {sorted(valid)}")
    module = capture(["go", "list", "-m"]).strip()
    packages = capture(["go", "list", "./..."]).splitlines()
    if not packages or len(packages) != len(set(packages)):
        raise ValueError("package census must be nonempty and unique")
    package_partitions = {package: next((name for name, suffix in paths.items()
                                        if package == module + suffix), "remaining")
                          for package in packages}
    family = args.partition.split("-", 1)[0]
    selected = [package for package, partition in package_partitions.items() if partition == family]
    if not selected:
        raise ValueError(f"no packages selected for {args.partition}")
    manifest = {"partition": args.partition, "packages": package_partitions, "selected_packages": selected}
    command = ["go", "test"]
    if race:
        command += ["-race", "-timeout=45m", "-coverprofile=coverage.out"]
    else:
        command += (["-v"] if windows else []) + ["-timeout=45m"]
    if race and family in shards:
        command += ["-v"]
    if family in shards:
        if len(selected) != 1:
            raise ValueError("a test shard must own exactly one package")
        census_command = (["go", "test"] + (["-race"] if race else [])
                          + ["-list", ".", selected[0]])
        names = test_names(capture(census_command))
        timing_path = RACE_TIMINGS_PATH if race else PLAIN_TIMINGS_PATH
        timings = read_race_timings(timing_path, selected[0])
        manifest["assignment"] = "count"
        if isinstance(timings, str):
            print(f"::warning::{selected[0]}: {timings}", flush=True)
        if not isinstance(timings, dict):
            timings = None
        shard_plan = plan_shard_commands(
            names, census_command[:-3], command, selected[0],
            shard_count=shards[family], timings=timings)
        assignments, pattern_chunks, bundle_size, predicted = shard_plan
        if predicted is not None:
            manifest.update(assignment="duration", predicted_seconds=[
                round(seconds, 2) for seconds in predicted])
        # Verify the Python-generated expressions with Go's own test matcher.
        # The per-platform compiled census is the authority for every shard.
        for index, chunks in enumerate(pattern_chunks):
            matched = []
            for pattern in chunks:
                guard_command(census_command[:-3] + ["-list", pattern, selected[0]])
                guard_command(command + ["-run", pattern, selected[0]])
                matched.extend(test_names(capture(census_command[:-3] + ["-list", pattern, selected[0]])))
            if sorted(matched) != assignments[index] or len(matched) != len(set(matched)):
                raise ValueError(f"Go matcher disagrees with shard {index}")
        index = int(args.partition.rsplit("-", 1)[1])
        commands = [command + ["-run", pattern] + selected for pattern in pattern_chunks[index]]
        manifest.update(census=names, shards=assignments, pattern_chunks=pattern_chunks,
                        name_bundle=bundle_size, shard_count=shards[family])
        if all(len(chunks) == 1 for chunks in pattern_chunks):
            manifest["patterns"] = [chunks[0] for chunks in pattern_chunks]
        print(f"{selected[0]}: {len(names)} compiled tests/examples/fuzz seeds; "
              f"shards={[len(shard) for shard in assignments]}; selected={index}", flush=True)
    else:
        commands = [command + selected]
    units = [guard_command(command) for command in commands]
    manifest["commands"] = commands
    manifest["commands_utf16_units"] = units
    if len(commands) > 1:
        manifest["aggregate_test_execution_budget_seconds"] = TEST_EXECUTION_BUDGET_SECONDS
    if len(commands) == 1:
        manifest["command"] = commands[0]
        manifest["command_utf16_units"] = units[0]
    write_manifest(args.manifest, manifest)
    print(f"Running {len(selected)} packages in {args.partition}; command units={units}", flush=True)
    if not args.dry_run:
        run_commands(commands, manifest, args.manifest)


if __name__ == "__main__":
    try:
        main()
    except (ValueError, OSError, zipfile.BadZipFile,
            subprocess.CalledProcessError, subprocess.TimeoutExpired) as error:
        print(f"CI test partition failed: {error}", file=sys.stderr)
        sys.exit(1)
