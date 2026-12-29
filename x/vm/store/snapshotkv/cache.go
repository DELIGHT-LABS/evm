package snapshotkv

import (
	"slices"
	"sync"

	"github.com/cosmos/cosmos-sdk/store/v2/cachekv"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
)

// CacheObjKVStore extends storetypes.ObjKVStore with cache Write semantics.
type CacheObjKVStore interface {
	storetypes.ObjKVStore
	Write()
}

// cacheStore keeps only explicit Set/Delete operations. Untouched keys are read
// from the parent on every access, including keys previously observed as absent.
type cacheStore[V any] struct {
	mu               sync.Mutex
	parent           func() storetypes.GKVStore[V]
	uncheckedParent  func() storetypes.GKVStore[V]
	validationDomain any
	fixedParent      storetypes.GKVStore[V]
	fixedParentCache *cacheStore[V]
	parentGen        uint64
	writes           map[string]V // A present zero value (isZero) is a deletion.
	isZero           func(V) bool
	valueLen         func(V) int
	generation       uint64
	fixed            bool
	invalidated      bool
	iteration        *cachekv.GStore[V]
}

var (
	_ storetypes.CacheKVStore = (*cacheStore[[]byte])(nil)
	_ CacheObjKVStore         = (*cacheStore[any])(nil)
)

// NewCache creates a private write-back cache above a fixed parent KV view.
// Write merges only this cache's changes; it never calls parent.Write.
func NewCache(parent storetypes.KVStore) storetypes.CacheKVStore {
	return newCache(parent, storetypes.BytesIsZero, storetypes.BytesValueLen)
}

// NewCacheWithParent resolves the parent on fallback reads, iteration and Write.
// The resolver must validate its owner's lifetime and return the immediate
// parent's current layer, not this cache or a global active native scope.
// Local Set/Delete remain private; Write resolves the parent even when empty.
func NewCacheWithParent(parent func() storetypes.KVStore) storetypes.CacheKVStore {
	return newCacheWithParent(nil, parent, nil, storetypes.BytesIsZero, storetypes.BytesValueLen)
}

// NewCacheWithValidatedParent is like NewCacheWithParent, but also supplies a
// comparable validation domain token and an unchecked parent resolver used
// during Get fallback after the caller has already validated the same domain
// once, keeping nested branch lookups within a tree O(depth).
func NewCacheWithValidatedParent(domain any, parent, uncheckedParent func() storetypes.KVStore) storetypes.CacheKVStore {
	return newCacheWithParent(domain, parent, uncheckedParent, storetypes.BytesIsZero, storetypes.BytesValueLen)
}

// NewObjCache creates a private write-back cache above a fixed parent ObjKV view.
// Write merges only this cache's changes; it never calls parent.Write.
func NewObjCache(parent storetypes.ObjKVStore) CacheObjKVStore {
	return newCache(parent, storetypes.AnyIsZero, storetypes.AnyValueLen[any])
}

// NewObjCacheWithParent resolves the parent ObjKVStore on fallback reads,
// iteration, and Write.
func NewObjCacheWithParent(parent func() storetypes.ObjKVStore) CacheObjKVStore {
	return newCacheWithParent(nil, parent, nil, storetypes.AnyIsZero, storetypes.AnyValueLen[any])
}

// NewObjCacheWithValidatedParent is the ObjKVStore counterpart of
// NewCacheWithValidatedParent.
func NewObjCacheWithValidatedParent(domain any, parent, uncheckedParent func() storetypes.ObjKVStore) CacheObjKVStore {
	return newCacheWithParent(domain, parent, uncheckedParent, storetypes.AnyIsZero, storetypes.AnyValueLen[any])
}

func newCache[V any](
	parent storetypes.GKVStore[V],
	isZero func(V) bool,
	valueLen func(V) int,
) *cacheStore[V] {
	s := &cacheStore[V]{
		parent:      func() storetypes.GKVStore[V] { return parent },
		fixedParent: parent,
		writes:      make(map[string]V),
		isZero:      isZero,
		valueLen:    valueLen,
		fixed:       true,
	}
	if cache, ok := parent.(*cacheStore[V]); ok {
		cache.mu.Lock()
		s.parentGen = cache.generation
		cache.mu.Unlock()
		s.fixedParentCache = cache
		s.parent = cache.childParent()
	}
	return s
}

func newCacheWithParent[V any](
	domain any,
	parent func() storetypes.GKVStore[V],
	uncheckedParent func() storetypes.GKVStore[V],
	isZero func(V) bool,
	valueLen func(V) int,
) *cacheStore[V] {
	return &cacheStore[V]{
		parent:           parent,
		uncheckedParent:  uncheckedParent,
		validationDomain: domain,
		writes:           make(map[string]V),
		isZero:           isZero,
		valueLen:         valueLen,
	}
}

func (s *cacheStore[V]) invalidate() {
	s.mu.Lock()
	s.invalidated = true
	s.writes = nil
	s.iteration = nil
	s.generation++
	s.mu.Unlock()
}

func (s *cacheStore[V]) GetStoreType() storetypes.StoreType {
	s.mu.Lock()
	invalidated := s.invalidated
	s.mu.Unlock()
	if invalidated {
		panic("snapshotkv: stale cache wrap")
	}
	return s.parent().GetStoreType()
}

func (s *cacheStore[V]) Get(key []byte) V {
	storetypes.AssertValidKey(key)
	s.mu.Lock()
	if s.invalidated {
		s.mu.Unlock()
		panic("snapshotkv: stale cache wrap")
	}
	if value, ok := s.writes[string(key)]; ok {
		s.mu.Unlock()
		return value
	}
	s.mu.Unlock()
	parent := s.parent()
	var validatedDomain any
	if s.uncheckedParent != nil {
		validatedDomain = s.validationDomain
	}
	return getValidated(parent, key, validatedDomain)
}

// getValidated walks down the parent chain in O(depth), verifying each fixed
// parent's generation directly and using uncheckedParent only within the same
// already-validated domain while invoking parent() when crossing into another
// domain or an arbitrary dynamic resolver.
// Local writes hits check cache.invalidated and defer parent generation
// validation to fallback misses, matching cache.Get fast-path semantics.
func getValidated[V any](store storetypes.GKVStore[V], key []byte, validatedDomain any) V {
	for {
		cache, ok := store.(*cacheStore[V])
		if !ok {
			return store.Get(key)
		}
		cache.mu.Lock()
		if cache.invalidated {
			cache.mu.Unlock()
			panic("snapshotkv: stale cache wrap")
		}
		if value, found := cache.writes[string(key)]; found {
			cache.mu.Unlock()
			return value
		}
		cache.mu.Unlock()
		if cache.fixed {
			if cache.fixedParentCache != nil {
				cache.fixedParentCache.mu.Lock()
				stale := cache.fixedParentCache.invalidated || cache.parentGen != cache.fixedParentCache.generation
				cache.fixedParentCache.mu.Unlock()
				if stale {
					panic("snapshotkv: stale cache wrap")
				}
			}
			store = cache.fixedParent
			continue
		}
		if validatedDomain != nil && cache.uncheckedParent != nil && cache.validationDomain == validatedDomain {
			store = cache.uncheckedParent()
			continue
		}
		store = cache.parent()
		if cache.uncheckedParent != nil {
			validatedDomain = cache.validationDomain
		} else {
			validatedDomain = nil
		}
	}
}

func (s *cacheStore[V]) Has(key []byte) bool {
	return !s.isZero(s.Get(key))
}

func (s *cacheStore[V]) Set(key []byte, value V) {
	storetypes.AssertValidKey(key)
	storetypes.AssertValidValueGeneric(value, s.isZero, s.valueLen)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.invalidated {
		panic("snapshotkv: stale cache wrap")
	}
	s.writes[string(key)] = value
	if s.iteration != nil {
		s.iteration.Set(key, value)
	}
}

func (s *cacheStore[V]) Delete(key []byte) {
	storetypes.AssertValidKey(key)
	var zero V
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.invalidated {
		panic("snapshotkv: stale cache wrap")
	}
	s.writes[string(key)] = zero
	if s.iteration != nil {
		s.iteration.Delete(key)
	}
}

func (s *cacheStore[V]) Write() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.invalidated {
		panic("snapshotkv: stale cache wrap")
	}
	parent := s.parent()
	keys := make([]string, 0, len(s.writes))
	for key := range s.writes {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		if value := s.writes[key]; !s.isZero(value) {
			parent.Set([]byte(key), value)
		} else {
			parent.Delete([]byte(key))
		}
	}
	clear(s.writes)
	s.iteration = nil
	s.generation++
}

func (s *cacheStore[V]) Iterator(start, end []byte) storetypes.GIterator[V] {
	return s.iterator(start, end, false)
}

func (s *cacheStore[V]) ReverseIterator(start, end []byte) storetypes.GIterator[V] {
	return s.iterator(start, end, true)
}

func (s *cacheStore[V]) iterator(start, end []byte, reverse bool) storetypes.GIterator[V] {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.invalidated {
		panic("snapshotkv: stale cache wrap")
	}
	parent := s.parent()
	// The SDK merge view receives writes only: never Get/Has or Write.
	// A fixed parent permits reusing its sorted delta, but a live resolver may
	// select another layer, so its merge view must be rebuilt on every call.
	view := s.iteration
	if view == nil {
		view = cachekv.NewGStore(parent, s.isZero, s.valueLen)
		for key, value := range s.writes {
			if !s.isZero(value) {
				view.Set([]byte(key), value)
			} else {
				view.Delete([]byte(key))
			}
		}
		if s.fixed {
			s.iteration = view
		}
	}
	if reverse {
		return view.ReverseIterator(start, end)
	}
	return view.Iterator(start, end)
}

func (s *cacheStore[V]) CacheWrap() storetypes.CacheWrap {
	return newCache(s, s.isZero, s.valueLen)
}

func (s *cacheStore[V]) childParent() func() storetypes.GKVStore[V] {
	s.mu.Lock()
	generation := s.generation
	s.mu.Unlock()
	return func() storetypes.GKVStore[V] {
		s.mu.Lock()
		stale := s.invalidated || generation != s.generation
		s.mu.Unlock()
		if stale {
			panic("snapshotkv: stale cache wrap")
		}
		s.parent()
		return s
	}
}
