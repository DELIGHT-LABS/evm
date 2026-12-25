#!/usr/bin/env python3
"""Verify parity invariants between upstream cosmos/evm and DELIGHT CI.

Checks durable invariants using Python stdlib only:
  1. Require paired workflows, with a local build baseline for v0.6 (no upstream build.yml).
  2. DELIGHT workflows must avoid `depot-*` runners and cover every
     `make <target>` invoked by the paired upstream workflow.
  3. Upstream trigger events and PR activity types, branch mappings (main -> main-{delight,xpla,maroo},
     release/** -> release/v0.*.x-{delight,xpla,maroo}), build `goarch` matrix
     targets, and required path patterns (including JSON fixtures / go:embed
     inputs) must be preserved.
  4. Require the full tagged root test, full evmd build and evmd shards to run
     unconditionally. Trace the discovery step output to the evmd matrix and make.
  5. `delight-system-test.yml` must initialize `forge-std` (via `git submodule update --init`
     or checkout `submodules:`) when declared in `.gitmodules` and pre-check
     Makefile-referenced upgrade tags.
  6. Active upstream `labeler.yml` must grant `contents: read`.
  7. Check path filters per event against upstream patterns. Flag ordered exclusions
     and branches-ignore for review instead of assuming coverage.
  8. Compare direct go test invocations and require the evmd matrix build.
  9. Require Scripts, System and JSON-RPC execution and status checks.
     Lint must cover AMRCD changes on PRs and run on merge groups.
"""

from __future__ import annotations

import argparse
import re
import shlex
import sys
from pathlib import Path
from textwrap import dedent
from typing import Sequence

WORKFLOW_PAIRS = (
    ("build.yml", "delight-build.yml"),
    ("lint.yml", "delight-lint.yml"),
    ("test.yml", "delight-test.yml"),
    ("system-test.yml", "delight-system-test.yml"),
    ("jsonrpc-compatibility.yml", "delight-jsonrpc-compatibility.yml"),
)

# 16-core upstream target intentionally replaced by 4-core sharded DELIGHT targets.
TARGET_EQUIVALENCES: dict[str, set[str]] = {
    "test-unit-cover": {"test-unit", "test-evmd"},
}

# Known upstream self-path typo aliases that map to the paired DELIGHT workflow.
WORKFLOW_SELF_PATH_ALIASES: dict[str, set[str]] = {
    "system-test.yml": {".github/workflows/test-system.yml"},
}

REQUIRED_MAIN_BRANCHES = ("main-delight", "main-xpla", "main-maroo")
REQUIRED_RELEASE_BRANCHES = (
    "release/v0.*.x-delight",
    "release/v0.*.x-xpla",
    "release/v0.*.x-maroo",
)
REQUIRED_EMBED_JSON_PATHS = ("precompiles/**/abi.json", "contracts/solidity/*.json")
REQUIRED_TEST_RUNTIME_JSON_PATHS = (
    "x/vm/types/testdata/SimpleContractHardhat.json",
    "precompiles/testutil/contracts/Counter.json",
)

MAKE_FLAGS_WITH_ARG = {"-C", "-f", "-I", "-j", "-l", "-o", "-W", "--directory", "--file", "--makefile", "--include-dir"}
MAKE_TARGET_TOKEN_RE = re.compile(r"^[a-zA-Z0-9][a-zA-Z0-9_.-]*$")
DEPOT_RUNNER_RE = re.compile(
    r"(?:^|\s)(?:-\s+)?(?:runs-on|runner|os)\s*:.*\bdepot-|^\s*-\s*['\"]?depot-|\bdepot-(?:ubuntu|macos|windows)-[A-Za-z0-9._-]+",
    re.I,
)
HARDCODED_TEST_RUN_RE = re.compile(r"-run=['\"]?\^\(Test")
UPGRADE_CHECKOUT_RE = re.compile(r"^\s*git checkout\s+(v\d+\.\d+\.\d+|\$\(V\d+_TAG\))", re.M)
GOARCH_RE = re.compile(r"^\s*(?:-\s+)?goarch\s*:\s*['\"]?([A-Za-z0-9_-]+)['\"]?\s*$")
# Let go test expand ./... with -race -tags=test so tag-only packages are included.
UNIT_COMMAND = "make test-unit PACKAGES_UNIT=./..."
EVMD_BUILD_COMMAND = "go build -race -tags=test -mod=readonly ./..."
FORGE_STD_PATH = "tests/systemtests/Counter/lib/forge-std"
DEFAULT_PR_TYPES = ("opened", "synchronize", "reopened")
TRIGGER_FILTERS = ("branches", "branches-ignore", "paths", "paths-ignore")
CATCH_ALL_IGNORE_PATTERNS = {"*", "**", "**/*"}


def extract_steps(text: str) -> list[str]:
    """Read block-style steps, aligning each first key with its sibling keys."""
    steps: list[list[str]] = []
    indent = None
    for line in text.splitlines():
        stripped = line.lstrip()
        if not stripped or stripped.startswith("#"):
            continue
        depth = len(line) - len(stripped)
        if stripped.split("#", 1)[0].rstrip() == "steps:":
            indent = depth + 2
        elif indent is not None:
            if depth < indent:
                indent = None
            elif depth == indent and stripped.startswith("- "):
                steps.append([stripped[2:]])
            elif depth >= indent + 2 and steps:
                steps[-1].append(line[indent + 2 :])
    return ["\n".join(step) for step in steps]


def mapping_values(block: str, key: str) -> dict[str, str]:
    """Read direct scalar entries under a job or step mapping."""
    values = {}
    in_block = False
    for line in block.splitlines():
        if not line.strip():
            continue
        if not line.startswith(" "):
            in_block = line.split("#", 1)[0].rstrip() == f"{key}:"
        elif in_block and re.match(r"^  [\w-]+:", line):
            name, value = line.strip().split(":", 1)
            values[name] = _strip_quotes(value)
    return values


def has_forge_std_init(text: str) -> bool:
    """Require checkout submodules or a direct update --init before the system tests."""
    for step in extract_steps(text):
        if re.search(r"(?m)^uses: *['\"]?actions/checkout@[^'\"#\s]+", step):
            if mapping_values(step, "with").get("submodules") in ("true", "recursive"):
                return True
        for cmd in extract_run_commands(step):
            try:
                tokens = shlex.split(re.split(r"&&|[;|]", cmd, maxsplit=1)[0], comments=True)
            except ValueError:
                continue
            if tokens[:2] == ["make", "test-system"]:
                return False
            if tokens[:3] != ["git", "submodule", "update"]:
                continue
            args = tokens[3:]
            options = args[: args.index("--")] if "--" in args else args
            paths = [arg for arg in args if not arg.startswith("-")]
            if "--init" in options and (not paths or FORGE_STD_PATH in paths):
                return True
    return False


def is_required(block: str, allowed_if: str | None = None) -> bool:
    """Accept default failure handling and only explicitly supported conditions."""
    for key, value in re.findall(r"^(if|continue-on-error) *:(.*)$", block, re.M):
        expected = allowed_if if key == "if" else "false"
        if _strip_quotes(value) != expected:
            return False
    return True


def required_run_steps(job: str, *, directory: str | None = None, shell: str | None = None) -> list[str]:
    """Select unconditional run steps with the expected execution context and failure handling."""
    if not is_required(dedent(job)):
        return []
    steps = []
    for step in extract_steps(job):
        if not is_required(step) or not re.search(r"^run:", step, re.M):
            continue
        settings = {
            key: _strip_quotes(value)
            for key, value in re.findall(r"^(working-directory|shell) *:(.*)$", step, re.M)
        }
        if settings.get("working-directory") == directory and settings.get("shell") == shell:
            steps.append(step)
    return steps


def has_required_commands(job: str, commands: list[str], *, shell: str | None = None) -> bool:
    return any(extract_run_commands(step) == commands for step in required_run_steps(job, shell=shell))


def has_required_unit_step(job: str) -> bool:
    return has_required_commands(job, [UNIT_COMMAND])


def has_required_lint(job: str, *, markdown: bool) -> bool:
    """The diff gate applies only to PRs. Merge groups must run the check."""
    if not is_required(dedent(job)):
        return False
    diff_ready = False
    for step in extract_steps(job):
        if re.search(r"^uses: technote-space/get-diff-action@", step, re.M):
            diff_filter = mapping_values(step, "with").get("DIFF_FILTER", "")
            if not set("AMRCD").issubset(diff_filter):
                return False
            diff_ready = is_required(step, "github.event_name == 'pull_request'") and bool(extract_diff_patterns(step))
            continue
        gate = "github.event_name != 'pull_request' || env.GIT_DIFF" if diff_ready else None
        if not is_required(step, gate):
            continue
        if markdown:
            if "DavidAnson/markdownlint-cli2-action" in extract_check_actions(step):
                return True
        elif extract_run_commands(step) == ["make lint-go"]:
            return True
    return False


def has_evmd_shard_args(job: str) -> bool:
    """Check the supported Bash-to-Make handoff, including quotes and dollar escaping."""
    for step in required_run_steps(job, shell="bash"):
        env = mapping_values(step, "env")
        if not re.fullmatch(r"\$\{\{\s*matrix\.packages\s*\}\}", env.get("PACKAGES_EVMD", "")):
            continue
        if not re.fullmatch(r"\$\{\{\s*matrix\.args\s*\}\}", env.get("EXTRA_ARGS", "")):
            continue
        # Support the current Bash pipeline only. Keep the double quotes intact so
        # multi-package shards and the trailing regex dollar survive shell and Make.
        commands = extract_run_commands(step)
        if len(commands) < 3 or commands[:2] != [
            "set -o pipefail",
            r'EXTRA_ARGS_MAKE="${EXTRA_ARGS//\$/\$\$}"',
        ]:
            continue
        words = commands[2].removesuffix(" 2>&1 | tee evmd_test_output.log").split()
        if words[:2] == ["make", "test-evmd"] and sorted(words[2:]) == [
            'EXTRA_ARGS="$EXTRA_ARGS_MAKE"',
            'PACKAGES_EVMD="$PACKAGES_EVMD"',
        ]:
            return True
    return False


INFRA_ACTIONS = {
    "actions/checkout",
    "actions/cache",
    "actions/upload-artifact",
    "actions/download-artifact",
    "technote-space/get-diff-action",
    "rokroskar/workflow-run-cleanup-action",
    "codecov/codecov-action",
    "docker/setup-buildx-action",
    "foundry-rs/foundry-toolchain",
}
USES_RE = re.compile(r"^\s*(?:-\s+)?uses\s*:\s*['\"]?([^'\"#\s]+)['\"]?")


def extract_check_actions(text: str) -> set[str]:
    """Extract non-infrastructure GitHub Actions (`owner/repo`, ref stripped) from `uses:` steps."""
    actions: set[str] = set()
    in_run_block = False
    run_block_indent = 0

    for raw in text.splitlines():
        stripped = raw.strip()
        indent = len(raw) - len(raw.lstrip(" "))
        if in_run_block:
            if not stripped:
                continue
            if indent <= run_block_indent:
                in_run_block = False
            else:
                continue
        if not stripped or stripped.startswith("#"):
            continue
        run_m = re.match(r"^(?:-\s+)?run\s*:\s*(.*)$", stripped)
        if run_m:
            if run_m.group(1).strip() in ("|", "|-", "|+", ">", ">-", ">+"):
                in_run_block = True
                run_block_indent = indent
            continue
        code = raw.split("#", 1)[0]
        if m := USES_RE.match(code):
            action = m.group(1).split("@", 1)[0]
            if action in INFRA_ACTIONS or action.startswith("actions/setup-"):
                continue
            actions.add(action)

    return actions


def extract_goarch_values(text: str) -> set[str]:
    arches: set[str] = set()
    for raw in text.splitlines():
        code = raw.split("#", 1)[0]
        if m := GOARCH_RE.match(code):
            arches.add(m.group(1))
    return arches


def has_depot_runner_reference(text: str) -> bool:
    """Detect depot-* runners in YAML runner/matrix config while ignoring comments, `name:`, and `run:`."""
    in_run_block = False
    run_block_indent = 0

    for raw in text.splitlines():
        stripped = raw.strip()
        indent = len(raw) - len(raw.lstrip(" "))

        if in_run_block:
            if not stripped:
                continue
            if indent <= run_block_indent:
                in_run_block = False
            else:
                continue

        if not stripped or stripped.startswith("#"):
            continue

        # Skip workflow/job/step display names.
        if re.match(r"^(?:-\s+)?name\s*:", stripped):
            continue

        # Skip single-line and multi-line `run:` command bodies.
        run_m = re.match(r"^(?:-\s+)?run\s*:\s*(.*)$", stripped)
        if run_m:
            val = run_m.group(1).strip()
            if val in ("|", "|-", "|+", ">", ">-", ">+"):
                in_run_block = True
                run_block_indent = indent
            continue

        code = raw.split("#", 1)[0]
        if DEPOT_RUNNER_RE.search(code):
            return True

    return False


def extract_make_targets(text: str) -> set[str]:
    targets: set[str] = set()
    for line in extract_run_commands(text):
        code = line.split("#", 1)[0]
        for segment in re.split(r"&&|\|\||[;|]", code):
            seg = segment.strip()
            if not seg:
                continue
            try:
                tokens = shlex.split(seg)
            except ValueError:
                tokens = seg.split()
            idx = 0
            while idx < len(tokens) and re.match(r"^[A-Za-z_][A-Za-z0-9_]*=", tokens[idx]):
                idx += 1
            if idx >= len(tokens) or tokens[idx] != "make":
                continue
            idx += 1
            skip_next = False
            while idx < len(tokens):
                tok = tokens[idx]
                idx += 1
                if skip_next:
                    skip_next = False
                    continue
                if tok in (">", ">>", "<", "2>&1", "1>&2", "\\") or tok.startswith((">", "2>", "1>")):
                    if tok in (">", ">>", "<"):
                        skip_next = True
                    continue
                if tok in MAKE_FLAGS_WITH_ARG:
                    skip_next = True
                    continue
                if tok.startswith("-") or "=" in tok:
                    continue
                if MAKE_TARGET_TOKEN_RE.match(tok):
                    targets.add(tok)
    return targets


def _strip_quotes(val: str) -> str:
    val = val.split("#", 1)[0].strip()
    if len(val) >= 2 and val[0] == val[-1] and val[0] in ("'", '"'):
        return val[1:-1]
    return val


def parse_on_triggers(text: str) -> dict[str, dict[str, list[str]]]:
    """Parse workflow triggers, including effective PR activity types and branch/path filters."""
    lines = text.splitlines()
    triggers: dict[str, dict[str, list[str]]] = {}
    in_on = False
    cur_event: str | None = None
    cur_key: str | None = None
    key_indent = 0

    for raw in lines:
        stripped = raw.strip()
        if not stripped or stripped.startswith("#"):
            continue
        indent = len(raw) - len(raw.lstrip(" "))

        if indent == 0:
            if stripped.startswith("on:"):
                in_on = True
                rest = stripped[3:].strip()
                if rest.startswith("[") and rest.endswith("]"):
                    for ev in rest[1:-1].split(","):
                        name = _strip_quotes(ev)
                        if name:
                            triggers[name] = {key: [] for key in TRIGGER_FILTERS}
                    in_on = False
                elif rest and not rest.startswith("#"):
                    triggers[_strip_quotes(rest)] = {key: [] for key in TRIGGER_FILTERS}
                    in_on = False
                continue
            if in_on:
                break
            continue

        if not in_on:
            continue

        if indent == 2 and ":" in stripped and not stripped.startswith("-"):
            cur_event = _strip_quotes(stripped.split(":", 1)[0])
            triggers.setdefault(cur_event, {key: [] for key in TRIGGER_FILTERS})
            cur_key = None
            continue

        if cur_event is None:
            continue

        if indent == 4 and ":" in stripped and not stripped.startswith("-"):
            key, val = stripped.split(":", 1)
            key = _strip_quotes(key)
            val = val.split("#", 1)[0].strip()
            if key in TRIGGER_FILTERS or key == "types":
                triggers[cur_event].setdefault(key, [])
                cur_key = key
                key_indent = indent
                if val.startswith("[") and val.endswith("]"):
                    for item in val[1:-1].split(","):
                        cleaned = _strip_quotes(item)
                        if cleaned:
                            triggers[cur_event][key].append(cleaned)
                    cur_key = None
                elif val:
                    triggers[cur_event][key].append(_strip_quotes(val))
                    cur_key = None
            else:
                cur_key = None
            continue

        if cur_key and indent > key_indent and stripped.startswith("- "):
            item = _strip_quotes(stripped[2:])
            if item:
                triggers[cur_event][cur_key].append(item)

    if "pull_request" in triggers:
        # Only omission uses the default activities. An explicit empty list must not pass.
        triggers["pull_request"].setdefault("types", list(DEFAULT_PR_TYPES))
    return triggers


def extract_diff_patterns(text: str) -> set[str]:
    """Extract path globs declared under `PATTERNS: |` blocks (get-diff-action)."""
    patterns: set[str] = set()
    lines = text.splitlines()
    in_patterns = False
    base_indent = 0

    for raw in lines:
        stripped = raw.strip()
        indent = len(raw) - len(raw.lstrip(" "))
        if not in_patterns:
            if stripped.startswith("PATTERNS:") and "|" in stripped:
                in_patterns = True
                base_indent = indent
            continue
        if not stripped:
            continue
        if indent <= base_indent:
            in_patterns = False
            continue
        if not stripped.startswith("#"):
            patterns.add(_strip_quotes(stripped))

    return patterns


def normalize_pattern(pattern: str) -> str:
    p = pattern.strip().removeprefix("./")
    p = p.replace("**/**.", "**/*.")
    if p == "*.toml":
        return "**/*.toml"
    return p


def pattern_is_covered(
    required: str,
    actual_patterns: set[str],
    *,
    upstream_name: str | None = None,
    delight_name: str | None = None,
) -> bool:
    norm_req = normalize_pattern(required)
    norm_actual = {normalize_pattern(p) for p in actual_patterns}
    if norm_req in norm_actual:
        return True
    # Only the paired upstream workflow self-path (and documented typo aliases) may map to delight_name.
    if norm_req.startswith(".github/workflows/"):
        if ".github/workflows/**" in norm_actual:
            return True
        if delight_name and upstream_name:
            self_paths = {f".github/workflows/{upstream_name}"} | WORKFLOW_SELF_PATH_ALIASES.get(
                upstream_name, set()
            )
            if norm_req in self_paths and f".github/workflows/{delight_name}" in norm_actual:
                return True
        return False
    # Subdirectory Go globs like `evmd/**/*.go` are covered by `**/*.go`.
    if norm_req.endswith("/*.go") and "**/*.go" in norm_actual:
        return True
    # Narrow JSON globs like `precompiles/**/abi.json` or `contracts/solidity/*.json` are covered by `**/*.json`.
    if norm_req.endswith(".json") and "**/*.json" in norm_actual:
        return True
    return False


def extract_jobs(text: str) -> dict[str, str]:
    """Split top-level `jobs:` entries into `{job_id: job_yaml_text}`."""
    jobs: dict[str, list[str]] = {}
    in_jobs = False
    cur_job: str | None = None

    for raw in text.splitlines():
        stripped = raw.strip()
        indent = len(raw) - len(raw.lstrip(" "))
        if not stripped:
            if cur_job is not None:
                jobs[cur_job].append(raw)
            continue
        if stripped.startswith("#"):
            continue
        if indent == 0:
            if stripped == "jobs:" or stripped.startswith("jobs:"):
                in_jobs = True
                cur_job = None
                continue
            if in_jobs:
                break
            continue
        if not in_jobs:
            continue
        if indent == 2 and ":" in stripped and not stripped.startswith("-"):
            cur_job = _strip_quotes(stripped.split(":", 1)[0])
            jobs[cur_job] = []
            continue
        if cur_job is not None and indent > 2:
            jobs[cur_job].append(raw)

    return {job_id: "\n".join(lines) for job_id, lines in jobs.items()}


def extract_run_commands(text: str) -> list[str]:
    """Extract shell command lines from `run:` steps (handling quotes and `\\` continuations)."""
    commands: list[str] = []
    lines = text.splitlines()
    in_block = False
    block_indent = 0
    buf = ""

    def flush_buf() -> None:
        nonlocal buf
        if buf:
            commands.append(buf)
            buf = ""

    for raw in lines:
        stripped = raw.strip()
        indent = len(raw) - len(raw.lstrip(" "))
        if in_block:
            if not stripped:
                flush_buf()
                continue
            if indent <= block_indent:
                flush_buf()
                in_block = False
            else:
                if not stripped.startswith("#"):
                    if buf:
                        buf = f"{buf} {stripped}"
                    else:
                        buf = stripped
                    if buf.endswith("\\"):
                        buf = buf[:-1].rstrip()
                    else:
                        flush_buf()
                continue

        if not stripped or stripped.startswith("#"):
            continue

        # Match `run:` or `- run:` step keys.
        m = re.match(r"^(?:-\s+)?run:\s*(.*)$", stripped)
        if not m:
            continue
        val = m.group(1).strip()
        if val.split("#", 1)[0].strip() in ("|", "|-", "|+", ">", ">-", ">+"):
            in_block = True
            block_indent = indent
        elif val and not val.startswith("#"):
            cleaned = _strip_quotes(val)
            if cleaned:
                commands.append(cleaned)

    flush_buf()
    return commands


def extract_go_commands(text: str, subcommand: str) -> set[tuple[str, tuple[str, ...]]]:
    """Compare direct run commands in their step directory, without evaluating shell expressions."""
    commands = set()
    # Keep a step's working-directory with its run block, regardless of key order.
    for step in re.split(r"(?m)(?=^ +- +[\w-]+:)", text):
        match = re.search(r"(?m)^ *(?:- +)?working-directory: *(.*)$", step)
        directory = _strip_quotes(match.group(1)) if match else "."
        for line in extract_run_commands(step):
            if "go" not in line:
                continue
            lexer = shlex.shlex(line, posix=True, punctuation_chars=";&|")
            lexer.whitespace_split = True
            try:
                tokens = list(lexer)
            except ValueError:
                continue  # Not a self-contained shell line.
            start = 0
            for i, token in enumerate(tokens + [";"]):
                if token not in (";", "&&", "||", "|", "&"):
                    continue
                while start < i and re.match(r"^[A-Za-z_]\w*=", tokens[start]):
                    start += 1
                if tokens[start : start + 2] == ["go", subcommand]:
                    commands.add((directory, tuple(tokens[start + 2 : i])))
                start = i + 1
    return commands


def has_evmd_build(job: str) -> bool:
    """Require a direct matrix build ending in the evmd package, with no failure masking."""
    if not re.search(r"^    runs-on: \$\{\{ matrix\.runner \}\} *$", job, re.M):
        return False
    for step in required_run_steps(job, directory="evmd", shell="bash"):
        if mapping_values(step, "env").get("GOARCH") != "${{ matrix.goarch }}":
            continue
        commands = extract_run_commands(step)
        if len(commands) != 2 or not re.fullmatch(r'BINARY_NAME="[^"]+"', commands[0]):
            continue
        build = commands[1]
        if re.search(r"[;&|]", build):
            continue
        try:
            tokens = shlex.split(build, comments=True)
        except ValueError:
            continue
        if tokens[:2] != ["go", "build"]:
            continue
        remaining = iter(tokens[2:])
        for arg in remaining:
            if arg in ("-o", "-ldflags", "-tags", "-gcflags", "-asmflags", "-mod", "-modfile", "-p"):
                next(remaining, None)
            elif arg == "./cmd/evmd" and next(remaining, None) is None:
                return True
    return False


def job_needs(job: str) -> set[str]:
    """Read a job's scalar, inline list or block list of prerequisite jobs."""
    items = []
    in_needs = False
    for line in dedent(job).splitlines():
        if line.startswith("needs:"):
            value = line.partition(":")[2].split("#", 1)[0].strip()
            if value:
                return {_strip_quotes(item) for item in value.removeprefix("[").removesuffix("]").split(",")}
            in_needs = True
        elif in_needs and line.strip():
            if not line.startswith("  - "):
                break
            items.append(_strip_quotes(line[4:]))
    return set(items)


def check_discovery_matrix(discover: str, evmd: str) -> list[str]:
    """Follow the required producer step through job outputs to the consumer strategy."""
    errors = []
    command = 'python3 .github/scripts/discover_evmd_shards.py --github-output "$GITHUB_OUTPUT"'
    producers = set()
    for step in required_run_steps(discover):
        step_id = re.search(r"^id: *(.*)$", step, re.M)
        if step_id and extract_run_commands(step) == [command]:
            producers.add(_strip_quotes(step_id.group(1)))
    if not producers:
        errors.append(
            'delight-test.yml required discover step must invoke .github/scripts/discover_evmd_shards.py '
            'with --github-output "$GITHUB_OUTPUT" and have an id'
        )
    output = mapping_values(dedent(discover), "outputs").get("matrix", "")
    ref = re.fullmatch(r"\$\{\{\s*steps\.([\w-]+)\.outputs\.matrix\s*\}\}", output)
    if not ref or ref.group(1) not in producers:
        errors.append("delight-test.yml discover.outputs.matrix must reference the discovery step's outputs.matrix")

    if "discover" not in job_needs(evmd):
        errors.append("delight-test.yml evmd.needs must include discover")
    matrix = mapping_values(dedent(evmd), "strategy").get("matrix", "")
    if not re.fullmatch(r"\$\{\{\s*fromJson\(\s*needs\.discover\.outputs\.matrix\s*\)\s*\}\}", matrix, re.I):
        errors.append("delight-test.yml evmd.strategy.matrix must use fromJson(needs.discover.outputs.matrix)")
    return errors


def targets_are_covered(required_targets: set[str], actual_targets: set[str]) -> bool:
    for target in required_targets:
        if target in actual_targets:
            continue
        equiv = TARGET_EQUIVALENCES.get(target)
        if equiv and equiv.issubset(actual_targets):
            continue
        return False
    return True


def check_triggers_and_paths(
    upstream_name: str,
    delight_name: str,
    upstream_text: str,
    delight_text: str,
) -> list[str]:
    errors: list[str] = []
    up_on = parse_on_triggers(upstream_text)
    dl_on = parse_on_triggers(delight_text)

    up_patterns = extract_diff_patterns(upstream_text)
    for event, up_cfg in sorted(up_on.items()):
        if event not in dl_on:
            errors.append(f"{delight_name} is missing upstream trigger event `{event}` from {upstream_name}")
            continue

        dl_cfg = dl_on[event]
        if event in ("pull_request", "push"):
            if not (up_patterns or up_cfg["paths"] or up_cfg["paths-ignore"]):
                for key in ("paths", "paths-ignore"):
                    if dl_cfg[key]:
                        errors.append(
                            f"{delight_name} `on.{event}.{key}` requires review: "
                            f"{upstream_name} has no path restriction for `{event}`"
                        )
            # Presence in a set cannot prove inclusion after an ordered exclusion.
            for key in ("branches", "paths"):
                for pattern in dl_cfg[key]:
                    if pattern.startswith("!"):
                        errors.append(
                            f"{delight_name} `on.{event}.{key}` requires review for `{pattern}`: "
                            "ordered exclusions and re-inclusions are not evaluated"
                        )
            if dl_cfg["branches-ignore"]:
                errors.append(
                    f"{delight_name} `on.{event}.branches-ignore` requires review: "
                    f"cannot prove required branch coverage with {dl_cfg['branches-ignore']}"
                )

        dl_branches = set(dl_cfg["branches"])

        if event == "pull_request":
            for activity in sorted(set(up_cfg["types"]) - set(dl_cfg["types"])):
                errors.append(f"{delight_name} `on.pull_request.types` is missing `{activity}` from {upstream_name}")
            if dl_branches:
                for b in (*REQUIRED_MAIN_BRANCHES, *REQUIRED_RELEASE_BRANCHES):
                    if b not in dl_branches:
                        errors.append(f"{delight_name} `on.pull_request.branches` is missing `{b}`")
        elif event == "push":
            up_branches = set(up_cfg["branches"])
            if "main" in up_branches:
                for b in REQUIRED_MAIN_BRANCHES:
                    if b not in dl_branches:
                        errors.append(f"{delight_name} `on.push.branches` is missing `{b}`")
            if any(b.startswith("release/") for b in up_branches):
                for b in REQUIRED_RELEASE_BRANCHES:
                    if b not in dl_branches:
                        errors.append(f"{delight_name} `on.push.branches` is missing `{b}`")

    # Verify required path coverage for upstream workflows that filter by paths or get-diff-action.
    if up_patterns or any(cfg["paths"] for cfg in up_on.values()):
        dl_diff_patterns = extract_diff_patterns(delight_text)
        needs_job_scoped_check = False

        for event in ("pull_request", "push"):
            if event not in dl_on or event not in up_on:
                continue
            up_paths = up_patterns.union(up_on[event]["paths"])
            dl_ignore = set(dl_on[event].get("paths-ignore", []))
            if dl_ignore:
                catch_all = bool({normalize_pattern(p) for p in dl_ignore} & CATCH_ALL_IGNORE_PATTERNS)
                for req in sorted(up_paths):
                    if catch_all or pattern_is_covered(
                        req,
                        dl_ignore,
                        upstream_name=upstream_name,
                        delight_name=delight_name,
                    ):
                        errors.append(
                            f"{delight_name} `on.{event}.paths-ignore` excludes upstream path pattern `{req}` "
                            f"from {upstream_name}"
                        )
            dl_event_paths = set(dl_on[event]["paths"])
            if dl_event_paths:
                for req in sorted(up_paths):
                    if not pattern_is_covered(
                        req,
                        dl_event_paths,
                        upstream_name=upstream_name,
                        delight_name=delight_name,
                    ):
                        errors.append(
                            f"{delight_name} `on.{event}` does not cover upstream path pattern `{req}` from {upstream_name}"
                        )
            elif dl_diff_patterns:
                needs_job_scoped_check = True

        # When DELIGHT relies on job-level PATTERNS without workflow-level paths, verify that
        # each upstream job's (PATTERNS, make targets, check actions) are jointly satisfied by a single DELIGHT job.
        if needs_job_scoped_check:
            up_jobs = extract_jobs(upstream_text)
            dl_jobs = extract_jobs(delight_text)
            dl_job_specs = [
                (
                    extract_diff_patterns(jtext),
                    extract_make_targets(jtext),
                    extract_check_actions(jtext),
                )
                for jtext in dl_jobs.values()
            ]
            for up_job_id, up_jtext in sorted(up_jobs.items()):
                up_jpatterns = extract_diff_patterns(up_jtext)
                if not up_jpatterns:
                    continue
                up_jtargets = extract_make_targets(up_jtext)
                up_jactions = extract_check_actions(up_jtext)
                matched = False
                for dl_jpatterns, dl_jtargets, dl_jactions in dl_job_specs:
                    if not targets_are_covered(up_jtargets, dl_jtargets):
                        continue
                    if not up_jactions.issubset(dl_jactions):
                        continue
                    # A DELIGHT job without PATTERNS runs unconditionally, covering all patterns.
                    if not dl_jpatterns or all(
                        pattern_is_covered(
                            req,
                            dl_jpatterns,
                            upstream_name=upstream_name,
                            delight_name=delight_name,
                        )
                        for req in up_jpatterns
                    ):
                        matched = True
                        break
                if not matched:
                    errors.append(
                        f"{delight_name} has no single job covering PATTERNS, make targets, and check actions "
                        f"of upstream {upstream_name} job `{up_job_id}`"
                    )

    return errors


def check_parity(repo_root: Path) -> list[str]:
    errors: list[str] = []
    wf_dir = repo_root / ".github" / "workflows"
    if not wf_dir.is_dir():
        return [f"missing workflows directory: {wf_dir}"]

    # 1. Paired workflows: both must exist, avoid depot-* runners, cover make targets, triggers, and paths.
    for upstream_name, delight_name in WORKFLOW_PAIRS:
        upstream_path = wf_dir / upstream_name
        delight_path = wf_dir / delight_name

        if not delight_path.is_file():
            errors.append(f"missing DELIGHT workflow: {delight_path.relative_to(repo_root)}")
            continue
        if upstream_path.is_file():
            upstream_text = upstream_path.read_text(encoding="utf-8")
        elif upstream_name == "build.yml":
            # v0.6 ships only delight-build.yml. Keep checking dispatch and unrestricted pushes.
            upstream_text = "on:\n  workflow_dispatch:\n  push:\n    branches: [main, release/**]\n"
        else:
            errors.append(f"missing upstream workflow: {upstream_path.relative_to(repo_root)}")
            continue
        delight_text = delight_path.read_text(encoding="utf-8")

        if has_depot_runner_reference(delight_text):
            errors.append(f"{delight_name} references a depot-* runner")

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
                f"from {upstream_name} (found: {sorted(delight_targets)})"
            )

        # A make target alone does not establish equivalence for new upstream flags or packages.
        upstream_tests = extract_go_commands(upstream_text, "test")
        delight_tests = extract_go_commands(delight_text, "test")
        for directory, args in sorted(upstream_tests - delight_tests):
            command = shlex.join(("go", "test", *args))
            errors.append(
                f"{delight_name} requires review: missing direct `{command}` in `{directory}` "
                f"from {upstream_name}. Match it or document and check equivalent coverage."
            )

        upstream_actions = extract_check_actions(upstream_text)
        delight_actions = extract_check_actions(delight_text)
        for action in sorted(upstream_actions - delight_actions):
            errors.append(
                f"{delight_name} is missing upstream check action `{action}` "
                f"from {upstream_name} (found: {sorted(delight_actions)})"
            )

        errors.extend(check_triggers_and_paths(upstream_name, delight_name, upstream_text, delight_text))

        if upstream_name == "lint.yml":
            jobs = extract_jobs(delight_text)
            for name in ("golangci", "markdown"):
                if not has_required_lint(jobs.get(name, ""), markdown=name == "markdown"):
                    errors.append(
                        f"{delight_name} {name} job must enforce lint on matching PRs and merge groups "
                        "with DIFF_FILTER covering AMRCD"
                    )

        if upstream_name == "build.yml":
            build = extract_jobs(delight_text).get("build", "")
            if not has_evmd_build(build):
                errors.append(
                    f"{delight_name} build job must run `go build` targeting `./cmd/evmd` in `evmd` for the matrix"
                )
            up_arches = extract_goarch_values(upstream_text) | {"amd64", "arm64"}
            matrix = re.search(r"^      matrix:\n        include:\n((?:          .*(?:\n|$))+)", build, re.M)
            dl_arches = extract_goarch_values(matrix.group(1)) if matrix else set()
            missing_arches = sorted(up_arches - dl_arches)
            if missing_arches:
                errors.append(
                    f"{delight_name} is missing upstream build goarch(es) from {upstream_name}: {missing_arches}"
                )

    # 2. Dynamic sharding & go:embed path invariants in delight-test.yml.
    delight_test = wf_dir / "delight-test.yml"
    if delight_test.is_file():
        dt_text = delight_test.read_text(encoding="utf-8")
        jobs = extract_jobs(dt_text)
        if not has_required_commands(jobs.get("scripts", ""), ["make test-scripts"]):
            errors.append("delight-test.yml scripts job must run make test-scripts unconditionally and propagate failures")
        if not has_required_unit_step(jobs.get("unit", "")):
            errors.append(
                f"delight-test.yml unit job requires an unconditional standalone `{UNIT_COMMAND}` step "
                "with the default shell, working directory and failure handling"
            )
        if not has_required_commands(jobs.get("unit", ""), ["make test-fuzz"]):
            errors.append("delight-test.yml unit job must run make test-fuzz unconditionally and propagate failures")
        build_steps = required_run_steps(jobs.get("discover", ""), directory="evmd")
        if not any(extract_run_commands(step) == [EVMD_BUILD_COMMAND] for step in build_steps):
            errors.append(
                f"delight-test.yml discover job must run `{EVMD_BUILD_COMMAND}` unconditionally "
                "in evmd and propagate failures"
            )
        evmd_job = jobs.get("evmd", "")
        errors.extend(check_discovery_matrix(jobs.get("discover", ""), evmd_job))
        if not has_evmd_shard_args(evmd_job):
            errors.append(
                "delight-test.yml requires an unconditional evmd Bash step with pipefail passing "
                "matrix.packages and matrix.args to make test-evmd as quoted PACKAGES_EVMD and EXTRA_ARGS "
                "via EXTRA_ARGS_MAKE with escaped dollars"
            )
        if HARDCODED_TEST_RUN_RE.search(dt_text):
            errors.append("delight-test.yml must not contain hardcoded `-run='^(Test...` regexes")

        dt_on = parse_on_triggers(dt_text)
        for event in ("pull_request", "push"):
            event_paths = set(dt_on.get(event, {}).get("paths", []))
            if event_paths:
                for json_path in (*REQUIRED_EMBED_JSON_PATHS, *REQUIRED_TEST_RUNTIME_JSON_PATHS):
                    if not pattern_is_covered(json_path, event_paths, delight_name="delight-test.yml"):
                        errors.append(
                            f"delight-test.yml `on.{event}.paths` is missing JSON test input `{json_path}`"
                        )

    # 3. JSON-RPC FINAL SUMMARY guard in delight-jsonrpc-compatibility.yml.
    delight_rpc = wf_dir / "delight-jsonrpc-compatibility.yml"
    if delight_rpc.is_file():
        rpc_job = extract_jobs(delight_rpc.read_text(encoding="utf-8")).get("compatibility", "")
        # The summary checker must receive the actual make status and the same log.
        rpc_commands = [
            "set +e",
            "make test-rpc-compat > test_output.log 2>&1",
            "test_status=$?",
            "set -e",
            "cat test_output.log",
            'python3 .github/scripts/check_jsonrpc_summary.py "$test_status" test_output.log',
        ]
        if not has_required_commands(rpc_job, rpc_commands, shell="bash"):
            errors.append(
                "delight-jsonrpc-compatibility.yml compatibility job must invoke .github/scripts/check_jsonrpc_summary.py "
                "with the exit status and log from make test-rpc-compat in one required step"
            )

    # 4. System test go:embed paths, submodule & upgrade tag pre-check guard.
    delight_sys = wf_dir / "delight-system-test.yml"
    if delight_sys.is_file():
        sys_text = delight_sys.read_text(encoding="utf-8")
        system_job = extract_jobs(sys_text).get("system", "")
        if not has_required_commands(system_job, ["make test-system"]):
            errors.append(
                "delight-system-test.yml system job must run make test-system unconditionally and propagate failures"
            )
        sys_on = parse_on_triggers(sys_text)
        for event in ("pull_request", "push"):
            event_paths = set(sys_on.get(event, {}).get("paths", []))
            if event_paths:
                for embed_path in REQUIRED_EMBED_JSON_PATHS:
                    if not pattern_is_covered(embed_path, event_paths, delight_name="delight-system-test.yml"):
                        errors.append(
                            f"delight-system-test.yml `on.{event}.paths` is missing go:embed input `{embed_path}`"
                        )
        gitmodules = repo_root / ".gitmodules"
        if gitmodules.is_file() and FORGE_STD_PATH in gitmodules.read_text(encoding="utf-8"):
            if not has_forge_std_init(system_job):
                errors.append("delight-system-test.yml must initialize forge-std submodule")
        makefile = repo_root / "Makefile"
        if makefile.is_file() and UPGRADE_CHECKOUT_RE.search(makefile.read_text(encoding="utf-8")):
            if "git rev-parse" not in sys_text:
                errors.append("delight-system-test.yml must pre-check Makefile upgrade tags")

    # 5. Active upstream labeler.yml permissions check.
    labeler = wf_dir / "labeler.yml"
    if labeler.is_file() and "contents: read" not in labeler.read_text(encoding="utf-8"):
        errors.append("labeler.yml must grant `contents: read`")

    return errors


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repo-root", type=Path, default=Path("."))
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
