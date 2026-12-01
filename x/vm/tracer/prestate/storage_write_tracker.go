package prestate

import (
	"bytes"
	"errors"

	"github.com/ethereum/go-ethereum/common"

	"github.com/cosmos/evm/x/vm/types"

	"github.com/cosmos/cosmos-sdk/store/v2/cachekv"
	"github.com/cosmos/cosmos-sdk/store/v2/cachemulti"
	"github.com/cosmos/cosmos-sdk/store/v2/listenkv"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// storageWriteTracker tracks overridden slots written to the trace's private
// cache, excluding attempted writes in discarded branches.
type storageWriteTracker struct {
	key      storetypes.StoreKey
	listener *storetypes.MemoryListener
	accounts map[common.Address]struct{}
	written  map[string]struct{}
}

type storageWriteTrackerKey struct{}

// RecordAccountDeletion invalidates the address's override in this trace branch.
// The bare address prefix is not a slot key. Its tombstone follows SDK cache
// rollback and cannot be overwritten by recreating the account or writing a slot.
func RecordAccountDeletion(ctx sdk.Context, addr common.Address) {
	if tracker, ok := ctx.Value(storageWriteTrackerKey{}).(*storageWriteTracker); ok {
		tracker.recordAccountDeletion(ctx, addr)
	}
}

func (s *storageWriteTracker) recordAccountDeletion(ctx sdk.Context, addr common.Address) {
	if _, tracked := s.accounts[addr]; tracked {
		ctx.MultiStore().GetKVStore(s.key).Delete(types.AddressStoragePrefix(addr))
	}
}

func withStorageWriteTracking(ctx sdk.Context, config Config) (sdk.Context, *storageWriteTracker) {
	ms := ctx.MultiStore()
	listener := storetypes.NewMemoryListener()
	privateStore := cachekv.NewStore(ms.GetKVStore(config.Store))
	ctx = ctx.WithMultiStore(&traceStorageParent{
		MultiStore: ms,
		key:        config.Store,
		store:      listenkv.NewStore(privateStore, config.Store, listener),
	})
	tracker := &storageWriteTracker{
		key:      config.Store,
		listener: listener,
		accounts: config.StorageOverrideAccounts,
		written:  make(map[string]struct{}),
	}
	return ctx.WithValue(storageWriteTrackerKey{}, tracker), tracker
}

func (s *storageWriteTracker) collectWrites(finalStore storetypes.MultiStore) error {
	cache, ok := finalStore.GetKVStore(s.key).(storetypes.CacheKVStore)
	if !ok {
		return errors.New("trace final EVM store is not a writable cache")
	}
	cache.Write()
	offset := len(types.KeyPrefixStorage)
	for _, change := range s.listener.PopStateCache() {
		key := change.Key
		end := offset + common.AddressLength
		isSlot := len(key) == end+common.HashLength
		isAccountDeletion := len(key) == end && change.Delete
		if !bytes.HasPrefix(key, types.KeyPrefixStorage) || (!isSlot && !isAccountDeletion) {
			continue
		}
		if _, ok := s.accounts[common.BytesToAddress(key[offset:end])]; ok {
			s.written[string(key)] = struct{}{}
		}
	}
	return nil
}

func (s *storageWriteTracker) accountDeleted(addr common.Address) bool {
	_, deleted := s.written[string(types.AddressStoragePrefix(addr))]
	return deleted
}

func (s *storageWriteTracker) keepsOverride(addr common.Address, slot common.Hash) bool {
	if _, ok := s.accounts[addr]; !ok || s.accountDeleted(addr) {
		return false
	}
	_, written := s.written[string(types.StateKey(addr, slot[:]))]
	return !written
}

type traceStorageParent struct {
	storetypes.MultiStore
	key   storetypes.StoreKey
	store storetypes.KVStore
}

func (s *traceStorageParent) CacheMultiStore() storetypes.CacheMultiStore {
	return cachemulti.NewFromParent(func(key storetypes.StoreKey) storetypes.CacheWrapper {
		if key == s.key {
			return s.store
		}
		return s.GetStore(key)
	})
}
