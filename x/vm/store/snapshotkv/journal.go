package snapshotkv

import (
	"slices"

	"github.com/cosmos/evm/x/vm/store/types"

	"github.com/cosmos/cosmos-sdk/store/v2/cachekv"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
)

// journalStore keeps the SDK's iterator and read semantics at a fixed cache
// depth. A bundle can take many snapshots, but each key needs only one undo
// record per snapshot that actually changes it.
type journalStore[V any] struct {
	*cachekv.GStore[V]
	parent       storetypes.GKVStore[V]
	isZero       func(V) bool
	valueLen     func(V) int
	dirty        map[string]int
	undo         []change[V]
	marks        []int
	observeWrite func([]byte)
}

type change[V any] struct {
	key   string
	value V
	depth int
}

// NewJournalStore creates a snapshot store over a private SDK cache.
func NewJournalStore[V any](parent storetypes.GKVStore[V], isZero func(V) bool, valueLen func(V) int) types.SnapshotKVStore {
	return &journalStore[V]{
		GStore: cachekv.NewGStore(parent, isZero, valueLen),
		parent: parent, isZero: isZero, valueLen: valueLen,
		dirty: make(map[string]int),
	}
}

func (s *journalStore[V]) CurrentStore() storetypes.CacheWrap { return s }

func (s *journalStore[V]) CacheWrap() storetypes.CacheWrap {
	// Child writes must pass through Set/Delete so they are reversible too.
	return cachekv.NewGStore[V](s, s.isZero, s.valueLen)
}

func (s *journalStore[V]) Snapshot() int {
	s.marks = append(s.marks, len(s.undo))
	return len(s.marks) - 1
}

func (s *journalStore[V]) remember(key []byte) {
	depth := len(s.marks) + 1 // zero denotes a key untouched by this bundle
	prev := s.dirty[string(key)]
	if prev == depth {
		return
	}
	keyString := string(key)
	if len(s.marks) != 0 {
		s.undo = append(s.undo, change[V]{key: keyString, value: s.Get(key), depth: prev})
	}
	s.dirty[keyString] = depth
}

// SetWriteObserver registers a callback for successful writes to this journal.
func (s *journalStore[V]) SetWriteObserver(observe func([]byte)) {
	s.observeWrite = observe
}

func (s *journalStore[V]) Set(key []byte, value V) {
	s.remember(key)
	s.GStore.Set(key, value)
	if s.observeWrite != nil {
		s.observeWrite(key)
	}
}

func (s *journalStore[V]) Delete(key []byte) {
	s.remember(key)
	s.GStore.Delete(key)
	if s.observeWrite != nil {
		s.observeWrite(key)
	}
}

func (s *journalStore[V]) RevertToSnapshot(target int) {
	mark := s.marks[target]
	for i := len(s.undo) - 1; i >= mark; i-- {
		ch := s.undo[i]
		if s.isZero(ch.value) {
			s.GStore.Delete([]byte(ch.key))
		} else {
			s.GStore.Set([]byte(ch.key), ch.value)
		}
		if ch.depth == 0 {
			delete(s.dirty, ch.key)
		} else {
			s.dirty[ch.key] = ch.depth
		}
	}
	clear(s.undo[mark:])
	s.undo = s.undo[:mark]
	s.marks = s.marks[:target]
}

// Write publishes only surviving keys. Writing the read cache itself would
// publish restored values for keys touched exclusively by reverted calls.
func (s *journalStore[V]) Write() {
	keys := make([]string, 0, len(s.dirty))
	for key := range s.dirty {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		k := []byte(key)
		if value := s.Get(k); s.isZero(value) {
			s.parent.Delete(k)
		} else {
			s.parent.Set(k, value)
		}
	}
	s.GStore = cachekv.NewGStore(s.parent, s.isZero, s.valueLen)
	clear(s.dirty)
	s.undo, s.marks = nil, nil
}

func (s *journalStore[V]) Commit() {
	s.Write()
	s.parent.(storetypes.CacheWrap).Write()
}
