#!/usr/bin/env python3
"""Dynamically discover and shard evmd Go tests for GitHub Actions.

Discovers every Go package under evmd/ via `go list` and splits large
multi-suite packages (./tests/integration) by top-level Test/Fuzz/Example
symbols via `go test -list`. Enforces complete, duplicate-free coverage before
emitting the Actions matrix JSON.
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
SPLIT_PACKAGES = ("./tests/integration",)
STANDALONE_PACKAGES = ("./tests/ibc", "./tests/integration/mempool")
INTEGRATION_SHARDS = 4
PRECOMPILE_SHARDS = 2
PACKAGE_SHARDS = 4
TOP_LEVEL_TEST_RE = re.compile(r"^(Test|Fuzz|Example)\w*$")


def read_module_path(go_mod: Path) -> str:
    for line in go_mod.read_text(encoding="utf-8").splitlines():
        parts = line.strip().split()
        if len(parts) >= 2 and parts[0] == "module":
            return parts[1]
    raise RuntimeError(f"failed to parse module path from {go_mod}")


def to_rel_pkg(import_path: str, module_path: str) -> str:
    if import_path == module_path:
        return "."
    prefix = module_path + "/"
    if not import_path.startswith(prefix):
        raise RuntimeError(f"package {import_path!r} outside module {module_path!r}")
    return "./" + import_path[len(prefix) :]


def _run_go(cmd: Sequence[str], cwd: Path) -> str:
    try:
        proc = subprocess.run(cmd, cwd=cwd, check=True, capture_output=True, text=True)
    except subprocess.CalledProcessError as exc:
        if exc.stdout:
            print(exc.stdout, file=sys.stderr, end="" if exc.stdout.endswith("\n") else "\n")
        if exc.stderr:
            print(exc.stderr, file=sys.stderr, end="" if exc.stderr.endswith("\n") else "\n")
        raise
    return proc.stdout


def discover_test_packages(evmd_dir: Path) -> list[str]:
    module_path = read_module_path(evmd_dir / "go.mod")
    # go test runs its default vet checks on directly named packages even without test files.
    cmd = ["go", "list", *GO_TEST_FLAGS, "./..."]
    stdout = _run_go(cmd, evmd_dir)
    pkgs = sorted({to_rel_pkg(line.strip(), module_path) for line in stdout.splitlines() if line.strip()})
    if not pkgs:
        raise RuntimeError(f"no Go packages discovered in {evmd_dir}")
    return pkgs


def discover_top_level_tests(evmd_dir: Path, pkg: str) -> list[str]:
    cmd = ["go", "test", *GO_TEST_FLAGS, "-list", "^(Test|Fuzz|Example)", pkg]
    stdout = _run_go(cmd, evmd_dir)
    tests = sorted(
        {
            line
            for raw in stdout.splitlines()
            if (line := raw.strip())
            and not line.startswith(("ok ", "ok\t", "? ", "?\t"))
            and TOP_LEVEL_TEST_RE.match(line)
        }
    )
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


def build_shards(
    discovered_packages: Sequence[str],
    split_package_tests: dict[str, Sequence[str]],
    *,
    integration_shards: int = INTEGRATION_SHARDS,
    precompile_shards: int = PRECOMPILE_SHARDS,
    package_shards: int = PACKAGE_SHARDS,
    standalone_packages: Iterable[str] = STANDALONE_PACKAGES,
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
    split_set = set(split_package_tests)

    # 1. Split large multi-suite packages by discovered top-level tests.
    for pkg in sorted(split_set & pkg_set):
        tests = sorted(split_package_tests[pkg])
        if not tests or len(set(tests)) != len(tests):
            raise ValueError(f"split package {pkg} has empty or duplicate test list")
        slug = pkg.lstrip("./").replace("/", "-") or "root"
        assigned_split[pkg] = []
        for idx, bucket in enumerate(round_robin_buckets(tests, integration_shards), start=1):
            regex = "^(" + "|".join(re.escape(name) for name in bucket) + ")$"
            shards.append({"suite": f"{slug}-{idx}", "packages": pkg, "args": f"-v -run='{regex}'"})
            assigned_split[pkg].extend(bucket)

    # 2. Dedicated shards for heavy standalone packages.
    for pkg in sorted((standalone_set - split_set) & pkg_set):
        slug = pkg.lstrip("./").replace("tests/", "").replace("integration/", "").replace("/", "-")
        shards.append({"suite": slug or "standalone", "packages": pkg, "args": ""})
        assigned_non_split.append(pkg)

    # 3. Precompile packages sharded evenly.
    precompile_pkgs = sorted(
        p for p in discovered_packages
        if p not in split_set and p not in standalone_set and p.startswith("./tests/integration/precompiles")
    )
    for idx, bucket in enumerate(round_robin_buckets(precompile_pkgs, precompile_shards), start=1):
        shards.append({"suite": f"precompiles-{idx}", "packages": " ".join(bucket), "args": ""})
        assigned_non_split.extend(bucket)

    # 4. All remaining packages sharded evenly.
    precompile_set = set(precompile_pkgs)
    remaining_pkgs = sorted(
        p for p in discovered_packages
        if p not in split_set and p not in standalone_set and p not in precompile_set
    )
    for idx, bucket in enumerate(round_robin_buckets(remaining_pkgs, package_shards), start=1):
        shards.append({"suite": f"packages-{idx}", "packages": " ".join(bucket), "args": ""})
        assigned_non_split.extend(bucket)

    # Strict completeness & non-duplication verification.
    expected_non_split = pkg_set - set(assigned_split)
    if len(assigned_non_split) != len(set(assigned_non_split)) or set(assigned_non_split) != expected_non_split:
        raise AssertionError("non-split package coverage mismatch or duplication")
    for pkg, got in assigned_split.items():
        if len(got) != len(set(got)) or sorted(got) != sorted(split_package_tests[pkg]):
            raise AssertionError(f"split test coverage mismatch for {pkg}")
    if not shards:
        raise AssertionError("no shards generated")

    return shards


def render_summary(shards: Sequence[dict[str, str]], total_pkgs: int) -> str:
    rows = [
        "### Discovered `evmd` Test Shards",
        "",
        f"Total Go packages discovered: **{total_pkgs}** across **{len(shards)}** shards.",
        "",
        "| Suite | Packages | Args |",
        "| --- | --- | --- |",
    ]
    for s in shards:
        args = f"`{s['args']}`" if s["args"] else "(all package tests)"
        rows.append(f"| `{s['suite']}` | `{s['packages']}` | {args} |")
    return "\n".join(rows) + "\n"


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--evmd-dir", type=Path, default=Path("evmd"))
    parser.add_argument("--github-output", type=Path, default=None)
    args = parser.parse_args(argv)

    discovered_pkgs = discover_test_packages(args.evmd_dir)
    split_tests = {
        pkg: discover_top_level_tests(args.evmd_dir, pkg)
        for pkg in SPLIT_PACKAGES
        if pkg in discovered_pkgs
    }
    shards = build_shards(discovered_pkgs, split_tests)
    matrix_json = json.dumps({"include": shards}, separators=(",", ":"))

    if args.github_output:
        with args.github_output.open("a", encoding="utf-8") as fh:
            fh.write(f"matrix={matrix_json}\n")
    else:
        print(matrix_json)

    if summary_path := os.environ.get("GITHUB_STEP_SUMMARY"):
        with Path(summary_path).open("a", encoding="utf-8") as fh:
            fh.write(render_summary(shards, len(discovered_pkgs)))

    return 0


if __name__ == "__main__":
    sys.exit(main())
