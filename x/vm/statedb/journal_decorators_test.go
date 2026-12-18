package statedb_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/native"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cosmos/evm/x/vm/statedb"
	"github.com/cosmos/evm/x/vm/store/overrides"
	"github.com/cosmos/evm/x/vm/tracer/prestate"
)

func TestJournalPreservesNativeWritePrestateDiff(t *testing.T) {
	for _, mode := range flushTestModes {
		t.Run(mode.name, func(t *testing.T) {
			ctx, keeper := newFlushTestContext(mode.journal)
			addr, slot, revertedSlot, deletedSlot := common.Address{1}, common.Hash{1}, common.Hash{2}, common.Hash{3}
			original, updated := common.Hash{11}, common.Hash{22}
			require.NoError(t, keeper.SetAccount(ctx, addr, statedb.Account{Balance: uint256.NewInt(1)}))
			keeper.SetState(ctx, addr, slot, original[:])
			keeper.SetState(ctx, addr, deletedSlot, original[:])
			target := &tracers.Tracer{Hooks: &tracing.Hooks{}}
			traced, diff := prestate.PrepareAll(ctx, prestate.Config{
				Before: statedb.New(ctx, keeper, emptyTxConfig), Store: keeper.key,
			}, prestate.Target{Tracer: target, Options: native.PrestateTracerConfig{DiffMode: true}})

			db := statedb.New(traced, keeper, emptyTxConfig)
			cache, err := db.GetCacheContext()
			require.NoError(t, err)
			db.MultiStoreSnapshot()
			child, publish := statedb.BranchContext(cache)
			keeper.SetState(child, addr, slot, updated[:])
			require.Equal(t, original, keeper.GetState(cache, addr, slot))
			publish()
			keeper.DeleteState(cache, addr, deletedSlot)
			reverted := db.MultiStoreSnapshot()
			keeper.SetState(cache, addr, revertedSlot, updated[:])
			db.RevertMultiStore(reverted)
			db.PrepareTraceResult()

			require.Equal(t, updated, db.GetState(addr, slot))
			require.Equal(t, original, keeper.GetState(ctx, addr, slot), "trace must leave the parent unpublished")
			_, err = diff.Finish(db, overrides.Result{})
			require.NoError(t, err)
			raw, err := target.GetResult()
			require.NoError(t, err)
			type account struct {
				Storage map[common.Hash]common.Hash `json:"storage"`
			}
			var result struct {
				Pre  map[common.Address]account `json:"pre"`
				Post map[common.Address]account `json:"post"`
			}
			require.NoError(t, json.Unmarshal(raw, &result))
			assert.Equal(t, map[common.Hash]common.Hash{slot: original, deletedSlot: original}, result.Pre[addr].Storage)
			assert.Equal(t, map[common.Hash]common.Hash{slot: updated}, result.Post[addr].Storage)
		})
	}
}

func TestJournalPreservesNestedOverrideInvalidation(t *testing.T) {
	for _, mode := range flushTestModes {
		t.Run(mode.name, func(t *testing.T) {
			ctx, keeper := newFlushTestContext(mode.journal)
			addr, virtual := common.Address{1}, common.Address{2}
			slot, value := common.Hash{1}, common.Hash{22}
			tracked, _ := overrides.TrackWrites(ctx, overrides.Config{
				Store: keeper.key,
				Overrides: map[common.Address]overrides.Fields{
					addr: overrides.TrackStorage, virtual: overrides.TrackStorage,
				},
			})
			db := statedb.New(tracked, keeper, emptyTxConfig)
			cache, err := db.GetCacheContext()
			require.NoError(t, err)
			snapshot := db.MultiStoreSnapshot()
			keeper.SetState(cache, addr, slot, value[:])
			// The virtual account has an override, but no native account key.
			overrides.RecordDeletion(cache, keeper.key, virtual)

			child, _ := statedb.BranchContext(cache)
			require.Equal(t, value, keeper.GetState(child, addr, slot))
			assert.True(t, overrides.StorageWritesFor(child.MultiStore().GetKVStore(keeper.key)).Has(addr, slot),
				"the nested view must invalidate the overridden slot")
			assert.Zero(t, overrides.ViewFields(child.MultiStore(), keeper.key, virtual)&overrides.TrackStorage,
				"the nested view must discard a deleted virtual account's override")

			db.RevertMultiStore(snapshot)
			sibling, _ := statedb.BranchContext(cache)
			require.Equal(t, common.Hash{}, keeper.GetState(sibling, addr, slot))
			assert.False(t, overrides.StorageWritesFor(sibling.MultiStore().GetKVStore(keeper.key)).Has(addr, slot))
			assert.Equal(t, overrides.TrackStorage, overrides.ViewFields(sibling.MultiStore(), keeper.key, virtual)&overrides.TrackStorage)
		})
	}
}

func TestJournalPreservesCombinedPrestateAndOverrideTracking(t *testing.T) {
	for _, mode := range flushTestModes {
		t.Run(mode.name, func(t *testing.T) {
			ctx, keeper := newFlushTestContext(mode.journal)
			addr, virtual := common.Address{1}, common.Address{2}
			slot, revertedSlot := common.Hash{1}, common.Hash{2}
			updated := common.Hash{33}
			require.NoError(t, keeper.SetAccount(ctx, addr, statedb.Account{Balance: uint256.NewInt(1)}))

			tracked, tracker := overrides.TrackWrites(ctx, overrides.Config{
				Store: keeper.key,
				Overrides: map[common.Address]overrides.Fields{
					addr:    overrides.TrackStorage,
					virtual: overrides.TrackStorage,
				},
			})
			target := &tracers.Tracer{Hooks: &tracing.Hooks{}}
			traced, diff := prestate.PrepareAll(tracked, prestate.Config{
				Before: statedb.New(tracked, keeper, emptyTxConfig),
				Store:  keeper.key,
			}, prestate.Target{Tracer: target, Options: native.PrestateTracerConfig{DiffMode: true}})

			db := statedb.New(traced, keeper, emptyTxConfig)
			cache, err := db.GetCacheContext()
			require.NoError(t, err)

			// Surviving child publish.
			db.MultiStoreSnapshot()
			child, publish := statedb.BranchContext(cache)
			keeper.SetState(child, addr, slot, updated[:])
			publish()

			// Reverted child publish (slot + virtual account deletion).
			reverted := db.MultiStoreSnapshot()
			revertedChild, publishReverted := statedb.BranchContext(cache)
			keeper.SetState(revertedChild, addr, revertedSlot, updated[:])
			overrides.RecordDeletion(revertedChild, keeper.key, virtual)
			publishReverted()
			assert.True(t, overrides.StorageWritesFor(cache.MultiStore().GetKVStore(keeper.key)).Has(addr, revertedSlot))
			assert.Zero(t, overrides.ViewFields(cache.MultiStore(), keeper.key, virtual)&overrides.TrackStorage)

			db.RevertMultiStore(reverted)
			assert.False(t, overrides.StorageWritesFor(cache.MultiStore().GetKVStore(keeper.key)).Has(addr, revertedSlot))
			assert.Equal(t, overrides.TrackStorage, overrides.ViewFields(cache.MultiStore(), keeper.key, virtual)&overrides.TrackStorage)

			db.PrepareTraceResult()
			require.NoError(t, tracker.CollectWrites(cache.MultiStore()))
			assert.False(t, tracker.KeepsSlot(addr, slot))
			assert.True(t, tracker.KeepsSlot(addr, revertedSlot))
			assert.True(t, tracker.KeepsAccount(virtual))

			_, err = diff.Finish(db, overrides.Result{Tracker: tracker, Store: cache.MultiStore()})
			require.NoError(t, err)
			raw, err := target.GetResult()
			require.NoError(t, err)
			var result struct {
				Post map[common.Address]struct {
					Storage map[common.Hash]common.Hash `json:"storage"`
				} `json:"post"`
			}
			require.NoError(t, json.Unmarshal(raw, &result))
			assert.Equal(t, map[common.Hash]common.Hash{slot: updated}, result.Post[addr].Storage)
		})
	}
}

func TestNestedStateDBPreservesParentSnapshots(t *testing.T) {
	for _, mode := range flushTestModes {
		t.Run(mode.name, func(t *testing.T) {
			ctx, keeper := newFlushTestContext(mode.journal)
			addr, slot := common.Address{1}, common.Hash{1}
			initial, childVal := common.Hash{10}, common.Hash{20}
			keeper.SetState(ctx, addr, slot, initial[:])

			parent := statedb.New(ctx, keeper, emptyTxConfig)
			parentCache, err := parent.GetCacheContext()
			require.NoError(t, err)
			snap := parent.MultiStoreSnapshot()

			// Case 1: Normal nested child initializes its own cache without mutating parent snapshot depth.
			nested := statedb.New(parentCache, keeper, emptyTxConfig)
			nestedCache, err := nested.GetCacheContext()
			require.NoError(t, err)
			keeper.SetState(nestedCache, addr, slot, childVal[:])
			require.NoError(t, nested.Commit())
			require.Equal(t, childVal, keeper.GetState(parentCache, addr, slot))

			// Case 2: Child with replaced Go context (scope dropped) commits without corrupting parent rollback.
			detachedCtx := parentCache.WithContext(context.Background())
			detached := statedb.New(detachedCtx, keeper, emptyTxConfig)
			detachedCache, err := detached.GetCacheContext()
			require.NoError(t, err)
			otherSlot := common.Hash{2}
			keeper.SetState(detachedCache, addr, otherSlot, childVal[:])
			require.NoError(t, detached.Commit())
			require.Equal(t, childVal, keeper.GetState(parentCache, addr, otherSlot))

			// Parent rollback must cleanly revert both child commits without panicking.
			require.NotPanics(t, func() {
				parent.RevertMultiStore(snap)
			})
			require.Equal(t, initial, keeper.GetState(parentCache, addr, slot))
			require.Equal(t, common.Hash{}, keeper.GetState(parentCache, addr, otherSlot))
		})
	}
}
