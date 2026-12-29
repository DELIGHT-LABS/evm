package statedb

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cosmos/evm/x/vm/store/snapshotmulti"

	"github.com/cosmos/cosmos-sdk/store/v2/cachekv"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

func TestPrecompileRollbackUsesCheckpointOwner(t *testing.T) {
	// Given a native checkpoint in a private SDK child, followed by a return
	// to another context. Undo must use the owner captured at checkpoint time.
	key := storetypes.NewKVStoreKey("native")
	ctx := testutil.DefaultContext(key, storetypes.NewTransientStoreKey("transient"))
	parent, _ := ctx.CacheContext()
	parentStore := snapshotmulti.NewStore(parent.MultiStore(),
		map[string]storetypes.StoreKey{key.Name(): key})
	parent = parent.WithMultiStore(parentStore)
	parentStore.Snapshot()
	parent.KVStore(key).Set([]byte("parent"), []byte("kept"))
	parent.EventManager().EmitEvent(sdk.NewEvent("parent"))

	child, _ := parent.CacheContext()
	owner := snapshotmulti.NewStoreWithKVStores(map[*storetypes.KVStoreKey]storetypes.CacheWrap{
		key: cachekv.NewStore(child.MultiStore().GetKVStore(key)),
	})
	child = child.WithMultiStore(owner)
	db := &StateDB{
		ctx:         ctx,
		cacheCtx:    child,
		snapshotter: owner,
		writeCache:  func() {},
		journal:     newJournal(),
	}
	frame := db.Snapshot()
	require.NoError(t, db.AddPrecompileFn(db.MultiStoreSnapshot()))
	child.KVStore(key).Set([]byte("callback"), []byte("discarded"))
	child.EventManager().EmitEvent(sdk.NewEvent("callback"))

	db.cacheCtx = parent
	db.snapshotter = parentStore

	// When the EVM frame is reverted after the active context changed.
	db.RevertToSnapshot(frame)

	// Then only the checkpoint owner's native changes and events disappear.
	require.Nil(t, child.KVStore(key).Get([]byte("callback")))
	require.Empty(t, child.EventManager().Events())
	require.Equal(t, []byte("kept"), parent.KVStore(key).Get([]byte("parent")))
	require.Equal(t, sdk.Events{sdk.NewEvent("parent")}, parent.EventManager().Events())
}
