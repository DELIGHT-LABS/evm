"""Unit tests for DELIGHT CI shard discovery and upstream CI parity checks."""

from __future__ import annotations

import re
import sys
import tempfile
import unittest
from pathlib import Path

CI_DIR = Path(__file__).resolve().parent
if str(CI_DIR) not in sys.path:
    sys.path.insert(0, str(CI_DIR))

import check_upstream_ci_parity as parity  # noqa: E402
import discover_evmd_shards as discover  # noqa: E402


class TestCIScripts(unittest.TestCase):
    def test_build_shards_v08_layout_covers_all_packages_and_tests(self) -> None:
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

        shards = discover.build_shards(
            pkgs,
            {"./tests/integration": integration_tests},
            integration_shards=4,
            precompile_shards=2,
            package_shards=4,
        )

        # Every integration test matches exactly one split shard regex.
        split_shards = [s for s in shards if s["packages"] == "./tests/integration"]
        self.assertEqual(len(split_shards), 4)
        for test_name in integration_tests:
            matches = []
            for s in split_shards:
                m = re.search(r"-run='([^']+)'", s["args"])
                self.assertIsNotNone(m)
                assert m is not None
                if re.match(m.group(1), test_name):
                    matches.append(s["suite"])
            self.assertEqual(len(matches), 1, f"{test_name} matched {matches}")

        # Every non-split package appears in exactly one shard.
        non_split_pkgs = [
            p
            for s in shards
            if s["packages"] != "./tests/integration"
            for p in s["packages"].split()
        ]
        self.assertEqual(
            sorted(non_split_pkgs),
            sorted(p for p in pkgs if p != "./tests/integration"),
        )

    def test_build_shards_picks_up_new_upstream_package_and_test(self) -> None:
        pkgs = ["./tests/integration", "./tests/new_upstream_module"]
        shards = discover.build_shards(
            pkgs,
            {"./tests/integration": ["TestExisting", "TestBrandNew"]},
            integration_shards=2,
            precompile_shards=2,
            package_shards=2,
        )
        all_pkgs = {p for s in shards for p in s["packages"].split()}
        self.assertIn("./tests/new_upstream_module", all_pkgs)
        self.assertTrue(any("TestBrandNew" in s["args"] for s in shards))

    def test_build_shards_rejects_empty_inputs(self) -> None:
        with self.assertRaisesRegex(ValueError, "must not be empty"):
            discover.build_shards([], {})

        with self.assertRaisesRegex(ValueError, "has no discovered tests"):
            discover.build_shards(["./tests/integration"], {"./tests/integration": []})

    def test_to_rel_pkg(self) -> None:
        self.assertEqual(
            discover.to_rel_pkg("github.com/cosmos/evm/evmd", "github.com/cosmos/evm/evmd"),
            ".",
        )
        self.assertEqual(
            discover.to_rel_pkg(
                "github.com/cosmos/evm/evmd/tests/ibc",
                "github.com/cosmos/evm/evmd",
            ),
            "./tests/ibc",
        )

    def test_parity_passes_on_this_repo(self) -> None:
        repo_root = Path(__file__).resolve().parents[2]
        errors = parity.check_parity(repo_root)
        self.assertEqual(errors, [], f"unexpected parity errors: {errors}")

    def test_parity_detects_drift_and_regressions(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            wf_dir = tmp_path / ".github" / "workflows"
            wf_dir.mkdir(parents=True)

            (wf_dir / "build.yml").write_text(
                "jobs:\n  b:\n    runs-on: depot-ubuntu-22.04-4\n",
                encoding="utf-8",
            )
            (wf_dir / "delight-build.yml").write_text(
                "jobs:\n  b:\n    runs-on: depot-ubuntu-22.04-4\n",
                encoding="utf-8",
            )

            (wf_dir / "lint.yml").write_text("run: make lint-go\n", encoding="utf-8")
            (wf_dir / "delight-lint.yml").write_text("run: make lint-go\n", encoding="utf-8")

            (wf_dir / "test.yml").write_text(
                "run: |\n  make test-unit-cover\n  make test-fuzz\n",
                encoding="utf-8",
            )
            (wf_dir / "delight-test.yml").write_text(
                "run: |\n  make test-unit\n  make test-evmd\n  -run='^(TestFoo)'\n",
                encoding="utf-8",
            )

            (wf_dir / "system-test.yml").write_text("run: make test-system\n", encoding="utf-8")
            (wf_dir / "delight-system-test.yml").write_text("run: make test-system\n", encoding="utf-8")

            (wf_dir / "jsonrpc-compatibility.yml").write_text(
                "run: make test-rpc-compat\n",
                encoding="utf-8",
            )
            (wf_dir / "delight-jsonrpc-compatibility.yml").write_text(
                "run: make test-rpc-compat\n",
                encoding="utf-8",
            )

            (wf_dir / "labeler.yml").write_text(
                "permissions:\n  pull-requests: write\n",
                encoding="utf-8",
            )

            errors = parity.check_parity(tmp_path)
            joined = "\n".join(errors)
            self.assertIn("depot-* runner", joined)
            self.assertIn("make test-fuzz", joined)
            self.assertIn("discover_evmd_shards.py", joined)
            self.assertIn("hardcoded `-run=", joined)
            self.assertIn("Total > 0", joined)
            self.assertIn("contents: read", joined)


if __name__ == "__main__":
    unittest.main()
