package statedb

import (
	"bytes"
	"iter"
	"maps"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/cosmos/evm/x/vm/store/overrides"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// NewBranch creates a synchronous, discard-only execution over ctx's SDK state
// with an isolated precompile call budget.
// If parent is provided, EVM reads inherit its accounts, code and slots without flushing it.
func NewBranch(ctx sdk.Context, keeper Keeper, parent *StateDB) *StateDB {
	ctx, _ = BranchContext(ctx)
	config := storageOverridesFromContext(ctx)
	if parent != nil || config != nil {
		overlay := &parentStateOverlay{Keeper: keeper}
		if parent != nil {
			overlay.Keeper = parent.keeper
			overlay.objects = parent.stateObjects
			overlay.codes = make(map[common.Hash][]byte)
		}
		if config != nil {
			overlay.overrides = config
			overlay.baseline = parent != nil && parent == config.baseline
		}
		keeper = overlay
	}
	return newStateDB(ctx, keeper, NewEmptyTxConfig(), true)
}

// parentStateOverlay reads the parent's live EVM objects before falling back to the child's SDK store.
type parentStateOverlay struct {
	Keeper
	objects   map[common.Address]*stateObject
	codes     map[common.Hash][]byte
	overrides *storageOverrides
	baseline  bool
}

func (o *parentStateOverlay) GetAccount(ctx sdk.Context, addr common.Address) *Account {
	obj := o.objects[addr]
	if obj == nil {
		return o.Keeper.GetAccount(ctx, addr)
	}
	if o.baseline {
		// A baseline object caches the entire account, even for a single
		// overridden field. Start with the hook's SDK state and overlay only
		// fields that still belong to the request.
		fields := overrides.ViewFields(ctx.MultiStore(), o.overrides.storeKey, addr)
		account := o.Keeper.GetAccount(ctx, addr)
		if fields == 0 {
			return account
		}
		if account == nil {
			account = NewEmptyAccount()
		}
		if fields&overrides.TrackNonce != 0 {
			account.Nonce = obj.Nonce()
		}
		if fields&overrides.TrackBalance != 0 {
			account.Balance = new(uint256.Int).Set(obj.Balance())
		}
		if fields&overrides.TrackCode != 0 {
			account.CodeHash = bytes.Clone(obj.CodeHash())
			o.codes[common.BytesToHash(account.CodeHash)] = obj.code
		}
		return account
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
	if o.baseline && !o.keepsOverride(ctx, addr, overrides.TrackCode) {
		return o.Keeper.GetCodeHash(ctx, addr)
	}
	if obj := o.objects[addr]; obj != nil {
		return common.BytesToHash(obj.CodeHash())
	}
	return o.Keeper.GetCodeHash(ctx, addr)
}

func (o *parentStateOverlay) keepsOverride(ctx sdk.Context, addr common.Address, field overrides.Fields) bool {
	return overrides.ViewFields(ctx.MultiStore(), o.overrides.storeKey, addr)&field != 0
}

func (o *parentStateOverlay) storageWrites(ctx sdk.Context) *overrides.StorageWrites {
	if o.overrides == nil {
		return nil
	}
	return overrides.StorageWritesFor(ctx.MultiStore().GetKVStore(o.overrides.storeKey))
}

func (o *parentStateOverlay) GetState(ctx sdk.Context, addr common.Address, key common.Hash) common.Hash {
	// Walk live journals first. Resolve the baseline once, against the
	// caller's cache, so child writes disappear when that cache is dropped.
	obj := o.objects[addr]
	if o.baseline && (!o.keepsOverride(ctx, addr, overrides.TrackStorage) || o.storageWrites(ctx).Has(addr, key)) {
		return o.Keeper.GetState(ctx, addr, key)
	}
	if obj != nil {
		if value, dirty := obj.dirtyStorage[key]; dirty {
			return value
		}
		if obj.overrideStorage != nil && o.parentOverlay() != nil {
			return obj.overrideStorage[key]
		}
	}
	if base := o.storageOverride(ctx, addr); base != nil {
		if o.parentOverlay() != nil || (!o.baseline && o.storageWrites(ctx).Has(addr, key)) {
			return o.Keeper.GetState(ctx, addr, key)
		}
		return base[key]
	}
	if obj != nil {
		if value, cached := obj.originStorage[key]; cached {
			return value
		}
	}
	return o.Keeper.GetState(ctx, addr, key)
}

func (o *parentStateOverlay) parentOverlay() *parentStateOverlay {
	if parent, ok := o.Keeper.(*parentStateOverlay); ok && parent.overrides == o.overrides {
		return parent
	}
	return nil
}

func (o *parentStateOverlay) storageOverride(ctx sdk.Context, addr common.Address) Storage {
	if obj := o.objects[addr]; obj != nil && obj.overrideStorage != nil {
		return obj.overrideStorage
	}
	if o.overrides != nil {
		if base := o.overrides.lookup(addr); base != nil && o.keepsOverride(ctx, addr, overrides.TrackStorage) {
			return base
		}
	}
	return nil
}

func (o *parentStateOverlay) ForEachStorage(ctx sdk.Context, addr common.Address, visit func(common.Hash, common.Hash) bool) {
	obj := o.objects[addr]
	if o.baseline && !o.keepsOverride(ctx, addr, overrides.TrackStorage) {
		o.Keeper.ForEachStorage(ctx, addr, visit)
		return
	}
	if base := o.storageOverride(ctx, addr); base != nil {
		// Only iteration needs the sorted union. Never scan masked SDK slots.
		keys := make(map[common.Hash]struct{}, len(base))
		for key := range base {
			keys[key] = struct{}{}
		}
		o.storageWrites(ctx).ForEachSlot(addr, func(key common.Hash) { keys[key] = struct{}{} })
		for layer := o; layer != nil; layer = layer.parentOverlay() {
			if live := layer.objects[addr]; live != nil {
				for key := range live.dirtyStorage {
					keys[key] = struct{}{}
				}
			}
		}
		for _, key := range slices.SortedFunc(maps.Keys(keys), common.Hash.Cmp) {
			if value := o.GetState(ctx, addr, key); value != (common.Hash{}) && !visit(key, value) {
				break
			}
		}
		return
	}
	stored := func(yield func(common.Hash, common.Hash) bool) {
		o.Keeper.ForEachStorage(ctx, addr, yield)
	}
	if obj != nil {
		var written *overrides.StorageWrites
		if o.baseline {
			written = o.storageWrites(ctx)
		}
		obj.forEachViewStorage(stored, written, visit)
		return
	}
	stored(visit)
}

// forEachViewStorage merges in-memory slots with stored slots in ascending key order
// for GetStorageRoot when there is no full replacement.
func (s *stateObject) forEachViewStorage(stored iter.Seq2[common.Hash, common.Hash], written *overrides.StorageWrites, visit func(common.Hash, common.Hash) bool) {
	if len(s.originStorage) == 0 && len(s.dirtyStorage) == 0 {
		stored(visit)
		return
	}
	overlay := s.originStorage.Copy()
	maps.Copy(overlay, s.dirtyStorage)
	written.ForEachSlot(s.address, func(key common.Hash) { delete(overlay, key) })
	keys := overlay.SortedKeys()
	var zero common.Hash
	// commitWithCtx writes a physical row for every dirty slot, even zero.
	// A fully reverted account can still have dirtyStorage but no pending writes.
	var pendingWrites Storage
	if !s.selfDestructed && s.db.journal.dirties[s.address] != 0 {
		pendingWrites = s.dirtyStorage
	}
	visitOverlay := func(key common.Hash, keepStoredZero bool) bool {
		overlayValue := overlay[key]
		if overlayValue == zero && !keepStoredZero {
			if _, written := pendingWrites[key]; !written {
				return true
			}
		}
		return visit(key, overlayValue)
	}
	for key, sdkValue := range stored {
		for len(keys) != 0 && keys[0].Cmp(key) < 0 {
			overlayKey := keys[0]
			keys = keys[1:]
			if !visitOverlay(overlayKey, false) {
				return
			}
		}
		if len(keys) != 0 && keys[0] == key {
			keys = keys[1:]
			if !visitOverlay(key, sdkValue == zero && s.originStorage[key] == zero) {
				return
			}
		} else if !visit(key, sdkValue) {
			return
		}
	}
	for _, key := range keys {
		if !visitOverlay(key, false) {
			return
		}
	}
}
