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
			if s.invalidateFlushedStorage(key) || s.invalidateFlushedEVMKey(key) {
				return
			}
			s.noteNativeWrite(key)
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
						raw, ok := bytes.CutPrefix(k, authtypes.AddressStoreKeyPrefix.Bytes())
						if !ok {
							return
						}
						if len(raw) == 0 {
							s.noteNativeWrite(k)
							return
						}
						if len(raw) == common.AddressLength {
							s.invalidateFlushedAccount(common.BytesToAddress(raw))
						}
					})
				} else {
					s.nativeWrites = true
				}
			case banktypes.StoreKey:
				if observer, ok := store.GetKVStore(other).(writeObserver); ok {
					observer.SetWriteObserver(func(k []byte) {
						addr, ok, err := overrides.BalanceKeyAddress(k)
						if err != nil {
							s.noteNativeWrite(k)
							return
						}
						if ok {
							s.invalidateFlushedAccount(addr)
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
	if s.journal.dirties[addr] == 0 {
		return true
	}
	obj := s.stateObjects[addr]
	if obj == nil {
		return true
	}
	slot := common.Hash(key[common.AddressLength:])
	if _, dirty := obj.dirtyStorage[slot]; dirty {
		obj.markStoragePending(slot)
		s.journal.invalidateAccount(addr)
	}
	return true
}

func (s *StateDB) invalidateFlushedEVMKey(key []byte) bool {
	if raw, ok := bytes.CutPrefix(key, types.KeyPrefixCodeHash); ok && len(raw) == common.AddressLength {
		s.invalidateFlushedAccount(common.BytesToAddress(raw))
		return true
	}
	if raw, ok := bytes.CutPrefix(key, types.KeyPrefixCode); ok && len(raw) == common.HashLength {
		s.invalidateFlushedCode(raw)
		return true
	}
	return false
}

func (s *StateDB) invalidateFlushedAccount(addr common.Address) {
	if s.flushingStorage || s.journal.dirties[addr] == 0 {
		return
	}
	if s.stateObjects[addr] == nil {
		return
	}
	s.journal.invalidateAccount(addr)
}

func (s *StateDB) invalidateFlushedCode(codeHash []byte) {
	if s.flushingStorage || bytes.Equal(codeHash, types.EmptyCodeHash) {
		return
	}
	for addr := range s.journal.dirtyCodeAccounts {
		if s.journal.dirties[addr] == 0 {
			continue
		}
		obj := s.stateObjects[addr]
		if obj != nil && obj.code != nil && obj.dirtyCode && len(obj.code) > 0 && bytes.Equal(obj.CodeHash(), codeHash) {
			s.journal.invalidateAccount(addr)
		}
	}
}

type writeObserver interface {
	SetWriteObserver(func([]byte))
}

// Conservative fallback for unrecognized or malformed account-affecting keys
// (e.g., unknown EVM keys or malformed auth/bank keys). Keep the full account
// fallback for this StateDB, including after reverts.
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
