package statedb

import (
	"github.com/cosmos/evm/x/vm/store/snapshotkv"
	"github.com/cosmos/evm/x/vm/store/snapshotmulti"
	"github.com/cosmos/evm/x/vm/types"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
)

// Keep the lifetime check on returned KV and ObjKV handles as well as on the
// multistore: ordinary SDK caches can retain a substore parent and later write
// without calling the multistore again.
type nativeCacheStore = storetypes.CacheMultiStore

type cacheGKVStore[V any] interface {
	storetypes.GKVStore[V]
	Write()
}

type nativeCacheView struct {
	nativeCacheStore
	root bool
}

var (
	_ storetypes.CacheMultiStore = (*nativeCacheView)(nil)
	_ storetypes.CacheKVStore    = nativeCacheSubstore[[]byte]{}
	_ snapshotkv.CacheObjKVStore = nativeCacheSubstore[any]{}
	_ storetypes.CacheKVStore    = guardedCache[[]byte]{}
	_ snapshotkv.CacheObjKVStore = guardedCache[any]{}
)

func (s *nativeCacheView) GetKVStore(key storetypes.StoreKey) storetypes.KVStore {
	ms := s.nativeCacheStore.(*snapshotmulti.Store)
	_ = ms.GetKVStore(key)
	return nativeCacheSubstore[[]byte]{
		store:   ms,
		key:     key,
		root:    s.root,
		guard:   ms.SnapshotGuard(),
		resolve: resolveCacheKV,
		wrap:    wrapCacheKV,
	}
}

func (s *nativeCacheView) GetObjKVStore(key storetypes.StoreKey) storetypes.ObjKVStore {
	ms := s.nativeCacheStore.(*snapshotmulti.Store)
	_ = ms.GetObjKVStore(key)
	return nativeCacheSubstore[any]{
		store:   ms,
		key:     key,
		root:    s.root,
		guard:   ms.SnapshotGuard(),
		resolve: resolveCacheObjKV,
		wrap:    wrapCacheObjKV,
	}
}

func (s *nativeCacheView) GetStore(key storetypes.StoreKey) storetypes.Store {
	if _, ok := key.(*storetypes.ObjectStoreKey); ok {
		return s.GetObjKVStore(key)
	}
	return s.GetKVStore(key)
}

func (s *nativeCacheView) CacheMultiStore() storetypes.CacheMultiStore {
	return &nativeCacheView{nativeCacheStore: s.nativeCacheStore.CacheMultiStore()}
}

func (s *nativeCacheView) CacheMultiStoreWithVersion(version int64) (storetypes.CacheMultiStore, error) {
	child, err := s.nativeCacheStore.CacheMultiStoreWithVersion(version)
	if err != nil {
		return nil, err
	}
	return &nativeCacheView{
		nativeCacheStore: child,
		root:             s.root && child == s.nativeCacheStore,
	}, nil
}

func (s *nativeCacheView) CacheWrap() storetypes.CacheWrap {
	return s.CacheMultiStore().(storetypes.CacheWrap)
}

// SnapshotGuard forwards the underlying snapshotmulti lifetime guard so a
// nested StateDB root created over this branch inherits its enclosing lifetime.
func (s *nativeCacheView) SnapshotGuard() func() {
	return s.nativeCacheStore.(*snapshotmulti.Store).SnapshotGuard()
}

// Write commits a non-root native cache branch. Note that Cosmos SDK's
// Context.CacheContext write callback forwards child events to the parent
// EventManager before invoking Write; callers that recover from a stale Write
// panic must discard the parent context rather than continuing to commit it.
func (s *nativeCacheView) Write() {
	if s.root {
		panic(types.ErrNativeScopeOrder)
	}
	s.nativeCacheStore.Write()
}

func resolveCacheKV(ms *snapshotmulti.Store, key storetypes.StoreKey) cacheGKVStore[[]byte] {
	return ms.GetKVStore(key).(storetypes.CacheKVStore)
}

// resolveCacheObjKV resolves the active ObjKV layer. Both snapshotkv.NewObjCache*
// and cosmos-sdk/store/v2 cachekv.GStore[any] implement CacheObjKVStore.
func resolveCacheObjKV(ms *snapshotmulti.Store, key storetypes.StoreKey) cacheGKVStore[any] {
	store, ok := ms.GetObjKVStore(key).(snapshotkv.CacheObjKVStore)
	if !ok {
		panic("statedb: ObjKVStore does not implement CacheObjKVStore")
	}
	return store
}

func wrapCacheKV(parent func() storetypes.GKVStore[[]byte]) cacheGKVStore[[]byte] {
	return snapshotkv.NewCacheWithParent(parent)
}

func wrapCacheObjKV(parent func() storetypes.GKVStore[any]) cacheGKVStore[any] {
	return snapshotkv.NewObjCacheWithParent(parent)
}

type nativeCacheSubstore[V any] struct {
	store   *snapshotmulti.Store
	key     storetypes.StoreKey
	root    bool
	guard   func()
	resolve func(*snapshotmulti.Store, storetypes.StoreKey) cacheGKVStore[V]
	wrap    func(func() storetypes.GKVStore[V]) cacheGKVStore[V]
}

// Resolve the layer on every access. A handle (or an SDK cache wrapping it)
// retained across a new native checkpoint must not write into the old layer.
func (s nativeCacheSubstore[V]) current() cacheGKVStore[V] {
	s.guard()
	return s.resolve(s.store, s.key)
}

func (s nativeCacheSubstore[V]) GetStoreType() storetypes.StoreType {
	return s.current().GetStoreType()
}

func (s nativeCacheSubstore[V]) Get(key []byte) V {
	return s.current().Get(key)
}

func (s nativeCacheSubstore[V]) Has(key []byte) bool {
	return s.current().Has(key)
}

func (s nativeCacheSubstore[V]) Set(key []byte, value V) {
	s.current().Set(key, value)
}

func (s nativeCacheSubstore[V]) Delete(key []byte) {
	s.current().Delete(key)
}

func (s nativeCacheSubstore[V]) Write() {
	s.guard()
	if s.root {
		panic(types.ErrNativeScopeOrder)
	}
	s.current().Write()
}

func (s nativeCacheSubstore[V]) Iterator(start, end []byte) storetypes.GIterator[V] {
	return s.current().Iterator(start, end)
}

func (s nativeCacheSubstore[V]) ReverseIterator(start, end []byte) storetypes.GIterator[V] {
	return s.current().ReverseIterator(start, end)
}

func (s nativeCacheSubstore[V]) CacheWrap() storetypes.CacheWrap {
	s.guard()
	guard := s.store.SnapshotGuard()
	// Value receiver copy: rebind only the closure's guard without mutating the caller's handle.
	s.guard = guard
	return guardedCache[V]{
		cache: s.wrap(func() storetypes.GKVStore[V] {
			return s.current()
		}),
		store: s.store,
		guard: guard,
	}
}

type guardedCache[V any] struct {
	cache cacheGKVStore[V]
	store *snapshotmulti.Store
	guard func()
}

func (g guardedCache[V]) GetStoreType() storetypes.StoreType {
	g.guard()
	return g.cache.GetStoreType()
}

func (g guardedCache[V]) Get(key []byte) V {
	g.guard()
	return g.cache.Get(key)
}

func (g guardedCache[V]) Has(key []byte) bool {
	g.guard()
	return g.cache.Has(key)
}

func (g guardedCache[V]) Set(key []byte, value V) {
	g.guard()
	g.cache.Set(key, value)
}

func (g guardedCache[V]) Delete(key []byte) {
	g.guard()
	g.cache.Delete(key)
}

func (g guardedCache[V]) Write() {
	g.guard()
	g.cache.Write()
}

func (g guardedCache[V]) Iterator(start, end []byte) storetypes.GIterator[V] {
	g.guard()
	return g.cache.Iterator(start, end)
}

func (g guardedCache[V]) ReverseIterator(start, end []byte) storetypes.GIterator[V] {
	g.guard()
	return g.cache.ReverseIterator(start, end)
}

func (g guardedCache[V]) CacheWrap() storetypes.CacheWrap {
	g.guard()
	childGuard := g.store.SnapshotGuard()
	return guardedCache[V]{
		cache: g.cache.CacheWrap().(cacheGKVStore[V]),
		store: g.store,
		guard: childGuard,
	}
}
