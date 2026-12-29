package statedb_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/evm/x/vm/statedb"
	"github.com/cosmos/evm/x/vm/store/snapshotkv"
	"github.com/cosmos/evm/x/vm/types"

	"cosmossdk.io/log/v2"

	"github.com/cosmos/cosmos-sdk/store/v2/rootmulti"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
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

type objAwareKeeper struct {
	*atomicTestKeeper
	objKey *storetypes.ObjectStoreKey
}

func (k *objAwareKeeper) KVStoreKeys() map[string]storetypes.StoreKey {
	return map[string]storetypes.StoreKey{
		k.key.Name():    k.key,
		k.objKey.Name(): k.objKey,
	}
}

func newNativeObjCacheDB(t *testing.T, name string) (*statedb.StateDB, sdk.Context, *storetypes.ObjectStoreKey) {
	t.Helper()
	kvKey := storetypes.NewKVStoreKey(name + "_kv")
	objKey := storetypes.NewObjectStoreKey(name + "_obj")
	cms := rootmulti.NewStore(dbm.NewMemDB(), log.NewNopLogger())
	cms.MountStoreWithDB(kvKey, storetypes.StoreTypeIAVL, nil)
	cms.MountStoreWithDB(objKey, storetypes.StoreTypeObject, nil)
	require.NoError(t, cms.LoadLatestVersion())

	ctx := sdk.NewContext(cms, sdk.Context{}.BlockHeader(), false, log.NewNopLogger()).
		WithEventManager(sdk.NewEventManager())
	keeper := &objAwareKeeper{
		atomicTestKeeper: &atomicTestKeeper{key: kvKey},
		objKey:           objKey,
	}
	return statedb.New(ctx, keeper, emptyTxConfig), ctx, objKey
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

func TestNativeRootObjKVStoreRollbackAndGuard(t *testing.T) {
	db, ctx, objKey := newNativeObjCacheDB(t, "native")

	root, err := db.BeginNativeAction()
	require.NoError(t, err)
	rootObj := root.MultiStore().GetObjKVStore(objKey)
	rootObj.Set([]byte("kept"), "v1")
	require.Panics(t, rootObj.(snapshotkv.CacheObjKVStore).Write)

	frame := db.Snapshot()
	action, err := db.BeginNativeAction()
	require.NoError(t, err)
	child, writeChild := action.CacheContext()
	child.ObjectStore(objKey).Set([]byte("kept"), "v2")
	child.ObjectStore(objKey).Set([]byte("child"), "lost")
	staleObj := action.MultiStore().GetObjKVStore(objKey)
	wrappedObj := rootObj.CacheWrap().(snapshotkv.CacheObjKVStore)
	wrappedObj.Set([]byte("wrapped"), "lost")
	writeChild()
	require.Equal(t, "v2", root.ObjectStore(objKey).Get([]byte("kept")))
	require.Equal(t, "lost", root.ObjectStore(objKey).Get([]byte("child")))

	db.RevertToSnapshot(frame)
	_, err = db.BeginNativeAction()
	require.NoError(t, err)

	require.Panics(t, func() { staleObj.Set([]byte("stale"), "bad") })
	require.Panics(t, wrappedObj.Write)
	require.Equal(t, "v1", root.ObjectStore(objKey).Get([]byte("kept")))
	require.Nil(t, root.ObjectStore(objKey).Get([]byte("child")))

	require.NoError(t, db.Commit())
	require.Equal(t, "v1", ctx.ObjectStore(objKey).Get([]byte("kept")))
	require.Nil(t, ctx.ObjectStore(objKey).Get([]byte("child")))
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

func TestNativeCacheViewValidatesKeysImmediately(t *testing.T) {
	db, _, keeper := newNativeCacheDB(t)
	action, err := db.BeginNativeAction()
	require.NoError(t, err)

	ms := action.MultiStore()
	unknownKV := storetypes.NewKVStoreKey("unknown")
	unknownObj := storetypes.NewObjectStoreKey("unknown_obj")
	require.Panics(t, func() { ms.GetStore(nil) })
	require.Panics(t, func() { ms.GetKVStore(unknownKV) })
	require.Panics(t, func() { ms.GetObjKVStore(keeper.key) })
	require.Panics(t, func() { ms.GetObjKVStore(unknownObj) })

	versioned, err := ms.CacheMultiStoreWithVersion(1)
	require.NoError(t, err)
	require.Panics(t, versioned.Write)
}

func TestPrecompileCheckpointDeepCopiesEventAttributes(t *testing.T) {
	db, _, _ := newNativeCacheDB(t)
	root, err := db.BeginNativeAction()
	require.NoError(t, err)
	root.EventManager().EmitEvent(sdk.NewEvent("before", sdk.NewAttribute("k", "v1")))

	frame := db.Snapshot()
	_, err = db.BeginNativeAction()
	require.NoError(t, err)
	// Mutate the existing event's attribute slice in place after the checkpoint.
	root.EventManager().Events()[0].Attributes[0].Value = "mutated"

	db.RevertToSnapshot(frame)
	events := root.EventManager().Events()
	require.Len(t, events, 1)
	require.Equal(t, "v1", events[0].Attributes[0].Value)
}

func TestCacheResetsProcessedEventsCountForFreshCacheCtx(t *testing.T) {
	_, ctx, keeper := newNativeCacheDB(t)
	ctx.EventManager().EmitEvents(sdk.Events{
		sdk.NewEvent("pre_existing_1"),
		sdk.NewEvent("pre_existing_2"),
	})

	db := statedb.New(ctx, keeper, emptyTxConfig)
	require.True(t, db.IsEventProcessed(0))
	require.True(t, db.IsEventProcessed(1))

	action, err := db.BeginNativeAction()
	require.NoError(t, err)
	require.Empty(t, action.EventManager().Events())
	require.False(t, db.IsEventProcessed(0))
}

func TestNestedCacheOpenedInsideRevertedFrameExpires(t *testing.T) {
	t.Run("kv cache-wrap and two-level child", func(t *testing.T) {
		for _, reuseIndex := range []bool{false, true} {
			db, ctx, keeper := newNativeCacheDB(t)
			root, err := db.BeginNativeAction()
			require.NoError(t, err)
			handle := root.MultiStore().GetKVStore(keeper.key)
			handle.Set([]byte("k"), []byte("before"))

			outer := handle.CacheWrap().(storetypes.CacheKVStore)
			outer.Set([]byte("keep"), []byte("outer-val"))
			sibling := outer.CacheWrap().(storetypes.CacheKVStore)
			sibling.Set([]byte("sib"), []byte("sib-val"))

			rev := db.Snapshot()
			_, err = db.BeginNativeAction()
			require.NoError(t, err)
			inner := outer.CacheWrap().(storetypes.CacheKVStore)
			inner.Set([]byte("k"), []byte("inner-stale"))
			inner2 := inner.CacheWrap().(storetypes.CacheKVStore)
			inner2.Set([]byte("k2"), []byte("inner2-stale"))

			db.RevertToSnapshot(rev)
			if reuseIndex {
				_, err = db.BeginNativeAction()
				require.NoError(t, err)
			}

			require.Panics(t, inner.Write)
			require.Panics(t, inner2.Write)
			require.NotPanics(t, sibling.Write)
			require.NotPanics(t, outer.Write)

			require.NoError(t, db.Commit())
			require.Equal(t, []byte("before"), ctx.KVStore(keeper.key).Get([]byte("k")))
			require.Nil(t, ctx.KVStore(keeper.key).Get([]byte("k2")))
			require.Equal(t, []byte("outer-val"), ctx.KVStore(keeper.key).Get([]byte("keep")))
			require.Equal(t, []byte("sib-val"), ctx.KVStore(keeper.key).Get([]byte("sib")))
		}
	})

	t.Run("objkv cache-wrap", func(t *testing.T) {
		db, ctx, objKey := newNativeObjCacheDB(t, "nested_obj")

		root, err := db.BeginNativeAction()
		require.NoError(t, err)
		handle := root.MultiStore().GetObjKVStore(objKey)
		handle.Set([]byte("k"), "before")

		outer := handle.CacheWrap().(snapshotkv.CacheObjKVStore)
		outer.Set([]byte("keep"), "outer-val")

		rev := db.Snapshot()
		_, err = db.BeginNativeAction()
		require.NoError(t, err)
		inner := outer.CacheWrap().(snapshotkv.CacheObjKVStore)
		inner.Set([]byte("k"), "inner-stale")

		db.RevertToSnapshot(rev)
		require.Panics(t, inner.Write)
		require.NotPanics(t, outer.Write)

		require.NoError(t, db.Commit())
		require.Equal(t, "before", ctx.ObjectStore(objKey).Get([]byte("k")))
		require.Equal(t, "outer-val", ctx.ObjectStore(objKey).Get([]byte("keep")))
	})

	t.Run("sdk CacheContext nested child", func(t *testing.T) {
		for _, reuseIndex := range []bool{false, true} {
			db, ctx, keeper := newNativeCacheDB(t)
			root, err := db.BeginNativeAction()
			require.NoError(t, err)
			root.KVStore(keeper.key).Set([]byte("k"), []byte("before"))

			outer, writeOuter := root.CacheContext()
			outer.KVStore(keeper.key).Set([]byte("keep"), []byte("outer-val"))

			rev := db.Snapshot()
			_, err = db.BeginNativeAction()
			require.NoError(t, err)
			inner, writeInner := outer.CacheContext()
			inner.KVStore(keeper.key).Set([]byte("k"), []byte("inner-stale"))
			outerKVInner := outer.MultiStore().GetKVStore(keeper.key).CacheWrap().(storetypes.CacheKVStore)
			outerKVInner.Set([]byte("k2"), []byte("inner2-stale"))

			db.RevertToSnapshot(rev)
			if reuseIndex {
				_, err = db.BeginNativeAction()
				require.NoError(t, err)
			}

			require.Panics(t, writeInner)
			require.Panics(t, outerKVInner.Write)
			require.NotPanics(t, writeOuter)

			require.NoError(t, db.Commit())
			require.Equal(t, []byte("before"), ctx.KVStore(keeper.key).Get([]byte("k")))
			require.Nil(t, ctx.KVStore(keeper.key).Get([]byte("k2")))
			require.Equal(t, []byte("outer-val"), ctx.KVStore(keeper.key).Get([]byte("keep")))
		}
	})
}

func TestNestedStateDBRejectedAtPrecompileLimitDoesNotGrowParentSnapshot(t *testing.T) {
	db, _, keeper := newNativeCacheDB(t)
	var action sdk.Context
	var err error
	for i := uint64(0); i < types.MaxPrecompileCalls; i++ {
		action, err = db.BeginNativeAction()
		require.NoError(t, err)
	}
	versionBefore := action.MultiStore().LatestVersion()

	child := statedb.New(action, keeper, emptyTxConfig)
	_, err = child.BeginNativeAction()
	require.ErrorContains(t, err, "max calls to precompiles")
	require.Equal(t, versionBefore, action.MultiStore().LatestVersion())
}

func TestNestedStateDBInnerBranchExpiresWhenOuterReverts(t *testing.T) {
	t.Run("inner branch write and reads panic after outer revert", func(t *testing.T) {
		outer, ctx, keeper := newNativeCacheDB(t)
		outerRev := outer.Snapshot()
		frame, err := outer.BeginNativeAction()
		require.NoError(t, err)

		child := statedb.New(frame, keeper, emptyTxConfig)
		childAction, err := child.BeginNativeAction()
		require.NoError(t, err)
		childAction.KVStore(keeper.key).Set([]byte("review-child"), []byte("reverted"))
		childAction.EventManager().EmitEvent(sdk.NewEvent("discarded-child"))

		inner, writeInner := childAction.CacheContext()
		inner.KVStore(keeper.key).Set([]byte("review-late"), []byte("late"))

		outer.RevertToSnapshot(outerRev)
		replacement, err := outer.BeginNativeAction()
		require.NoError(t, err)
		replacement.KVStore(keeper.key).Set([]byte("kept"), []byte("fresh"))

		require.Panics(t, inner.MultiStore().(storetypes.CacheMultiStore).Write)
		require.Panics(t, writeInner)
		require.Panics(t, func() { _ = child.Commit() })
		require.Panics(t, func() { _ = inner.KVStore(keeper.key).Get([]byte("review-child")) })
		require.Panics(t, func() { _ = childAction.KVStore(keeper.key).Get([]byte("review-child")) })

		require.NoError(t, outer.Commit())
		require.Equal(t, []byte("fresh"), ctx.KVStore(keeper.key).Get([]byte("kept")))
		require.Nil(t, ctx.KVStore(keeper.key).Get([]byte("review-child")))
		require.Nil(t, ctx.KVStore(keeper.key).Get([]byte("review-late")))
		require.Empty(t, ctx.EventManager().Events())
	})

	t.Run("child committed before outer revert is discarded cleanly", func(t *testing.T) {
		outer, ctx, keeper := newNativeCacheDB(t)
		outerRev := outer.Snapshot()
		frame, err := outer.BeginNativeAction()
		require.NoError(t, err)

		child := statedb.New(frame, keeper, emptyTxConfig)
		childAction, err := child.BeginNativeAction()
		require.NoError(t, err)
		inner, writeInner := childAction.CacheContext()
		inner.KVStore(keeper.key).Set([]byte("nested"), []byte("value"))
		writeInner()
		require.NoError(t, child.Commit())
		require.Equal(t, []byte("value"), frame.KVStore(keeper.key).Get([]byte("nested")))

		outer.RevertToSnapshot(outerRev)
		require.NoError(t, outer.Commit())
		require.Nil(t, ctx.KVStore(keeper.key).Get([]byte("nested")))
	})
}
