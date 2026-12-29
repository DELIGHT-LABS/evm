package statedb

import (
	"reflect"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/cosmos/evm/x/vm/types"

	errorsmod "cosmossdk.io/errors"

	"github.com/cosmos/cosmos-sdk/store/v2/cachemulti"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// nativeBalanceKeeper is implemented by keepers that can read the full native
// EVM coin balance (including locked amounts) from an SDK context.
type nativeBalanceKeeper interface {
	GetBalance(ctx sdk.Context, addr common.Address) *uint256.Int
}

// ReconcileNativeBalances imports the current native view before resuming EVM
// execution. Callers must first export pending EVM changes before giving control
// to native code; importing before that export would overwrite EVM changes.
// Events are not a balance ledger: forwarding them must not apply a delta twice.
// Supplying addresses restricts work to those already-loaded objects; cold
// objects read the live native view when first accessed.
func (s *StateDB) ReconcileNativeBalances(ctx sdk.Context, only ...common.Address) error {
	current := s.ctx
	if s.writeCache != nil {
		current = s.cacheCtx
	}
	if !sameMultiStore(ctx.MultiStore(), current.MultiStore()) {
		return types.ErrNativeScopeContext
	}
	balanceKeeper, ok := s.keeper.(nativeBalanceKeeper)
	if !ok {
		return errorsmod.Wrap(types.ErrNativeBalance, "keeper does not implement GetBalance")
	}
	addresses := slices.Clone(only)
	if len(only) == 0 {
		addresses = make([]common.Address, 0, len(s.stateObjects))
		for address := range s.stateObjects {
			addresses = append(addresses, address)
		}
	}
	slices.SortFunc(addresses, func(a, b common.Address) int { return a.Cmp(b) })
	addresses = slices.Compact(addresses)
	// Read balances using s.ctx's EVM gas meter/configs so reconciliation does
	// not bill a precompile's SDK child gas meter based on which accounts happen
	// to be cached in s.stateObjects (e.g. warmed by prestateTracer).
	readCtx := s.withReadGas(ctx)

	type pendingBalance struct {
		address common.Address
		object  *stateObject
		balance *uint256.Int
	}
	updates := make([]pendingBalance, 0, len(addresses))
	for _, address := range addresses {
		object := s.stateObjects[address]
		if object == nil {
			continue
		}
		nativeBalance := balanceKeeper.GetBalance(readCtx, address)
		if nativeBalance == nil {
			return errorsmod.Wrapf(types.ErrNativeBalance, "%s", address)
		}
		total := nativeBalance.ToBig()
		if flushed := s.flushedSelfDestructBalance[address]; object.selfDestructed && flushed != nil {
			// DeleteAccount already cleared x/bank (including locked coins) and
			// recorded the drop in destroyedBalance. Keep the recoverable EVM
			// balance on top of any post-delete native credits.
			total.Add(total, flushed.ToBig())
		} else if locked := object.account.LockedBalanceSnapshot(); locked != nil {
			if locked.Sign() < 0 {
				return errorsmod.Wrapf(types.ErrNativeBalance, "%s", address)
			}
			total.Sub(total, locked)
		}
		if total.Sign() < 0 || total.BitLen() > 256 {
			return errorsmod.Wrapf(types.ErrNativeBalance, "%s", address)
		}
		balance := new(uint256.Int).SetBytes(total.Bytes())
		if !balance.Eq(object.Balance()) {
			updates = append(updates, pendingBalance{
				address: address,
				object:  object,
				balance: balance,
			})
		}
	}
	for _, u := range updates {
		s.journal.append(nativeBalanceChange{
			account: u.address,
			prev:    new(uint256.Int).Set(u.object.Balance()),
		})
		u.object.setBalance(u.balance)
	}
	return nil
}

// sameMultiStore reports whether a and b reference the same MultiStore instance
// without panicking on non-comparable store/v2 value types such as cachemulti.Store
// or wrappers containing them. Non-comparable value wrappers carrying arbitrary
// map fields (outside SDK cachemulti.Store) are conservatively rejected so
// distinct stores sharing metadata maps cannot match by mistake.
func sameMultiStore(a, b storetypes.MultiStore) bool {
	if a == nil || b == nil {
		return a == b
	}
	return sameMultiStoreValue(reflect.ValueOf(a), reflect.ValueOf(b))
}

var cacheMultiStoreType = reflect.TypeOf(cachemulti.Store{})

func sameMultiStoreValue(va, vb reflect.Value) bool {
	if !va.IsValid() || !vb.IsValid() {
		return va.IsValid() == vb.IsValid()
	}
	if va.Type() != vb.Type() {
		return false
	}
	if va.Kind() == reflect.Interface {
		if va.IsNil() || vb.IsNil() {
			return va.IsNil() == vb.IsNil()
		}
		return sameMultiStoreValue(va.Elem(), vb.Elem())
	}
	if va.Comparable() && vb.Comparable() {
		return va.Equal(vb)
	}
	if va.Type() == cacheMultiStoreType {
		fa, fb := va.FieldByName("stores"), vb.FieldByName("stores")
		return fa.IsValid() && fa.Kind() == reflect.Map && fa.Pointer() != 0 && fa.Pointer() == fb.Pointer()
	}
	if va.Kind() == reflect.Struct {
		for i := 0; i < va.NumField(); i++ {
			if !sameMultiStoreValue(va.Field(i), vb.Field(i)) {
				return false
			}
		}
		return true
	}
	return false
}

// Imported observations are reversible, but are not new EVM writes. Marking
// them dirty would re-export native-owned account metadata and module balances.
type nativeBalanceChange struct {
	account common.Address
	prev    *uint256.Int
}

var _ JournalEntry = nativeBalanceChange{}

func (change nativeBalanceChange) Revert(s *StateDB) {
	s.stateObjects[change.account].setBalance(change.prev)
}

func (nativeBalanceChange) Dirtied() *common.Address {
	return nil
}
