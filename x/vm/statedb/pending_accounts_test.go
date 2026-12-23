package statedb

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/cosmos/evm/x/vm/store/snapshotmulti"
	"github.com/cosmos/evm/x/vm/types"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

func TestPendingAccountsTracksDirtyChanges(t *testing.T) {
	first, second := common.Address{1}, common.Address{2}
	for _, entry := range []JournalEntry{
		createObjectChange{account: &second},
		balanceChange{account: &second},
		nonceChange{account: &second},
		codeChange{account: &second},
		storageChange{account: &second},
		selfDestructChange{account: &second},
	} {
		j := newJournal()
		j.append(entry)
		require.Equal(t, []common.Address{second}, j.sortedPendingAccounts(), "%T", entry)
		j.append(entry)
		j.append(storageChange{account: &first})
		require.Equal(t, []common.Address{first, second}, j.sortedPendingAccounts())
		require.Equal(t, map[common.Address]int{first: 1, second: 2}, j.dirties)
	}
}

func TestPendingAccountsIgnoresOtherJournalEntries(t *testing.T) {
	addr := common.Address{1}
	j := newJournal()
	for _, entry := range []JournalEntry{
		createContractChange{account: &addr},
		transientStorageChange{account: &addr},
		refundChange{},
		addLogChange{},
		accessListAddAccountChange{address: &addr},
		accessListAddSlotChange{address: &addr},
		precompileCallChange{},
		storageFlushChange{},
		accountFlushChange{},
	} {
		j.append(entry)
		require.Nil(t, j.pendingAccounts, "%T", entry)
		require.Empty(t, j.dirties)
	}
}

func TestPendingAccountsRollbackRestoresPriorMembership(t *testing.T) {
	addr := common.Address{1}
	for name, change := range map[string]func(*StateDB, *stateObject){
		"balance":       func(_ *StateDB, obj *stateObject) { obj.SetBalance(uint256.NewInt(1)) },
		"nonce":         func(_ *StateDB, obj *stateObject) { obj.SetNonce(1) },
		"code":          func(_ *StateDB, obj *stateObject) { obj.SetCode(common.Hash{1}, []byte{0}) },
		"storage":       func(_ *StateDB, obj *stateObject) { obj.SetState(common.Hash{1}, common.Hash{2}) },
		"self_destruct": func(db *StateDB, _ *stateObject) { db.SelfDestruct(addr) },
	} {
		t.Run(name, func(t *testing.T) {
			db, _, _ := newPendingRollbackDB(t, true)
			obj := db.createObject(addr)
			outer := db.Snapshot()
			db.journal.consumePendingAccounts([]common.Address{addr})
			require.Empty(t, db.journal.pendingAccounts)
			inner := db.Snapshot()
			change(db, obj)
			require.Equal(t, []common.Address{addr}, db.journal.sortedPendingAccounts())
			db.RevertToSnapshot(inner)
			require.Empty(t, db.journal.pendingAccounts)
			db.RevertToSnapshot(outer)
			require.Equal(t, []common.Address{addr}, db.journal.sortedPendingAccounts())
			require.Equal(t, 1, db.journal.dirties[addr])
			snapshot := db.Snapshot()
			change(db, obj)
			db.RevertToSnapshot(snapshot)
			require.Equal(t, []common.Address{addr}, db.journal.sortedPendingAccounts())
			require.Equal(t, 1, db.journal.dirties[addr])
		})
	}
}

func TestPendingAccountsAndStorageNestedRollback(t *testing.T) {
	db, keeper, cache := newPendingRollbackDB(t, true)
	addr, childAddr := common.Address{1}, common.Address{2}
	slot, value := common.Hash{1}, common.Hash{2}
	obj := db.createObject(addr)
	obj.SetState(slot, value)
	outer := db.Snapshot()
	require.NoError(t, flushAndConsumeForTest(t, db, obj))
	db.journal.consumePendingAccounts([]common.Address{addr})
	require.Empty(t, db.journal.pendingAccounts)
	require.Empty(t, obj.pendingStorage)

	inner := db.Snapshot()
	db.createObject(childAddr).SetState(slot, value)
	require.NoError(t, flushAndConsumeForTest(t, db, db.stateObjects[childAddr]))
	db.journal.consumePendingAccounts([]common.Address{childAddr})
	db.RevertToSnapshot(inner)
	require.NotContains(t, db.stateObjects, childAddr)
	require.Empty(t, db.journal.pendingAccounts)
	require.Empty(t, obj.pendingStorage)

	db.RevertToSnapshot(outer)
	require.Equal(t, []common.Address{addr}, db.journal.sortedPendingAccounts())
	require.Equal(t, []common.Hash{slot}, obj.sortedPendingStorageKeys())
	require.Equal(t, common.Hash{}, keeper.GetState(cache, addr, slot))
	require.Equal(t, common.Hash{}, keeper.GetState(cache, childAddr, slot))
	require.EqualValues(t, 2, db.precompileScope.calls)
}

type commitObserverTestKeeper struct {
	*pendingStorageTestKeeper
}

func (k *commitObserverTestKeeper) SetCode(ctx sdk.Context, codeHash, code []byte) {
	key := append(append([]byte(nil), types.KeyPrefixCode...), codeHash...)
	ctx.KVStore(k.key).Set(key, code)
}

func (k *commitObserverTestKeeper) SetAccount(ctx sdk.Context, addr common.Address, _ Account) error {
	ctx.KVStore(k.key).Set(addr.Bytes(), []byte{1})
	return nil
}

func TestCommitSuppressesNativeWriteObservers(t *testing.T) {
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContext(key, storetypes.NewTransientStoreKey("evm_t"))
	keeper := &commitObserverTestKeeper{pendingStorageTestKeeper: &pendingStorageTestKeeper{key: key}}
	db := New(ctx, keeper, NewEmptyTxConfig())
	_, err := db.GetCacheContext()
	require.NoError(t, err)
	require.True(t, db.snapshotter.(*snapshotmulti.Store).EnableJournal())

	addr := common.Address{1}
	slot, value := common.Hash{1}, common.Hash{2}
	code := []byte{0x60, 0x00}
	codeHash := crypto.Keccak256Hash(code)

	obj := db.createObject(addr)
	obj.SetCode(codeHash, code)
	obj.SetState(slot, value)

	// Install write observers via an initial flush, then clear pending markers.
	require.NoError(t, db.FlushToCacheCtx())
	require.True(t, db.observesNativeWrites)
	require.False(t, db.nativeWrites)
	require.Empty(t, db.journal.pendingAccounts)
	require.Empty(t, obj.pendingStorage)

	entriesBefore := db.journal.length()
	require.NoError(t, db.Commit())

	// Commit must suppress write observer callbacks (no rescan/invalidation/fallback).
	require.False(t, db.flushingStorage)
	require.False(t, db.nativeWrites)
	require.Equal(t, entriesBefore, db.journal.length())
	require.Empty(t, db.journal.pendingAccounts)
	require.Empty(t, obj.pendingStorage)
}
