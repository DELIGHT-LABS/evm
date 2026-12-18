package statedb

import (
	"bytes"

	"github.com/ethereum/go-ethereum/common"

	"github.com/cosmos/evm/x/vm/store/snapshotmulti"
	"github.com/cosmos/evm/x/vm/types"
)

// Incremental writes require a store that observes native writes, including
// writes published by child caches. Other stores keep the full flush.
func (s *StateDB) observeNativeStorageWrites() bool {
	store, ok := s.snapshotter.(*snapshotmulti.Store)
	if !ok {
		return false
	}
	key := s.keeper.KVStoreKeys()[types.StoreKey]
	if key == nil {
		return false
	}
	observed, ok := store.GetKVStore(key).(interface{ SetWriteObserver(func([]byte)) })
	if !ok {
		return false
	}
	observed.SetWriteObserver(s.invalidateFlushedStorage)
	return true
}

func (s *StateDB) invalidateFlushedStorage(key []byte) {
	if s.flushingStorage {
		return
	}
	key, ok := bytes.CutPrefix(key, types.KeyPrefixStorage)
	if !ok || len(key) != common.AddressLength+common.HashLength {
		return
	}
	obj := s.stateObjects[common.Address(key[:common.AddressLength])]
	if obj == nil {
		return
	}
	slot := common.Hash(key[common.AddressLength:])
	if _, dirty := obj.dirtyStorage[slot]; dirty {
		obj.markStoragePending(slot)
	}
}
