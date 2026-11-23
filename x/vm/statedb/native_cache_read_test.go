package statedb_test

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	storetypes "cosmossdk.io/store/types"
)

func TestNativeCacheReadsParentUpdatesAfterRead(t *testing.T) {
	for _, mode := range []string{"child", "nested_child", "wrap", "nested_wrap", "trace"} {
		t.Run(mode, func(t *testing.T) {
			db, ctx, keeper := newNativeCacheDB(t)
			action, err := db.BeginNativeAction()
			require.NoError(t, err)
			parent, writeParent := action.CacheContext()
			key := []byte("balance")
			parentKV := parent.KVStore(keeper.key)
			parentKV.Set(key, []byte("40"))
			child, _ := parent.CacheContext()
			kv := child.MultiStore().GetKVStore(keeper.key)
			switch mode {
			case "nested_child":
				nested, _ := child.CacheContext()
				kv = nested.MultiStore().GetKVStore(keeper.key)
			case "wrap":
				kv = kv.CacheWrap().(storetypes.KVStore)
			case "nested_wrap":
				kv = kv.CacheWrap().(storetypes.KVStore).CacheWrap().(storetypes.KVStore)
			case "trace":
				kv = kv.CacheWrapWithTrace(io.Discard, nil).(storetypes.KVStore)
			}
			require.Equal(t, []byte("40"), kv.Get(key))

			// Clean reads must follow parent changes without writing the child back.
			parentKV.Delete(key)
			require.False(t, kv.Has(key))
			parentKV.Set(key, []byte("20"))
			require.True(t, kv.Has(key))
			require.Equal(t, []byte("20"), kv.Get(key))
			require.Nil(t, action.KVStore(keeper.key).Get(key))
			writeParent()
			require.NoError(t, db.Commit())
			require.Equal(t, []byte("20"), ctx.KVStore(keeper.key).Get(key))
		})
	}
}
