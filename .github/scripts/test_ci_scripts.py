"""Unit tests for DELIGHT CI shard discovery, parity checks, and JSON-RPC summary validation."""

from __future__ import annotations

import contextlib
import io
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

SCRIPTS_DIR = Path(__file__).resolve().parent
if str(SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_DIR))

import check_jsonrpc_summary as jsonrpc  # noqa: E402
import check_upstream_ci_parity as parity  # noqa: E402
import discover_evmd_shards as discover  # noqa: E402


class TestCIScripts(unittest.TestCase):
    def test_discovery_lists_all_tagged_packages(self) -> None:
        # CI Parity has no setup-go step. Check the exact selection even without Go.
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "go.mod").write_text("module example.org/evmd\n", encoding="utf-8")
            with mock.patch.object(discover, "_run_go", return_value="example.org/evmd\n") as run:
                self.assertEqual(discover.discover_test_packages(root), ["."])
                run.assert_called_once_with(["go", "list", "-race", "-tags=test", "-mod=readonly", "./..."], root)

    @unittest.skipUnless(shutil.which("go"), "Go is needed for the temporary discovery module")
    def test_discovery_matrix_includes_packages_without_tests(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            files = {
                "go.mod": "module example.org/evmd\n\ngo 1.22\n",
                "main.go": "package evmd\n",
                "config/config.go": "//go:build test\n\npackage config\n",
                "consumer/consumer_test.go": 'package consumer\nimport _ "example.org/evmd/config"\n',
                "tests/integration/suite_test.go": (
                    'package integration\nimport "testing"\n'
                    'func TestFirst(t *testing.T) {}\nfunc TestSecond(t *testing.T) {}\n'
                ),
            }
            for name, body in files.items():
                path = root / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text(body, encoding="utf-8")
            stdout = io.StringIO()
            with mock.patch.dict(os.environ, GOWORK="off", GITHUB_STEP_SUMMARY=""), contextlib.redirect_stdout(stdout):
                self.assertEqual(discover.main(["--evmd-dir", tmp]), 0)
            shards = json.loads(stdout.getvalue())["include"]
            packages = [pkg for shard in shards for pkg in shard["packages"].split()]
            self.assertTrue(all(shard["packages"].split() for shard in shards))
            self.assertEqual(set(packages), {".", "./config", "./consumer", "./tests/integration"})
            self.assertCountEqual([p for p in packages if p != "./tests/integration"], [".", "./config", "./consumer"])
            self.assertTrue(all(not s["args"] for s in shards if s["packages"] != "./tests/integration"))
            filters = [s["args"] for s in shards if s["packages"] == "./tests/integration"]
            for name in ("TestFirst", "TestSecond"):
                self.assertEqual(sum(name in args for args in filters), 1)

    def test_build_shards_covers_all_packages_and_tests(self) -> None:
        pkgs = [
            ".",
            "./cmd/evmd/cmd",
            "./tests/ibc",
            "./tests/integration",
            "./tests/integration/ante",
            "./tests/integration/balance_handler",
            "./tests/integration/eip7702",
            "./tests/integration/eips",
            "./tests/integration/mempool",
            "./tests/integration/precompiles/bank",
            "./tests/integration/precompiles/bech32",
            "./tests/integration/precompiles/common",
            "./tests/integration/precompiles/distribution",
            "./tests/integration/precompiles/erc20",
            "./tests/integration/precompiles/gov",
            "./tests/integration/precompiles/ics20",
            "./tests/integration/precompiles/slashing",
            "./tests/integration/precompiles/staking",
            "./tests/integration/precompiles/werc20",
            "./tests/ledger",
            "./tests/network",
        ]
        integration_tests = [
            "TestBackend",
            "TestEIP712TestSuite",
            "TestERC20GenesisTestSuite",
            "TestERC20KeeperTestSuite",
            "TestERC20PrecompileIntegrationTestSuite",
            "TestFeeMarketKeeperTestSuite",
            "TestGenesisTestSuite",
            "TestIBCCallback",
            "TestIBCKeeperTestSuite",
            "TestIterateContracts",
            "TestKVIndexer",
            "TestKeeperTestSuite",
            "TestLedgerTestSuite",
            "TestMsgEthereumTxDispatchedByAnotherMsg",
            "TestNestedEVMExtensionCallSuite",
            "TestVmAnteTestSuite",
        ]

        shards = discover.build_shards(pkgs, {"./tests/integration": integration_tests})

        split_shards = [s for s in shards if s["packages"] == "./tests/integration"]
        self.assertEqual(len(split_shards), 4)
        for test_name in integration_tests:
            matches = [
                s["suite"]
                for s in split_shards
                if (m := re.search(r"-run='([^']+)'", s["args"])) and re.match(m.group(1), test_name)
            ]
            self.assertEqual(len(matches), 1, f"{test_name} matched {matches}")

        non_split = [p for s in shards if s["packages"] != "./tests/integration" for p in s["packages"].split()]
        self.assertEqual(sorted(non_split), sorted(p for p in pkgs if p != "./tests/integration"))

    def test_build_shards_picks_up_new_upstream_targets(self) -> None:
        shards = discover.build_shards(
            ["./tests/integration", "./tests/new_upstream_module"],
            {"./tests/integration": ["TestExisting", "TestBrandNew"]},
        )
        all_pkgs = {p for s in shards for p in s["packages"].split()}
        self.assertIn("./tests/new_upstream_module", all_pkgs)
        self.assertTrue(any("TestBrandNew" in s["args"] for s in shards))

    def test_build_shards_rejects_empty_inputs(self) -> None:
        with self.assertRaisesRegex(ValueError, "must not be empty"):
            discover.build_shards([], {})
        with self.assertRaisesRegex(ValueError, "empty or duplicate"):
            discover.build_shards(["./tests/integration"], {"./tests/integration": []})

    def test_to_rel_pkg(self) -> None:
        self.assertEqual(discover.to_rel_pkg("github.com/cosmos/evm/evmd", "github.com/cosmos/evm/evmd"), ".")
        self.assertEqual(
            discover.to_rel_pkg("github.com/cosmos/evm/evmd/tests/ibc", "github.com/cosmos/evm/evmd"),
            "./tests/ibc",
        )

    def test_run_go_prints_diagnostics_to_stderr_on_failure(self) -> None:
        err = subprocess.CalledProcessError(
            returncode=1,
            cmd=["go", "list", "./..."],
            output="partial stdout",
            stderr="evmd/main.go:10: undefined: BrokenSymbol",
        )
        captured = io.StringIO()
        with mock.patch("subprocess.run", side_effect=err), contextlib.redirect_stderr(captured):
            with self.assertRaises(subprocess.CalledProcessError):
                discover._run_go(["go", "list", "./..."], Path("."))
        self.assertIn("partial stdout", captured.getvalue())
        self.assertIn("undefined: BrokenSymbol", captured.getvalue())

    def test_parity_detects_matrix_depot_runner_and_ignores_non_runner_fields(self) -> None:
        matrix_with_depot = (
            "jobs:\n"
            "  build:\n"
            "    runs-on: ${{ matrix.runner }}\n"
            "    strategy:\n"
            "      matrix:\n"
            "        include:\n"
            "          - goarch: amd64\n"
            "            runner: depot-ubuntu-22.04-4\n"
        )
        multiline_list_depot = (
            "jobs:\n"
            "  test:\n"
            "    runs-on:\n"
            "      - depot-ubuntu-24.04-16\n"
        )
        matrix_os_depot = (
            "jobs:\n"
            "  test:\n"
            "    runs-on: ${{ matrix.os }}\n"
            "    strategy:\n"
            "      matrix:\n"
            "        os:\n"
            "          - ubuntu-24.04\n"
            "          - depot-ubuntu-24.04-8\n"
        )
        non_runner_fields = (
            "name: Migrate off depot-ubuntu-22.04-4\n"
            "jobs:\n"
            "  build:\n"
            "    name: Replace depot-ubuntu-24.04-16 runner\n"
            "    # previously used depot-ubuntu-24.04-16\n"
            "    runs-on: ubuntu-24.04\n"
            "    steps:\n"
            "      - name: Note migration from depot-ubuntu-22.04-4\n"
            "        run: |\n"
            "          echo 'migrated off depot-ubuntu-22.04-4'\n"
            "      - run: echo depot-ubuntu-24.04-16\n"
        )
        self.assertTrue(parity.has_depot_runner_reference(matrix_with_depot))
        self.assertTrue(parity.has_depot_runner_reference(multiline_list_depot))
        self.assertTrue(parity.has_depot_runner_reference(matrix_os_depot))
        self.assertTrue(parity.has_depot_runner_reference("runs-on: [\"depot-ubuntu-24.04-16\"]\n"))
        self.assertTrue(parity.has_depot_runner_reference("os: [ubuntu-24.04, depot-custom-4]\n"))
        self.assertFalse(parity.has_depot_runner_reference(non_runner_fields))
        self.assertTrue(parity.pattern_is_covered("precompiles/**/abi.json", {"**/*.json"}))
        self.assertTrue(parity.pattern_is_covered("contracts/solidity/*.json", {"**/*.json"}))
        self.assertTrue(parity.pattern_is_covered("x/vm/types/testdata/SimpleContractHardhat.json", {"**/*.json"}))

    def test_parity_workflow_self_path_substitution_scope(self) -> None:
        rpc_actual = {".github/workflows/delight-jsonrpc-compatibility.yml"}
        self.assertTrue(
            parity.pattern_is_covered(
                ".github/workflows/jsonrpc-compatibility.yml",
                rpc_actual,
                upstream_name="jsonrpc-compatibility.yml",
                delight_name="delight-jsonrpc-compatibility.yml",
            )
        )
        self.assertFalse(
            parity.pattern_is_covered(
                ".github/workflows/shared-rpc.yml",
                rpc_actual,
                upstream_name="jsonrpc-compatibility.yml",
                delight_name="delight-jsonrpc-compatibility.yml",
            )
        )
        self.assertFalse(
            parity.pattern_is_covered(
                ".github/workflows/**",
                rpc_actual,
                upstream_name="jsonrpc-compatibility.yml",
                delight_name="delight-jsonrpc-compatibility.yml",
            )
        )
        self.assertTrue(
            parity.pattern_is_covered(
                ".github/workflows/shared-rpc.yml",
                {".github/workflows/**"},
                upstream_name="jsonrpc-compatibility.yml",
                delight_name="delight-jsonrpc-compatibility.yml",
            )
        )
        self.assertTrue(
            parity.pattern_is_covered(
                ".github/workflows/test-system.yml",
                {".github/workflows/delight-system-test.yml"},
                upstream_name="system-test.yml",
                delight_name="delight-system-test.yml",
            )
        )
        self.assertFalse(
            parity.pattern_is_covered(
                ".github/workflows/test-system.yml",
                rpc_actual,
                upstream_name="jsonrpc-compatibility.yml",
                delight_name="delight-jsonrpc-compatibility.yml",
            )
        )

    def test_parity_passes_on_this_repo(self) -> None:
        repo_root = Path(__file__).resolve().parents[2]
        self.assertEqual(parity.check_parity(repo_root), [])

    def test_parity_detects_missing_upstream_triggers_branches_and_paths(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            wf = root / ".github" / "workflows"
            wf.mkdir(parents=True)

            # v0.6 has no upstream build.yml. The DELIGHT build must still run.
            (wf / "delight-build.yml").write_text("on:\n  push:\n    branches:\n      - main-delight\n", encoding="utf-8")

            (wf / "lint.yml").write_text(
                "on:\n  pull_request:\n  merge_group:\njobs:\n  l:\n    steps:\n      - run: make -C . lint-go lint-extra\n",
                encoding="utf-8",
            )
            (wf / "delight-lint.yml").write_text(
                "on:\n  pull_request:\n    branches:\n      - main-xpla\njobs:\n  l:\n    runs-on: depot-ubuntu-24.04-8\n    steps:\n      - run: make lint-go\n",
                encoding="utf-8",
            )

            (wf / "test.yml").write_text(
                "on:\n  pull_request:\n  merge_group:\n  push:\n    branches:\n      - main\n      - release/**\n"
                "jobs:\n  t:\n    steps:\n      - with:\n          PATTERNS: |\n            **/**.go\n            **/**.sol\n"
                "      - run: |\n          make test-unit-cover\n          make test-fuzz\n",
                encoding="utf-8",
            )
            (wf / "delight-test.yml").write_text(
                "on:\n  pull_request:\n    branches:\n      - main-xpla\n    paths:\n      - '**/*.go'\n"
                "      - 'precompiles/**/abi.json'\n      - 'contracts/solidity/*.json'\n"
                "  push:\n    branches:\n      - main-xpla\n    paths:\n      - '**/*.go'\n"
                "      - 'precompiles/**/abi.json'\n      - 'contracts/solidity/*.json'\n"
                "jobs:\n  t:\n    steps:\n      - run: |\n          make test-unit\n          make test-evmd\n          -run='^(TestFoo)'\n",
                encoding="utf-8",
            )

            (wf / "system-test.yml").write_text("on:\n  pull_request:\njobs:\n  s:\n    steps:\n      - run: make test-system\n", encoding="utf-8")
            (wf / "delight-system-test.yml").write_text(
                "on:\n  pull_request:\n    paths:\n      - '**/*.go'\njobs:\n  s:\n    steps:\n      - run: make test-system\n",
                encoding="utf-8",
            )

            (wf / "jsonrpc-compatibility.yml").write_text(
                "on:\n  pull_request:\n    paths:\n      - '.github/workflows/jsonrpc-compatibility.yml'\n"
                "jobs:\n  j:\n    steps:\n      - run: make test-rpc-compat\n",
                encoding="utf-8",
            )
            # Wrong workflow self-path (delight-lint.yml), script in paths, and echo-only command in run:.
            (wf / "delight-jsonrpc-compatibility.yml").write_text(
                "on:\n  pull_request:\n    paths:\n      - '.github/workflows/delight-lint.yml'\n"
                "      - '.github/scripts/check_jsonrpc_summary.py'\n"
                "jobs:\n  j:\n    steps:\n      - run: |\n          make test-rpc-compat\n"
                "          echo python3 .github/scripts/check_jsonrpc_summary.py \"$test_status\" test_output.log\n",
                encoding="utf-8",
            )

            (wf / "labeler.yml").write_text("permissions:\n  pull-requests: write\n", encoding="utf-8")
            (root / ".gitmodules").write_text("path = tests/systemtests/Counter/lib/forge-std\n", encoding="utf-8")
            (root / "Makefile").write_text("\tgit checkout v1.2.0\n", encoding="utf-8")

            joined = "\n".join(parity.check_parity(root))
            for expected in (
                "delight-build.yml build job must run",
                "depot-* runner",
                "missing upstream trigger event `merge_group`",
                "`on.pull_request.branches` is missing `main-delight`",
                "`on.pull_request.branches` is missing `release/v0.*.x-delight`",
                "`on.push.branches` is missing `main-delight`",
                "make lint-extra",
                "does not cover upstream path pattern `**/**.sol`",
                "does not cover upstream path pattern `.github/workflows/jsonrpc-compatibility.yml`",
                "missing JSON test input `x/vm/types/testdata/SimpleContractHardhat.json`",
                "missing JSON test input `precompiles/testutil/contracts/Counter.json`",
                "delight-system-test.yml `on.pull_request.paths` is missing go:embed input `precompiles/**/abi.json`",
                "delight-system-test.yml `on.pull_request.paths` is missing go:embed input `contracts/solidity/*.json`",
                "make test-fuzz",
                "must invoke .github/scripts/discover_evmd_shards.py",
                "fromJson(needs.discover.outputs.matrix)",
                "must invoke .github/scripts/check_jsonrpc_summary.py",
                "hardcoded `-run=",
                "forge-std",
                "upgrade tags",
                "contents: read",
            ):
                self.assertIn(expected, joined)

    def test_parity_detects_missing_build_goarch(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            wf = root / ".github" / "workflows"
            wf.mkdir(parents=True)

            (wf / "build.yml").write_text(
                "on:\n  workflow_dispatch:\n  push:\n    branches:\n      - main\n"
                "jobs:\n  build:\n    strategy:\n      matrix:\n        include:\n"
                "          - goarch: amd64\n          - goarch: arm64\n",
                encoding="utf-8",
            )
            (wf / "delight-build.yml").write_text(
                "on:\n  workflow_dispatch:\n  push:\n    branches:\n"
                "      - main-delight\n      - main-xpla\n      - main-maroo\n"
                "jobs:\n  build:\n    runs-on: ubuntu-24.04\n    strategy:\n      matrix:\n        include:\n"
                "          - goarch: amd64\n",
                encoding="utf-8",
            )
            for up, dl in (
                ("lint.yml", "delight-lint.yml"),
                ("test.yml", "delight-test.yml"),
                ("system-test.yml", "delight-system-test.yml"),
                ("jsonrpc-compatibility.yml", "delight-jsonrpc-compatibility.yml"),
            ):
                (wf / up).write_text("on:\n  workflow_dispatch:\n", encoding="utf-8")
                (wf / dl).write_text("on:\n  workflow_dispatch:\n", encoding="utf-8")

            joined = "\n".join(parity.check_parity(root))
            self.assertIn("missing upstream build goarch(es) from build.yml: ['arm64']", joined)

    def test_extract_run_commands_handles_quotes_and_line_continuations(self) -> None:
        wf = (
            "jobs:\n"
            "  t:\n"
            "    steps:\n"
            "      - run: \"make test-race\"\n"
            "      - run: |\n"
            "          make \\\n"
            "            -C evmd \\\n"
            "            test-continued\n"
        )
        self.assertEqual(parity.extract_make_targets(wf), {"test-race", "test-continued"})

    def test_parity_enforces_job_scoped_patterns_and_targets(self) -> None:
        upstream_lint = (
            "on:\n"
            "  pull_request:\n"
            "  merge_group:\n"
            "jobs:\n"
            "  golangci:\n"
            "    steps:\n"
            "      - with:\n"
            "          PATTERNS: |\n"
            "            **/**.go\n"
            "            go.mod\n"
            "      - run: make lint-go\n"
            "  markdown-lint:\n"
            "    steps:\n"
            "      - with:\n"
            "          PATTERNS: |\n"
            "            **/*.md\n"
        )
        # Misconfigured: Go patterns moved into the markdown job, leaving golangci without Go patterns.
        misconfigured_delight_lint = (
            "on:\n"
            "  pull_request:\n"
            "    branches:\n"
            "      - main-delight\n"
            "      - main-xpla\n"
            "      - main-maroo\n"
            "      - 'release/v0.*.x-delight'\n"
            "      - 'release/v0.*.x-xpla'\n"
            "      - 'release/v0.*.x-maroo'\n"
            "  merge_group:\n"
            "jobs:\n"
            "  golangci:\n"
            "    steps:\n"
            "      - with:\n"
            "          PATTERNS: |\n"
            "            **/*.md\n"
            "      - run: make lint-go\n"
            "  markdown:\n"
            "    steps:\n"
            "      - with:\n"
            "          PATTERNS: |\n"
            "            **/**.go\n"
            "            go.mod\n"
            "            **/*.md\n"
        )
        errors = parity.check_triggers_and_paths(
            "lint.yml", "delight-lint.yml", upstream_lint, misconfigured_delight_lint
        )
        self.assertIn(
            "has no single job covering PATTERNS, make targets, and check actions of upstream lint.yml job `golangci`",
            "\n".join(errors),
        )

    def test_parity_enforces_action_based_checks_for_markdownlint(self) -> None:
        upstream_lint = (
            "on:\n"
            "  pull_request:\n"
            "  merge_group:\n"
            "jobs:\n"
            "  golangci:\n"
            "    steps:\n"
            "      - with:\n"
            "          PATTERNS: |\n"
            "            **/**.go\n"
            "      - run: make lint-go\n"
            "  markdown-lint:\n"
            "    steps:\n"
            "      - uses: actions/checkout@v4\n"
            "      - uses: technote-space/get-diff-action@v6.1.2\n"
            "        with:\n"
            "          PATTERNS: |\n"
            "            **/*.md\n"
            "            .markdownlint.yml\n"
            "            .markdownlintignore\n"
            "      - uses: actions/setup-node@v4\n"
            "      - uses: DavidAnson/markdownlint-cli2-action@v16\n"
        )
        header = (
            "on:\n"
            "  pull_request:\n"
            "    branches:\n"
            "      - main-delight\n"
            "      - main-xpla\n"
            "      - main-maroo\n"
            "      - 'release/v0.*.x-delight'\n"
            "      - 'release/v0.*.x-xpla'\n"
            "      - 'release/v0.*.x-maroo'\n"
            "  merge_group:\n"
        )
        # Case 1: Markdown patterns moved into golangci, leaving markdown job without markdown patterns.
        moved_md_patterns = (
            header
            + "jobs:\n"
            "  golangci:\n"
            "    runs-on: ubuntu-24.04\n"
            "    steps:\n"
            "      - with:\n"
            "          PATTERNS: |\n"
            "            **/**.go\n"
            "            **/*.md\n"
            "            .markdownlint.yml\n"
            "            .markdownlintignore\n"
            "      - run: make lint-go\n"
            "  markdown:\n"
            "    runs-on: ubuntu-latest\n"
            "    steps:\n"
            "      - with:\n"
            "          PATTERNS: |\n"
            "            **/**.go\n"
            "      - uses: DavidAnson/markdownlint-cli2-action@v16\n"
        )
        # Case 2: markdownlint action removed from markdown job.
        dropped_md_action = (
            header
            + "jobs:\n"
            "  golangci:\n"
            "    runs-on: ubuntu-24.04\n"
            "    steps:\n"
            "      - with:\n"
            "          PATTERNS: |\n"
            "            **/**.go\n"
            "      - run: make lint-go\n"
            "  markdown:\n"
            "    runs-on: ubuntu-latest\n"
            "    steps:\n"
            "      - with:\n"
            "          PATTERNS: |\n"
            "            **/*.md\n"
            "            .markdownlint.yml\n"
            "            .markdownlintignore\n"
            "      - run: echo skipped\n"
        )

        def run_with_delight_lint(delight_lint_text: str) -> str:
            with tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                wf = root / ".github" / "workflows"
                wf.mkdir(parents=True)
                (wf / "lint.yml").write_text(upstream_lint, encoding="utf-8")
                (wf / "delight-lint.yml").write_text(delight_lint_text, encoding="utf-8")
                for up, dl in (
                    ("build.yml", "delight-build.yml"),
                    ("test.yml", "delight-test.yml"),
                    ("system-test.yml", "delight-system-test.yml"),
                    ("jsonrpc-compatibility.yml", "delight-jsonrpc-compatibility.yml"),
                ):
                    (wf / up).write_text("on:\n  workflow_dispatch:\n", encoding="utf-8")
                    (wf / dl).write_text("on:\n  workflow_dispatch:\n", encoding="utf-8")
                return "\n".join(parity.check_parity(root))

        err1 = run_with_delight_lint(moved_md_patterns)
        self.assertIn("upstream lint.yml job `markdown-lint`", err1)

        err2 = run_with_delight_lint(dropped_md_action)
        self.assertIn("missing upstream check action `DavidAnson/markdownlint-cli2-action`", err2)
        self.assertIn("upstream lint.yml job `markdown-lint`", err2)

    def _workflow_copy(self) -> Path:
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        repo = SCRIPTS_DIR.parents[1]
        shutil.copytree(repo / ".github/workflows", root / ".github/workflows")
        for name in (".gitmodules", "Makefile"):
            shutil.copy2(repo / name, root / name)
        return root

    def test_parity_compares_effective_pull_request_types(self) -> None:
        root = self._workflow_copy()
        target = root / ".github/workflows/delight-test.yml"
        original = target.read_text(encoding="utf-8")
        narrowed = original.replace("  pull_request:\n", "  pull_request:\n    types: [opened]\n", 1)
        self.assertNotEqual(original, narrowed)
        target.write_text(narrowed, encoding="utf-8")
        errors = "\n".join(parity.check_parity(root))
        for missing in ("synchronize", "reopened"):
            self.assertIn(f"`on.pull_request.types` is missing `{missing}`", errors)

        default = "on:\n  pull_request:\n"
        expanded = default + "    types:\n      - opened\n      - reopened\n      - synchronize\n      - labeled\n"
        check = parity.check_triggers_and_paths
        self.assertEqual(check("test.yml", "delight-test.yml", default, expanded), [])
        self.assertEqual(check("test.yml", "delight-test.yml", default + "    types: [opened]\n", default), [])
        self.assertIn("`labeled`", "\n".join(check("test.yml", "delight-test.yml", expanded, default)))
        self.assertTrue(check("test.yml", "delight-test.yml", default, default + "    types: []\n"))

    def test_parity_checks_each_lint_diff_filter(self) -> None:
        root = self._workflow_copy()
        target = root / ".github/workflows/delight-lint.yml"
        original = target.read_text(encoding="utf-8")
        for job in ("golangci", "markdown"):
            before, header, after = original.partition(f"  {job}:\n")
            self.assertTrue(header)
            for replacement in ("DIFF_FILTER: A", "DIFF_FILTER: AMRC", "# DIFF_FILTER: AMRCD"):
                with self.subTest(job=job, replacement=replacement):
                    changed = after.replace("DIFF_FILTER: AMRCD", replacement, 1)
                    self.assertNotEqual(after, changed)
                    target.write_text(before + header + changed, encoding="utf-8")
                    errors = parity.check_parity(root)
                    self.assertTrue(any(f"{job} job" in e and "DIFF_FILTER" in e for e in errors), errors)
        target.write_text(original.replace("DIFF_FILTER: AMRCD", "DIFF_FILTER: 'DCRMA'"), encoding="utf-8")
        self.assertEqual(parity.check_parity(root), [])

    def test_parity_flags_trigger_exclusions_for_review(self) -> None:
        root = self._workflow_copy()
        wf = root / ".github/workflows"
        for event in ("pull_request", "push"):
            for key in ("paths", "branches", "branches-ignore"):
                with self.subTest(event=event, key=key):
                    lint_pr = key == "branches-ignore" and event == "pull_request"
                    target = wf / ("delight-lint.yml" if lint_pr else "delight-test.yml")
                    original = target.read_text(encoding="utf-8")
                    before, header, after = original.partition(f"  {event}:\n")
                    self.assertTrue(header)
                    if key == "branches-ignore":
                        after = re.sub(
                            r"    branches:\n(?:      - .*\n)+",
                            "    branches-ignore: [main-delight]\n",
                            after,
                            count=1,
                        )
                    else:
                        pattern = '"**/*.go"' if key == "paths" else "main-delight"
                        item = f"      - {pattern}"
                        negative = "!" + pattern.strip('"')
                        after = after.replace(item, f'{item}\n      - "{negative}"', 1)
                    mutated = before + header + after
                    self.assertNotEqual(original, mutated)
                    target.write_text(mutated, encoding="utf-8")
                    errors = parity.check_parity(root)
                    target.write_text(original, encoding="utf-8")
                    self.assertTrue(any(f"on.{event}.{key}" in e and "review" in e for e in errors), errors)

        # Re-inclusion cannot be proven by checking set membership.
        errors = parity.check_triggers_and_paths(
            "test.yml", "delight-test.yml", "on:\n  pull_request:\n",
            'on:\n  pull_request:\n    paths: ["**/*.go", "!rpc/**", "rpc/**"]\n',
        )
        self.assertTrue(any("!rpc/**" in e and "review" in e for e in errors), errors)

    def test_parity_rejects_skipped_required_jobs_and_steps(self) -> None:
        root = self._workflow_copy()
        push = "if: github.event_name == 'push'"
        manual = "if: github.event_name == 'workflow_dispatch'"
        for name, job, condition in (
            ("test", "scripts", push),
            ("system-test", "system", push),
            ("jsonrpc-compatibility", "compatibility", push),
            ("build", "build", push),
            ("lint", "golangci", manual),
            ("lint", "markdown", manual),
        ):
            target = root / f".github/workflows/delight-{name}.yml"
            original = target.read_text(encoding="utf-8")
            for control in (condition, "continue-on-error: true"):
                with self.subTest(job=job, control=control):
                    header = f"  {job}:\n"
                    mutated = original.replace(header, f"{header}    {control}\n", 1)
                    self.assertNotEqual(original, mutated)
                    target.write_text(mutated, encoding="utf-8")
                    errors = parity.check_parity(root)
                    target.write_text(original, encoding="utf-8")
                    self.assertTrue(any(f"{job} job" in e for e in errors), errors)

    def test_parity_requires_check_execution_and_failure_propagation(self) -> None:
        root = self._workflow_copy()
        push = "if: github.event_name == 'push'"
        lint_condition = "if: github.event_name != 'pull_request' || env.GIT_DIFF"
        for workflow, job, old, new in (
            ("test", "scripts", "run: make test-scripts", f"{push}\n        run: make test-scripts"),
            ("test", "scripts", "make test-scripts", "make test-scripts || true"),
            ("system-test", "system", "run: make test-system", "continue-on-error: true\n        run: make test-system"),
            ("system-test", "system", "make test-system", "make test-system || true"),
            ("jsonrpc-compatibility", "compatibility", "shell: bash", f"{push}\n        shell: bash"),
            ("jsonrpc-compatibility", "compatibility", "test_status=$?", "test_status=0"),
            ("jsonrpc-compatibility", "compatibility", "make test-rpc-compat", "echo make test-rpc-compat"),
            ("jsonrpc-compatibility", "compatibility", '"$test_status" test_output.log', '"$test_status" test_output.log || true'),
            ("build", "build", "- name: Build evmd", f"- name: Build evmd\n        {push}"),
            ("build", "build", "GOARCH: ${{ matrix.goarch }}", "GOARCH: amd64"),
            ("build", "build", "runs-on: ${{ matrix.runner }}", "runs-on: ubuntu-latest"),
            ("build", "build", "./cmd/evmd", "./cmd/evmd || true"),
            ("lint", "golangci", "if: github.event_name == 'pull_request'", push),
            ("lint", "golangci", f"{lint_condition}\n        run: make lint-go", f"{push}\n        run: make lint-go"),
            ("lint", "markdown", "uses: DavidAnson/", "continue-on-error: true\n        uses: DavidAnson/"),
        ):
            with self.subTest(job=job, new=new):
                target = root / f".github/workflows/delight-{workflow}.yml"
                original = target.read_text(encoding="utf-8")
                mutated = original.replace(old, new, 1)
                self.assertNotEqual(original, mutated)
                target.write_text(mutated, encoding="utf-8")
                errors = parity.check_parity(root)
                target.write_text(original, encoding="utf-8")
                self.assertTrue(any(f"{job} job" in e for e in errors), errors)

    def test_v06_build_baseline_and_fuzz(self) -> None:
        root = self._workflow_copy()
        wf = root / ".github/workflows"
        (wf / "build.yml").unlink(missing_ok=True)
        self.assertEqual(parity.check_parity(root), [])
        for name, old, replacement, expected in (
            ("delight-build.yml", "goarch: arm64", "goarch: amd64", "missing upstream build goarch"),
            ("delight-test.yml", "run: make test-fuzz", "run: make test-fuzz || true", "unit job must run make test-fuzz"),
        ):
            with self.subTest(name=name):
                target = wf / name
                original = target.read_text(encoding="utf-8")
                target.write_text(original.replace(old, replacement), encoding="utf-8")
                self.assertIn(expected, "\n".join(parity.check_parity(root)))
                target.write_text(original, encoding="utf-8")
        (wf / "lint.yml").unlink()
        self.assertIn("missing upstream workflow: .github/workflows/lint.yml", parity.check_parity(root))

    def test_parity_requires_unconditional_unit_step(self) -> None:
        root = self._workflow_copy()
        target = root / ".github/workflows/delight-test.yml"
        original = target.read_text(encoding="utf-8")
        command = "run: make test-unit PACKAGES_UNIT=./..."
        self.assertEqual(parity.check_parity(root), [])
        for old, replacement in (
            (command, "run: make test-unit"),
            (command, "run: make test-unit PACKAGES_UNIT=./rpc/stream"),
            (command, f"{command} || true"),
            (command, f"continue-on-error: true\n        {command}"),
            (command, f"if: false\n        {command}"),
            (command, "run: |\n          set +e\n          make test-unit PACKAGES_UNIT=./...\n          exit 0"),
            ("  unit:\n", "  unit:\n    if: false\n"),
            ("  unit:\n", "  unit:\n    continue-on-error: true\n"),
            ("  unit:\n", "  other:\n"),
        ):
            with self.subTest(replacement=replacement):
                mutated = original.replace(old, replacement, 1)
                self.assertNotEqual(original, mutated)
                target.write_text(mutated, encoding="utf-8")
                errors = parity.check_parity(root)
                self.assertTrue(any("unit job" in e and "make test-unit" in e for e in errors), errors)

    def test_parity_requires_unconditional_evmd_build(self) -> None:
        root = self._workflow_copy()
        target = root / ".github/workflows/delight-test.yml"
        original = target.read_text(encoding="utf-8")
        build = "go build -race -tags=test -mod=readonly ./..."
        for old, new in (
            (build, f"echo {build}"),
            (build, f"{build} || true"),
            (build, build.replace("./...", "./cmd/evmd")),
            (build, build.replace("-tags=test ", "")),
            ("working-directory: evmd", "working-directory: ."),
            ("working-directory: evmd", "if: github.event_name == 'push'\n        working-directory: evmd"),
            ("working-directory: evmd", "continue-on-error: true\n        working-directory: evmd"),
            ("  discover:\n", "  discover:\n    continue-on-error: true\n"),
        ):
            with self.subTest(new=new):
                mutated = original.replace(old, new, 1)
                self.assertNotEqual(original, mutated)
                target.write_text(mutated, encoding="utf-8")
                errors = parity.check_parity(root)
                self.assertTrue(any("discover" in e and build in e for e in errors), errors)

    def test_parity_checks_discovery_output_wiring(self) -> None:
        root = self._workflow_copy()
        target = root / ".github/workflows/delight-test.yml"
        original = target.read_text(encoding="utf-8")
        script = "python3 .github/scripts/discover_evmd_shards.py"
        command = f'{script} --github-output "$GITHUB_OUTPUT"'
        single = '{"include":[{"suite":"only","packages":"./config","args":""}]}'
        static = f"echo 'matrix={single}' >> \"$GITHUB_OUTPUT\""
        matrix = "${{ fromJson(needs.discover.outputs.matrix) }}"
        for old, new, expected in (
            ("id: shards", "", "discover step"),
            ("id: shards", "id: unrelated", "discover.outputs.matrix"),
            ("id: shards", "if: github.event_name == 'push'\n        id: shards", "discover step"),
            ("id: shards", "continue-on-error: true\n        id: shards", "discover step"),
            (command, script, "discover step"),
            (command, command.replace("$GITHUB_OUTPUT", "$GITHUB_ENV"), "discover step"),
            (command, f"|\n          {script}\n          {static}", "discover step"),
            (command, f"|\n          {command}\n          {static}", "discover step"),
            ("steps.shards.outputs.matrix", "steps.other.outputs.matrix", "discover.outputs.matrix"),
            ("${{ steps.shards.outputs.matrix }}", f"'{single}'", "discover.outputs.matrix"),
            ("needs: discover", "needs: unit", "evmd.needs"),
            ("needs: discover", "env:\n      needs: discover", "evmd.needs"),
            (
                f"matrix: {matrix}",
                f"matrix:\n        packages: ['./config']\n    env:\n      UNUSED: {matrix}",
                "evmd.strategy.matrix",
            ),
        ):
            with self.subTest(new=new):
                mutated = original.replace(old, new, 1)
                self.assertNotEqual(original, mutated)
                target.write_text(mutated, encoding="utf-8")
                errors = parity.check_parity(root)
                self.assertTrue(any(expected in e for e in errors), errors)

        renamed = original.replace("id: shards", "id: generate").replace("steps.shards.", "steps.generate.")
        for needs in ("[unit, discover]", "\n      - discover"):
            target.write_text(renamed.replace("needs: discover", f"needs: {needs}"), encoding="utf-8")
            self.assertEqual(parity.check_parity(root), [])

    def test_parity_checks_evmd_shard_arguments_in_one_step(self) -> None:
        root = self._workflow_copy()
        target = root / ".github/workflows/delight-test.yml"
        original = target.read_text(encoding="utf-8")
        package_arg = 'PACKAGES_EVMD="$PACKAGES_EVMD"'
        extra_arg = 'EXTRA_ARGS="$EXTRA_ARGS_MAKE"'
        step = "- name: Test evmd module"
        for old, new in (
            (step, f"{step}\n        if: github.event_name == 'push'"),
            (step, f"{step}\n        continue-on-error: true"),
            ("  evmd:\n", "  evmd:\n    if: github.event_name == 'push'\n"),
            ("  evmd:\n", "  evmd:\n    continue-on-error: true\n"),
            ("set -o pipefail", "set +o pipefail"),
            ("| tee evmd_test_output.log", "| tee evmd_test_output.log || true"),
            ("${{ matrix.packages }}", "./tests/integration"),
            ("${{ matrix.args }}", '""'),
            ("${{ matrix.args }}", "${{ matrix.args }}\n        run: echo split\n      - name: Separate step"),
            (package_arg, ""),
            (package_arg, "PACKAGES_EVMD=./tests/integration"),
            (package_arg, "PACKAGES_EVMD=$PACKAGES_EVMD"),
            (extra_arg, ""),
            (extra_arg, 'EXTRA_ARGS=""'),
            (extra_arg, 'EXTRA_ARGS="$EXTRA_ARGS"'),
            (r'EXTRA_ARGS_MAKE="${EXTRA_ARGS//\$/\$\$}"', 'EXTRA_ARGS_MAKE="$EXTRA_ARGS"'),
            ("make test-evmd", "echo make test-evmd"),
            ("make test-evmd", "make test-evmd && echo"),
        ):
            with self.subTest(old=old, new=new):
                mutated = original.replace(old, new, 1)
                self.assertNotEqual(mutated, original)
                target.write_text(mutated, encoding="utf-8")
                errors = parity.check_parity(root)
                self.assertTrue(any("PACKAGES_EVMD" in e and "EXTRA_ARGS" in e for e in errors), errors)

    def test_parity_reviews_new_path_filters_per_event(self) -> None:
        root = self._workflow_copy()
        target = root / ".github/workflows/delight-build.yml"
        original = target.read_text(encoding="utf-8")
        for key, pattern in (("paths", "docs/**"), ("paths-ignore", "**/*.go")):
            with self.subTest(key=key):
                mutated = original.replace("  push:\n", f'  push:\n    {key}: ["{pattern}"]\n', 1)
                self.assertNotEqual(mutated, original)
                target.write_text(mutated, encoding="utf-8")
                errors = parity.check_parity(root)
                self.assertTrue(any(f"on.push.{key}" in e and "review" in e for e in errors), errors)

        # A filtered PR must not mask an unrestricted push, or vice versa.
        for filtered, unrestricted in (("pull_request", "push"), ("push", "pull_request")):
            upstream = f"on:\n  {filtered}:\n    paths: ['docs/**']\n  {unrestricted}:\n"
            errors = parity.check_triggers_and_paths(
                "build.yml", "delight-build.yml", upstream, upstream + "    paths: ['docs/**']\n"
            )
            self.assertEqual(len(errors), 1)
            self.assertIn(f"on.{unrestricted}.paths", errors[0])

    def test_parity_requires_direct_go_test_or_review(self) -> None:
        root = self._workflow_copy()
        wf = root / ".github/workflows"
        command = "go test -tags=test ./rpc/..."
        upstream = wf / "test.yml"
        delight = wf / "delight-test.yml"
        with upstream.open("a", encoding="utf-8") as stream:
            stream.write(f"\n      - run: {command}\n")
        original = delight.read_text(encoding="utf-8")
        for step in (
            "",
            f"      - run: echo {command}",
            f"      # - run: {command}",
            "      - run: go test ./rpc/...",
            f"      - run: {command}\n        working-directory: evmd",
        ):
            with self.subTest(step=step):
                delight.write_text(f"{original}\n{step}\n", encoding="utf-8")
                errors = parity.check_parity(root)
                self.assertTrue(any(command in e and "review" in e for e in errors), errors)
        delight.write_text(f'{original}\n      - run: "{command}"\n', encoding="utf-8")
        self.assertEqual(parity.check_parity(root), [])

    def test_parity_requires_evmd_build_step_and_target(self) -> None:
        root = self._workflow_copy()
        target = root / ".github/workflows/delight-build.yml"
        original = target.read_text(encoding="utf-8")
        before, header, rest = original.partition("      - name: Build evmd\n")
        self.assertTrue(header)
        body, next_step, after = rest.partition("      - name: ")
        self.assertTrue(next_step)
        for step in (
            "",
            header + body.replace("./cmd/evmd", ""),
            header + body.replace("./cmd/evmd", "./cmd/other"),
            header + body.replace("working-directory: evmd", "working-directory: ."),
            header + body.replace("go build", "echo go build"),
            header + body.replace("go build", "# go build"),
            header + "        working-directory: evmd\n        run: go build -o ./cmd/evmd\n",
        ):
            with self.subTest(step=step):
                mutated = before + step + next_step + after
                self.assertNotEqual(mutated, original)
                self.assertEqual(parity.extract_goarch_values(mutated), parity.extract_goarch_values(original))
                target.write_text(mutated, encoding="utf-8")
                errors = parity.check_parity(root)
                self.assertTrue(any("go build" in e and "./cmd/evmd" in e for e in errors), errors)

    def test_parity_rejects_paths_ignore(self) -> None:
        root = self._workflow_copy()
        target = root / ".github/workflows/delight-test.yml"
        original = target.read_text(encoding="utf-8")

        def swap_pr_paths(ignore_items: str) -> list[str]:
            mutated = re.sub(
                r"    paths:\n(?:      - .*\n)+",
                f"    paths-ignore:\n{ignore_items}",
                original,
                count=1,
            )
            self.assertNotEqual(original, mutated)
            target.write_text(mutated, encoding="utf-8")
            return parity.check_parity(root)

        go_ignored = "\n".join(swap_pr_paths('      - "**/*.go"\n'))
        self.assertIn("`on.pull_request.paths-ignore` excludes upstream path pattern `**/**.go`", go_ignored)
        self.assertEqual(swap_pr_paths('      - "docs/**"\n'), [])

    def test_parity_requires_forge_std_init(self) -> None:
        root = self._workflow_copy()
        target = root / ".github/workflows/delight-system-test.yml"
        original = target.read_text(encoding="utf-8")
        # Preserve the path guard while replacing only the actual update command.
        without_init, count = re.subn(r"(?m)^([ \t]*)git submodule update\b.*$", r"\g<1>echo skipped", original)
        self.assertEqual(count, 1)
        self.assertIn(parity.FORGE_STD_PATH, without_init)
        self.assertNotIn("git submodule update", without_init)
        missing = "delight-system-test.yml must initialize forge-std submodule"
        target.write_text(without_init, encoding="utf-8")
        self.assertIn(missing, parity.check_parity(root))

        for options, valid in (("--init", True), ("--init --recursive", True), ("", False), ("--recursive", False)):
            with self.subTest(options=options):
                command = f"git submodule update {options} -- {parity.FORGE_STD_PATH}"
                target.write_text(without_init.replace("echo skipped", command), encoding="utf-8")
                self.assertEqual(parity.check_parity(root), [] if valid else [missing])

        # A real checkout in the system job can replace the explicit init command.
        for value in ("true", "recursive"):
            with self.subTest(submodules=value):
                via_checkout = without_init.replace("        with:\n", f"        with:\n          submodules: {value}\n", 1)
                self.assertNotEqual(via_checkout, without_init)
                target.write_text(via_checkout, encoding="utf-8")
                self.assertEqual(parity.check_parity(root), [])

    def test_forge_std_init_requires_a_real_command_or_checkout_input(self) -> None:
        update = f"git submodule update --init -- {parity.FORGE_STD_PATH}"
        checkout = "steps:\n  - uses: actions/checkout@v4\n"
        for value in ("true", "recursive"):
            self.assertTrue(parity.has_forge_std_init(checkout + f"    with:\n      submodules: {value}\n"))
        self.assertTrue(parity.has_forge_std_init("steps:\n  - run: git submodule update --init --recursive\n"))
        for workflow in (
            f"steps:\n  - run: echo {update}\n",
            f"steps:\n  - run: make test-system\n  - run: {update}\n",
            f"steps:\n  - run: git submodule update --init -- tests/other && echo {parity.FORGE_STD_PATH}\n",
            f"steps:\n  - run: |\n      # {update}\n      echo {parity.FORGE_STD_PATH}\n",
            "steps:\n  - run: git submodule update --init -- tests/other\n",
            f"steps:\n  - run: grep -q '{parity.FORGE_STD_PATH}' .gitmodules\n",
            checkout + "    with:\n      submodules: false\n",
            checkout + "  - uses: other/action@v1\n    with:\n      submodules: true\n",
            checkout + "  - run: |\n      echo ok\n      submodules: recursive\n",
            checkout + "    env:\n      submodules: true\n",
        ):
            with self.subTest(workflow=workflow):
                self.assertFalse(parity.has_forge_std_init(workflow))

    def test_jsonrpc_summary_reads_only_final_summary_section(self) -> None:
        log = (
            "\n══════════════════════════════════════════\n"
            "                     FINAL SUMMARY                     \n"
            "══════════════════════════════════════════\n"
            "\x1b[32mPassed:          165\x1b[0m\n"
            "\x1b[31mFailed:          0\x1b[0m\n"
            "\x1b[36mTotal:           165\x1b[0m\n"
            "\n══════════════════════════════════════════\n"
            "                DUAL API STRUCTURE COMPARISON             \n"
            "══════════════════════════════════════════\n"
            "  Structure Matches:     110\n"
            "  Total:                 120\n"
        )
        self.assertEqual(jsonrpc.parse_final_summary(log), (165, 0, 165))
        self.assertEqual(jsonrpc.validate_jsonrpc_log(0, log), [])

    def test_jsonrpc_summary_handles_docker_compose_prefix_and_interleaving(self) -> None:
        compose_log = (
            "\x1b[36msimulator-compat-test  |\x1b[0m ═══════════════════════════════════════════════════════════════\n"
            "simulator-compat-test  |                      FINAL SUMMARY\n"
            "simulator-compat-test  | ═══════════════════════════════════════════════════════════════\n"
            "simulator-compat-test  | \x1b[32mPassed:          78\x1b[0m\n"
            "evmd-compat-test       | 6:12PM INF committed state height=42\n"
            "simulator-compat-test  | \x1b[31mFailed:          0\x1b[0m\n"
            "simulator-compat-test  | Not Implemented: 67\n"
            "simulator-compat-test  | Legacy:          10\n"
            "simulator-compat-test  | Skipped:         10\n"
            "simulator-compat-test  | \x1b[36mTotal:           165\x1b[0m\n"
            "simulator-compat-test  | \n"
            "simulator-compat-test  | ═══════════════════════════════════════════════════════════════\n"
            "simulator-compat-test  |                 DUAL API STRUCTURE COMPARISON\n"
            "simulator-compat-test  |   Total:                 120\n"
        )
        self.assertEqual(jsonrpc.parse_final_summary(compose_log), (78, 0, 165))
        self.assertEqual(jsonrpc.validate_jsonrpc_log(0, compose_log), [])

    def test_jsonrpc_summary_fails_when_fields_missing_passed_zero_or_failed(self) -> None:
        missing_failed = (
            "FINAL SUMMARY\n"
            "══════════\n"
            "Passed: 10\n"
            "Total: 10\n"
        )
        self.assertIn("missing `Failed:`", "\n".join(jsonrpc.validate_jsonrpc_log(0, missing_failed)))

        missing_passed = (
            "FINAL SUMMARY\n"
            "══════════\n"
            "Failed: 0\n"
            "Total: 10\n"
        )
        self.assertIn("missing `Passed:`", "\n".join(jsonrpc.validate_jsonrpc_log(0, missing_passed)))

        all_skipped = (
            "FINAL SUMMARY\n"
            "══════════\n"
            "Passed: 0\n"
            "Failed: 0\n"
            "Skipped: 165\n"
            "Total: 165\n"
        )
        self.assertIn("0 passed tests (expected > 0)", "\n".join(jsonrpc.validate_jsonrpc_log(0, all_skipped)))

        only_comparison = (
            "Structure Match Math Analysis:\n"
            "  Total:                 120\n"
        )
        errors = "\n".join(jsonrpc.validate_jsonrpc_log(0, only_comparison))
        self.assertIn("missing `Passed:`", errors)
        self.assertIn("missing `Total:`", errors)
        self.assertIn("missing `Failed:`", errors)

        failed_nonzero = (
            "FINAL SUMMARY\n"
            "══════════\n"
            "Passed: 8\n"
            "Failed: 2\n"
            "Total: 10\n"
        )
        self.assertIn("2 failed tests", "\n".join(jsonrpc.validate_jsonrpc_log(0, failed_nonzero)))
        self.assertIn("exited with status 1", "\n".join(jsonrpc.validate_jsonrpc_log(1, failed_nonzero)))


if __name__ == "__main__":
    unittest.main()
