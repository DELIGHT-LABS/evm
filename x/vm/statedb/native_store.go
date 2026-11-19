package statedb

import (
	"io"

	"github.com/cosmos/evm/x/vm/store/snapshotkv"
	"github.com/cosmos/evm/x/vm/store/snapshotmulti"
	"github.com/cosmos/evm/x/vm/types"

	"cosmossdk.io/store/tracekv"
	storetypes "cosmossdk.io/store/types"
)

// Keep the lifetime check on returned KV handles as well as on the multistore:
// ordinary SDK caches can retain a KV parent and later write without calling
// the multistore again.
type nativeCacheStore = storetypes.CacheMultiStore

type nativeCacheView struct {
	nativeCacheStore
	root bool
}

func (s *nativeCacheView) GetKVStore(key storetypes.StoreKey) storetypes.KVStore {
	return nativeCacheKV{
		store: s.nativeCacheStore.(*snapshotmulti.Store),
		key:   key,
		root:  s.root,
		guard: s.nativeCacheStore.(*snapshotmulti.Store).SnapshotGuard(),
	}
}

func (s *nativeCacheView) GetStore(key storetypes.StoreKey) storetypes.Store {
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

func (s *nativeCacheView) CacheWrapWithTrace(io.Writer, storetypes.TraceContext) storetypes.CacheWrap {
	return s.CacheWrap()
}

func (s *nativeCacheView) Write() {
	if s.root {
		panic(types.ErrNativeScopeOrder)
	}
	s.nativeCacheStore.Write()
}

type nativeCacheKV struct {
	store *snapshotmulti.Store
	key   storetypes.StoreKey
	root  bool
	guard func()
}

// Resolve the layer on every access. A handle (or an SDK cache wrapping it)
// retained across a new native checkpoint must not write into the old layer.
func (s nativeCacheKV) current() storetypes.CacheKVStore {
	s.guard()
	return s.store.GetKVStore(s.key).(storetypes.CacheKVStore)
}

func (s nativeCacheKV) GetStoreType() storetypes.StoreType {
	return s.current().GetStoreType()
}

func (s nativeCacheKV) Get(key []byte) []byte {
	return s.current().Get(key)
}

func (s nativeCacheKV) Has(key []byte) bool {
	return s.current().Has(key)
}

func (s nativeCacheKV) Set(key, value []byte) {
	s.current().Set(key, value)
}

func (s nativeCacheKV) Delete(key []byte) {
	s.current().Delete(key)
}

func (s nativeCacheKV) Write() {
	s.guard()
	if s.root {
		panic(types.ErrNativeScopeOrder)
	}
	s.current().Write()
}

func (s nativeCacheKV) Iterator(start, end []byte) storetypes.Iterator {
	return s.current().Iterator(start, end)
}

func (s nativeCacheKV) ReverseIterator(start, end []byte) storetypes.Iterator {
	return s.current().ReverseIterator(start, end)
}

func (s nativeCacheKV) CacheWrap() storetypes.CacheWrap {
	s.guard()
	s.guard = s.store.SnapshotGuard()
	return snapshotkv.NewCacheWithParent(func() storetypes.KVStore {
		return s.current()
	})
}

func (s nativeCacheKV) CacheWrapWithTrace(w io.Writer, tc storetypes.TraceContext) storetypes.CacheWrap {
	s.guard()
	s.guard = s.store.SnapshotGuard()
	return snapshotkv.NewCacheWithParent(func() storetypes.KVStore {
		return tracekv.NewStore(s.current(), w, tc)
	})
}
