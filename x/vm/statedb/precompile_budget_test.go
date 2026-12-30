package statedb_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cosmos/evm/x/vm/statedb"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	vmglobal "github.com/cosmos/evm/x/vm/tracer/global"
	"github.com/cosmos/evm/x/vm/types"
)

type trackingUserOpBudgetJournal struct {
	vmglobal.Collector
	index         uint64
	sessionHook   bool
	providerCalls int
	resolveCalls  int
}

func (j *trackingUserOpBudgetJournal) UserOpPrecompileBudget() func() (uint64, bool, bool) {
	j.providerCalls++
	return func() (uint64, bool, bool) {
		j.resolveCalls++
		return j.index, j.sessionHook, true
	}
}

func chargePrecompileCalls(t *testing.T, db *statedb.StateDB, count uint64) {
	t.Helper()
	for i := range count {
		require.NoError(t, db.AddPrecompileFn(db.MultiStoreSnapshot()), "call %d should succeed", i)
	}
}

func requirePrecompileBudgetRejected(t *testing.T, db *statedb.StateDB, substr string) {
	t.Helper()
	snap := db.MultiStoreSnapshot()
	require.ErrorContains(t, db.AddPrecompileFn(snap), substr)
	db.RevertMultiStore(snap)
}

func TestNewBranchIsolatesUnscopedPrecompileBudget(t *testing.T) {
	type contextKey string
	const customKey contextKey = "custom"
	customVal := &struct{}{}

	ctx, keeper := newFlushTestContext(false)
	ctx = ctx.WithValue(customKey, customVal)

	parent := statedb.New(ctx, keeper, emptyTxConfig)
	parentCacheCtx, err := parent.GetCacheContext()
	require.NoError(t, err)
	chargePrecompileCalls(t, parent, 1)

	branch := statedb.NewBranch(parentCacheCtx, keeper, parent)
	require.Same(t, customVal, branch.GetContext().Value(customKey))
	branchCacheCtx, err := branch.GetCacheContext()
	require.NoError(t, err)

	// Exhaust MaxPrecompileCalls inside the discard-only branch.
	chargePrecompileCalls(t, branch, types.MaxPrecompileCalls)
	requirePrecompileBudgetRejected(t, branch, "max calls to precompiles")

	// A nested StateDB inside the branch shares its exhausted scope.
	nestedInBranch := statedb.New(branchCacheCtx, keeper, emptyTxConfig)
	_, err = nestedInBranch.GetCacheContext()
	require.NoError(t, err)
	requirePrecompileBudgetRejected(t, nestedInBranch, "max calls to precompiles")

	// A nested NewBranch over an exhausted branch or with nil parent gets its own scope.
	nestedBranch := statedb.NewBranch(branchCacheCtx, keeper, branch)
	_, err = nestedBranch.GetCacheContext()
	require.NoError(t, err)
	chargePrecompileCalls(t, nestedBranch, 1)

	nilParentBranch := statedb.NewBranch(parentCacheCtx, keeper, nil)
	_, err = nilParentBranch.GetCacheContext()
	require.NoError(t, err)
	chargePrecompileCalls(t, nilParentBranch, 1)

	// The parent's remaining unscoped budget must be untouched.
	chargePrecompileCalls(t, parent, types.MaxPrecompileCalls-1)
	requirePrecompileBudgetRejected(t, parent, "max calls to precompiles")
}

func TestNewBranchIsolatesUserOpPrecompileBudget(t *testing.T) {
	ctx, keeper := newFlushTestContext(false)
	journal := &trackingUserOpBudgetJournal{Collector: vmglobal.NewCollector(), index: 0}
	manager := vmtracer.New(nil)
	manager.InstallGlobal(journal)
	ctx = vmtracer.WithManager(ctx, manager)

	parent := statedb.New(ctx, keeper, emptyTxConfig)
	parentCacheCtx, err := parent.GetCacheContext()
	require.NoError(t, err)
	require.Equal(t, 1, journal.providerCalls)

	chargePrecompileCalls(t, parent, 1)
	require.Equal(t, 1, journal.resolveCalls)

	// Even when the parent's active UserOp resolver reports sessionHook=true and
	// parentCacheCtx carries the parent's tracer manager, NewBranch must not bind
	// to any userOpBudgetProvider or mutate UserOp counters.
	journal.sessionHook = true
	branch := statedb.NewBranch(parentCacheCtx, keeper, parent)
	preservedManager, ok := vmtracer.FromContext(branch.GetContext())
	require.True(t, ok)
	require.Same(t, manager, preservedManager)

	branchCacheCtx, err := branch.GetCacheContext()
	require.NoError(t, err)

	viewJournal := &trackingUserOpBudgetJournal{Collector: vmglobal.NewCollector(), index: 99, sessionHook: true}
	viewManager := vmtracer.New(nil)
	viewManager.InstallGlobal(viewJournal)
	branch.AttachTracerManager(viewManager)

	chargePrecompileCalls(t, branch, types.MaxPrecompileCalls)
	requirePrecompileBudgetRejected(t, branch, "max calls to precompiles")

	nestedInBranch := statedb.New(branchCacheCtx, keeper, emptyTxConfig)
	_, err = nestedInBranch.GetCacheContext()
	require.NoError(t, err)
	requirePrecompileBudgetRejected(t, nestedInBranch, "max calls to precompiles")

	require.Equal(t, 1, journal.providerCalls)
	require.Equal(t, 1, journal.resolveCalls)
	require.Zero(t, viewJournal.providerCalls)
	require.Zero(t, viewJournal.resolveCalls)

	// Parent's UserOp 0 regular budget and session hook reservations stay intact.
	journal.sessionHook = false
	chargePrecompileCalls(t, parent, types.MaxPrecompileCalls-1)
	requirePrecompileBudgetRejected(t, parent, "max calls to precompiles")

	journal.sessionHook = true
	chargePrecompileCalls(t, parent, 2)
	requirePrecompileBudgetRejected(t, parent, "max UserOp session hooks")
}

func TestNestedNewStillSharesPrecompileScope(t *testing.T) {
	t.Run("unscoped", func(t *testing.T) {
		ctx, keeper := newFlushTestContext(false)
		parent := statedb.New(ctx, keeper, emptyTxConfig)
		parentCacheCtx, err := parent.GetCacheContext()
		require.NoError(t, err)

		nested := statedb.New(parentCacheCtx, keeper, emptyTxConfig)
		_, err = nested.GetCacheContext()
		require.NoError(t, err)

		half := types.MaxPrecompileCalls / 2
		chargePrecompileCalls(t, nested, half)
		chargePrecompileCalls(t, parent, types.MaxPrecompileCalls-half)
		requirePrecompileBudgetRejected(t, parent, "max calls to precompiles")
		requirePrecompileBudgetRejected(t, nested, "max calls to precompiles")
	})

	t.Run("userop_scoped", func(t *testing.T) {
		ctx, keeper := newFlushTestContext(false)
		journal := &trackingUserOpBudgetJournal{Collector: vmglobal.NewCollector(), index: 0}
		manager := vmtracer.New(nil)
		manager.InstallGlobal(journal)
		ctx = vmtracer.WithManager(ctx, manager)

		parent := statedb.New(ctx, keeper, emptyTxConfig)
		parentCacheCtx, err := parent.GetCacheContext()
		require.NoError(t, err)

		nested := statedb.New(parentCacheCtx, keeper, emptyTxConfig)
		_, err = nested.GetCacheContext()
		require.NoError(t, err)

		chargePrecompileCalls(t, nested, types.MaxPrecompileCalls)
		requirePrecompileBudgetRejected(t, parent, "max calls to precompiles")

		// Moving to the next UserOp grants a fresh budget shared across both StateDBs.
		journal.index = 1
		chargePrecompileCalls(t, parent, 1)
		chargePrecompileCalls(t, nested, 1)
	})
}
