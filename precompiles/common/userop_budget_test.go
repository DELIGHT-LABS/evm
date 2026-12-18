package common

import (
	"testing"

	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"

	"github.com/cosmos/evm/x/vm/statedb"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	"github.com/cosmos/evm/x/vm/tracer/global"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

type budgetJournal struct {
	vmtracer.Journal
	index        uint64
	hook, active bool
}

func (j *budgetJournal) UserOpPrecompileBudget() func() (uint64, bool, bool) {
	return func() (uint64, bool, bool) { return j.index, j.hook, j.active }
}

func TestUserOpPrecompileBudget(t *testing.T) {
	key := storetypes.NewKVStoreKey("evm")
	ctx := testutil.DefaultContext(key, storetypes.NewTransientStoreKey("evm_t"))
	keeper := testKeeper{keys: map[string]storetypes.StoreKey{"evm": key}}
	manager := vmtracer.New(nil)
	budget := &budgetJournal{Journal: global.NewCollector()}
	manager.InstallGlobal(budget)
	db := statedb.New(ctx, keeper, statedb.NewEmptyTxConfig())
	// Internal calls can attach their tracer after the caller opens a cache.
	_, err := db.GetCacheContext()
	require.NoError(t, err)
	db.AttachTracerManager(manager)
	cache, err := db.GetCacheContext()
	require.NoError(t, err)
	view := cache.MultiStore().GetKVStore(key)
	root := db.Snapshot()
	run := func(state *statedb.StateDB, value byte) error {
		evm := vm.NewEVM(vm.BlockContext{}, state, &params.ChainConfig{}, vm.Config{})
		_, err := (Precompile{}).RunNativeAction(evm, &vm.Contract{Gas: 1_000_000}, func(ctx sdk.Context) ([]byte, error) {
			ctx.KVStore(key).Set([]byte("k"), []byte{value})
			return nil, nil
		})
		return err
	}
	// Unscoped calls keep the transaction budget.
	for range vmtypes.MaxPrecompileCalls {
		require.NoError(t, run(db, 1))
	}
	require.Error(t, run(db, 2))
	budget.active = true
	snapshot := db.Snapshot()
	for range vmtypes.MaxPrecompileCalls {
		require.NoError(t, run(db, 3))
	}
	require.Error(t, run(db, 4))
	db.RevertToSnapshot(snapshot)
	require.Equal(t, []byte{1}, view.Get([]byte("k")))
	require.Error(t, run(db, 4), "rollback cannot refund validation quota")
	budget.hook = true
	require.NoError(t, run(db, 5))
	child := statedb.New(vmtracer.WithoutManager(cache), keeper, statedb.NewEmptyTxConfig())
	require.Error(t, run(child, 6), "a native child cannot use the outer hook reservation")
	require.NoError(t, run(db, 7))
	require.Error(t, run(db, 8))
	for i := uint64(1); i <= 16; i++ {
		budget.index = i
		budget.hook = true
		require.NoError(t, run(db, 9))
		budget.hook = false
		require.NoError(t, run(db, 10))
		budget.hook = true
		require.NoError(t, run(db, 11))
	}
	require.Same(t, view, cache.MultiStore().GetKVStore(key), "cache depth must not grow with the bundle")
	require.Equal(t, []byte{11}, view.Get([]byte("k")))
	budget.active = false
	require.Error(t, run(db, 12))
	db.RevertToSnapshot(root)
	require.Nil(t, view.Get([]byte("k")))
}

func TestUserOpPrecompileBudgetChangesWithManager(t *testing.T) {
	key := storetypes.NewKVStoreKey("evm")
	ctx := testutil.DefaultContext(key, storetypes.NewTransientStoreKey("evm_t"))
	keeper := testKeeper{keys: map[string]storetypes.StoreKey{"evm": key}}
	first := &budgetJournal{Journal: global.NewCollector()}
	manager := vmtracer.New(nil)
	manager.InstallGlobal(first)
	db := statedb.New(vmtracer.WithManager(ctx, manager), keeper, statedb.NewEmptyTxConfig())
	cache, err := db.GetCacheContext()
	require.NoError(t, err)
	view := cache.MultiStore().GetKVStore(key)
	evm := vm.NewEVM(vm.BlockContext{}, db, &params.ChainConfig{}, vm.Config{})
	run := func() error {
		_, err := (Precompile{}).RunNativeAction(evm, &vm.Contract{Gas: 1_000_000}, func(sdk.Context) ([]byte, error) {
			return nil, nil
		})
		return err
	}

	require.NoError(t, run()) // Charge the unscoped budget once.
	first.active = true
	for range vmtypes.MaxPrecompileCalls {
		require.NoError(t, run())
	}
	db.DetachTracerManager()
	db.AttachTracerManager(manager)
	require.Error(t, run(), "reattaching the same manager must preserve the UserOp count")

	second := &budgetJournal{Journal: global.NewCollector(), active: true}
	nextManager := vmtracer.New(nil)
	nextManager.InstallGlobal(second)
	db.AttachTracerManager(nextManager)
	for range vmtypes.MaxPrecompileCalls {
		require.NoError(t, run(), "the new manager starts a fresh budget for the same UserOp index")
	}
	require.Error(t, run())
	require.Same(t, view, cache.MultiStore().GetKVStore(key), "changing managers must preserve the active native snapshots")

	second.hook = true
	db.AttachTracerManager(vmtracer.New(nil))
	for range vmtypes.MaxPrecompileCalls - 1 {
		require.NoError(t, run(), "a manager without a resolver uses the remaining unscoped budget")
	}
	require.Error(t, run(), "changing managers must preserve the unscoped count")
}
