// Copyright 2016 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package statedb

import (
	"bytes"
	"maps"
	"math/big"
	"slices"
	"sort"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/cosmos/evm/x/vm/store/overrides"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// JournalEntry is a modification entry in the state change journal that can be
// Reverted on demand.
type JournalEntry interface {
	// Revert undoes the changes introduced by this journal entry.
	Revert(*StateDB)

	// Dirtied returns the Ethereum address modified by this journal entry.
	Dirtied() *common.Address
}

// journal contains the list of state modifications applied since the last state
// commit. These are tracked to be able to be reverted in the case of an execution
// exception or request for reversal.
type journal struct {
	entries           []journalRecord        // Current changes tracked by the journal
	dirties           map[common.Address]int // Dirty accounts and the number of changes
	pendingAccounts   map[common.Address]struct{}
	dirtyCodeAccounts map[common.Address]struct{}
}

type journalRecord struct {
	change            JournalEntry
	accountWasPending bool
}

// newJournal creates a new initialized journal.
func newJournal() *journal {
	return &journal{
		dirties: make(map[common.Address]int),
	}
}

func (j *journal) accountWrites() map[common.Address]overrides.Fields {
	writes := make(map[common.Address]overrides.Fields)
	for _, entry := range j.entries {
		switch change := entry.change.(type) {
		case codeChange:
			writes[*change.account] |= overrides.TrackCode
		case balanceChange:
			writes[*change.account] |= overrides.TrackBalance
		case nonceChange:
			writes[*change.account] |= overrides.TrackNonce
		}
	}
	return writes
}

// sortedDirties sort the dirty addresses for deterministic iteration
func (j *journal) sortedDirties() []common.Address {
	keys := make([]common.Address, 0, len(j.dirties))
	for k := range j.dirties {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return bytes.Compare(keys[i].Bytes(), keys[j].Bytes()) < 0
	})
	return keys
}

// append inserts a new modification entry to the end of the change journal.
func (j *journal) append(entry JournalEntry) {
	record := journalRecord{change: entry}
	if addr := entry.Dirtied(); addr != nil {
		j.dirties[*addr]++
		_, record.accountWasPending = j.pendingAccounts[*addr]
		j.markAccountPending(*addr)
	}
	if change, ok := entry.(codeChange); ok && change.account != nil {
		if j.dirtyCodeAccounts == nil {
			j.dirtyCodeAccounts = make(map[common.Address]struct{})
		}
		j.dirtyCodeAccounts[*change.account] = struct{}{}
	}
	j.entries = append(j.entries, record)
}

// invalidateAccount marks addr pending due to an observed native store write
// and records an undo entry so reverting past the write drops the hint.
func (j *journal) invalidateAccount(addr common.Address) {
	if _, pending := j.pendingAccounts[addr]; pending {
		return
	}
	j.markAccountPending(addr)
	j.append(accountInvalidationChange{account: addr})
}

func (j *journal) markAccountPending(addr common.Address) {
	if j.pendingAccounts == nil {
		j.pendingAccounts = make(map[common.Address]struct{})
	}
	j.pendingAccounts[addr] = struct{}{}
}

// consumePendingAccounts records only addresses written by a successful flush.
func (j *journal) consumePendingAccounts(flushed []common.Address) {
	var consumed []common.Address
	for _, addr := range flushed {
		if _, pending := j.pendingAccounts[addr]; pending {
			consumed = append(consumed, addr)
			delete(j.pendingAccounts, addr)
		}
	}
	if len(consumed) != 0 {
		j.append(accountFlushChange{accounts: consumed})
	}
}

func (j *journal) sortedPendingAccounts() []common.Address {
	return slices.SortedFunc(maps.Keys(j.pendingAccounts), common.Address.Cmp)
}

// Revert undoes a batch of journaled modifications along with any Reverted
// dirty handling too.
func (j *journal) Revert(statedb *StateDB, snapshot int) {
	for i := len(j.entries) - 1; i >= snapshot; i-- {
		// Undo the changes made by the operation
		record := j.entries[i]
		record.change.Revert(statedb)

		// Drop any dirty tracking induced by the change
		if addr := record.change.Dirtied(); addr != nil {
			if record.accountWasPending {
				j.markAccountPending(*addr)
			} else {
				delete(j.pendingAccounts, *addr)
			}
			if j.dirties[*addr]--; j.dirties[*addr] == 0 {
				delete(j.dirties, *addr)
			}
		}
	}
	j.entries = j.entries[:snapshot]
}

// length returns the current number of entries in the journal.
func (j *journal) length() int {
	return len(j.entries)
}

type (
	// Changes to the account trie.
	createObjectChange struct {
		account *common.Address
	}
	selfDestructChange struct {
		account *common.Address
	}

	// Changes to individual accounts.
	balanceChange struct {
		account *common.Address
		prev    *uint256.Int
	}
	nonceChange struct {
		account *common.Address
		prev    uint64
	}
	storageChange struct {
		account       *common.Address
		key, prevalue common.Hash
		wasPending    bool
	}
	accountFlushChange struct {
		accounts []common.Address
	}
	accountInvalidationChange struct {
		account common.Address
	}
	storageFlushChange struct {
		object  *stateObject
		pending map[common.Hash]struct{}
	}
	transientStorageChange struct {
		account       *common.Address
		key, prevalue common.Hash
	}
	codeChange struct {
		account            *common.Address
		prevcode, prevhash []byte
	}

	// Changes to other state values.
	refundChange struct {
		prev uint64
	}
	destroyedBalanceChange struct {
		prev *big.Int
	}
	addLogChange struct{}

	// Changes to the access list
	accessListAddAccountChange struct {
		address *common.Address
	}
	accessListAddSlotChange struct {
		address *common.Address
		slot    *common.Hash
	}
	precompileCallChange struct {
		snapshot                int
		prevEvents              sdk.Events
		prevProcessedEventCount int
	}
	createContractChange struct {
		account *common.Address
	}
)

var (
	_ JournalEntry = createContractChange{}
	_ JournalEntry = createObjectChange{}
	_ JournalEntry = selfDestructChange{}
	_ JournalEntry = balanceChange{}
	_ JournalEntry = nonceChange{}
	_ JournalEntry = storageChange{}
	_ JournalEntry = accountInvalidationChange{}
	_ JournalEntry = storageFlushChange{}
	_ JournalEntry = transientStorageChange{}
	_ JournalEntry = codeChange{}
	_ JournalEntry = refundChange{}
	_ JournalEntry = destroyedBalanceChange{}
	_ JournalEntry = addLogChange{}
	_ JournalEntry = accessListAddAccountChange{}
	_ JournalEntry = accessListAddSlotChange{}
	_ JournalEntry = precompileCallChange{}
)

func (ch createContractChange) Revert(s *StateDB) {
	s.getStateObject(*ch.account).newContract = false
}

func (ch createContractChange) Dirtied() *common.Address {
	return nil
}

func (pc precompileCallChange) Revert(s *StateDB) {
	// rollback multi store from cache ctx to the previous
	// state stored in the snapshot
	s.RevertMultiStore(pc.snapshot)

	// Restore events to the state before this precompile call
	s.cacheCtx.EventManager().OverrideEvents(pc.prevEvents)

	// Restore processed events counter
	s.processedEventsCount = pc.prevProcessedEventCount

	// NOTE: the precompile calls counter is deliberately NOT restored,
	// so reverted precompile calls still consume the call limit. Restoring
	// it would let a contract issue an unbounded number of reverting
	// precompile calls within a single transaction.
}

func (pc precompileCallChange) Dirtied() *common.Address {
	return nil
}

func (ch createObjectChange) Revert(s *StateDB) {
	delete(s.stateObjects, *ch.account)
}

func (ch createObjectChange) Dirtied() *common.Address {
	return ch.account
}

func (ch selfDestructChange) Revert(s *StateDB) {
	obj := s.getStateObject(*ch.account)
	if obj != nil {
		obj.selfDestructed = false
	}
}

func (ch selfDestructChange) Dirtied() *common.Address {
	return ch.account
}

func (ch balanceChange) Revert(s *StateDB) {
	s.getStateObject(*ch.account).setBalance(ch.prev)
}

func (ch balanceChange) Dirtied() *common.Address {
	return ch.account
}

func (ch nonceChange) Revert(s *StateDB) {
	s.getStateObject(*ch.account).setNonce(ch.prev)
}

func (ch nonceChange) Dirtied() *common.Address {
	return ch.account
}

func (ch codeChange) Revert(s *StateDB) {
	s.getStateObject(*ch.account).setCode(common.BytesToHash(ch.prevhash), ch.prevcode)
}

func (ch codeChange) Dirtied() *common.Address {
	return ch.account
}

func (ch storageChange) Revert(s *StateDB) {
	obj := s.getStateObject(*ch.account)
	obj.setState(ch.key, ch.prevalue)
	if ch.wasPending {
		obj.markStoragePending(ch.key)
	} else {
		delete(obj.pendingStorage, ch.key)
	}
}

func (ch storageChange) Dirtied() *common.Address {
	return ch.account
}

func (ch accountFlushChange) Revert(s *StateDB) {
	for _, addr := range ch.accounts {
		s.journal.markAccountPending(addr)
	}
}

func (ch accountFlushChange) Dirtied() *common.Address { return nil }

func (ch accountInvalidationChange) Revert(s *StateDB) {
	delete(s.journal.pendingAccounts, ch.account)
}

func (ch accountInvalidationChange) Dirtied() *common.Address { return nil }

func (ch storageFlushChange) Revert(s *StateDB) {
	obj := ch.object
	if s.stateObjects[obj.address] != obj {
		return
	}
	if obj.pendingStorage == nil {
		obj.pendingStorage = ch.pending
		return
	}
	maps.Copy(obj.pendingStorage, ch.pending)
}

func (ch storageFlushChange) Dirtied() *common.Address {
	return nil
}

func (ch transientStorageChange) Revert(s *StateDB) {
	s.setTransientState(*ch.account, ch.key, ch.prevalue)
}

func (ch transientStorageChange) Dirtied() *common.Address {
	return nil
}

func (ch refundChange) Revert(s *StateDB) {
	s.refund = ch.prev
}

func (ch refundChange) Dirtied() *common.Address {
	return nil
}

func (ch destroyedBalanceChange) Revert(s *StateDB) {
	s.destroyedBalance = ch.prev
}

func (ch destroyedBalanceChange) Dirtied() *common.Address {
	return nil
}

func (ch addLogChange) Revert(s *StateDB) {
	last := len(s.logs) - 1
	addr := s.logs[last].Address
	s.logs[last] = nil
	s.logs = s.logs[:last]

	// Journal entries unwind in reverse emission order for both slices.
	logs := s.logsByAddress[addr]
	last = len(logs) - 1
	logs[last] = nil
	if last == 0 {
		delete(s.logsByAddress, addr)
	} else {
		s.logsByAddress[addr] = logs[:last]
	}
}

func (ch addLogChange) Dirtied() *common.Address {
	return nil
}

func (ch accessListAddAccountChange) Revert(s *StateDB) {
	/*
		One important invariant here, is that whenever a (addr, slot) is added, if the
		addr is not already present, the add causes two journal entries:
		- one for the address,
		- one for the (address,slot)
		Therefore, when unrolling the change, we can always blindly delete the
		(addr) at this point, since no storage adds can remain when come upon
		a single (addr) change.
	*/
	s.accessList.DeleteAddress(*ch.address)
}

func (ch accessListAddAccountChange) Dirtied() *common.Address {
	return nil
}

func (ch accessListAddSlotChange) Revert(s *StateDB) {
	s.accessList.DeleteSlot(*ch.address, *ch.slot)
}

func (ch accessListAddSlotChange) Dirtied() *common.Address {
	return nil
}
