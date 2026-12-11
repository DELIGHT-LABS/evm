package prestate

import (
	"bytes"
	"fmt"
	"maps"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/cosmos/evm/x/vm/types"

	sdkmath "cosmossdk.io/math"

	"github.com/cosmos/cosmos-sdk/codec"
	"github.com/cosmos/cosmos-sdk/store/v2/cachemulti"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
)

// Each cache keeps its own irreversible invalidations. Write merges them into
// its parent even if the SDK coalesces several writes into the original value.
type overrideWrites struct {
	fields map[common.Address]OverrideTracking
	slots  map[string]struct{}
	err    error
}

func newOverrideWrites() overrideWrites {
	return overrideWrites{fields: make(map[common.Address]OverrideTracking), slots: make(map[string]struct{})}
}

func (w *overrideWrites) merge(child overrideWrites) {
	for addr, flags := range child.fields {
		w.fields[addr] |= flags
	}
	maps.Copy(w.slots, child.slots)
	if w.err == nil {
		w.err = child.err
	}
}

type overrideWriteTracker struct {
	storetypes.MultiStore
	config    Config
	blockTime time.Time
	stores    map[storetypes.StoreKey]*trackedKVStore
	final     overrideWrites
}

func withOverrideWriteTracking(ctx sdk.Context, config Config) (sdk.Context, *overrideWriteTracker) {
	tracker := &overrideWriteTracker{
		MultiStore: ctx.MultiStore(), config: config, blockTime: ctx.BlockTime(),
		stores: make(map[storetypes.StoreKey]*trackedKVStore), final: newOverrideWrites(),
	}
	return ctx.WithMultiStore(tracker), tracker
}

func (s *overrideWriteTracker) GetStore(key storetypes.StoreKey) storetypes.Store {
	if key != s.config.Store && key.Name() != authtypes.StoreKey && key.Name() != banktypes.StoreKey {
		return s.MultiStore.GetStore(key)
	}
	if store := s.stores[key]; store != nil {
		return store
	}
	store := &trackedKVStore{KVStore: s.MultiStore.GetKVStore(key), tracker: s, key: key, writes: newOverrideWrites()}
	s.stores[key] = store
	return store
}

func (s *overrideWriteTracker) GetKVStore(key storetypes.StoreKey) storetypes.KVStore {
	return s.GetStore(key).(storetypes.KVStore)
}

func (s *overrideWriteTracker) CacheMultiStore() storetypes.CacheMultiStore {
	return cachemulti.NewFromParent(func(key storetypes.StoreKey) storetypes.CacheWrapper { return s.GetStore(key) })
}

func (s *overrideWriteTracker) collectWrites(finalStore storetypes.MultiStore) error {
	for key := range s.stores {
		store, ok := finalStore.GetKVStore(key).(*trackedCache)
		if !ok {
			return fmt.Errorf("trace final %s store lost its override tracker", key.Name())
		}
		s.final.merge(store.writes)
	}
	return s.final.err
}

func (s *overrideWriteTracker) tracksAccount(addr common.Address) bool {
	_, ok := s.config.Overrides[addr]
	return ok
}

func (s *overrideWriteTracker) accountDeleted(addr common.Address) bool {
	return s.final.fields[addr]&deletedAccount != 0
}

func (s *overrideWriteTracker) keepsOverride(addr common.Address, slot common.Hash) bool {
	if s.config.Overrides[addr]&TrackStorage == 0 || s.accountDeleted(addr) {
		return false
	}
	_, written := s.final.slots[string(types.StateKey(addr, slot[:]))]
	return !written
}

type trackedKVStore struct {
	storetypes.KVStore
	tracker *overrideWriteTracker
	key     storetypes.StoreKey
	writes  overrideWrites
}

type trackedCache struct {
	*trackedKVStore
	write  func()
	parent *overrideWrites
}

// RecordCodeWrite marks an explicit code assignment even if the stored hash
// did not change. SetAccount's incidental hash writes use value comparison.
func RecordCodeWrite(ctx sdk.Context, key storetypes.StoreKey, addr common.Address) {
	if cache, ok := ctx.MultiStore().GetKVStore(key).(*trackedCache); ok && cache.tracker.config.Overrides[addr]&TrackCode != 0 {
		cache.writes.fields[addr] |= TrackCode
	}
}

func (s *trackedKVStore) CacheWrap() storetypes.CacheWrap {
	cache := s.KVStore.CacheWrap().(storetypes.CacheKVStore)
	child := &trackedKVStore{KVStore: cache, key: s.key, tracker: s.tracker, writes: newOverrideWrites()}
	return &trackedCache{trackedKVStore: child, write: cache.Write, parent: &s.writes}
}

func (s *trackedCache) Write() {
	s.write()
	s.parent.merge(s.writes)
	s.writes = newOverrideWrites()
}

func (s *trackedKVStore) Set(key, value []byte) {
	s.observe(key, value)
	s.KVStore.Set(key, value)
}

func (s *trackedKVStore) Delete(key []byte) {
	s.observe(key, nil)
	s.KVStore.Delete(key)
}

func (s *trackedKVStore) observe(key, value []byte) {
	switch s.key.Name() {
	case authtypes.StoreKey:
		raw, ok := bytes.CutPrefix(key, authtypes.AddressStoreKeyPrefix.Bytes())
		if ok && len(raw) == common.AddressLength {
			s.observeAccount(common.BytesToAddress(raw), key, value)
		}
	case banktypes.StoreKey:
		addr, ok, err := balanceKeyAddress(key)
		if err != nil {
			s.writes.err = err
			return
		}
		if ok && s.tracker.config.Overrides[addr]&TrackBalance != 0 && !bytes.Equal(s.Get(key), value) {
			s.writes.fields[addr] |= TrackBalance
		}
	default:
		if raw, ok := bytes.CutPrefix(key, types.KeyPrefixStorage); ok && len(raw) == common.AddressLength+common.HashLength {
			if s.tracker.config.Overrides[common.BytesToAddress(raw[:common.AddressLength])]&TrackStorage != 0 {
				s.writes.slots[string(key)] = struct{}{}
			}
			return
		}
		if raw, ok := bytes.CutPrefix(key, types.KeyPrefixCodeHash); ok && len(raw) == common.AddressLength {
			addr := common.BytesToAddress(raw)
			if s.tracker.config.Overrides[addr]&TrackCode != 0 && codeHash(s.Get(key)) != codeHash(value) {
				s.writes.fields[addr] |= TrackCode
			}
		}
	}
}

func codeHash(value []byte) common.Hash {
	if len(value) == 0 {
		value = types.EmptyCodeHash
	}
	return common.BytesToHash(value)
}

// Auth records contain more than the nonce. In particular, changing locked
// vesting coins changes the balance visible to the EVM without a bank write.
func (s *trackedKVStore) observeAccount(addr common.Address, key, value []byte) {
	fields := s.tracker.config.Overrides[addr]
	if fields == 0 {
		return
	}
	if value == nil {
		s.writes.fields[addr] |= deletedAccount
		return
	}
	if fields&(TrackNonce|TrackBalance) == 0 {
		return
	}
	prior := s.Get(key)
	if bytes.Equal(prior, value) {
		return
	}
	before, err := decodeAccount(s.tracker.config.Codec, prior)
	if err != nil {
		s.writes.err = err
		return
	}
	after, err := decodeAccount(s.tracker.config.Codec, value)
	if err != nil {
		s.writes.err = err
		return
	}
	var sequence uint64
	if before != nil {
		sequence = before.GetSequence()
	}
	if fields&TrackNonce != 0 && sequence != after.GetSequence() {
		s.writes.fields[addr] |= TrackNonce
	}
	if fields&TrackBalance != 0 && !lockedBalance(before, s.tracker.blockTime).Equal(lockedBalance(after, s.tracker.blockTime)) {
		s.writes.fields[addr] |= TrackBalance
	}
}

func lockedBalance(account sdk.AccountI, at time.Time) sdkmath.Int {
	if vesting, ok := account.(banktypes.VestingAccount); ok {
		return vesting.LockedCoins(at).AmountOf(types.GetEVMCoinExtendedDenom())
	}
	return sdkmath.ZeroInt()
}

func decodeAccount(cdc codec.BinaryCodec, b []byte) (sdk.AccountI, error) {
	if b == nil {
		return nil, nil
	}
	var account sdk.AccountI
	if err := cdc.UnmarshalInterface(b, &account); err != nil {
		return nil, fmt.Errorf("decode traced account: %w", err)
	}
	return account, nil
}
