package statedb_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/cosmos/evm/x/vm/statedb"

	storetypes "cosmossdk.io/store/types"

	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

func newNativeCacheDB(t *testing.T) (*statedb.StateDB, sdk.Context, *atomicTestKeeper) {
	t.Helper()
	key := storetypes.NewKVStoreKey("native_cache")
	ctx := testutil.DefaultContext(key, storetypes.NewTransientStoreKey("native_cache_t")).
		WithEventManager(sdk.NewEventManager())
	keeper := &atomicTestKeeper{key: key}
	return statedb.New(ctx, keeper, emptyTxConfig), ctx, keeper
}

func TestNativeRootCacheRejectsDirectWrite(t *testing.T) {
	db, ctx, keeper := newNativeCacheDB(t)
	action, err := db.BeginNativeAction()
	require.NoError(t, err)
	key := []byte("value")
	kv := action.MultiStore().GetKVStore(keeper.key)
	kv.Set(key, []byte("pending"))
	action.EventManager().EmitEvent(sdk.NewEvent("pending"))

	require.Panics(t, action.MultiStore().(storetypes.CacheMultiStore).Write)
	require.Panics(t, kv.(storetypes.CacheKVStore).Write)
	require.Nil(t, ctx.KVStore(keeper.key).Get(key))
	require.Empty(t, ctx.EventManager().Events())

	require.NoError(t, db.Commit())
	require.Equal(t, []byte("pending"), ctx.KVStore(keeper.key).Get(key))
	require.Equal(t, sdk.Events{sdk.NewEvent("pending")}, ctx.EventManager().Events())
}

func TestNativeCacheWrittenDescendantsRevertWithOuterEVMFrame(t *testing.T) {
	db, ctx, keeper := newNativeCacheDB(t)
	root, err := db.BeginNativeAction()
	require.NoError(t, err)
	shared := []byte("shared")
	childKey := []byte("child")
	sibling, writeSibling := root.CacheContext()
	sibling.KVStore(keeper.key).Set(shared, []byte("sibling"))
	sibling.EventManager().EmitEvent(sdk.NewEvent("sibling"))
	writeSibling()
	kept := common.HexToAddress("0x10")
	db.AddBalance(kept, uint256.NewInt(3), tracing.BalanceChangeUnspecified)

	frame := db.Snapshot()
	action, err := db.BeginNativeAction()
	require.NoError(t, err)
	child, writeChild := action.CacheContext()
	nested, writeNested := child.CacheContext()
	nested.KVStore(keeper.key).Set(shared, []byte("nested"))
	nested.KVStore(keeper.key).Set(childKey, []byte("value"))
	nested.EventManager().EmitEvent(sdk.NewEvent("nested"))
	lost := common.HexToAddress("0x30")
	db.AddBalance(lost, uint256.NewInt(7), tracing.BalanceChangeUnspecified)
	db.SetNonce(lost, 4, tracing.NonceChangeUnspecified)
	db.AddLog(&ethtypes.Log{Address: lost})
	db.AddRefund(21)

	require.Nil(t, child.KVStore(keeper.key).Get(childKey))
	require.Empty(t, child.EventManager().Events())
	writeNested()
	require.Equal(t, []byte("nested"), child.KVStore(keeper.key).Get(shared))
	require.Equal(t, sdk.Events{sdk.NewEvent("nested")}, child.EventManager().Events())
	require.Nil(t, action.KVStore(keeper.key).Get(childKey))
	require.Equal(t, sdk.Events{sdk.NewEvent("sibling")}, action.EventManager().Events())
	writeChild()
	require.Equal(t, []byte("value"), action.KVStore(keeper.key).Get(childKey))
	require.Equal(t, sdk.Events{sdk.NewEvent("sibling"), sdk.NewEvent("nested")}, action.EventManager().Events())

	db.RevertToSnapshot(frame)
	require.Equal(t, uint256.NewInt(3), db.GetBalance(kept))
	require.Zero(t, db.GetBalance(lost).Sign())
	require.Zero(t, db.GetNonce(lost))
	require.Empty(t, db.Logs())
	require.Zero(t, db.GetRefund())
	require.Nil(t, root.KVStore(keeper.key).Get(childKey))
	require.Equal(t, []byte("sibling"), root.KVStore(keeper.key).Get(shared))
	require.Equal(t, sdk.Events{sdk.NewEvent("sibling")}, root.EventManager().Events())
	require.NoError(t, db.Commit())
	require.Nil(t, ctx.KVStore(keeper.key).Get(childKey))
	require.Equal(t, []byte("sibling"), ctx.KVStore(keeper.key).Get(shared))
	require.Equal(t, sdk.Events{sdk.NewEvent("sibling")}, ctx.EventManager().Events())
	require.Equal(t, uint256.NewInt(3), keeper.GetAccount(ctx, kept).Balance)
	require.Nil(t, keeper.GetAccount(ctx, lost))
}

func TestNativeRootCacheRemainsUsableAfterInnerEVMRevert(t *testing.T) {
	db, ctx, keeper := newNativeCacheDB(t)
	root, err := db.BeginNativeAction()
	require.NoError(t, err)
	root.KVStore(keeper.key).Set([]byte("before"), []byte("kept"))
	root.EventManager().EmitEvent(sdk.NewEvent("before"))

	frame := db.Snapshot()
	callback, err := db.BeginNativeAction()
	require.NoError(t, err)
	callback.KVStore(keeper.key).Set([]byte("callback"), []byte("lost"))
	callback.EventManager().EmitEvent(sdk.NewEvent("callback"))
	callback.GasMeter().ConsumeGas(5, "callback")
	gas := callback.GasMeter().GasConsumed()
	db.RevertToSnapshot(frame)

	require.Equal(t, gas, root.GasMeter().GasConsumed())
	require.Nil(t, root.KVStore(keeper.key).Get([]byte("callback")))
	require.Equal(t, []byte("kept"), root.KVStore(keeper.key).Get([]byte("before")))
	require.Equal(t, sdk.Events{sdk.NewEvent("before")}, root.EventManager().Events())
	root.KVStore(keeper.key).Set([]byte("after"), []byte("kept"))
	root.EventManager().EmitEvent(sdk.NewEvent("after"))
	require.NoError(t, db.Commit())
	require.Equal(t, []byte("kept"), ctx.KVStore(keeper.key).Get([]byte("after")))
	require.Nil(t, ctx.KVStore(keeper.key).Get([]byte("callback")))
	require.Equal(t, sdk.Events{sdk.NewEvent("before"), sdk.NewEvent("after")}, ctx.EventManager().Events())
}

func TestNativeRootCheckpointRevertEvictsLazyAccountReads(t *testing.T) {
	db, ctx, keeper := newNativeCacheDB(t)
	addr := common.HexToAddress("0x50")
	require.NoError(t, keeper.SetAccount(ctx, addr, statedb.Account{Balance: uint256.NewInt(2)}))
	frame := db.Snapshot()
	action, err := db.BeginNativeAction()
	require.NoError(t, err)
	require.NoError(t, keeper.SetAccount(action, addr, statedb.Account{Balance: uint256.NewInt(11)}))
	require.Equal(t, uint256.NewInt(11), db.GetBalance(addr))
	require.True(t, db.Exist(addr))

	db.RevertToSnapshot(frame)

	require.Equal(t, uint256.NewInt(2), db.GetBalance(addr), "rollback must evict the read-only cached account")
	require.NoError(t, db.Commit())
	require.Equal(t, uint256.NewInt(2), keeper.GetAccount(ctx, addr).Balance)
}

func TestNativeRetainedKVHandleFollowsCheckpoint(t *testing.T) {
	for _, name := range []string{"root", "root/cache-wrap"} {
		t.Run(name, func(t *testing.T) {
			db, ctx, keeper := newNativeCacheDB(t)
			action, err := db.BeginNativeAction()
			require.NoError(t, err)
			key := []byte("value")
			retained := action.MultiStore().GetKVStore(keeper.key)
			retained.Set(key, []byte("before"))
			wrapped := name == "root/cache-wrap"
			if wrapped {
				retained = retained.CacheWrap().(storetypes.KVStore)
			}
			frame := db.Snapshot()
			callback, err := db.BeginNativeAction()
			require.NoError(t, err)

			retained.Set(key, []byte("callback"))
			if wrapped {
				retained.(storetypes.CacheKVStore).Write()
			}
			require.Equal(t, []byte("callback"), callback.KVStore(keeper.key).Get(key))
			db.RevertToSnapshot(frame)

			require.Equal(t, []byte("before"), action.KVStore(keeper.key).Get(key))
			require.NoError(t, db.Commit())
			require.Equal(t, []byte("before"), ctx.KVStore(keeper.key).Get(key))
		})
	}
}

func TestNativeKVHandleCreatedInRevertedCallbackExpires(t *testing.T) {
	db, _, keeper := newNativeCacheDB(t)
	action, err := db.BeginNativeAction()
	require.NoError(t, err)
	key := []byte("value")
	parent := action.MultiStore().GetKVStore(keeper.key)
	parent.Set(key, []byte("before"))
	frame := db.Snapshot()
	callback, err := db.BeginNativeAction()
	require.NoError(t, err)
	stale := callback.MultiStore().GetKVStore(keeper.key)
	wrapped := parent.CacheWrap().(storetypes.CacheKVStore)
	wrapped.Set(key, []byte("failed"))
	db.RevertToSnapshot(frame)
	_, err = db.BeginNativeAction()
	require.NoError(t, err)

	require.Panics(t, func() { stale.Set(key, []byte("stale")) })
	require.Panics(t, wrapped.Write)
	require.Equal(t, []byte("before"), parent.Get(key))
}
