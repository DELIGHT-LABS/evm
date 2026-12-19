package statedb

import (
	"bytes"

	"github.com/ethereum/go-ethereum/common"

	"github.com/cosmos/evm/x/vm/store/snapshotmulti"
	"github.com/cosmos/evm/x/vm/types"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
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
	observed, ok := store.GetKVStore(key).(writeObserver)
	if !ok {
		return false
	}
	if !s.observesNativeWrites {
		observed.SetWriteObserver(func(key []byte) {
			s.noteNativeWrite(key)
			s.invalidateFlushedStorage(key)
		})
		s.observesNativeWrites = true
		for _, other := range s.keeper.KVStoreKeys() {
			if other == key {
				continue
			}
			var kv any
			if _, object := other.(*storetypes.ObjectStoreKey); object {
				kv = store.GetObjKVStore(other)
			} else {
				kv = store.GetKVStore(other)
			}
			if observer, ok := kv.(writeObserver); ok {
				observer.SetWriteObserver(s.noteNativeWrite)
			} else {
				s.nativeWrites = true
			}
		}
	}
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

type writeObserver interface {
	SetWriteObserver(func([]byte))
}

// A native write can change account synchronization inputs such as bank
// balances or vesting state. Keep the account fallback for this StateDB,
// including after reverts, so it doesn't depend on interpreting module keys.
func (s *StateDB) noteNativeWrite(_ []byte) {
	if !s.flushingStorage {
		s.nativeWrites = true
	}
}

func (s *StateDB) canFlushPendingAccounts() bool {
	if !s.observesNativeWrites || s.nativeWrites {
		return false
	}
	for addr := range s.journal.pendingAccounts {
		if obj := s.stateObjects[addr]; obj != nil && obj.selfDestructed {
			return false
		}
	}
	return true
}
