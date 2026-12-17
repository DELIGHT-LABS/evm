package integration

import (
	"encoding/json"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	rpctypes "github.com/cosmos/evm/rpc/types"
	"github.com/cosmos/evm/x/vm/statedb"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// A native reader makes the final view observable without relying on a JS mux child.
func init() {
	tracers.DefaultDirectory.Register("testFinalAccount", func(*tracers.Context, json.RawMessage, *params.ChainConfig) (*tracers.Tracer, error) {
		var db tracing.StateDB
		var target common.Address
		var account finalTraceAccount
		return &tracers.Tracer{
			Hooks: &tracing.Hooks{
				OnTxStart: func(env *tracing.VMContext, tx *ethtypes.Transaction, _ common.Address) {
					db, target = env.StateDB, *tx.To()
				},
				OnTxEnd: func(*ethtypes.Receipt, error) {
					account = finalTraceAccount{
						Exists: db.Exist(target),
						Code:   db.GetCode(target), CodeHash: db.GetCodeHash(target),
						Balance: db.GetBalance(target).ToBig().String(), Nonce: db.GetNonce(target),
					}
				},
			},
			GetResult: func() (json.RawMessage, error) { return json.Marshal(account) },
			Stop:      func(error) {},
		}, nil
	}, false)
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

type finalTraceAccount struct {
	Exists   bool
	Code     hexutil.Bytes
	CodeHash common.Hash
	Balance  string
	Nonce    uint64
}

func TestDebugTraceCallFinalAccountOverrides(t *testing.T) {
	f := setupCallRPCFixture(t)
	f.hooks.runOnRevert = true
	target := common.HexToAddress("0x9876")
	require.Nil(t, f.keeper.GetAccount(f.ctx, target))
	code := hexutil.Bytes(common.FromHex("0x60006000fd"))
	nonce := hexutil.Uint64(7)
	balance := (*hexutil.Big)(big.NewInt(99))
	config := map[string]any{
		"tracer": "testFinalAccount",
		"stateOverrides": rpctypes.StateOverride{target: {
			Code: &code, Nonce: &nonce, Balance: &balance,
		}},
	}
	accounts := f.app.GetAccountKeeper()
	var hookErr error
	f.hooks.storageHook = func(ctx sdk.Context) {
		account := accounts.NewAccountWithAddress(ctx, target.Bytes())
		if hookErr = account.SetSequence(42); hookErr == nil {
			accounts.SetAccount(ctx, account)
		}
	}
	for _, tc := range []struct {
		name      string
		failure   error
		wantNonce uint64
	}{
		{"surviving hook", nil, 42},
		{"discarded hook", traceDenial{}, uint64(nonce)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.hooks.failure = tc.failure
			var got finalTraceAccount
			require.NoError(t, f.client.Call(&got, "debug_traceCall", vmtypes.TransactionArgs{To: &target}, f.height, config))
			require.NoError(t, hookErr)
			require.Equal(t, finalTraceAccount{Exists: true, Code: code, CodeHash: crypto.Keccak256Hash(code), Balance: "99", Nonce: tc.wantNonce}, got)
			require.Nil(t, f.keeper.GetAccount(f.ctx, target))
		})
	}
}

func TestDebugTraceCallFinalAccountHookBranches(t *testing.T) {
	f := setupCallRPCFixture(t)
	f.hooks.runOnRevert = true
	target := common.HexToAddress("0x9876")
	accounts := f.app.GetAccountKeeper()
	account := accounts.NewAccountWithAddress(f.ctx, target.Bytes())
	require.NoError(t, account.SetSequence(3))
	accounts.SetAccount(f.ctx, account)

	code := hexutil.Bytes(common.FromHex("0x60006000fd"))
	nonce := hexutil.Uint64(7)
	balance := (*hexutil.Big)(big.NewInt(99))
	config := map[string]any{
		"tracer": "testFinalAccount",
		"stateOverrides": rpctypes.StateOverride{target: {
			Code: &code, Nonce: &nonce, Balance: &balance,
		}},
	}
	original := finalTraceAccount{Exists: true, Code: code, CodeHash: crypto.Keccak256Hash(code), Balance: "99", Nonce: 7}
	restoredNonce := original
	restoredNonce.Nonce = 3
	restoredCode := original
	restoredCode.Code, restoredCode.CodeHash = hexutil.Bytes{}, ethtypes.EmptyCodeHash
	restoredBalance := original
	restoredBalance.Balance = "0"
	pubKey := secp256k1.GenPrivKey().PubKey()
	bank := f.app.GetBankKeeper()
	coins := sdk.NewCoins(sdk.NewInt64Coin(vmtypes.GetEVMCoinExtendedDenom(), 1))
	require.NoError(t, bank.MintCoins(f.ctx, vmtypes.ModuleName, coins))
	for _, tc := range []struct {
		name   string
		change func(sdk.Context) error
		want   finalTraceAccount
	}{
		{"remove", func(ctx sdk.Context) error {
			accounts.RemoveAccount(ctx, accounts.GetAccount(ctx, target.Bytes()))
			return nil
		}, finalTraceAccount{Balance: "0", Code: hexutil.Bytes{}}},
		{"recreate", func(ctx sdk.Context) error {
			accounts.RemoveAccount(ctx, accounts.GetAccount(ctx, target.Bytes()))
			newAccount := accounts.NewAccountWithAddress(ctx, target.Bytes())
			if err := newAccount.SetSequence(3); err != nil {
				return err
			}
			accounts.SetAccount(ctx, newAccount)
			return nil
		}, finalTraceAccount{Exists: true, Nonce: 3, Balance: "0", Code: hexutil.Bytes{}, CodeHash: ethtypes.EmptyCodeHash}},
		{"restore nonce", func(ctx sdk.Context) error {
			acc := accounts.GetAccount(ctx, target.Bytes())
			for _, n := range []uint64{42, 3} {
				if err := acc.SetSequence(n); err != nil {
					return err
				}
				accounts.SetAccount(ctx, acc)
			}
			return nil
		}, restoredNonce},
		{"restore balance", func(ctx sdk.Context) error {
			if err := bank.SendCoinsFromModuleToAccount(ctx, vmtypes.ModuleName, target.Bytes(), coins); err != nil {
				return err
			}
			return bank.SendCoinsFromAccountToModule(ctx, target.Bytes(), vmtypes.ModuleName, coins)
		}, restoredBalance},
		{"restore code", func(ctx sdk.Context) error {
			f.keeper.SetCodeHash(ctx, target.Bytes(), crypto.Keccak256([]byte{0x00}))
			f.keeper.DeleteCodeHash(ctx, target)
			return nil
		}, restoredCode},
		{"unchanged nonce", func(ctx sdk.Context) error {
			acc := accounts.GetAccount(ctx, target.Bytes())
			if err := acc.SetPubKey(pubKey); err != nil {
				return err
			}
			accounts.SetAccount(ctx, acc)
			return nil
		}, original},
	} {
		for _, publish := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/publish=%t", tc.name, publish), func(t *testing.T) {
				var hookErr error
				f.hooks.storageHook = func(ctx sdk.Context) {
					child, write := ctx.CacheContext()
					hookErr = tc.change(child)
					if publish {
						write()
					}
				}
				var got finalTraceAccount
				require.NoError(t, f.client.Call(&got, "debug_traceCall", vmtypes.TransactionArgs{To: &target}, f.height, config))
				require.NoError(t, hookErr)
				want := original
				if publish {
					want = tc.want
				}
				require.Equal(t, want, got)
				require.EqualValues(t, 3, accounts.GetAccount(f.ctx, target.Bytes()).GetSequence())
			})
		}
	}
}

func TestRevertedSimulationAccountReassignment(t *testing.T) {
	f := setupCallRPCFixture(t)
	f.hooks.runOnRevert = true
	sender := common.HexToAddress("0x2345")
	code := hexutil.Bytes(common.FromHex("0x60006000fd"))
	balance, nonce := (*hexutil.Big)(big.NewInt(42)), hexutil.Uint64(7)
	account := f.keeper.GetAccountOrEmpty(f.ctx, f.target)
	account.Nonce = 3
	require.NoError(t, f.keeper.SetAccount(f.ctx, f.target, account))
	var hookErr error
	f.hooks.storageHook = func(ctx sdk.Context) {
		db := statedb.New(ctx, f.keeper, statedb.NewEmptyTxConfig())
		db.SetBalance(f.target, new(uint256.Int), tracing.BalanceChangeUnspecified)
		db.SetNonce(f.target, 3, tracing.NonceChangeUnspecified)
		hookErr = db.Commit()
	}
	var diff struct {
		Post map[common.Address]struct {
			Balance string
			Nonce   uint64
		}
	}
	args := vmtypes.TransactionArgs{From: &sender, To: &f.target}
	require.NoError(t, f.client.Call(&diff, "debug_traceCall", args, f.height, map[string]any{
		"tracer":         "prestateTracer",
		"tracerConfig":   map[string]bool{"diffMode": true},
		"stateOverrides": rpctypes.StateOverride{f.target: {Code: &code, Balance: &balance, Nonce: &nonce}},
	}))
	require.NoError(t, hookErr)
	require.Equal(t, "0x0", diff.Post[f.target].Balance)
	require.EqualValues(t, 3, diff.Post[f.target].Nonce)
}

func TestDebugTraceCallUnchangedCodeHashWrites(t *testing.T) {
	f := setupCallRPCFixture(t)
	f.hooks.runOnRevert = true
	accounts := f.app.GetAccountKeeper()
	empty := common.HexToAddress("0x9876")
	accounts.SetAccount(f.ctx, accounts.NewAccountWithAddress(f.ctx, empty.Bytes()))
	override := hexutil.Bytes(common.FromHex("0x60006000fd"))
	for _, target := range []common.Address{f.target, empty} {
		hash := f.keeper.GetCodeHash(f.ctx, target)
		code := f.keeper.GetCode(f.ctx, hash)
		for _, explicit := range []bool{true, false} {
			for _, publish := range []bool{true, false} {
				t.Run(fmt.Sprintf("contract=%t/explicit=%t/publish=%t", target == f.target, explicit, publish), func(t *testing.T) {
					var hookErr error
					f.hooks.storageHook = func(ctx sdk.Context) {
						child, write := ctx.CacheContext()
						switch {
						case !explicit:
							account := f.keeper.GetAccount(child, target)
							account.Nonce++
							hookErr = f.keeper.SetAccount(child, target, *account)
						case target == empty:
							f.keeper.DeleteCodeHash(child, target)
						default:
							f.keeper.SetCodeHash(child, target.Bytes(), hash.Bytes())
						}
						if publish {
							write()
						}
					}
					var got finalTraceAccount
					require.NoError(t, f.client.Call(&got, "debug_traceCall", vmtypes.TransactionArgs{To: &target}, f.height, map[string]any{
						"tracer": "testFinalAccount", "stateOverrides": rpctypes.StateOverride{target: {Code: &override}},
					}))
					require.NoError(t, hookErr)
					wantCode, wantHash := []byte(override), crypto.Keccak256Hash(override)
					if explicit && publish {
						wantCode, wantHash = code, hash
					}
					require.Equal(t, hexutil.Encode(wantCode), hexutil.Encode(got.Code))
					require.Equal(t, wantHash, got.CodeHash)
				})
			}
		}
	}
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
	// Revert without reading either slot. Recreation must invalidate even
	// override-only slots with no corresponding SDK delete or SLOAD.
	code := hexutil.Bytes(common.FromHex("0x60006000fd"))
	slots := map[common.Hash]common.Hash{slot0: old, slot1: old}
	for _, tc := range []struct {
		name    string
		publish bool
		account rpctypes.OverrideAccount
	}{
		{"published recreation", true, rpctypes.OverrideAccount{Code: &code, State: &slots}},
		{"published recreation with stateDiff", true, rpctypes.OverrideAccount{Code: &code, StateDiff: &slots}},
		{"discarded recreation", false, rpctypes.OverrideAccount{Code: &code, State: &slots}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			overrides := rpctypes.StateOverride{f.target: tc.account}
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
