package integration

import (
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"

	rpctypes "github.com/cosmos/evm/rpc/types"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// A native reader makes the final view observable without relying on a JS mux child.
func init() {
	tracers.DefaultDirectory.Register("testFinalStorage", func(*tracers.Context, json.RawMessage, *params.ChainConfig) (*tracers.Tracer, error) {
		var db tracing.StateDB
		var target common.Address
		return &tracers.Tracer{
			Hooks: &tracing.Hooks{OnTxStart: func(env *tracing.VMContext, tx *ethtypes.Transaction, _ common.Address) {
				db, target = env.StateDB, *tx.To()
			}},
			GetResult: func() (json.RawMessage, error) {
				return json.Marshal([]common.Hash{db.GetState(target, common.Hash{}), db.GetState(target, common.HexToHash("0x1"))})
			},
			Stop: func(error) {},
		}, nil
	}, false)
}

func TestDebugTraceCallFinalStorageOverride(t *testing.T) {
	f := setupCallRPCFixture(t)
	slot, hidden := common.Hash{}, common.HexToHash("0x1")
	base, override := common.HexToHash("0x3"), common.HexToHash("0x9")
	f.keeper.SetState(f.ctx, f.target, slot, base.Bytes())
	f.keeper.SetState(f.ctx, f.target, hidden, base.Bytes())
	f.hooks.runOnRevert = true
	for _, tc := range []struct {
		name, suffix string
		write, deny  bool
		want         common.Hash
	}{
		{"untouched", "00", false, false, override},
		{"EVM write", "600460005500", false, false, common.HexToHash("0x4")},
		{"hook restores chain value after revert", "60006000fd", true, false, base},
		{"discarded hook write", "00", true, true, override},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.hooks.failure = nil
			if tc.deny {
				f.hooks.failure = traceDenial{}
			}
			f.hooks.storageHook = func(ctx sdk.Context) {
				if tc.write {
					f.keeper.SetState(ctx, f.target, slot, base.Bytes())
				}
				child, _ := ctx.CacheContext()
				f.keeper.SetState(child, f.target, hidden, base.Bytes())
			}
			code := hexutil.Bytes(common.FromHex("0x60005450" + tc.suffix))
			config := map[string]any{
				"tracer":         `({step:function(log,db){if(log.op.toString()==="SLOAD")this.seen=toHex(db.getState(log.contract.getAddress(),toWord("0x0")));},fault:function(){},result:function(ctx,db){return [this.seen,toHex(db.getState(ctx.to,toWord("0x0"))),toHex(db.getState(ctx.to,toWord("0x1")))];}})`,
				"stateOverrides": rpctypes.StateOverride{f.target: {Code: &code, State: &map[common.Hash]common.Hash{slot: override}}},
			}
			var got []string
			require.NoError(t, f.client.Call(&got, "debug_traceCall", vmtypes.TransactionArgs{To: &f.target}, f.height, config))
			require.Equal(t, []string{override.Hex(), tc.want.Hex(), (common.Hash{}).Hex()}, got)
			js := config["tracer"].(string)
			config["tracer"] = "muxTracer"
			config["tracerConfig"] = map[string]any{js: map[string]any{}, "prestateTracer": map[string]bool{"diffMode": true}}
			var mux map[string]json.RawMessage
			require.NoError(t, f.client.Call(&mux, "debug_traceCall", vmtypes.TransactionArgs{To: &f.target}, f.height, config))
			var nested []string
			require.NoError(t, json.Unmarshal(mux[js], &nested))
			require.Equal(t, got, nested)
			config["tracer"] = "testFinalStorage"
			delete(config, "tracerConfig")
			var native []string
			require.NoError(t, f.client.Call(&native, "debug_traceCall", vmtypes.TransactionArgs{To: &f.target}, f.height, config))
			require.Equal(t, got[1:], native)
			require.Equal(t, base, f.keeper.GetState(f.ctx, f.target, slot))
		})
	}
}

func TestDebugTraceCallDeletedAccountStorageOverride(t *testing.T) {
	f := setupCallRPCFixture(t)
	f.hooks.runOnRevert = true
	uncreated := common.HexToAddress("0x9876")
	override := common.HexToHash("0x9")
	storage := map[common.Hash]common.Hash{{}: override}
	code := hexutil.Bytes(common.FromHex("0x60006000fd"))
	nonce := hexutil.Uint64(7) // Make the override-only account nonempty in the native prestate.
	overrides := rpctypes.StateOverride{f.target: {Code: &code, State: &storage}, uncreated: {Nonce: &nonce, State: &storage}}
	config := map[string]any{
		"tracer": `({fault:function(){},result:function(ctx,db){return {
			exists:db.exists(ctx.to), slot:toHex(db.getState(ctx.to,toWord("0x0"))),
			virtualExists:db.exists(toAddress("0x9876")),
			virtual:toHex(db.getState(toAddress("0x9876"),toWord("0x0"))) };}})`,
		"stateOverrides": overrides,
	}
	require.Nil(t, f.keeper.GetAccount(f.ctx, uncreated))
	for _, tc := range []struct{ publish, createThenDelete bool }{{}, {publish: true}, {true, true}} {
		var deleteErr error
		f.hooks.storageHook = func(ctx sdk.Context) {
			child, write := ctx.CacheContext()
			addr := f.target
			if tc.createThenDelete {
				addr = uncreated
				// Give the previously absent address the same contract account as the target.
				account := f.keeper.GetAccount(child, f.target)
				if deleteErr = f.keeper.SetAccount(child, addr, *account); deleteErr != nil {
					return
				}
			}
			deleteErr = f.keeper.DeleteAccount(child, addr)
			if tc.publish {
				write()
			}
		}
		var got struct {
			Exists, VirtualExists bool
			Slot, Virtual         common.Hash
		}
		require.NoError(t, f.client.Call(&got, "debug_traceCall", vmtypes.TransactionArgs{To: &f.target}, f.height, config))
		require.NoError(t, deleteErr)
		require.Equal(t, !tc.publish || tc.createThenDelete, got.Exists)
		require.Equal(t, !tc.createThenDelete, got.VirtualExists)
		if tc.createThenDelete {
			require.Equal(t, common.Hash{}, got.Virtual)
		} else {
			require.Equal(t, override, got.Virtual)
		}
		if tc.publish && !tc.createThenDelete {
			require.Equal(t, common.Hash{}, got.Slot)
		} else {
			require.Equal(t, override, got.Slot)
		}
		require.NotNil(t, f.keeper.GetAccount(f.ctx, f.target))
		var diff struct {
			Pre, Post map[common.Address]struct{ Nonce uint64 }
		}
		require.NoError(t, f.client.Call(&diff, "debug_traceCall", vmtypes.TransactionArgs{To: &f.target}, f.height, map[string]any{
			"tracer": "prestateTracer", "tracerConfig": map[string]bool{"diffMode": true}, "stateOverrides": overrides,
		}))
		require.NoError(t, deleteErr)
		addr := f.target
		if tc.createThenDelete {
			addr = uncreated
		}
		if tc.publish {
			require.Contains(t, diff.Pre, addr)
			if tc.createThenDelete {
				require.EqualValues(t, nonce, diff.Pre[addr].Nonce)
			}
		} else {
			require.NotContains(t, diff.Pre, addr)
		}
		require.NotContains(t, diff.Post, addr)
	}
}

func TestDebugTraceCallRecreatedAccountStorageOverride(t *testing.T) {
	f := setupCallRPCFixture(t)
	f.hooks.runOnRevert = true
	slot0, slot1 := common.Hash{}, common.HexToHash("0x1")
	old, fresh := common.HexToHash("0x9"), common.HexToHash("0x7")
	code := hexutil.Bytes(common.FromHex("0x600054506001545060006000fd")) // Read both slots, then revert.
	overrides := rpctypes.StateOverride{f.target: {Code: &code, State: &map[common.Hash]common.Hash{slot0: old, slot1: old}}}
	for _, tc := range []struct {
		name    string
		publish bool
	}{
		{"published recreation", true},
		{"discarded recreation", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hookErr error
			f.hooks.storageHook = func(ctx sdk.Context) {
				child, write := ctx.CacheContext()
				account := f.keeper.GetAccount(child, f.target)
				if hookErr = f.keeper.DeleteAccount(child, f.target); hookErr != nil {
					return
				}
				// Restore even the same code hash: the old storage still belongs to a different account.
				if hookErr = f.keeper.SetAccount(child, f.target, *account); hookErr != nil {
					return
				}
				f.keeper.SetState(child, f.target, slot1, fresh.Bytes())
				if tc.publish {
					write()
				}
			}
			args := vmtypes.TransactionArgs{To: &f.target}
			var got struct {
				Exists bool
				Slots  []common.Hash
			}
			require.NoError(t, f.client.Call(&got, "debug_traceCall", args, f.height, map[string]any{
				"stateOverrides": overrides, "tracer": `({fault:function(){},result:function(ctx,db){return {exists:db.exists(ctx.to),slots:[toHex(db.getState(ctx.to,toWord("0x0"))),toHex(db.getState(ctx.to,toWord("0x1")))]};}})`,
			}))
			require.NoError(t, hookErr)
			require.True(t, got.Exists)
			if tc.publish {
				require.Equal(t, []common.Hash{{}, fresh}, got.Slots)
			} else {
				require.Equal(t, []common.Hash{old, old}, got.Slots)
			}
			var diff struct {
				Pre, Post map[common.Address]struct{ Storage map[common.Hash]common.Hash }
			}
			require.NoError(t, f.client.Call(&diff, "debug_traceCall", args, f.height, map[string]any{
				"stateOverrides": overrides, "tracer": "prestateTracer", "tracerConfig": map[string]bool{"diffMode": true},
			}))
			require.NoError(t, hookErr)
			if tc.publish {
				require.Equal(t, map[common.Hash]common.Hash{slot0: old, slot1: old}, diff.Pre[f.target].Storage)
				require.Equal(t, map[common.Hash]common.Hash{slot1: fresh}, diff.Post[f.target].Storage)
			} else {
				require.NotContains(t, diff.Pre, f.target)
				require.NotContains(t, diff.Post, f.target)
			}
			require.Equal(t, common.Hash{}, f.keeper.GetState(f.ctx, f.target, slot1))
		})
	}
}

func TestDebugTraceCallPrestateDiffSDKHookWritesAfterEVMRevert(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
	}{
		{name: "successful hook"},
		{name: "rejected hook", failure: traceDenial{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := setupCallRPCFixture(t)
			ctx, target := fixture.ctx, fixture.target
			accounts, bank := fixture.app.GetAccountKeeper(), fixture.app.GetBankKeeper()
			denom := vmtypes.GetEVMCoinDenom()
			nonceAddr := common.HexToAddress("0x5678")
			from, to := common.HexToAddress("0x9abc"), common.HexToAddress("0xdef0")
			const initialNonce, updatedNonce uint64 = 3, 7
			const fromBalance, toBalance, transfer int64 = 9, 2, 4

			nonceAccount := accounts.NewAccountWithAddress(ctx, nonceAddr.Bytes())
			require.NoError(t, nonceAccount.SetSequence(initialNonce))
			accounts.SetAccount(ctx, nonceAccount)
			coins := func(amount int64) sdk.Coins { return sdk.NewCoins(sdk.NewInt64Coin(denom, amount)) }
			require.NoError(t, bank.MintCoins(ctx, vmtypes.ModuleName, coins(fromBalance+toBalance)))
			require.NoError(t, bank.SendCoinsFromModuleToAccount(ctx, vmtypes.ModuleName, from.Bytes(), coins(fromBalance)))
			require.NoError(t, bank.SendCoinsFromModuleToAccount(ctx, vmtypes.ModuleName, to.Bytes(), coins(toBalance)))

			var hookWriteErr error
			fixture.hooks.runOnRevert = true
			fixture.hooks.failure = tc.failure
			fixture.hooks.storageHook = func(hookCtx sdk.Context) {
				account := accounts.GetAccount(hookCtx, nonceAddr.Bytes())
				if hookWriteErr = account.SetSequence(updatedNonce); hookWriteErr != nil {
					return
				}
				accounts.SetAccount(hookCtx, account)
				hookWriteErr = bank.SendCoins(hookCtx, from.Bytes(), to.Bytes(), coins(transfer))
			}

			// Write slot zero and revert without reading any of the SDK hook's accounts.
			code := hexutil.Bytes(common.FromHex("0x600160005560006000fd"))
			config := map[string]any{
				"tracer":         "prestateTracer",
				"tracerConfig":   map[string]bool{"diffMode": true},
				"stateOverrides": rpctypes.StateOverride{target: {Code: &code}},
			}
			type accountDiff struct {
				Nonce   uint64
				Balance *hexutil.Big
			}
			var diff struct {
				Pre  map[common.Address]accountDiff
				Post map[common.Address]accountDiff
			}
			args := vmtypes.TransactionArgs{To: &target}
			require.NoError(t, fixture.client.Call(&diff, "debug_traceCall", args, fixture.height, config))
			require.NoError(t, hookWriteErr)
			require.Equal(t, []common.Hash{{}}, fixture.hooks.calls, "the hook must run and see the EVM write rolled back")
			require.NotContains(t, diff.Pre, target)
			require.NotContains(t, diff.Post, target)

			if tc.failure == nil {
				require.Equal(t, initialNonce, diff.Pre[nonceAddr].Nonce)
				require.Equal(t, updatedNonce, diff.Post[nonceAddr].Nonce)
				require.Equal(t, (*hexutil.Big)(big.NewInt(fromBalance)), diff.Pre[from].Balance)
				require.Equal(t, (*hexutil.Big)(big.NewInt(fromBalance-transfer)), diff.Post[from].Balance)
				require.Equal(t, (*hexutil.Big)(big.NewInt(toBalance)), diff.Pre[to].Balance)
				require.Equal(t, (*hexutil.Big)(big.NewInt(toBalance+transfer)), diff.Post[to].Balance)
			} else {
				for _, addr := range []common.Address{nonceAddr, from, to} {
					require.NotContains(t, diff.Pre, addr)
					require.NotContains(t, diff.Post, addr)
				}
			}
			require.Equal(t, initialNonce, accounts.GetAccount(ctx, nonceAddr.Bytes()).GetSequence())
			require.Equal(t, fromBalance, bank.GetBalance(ctx, from.Bytes(), denom).Amount.Int64())
			require.Equal(t, toBalance, bank.GetBalance(ctx, to.Bytes(), denom).Amount.Int64())
			require.Equal(t, common.Hash{}, fixture.keeper.GetState(ctx, target, common.Hash{}))
		})
	}
}
