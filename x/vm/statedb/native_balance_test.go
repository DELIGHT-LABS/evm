package statedb_test

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/cosmos/evm/x/vm/statedb"
	"github.com/cosmos/evm/x/vm/types"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

type lockedNativeKeeper struct {
	*atomicTestKeeper
	locked *big.Int
}

func (k *lockedNativeKeeper) GetAccount(ctx sdk.Context, address common.Address) *statedb.Account {
	account := k.atomicTestKeeper.GetAccount(ctx, address)
	if account == nil {
		return nil
	}
	spendable := new(big.Int).Sub(account.Balance.ToBig(), k.locked)
	return statedb.NewAccount(0, new(uint256.Int).SetBytes(spendable.Bytes()), new(big.Int).Set(k.locked), nil)
}

func (k *lockedNativeKeeper) SetAccount(ctx sdk.Context, address common.Address, account statedb.Account) error {
	locked := account.LockedBalanceSnapshot()
	if locked == nil {
		locked = k.locked
	}
	total := new(big.Int).Add(account.Balance.ToBig(), locked)
	return k.atomicTestKeeper.SetAccount(ctx, address, statedb.Account{Balance: new(uint256.Int).SetBytes(total.Bytes())})
}

type supplyNativeKeeper struct {
	*atomicTestKeeper
	burned *big.Int
}

func (k *supplyNativeKeeper) BurnDestroyedBalance(_ sdk.Context, amount *big.Int) error {
	if k.burned == nil {
		k.burned = new(big.Int)
	}
	k.burned.Add(k.burned, amount)
	return nil
}

func TestNativeBalanceLazyReadChargesOriginalContextGas(t *testing.T) {
	db, ctx, keeper := newNativeCacheDB(t)
	address := common.HexToAddress("0x68")
	require.NoError(t, keeper.SetAccount(ctx, address, statedb.Account{Balance: uint256.NewInt(18)}))

	// Both balances encode to one byte. A direct original-context read
	// establishes the expected SDK gas cost for the lazy read.
	meter := ctx.GasMeter()
	before := meter.GasConsumed()
	require.Equal(t, uint256.NewInt(18), keeper.GetAccount(ctx, address).Balance)
	readCost := meter.GasConsumed() - before
	require.Positive(t, readCost)

	action, err := db.BeginNativeAction()
	require.NoError(t, err)
	require.NoError(t, keeper.SetAccount(action, address, statedb.Account{Balance: uint256.NewInt(25)}))

	before = meter.GasConsumed()
	require.Equal(t, uint256.NewInt(25), db.GetBalance(address))
	require.Equal(t, readCost, meter.GasConsumed()-before)
}

func TestNativeBalanceReconcileRejectsKeeperWithoutBalanceReader(t *testing.T) {
	_, ctx, keeper := newNativeCacheDB(t)
	// Expose only statedb.Keeper without GetBalance.
	reader := struct{ statedb.Keeper }{Keeper: keeper}
	db := statedb.New(ctx, reader, emptyTxConfig)
	address := common.HexToAddress("0x69")
	require.NoError(t, keeper.SetAccount(ctx, address, statedb.Account{Balance: uint256.NewInt(10)}))
	require.Equal(t, uint256.NewInt(10), db.GetBalance(address))
	action, err := db.BeginNativeAction()
	require.NoError(t, err)

	require.ErrorIs(t, db.ReconcileNativeBalances(action), types.ErrNativeBalance)
}

func TestNativeBalanceOriginalReadCacheSurvivesRevert(t *testing.T) {
	db, ctx, keeper := newNativeCacheDB(t)
	address := common.HexToAddress("0x70")
	require.NoError(t, keeper.SetAccount(ctx, address, statedb.Account{Balance: uint256.NewInt(18)}))
	revision := db.Snapshot()
	before := ctx.GasMeter().GasConsumed()
	require.Equal(t, uint256.NewInt(18), db.GetBalance(address))
	require.Greater(t, ctx.GasMeter().GasConsumed(), before)
	db.RevertToSnapshot(revision)

	// Immutable original-context reads retain ordinary EVM memoization.
	// Only reads from a mutable native working view need cache undo.
	before = ctx.GasMeter().GasConsumed()
	require.Equal(t, uint256.NewInt(18), db.GetBalance(address))
	require.Equal(t, before, ctx.GasMeter().GasConsumed())
}

func TestNativeBalanceReconcilePreservesSavedLockedOffset(t *testing.T) {
	// Given an EVM account loaded with a fixed locked offset of 20.
	_, ctx, base := newNativeCacheDB(t)
	keeper := &lockedNativeKeeper{atomicTestKeeper: base, locked: big.NewInt(20)}
	db := statedb.New(ctx, keeper, emptyTxConfig)
	address := common.HexToAddress("0x66")
	require.NoError(t, base.SetAccount(ctx, address, statedb.Account{Balance: uint256.NewInt(100)}))
	require.Equal(t, uint256.NewInt(80), db.GetBalance(address))
	revision := db.Snapshot()
	action, err := db.BeginNativeAction()
	require.NoError(t, err)

	// When native state has a different current lock, import its full total
	// using the original offset, not the current spendable balance.
	keeper.locked = big.NewInt(25)
	require.NoError(t, base.SetAccount(action, address, statedb.Account{Balance: uint256.NewInt(107)}))
	require.NoError(t, db.ReconcileNativeBalances(action))
	require.Equal(t, uint256.NewInt(87), db.GetBalance(address))
	db.AddBalance(address, uint256.NewInt(1), tracing.BalanceChangeUnspecified)
	require.NoError(t, db.FlushToCacheCtx())

	// Then export reconstructs 88 + 20, not 88 + the current lock of 25.
	require.Equal(t, uint256.NewInt(108), base.GetAccount(action, address).Balance)
	db.RevertToSnapshot(revision)
	require.Equal(t, uint256.NewInt(80), db.GetBalance(address))
	require.Equal(t, uint256.NewInt(100), base.GetAccount(action, address).Balance)
	require.Equal(t, uint256.NewInt(100), base.GetAccount(ctx, address).Balance)
}

func TestNativeBalanceRejectsTotalBelowSavedLockedOffset(t *testing.T) {
	_, ctx, base := newNativeCacheDB(t)
	keeper := &lockedNativeKeeper{atomicTestKeeper: base, locked: big.NewInt(20)}
	db := statedb.New(ctx, keeper, emptyTxConfig)
	address := common.HexToAddress("0x67")
	require.NoError(t, base.SetAccount(ctx, address, statedb.Account{Balance: uint256.NewInt(100)}))
	require.Equal(t, uint256.NewInt(80), db.GetBalance(address))
	revision := db.Snapshot()
	action, err := db.BeginNativeAction()
	require.NoError(t, err)
	keeper.locked = new(big.Int)
	require.NoError(t, base.SetAccount(action, address, statedb.Account{Balance: uint256.NewInt(10)}))

	require.ErrorIs(t, db.ReconcileNativeBalances(action), types.ErrNativeBalance)
	require.Equal(t, uint256.NewInt(80), db.GetBalance(address))
	db.RevertToSnapshot(revision)
	require.Equal(t, uint256.NewInt(100), base.GetAccount(action, address).Balance)
	require.Equal(t, uint256.NewInt(100), base.GetAccount(ctx, address).Balance)
}

func TestNativeBalancePendingWritesVisibleOnLazyRead(t *testing.T) {
	db, ctx, keeper := newNativeCacheDB(t)
	addr := common.HexToAddress("0x61")
	require.NoError(t, keeper.SetAccount(ctx, addr, statedb.Account{Balance: uint256.NewInt(10)}))
	action, err := db.BeginNativeAction()
	require.NoError(t, err)
	require.NoError(t, keeper.SetAccount(action, addr, statedb.Account{Balance: uint256.NewInt(25)}))
	require.Equal(t, uint256.NewInt(25), db.GetBalance(addr), "EVM reentry must read pending native state")
	require.Equal(t, uint256.NewInt(10), keeper.GetAccount(db.GetContext(), addr).Balance,
		"the committed baseline must stay separate from the effective native context")
}

func TestNativeBalanceReconcileIsAbsoluteAndSurvivesFlush(t *testing.T) {
	db, ctx, keeper := newNativeCacheDB(t)
	addr := common.HexToAddress("0x62")
	require.NoError(t, keeper.SetAccount(ctx, addr, statedb.Account{Balance: uint256.NewInt(10)}))
	db.AddBalance(addr, uint256.NewInt(2), tracing.BalanceChangeUnspecified)
	action, err := db.BeginNativeAction()
	require.NoError(t, err)
	child, write := action.CacheContext()
	require.NoError(t, db.FlushToCacheCtx())
	require.Equal(t, uint256.NewInt(12), keeper.GetAccount(child, addr).Balance)
	require.NoError(t, keeper.SetAccount(child, addr, statedb.Account{Balance: uint256.NewInt(31)}))
	write()

	require.NoError(t, db.ReconcileNativeBalances(action))
	require.Equal(t, uint256.NewInt(31), db.GetBalance(addr))
	require.NoError(t, db.ReconcileNativeBalances(action))
	require.Equal(t, uint256.NewInt(31), db.GetBalance(addr), "reconciliation imports an absolute total, not a delta")
	require.NoError(t, db.FlushToCacheCtx())
	require.Equal(t, uint256.NewInt(31), keeper.GetAccount(action, addr).Balance,
		"flush must not overwrite native changes with the old EVM balance")
	db.AddBalance(addr, uint256.NewInt(4), tracing.BalanceChangeUnspecified)
	require.NoError(t, db.FlushToCacheCtx())
	require.Equal(t, uint256.NewInt(35), keeper.GetAccount(action, addr).Balance)
	require.NoError(t, db.Commit())
	require.Equal(t, uint256.NewInt(35), keeper.GetAccount(ctx, addr).Balance)
}

func TestNativeBalancePureImportDoesNotExportAccount(t *testing.T) {
	db, ctx, keeper := newNativeCacheDB(t)
	addr := common.HexToAddress("0x63")
	require.NoError(t, keeper.SetAccount(ctx, addr, statedb.Account{Balance: uint256.NewInt(10)}))
	require.Equal(t, uint256.NewInt(10), db.GetBalance(addr))
	action, err := db.BeginNativeAction()
	require.NoError(t, err)
	child, write := action.CacheContext()
	require.NoError(t, keeper.SetAccount(child, addr, statedb.Account{Balance: uint256.NewInt(24)}))
	write()
	// Native writes above bypass StateDB. Any later SetAccount for this
	// address is an unintended export of an import-only journal entry.
	keeper.errAddr = addr
	require.NoError(t, db.ReconcileNativeBalances(action))
	require.NoError(t, db.ReconcileNativeBalances(action))
	require.Equal(t, uint256.NewInt(24), db.GetBalance(addr))
	require.NoError(t, db.FlushToCacheCtx())
	require.NoError(t, db.Commit())
	require.Equal(t, uint256.NewInt(24), keeper.GetAccount(ctx, addr).Balance)
}

func TestNativeBalanceRollbackRestoresImportedAndLazyAccounts(t *testing.T) {
	db, ctx, keeper := newNativeCacheDB(t)
	cached := common.HexToAddress("0x64")
	lazy := common.HexToAddress("0x65")
	for _, addr := range []common.Address{cached, lazy} {
		require.NoError(t, keeper.SetAccount(ctx, addr, statedb.Account{Balance: uint256.NewInt(10)}))
	}
	require.Equal(t, uint256.NewInt(10), db.GetBalance(cached))
	revision := db.Snapshot()
	action, err := db.BeginNativeAction()
	require.NoError(t, err)
	child, write := action.CacheContext()
	for _, addr := range []common.Address{cached, lazy} {
		require.NoError(t, keeper.SetAccount(child, addr, statedb.Account{Balance: uint256.NewInt(27)}))
	}
	write()
	require.NoError(t, db.ReconcileNativeBalances(action))
	require.Equal(t, uint256.NewInt(27), db.GetBalance(cached))
	require.Equal(t, uint256.NewInt(27), db.GetBalance(lazy))
	db.RevertToSnapshot(revision)
	require.Equal(t, uint256.NewInt(10), db.GetBalance(cached))
	require.Equal(t, uint256.NewInt(10), db.GetBalance(lazy))
	require.NoError(t, db.FlushToCacheCtx())
	require.NoError(t, db.Commit())
	for _, addr := range []common.Address{cached, lazy} {
		require.Equal(t, uint256.NewInt(10), keeper.GetAccount(ctx, addr).Balance)
	}
}

func TestNativeBalanceReconcileWithSupplyBurnInvariant(t *testing.T) {
	_, ctx, base := newNativeCacheDB(t)
	keeper := &supplyNativeKeeper{atomicTestKeeper: base}
	db := statedb.New(ctx, keeper, emptyTxConfig)

	sender := common.HexToAddress("0x81")
	contract := common.HexToAddress("0x82")
	recipient := common.HexToAddress("0x83")
	require.NoError(t, keeper.SetAccount(ctx, sender, statedb.Account{Balance: uint256.NewInt(100)}))
	require.NoError(t, keeper.SetAccount(ctx, contract, statedb.Account{Balance: uint256.NewInt(0)}))

	// EVM transfer: sender -> contract (60)
	db.SubBalance(sender, uint256.NewInt(60), tracing.BalanceChangeUnspecified)
	db.AddBalance(contract, uint256.NewInt(60), tracing.BalanceChangeUnspecified)

	// Precompile transfers 25 from contract -> recipient natively, then reconciles.
	action, err := db.BeginNativeAction()
	require.NoError(t, err)
	require.NoError(t, db.FlushToCacheCtx())
	require.NoError(t, keeper.SetAccount(action, contract, statedb.Account{Balance: uint256.NewInt(35)}))
	require.NoError(t, keeper.SetAccount(action, recipient, statedb.Account{Balance: uint256.NewInt(25)}))
	require.NoError(t, db.ReconcileNativeBalances(action, contract, recipient))
	require.Equal(t, uint256.NewInt(35), db.GetBalance(contract))

	// Self-destruct the contract (destroying its remaining 35).
	db.SelfDestruct(contract)
	require.NoError(t, db.Commit())

	require.Equal(t, uint256.NewInt(40), keeper.GetBalance(ctx, sender))
	require.True(t, keeper.GetBalance(ctx, contract).IsZero())
	require.Equal(t, uint256.NewInt(25), keeper.GetBalance(ctx, recipient))
	require.Equal(t, big.NewInt(35), keeper.burned, "only the 35 destroyed by self-destruct should be burned")
}

func TestNativeBalanceReconcileWithUncomparableCacheMultiStore(t *testing.T) {
	_, baseCtx, keeper := newNativeCacheDB(t)
	cacheCtx, _ := baseCtx.CacheContext()
	otherCtx, _ := baseCtx.CacheContext()
	childCtx, _ := cacheCtx.CacheContext()

	db := statedb.New(cacheCtx, keeper, emptyTxConfig)
	addr := common.HexToAddress("0x84")
	require.NoError(t, keeper.SetAccount(cacheCtx, addr, statedb.Account{Balance: uint256.NewInt(10)}))
	require.Equal(t, uint256.NewInt(10), db.GetBalance(addr))

	require.NoError(t, keeper.SetAccount(cacheCtx, addr, statedb.Account{Balance: uint256.NewInt(17)}))
	require.NotPanics(t, func() {
		require.NoError(t, db.ReconcileNativeBalances(cacheCtx, addr))
	})
	require.Equal(t, uint256.NewInt(17), db.GetBalance(addr))

	// Same CacheMultiStore carried through WithEventManager must still match.
	derived := cacheCtx.WithEventManager(sdk.NewEventManager())
	require.NoError(t, db.ReconcileNativeBalances(derived, addr))

	// Distinct cachemulti.Store values must return ErrNativeScopeContext without panicking.
	require.ErrorIs(t, db.ReconcileNativeBalances(otherCtx, addr), types.ErrNativeScopeContext)
	require.ErrorIs(t, db.ReconcileNativeBalances(childCtx, addr), types.ErrNativeScopeContext)
	require.ErrorIs(t, db.ReconcileNativeBalances(baseCtx, addr), types.ErrNativeScopeContext)

	// Interface-bearing value wrapper around non-comparable cachemulti.Store must not panic.
	type wrappedMultiStore struct {
		storetypes.MultiStore
		tag int
	}
	wrappedCtx := cacheCtx.WithMultiStore(wrappedMultiStore{MultiStore: cacheCtx.MultiStore(), tag: 1})
	wrappedDB := statedb.New(wrappedCtx, keeper, emptyTxConfig)
	require.Equal(t, uint256.NewInt(17), wrappedDB.GetBalance(addr))
	require.NotPanics(t, func() {
		require.NoError(t, wrappedDB.ReconcileNativeBalances(wrappedCtx, addr))
	})
	otherWrappedCtx := cacheCtx.WithMultiStore(wrappedMultiStore{MultiStore: otherCtx.MultiStore(), tag: 1})
	diffTagCtx := cacheCtx.WithMultiStore(wrappedMultiStore{MultiStore: cacheCtx.MultiStore(), tag: 2})
	require.ErrorIs(t, wrappedDB.ReconcileNativeBalances(otherWrappedCtx, addr), types.ErrNativeScopeContext)
	require.ErrorIs(t, wrappedDB.ReconcileNativeBalances(diffTagCtx, addr), types.ErrNativeScopeContext)

	// Distinct custom structs sharing a metadata map must not false-positive as equal.
	type sharedMapMultiStore struct {
		storetypes.MultiStore
		meta map[string]string
		id   int
	}
	sharedMeta := map[string]string{"k": "v"}
	msA := sharedMapMultiStore{MultiStore: cacheCtx.MultiStore(), meta: sharedMeta, id: 1}
	msB := sharedMapMultiStore{MultiStore: otherCtx.MultiStore(), meta: sharedMeta, id: 2}
	sharedCtxA := cacheCtx.WithMultiStore(msA)
	sharedCtxB := otherCtx.WithMultiStore(msB)
	sharedDB := statedb.New(sharedCtxA, keeper, emptyTxConfig)
	require.Equal(t, uint256.NewInt(17), sharedDB.GetBalance(addr))
	require.ErrorIs(t, sharedDB.ReconcileNativeBalances(sharedCtxB, addr), types.ErrNativeScopeContext)
}

func TestNativeBalanceReconcilePreservesFlushedSelfDestructBalance(t *testing.T) {
	t.Run("preserve recoverable balance and supply conservation on commit", func(t *testing.T) {
		_, ctx, base := newNativeCacheDB(t)
		keeper := &supplyNativeKeeper{atomicTestKeeper: base}
		db := statedb.New(ctx, keeper, emptyTxConfig)

		contract := common.HexToAddress("0x85")
		receiver := common.HexToAddress("0x86")
		require.NoError(t, keeper.SetAccount(ctx, contract, statedb.Account{Balance: uint256.NewInt(40)}))
		require.Equal(t, uint256.NewInt(40), db.GetBalance(contract))

		// Same-tx SELFDESTRUCT while retaining 40 in EVM memory.
		db.SelfDestruct(contract)

		// Precompile flushes (DeleteAccount zeroes x/bank, recording +40 destroyed),
		// then deposits 10 natively to the self-destructed address.
		action, err := db.BeginNativeAction()
		require.NoError(t, err)
		require.NoError(t, db.FlushToCacheCtx())
		require.True(t, keeper.GetBalance(action, contract).IsZero())

		require.NoError(t, keeper.SetAccount(action, contract, statedb.Account{Balance: uint256.NewInt(10)}))
		require.NoError(t, db.ReconcileNativeBalances(action, contract))
		require.Equal(t, uint256.NewInt(50), db.GetBalance(contract))
		// Second pass must be idempotent.
		require.NoError(t, db.ReconcileNativeBalances(action, contract))
		require.Equal(t, uint256.NewInt(50), db.GetBalance(contract))

		// Reentrant EVM call sweeps 20 out of the 50 to receiver, leaving 30 destroyed.
		db.SubBalance(contract, uint256.NewInt(20), tracing.BalanceChangeUnspecified)
		db.AddBalance(receiver, uint256.NewInt(20), tracing.BalanceChangeUnspecified)

		require.NoError(t, db.Commit())
		require.True(t, keeper.GetBalance(ctx, contract).IsZero())
		require.Equal(t, uint256.NewInt(20), keeper.GetBalance(ctx, receiver))
		require.Equal(t, big.NewInt(30), keeper.burned)
	})

	t.Run("revert of child frame restores flushed self-destruct tracking", func(t *testing.T) {
		_, ctx, base := newNativeCacheDB(t)
		keeper := &supplyNativeKeeper{atomicTestKeeper: base}
		db := statedb.New(ctx, keeper, emptyTxConfig)

		contract := common.HexToAddress("0x87")
		require.NoError(t, keeper.SetAccount(ctx, contract, statedb.Account{Balance: uint256.NewInt(40)}))
		db.SelfDestruct(contract)

		frame := db.Snapshot()
		action, err := db.BeginNativeAction()
		require.NoError(t, err)
		require.NoError(t, db.FlushToCacheCtx())
		require.NoError(t, keeper.SetAccount(action, contract, statedb.Account{Balance: uint256.NewInt(10)}))
		require.NoError(t, db.ReconcileNativeBalances(action, contract))
		require.Equal(t, uint256.NewInt(50), db.GetBalance(contract))

		// Revert child frame; contract stays self-destructed with original 40.
		db.RevertToSnapshot(frame)
		require.Equal(t, uint256.NewInt(40), db.GetBalance(contract))

		require.NoError(t, db.Commit())
		require.True(t, keeper.GetBalance(ctx, contract).IsZero())
		require.Equal(t, big.NewInt(40), keeper.burned)
	})

	t.Run("partial revert of second self-destruct preserves first deletion", func(t *testing.T) {
		_, ctx, base := newNativeCacheDB(t)
		keeper := &supplyNativeKeeper{atomicTestKeeper: base}
		db := statedb.New(ctx, keeper, emptyTxConfig)

		contract := common.HexToAddress("0x88")
		beneficiary := common.HexToAddress("0x89")
		require.NoError(t, keeper.SetAccount(ctx, contract, statedb.Account{Balance: uint256.NewInt(40)}))
		require.Equal(t, uint256.NewInt(40), db.GetBalance(contract))

		// First SELFDESTRUCT + flush + native deposit of 7 => recoverable 47.
		db.SelfDestruct(contract)
		action, err := db.BeginNativeAction()
		require.NoError(t, err)
		require.NoError(t, db.FlushToCacheCtx())
		require.NoError(t, keeper.SetAccount(action, contract, statedb.Account{Balance: uint256.NewInt(7)}))
		require.NoError(t, db.ReconcileNativeBalances(action, contract))
		require.Equal(t, uint256.NewInt(47), db.GetBalance(contract))
		require.True(t, db.HasSelfDestructed(contract))

		// Child frame calls SELFDESTRUCT a second time, sweeps 47, flushes, then reverts.
		frame := db.Snapshot()
		db.SubBalance(contract, uint256.NewInt(47), tracing.BalanceChangeUnspecified)
		db.AddBalance(beneficiary, uint256.NewInt(47), tracing.BalanceChangeUnspecified)
		db.SelfDestruct(contract)
		_, err = db.BeginNativeAction()
		require.NoError(t, err)
		require.NoError(t, db.FlushToCacheCtx())

		db.RevertToSnapshot(frame)
		require.True(t, db.HasSelfDestructed(contract))
		require.Equal(t, uint256.NewInt(47), db.GetBalance(contract))
		require.True(t, db.GetBalance(beneficiary).IsZero())

		require.NoError(t, db.Commit())
		require.True(t, keeper.GetBalance(ctx, contract).IsZero())
		require.True(t, keeper.GetBalance(ctx, beneficiary).IsZero())
		require.Equal(t, big.NewInt(47), keeper.burned)
	})
}

type failingBalanceKeeper struct {
	*atomicTestKeeper
	failAddr common.Address
}

func (k *failingBalanceKeeper) GetBalance(ctx sdk.Context, addr common.Address) *uint256.Int {
	if addr == k.failAddr {
		return nil
	}
	return k.atomicTestKeeper.GetBalance(ctx, addr)
}

func TestNativeBalanceReconcileErrorIsAtomic(t *testing.T) {
	_, ctx, base := newNativeCacheDB(t)
	addr1 := common.HexToAddress("0x91")
	addr2 := common.HexToAddress("0x92")
	keeper := &failingBalanceKeeper{atomicTestKeeper: base, failAddr: addr2}
	db := statedb.New(ctx, keeper, emptyTxConfig)

	require.NoError(t, keeper.SetAccount(ctx, addr1, statedb.Account{Balance: uint256.NewInt(5)}))
	require.NoError(t, keeper.SetAccount(ctx, addr2, statedb.Account{Balance: uint256.NewInt(8)}))
	require.Equal(t, uint256.NewInt(5), db.GetBalance(addr1))
	require.Equal(t, uint256.NewInt(8), db.GetBalance(addr2))

	action, err := db.BeginNativeAction()
	require.NoError(t, err)
	require.NoError(t, keeper.SetAccount(action, addr1, statedb.Account{Balance: uint256.NewInt(12)}))

	err = db.ReconcileNativeBalances(action, addr1, addr2)
	require.ErrorIs(t, err, types.ErrNativeBalance)
	// addr1 must remain untouched when addr2 fails validation.
	require.Equal(t, uint256.NewInt(5), db.GetBalance(addr1))
	require.Equal(t, uint256.NewInt(8), db.GetBalance(addr2))
}
