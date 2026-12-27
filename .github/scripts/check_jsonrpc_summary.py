#!/usr/bin/env python3
"""Validate JSON-RPC compatibility test exit status and FINAL SUMMARY counts.

Normalizes ANSI escapes and Docker Compose service prefixes
(`simulator-compat-test  | ...`) and parses only the `FINAL SUMMARY` block
emitted by `tests/jsonrpc/simulator/report` so later `Total:` lines from
dual-API comparison sections cannot mask or replace the primary summary.
Fails if `FINAL SUMMARY`, `Passed`, `Total`, or `Failed` is missing, if
`Passed <= 0` or `Total <= 0`, or if `Failed > 0`.
"""

from __future__ import annotations

import re
import sys
from pathlib import Path
from typing import Sequence

ANSI_RE = re.compile(r"\x1b\[[0-9;]*[mK]")
COMPOSE_PREFIX_RE = re.compile(r"^([A-Za-z0-9_.-]+)\s*\|\s?(.*)$")
BORDER_RE = re.compile(r"^[═=]{5,}$")
PASSED_RE = re.compile(r"^\s*Passed:\s*(\d+)\s*$")
FAILED_RE = re.compile(r"^\s*Failed:\s*(\d+)\s*$")
TOTAL_RE = re.compile(r"^\s*Total:\s*(\d+)\s*$")


def _split_compose_prefix(line: str) -> tuple[str | None, str]:
    m = COMPOSE_PREFIX_RE.match(line)
    if m:
        return m.group(1), m.group(2)
    return None, line


def parse_final_summary(log_text: str) -> tuple[int | None, int | None, int | None]:
    clean = ANSI_RE.sub("", log_text)
    in_summary = False
    summary_service: str | None = None
    seen_header_border = False
    summary_lines: list[str] = []

    for raw_line in clean.splitlines():
        service, line = _split_compose_prefix(raw_line)
        stripped = line.strip()

        if not in_summary:
            if stripped == "FINAL SUMMARY":
                in_summary = True
                summary_service = service
            continue

        # Ignore interleaved log lines from other Docker Compose containers.
        if summary_service is not None and service != summary_service:
            continue

        if not seen_header_border and BORDER_RE.match(stripped):
            seen_header_border = True
            continue
        if not stripped:
            if summary_lines:
                break
            continue
        if BORDER_RE.match(stripped):
            break
        summary_lines.append(line)

    passed_count: int | None = None
    failed_count: int | None = None
    total_count: int | None = None
    for line in summary_lines:
        if m := PASSED_RE.match(line):
            passed_count = int(m.group(1))
        if m := FAILED_RE.match(line):
            failed_count = int(m.group(1))
        if m := TOTAL_RE.match(line):
            total_count = int(m.group(1))

    return passed_count, failed_count, total_count


def validate_jsonrpc_log(exit_status: int, log_text: str) -> list[str]:
    passed_count, failed_count, total_count = parse_final_summary(log_text)
    errors: list[str] = []

    if exit_status != 0:
        errors.append(f"JSON-RPC compatibility command exited with status {exit_status}")
    if passed_count is None:
        errors.append("missing `Passed:` field inside FINAL SUMMARY section")
    if failed_count is None:
        errors.append("missing `Failed:` field inside FINAL SUMMARY section")
    if total_count is None:
        errors.append("missing `Total:` field inside FINAL SUMMARY section")
    if passed_count is not None and passed_count <= 0:
        errors.append(f"FINAL SUMMARY reported {passed_count} passed tests (expected > 0)")
    if total_count is not None and total_count <= 0:
        errors.append(f"FINAL SUMMARY reported {total_count} tests executed (expected > 0)")
    if failed_count is not None and failed_count > 0:
        errors.append(f"FINAL SUMMARY reported {failed_count} failed tests")

    return errors


def main(argv: Sequence[str] | None = None) -> int:
    args = list(sys.argv[1:] if argv is None else argv)
    if len(args) != 2:
        print("usage: check_jsonrpc_summary.py <exit_status> <log_file>", file=sys.stderr)
        return 2

    exit_status = int(args[0])
    log_text = Path(args[1]).read_text(encoding="utf-8", errors="replace")
    passed_count, failed_count, total_count = parse_final_summary(log_text)
    print(
        f"JSON-RPC FINAL SUMMARY: passed={passed_count}, failed={failed_count}, "
        f"total={total_count}, exit_status={exit_status}"
    )

    errors = validate_jsonrpc_log(exit_status, log_text)
    if errors:
        for err in errors:
            print(f"ERROR: {err}", file=sys.stderr)
        return exit_status if exit_status != 0 else 1

    return 0


if __name__ == "__main__":
    sys.exit(main())
