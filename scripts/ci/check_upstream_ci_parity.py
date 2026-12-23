#!/usr/bin/env python3
"""Verify parity between upstream cosmos/evm workflows and DELIGHT CI workflows.

Detects silent CI drift on upstream syncs and new release branches:
  1. DELIGHT workflows must not use private `depot-*` runners.
  2. `delight-test.yml` must use dynamic shard discovery (no hardcoded Test* regexes).
  3. Every `make <target>` invoked by upstream `build`, `lint`, `test`,
     `system-test`, and `jsonrpc-compatibility` workflows must be covered by the
     corresponding `delight-*.yml` workflow (or an explicit documented equivalence).
  4. `delight-jsonrpc-compatibility.yml` must enforce exit-code, Total > 0, and Failed == 0.
  5. `delight-system-test.yml` must initialize forge-std submodule when declared
     in `.gitmodules` and verify Makefile-referenced upgrade tags before running.
  6. Active upstream `labeler.yml` must grant `contents: read`.
"""

from __future__ import annotations

import argparse
import re
import sys
from pathlib import Path
from typing import Sequence

WORKFLOW_PAIRS = (
    ("build.yml", "delight-build.yml"),
    ("lint.yml", "delight-lint.yml"),
    ("test.yml", "delight-test.yml"),
    ("system-test.yml", "delight-system-test.yml"),
    ("jsonrpc-compatibility.yml", "delight-jsonrpc-compatibility.yml"),
)

# Documented equivalences where a 16-core upstream target is intentionally
# replaced by 4-core sharded DELIGHT targets.
TARGET_EQUIVALENCES: dict[str, set[str]] = {
    "test-unit-cover": {"test-unit", "test-evmd"},
}

MAKE_TARGET_RE = re.compile(r"\bmake\s+([a-zA-Z0-9][a-zA-Z0-9_.-]*)")
DEPOT_RUNNER_RE = re.compile(r"runs-on:\s*depot-")
HARDCODED_TEST_RUN_RE = re.compile(r"-run=['\"]?\^\(Test")


def extract_make_targets(text: str) -> set[str]:
    targets: set[str] = set()
    for line in text.splitlines():
        stripped = line.strip()
        if stripped.startswith("#"):
            continue
        for match in MAKE_TARGET_RE.finditer(line):
            target = match.group(1)
            if not target.startswith("-"):
                targets.add(target)
    return targets


def check_parity(repo_root: Path) -> list[str]:
    errors: list[str] = []
    wf_dir = repo_root / ".github" / "workflows"

    if not wf_dir.is_dir():
        return [f"missing workflows directory: {wf_dir}"]

    # 1. Verify paired DELIGHT workflows exist, avoid depot-* runners, and cover
    #    all upstream `make <target>` commands.
    for upstream_name, delight_name in WORKFLOW_PAIRS:
        upstream_path = wf_dir / upstream_name
        delight_path = wf_dir / delight_name

        if not delight_path.is_file():
            errors.append(f"missing DELIGHT workflow: {delight_path.relative_to(repo_root)}")
            continue

        delight_text = delight_path.read_text(encoding="utf-8")

        if DEPOT_RUNNER_RE.search(delight_text):
            errors.append(f"{delight_name} references a depot-* runner")

        if not upstream_path.is_file():
            continue

        upstream_text = upstream_path.read_text(encoding="utf-8")
        upstream_targets = extract_make_targets(upstream_text)
        delight_targets = extract_make_targets(delight_text)

        for target in sorted(upstream_targets):
            if target in delight_targets:
                continue
            equiv = TARGET_EQUIVALENCES.get(target)
            if equiv and equiv.issubset(delight_targets):
                continue
            errors.append(
                f"{delight_name} is missing upstream target `make {target}` "
                f"from {upstream_name} (found in delight: {sorted(delight_targets)})"
            )

    # 2. Dynamic sharding invariant in delight-test.yml.
    delight_test_path = wf_dir / "delight-test.yml"
    if delight_test_path.is_file():
        dt_text = delight_test_path.read_text(encoding="utf-8")
        if "discover_evmd_shards.py" not in dt_text:
            errors.append("delight-test.yml must use scripts/ci/discover_evmd_shards.py")
        if HARDCODED_TEST_RUN_RE.search(dt_text):
            errors.append("delight-test.yml must not contain hardcoded `-run='^(Test...` regexes")

    # 3. JSON-RPC false-green guard in delight-jsonrpc-compatibility.yml.
    delight_rpc_path = wf_dir / "delight-jsonrpc-compatibility.yml"
    if delight_rpc_path.is_file():
        rpc_text = delight_rpc_path.read_text(encoding="utf-8")
        if "test_status" not in rpc_text:
            errors.append("delight-jsonrpc-compatibility.yml must verify command exit code")
        if "total_count" not in rpc_text:
            errors.append("delight-jsonrpc-compatibility.yml must verify Total > 0 tests executed")
        if "failed_count" not in rpc_text:
            errors.append("delight-jsonrpc-compatibility.yml must verify Failed == 0")

    # 4. System test submodule & tag pre-check guard.
    delight_sys_path = wf_dir / "delight-system-test.yml"
    gitmodules_path = repo_root / ".gitmodules"
    if delight_sys_path.is_file():
        sys_text = delight_sys_path.read_text(encoding="utf-8")
        if gitmodules_path.is_file():
            gm_text = gitmodules_path.read_text(encoding="utf-8")
            if "tests/systemtests/Counter/lib/forge-std" in gm_text:
                if "tests/systemtests/Counter/lib/forge-std" not in sys_text:
                    errors.append(
                        "delight-system-test.yml must initialize tests/systemtests/Counter/lib/forge-std submodule"
                    )
        makefile_path = repo_root / "Makefile"
        if makefile_path.is_file():
            mk_text = makefile_path.read_text(encoding="utf-8")
            if re.search(r"^\s*git checkout\s+(v0\.\d+\.\d+|\$\(V\d+_TAG\))", mk_text, re.M):
                if "git rev-parse" not in sys_text:
                    errors.append(
                        "delight-system-test.yml should pre-check required upgrade tags referenced by Makefile"
                    )

    # 5. Active upstream labeler.yml permissions check.
    labeler_path = wf_dir / "labeler.yml"
    if labeler_path.is_file():
        labeler_text = labeler_path.read_text(encoding="utf-8")
        if "contents: read" not in labeler_text:
            errors.append("labeler.yml must grant `contents: read` alongside `pull-requests: write`")

    return errors


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--repo-root",
        type=Path,
        default=Path("."),
        help="Repository root directory (default: .)",
    )
    args = parser.parse_args(argv)

    errors = check_parity(args.repo_root.resolve())
    if errors:
        print("Upstream CI parity check FAILED:", file=sys.stderr)
        for err in errors:
            print(f"  - {err}", file=sys.stderr)
        return 1

    print("Upstream CI parity check PASSED.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
