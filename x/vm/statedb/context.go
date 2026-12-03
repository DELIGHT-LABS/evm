package statedb

import (
	vmstoretypes "github.com/cosmos/evm/x/vm/store/types"

	"github.com/cosmos/cosmos-sdk/store/v2/cachemulti"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

type nativeSnapshotKey struct{}

// Record the store kind before a tracing wrapper can hide its snapshot stack.
func withCacheStore(ctx sdk.Context, cache storetypes.CacheMultiStore) sdk.Context {
	_, snapshot := cache.(vmstoretypes.SnapshotMultiStore)
	return ctx.WithMultiStore(cache).WithValue(nativeSnapshotKey{}, snapshot)
}

// BranchContext creates an SDK child whose writes and events are confined to
// the child until publish is called. Discard-only callers do not keep publish.
func BranchContext(ctx sdk.Context) (child sdk.Context, publish func()) {
	parent := ctx.MultiStore()
	_, snapshot := parent.(vmstoretypes.SnapshotMultiStore)
	wrapped, _ := ctx.Value(nativeSnapshotKey{}).(bool)
	if !snapshot && !wrapped {
		// In particular, retain any tracing store's own cache hooks.
		return ctx.CacheContext()
	}
	// CacheContext on a native snapshot stack would push onto the parent itself.
	cache := cachemulti.NewFromParent(func(key storetypes.StoreKey) storetypes.CacheWrapper {
		if _, ok := key.(*storetypes.ObjectStoreKey); ok {
			return parent.GetObjKVStore(key)
		}
		return parent.GetKVStore(key)
	})
	child = withCacheStore(ctx, cache).WithEventManager(sdk.NewEventManager())
	return child, func() {
		ctx.EventManager().EmitEvents(child.EventManager().Events())
		cache.Write()
	}
}
