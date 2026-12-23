#!/usr/bin/env python3
"""Dynamically discover and shard evmd Go tests for GitHub Actions.

Eliminates hardcoded package lists and test-suite regexes in delight-test.yml.
Every package with Go test files under evmd/ is discovered via `go list`, and
large multi-suite packages (e.g. ./tests/integration) are split by top-level
Test/Fuzz/Example symbols discovered via `go test -list`.

Strict invariants enforced before emitting the matrix:
  1. Every discovered test package is covered by the emitted shards.
  2. No non-split package is duplicated across shards.
  3. Every discovered top-level test in a split package appears in exactly one
     shard regex, with exact ^(...)$ anchoring.
  4. No shard is empty.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
from pathlib import Path
from typing import Iterable, Sequence

GO_TEST_FLAGS = ("-race", "-tags=test", "-mod=readonly")
DEFAULT_SPLIT_PACKAGES = ("./tests/integration",)
DEFAULT_STANDALONE_PACKAGES = ("./tests/ibc", "./tests/integration/mempool")
TOP_LEVEL_TEST_PATTERN = re.compile(r"^(Test|Fuzz|Example)\w*$")


def read_module_path(go_mod: Path) -> str:
    for line in go_mod.read_text(encoding="utf-8").splitlines():
        stripped = line.strip()
        if stripped.startswith("module "):
            parts = stripped.split()
            if len(parts) >= 2:
                return parts[1]
    raise RuntimeError(f"failed to parse module path from {go_mod}")


def to_rel_pkg(import_path: str, module_path: str) -> str:
    if import_path == module_path:
        return "."
    prefix = module_path + "/"
    if not import_path.startswith(prefix):
        raise RuntimeError(
            f"discovered package {import_path!r} does not start with module {module_path!r}"
        )
    return "./" + import_path[len(prefix) :]


def discover_test_packages(evmd_dir: Path, go_flags: Sequence[str] = GO_TEST_FLAGS) -> list[str]:
    module_path = read_module_path(evmd_dir / "go.mod")
    cmd = [
        "go",
        "list",
        *go_flags,
        "-f",
        "{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}",
        "./...",
    ]
    proc = subprocess.run(
        cmd,
        cwd=evmd_dir,
        check=True,
        capture_output=True,
        text=True,
    )
    pkgs = sorted(
        {
            to_rel_pkg(line.strip(), module_path)
            for line in proc.stdout.splitlines()
            if line.strip()
        }
    )
    if not pkgs:
        raise RuntimeError(f"no Go test packages discovered in {evmd_dir}")
    return pkgs


def discover_top_level_tests(
    evmd_dir: Path,
    pkg: str,
    go_flags: Sequence[str] = GO_TEST_FLAGS,
) -> list[str]:
    cmd = [
        "go",
        "test",
        *go_flags,
        "-list",
        "^(Test|Fuzz|Example)",
        pkg,
    ]
    proc = subprocess.run(
        cmd,
        cwd=evmd_dir,
        check=True,
        capture_output=True,
        text=True,
    )
    tests: list[str] = []
    seen: set[str] = set()
    for raw in proc.stdout.splitlines():
        line = raw.strip()
        if not line or line.startswith(("ok ", "ok\t", "? ", "?\t")):
            continue
        if TOP_LEVEL_TEST_PATTERN.match(line) and line not in seen:
            seen.add(line)
            tests.append(line)
    tests.sort()
    if not tests:
        raise RuntimeError(f"no top-level tests discovered for {pkg} in {evmd_dir}")
    return tests


def round_robin_buckets(items: Sequence[str], num_buckets: int) -> list[list[str]]:
    if num_buckets <= 0:
        raise ValueError(f"num_buckets must be positive, got {num_buckets}")
    if not items:
        return []
    count = min(num_buckets, len(items))
    buckets: list[list[str]] = [[] for _ in range(count)]
    for idx, item in enumerate(items):
        buckets[idx % count].append(item)
    return buckets


def build_anchored_regex(names: Sequence[str]) -> str:
    if not names:
        raise ValueError("cannot build regex for empty test list")
    escaped = "|".join(re.escape(name) for name in names)
    return f"^({escaped})$"


def build_shards(
    discovered_packages: Sequence[str],
    split_package_tests: dict[str, Sequence[str]],
    *,
    integration_shards: int = 4,
    precompile_shards: int = 2,
    package_shards: int = 4,
    standalone_packages: Iterable[str] = DEFAULT_STANDALONE_PACKAGES,
) -> list[dict[str, str]]:
    if not discovered_packages:
        raise ValueError("discovered_packages must not be empty")

    pkg_set = set(discovered_packages)
    if len(pkg_set) != len(discovered_packages):
        raise ValueError("discovered_packages contains duplicates")

    shards: list[dict[str, str]] = []
    assigned_non_split: list[str] = []
    assigned_split: dict[str, list[str]] = {}

    standalone_set = set(standalone_packages)
    split_set = set(split_package_tests.keys())

    # 1. Split large multi-suite packages by discovered top-level tests.
    for pkg in sorted(split_set):
        if pkg not in pkg_set:
            continue
        tests = sorted(split_package_tests[pkg])
        if not tests:
            raise ValueError(f"split package {pkg} has no discovered tests")
        if len(set(tests)) != len(tests):
            raise ValueError(f"split package {pkg} has duplicate test names")

        slug = pkg.lstrip("./").replace("/", "-") or "root"
        buckets = round_robin_buckets(tests, integration_shards)
        assigned_split[pkg] = []
        for idx, bucket in enumerate(buckets, start=1):
            regex = build_anchored_regex(bucket)
            shards.append(
                {
                    "suite": f"{slug}-{idx}",
                    "packages": pkg,
                    "args": f"-v -run='{regex}'",
                    "expected_tests": str(len(bucket)),
                }
            )
            assigned_split[pkg].extend(bucket)

    # 2. Dedicated shards for heavy standalone packages (e.g. ibc, mempool).
    for pkg in sorted(standalone_set - split_set):
        if pkg not in pkg_set:
            continue
        slug = pkg.lstrip("./").replace("tests/", "").replace("integration/", "").replace("/", "-")
        shards.append(
            {
                "suite": slug or "standalone",
                "packages": pkg,
                "args": "",
                "expected_tests": "1+",
            }
        )
        assigned_non_split.append(pkg)

    # 3. Precompile packages sharded evenly.
    precompile_pkgs = sorted(
        pkg
        for pkg in discovered_packages
        if pkg not in split_set
        and pkg not in standalone_set
        and pkg.startswith("./tests/integration/precompiles")
    )
    for idx, bucket in enumerate(round_robin_buckets(precompile_pkgs, precompile_shards), start=1):
        shards.append(
            {
                "suite": f"precompiles-{idx}",
                "packages": " ".join(bucket),
                "args": "",
                "expected_tests": "1+",
            }
        )
        assigned_non_split.extend(bucket)

    # 4. All remaining packages sharded evenly across package_shards.
    remaining_pkgs = sorted(
        pkg
        for pkg in discovered_packages
        if pkg not in split_set
        and pkg not in standalone_set
        and pkg not in precompile_pkgs
    )
    for idx, bucket in enumerate(round_robin_buckets(remaining_pkgs, package_shards), start=1):
        shards.append(
            {
                "suite": f"packages-{idx}",
                "packages": " ".join(bucket),
                "args": "",
                "expected_tests": "1+",
            }
        )
        assigned_non_split.extend(bucket)

    # Strict completeness & non-duplication verification.
    expected_non_split = pkg_set - set(assigned_split.keys())
    if len(assigned_non_split) != len(set(assigned_non_split)):
        raise AssertionError("duplicate non-split package assignment detected")
    if set(assigned_non_split) != expected_non_split:
        missing = sorted(expected_non_split - set(assigned_non_split))
        extra = sorted(set(assigned_non_split) - expected_non_split)
        raise AssertionError(
            f"package coverage mismatch: missing={missing}, extra={extra}"
        )

    for pkg, assigned_tests in assigned_split.items():
        expected_tests = sorted(split_package_tests[pkg])
        if len(assigned_tests) != len(set(assigned_tests)):
            raise AssertionError(f"duplicate test assignment in split package {pkg}")
        if sorted(assigned_tests) != expected_tests:
            missing = sorted(set(expected_tests) - set(assigned_tests))
            extra = sorted(set(assigned_tests) - set(expected_tests))
            raise AssertionError(
                f"test coverage mismatch for {pkg}: missing={missing}, extra={extra}"
            )

    if not shards:
        raise AssertionError("no shards generated")

    return shards


def render_summary(shards: Sequence[dict[str, str]], total_pkgs: int) -> str:
    lines = [
        "### Discovered `evmd` Test Shards",
        "",
        f"Total Go test packages discovered: **{total_pkgs}** across **{len(shards)}** shards.",
        "",
        "| Suite | Packages | Args |",
        "| --- | --- | --- |",
    ]
    for shard in shards:
        args = f"`{shard['args']}`" if shard["args"] else "(all package tests)"
        lines.append(f"| `{shard['suite']}` | `{shard['packages']}` | {args} |")
    lines.append("")
    return "\n".join(lines)


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--evmd-dir",
        type=Path,
        default=Path("evmd"),
        help="Path to the evmd Go module directory (default: evmd)",
    )
    parser.add_argument(
        "--integration-shards",
        type=int,
        default=4,
        help="Number of shards for split integration packages (default: 4)",
    )
    parser.add_argument(
        "--precompile-shards",
        type=int,
        default=2,
        help="Number of shards for precompile packages (default: 2)",
    )
    parser.add_argument(
        "--package-shards",
        type=int,
        default=4,
        help="Number of shards for remaining packages (default: 4)",
    )
    parser.add_argument(
        "--split-pkg",
        action="append",
        dest="split_pkgs",
        default=None,
        help="Relative package path to split by top-level tests (repeatable)",
    )
    parser.add_argument(
        "--github-output",
        type=Path,
        default=None,
        help="Optional path to $GITHUB_OUTPUT file to write matrix=<json>",
    )
    args = parser.parse_args(argv)

    split_pkgs = tuple(args.split_pkgs) if args.split_pkgs else DEFAULT_SPLIT_PACKAGES
    discovered_pkgs = discover_test_packages(args.evmd_dir)

    split_package_tests: dict[str, list[str]] = {}
    for pkg in split_pkgs:
        if pkg in discovered_pkgs:
            split_package_tests[pkg] = discover_top_level_tests(args.evmd_dir, pkg)

    shards = build_shards(
        discovered_pkgs,
        split_package_tests,
        integration_shards=args.integration_shards,
        precompile_shards=args.precompile_shards,
        package_shards=args.package_shards,
    )

    matrix_json = json.dumps({"include": shards}, separators=(",", ":"))
    if args.github_output:
        with args.github_output.open("a", encoding="utf-8") as fh:
            fh.write(f"matrix={matrix_json}\n")
    else:
        print(matrix_json)

    summary_path = os.environ.get("GITHUB_STEP_SUMMARY")
    if summary_path:
        with Path(summary_path).open("a", encoding="utf-8") as fh:
            fh.write(render_summary(shards, len(discovered_pkgs)))

    return 0


if __name__ == "__main__":
    sys.exit(main())
