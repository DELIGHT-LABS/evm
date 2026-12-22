package statedb_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/cosmos/evm/x/vm/statedb"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	"github.com/cosmos/evm/x/vm/tracer/global"
	"github.com/cosmos/evm/x/vm/types"

	"cosmossdk.io/collections"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
)

type flushWrites struct {
	setAccount, deleteAccount int
	setState, deleteState     int
	setCode, deleteCode       int
}

type flushTestKeeper struct {
	*atomicTestKeeper
	writes flushWrites
}

func (k *flushTestKeeper) SetAccount(ctx sdk.Context, addr common.Address, account statedb.Account) error {
	k.writes.setAccount++
	return k.atomicTestKeeper.SetAccount(ctx, addr, account)
}

func (k *flushTestKeeper) DeleteAccount(ctx sdk.Context, addr common.Address) error {
	k.writes.deleteAccount++
	return k.atomicTestKeeper.DeleteAccount(ctx, addr)
}

func flushStorageKey(addr common.Address, slot common.Hash) []byte {
	return append(types.AddressStoragePrefix(addr), slot[:]...)
}

func (k *flushTestKeeper) GetState(ctx sdk.Context, addr common.Address, slot common.Hash) common.Hash {
	return common.BytesToHash(k.store(ctx).Get(flushStorageKey(addr, slot)))
}

func (k *flushTestKeeper) SetState(ctx sdk.Context, addr common.Address, slot common.Hash, value []byte) {
	k.writes.setState++
	k.store(ctx).Set(flushStorageKey(addr, slot), value)
}

func (k *flushTestKeeper) DeleteState(ctx sdk.Context, addr common.Address, slot common.Hash) {
	k.writes.deleteState++
	k.store(ctx).Delete(flushStorageKey(addr, slot))
}

// Prefix code keys to keep them separate from account and storage keys.
func flushCodeKey(hash []byte) []byte {
	return append([]byte{1}, hash...)
}

func (k *flushTestKeeper) GetCode(ctx sdk.Context, hash common.Hash) []byte {
	return k.store(ctx).Get(flushCodeKey(hash[:]))
}

func (k *flushTestKeeper) SetCode(ctx sdk.Context, hash, code []byte) {
	k.writes.setCode++
	k.store(ctx).Set(flushCodeKey(hash), code)
}

func (k *flushTestKeeper) DeleteCode(ctx sdk.Context, hash []byte) {
	k.writes.deleteCode++
	k.store(ctx).Delete(flushCodeKey(hash))
}

func newFlushTestContext(journal bool) (sdk.Context, *flushTestKeeper) {
	key := storetypes.NewKVStoreKey("evm")
	ctx := testutil.DefaultContext(key, storetypes.NewTransientStoreKey("evm_t"))
	if journal {
		manager := vmtracer.New(nil)
		manager.InstallGlobal(commitBudgetJournal{Journal: global.NewCollector()})
		ctx = vmtracer.WithManager(ctx, manager)
	}
	return ctx, &flushTestKeeper{atomicTestKeeper: &atomicTestKeeper{key: key}}
}

// Mirror the snapshot and flush sequence used before a native action.
func flushAtPrecompileBoundary(db *statedb.StateDB) error {
	if err := db.AddPrecompileFn(db.MultiStoreSnapshot()); err != nil {
		return err
	}
	return db.FlushToCacheCtx()
}

var flushTestModes = []struct {
	name    string
	journal bool
}{
	{name: "stacked_cache"},
	{name: "journal", journal: true},
}

func TestIncrementalFlushState(t *testing.T) {
	addr, other := common.Address{1}, common.Address{2}
	slot, unchangedSlot := common.Hash{1}, common.Hash{2}
	first, second, third := common.Hash{11}, common.Hash{22}, common.Hash{33}
	for _, mode := range flushTestModes {
		t.Run(mode.name, func(t *testing.T) {
			setup := func(t *testing.T) (*statedb.StateDB, *flushTestKeeper, sdk.Context, sdk.Context) {
				t.Helper()
				ctx, keeper := newFlushTestContext(mode.journal)
				require.NoError(t, keeper.SetAccount(ctx, addr, statedb.Account{Balance: uint256.NewInt(1)}))
				require.NoError(t, keeper.SetAccount(ctx, other, statedb.Account{Balance: uint256.NewInt(1)}))
				keeper.writes = flushWrites{}
				db := statedb.New(ctx, keeper, emptyTxConfig)
				cache, err := db.GetCacheContext()
				require.NoError(t, err)
				return db, keeper, ctx, cache
			}

			t.Run("unchanged and changed slots", func(t *testing.T) {
				db, keeper, _, cache := setup(t)
				flush := func() {
					t.Helper()
					keeper.writes = flushWrites{}
					require.NoError(t, flushAtPrecompileBoundary(db))
					t.Logf("keeper writes: %+v", keeper.writes)
				}
				db.SetState(addr, slot, first)
				db.SetState(addr, unchangedSlot, first)
				flush()
				require.Equal(t, first, keeper.GetState(cache, addr, slot))

				flush()
				require.Equal(t, first, keeper.GetState(cache, addr, slot))
				require.Equal(t, first, keeper.GetState(cache, addr, unchangedSlot))

				db.SetState(addr, slot, second)
				flush()
				require.Equal(t, second, keeper.GetState(cache, addr, slot))
				require.Equal(t, first, keeper.GetState(cache, addr, unchangedSlot))

				db.SetState(addr, slot, first)
				db.SetState(addr, slot, third)
				db.SetState(other, slot, second)
				flush()
				require.Equal(t, third, keeper.GetState(cache, addr, slot))
				require.Equal(t, first, keeper.GetState(cache, addr, unchangedSlot))
				require.Equal(t, second, keeper.GetState(cache, other, slot))
			})

			t.Run("final commit", func(t *testing.T) {
				db, keeper, ctx, cache := setup(t)
				code := []byte{0x60, 0x00}
				db.SetCode(addr, code, tracing.CodeChangeUnspecified)
				codeHash := db.GetCodeHash(addr)
				db.SetState(addr, slot, first)
				require.NoError(t, flushAtPrecompileBoundary(db))
				require.Equal(t, first, keeper.GetState(cache, addr, slot))
				require.Equal(t, common.Hash{}, keeper.GetState(ctx, addr, slot))
				db.SetState(addr, unchangedSlot, second)
				db.SetState(other, slot, third)

				require.NoError(t, db.Commit())
				require.Equal(t, first, keeper.GetState(ctx, addr, slot))
				require.Equal(t, second, keeper.GetState(ctx, addr, unchangedSlot))
				require.Equal(t, third, keeper.GetState(ctx, other, slot))
				require.Equal(t, code, keeper.GetCode(ctx, codeHash))
			})

			t.Run("rollback restores cache and pending state", func(t *testing.T) {
				db, keeper, _, cache := setup(t)
				db.SetState(addr, slot, first)
				outer := db.Snapshot()
				require.NoError(t, flushAtPrecompileBoundary(db))

				inner := db.Snapshot()
				db.SetState(addr, slot, second)
				require.NoError(t, flushAtPrecompileBoundary(db))
				require.Equal(t, second, keeper.GetState(cache, addr, slot))
				db.RevertToSnapshot(inner)
				require.Equal(t, first, db.GetState(addr, slot))
				require.Equal(t, first, keeper.GetState(cache, addr, slot))

				db.RevertToSnapshot(outer)
				require.Equal(t, first, db.GetState(addr, slot))
				require.Equal(t, common.Hash{}, keeper.GetState(cache, addr, slot))
				require.NoError(t, flushAtPrecompileBoundary(db))
				require.Equal(t, first, keeper.GetState(cache, addr, slot))
			})
		})
	}
}

func TestIncrementalFlushWritesOnlyPendingSlots(t *testing.T) {
	ctx, keeper := newFlushTestContext(true)
	addr := common.Address{1}
	first, second := common.Hash{1}, common.Hash{2}
	evmValue, nativeValue := common.Hash{11}, common.Hash{22}
	require.NoError(t, keeper.SetAccount(ctx, addr, statedb.Account{Balance: uint256.NewInt(1)}))
	var tracedSlots [][]byte
	ctx = ctx.WithMultiStore(vmtracer.ObserveStoreWrites(ctx.MultiStore(), func(_ storetypes.StoreKey, key []byte) {
		tracedSlots = append(tracedSlots, key)
	}))
	db := statedb.New(ctx, keeper, emptyTxConfig)
	cache, err := db.GetCacheContext()
	require.NoError(t, err)
	db.SetState(addr, first, evmValue)
	db.SetState(addr, second, evmValue)
	require.NoError(t, flushAtPrecompileBoundary(db))

	keeper.writes = flushWrites{}
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Zero(t, keeper.writes.setState)

	tracedSlots = nil
	keeper.SetState(cache, addr, first, nativeValue[:])
	require.Equal(t, [][]byte{flushStorageKey(addr, first)}, tracedSlots)
	keeper.writes = flushWrites{}
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Equal(t, 1, keeper.writes.setState)
	require.Equal(t, evmValue, keeper.GetState(cache, addr, first))

	// A nested cache can publish a native write through the journal as well.
	child := cache.MultiStore().GetKVStore(keeper.key).CacheWrap().(storetypes.CacheKVStore)
	child.Set(flushStorageKey(addr, second), nativeValue[:])
	child.Write()
	keeper.writes = flushWrites{}
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Equal(t, 1, keeper.writes.setState)
	require.Equal(t, evmValue, keeper.GetState(cache, addr, second))

	db.SetState(addr, first, nativeValue)
	keeper.writes = flushWrites{}
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Equal(t, 1, keeper.writes.setState)
	require.Equal(t, nativeValue, keeper.GetState(cache, addr, first))
}

func TestIncrementalFlushAccountsAndNativeFallback(t *testing.T) {
	ctx, keeper := newFlushTestContext(true)
	addr, other := common.Address{1}, common.Address{2}
	for _, account := range []common.Address{addr, other} {
		require.NoError(t, keeper.SetAccount(ctx, account, statedb.Account{Balance: uint256.NewInt(1)}))
	}
	db := statedb.New(ctx, keeper, emptyTxConfig)
	cache, err := db.GetCacheContext()
	require.NoError(t, err)
	db.SetState(addr, common.Hash{1}, common.Hash{2})
	db.SetState(other, common.Hash{1}, common.Hash{2})
	require.NoError(t, flushAtPrecompileBoundary(db))

	keeper.writes = flushWrites{}
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Zero(t, keeper.writes.setAccount)

	outer := db.Snapshot()
	db.SetBalance(addr, uint256.NewInt(2), tracing.BalanceChangeUnspecified)
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Equal(t, 1, keeper.writes.setAccount)
	require.Equal(t, uint256.NewInt(2), keeper.GetAccount(cache, addr).Balance)
	db.RevertToSnapshot(outer)
	require.Equal(t, uint256.NewInt(1), keeper.GetAccount(cache, addr).Balance)
	keeper.writes = flushWrites{}
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Zero(t, keeper.writes.setAccount)

	require.NoError(t, keeper.SetAccount(cache, addr, statedb.Account{Balance: uint256.NewInt(3)}))
	keeper.writes = flushWrites{}
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Equal(t, 2, keeper.writes.setAccount)
	require.Equal(t, uint256.NewInt(1), keeper.GetAccount(cache, addr).Balance)
	require.Zero(t, keeper.writes.setState)
}

func TestIncrementalFlushRetainsSelfDestructProcessing(t *testing.T) {
	ctx, keeper := newFlushTestContext(true)
	addr, other := common.Address{1}, common.Address{2}
	for _, account := range []common.Address{addr, other} {
		require.NoError(t, keeper.SetAccount(ctx, account, statedb.Account{Balance: uint256.NewInt(1)}))
	}
	db := statedb.New(ctx, keeper, emptyTxConfig)
	cache, err := db.GetCacheContext()
	require.NoError(t, err)
	db.SetState(other, common.Hash{1}, common.Hash{2})
	require.NoError(t, flushAtPrecompileBoundary(db))

	snapshot := db.Snapshot()
	db.SelfDestruct(addr)
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Nil(t, keeper.GetAccount(cache, addr))
	keeper.writes = flushWrites{}
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Equal(t, 1, keeper.writes.deleteAccount)
	require.Equal(t, 1, keeper.writes.setAccount)

	db.RevertToSnapshot(snapshot)
	require.NotNil(t, keeper.GetAccount(cache, addr))
	keeper.writes = flushWrites{}
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Zero(t, keeper.writes.deleteAccount)
	require.Zero(t, keeper.writes.setAccount)
}

type multiStoreFlushTestKeeper struct {
	*flushTestKeeper
	keys map[string]storetypes.StoreKey
}

func (k *multiStoreFlushTestKeeper) KVStoreKeys() map[string]storetypes.StoreKey {
	return k.keys
}

func TestIncrementalFlushNativeFallbackScope(t *testing.T) {
	ec := types.NewEVMConfigurator()
	ec.ResetTestConfig()
	t.Cleanup(ec.ResetTestConfig)
	require.NoError(t, ec.WithEVMCoinInfo(types.EvmCoinInfo{
		Denom:         "aevm",
		ExtendedDenom: "aevm",
		DisplayDenom:  "evm",
		Decimals:      18,
	}).Configure())
	addr, other := common.Address{1}, common.Address{2}
	slot := common.Hash{1}
	evmValue, nativeValue := common.Hash{11}, common.Hash{22}

	encodeBalanceKey := func(t *testing.T, a common.Address, denom string) []byte {
		t.Helper()
		codec := collections.PairKeyCodec(sdk.AccAddressKey, collections.StringKey)
		pair := collections.Join(sdk.AccAddress(a.Bytes()), denom)
		buf := make([]byte, codec.Size(pair))
		_, err := codec.Encode(buf, pair)
		require.NoError(t, err)
		return append(append([]byte(nil), banktypes.BalancesPrefix.Bytes()...), buf...)
	}

	type testCase struct {
		name           string
		write          func(t *testing.T, cache sdk.Context, evmKey, authKey, bankKey, pclKey *storetypes.KVStoreKey)
		wantSetAccount int
		wantSetState   int
	}

	cases := []testCase{
		{
			name: "unrelated module store write (pcl) keeps incremental accounts",
			write: func(_ *testing.T, cache sdk.Context, _, _, _, pclKey *storetypes.KVStoreKey) {
				cache.KVStore(pclKey).Set([]byte("session-1"), []byte("data"))
			},
			wantSetAccount: 0,
			wantSetState:   0,
		},
		{
			name: "evm storage write invalidates slot without rewriting other accounts",
			write: func(_ *testing.T, cache sdk.Context, evmKey, _, _, _ *storetypes.KVStoreKey) {
				cache.KVStore(evmKey).Set(flushStorageKey(addr, slot), nativeValue[:])
			},
			wantSetAccount: 1,
			wantSetState:   1,
		},
		{
			name: "evm code hash write triggers account fallback",
			write: func(_ *testing.T, cache sdk.Context, evmKey, _, _, _ *storetypes.KVStoreKey) {
				key := append(append([]byte(nil), types.KeyPrefixCodeHash...), addr.Bytes()...)
				cache.KVStore(evmKey).Set(key, nativeValue[:])
			},
			wantSetAccount: 2,
		},
		{
			name: "auth account write triggers account fallback",
			write: func(_ *testing.T, cache sdk.Context, _, authKey, _, _ *storetypes.KVStoreKey) {
				key := append(append([]byte(nil), authtypes.AddressStoreKeyPrefix.Bytes()...), addr.Bytes()...)
				cache.KVStore(authKey).Set(key, []byte("acc"))
			},
			wantSetAccount: 2,
		},
		{
			name: "auth non-account key keeps incremental accounts",
			write: func(_ *testing.T, cache sdk.Context, _, authKey, _, _ *storetypes.KVStoreKey) {
				cache.KVStore(authKey).Set(authtypes.ParamsKey, []byte{1})
			},
			wantSetAccount: 0,
		},
		{
			name: "bank evm denom balance write triggers account fallback",
			write: func(t *testing.T, cache sdk.Context, _, _, bankKey, _ *storetypes.KVStoreKey) {
				t.Helper()
				key := encodeBalanceKey(t, addr, types.GetEVMCoinExtendedDenom())
				cache.KVStore(bankKey).Set(key, []byte{1})
			},
			wantSetAccount: 2,
		},
		{
			name: "bank non-evm denom balance write keeps incremental accounts",
			write: func(t *testing.T, cache sdk.Context, _, _, bankKey, _ *storetypes.KVStoreKey) {
				t.Helper()
				key := encodeBalanceKey(t, addr, "uother")
				cache.KVStore(bankKey).Set(key, []byte{1})
			},
			wantSetAccount: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			evmKey := storetypes.NewKVStoreKey(types.StoreKey)
			authKey := storetypes.NewKVStoreKey(authtypes.StoreKey)
			bankKey := storetypes.NewKVStoreKey(banktypes.StoreKey)
			pclKey := storetypes.NewKVStoreKey("pcl")

			keys := map[string]*storetypes.KVStoreKey{
				types.StoreKey:     evmKey,
				authtypes.StoreKey: authKey,
				banktypes.StoreKey: bankKey,
				"pcl":              pclKey,
			}
			transKeys := map[string]*storetypes.TransientStoreKey{
				"evm_t": storetypes.NewTransientStoreKey("evm_t"),
			}
			ctx := testutil.DefaultContextWithKeys(keys, transKeys, nil)
			manager := vmtracer.New(nil)
			manager.InstallGlobal(commitBudgetJournal{Journal: global.NewCollector()})
			ctx = vmtracer.WithManager(ctx, manager)

			storeKeys := make(map[string]storetypes.StoreKey, len(keys))
			for name, k := range keys {
				storeKeys[name] = k
			}
			keeper := &multiStoreFlushTestKeeper{
				flushTestKeeper: &flushTestKeeper{atomicTestKeeper: &atomicTestKeeper{key: evmKey}},
				keys:            storeKeys,
			}
			for _, account := range []common.Address{addr, other} {
				require.NoError(t, keeper.SetAccount(ctx, account, statedb.Account{Balance: uint256.NewInt(1)}))
			}

			db := statedb.New(ctx, keeper, emptyTxConfig)
			cache, err := db.GetCacheContext()
			require.NoError(t, err)
			db.SetState(addr, slot, evmValue)
			db.SetState(other, slot, evmValue)
			require.NoError(t, flushAtPrecompileBoundary(db))

			// Baseline: flushing with no changes does 0 account writes.
			keeper.writes = flushWrites{}
			require.NoError(t, flushAtPrecompileBoundary(db))
			require.Zero(t, keeper.writes.setAccount)

			tc.write(t, cache, evmKey, authKey, bankKey, pclKey)

			keeper.writes = flushWrites{}
			require.NoError(t, flushAtPrecompileBoundary(db))
			require.Equal(t, tc.wantSetAccount, keeper.writes.setAccount)
			require.Equal(t, tc.wantSetState, keeper.writes.setState)
		})
	}
}
