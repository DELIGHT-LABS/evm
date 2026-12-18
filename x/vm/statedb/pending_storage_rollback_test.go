package statedb

import (
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/cosmos/evm/x/vm/store/snapshotmulti"
	"github.com/cosmos/evm/x/vm/types"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

type pendingStorageTestKeeper struct {
	Keeper
	key     *storetypes.KVStoreKey
	blocked common.Address
}

func (k *pendingStorageTestKeeper) KVStoreKeys() map[string]storetypes.StoreKey {
	return map[string]storetypes.StoreKey{k.key.Name(): k.key}
}

func (*pendingStorageTestKeeper) GetAccount(sdk.Context, common.Address) *Account { return nil }

func (k *pendingStorageTestKeeper) SetAccount(_ sdk.Context, addr common.Address, _ Account) error {
	if addr == k.blocked {
		return errors.New("blocked account")
	}
	return nil
}

func (k *pendingStorageTestKeeper) GetState(ctx sdk.Context, addr common.Address, slot common.Hash) common.Hash {
	return common.BytesToHash(ctx.KVStore(k.key).Get(append(types.AddressStoragePrefix(addr), slot[:]...)))
}

func (k *pendingStorageTestKeeper) SetState(ctx sdk.Context, addr common.Address, slot common.Hash, value []byte) {
	ctx.KVStore(k.key).Set(append(types.AddressStoragePrefix(addr), slot[:]...), value)
}

func newPendingRollbackDB(t *testing.T, useJournal bool) (*StateDB, *pendingStorageTestKeeper, sdk.Context) {
	t.Helper()
	key := storetypes.NewKVStoreKey("evm")
	ctx := testutil.DefaultContext(key, storetypes.NewTransientStoreKey("evm_t"))
	keeper := &pendingStorageTestKeeper{key: key}
	db := New(ctx, keeper, NewEmptyTxConfig())
	cache, err := db.GetCacheContext()
	require.NoError(t, err)
	if useJournal {
		require.True(t, db.snapshotter.(*snapshotmulti.Store).EnableJournal())
	}
	return db, keeper, cache
}

// Exercise consumption after success without connecting it to production flushes.
func flushAndConsumeForTest(t *testing.T, db *StateDB, objects ...*stateObject) error {
	t.Helper()
	require.NoError(t, db.AddPrecompileFn(db.MultiStoreSnapshot()))
	if err := db.FlushToCacheCtx(); err != nil {
		return err
	}
	for _, obj := range objects {
		obj.consumePendingStorage()
	}
	return nil
}

func TestPendingStorageNestedRollback(t *testing.T) {
	for name, useJournal := range map[string]bool{"stacked_cache": false, "journal": true} {
		t.Run(name, func(t *testing.T) {
			db, keeper, cache := newPendingRollbackDB(t, useJournal)
			addr, slot, otherSlot := common.Address{1}, common.Hash{1}, common.Hash{2}
			first, second, zero := common.Hash{11}, common.Hash{22}, common.Hash{}
			obj := db.createObject(addr)
			obj.SetState(slot, first)
			outer := db.Snapshot()
			// The outer flush must restore both keys until the write to otherSlot
			// is reverted. Only slot predates the snapshot.
			obj.SetState(otherSlot, second)
			require.NoError(t, flushAndConsumeForTest(t, db, obj))
			require.Empty(t, obj.pendingStorage)

			inner := db.Snapshot()
			obj.SetState(slot, second)
			require.NoError(t, flushAndConsumeForTest(t, db, obj))
			require.Empty(t, obj.pendingStorage)
			require.Equal(t, second, keeper.GetState(cache, addr, slot))
			db.RevertToSnapshot(inner)
			require.Equal(t, first, obj.GetState(slot))
			require.Equal(t, first, keeper.GetState(cache, addr, slot))
			require.Empty(t, obj.pendingStorage)

			db.RevertToSnapshot(outer)
			require.Equal(t, first, obj.GetState(slot))
			require.Equal(t, zero, obj.GetState(otherSlot))
			require.Equal(t, zero, keeper.GetState(cache, addr, slot))
			require.Equal(t, zero, keeper.GetState(cache, addr, otherSlot))
			require.Equal(t, []common.Hash{slot}, obj.sortedPendingStorageKeys())
			require.NoError(t, flushAndConsumeForTest(t, db, obj))
			require.Equal(t, first, keeper.GetState(cache, addr, slot))
			require.Empty(t, obj.pendingStorage)
		})
	}
}

func TestPendingStorageRollbackKeepsPreviouslyPendingSlot(t *testing.T) {
	db, _, _ := newPendingRollbackDB(t, false)
	obj := db.createObject(common.Address{1})
	slot, first := common.Hash{1}, common.Hash{11}
	obj.SetState(slot, first)

	snapshot := db.Snapshot()
	obj.SetState(slot, common.Hash{22})
	db.RevertToSnapshot(snapshot)
	require.Equal(t, first, obj.GetState(slot))
	require.Equal(t, []common.Hash{slot}, obj.sortedPendingStorageKeys())
}

func TestPendingStorageFailedFlushCanRetry(t *testing.T) {
	db, keeper, cache := newPendingRollbackDB(t, true)
	addr, blockedAddr := common.Address{1}, common.Address{2}
	slot, value := common.Hash{1}, common.Hash{11}
	obj, blocked := db.createObject(addr), db.createObject(blockedAddr)
	obj.SetState(slot, value)
	blocked.SetState(slot, value)
	keeper.blocked = blockedAddr
	dirtyCount := db.journal.dirties[addr]
	require.ErrorContains(t, flushAndConsumeForTest(t, db, obj, blocked), "blocked account")
	require.Equal(t, value, keeper.GetState(cache, addr, slot))
	require.Equal(t, []common.Hash{slot}, obj.sortedPendingStorageKeys())
	require.Equal(t, []common.Hash{slot}, blocked.sortedPendingStorageKeys())

	keeper.blocked = common.Address{}
	require.NoError(t, flushAndConsumeForTest(t, db, obj, blocked))
	require.Equal(t, value, keeper.GetState(cache, blockedAddr, slot))
	require.Empty(t, obj.pendingStorage)
	require.Empty(t, blocked.pendingStorage)
	require.Equal(t, dirtyCount, db.journal.dirties[addr])
}

func TestPendingStorageMultistoreRollbackBeforeFlush(t *testing.T) {
	db, keeper, cache := newPendingRollbackDB(t, true)
	obj := db.createObject(common.Address{1})
	slot, value := common.Hash{1}, common.Hash{11}
	obj.SetState(slot, value)
	for range types.MaxPrecompileCalls {
		require.NoError(t, db.AddPrecompileFn(db.MultiStoreSnapshot()))
	}

	snapshot := db.MultiStoreSnapshot()
	require.ErrorContains(t, db.AddPrecompileFn(snapshot), "max calls to precompiles")
	db.RevertMultiStore(snapshot)
	require.Equal(t, []common.Hash{slot}, obj.sortedPendingStorageKeys())
	require.Equal(t, common.Hash{}, keeper.GetState(cache, obj.address, slot))
}

func TestPendingStorageFlushUndoSkipsReplacedObject(t *testing.T) {
	db, _, _ := newPendingRollbackDB(t, false)
	addr, oldSlot, newSlot := common.Address{1}, common.Hash{1}, common.Hash{2}
	old := db.createObject(addr)
	old.SetState(oldSlot, common.Hash{11})
	snapshot := db.Snapshot()
	require.NoError(t, flushAndConsumeForTest(t, db, old))

	// Simulate dropping and reloading a state object at the same address.
	replacement := newObject(db, addr, Account{})
	replacement.markStoragePending(newSlot)
	db.stateObjects[addr] = replacement
	db.RevertToSnapshot(snapshot)
	require.Equal(t, []common.Hash{newSlot}, replacement.sortedPendingStorageKeys())
	require.Empty(t, old.pendingStorage)
}
