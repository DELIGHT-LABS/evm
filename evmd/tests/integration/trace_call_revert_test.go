package integration

import (
	"encoding/json"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	rpctypes "github.com/cosmos/evm/rpc/types"
	"github.com/cosmos/evm/x/vm/statedb"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	sdkmath "cosmossdk.io/math"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

func TestDebugTraceCallFinalizesNativeCallTracer(t *testing.T) {
	for _, mode := range []string{"no hooks", "no-op hook"} {
		t.Run(mode, func(t *testing.T) {
			fixture := newCallRPCFixture(t)
			ctx, keeper, target := fixture.ctx, fixture.keeper, fixture.target
			withHook := mode == "no-op hook"
			if withHook {
				keeper.SetHooks(deliveryPostHook(func(sdk.Context, *ethtypes.Receipt) error { return nil }))
			}
			require.Equal(t, withHook, keeper.HasHooks())

			feeMarket := fixture.app.GetFeeMarketKeeper()
			params := feeMarket.GetParams(ctx)
			params.MinGasMultiplier = sdkmath.LegacyNewDecWithPrec(5, 1)
			require.NoError(t, feeMarket.SetParams(ctx, params))

			// Store 0x2a in memory, emit it via LOG0, then revert with the same byte.
			revertCode := common.FromHex("0x602a60005360016000a060016000fd")
			state := statedb.New(ctx, keeper, statedb.NewEmptyTxConfig())
			state.SetCode(target, revertCode, tracing.CodeChangeUnspecified)
			require.NoError(t, state.Commit())
			successCode := append(hexutil.Bytes(nil), revertCode...)
			successCode[len(successCode)-1] = byte(vm.RETURN)

			// No calldata or refunds: intrinsic + 6 PUSH1s + MSTORE8 +
			// one word of memory expansion + LOG0 base and one byte of data.
			const rawGas = 21_000 + 6*3 + 3 + 3 + 375 + 8
			for _, tc := range []struct {
				name        string
				gas         hexutil.Uint64
				override    bool
				wantError   string
				output      string
				charge      hexutil.Uint64
				hookControl bool
			}{
				{name: "revert at raw gas", gas: 40_000, wantError: vm.ErrExecutionReverted.Error(), output: "0x2a", charge: rawGas, hookControl: true},
				{name: "revert at minimum charge", gas: 60_000, wantError: vm.ErrExecutionReverted.Error(), output: "0x2a", charge: 30_000},
				{name: "success with logs", gas: 60_000, override: true, output: "0x2a", charge: 30_000},
				{name: "out of gas after log", gas: 21_402, wantError: vm.ErrOutOfGas.Error(), output: "0x", charge: 21_402},
			} {
				if withHook && !tc.hookControl {
					continue
				}
				t.Run(tc.name, func(t *testing.T) {
					config := map[string]any{
						"tracer":       "callTracer",
						"tracerConfig": map[string]bool{"withLog": true},
					}
					if tc.override {
						config["stateOverrides"] = rpctypes.StateOverride{target: {Code: &successCode}}
					}
					var frame struct {
						Error   string         `json:"error"`
						Output  hexutil.Bytes  `json:"output"`
						GasUsed hexutil.Uint64 `json:"gasUsed"`
						Logs    []struct {
							Address common.Address `json:"address"`
							Data    hexutil.Bytes  `json:"data"`
						} `json:"logs"`
					}
					args := vmtypes.TransactionArgs{To: &target, Gas: &tc.gas}
					require.NoError(t, fixture.client.Call(&frame, "debug_traceCall", args, fixture.height, config))
					require.Equal(t, tc.wantError, frame.Error)
					require.Equal(t, tc.output, frame.Output.String())
					assert.Equal(t, tc.charge, frame.GasUsed)
					if tc.wantError != "" {
						assert.Empty(t, frame.Logs)
						return
					}
					require.Len(t, frame.Logs, 1)
					require.Equal(t, target, frame.Logs[0].Address)
					require.Equal(t, "0x2a", frame.Logs[0].Data.String())
				})
			}
			require.Equal(t, revertCode, statedb.New(ctx, keeper, statedb.NewEmptyTxConfig()).GetCode(target))

			if withHook {
				return
			}
			t.Run("intrinsic gas validation rejects the RPC", func(t *testing.T) {
				gas := hexutil.Uint64(20_999)
				args := vmtypes.TransactionArgs{To: &target, Gas: &gas}
				config := map[string]any{"tracer": "callTracer", "tracerConfig": map[string]bool{"withLog": true}}
				var result json.RawMessage
				require.ErrorContains(t, fixture.client.Call(&result, "debug_traceCall", args, fixture.height, config), "intrinsic gas too low")
				require.Empty(t, result)
			})
		})
	}
}
