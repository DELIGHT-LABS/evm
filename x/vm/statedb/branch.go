package statedb

import (
	"bytes"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// NewBranch creates a synchronous, discard-only execution over ctx's SDK state.
// If parent is provided, EVM reads inherit its accounts, code and slots without flushing it.
func NewBranch(ctx sdk.Context, keeper Keeper, parent *StateDB) *StateDB {
	ctx, _ = BranchContext(ctx)
	if parent != nil {
		keeper = &parentStateOverlay{Keeper: parent.keeper, parent: parent, codes: make(map[common.Hash][]byte)}
	}
	return New(ctx, keeper, NewEmptyTxConfig())
}

// parentStateOverlay reads the parent's live EVM objects before falling back to the child's SDK store.
type parentStateOverlay struct {
	Keeper
	parent *StateDB
	codes  map[common.Hash][]byte
}

func (o *parentStateOverlay) GetAccount(ctx sdk.Context, addr common.Address) *Account {
	obj := o.parent.stateObjects[addr]
	if obj == nil {
		return o.Keeper.GetAccount(ctx, addr)
	}
	if obj.code != nil {
		o.codes[common.BytesToHash(obj.CodeHash())] = obj.code
	}
	return NewAccount(obj.Nonce(), new(uint256.Int).Set(obj.Balance()), obj.account.LockedBalanceSnapshot(), bytes.Clone(obj.CodeHash()))
}

func (o *parentStateOverlay) GetCode(ctx sdk.Context, hash common.Hash) []byte {
	if code, ok := o.codes[hash]; ok {
		return bytes.Clone(code)
	}
	return o.Keeper.GetCode(ctx, hash)
}

func (o *parentStateOverlay) GetCodeHash(ctx sdk.Context, addr common.Address) common.Hash {
	if obj := o.parent.stateObjects[addr]; obj != nil {
		return common.BytesToHash(obj.CodeHash())
	}
	return o.Keeper.GetCodeHash(ctx, addr)
}

func (o *parentStateOverlay) GetState(ctx sdk.Context, addr common.Address, key common.Hash) common.Hash {
	if obj := o.parent.stateObjects[addr]; obj != nil {
		if value, dirty := obj.dirtyStorage[key]; dirty {
			return value
		}
		if obj.overrideStorage != nil {
			// A full override defines missing slots as zero.
			return obj.overrideStorage[key]
		}
		if value, cached := obj.originStorage[key]; cached {
			return value
		}
	}
	return o.Keeper.GetState(ctx, addr, key)
}

func (o *parentStateOverlay) ForEachStorage(ctx sdk.Context, addr common.Address, visit func(common.Hash, common.Hash) bool) {
	stored := func(yield func(common.Hash, common.Hash) bool) {
		o.Keeper.ForEachStorage(ctx, addr, yield)
	}
	if obj := o.parent.stateObjects[addr]; obj != nil {
		obj.forEachViewStorage(stored, visit)
		return
	}
	stored(visit)
}
