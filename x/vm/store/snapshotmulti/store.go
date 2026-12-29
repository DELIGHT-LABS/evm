package snapshotmulti

import (
	"fmt"
	"sort"

	"github.com/cosmos/evm/x/vm/store/snapshotkv"
	"github.com/cosmos/evm/x/vm/store/types"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
)

type Store struct {
	stores    map[storetypes.StoreKey]types.SnapshotKVStore
	storeKeys []storetypes.StoreKey // ordered keys
	layers    []*cacheBoundary

	// A branch stays valid while its creation boundary and every ancestor
	// survive. New snapshots do not invalidate an existing branch.
	root               *Store
	parent             *Store
	parentBoundary     *cacheBoundary
	ancestorBoundaries []*cacheBoundary
	baseGuard          func()
}

type cacheBoundary struct {
	active bool
}

var _ types.SnapshotMultiStore = (*Store)(nil)

// NewStore creates a new Store objectwith CacheMultiStore and KVStoreKeys
func NewStore(cms storetypes.MultiStore, keys map[string]storetypes.StoreKey) *Store {
	s := &Store{
		stores:    make(map[storetypes.StoreKey]types.SnapshotKVStore),
		storeKeys: vmtypes.SortedKVStoreKeys(keys),
	}
	s.root = s
	if guarded, ok := cms.(interface{ SnapshotGuard() func() }); ok {
		s.baseGuard = guarded.SnapshotGuard()
	}

	for _, key := range s.storeKeys {
		if _, ok := key.(*storetypes.ObjectStoreKey); ok {
			store := cms.GetObjKVStore(key)
			s.stores[key] = snapshotkv.NewStore(store.(storetypes.CacheWrap))
		} else {
			store := cms.GetKVStore(key)
			s.stores[key] = snapshotkv.NewStore(store.(storetypes.CacheWrap))
		}
	}

	return s
}

// NewStore creates a new Store object with KVStores
func NewStoreWithKVStores(stores map[*storetypes.KVStoreKey]storetypes.CacheWrap) *Store {
	s := &Store{
		stores: make(map[storetypes.StoreKey]types.SnapshotKVStore),
	}
	s.root = s

	for key, store := range stores {
		s.stores[key] = snapshotkv.NewStore(store.(storetypes.CacheKVStore))
		s.storeKeys = append(s.storeKeys, key)
	}

	sort.Slice(s.storeKeys, func(i, j int) bool {
		return s.storeKeys[i].Name() < s.storeKeys[j].Name()
	})

	return s
}

// Snapshot pushes a new cached context to the stack,
// and returns the index of it.
func (s *Store) Snapshot() int {
	s.assertValid()
	for _, key := range s.storeKeys {
		s.stores[key].Snapshot()
	}
	s.layers = append(s.layers, &cacheBoundary{active: true})

	return len(s.layers) - 1
}

func (s *Store) activeBoundaries() []*cacheBoundary {
	var boundaries []*cacheBoundary
	for cur := s; cur != nil; cur = cur.parent {
		if len(cur.layers) != 0 {
			boundaries = append(boundaries, cur.layers[len(cur.layers)-1])
		}
	}
	return boundaries
}

// SnapshotGuard validates the lifetime of a KV handle created in the current
// layer. New snapshots leave it valid; reverting its creation layer expires it.
// The handle may follow newer current layers, but never a replacement for a
// reverted boundary with a reused numeric snapshot index.
func (s *Store) SnapshotGuard() func() {
	s.assertValid()
	pinned := s.activeBoundaries()
	return func() {
		s.assertValid()
		for _, boundary := range pinned {
			if !boundary.active {
				panic("snapshotmulti: stale snapshot KV handle")
			}
		}
	}
}

// RevertToSnapshot pops all the cached stores
// whose index is greator than or equal to target.
// The target should be snapshot index returned by `Snapshot`.
// This function panics if the index is out of bounds.
func (s *Store) RevertToSnapshot(target int) {
	s.assertValid()
	if target < 0 || target >= len(s.layers) {
		panic(fmt.Errorf("snapshot index %d out of bound [%d..%d)", target, 0, len(s.layers)))
	}
	for _, key := range s.storeKeys {
		s.stores[key].RevertToSnapshot(target)
	}
	for _, layer := range s.layers[target:] {
		layer.active = false
	}
	s.layers = s.layers[:target]
}

// GetStoreType returns the type of the store.
func (s *Store) GetStoreType() storetypes.StoreType {
	return storetypes.StoreTypeMulti
}

// Implements CacheWrapper.
func (s *Store) CacheWrap() storetypes.CacheWrap {
	return s.CacheMultiStore().(storetypes.CacheWrap)
}

// CacheMultiStore reserves a snapshot boundary and returns an independent SDK
// cache branch. Its writes stay private until Write merges them into the
// parent's current layer; discarding the branch does not change parent values.
// Branches are single-use and expire when their creation boundary is reverted
// or their parent is committed. Nested branches are written from the inside out.
func (s *Store) CacheMultiStore() storetypes.CacheMultiStore {
	s.Snapshot()
	child := &Store{
		stores:             make(map[storetypes.StoreKey]types.SnapshotKVStore, len(s.storeKeys)),
		storeKeys:          s.storeKeys,
		root:               s.root,
		parent:             s,
		parentBoundary:     s.layers[len(s.layers)-1],
		ancestorBoundaries: s.parent.activeBoundaries(),
	}
	for _, key := range s.storeKeys {
		k := key
		if _, ok := k.(*storetypes.ObjectStoreKey); ok {
			child.stores[k] = snapshotkv.NewStore(snapshotkv.NewObjCacheWithValidatedParent(
				s.root,
				func() storetypes.ObjKVStore {
					// Retained ObjKV caches can write without entering this multistore.
					child.assertValid()
					return s.currentObjKVStore(k)
				},
				func() storetypes.ObjKVStore {
					return s.currentObjKVStore(k)
				},
			))
		} else {
			child.stores[k] = snapshotkv.NewStore(snapshotkv.NewCacheWithValidatedParent(
				s.root,
				func() storetypes.KVStore {
					// Retained KV caches can write without entering this multistore.
					child.assertValid()
					return s.currentKVStore(k)
				},
				func() storetypes.KVStore {
					return s.currentKVStore(k)
				},
			))
		}
	}
	return child
}

func (s *Store) currentKVStore(key storetypes.StoreKey) storetypes.KVStore {
	return s.stores[key].CurrentStore().(storetypes.KVStore)
}

func (s *Store) currentObjKVStore(key storetypes.StoreKey) storetypes.ObjKVStore {
	return s.stores[key].CurrentStore().(storetypes.ObjKVStore)
}

// CacheMultiStoreWithVersion loads stores at a snapshot version.
//
// NOTE: CacheMultiStoreWithVersion is a compatibility no-op that returns the
// same store without isolating writes.
func (s *Store) CacheMultiStoreWithVersion(_ int64) (storetypes.CacheMultiStore, error) {
	s.assertValid()
	return s, nil
}

// GetStore returns an underlying Store by key.
func (s *Store) GetStore(key storetypes.StoreKey) storetypes.Store {
	s.assertValid()
	store := s.stores[key]
	if key == nil || store == nil {
		panic(fmt.Sprintf("kv store with key %v has not been registered in stores", key))
	}
	return store.CurrentStore().(storetypes.Store)
}

// GetKVStore returns an underlying KVStore by key.
func (s *Store) GetKVStore(key storetypes.StoreKey) storetypes.KVStore {
	s.assertValid()
	store := s.stores[key]
	if key == nil || store == nil {
		panic(fmt.Sprintf("kv store with key %v has not been registered in stores", key))
	}
	kvStore, ok := store.CurrentStore().(storetypes.KVStore)
	if !ok {
		panic(fmt.Sprintf("store with key %v is not KVStore", key))
	}
	return kvStore
}

func (s *Store) GetObjKVStore(key storetypes.StoreKey) storetypes.ObjKVStore {
	s.assertValid()
	store := s.stores[key]
	if key == nil || store == nil {
		panic(fmt.Sprintf("kv store with key %v has not been registered in stores", key))
	}
	objStore, ok := store.CurrentStore().(storetypes.ObjKVStore)
	if !ok {
		panic(fmt.Sprintf("store with key %v is not ObjKVStore", key))
	}
	return objStore
}

// LatestVersion returns the branch version of the store
func (s *Store) LatestVersion() int64 {
	return int64(len(s.layers))
}

// Write commits this store's caches only. For an SDK branch, its initial stores
// are private caches that merge into their immediate parent's current layer,
// not the outer transaction store. Root writes are final and clear the stack.
func (s *Store) Write() {
	// Validate every ancestor before writing any substore. Removed boundaries
	// and repeated handles must not silently write into another revision.
	s.assertValid()
	for _, key := range s.storeKeys {
		s.stores[key].Commit()
	}
	for _, layer := range s.layers {
		layer.active = false
	}
	s.layers = nil
	s.parentBoundary = nil
}

func (s *Store) assertValid() {
	cur := s
	for ; cur.parent != nil; cur = cur.parent {
		if cur.parentBoundary == nil || !cur.parentBoundary.active {
			panic("snapshotmulti: stale or already written cache branch")
		}
	}
	if cur.baseGuard != nil {
		cur.baseGuard()
	}
	for _, boundary := range s.ancestorBoundaries {
		if !boundary.active {
			panic("snapshotmulti: stale or already written cache branch")
		}
	}
}
