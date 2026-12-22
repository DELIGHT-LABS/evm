package statedb

import (
	"bytes"

	"github.com/ethereum/go-ethereum/common"

	"github.com/cosmos/evm/x/vm/store/overrides"
	"github.com/cosmos/evm/x/vm/store/snapshotmulti"
	"github.com/cosmos/evm/x/vm/types"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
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
			if !s.invalidateFlushedStorage(key) {
				s.noteNativeWrite(key)
			}
		})
		s.observesNativeWrites = true
		for _, other := range s.keeper.KVStoreKeys() {
			if other == key {
				continue
			}
			if _, object := other.(*storetypes.ObjectStoreKey); object {
				continue
			}
			switch other.Name() {
			case authtypes.StoreKey:
				if observer, ok := store.GetKVStore(other).(writeObserver); ok {
					observer.SetWriteObserver(func(k []byte) {
						if bytes.HasPrefix(k, authtypes.AddressStoreKeyPrefix.Bytes()) {
							s.noteNativeWrite(k)
						}
					})
				} else {
					s.nativeWrites = true
				}
			case banktypes.StoreKey:
				if observer, ok := store.GetKVStore(other).(writeObserver); ok {
					observer.SetWriteObserver(func(k []byte) {
						if _, ok, err := overrides.BalanceKeyAddress(k); ok || err != nil {
							s.noteNativeWrite(k)
						}
					})
				} else {
					s.nativeWrites = true
				}
			}
		}
	}
	return true
}

func (s *StateDB) invalidateFlushedStorage(key []byte) bool {
	key, ok := bytes.CutPrefix(key, types.KeyPrefixStorage)
	if !ok || len(key) != common.AddressLength+common.HashLength {
		return false
	}
	if s.flushingStorage {
		return true
	}
	addr := common.Address(key[:common.AddressLength])
	obj := s.stateObjects[addr]
	if obj == nil {
		return true
	}
	slot := common.Hash(key[common.AddressLength:])
	if _, dirty := obj.dirtyStorage[slot]; dirty {
		obj.markStoragePending(slot)
		s.journal.markAccountPending(addr)
	}
	return true
}

type writeObserver interface {
	SetWriteObserver(func([]byte))
}

// An account-affecting native write (non-storage EVM keys, auth account keys,
// or EVM bank balance keys) can change account synchronization inputs. Keep the
// account fallback for this StateDB, including after reverts.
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
