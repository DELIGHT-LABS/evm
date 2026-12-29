package snapshotkv_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/evm/x/vm/store/snapshotkv"

	"github.com/cosmos/cosmos-sdk/store/v2/cachekv"
	"github.com/cosmos/cosmos-sdk/store/v2/dbadapter"
	"github.com/cosmos/cosmos-sdk/store/v2/transient"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
)

func newCacheParent() *cachekv.Store {
	return cachekv.NewStore(dbadapter.Store{DB: dbm.NewMemDB()})
}

func newObjCacheParent() storetypes.ObjKVStore {
	return cachekv.NewGStore(transient.NewObjStore(), storetypes.AnyIsZero, storetypes.AnyValueLen[any])
}

func TestCacheReadsParentAfterRead(t *testing.T) {
	for _, mode := range []string{"direct", "wrap", "nested"} {
		t.Run(mode, func(t *testing.T) {
			// Given existing and absent keys already observed through the cache.
			parent := newCacheParent()
			parent.Set([]byte("changed"), []byte("40"))
			parent.Set([]byte("deleted"), []byte("40"))
			cache := snapshotkv.NewCache(parent)
			switch mode {
			case "wrap":
				cache = cache.CacheWrap().(storetypes.CacheKVStore)
			case "nested":
				cache = cache.CacheWrap().CacheWrap().(storetypes.CacheKVStore)
			}
			require.Equal(t, []byte("40"), cache.Get([]byte("changed")))
			require.True(t, cache.Has([]byte("deleted")))
			require.False(t, cache.Has([]byte("inserted")))

			// When the parent changes after those reads.
			parent.Set([]byte("changed"), []byte("20"))
			parent.Delete([]byte("deleted"))
			parent.Set([]byte("inserted"), []byte("20"))

			// Then no clean value or absence masks the parent.
			require.Equal(t, []byte("20"), cache.Get([]byte("changed")))
			require.False(t, cache.Has([]byte("deleted")))
			require.Equal(t, []byte("20"), cache.Get([]byte("inserted")))
		})
	}
}

func TestObjCacheReadsParentAfterReadAndExpiry(t *testing.T) {
	parent := newObjCacheParent()
	parent.Set([]byte("changed"), "v1")
	parent.Set([]byte("deleted"), 42)
	cache := snapshotkv.NewObjCache(parent)
	wrapped := cache.CacheWrap().(snapshotkv.CacheObjKVStore)

	require.Equal(t, "v1", wrapped.Get([]byte("changed")))
	require.True(t, wrapped.Has([]byte("deleted")))
	require.False(t, wrapped.Has([]byte("inserted")))

	parent.Set([]byte("changed"), "v2")
	parent.Delete([]byte("deleted"))
	parent.Set([]byte("inserted"), 99)

	require.Equal(t, "v2", wrapped.Get([]byte("changed")))
	require.False(t, wrapped.Has([]byte("deleted")))
	require.Equal(t, 99, wrapped.Get([]byte("inserted")))

	wrapped.Set([]byte("local"), "hello")
	require.Nil(t, parent.Get([]byte("local")))
	wrapped.Write()
	require.Equal(t, "hello", cache.Get([]byte("local")))
	require.Nil(t, parent.Get([]byte("local")))

	child := cache.CacheWrap().(snapshotkv.CacheObjKVStore)
	cache.Write()
	require.Equal(t, "hello", parent.Get([]byte("local")))

	child.Set([]byte("stale"), "bad")
	require.Panics(t, child.Write)
	require.Nil(t, parent.Get([]byte("stale")))
}

func TestCacheEmptySliceDistinctFromDelete(t *testing.T) {
	parent := newCacheParent()
	parent.Set([]byte("k"), []byte("old"))
	cache := snapshotkv.NewCache(parent)

	require.Panics(t, func() { cache.Set([]byte("nil"), nil) })
	require.Panics(t, func() { snapshotkv.NewObjCache(newObjCacheParent()).Set([]byte("nil"), nil) })

	cache.Set([]byte("k"), []byte{})
	require.True(t, cache.Has([]byte("k")))
	require.Equal(t, []byte{}, cache.Get([]byte("k")))

	iter := cache.Iterator(nil, nil)
	require.True(t, iter.Valid())
	require.Equal(t, []byte("k"), iter.Key())
	require.Equal(t, []byte{}, iter.Value())
	require.NoError(t, iter.Close())

	cache.Write()
	require.True(t, parent.Has([]byte("k")))
	require.Equal(t, []byte{}, parent.Get([]byte("k")))
}

func TestCachePreservesExplicitWriteIntent(t *testing.T) {
	parent := newCacheParent()
	parent.Set([]byte("same"), []byte("40"))
	cache := snapshotkv.NewCache(parent)
	cache.Set([]byte("same"), []byte("40"))
	cache.Delete([]byte("missing"))

	parent.Set([]byte("same"), []byte("20"))
	parent.Set([]byte("missing"), []byte("20"))

	require.Equal(t, []byte("40"), cache.Get([]byte("same")))
	require.False(t, cache.Has([]byte("missing")))
	require.Equal(t, []byte("20"), parent.Get([]byte("same")))
	cache.Write()
	require.Equal(t, []byte("40"), parent.Get([]byte("same")))
	require.False(t, parent.Has([]byte("missing")))
	parent.Set([]byte("same"), []byte("10"))
	require.Equal(t, []byte("10"), cache.Get([]byte("same")), "Write must clear the local delta")
}

func TestCacheResolvesParentAtWrite(t *testing.T) {
	first, second := newCacheParent(), newCacheParent()
	first.Set([]byte("key"), []byte("40"))
	second.Set([]byte("key"), []byte("20"))
	current := storetypes.KVStore(first)
	cache := snapshotkv.NewCacheWithParent(func() storetypes.KVStore { return current })
	require.Equal(t, []byte("40"), cache.Get([]byte("key")))
	cache.Set([]byte("private"), []byte("value"))

	current = second

	require.Equal(t, []byte("20"), cache.Get([]byte("key")))
	cache.Write()
	require.Nil(t, first.Get([]byte("private")))
	require.Equal(t, []byte("value"), second.Get([]byte("private")))
}

func TestCacheRejectsExpiredWrite(t *testing.T) {
	for _, dirty := range []bool{false, true} {
		t.Run(fmt.Sprintf("dirty=%t", dirty), func(t *testing.T) {
			parent := newCacheParent()
			open := true
			cache := snapshotkv.NewCacheWithParent(func() storetypes.KVStore {
				if !open {
					panic("closed parent")
				}
				return parent
			})
			open = false
			if dirty {
				cache.Set([]byte("private"), []byte("value"))
			}

			require.Panics(t, cache.Write)
			require.Nil(t, parent.Get([]byte("private")))
		})
	}
}

func TestCacheWrapExpiresAfterParentWrite(t *testing.T) {
	for _, mode := range []string{"constructor", "wrap"} {
		t.Run(mode, func(t *testing.T) {
			base := newCacheParent()
			parent := snapshotkv.NewCache(base)
			child := parent.CacheWrap()
			if mode == "constructor" {
				child = snapshotkv.NewCache(parent)
			}
			parent.Write()
			child.(storetypes.KVStore).Set([]byte("stale"), []byte("value"))

			require.Panics(t, child.Write)
			require.Nil(t, base.Get([]byte("stale")))
		})
	}
}

func TestCacheWrapIteratorsFollowParent(t *testing.T) {
	for _, nested := range []bool{false, true} {
		t.Run(fmt.Sprintf("nested=%t", nested), func(t *testing.T) {
			parent := newCacheParent()
			parent.Set([]byte("changed"), []byte("40"))
			parent.Set([]byte("deleted"), []byte("40"))
			parent.Set([]byte("local"), []byte("40"))
			cache := snapshotkv.NewCache(parent).CacheWrap().(storetypes.CacheKVStore)
			if nested {
				cache = cache.CacheWrap().(storetypes.CacheKVStore)
			}
			require.Equal(t, []byte("40"), cache.Get([]byte("changed")))
			require.True(t, cache.Has([]byte("deleted")))
			require.False(t, cache.Has([]byte("inserted")))
			cache.Set([]byte("local"), []byte("40"))
			cache.Delete([]byte("missing"))

			for _, changed := range []bool{false, true} {
				want := []string{"changed=40", "deleted=40", "local=40"}
				reversed := []string{"local=40", "deleted=40", "changed=40"}
				if changed {
					parent.Set([]byte("changed"), []byte("20"))
					parent.Delete([]byte("deleted"))
					parent.Set([]byte("inserted"), []byte("20"))
					parent.Set([]byte("local"), []byte("20"))
					parent.Set([]byte("missing"), []byte("20"))
					want = []string{"changed=20", "inserted=20", "local=40"}
					reversed = []string{"local=40", "inserted=20", "changed=20"}
				}
				for _, reverse := range []bool{false, true} {
					var iter storetypes.Iterator
					expected := want
					if reverse {
						iter = cache.ReverseIterator(nil, nil)
						expected = reversed
					} else {
						iter = cache.Iterator(nil, nil)
					}
					var got []string
					for ; iter.Valid(); iter.Next() {
						got = append(got, fmt.Sprintf("%s=%s", iter.Key(), iter.Value()))
					}
					require.NoError(t, iter.Close())
					require.Equal(t, expected, got)
				}
			}
			require.Equal(t, []byte("20"), cache.Get([]byte("changed")))
			require.False(t, cache.Has([]byte("deleted")))
			require.Equal(t, []byte("20"), cache.Get([]byte("inserted")))
			require.Equal(t, []byte("40"), cache.Get([]byte("local")))
			require.False(t, cache.Has([]byte("missing")))
			require.Equal(t, []byte("20"), parent.Get([]byte("local")))
		})
	}
}

func TestCacheGetUnlockOnParentPanic(t *testing.T) {
	base := newCacheParent()
	parent := snapshotkv.NewCache(base)
	child := parent.CacheWrap().(storetypes.CacheKVStore)
	child.Set([]byte("local"), []byte("1"))
	parent.Write()

	require.Panics(t, func() {
		_ = child.Get([]byte("missing"))
	})
	// Mutex must have been released before panicking so subsequent accesses do not deadlock.
	require.Equal(t, []byte("1"), child.Get([]byte("local")))
	require.Panics(t, func() {
		_ = child.Has([]byte("missing"))
	})
}

func TestCacheDynamicParentValidatesFixedAncestor(t *testing.T) {
	base := newCacheParent()
	base.Set([]byte("k"), []byte("v1"))
	p1 := snapshotkv.NewCache(base)
	mid := p1.CacheWrap().(storetypes.CacheKVStore)
	leaf := snapshotkv.NewCacheWithParent(func() storetypes.KVStore { return mid })

	require.Equal(t, []byte("v1"), leaf.Get([]byte("k")))

	p1.Write()
	base.Set([]byte("k"), []byte("v2"))

	require.Panics(t, func() {
		_ = leaf.Get([]byte("k"))
	})
	require.Panics(t, func() {
		_ = leaf.Has([]byte("k"))
	})
}

func TestCacheValidatedParentChainIsLinearAndStillChecksGenerations(t *testing.T) {
	const depth = 32
	base := newCacheParent()
	base.Set([]byte("root"), []byte("ok"))

	validatedCalls := 0
	uncheckedCalls := 0
	domain := new(int)
	cur := snapshotkv.NewCache(base)
	var midParent storetypes.CacheKVStore
	for i := 0; i < depth; i++ {
		snap := cur.CacheWrap().(storetypes.CacheKVStore)
		if i == depth/2 {
			midParent = cur
		}
		parent := snap
		cur = snapshotkv.NewCacheWithValidatedParent(
			domain,
			func() storetypes.KVStore {
				validatedCalls++
				return parent
			},
			func() storetypes.KVStore {
				uncheckedCalls++
				return parent
			},
		)
	}

	require.Equal(t, []byte("ok"), cur.Get([]byte("root")))
	require.Equal(t, 1, validatedCalls, "only the entry branch resolver should run full validation")
	require.Equal(t, depth-1, uncheckedCalls, "descendant branches should use the O(1) unchecked resolver")

	// Crossing from a distinct validation domain must re-validate the inner domain once.
	otherDomain := new(int)
	outerValidated := 0
	outer := snapshotkv.NewCacheWithValidatedParent(
		otherDomain,
		func() storetypes.KVStore {
			outerValidated++
			return cur
		},
		func() storetypes.KVStore {
			return cur
		},
	)
	validatedCalls = 0
	uncheckedCalls = 0
	require.Equal(t, []byte("ok"), outer.Get([]byte("root")))
	require.Equal(t, 1, outerValidated)
	require.Equal(t, 1, validatedCalls, "crossing domains must validate the inner domain once")
	require.Equal(t, depth-1, uncheckedCalls)

	// Generation changes on any fixed parent inside the chain must still panic.
	midParent.Write()
	require.Panics(t, func() {
		_ = cur.Get([]byte("root"))
	})
}
