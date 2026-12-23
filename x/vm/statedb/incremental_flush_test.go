package statedb_test

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/crypto"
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

func configureTestEVMCoinInfo(t *testing.T) {
	t.Helper()
	ec := types.NewEVMConfigurator()
	ec.ResetTestConfig()
	t.Cleanup(ec.ResetTestConfig)
	require.NoError(t, ec.WithEVMCoinInfo(types.EvmCoinInfo{
		Denom:         "aevm",
		ExtendedDenom: "aevm",
		DisplayDenom:  "evm",
		Decimals:      18,
	}).Configure())
}

func encodeBalanceKey(t *testing.T, a common.Address, denom string) []byte {
	t.Helper()
	codec := collections.PairKeyCodec(sdk.AccAddressKey, collections.StringKey)
	pair := collections.Join(sdk.AccAddress(a.Bytes()), denom)
	buf := make([]byte, codec.Size(pair))
	_, err := codec.Encode(buf, pair)
	require.NoError(t, err)
	return append(append([]byte(nil), banktypes.BalancesPrefix.Bytes()...), buf...)
}

func TestIncrementalFlushNativeFallbackScope(t *testing.T) {
	configureTestEVMCoinInfo(t)
	addr, other := common.Address{1}, common.Address{2}
	slot := common.Hash{1}
	evmValue, nativeValue := common.Hash{11}, common.Hash{22}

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
			name: "evm code hash write invalidates only affected account",
			write: func(_ *testing.T, cache sdk.Context, evmKey, _, _, _ *storetypes.KVStoreKey) {
				key := append(append([]byte(nil), types.KeyPrefixCodeHash...), addr.Bytes()...)
				cache.KVStore(evmKey).Set(key, nativeValue[:])
			},
			wantSetAccount: 1,
		},
		{
			name: "evm code hash delete invalidates only affected account",
			write: func(_ *testing.T, cache sdk.Context, evmKey, _, _, _ *storetypes.KVStoreKey) {
				key := append(append([]byte(nil), types.KeyPrefixCodeHash...), addr.Bytes()...)
				cache.KVStore(evmKey).Delete(key)
			},
			wantSetAccount: 1,
		},
		{
			name: "evm empty code hash set keeps incremental accounts",
			write: func(_ *testing.T, cache sdk.Context, evmKey, _, _, _ *storetypes.KVStoreKey) {
				key := append(append([]byte(nil), types.KeyPrefixCode...), types.EmptyCodeHash...)
				cache.KVStore(evmKey).Set(key, []byte{1})
			},
			wantSetAccount: 0,
		},
		{
			name: "evm empty code hash delete keeps incremental accounts",
			write: func(_ *testing.T, cache sdk.Context, evmKey, _, _, _ *storetypes.KVStoreKey) {
				key := append(append([]byte(nil), types.KeyPrefixCode...), types.EmptyCodeHash...)
				cache.KVStore(evmKey).Delete(key)
			},
			wantSetAccount: 0,
		},
		{
			name: "auth account write invalidates only affected account",
			write: func(_ *testing.T, cache sdk.Context, _, authKey, _, _ *storetypes.KVStoreKey) {
				key := append(append([]byte(nil), authtypes.AddressStoreKeyPrefix.Bytes()...), addr.Bytes()...)
				cache.KVStore(authKey).Set(key, []byte("acc"))
			},
			wantSetAccount: 1,
		},
		{
			name: "auth 32-byte derived address write keeps incremental accounts",
			write: func(_ *testing.T, cache sdk.Context, _, authKey, _, _ *storetypes.KVStoreKey) {
				derived := make([]byte, 32)
				derived[0] = 0xab
				derived[31] = 0xcd
				key := append(append([]byte(nil), authtypes.AddressStoreKeyPrefix.Bytes()...), derived...)
				cache.KVStore(authKey).Set(key, []byte("acc"))
			},
			wantSetAccount: 0,
		},
		{
			name: "auth empty account key triggers account fallback",
			write: func(_ *testing.T, cache sdk.Context, _, authKey, _, _ *storetypes.KVStoreKey) {
				cache.KVStore(authKey).Set(authtypes.AddressStoreKeyPrefix.Bytes(), []byte("acc"))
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
			name: "bank evm denom balance write invalidates only affected account",
			write: func(t *testing.T, cache sdk.Context, _, _, bankKey, _ *storetypes.KVStoreKey) {
				t.Helper()
				key := encodeBalanceKey(t, addr, types.GetEVMCoinExtendedDenom())
				cache.KVStore(bankKey).Set(key, []byte{1})
			},
			wantSetAccount: 1,
		},
		{
			name: "bank evm denom balance delete invalidates only affected account",
			write: func(t *testing.T, cache sdk.Context, _, _, bankKey, _ *storetypes.KVStoreKey) {
				t.Helper()
				cache.KVStore(bankKey).Delete(encodeBalanceKey(t, addr, types.GetEVMCoinExtendedDenom()))
			},
			wantSetAccount: 1,
		},
		{
			name: "malformed bank balance key triggers account fallback",
			write: func(_ *testing.T, cache sdk.Context, _, _, bankKey, _ *storetypes.KVStoreKey) {
				key := append(append([]byte(nil), banktypes.BalancesPrefix.Bytes()...), 0xff)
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

type codeAwareFlushTestKeeper struct {
	*multiStoreFlushTestKeeper
	codeHashes  map[common.Address][]byte
	setAccounts []common.Address
}

func (k *codeAwareFlushTestKeeper) GetAccount(ctx sdk.Context, addr common.Address) *statedb.Account {
	acc := k.multiStoreFlushTestKeeper.GetAccount(ctx, addr)
	if acc == nil {
		return nil
	}
	if hash, ok := k.codeHashes[addr]; ok {
		acc.CodeHash = append([]byte(nil), hash...)
	}
	return acc
}

func (k *codeAwareFlushTestKeeper) SetAccount(ctx sdk.Context, addr common.Address, account statedb.Account) error {
	k.setAccounts = append(k.setAccounts, addr)
	if len(account.CodeHash) > 0 {
		k.codeHashes[addr] = append([]byte(nil), account.CodeHash...)
	}
	return k.multiStoreFlushTestKeeper.SetAccount(ctx, addr, account)
}

func (k *codeAwareFlushTestKeeper) GetCodeHash(_ sdk.Context, addr common.Address) common.Hash {
	return common.BytesToHash(k.codeHashes[addr])
}

func TestIncrementalFlushCodeInvalidationScope(t *testing.T) {
	evmKey := storetypes.NewKVStoreKey(types.StoreKey)
	keys := map[string]*storetypes.KVStoreKey{types.StoreKey: evmKey}
	transKeys := map[string]*storetypes.TransientStoreKey{"evm_t": storetypes.NewTransientStoreKey("evm_t")}
	ctx := testutil.DefaultContextWithKeys(keys, transKeys, nil)
	manager := vmtracer.New(nil)
	manager.InstallGlobal(commitBudgetJournal{Journal: global.NewCollector()})
	ctx = vmtracer.WithManager(ctx, manager)

	keeper := &codeAwareFlushTestKeeper{
		multiStoreFlushTestKeeper: &multiStoreFlushTestKeeper{
			flushTestKeeper: &flushTestKeeper{atomicTestKeeper: &atomicTestKeeper{key: evmKey}},
			keys:            map[string]storetypes.StoreKey{types.StoreKey: evmKey},
		},
		codeHashes: make(map[common.Address][]byte),
	}

	dirtyContract, cleanContract, eoa := common.Address{1}, common.Address{2}, common.Address{3}
	slot, evmValue := common.Hash{1}, common.Hash{11}
	code := []byte{0x60, 0x00, 0x60, 0x00, 0xfd}
	codeHash := crypto.Keccak256Hash(code)

	require.NoError(t, keeper.SetAccount(ctx, dirtyContract, statedb.Account{Balance: uint256.NewInt(1)}))
	require.NoError(t, keeper.SetAccount(ctx, cleanContract, statedb.Account{Balance: uint256.NewInt(1), CodeHash: codeHash.Bytes()}))
	keeper.SetCode(ctx, codeHash.Bytes(), code)
	require.NoError(t, keeper.SetAccount(ctx, eoa, statedb.Account{Balance: uint256.NewInt(1)}))

	db := statedb.New(ctx, keeper, emptyTxConfig)
	cache, err := db.GetCacheContext()
	require.NoError(t, err)

	db.SetCode(dirtyContract, code, tracing.CodeChangeUnspecified)
	db.SetState(cleanContract, slot, evmValue)
	db.SetState(eoa, slot, evmValue)
	require.Equal(t, codeHash, db.GetCodeHash(dirtyContract))
	require.Equal(t, codeHash, db.GetCodeHash(cleanContract))
	require.Equal(t, common.BytesToHash(types.EmptyCodeHash), db.GetCodeHash(eoa))

	require.NoError(t, flushAtPrecompileBoundary(db))

	// Baseline: flushing with no changes writes 0 accounts.
	keeper.writes = flushWrites{}
	keeper.setAccounts = nil
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Zero(t, keeper.writes.setAccount)

	// EmptyCodeHash writes and deletes must not fan out to EOAs or contracts.
	emptyCodeKey := append(append([]byte(nil), types.KeyPrefixCode...), types.EmptyCodeHash...)
	cache.KVStore(evmKey).Set(emptyCodeKey, []byte{1})
	keeper.writes = flushWrites{}
	keeper.setAccounts = nil
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Zero(t, keeper.writes.setAccount)

	cache.KVStore(evmKey).Delete(emptyCodeKey)
	keeper.writes = flushWrites{}
	keeper.setAccounts = nil
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Zero(t, keeper.writes.setAccount)

	// Matching code hash writes and deletes invalidate only dirtyContract
	// (not cleanContract with the same code hash, and not eoa).
	codeKey := append(append([]byte(nil), types.KeyPrefixCode...), codeHash.Bytes()...)
	cache.KVStore(evmKey).Set(codeKey, []byte{1})
	keeper.writes = flushWrites{}
	keeper.setAccounts = nil
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Equal(t, 1, keeper.writes.setAccount)
	require.Equal(t, []common.Address{dirtyContract}, keeper.setAccounts)

	cache.KVStore(evmKey).Delete(codeKey)
	keeper.writes = flushWrites{}
	keeper.setAccounts = nil
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Equal(t, 1, keeper.writes.setAccount)
	require.Equal(t, []common.Address{dirtyContract}, keeper.setAccounts)
}

type bundleBudgetJournal struct {
	vmtracer.Journal
	index *uint64
}

func (j bundleBudgetJournal) UserOpPrecompileBudget() func() (uint64, bool, bool) {
	return func() (uint64, bool, bool) { return *j.index, false, true }
}

func TestIncrementalFlushEarlyNativeBalanceWriteStaysLinear(t *testing.T) {
	configureTestEVMCoinInfo(t)

	evmKey := storetypes.NewKVStoreKey(types.StoreKey)
	authKey := storetypes.NewKVStoreKey(authtypes.StoreKey)
	bankKey := storetypes.NewKVStoreKey(banktypes.StoreKey)
	distrKey := storetypes.NewKVStoreKey("distribution")

	keys := map[string]*storetypes.KVStoreKey{
		types.StoreKey:     evmKey,
		authtypes.StoreKey: authKey,
		banktypes.StoreKey: bankKey,
		"distribution":     distrKey,
	}
	transKeys := map[string]*storetypes.TransientStoreKey{
		"evm_t": storetypes.NewTransientStoreKey("evm_t"),
	}
	ctx := testutil.DefaultContextWithKeys(keys, transKeys, nil)
	var opIndex uint64
	manager := vmtracer.New(nil)
	manager.InstallGlobal(bundleBudgetJournal{Journal: global.NewCollector(), index: &opIndex})
	ctx = vmtracer.WithManager(ctx, manager)

	storeKeys := make(map[string]storetypes.StoreKey, len(keys))
	for name, k := range keys {
		storeKeys[name] = k
	}
	keeper := &multiStoreFlushTestKeeper{
		flushTestKeeper: &flushTestKeeper{atomicTestKeeper: &atomicTestKeeper{key: evmKey}},
		keys:            storeKeys,
	}

	db := statedb.New(ctx, keeper, emptyTxConfig)
	cache, err := db.GetCacheContext()
	require.NoError(t, err)

	distAddr := common.BytesToAddress(authtypes.NewModuleAddress("distribution"))
	const numAccounts = 32
	for i := 0; i < numAccounts; i++ {
		opIndex = uint64(i)
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		db.SetBalance(addr, uint256.NewInt(uint64(i+1)), tracing.BalanceChangeUnspecified)
		require.NoError(t, flushAtPrecompileBoundary(db))
		if i == 0 {
			// Mirror FundCommunityPool's write set: sender balance, distribution
			// module account balance (20B addr not in dirties), and fee pool key.
			cache.KVStore(bankKey).Set(encodeBalanceKey(t, addr, types.GetEVMCoinExtendedDenom()), []byte{1})
			cache.KVStore(bankKey).Set(encodeBalanceKey(t, distAddr, types.GetEVMCoinExtendedDenom()), []byte{1})
			cache.KVStore(distrKey).Set([]byte{0x00}, []byte{1})
		}
	}

	// 32 new accounts + 1 re-sync for account 0 = 33 (linear, not O(N^2)).
	require.LessOrEqual(t, keeper.writes.setAccount, numAccounts+1)
	require.Equal(t, numAccounts+1, keeper.writes.setAccount)

	account1 := common.BigToAddress(big.NewInt(2))

	// Case 1: snapshot before native write, WITH flush, then revert.
	// The native invalidation hint is undone by accountInvalidationChange
	// alongside RevertMultiStore, so the next flush does 0 account writes.
	account1BankKey := encodeBalanceKey(t, account1, types.GetEVMCoinExtendedDenom())
	snap := db.Snapshot()
	require.NoError(t, db.AddPrecompileFn(db.MultiStoreSnapshot()))
	keeper.writes = flushWrites{}
	cache.KVStore(bankKey).Set(account1BankKey, []byte{1})
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Equal(t, 1, keeper.writes.setAccount)

	db.RevertToSnapshot(snap)
	require.Nil(t, cache.KVStore(bankKey).Get(account1BankKey))
	require.Equal(t, uint256.NewInt(2), keeper.GetAccount(cache, account1).Balance)

	keeper.writes = flushWrites{}
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Zero(t, keeper.writes.setAccount)

	// Case 2: snapshot before native write, WITHOUT flush, then revert.
	// accountInvalidationChange removes account1 from pendingAccounts.
	snapNoFlush := db.Snapshot()
	require.NoError(t, db.AddPrecompileFn(db.MultiStoreSnapshot()))
	cache.KVStore(bankKey).Set(account1BankKey, []byte{1})
	db.RevertToSnapshot(snapNoFlush)
	require.Nil(t, cache.KVStore(bankKey).Get(account1BankKey))

	keeper.writes = flushWrites{}
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Zero(t, keeper.writes.setAccount)

	// Case 3: native write before snap2, flush inside snap2, then revert to snap2.
	// account1 remains pending at snap2, so the next flush re-syncs only account1;
	// the flush after that is 0.
	cache.KVStore(bankKey).Set(encodeBalanceKey(t, account1, types.GetEVMCoinExtendedDenom()), []byte{1})
	snap2 := db.Snapshot()
	keeper.writes = flushWrites{}
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Equal(t, 1, keeper.writes.setAccount)

	db.RevertToSnapshot(snap2)
	require.Equal(t, uint256.NewInt(2), keeper.GetAccount(cache, account1).Balance)

	keeper.writes = flushWrites{}
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Equal(t, 1, keeper.writes.setAccount)

	keeper.writes = flushWrites{}
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Zero(t, keeper.writes.setAccount)
}

type bankBalanceFlushTestKeeper struct {
	*multiStoreFlushTestKeeper
	bankKey     *storetypes.KVStoreKey
	keyFor      func(common.Address) []byte
	setAccounts []common.Address
}

func (k *bankBalanceFlushTestKeeper) readBalance(ctx sdk.Context, addr common.Address) *uint256.Int {
	bz := ctx.KVStore(k.bankKey).Get(k.keyFor(addr))
	if bz == nil {
		return nil
	}
	return new(uint256.Int).SetBytes(bz)
}

func (k *bankBalanceFlushTestKeeper) writeBalance(ctx sdk.Context, addr common.Address, balance *uint256.Int) {
	ctx.KVStore(k.bankKey).Set(k.keyFor(addr), balance.Bytes())
}

func (k *bankBalanceFlushTestKeeper) GetAccount(ctx sdk.Context, addr common.Address) *statedb.Account {
	bal := k.readBalance(ctx, addr)
	if bal == nil {
		return nil
	}
	return &statedb.Account{Balance: bal}
}

func (k *bankBalanceFlushTestKeeper) SetAccount(ctx sdk.Context, addr common.Address, account statedb.Account) error {
	k.writes.setAccount++
	k.setAccounts = append(k.setAccounts, addr)
	k.writeBalance(ctx, addr, account.Balance)
	return nil
}

func (k *bankBalanceFlushTestKeeper) DeleteAccount(ctx sdk.Context, addr common.Address) error {
	k.writes.deleteAccount++
	ctx.KVStore(k.bankKey).Delete(k.keyFor(addr))
	return nil
}

func TestIncrementalFlushBankWriteSyncAndRollback(t *testing.T) {
	configureTestEVMCoinInfo(t)

	evmKey := storetypes.NewKVStoreKey(types.StoreKey)
	bankKey := storetypes.NewKVStoreKey(banktypes.StoreKey)
	keys := map[string]*storetypes.KVStoreKey{
		types.StoreKey:     evmKey,
		banktypes.StoreKey: bankKey,
	}
	transKeys := map[string]*storetypes.TransientStoreKey{
		"evm_t": storetypes.NewTransientStoreKey("evm_t"),
	}
	ctx := testutil.DefaultContextWithKeys(keys, transKeys, nil)
	manager := vmtracer.New(nil)
	manager.InstallGlobal(commitBudgetJournal{Journal: global.NewCollector()})
	ctx = vmtracer.WithManager(ctx, manager)

	denom := types.GetEVMCoinExtendedDenom()
	keeper := &bankBalanceFlushTestKeeper{
		multiStoreFlushTestKeeper: &multiStoreFlushTestKeeper{
			flushTestKeeper: &flushTestKeeper{atomicTestKeeper: &atomicTestKeeper{key: evmKey}},
			keys: map[string]storetypes.StoreKey{
				types.StoreKey:     evmKey,
				banktypes.StoreKey: bankKey,
			},
		},
		bankKey: bankKey,
		keyFor:  func(a common.Address) []byte { return encodeBalanceKey(t, a, denom) },
	}

	addr, other := common.Address{1}, common.Address{2}
	db := statedb.New(ctx, keeper, emptyTxConfig)
	cache, err := db.GetCacheContext()
	require.NoError(t, err)

	db.SetBalance(addr, uint256.NewInt(10), tracing.BalanceChangeUnspecified)
	db.SetBalance(other, uint256.NewInt(20), tracing.BalanceChangeUnspecified)
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Equal(t, uint256.NewInt(10), keeper.readBalance(cache, addr))
	require.Equal(t, uint256.NewInt(20), keeper.readBalance(cache, other))

	// Mutate bankKey directly for addr; flush re-syncs only addr back to 10.
	keeper.writeBalance(cache, addr, uint256.NewInt(99))
	keeper.writes = flushWrites{}
	keeper.setAccounts = nil
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Equal(t, 1, keeper.writes.setAccount)
	require.Equal(t, []common.Address{addr}, keeper.setAccounts)
	require.Equal(t, uint256.NewInt(10), keeper.readBalance(cache, addr))
	require.Equal(t, uint256.NewInt(20), keeper.readBalance(cache, other))

	// Snapshot, native write without flush, revert -> bankKey restored to 10 and
	// next flush does 0 account writes.
	snap := db.Snapshot()
	require.NoError(t, db.AddPrecompileFn(db.MultiStoreSnapshot()))
	keeper.writeBalance(cache, addr, uint256.NewInt(77))
	db.RevertToSnapshot(snap)
	require.Equal(t, uint256.NewInt(10), keeper.readBalance(cache, addr))

	keeper.writes = flushWrites{}
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Zero(t, keeper.writes.setAccount)

	// Snapshot, native write with flush (re-syncs addr to 10), revert -> bankKey
	// stays 10 and next flush does 0 account writes.
	snap2 := db.Snapshot()
	require.NoError(t, db.AddPrecompileFn(db.MultiStoreSnapshot()))
	keeper.writeBalance(cache, addr, uint256.NewInt(55))
	keeper.writes = flushWrites{}
	keeper.setAccounts = nil
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Equal(t, 1, keeper.writes.setAccount)
	require.Equal(t, []common.Address{addr}, keeper.setAccounts)
	require.Equal(t, uint256.NewInt(10), keeper.readBalance(cache, addr))

	db.RevertToSnapshot(snap2)
	require.Equal(t, uint256.NewInt(10), keeper.readBalance(cache, addr))

	keeper.writes = flushWrites{}
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Zero(t, keeper.writes.setAccount)
}

func TestIncrementalFlushRevertedPreexistingAccountIgnoresNativeWrite(t *testing.T) {
	configureTestEVMCoinInfo(t)

	evmKey := storetypes.NewKVStoreKey(types.StoreKey)
	bankKey := storetypes.NewKVStoreKey(banktypes.StoreKey)
	keys := map[string]*storetypes.KVStoreKey{
		types.StoreKey:     evmKey,
		banktypes.StoreKey: bankKey,
	}
	transKeys := map[string]*storetypes.TransientStoreKey{
		"evm_t": storetypes.NewTransientStoreKey("evm_t"),
	}
	ctx := testutil.DefaultContextWithKeys(keys, transKeys, nil)
	manager := vmtracer.New(nil)
	manager.InstallGlobal(commitBudgetJournal{Journal: global.NewCollector()})
	ctx = vmtracer.WithManager(ctx, manager)

	denom := types.GetEVMCoinExtendedDenom()
	keeper := &bankBalanceFlushTestKeeper{
		multiStoreFlushTestKeeper: &multiStoreFlushTestKeeper{
			flushTestKeeper: &flushTestKeeper{atomicTestKeeper: &atomicTestKeeper{key: evmKey}},
			keys: map[string]storetypes.StoreKey{
				types.StoreKey:     evmKey,
				banktypes.StoreKey: bankKey,
			},
		},
		bankKey: bankKey,
		keyFor:  func(a common.Address) []byte { return encodeBalanceKey(t, a, denom) },
	}

	addr, other := common.Address{1}, common.Address{2}
	slot := common.Hash{1}
	initialValue := common.Hash{2}
	nativeValue := common.Hash{9}

	require.NoError(t, keeper.SetAccount(ctx, addr, statedb.Account{Balance: uint256.NewInt(100)}))
	keeper.SetState(ctx, addr, slot, initialValue.Bytes())

	db := statedb.New(ctx, keeper, emptyTxConfig)
	cache, err := db.GetCacheContext()
	require.NoError(t, err)

	// Flush an unrelated account once so observeNativeStorageWrites() is installed
	// and incremental mode is active before the revert + native write sequence.
	db.SetState(other, slot, initialValue)
	require.NoError(t, flushAtPrecompileBoundary(db))

	// Modify and revert a pre-existing account: dirties[addr] becomes 0, while
	// stateObjects[addr] stays populated with dirtyStorage[slot] = initialValue.
	snap := db.Snapshot()
	db.SetState(addr, slot, common.Hash{3})
	db.RevertToSnapshot(snap)

	// Subsequent native writes to that clean account's slot and bank balance
	// must stay in incremental mode and must not be overwritten by FlushToCacheCtx.
	cache.KVStore(evmKey).Set(flushStorageKey(addr, slot), nativeValue.Bytes())
	keeper.writeBalance(cache, addr, uint256.NewInt(200))

	keeper.writes = flushWrites{}
	require.NoError(t, flushAtPrecompileBoundary(db))
	require.Zero(t, keeper.writes.setAccount)
	require.Zero(t, keeper.writes.setState)
	require.Equal(t, nativeValue, keeper.GetState(cache, addr, slot))
	require.Equal(t, uint256.NewInt(200), keeper.readBalance(cache, addr))
}
