// Package overrides tracks simulation writes that supersede RPC overrides.
package overrides

import (
	"bytes"
	"fmt"
	"maps"
	"time"

	"github.com/ethereum/go-ethereum/common"

	vmstoretypes "github.com/cosmos/evm/x/vm/store/types"
	"github.com/cosmos/evm/x/vm/types"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"

	"github.com/cosmos/cosmos-sdk/codec"
	"github.com/cosmos/cosmos-sdk/store/v2/cachemulti"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
)

type Fields uint8

const (
	TrackNonce Fields = 1 << iota
	TrackBalance
	TrackCode
	TrackStorage
	deletedAccount
)

type Config struct {
	Codec     codec.BinaryCodec
	Store     storetypes.StoreKey
	Overrides map[common.Address]Fields
	Slots     func(common.Address) map[common.Hash]common.Hash
}

// Result identifies the deepest surviving cache, including ante writes
// when the execution and hook caches were both discarded.
type Result struct {
	Tracker  *Tracker
	Store    storetypes.MultiStore
	Reverted bool
}

// StorageWrites tracks account and slot invalidations in one cache. Write
// merges them into the parent even if the SDK coalesces writes to the original value.
type StorageWrites struct {
	parent *StorageWrites
	fields map[common.Address]Fields
	slots  map[common.Address]map[common.Hash]struct{}
	err    error
}

func newStorageWrites(parent *StorageWrites) StorageWrites {
	return StorageWrites{parent: parent, fields: make(map[common.Address]Fields)}
}

func (w *StorageWrites) ensureSlots(addr common.Address) map[common.Hash]struct{} {
	if w.slots == nil {
		w.slots = make(map[common.Address]map[common.Hash]struct{})
	}
	if w.slots[addr] == nil {
		w.slots[addr] = make(map[common.Hash]struct{})
	}
	return w.slots[addr]
}

func (w *StorageWrites) Has(addr common.Address, slot common.Hash) bool {
	for ; w != nil; w = w.parent {
		if _, ok := w.slots[addr][slot]; ok {
			return true
		}
	}
	return false
}

func (w *StorageWrites) ForEachSlot(addr common.Address, visit func(common.Hash)) {
	for ; w != nil; w = w.parent {
		for key := range w.slots[addr] {
			visit(key)
		}
	}
}

func resolveTracked(store storetypes.KVStore) (*Tracker, *StorageWrites, func(common.Address, Fields)) {
	for cur := store; cur != nil; {
		switch s := cur.(type) {
		case *trackedCache:
			return s.tracker, &s.writes, func(addr common.Address, flags Fields) {
				s.writes.fields[addr] |= flags
			}
		case interface {
			JournalOverlay() vmstoretypes.JournalOverlay
		}:
			if overlay, ok := s.JournalOverlay().(*journalOverlay); ok && overlay != nil {
				return overlay.parent.tracker, &overlay.writes, overlay.recordField
			}
		}
		unwrapper, ok := cur.(interface{ UnwrapKVStore() storetypes.KVStore })
		if !ok {
			break
		}
		cur = unwrapper.UnwrapKVStore()
	}
	return nil, nil, nil
}

func StorageWritesFor(store storetypes.KVStore) *StorageWrites {
	_, writes, _ := resolveTracked(store)
	return writes
}

func (w *StorageWrites) merge(child StorageWrites) {
	for addr, slots := range child.slots {
		maps.Copy(w.ensureSlots(addr), slots)
	}
	for addr, flags := range child.fields {
		w.fields[addr] |= flags
	}
	if w.err == nil {
		w.err = child.err
	}
}

type Tracker struct {
	storetypes.MultiStore
	config    Config
	blockTime time.Time
	stores    map[storetypes.StoreKey]*trackedKVStore
	final     StorageWrites
}

func TrackWrites(ctx sdk.Context, config Config) (sdk.Context, *Tracker) {
	tracker := &Tracker{
		MultiStore: ctx.MultiStore(), config: config, blockTime: ctx.BlockTime(),
		stores: make(map[storetypes.StoreKey]*trackedKVStore), final: newStorageWrites(nil),
	}
	return ctx.WithMultiStore(tracker), tracker
}

func (s *Tracker) GetStore(key storetypes.StoreKey) storetypes.Store {
	if key != s.config.Store && key.Name() != authtypes.StoreKey && key.Name() != banktypes.StoreKey {
		return s.MultiStore.GetStore(key)
	}
	if store := s.stores[key]; store != nil {
		return store
	}
	store := &trackedKVStore{KVStore: s.MultiStore.GetKVStore(key), tracker: s, key: key, writes: newStorageWrites(nil)}
	s.stores[key] = store
	return store
}

func (s *Tracker) GetKVStore(key storetypes.StoreKey) storetypes.KVStore {
	return s.GetStore(key).(storetypes.KVStore)
}

func (s *Tracker) CacheMultiStore() storetypes.CacheMultiStore {
	return cachemulti.NewFromParent(func(key storetypes.StoreKey) storetypes.CacheWrapper { return s.GetStore(key) })
}

func (s *Tracker) CacheWrap() storetypes.CacheWrap { return s.CacheMultiStore() }

func (s *Tracker) CollectWrites(finalStore storetypes.MultiStore) error {
	for key := range s.stores {
		writes := StorageWritesFor(finalStore.GetKVStore(key))
		if writes == nil {
			return fmt.Errorf("trace final %s store lost its override tracker", key.Name())
		}
		for ; writes != nil; writes = writes.parent {
			s.final.merge(*writes)
		}
	}
	return s.final.err
}

func (s *Tracker) KeepsAccount(addr common.Address) bool {
	_, ok := s.config.Overrides[addr]
	return ok && s.final.fields[addr]&deletedAccount == 0
}

func (s *Tracker) KeepsField(addr common.Address, field Fields) bool {
	return s.config.Overrides[addr]&field != 0 && s.final.fields[addr]&(deletedAccount|field) == 0
}

func (s *Tracker) KeepsSlot(addr common.Address, slot common.Hash) bool {
	return s.KeepsField(addr, TrackStorage) && !s.final.Has(addr, slot)
}

// DeletedSlots includes virtual slots that never had an SDK key to delete.
func (s *Tracker) DeletedSlots(addr common.Address) map[common.Hash]common.Hash {
	if s.final.fields[addr]&deletedAccount != 0 && s.config.Slots != nil {
		return s.config.Slots(addr)
	}
	return nil
}

// ViewFields resolves overrides against the current cache and its ancestors,
// without publishing writes or including discarded sibling caches.
func ViewFields(ms storetypes.MultiStore, key storetypes.StoreKey, addr common.Address) Fields {
	tracker, _, _ := resolveTracked(ms.GetKVStore(key))
	if tracker == nil {
		// A standalone overlay has no tracked SDK invalidations.
		return TrackBalance | TrackNonce | TrackCode | TrackStorage
	}
	fields := tracker.config.Overrides[addr]
	for key := range tracker.stores {
		if fields == 0 {
			break
		}
		for w := StorageWritesFor(ms.GetKVStore(key)); w != nil; w = w.parent {
			written := w.fields[addr]
			if written&deletedAccount != 0 {
				return 0
			}
			fields &^= written
		}
	}
	return fields
}

type trackedKVStore struct {
	storetypes.KVStore
	tracker *Tracker
	key     storetypes.StoreKey
	writes  StorageWrites
}

type trackedCache struct {
	*trackedKVStore
	write  func()
	onSave func(StorageWrites)
}

func (s *trackedKVStore) UnwrapKVStore() storetypes.KVStore { return s.KVStore }

func (s *trackedKVStore) WrapJournal(store storetypes.KVStore) vmstoretypes.JournalOverlay {
	return &journalOverlay{
		store:  store,
		parent: s,
		writes: newStorageWrites(&s.writes),
	}
}

// RecordFields distinguishes explicit journal assignments from incidental SDK writes.
func RecordFields(ctx sdk.Context, key storetypes.StoreKey, addr common.Address, fields Fields) {
	if tracker, _, record := resolveTracked(ctx.MultiStore().GetKVStore(key)); tracker != nil && tracker.config.Overrides[addr]&fields != 0 {
		record(addr, fields)
	}
}

// RecordDeletion also invalidates virtual accounts with no SDK key to delete.
func RecordDeletion(ctx sdk.Context, key storetypes.StoreKey, addr common.Address) {
	if tracker, _, record := resolveTracked(ctx.MultiStore().GetKVStore(key)); tracker != nil && tracker.config.Overrides[addr] != 0 {
		record(addr, deletedAccount)
	}
}

func (s *trackedKVStore) CacheWrap() storetypes.CacheWrap {
	cache := s.KVStore.CacheWrap().(storetypes.CacheKVStore)
	child := &trackedKVStore{KVStore: cache, key: s.key, tracker: s.tracker, writes: newStorageWrites(&s.writes)}
	return &trackedCache{trackedKVStore: child, write: cache.Write}
}

func (s *trackedCache) Write() {
	s.write()
	if s.onSave != nil {
		s.onSave(s.writes)
	} else {
		s.writes.parent.merge(s.writes)
	}
	s.writes = newStorageWrites(s.writes.parent)
}

type writeUndo struct {
	addr       common.Address
	prevFields Fields
	hadFields  bool
	slot       common.Hash
	isSlot     bool
	prevErr    error
	isErr      bool
}

type journalOverlay struct {
	store  storetypes.KVStore
	parent *trackedKVStore
	writes StorageWrites
	marks  []int
	undo   []writeUndo
}

func (o *journalOverlay) recordField(addr common.Address, flags Fields) {
	prev, existed := o.writes.fields[addr]
	next := prev | flags
	if existed && next == prev {
		return
	}
	if len(o.marks) > 0 {
		o.undo = append(o.undo, writeUndo{addr: addr, prevFields: prev, hadFields: existed})
	}
	o.writes.fields[addr] = next
}

func (o *journalOverlay) recordSlot(addr common.Address, slot common.Hash) {
	slots := o.writes.ensureSlots(addr)
	if _, exists := slots[slot]; exists {
		return
	}
	if len(o.marks) > 0 {
		o.undo = append(o.undo, writeUndo{addr: addr, slot: slot, isSlot: true})
	}
	slots[slot] = struct{}{}
}

func (o *journalOverlay) recordErr(err error) {
	if o.writes.err != nil || err == nil {
		return
	}
	if len(o.marks) > 0 {
		o.undo = append(o.undo, writeUndo{isErr: true, prevErr: o.writes.err})
	}
	o.writes.err = err
}

func (o *journalOverlay) mergeChild(child StorageWrites) {
	for addr, slots := range child.slots {
		for slot := range slots {
			o.recordSlot(addr, slot)
		}
	}
	for addr, flags := range child.fields {
		o.recordField(addr, flags)
	}
	if child.err != nil {
		o.recordErr(child.err)
	}
}

func (o *journalOverlay) OnSet(key, value []byte) {
	o.observe(key, value)
}

func (o *journalOverlay) OnDelete(key []byte) {
	o.observe(key, nil)
}

func (o *journalOverlay) Snapshot() int {
	o.marks = append(o.marks, len(o.undo))
	return len(o.marks) - 1
}

func (o *journalOverlay) RevertToSnapshot(target int) {
	mark := o.marks[target]
	for i := len(o.undo) - 1; i >= mark; i-- {
		u := o.undo[i]
		switch {
		case u.isErr:
			o.writes.err = u.prevErr
		case u.isSlot:
			if slots := o.writes.slots[u.addr]; slots != nil {
				delete(slots, u.slot)
				if len(slots) == 0 {
					delete(o.writes.slots, u.addr)
				}
			}
		default:
			if !u.hadFields {
				delete(o.writes.fields, u.addr)
			} else {
				o.writes.fields[u.addr] = u.prevFields
			}
		}
	}
	clear(o.undo[mark:])
	o.undo = o.undo[:mark]
	o.marks = o.marks[:target]
}

func (o *journalOverlay) Write() {
	o.parent.writes.merge(o.writes)
	o.writes = newStorageWrites(&o.parent.writes)
	o.undo, o.marks = nil, nil
}

func (o *journalOverlay) WrapChild(child storetypes.CacheKVStore) storetypes.CacheWrap {
	tracked := &trackedKVStore{
		KVStore: child,
		key:     o.parent.key,
		tracker: o.parent.tracker,
		writes:  newStorageWrites(&o.writes),
	}
	return &trackedCache{
		trackedKVStore: tracked,
		write:          child.Write,
		onSave:         o.mergeChild,
	}
}

func (o *journalOverlay) observe(key, value []byte) {
	observeWrite(o.parent.tracker, o.parent.key, o.store.Get, key, value, o.recordField, o.recordSlot, o.recordErr)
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
	observeWrite(
		s.tracker,
		s.key,
		s.Get,
		key,
		value,
		func(addr common.Address, flags Fields) { s.writes.fields[addr] |= flags },
		func(addr common.Address, slot common.Hash) { s.writes.ensureSlots(addr)[slot] = struct{}{} },
		func(err error) { s.writes.err = err },
	)
}

func observeWrite(
	tracker *Tracker,
	storeKey storetypes.StoreKey,
	get func([]byte) []byte,
	key, value []byte,
	recordField func(common.Address, Fields),
	recordSlot func(common.Address, common.Hash),
	recordErr func(error),
) {
	switch storeKey.Name() {
	case authtypes.StoreKey:
		raw, ok := bytes.CutPrefix(key, authtypes.AddressStoreKeyPrefix.Bytes())
		if ok && len(raw) == common.AddressLength {
			observeAccount(tracker, get, common.BytesToAddress(raw), key, value, recordField, recordErr)
		}
	case banktypes.StoreKey:
		addr, ok, err := BalanceKeyAddress(key)
		if err != nil {
			recordErr(err)
			return
		}
		if ok && tracker.config.Overrides[addr]&TrackBalance != 0 && !bytes.Equal(get(key), value) {
			recordField(addr, TrackBalance)
		}
	default:
		if raw, ok := bytes.CutPrefix(key, types.KeyPrefixStorage); ok && len(raw) == common.AddressLength+common.HashLength {
			addr := common.Address(raw[:common.AddressLength])
			if tracker.config.Overrides[addr]&TrackStorage != 0 {
				recordSlot(addr, common.Hash(raw[common.AddressLength:]))
			}
			return
		}
		if raw, ok := bytes.CutPrefix(key, types.KeyPrefixCodeHash); ok && len(raw) == common.AddressLength {
			addr := common.BytesToAddress(raw)
			if tracker.config.Overrides[addr]&TrackCode != 0 && codeHash(get(key)) != codeHash(value) {
				recordField(addr, TrackCode)
			}
		}
	}
}

func BalanceKeyAddress(key []byte) (common.Address, bool, error) {
	raw, ok := bytes.CutPrefix(key, banktypes.BalancesPrefix.Bytes())
	if !ok {
		return common.Address{}, false, nil
	}
	codec := collections.PairKeyCodec(sdk.AccAddressKey, collections.StringKey)
	_, pair, err := codec.Decode(raw)
	if err != nil {
		return common.Address{}, false, fmt.Errorf("decode traced bank balance key: %w", err)
	}
	if pair.K2() != types.GetEVMCoinExtendedDenom() || len(pair.K1()) != common.AddressLength {
		return common.Address{}, false, nil
	}
	return common.BytesToAddress(pair.K1()), true, nil
}

func codeHash(value []byte) common.Hash {
	if len(value) == 0 {
		value = types.EmptyCodeHash
	}
	return common.BytesToHash(value)
}

// Auth records contain more than the nonce. In particular, changing locked
// vesting coins changes the balance visible to the EVM without a bank write.
func observeAccount(
	tracker *Tracker,
	get func([]byte) []byte,
	addr common.Address,
	key, value []byte,
	recordField func(common.Address, Fields),
	recordErr func(error),
) {
	fields := tracker.config.Overrides[addr]
	if fields == 0 {
		return
	}
	if value == nil {
		recordField(addr, deletedAccount)
		return
	}
	if fields&(TrackNonce|TrackBalance) == 0 {
		return
	}
	prior := get(key)
	if bytes.Equal(prior, value) {
		return
	}
	before, err := decodeAccount(tracker.config.Codec, prior)
	if err != nil {
		recordErr(err)
		return
	}
	after, err := decodeAccount(tracker.config.Codec, value)
	if err != nil {
		recordErr(err)
		return
	}
	var sequence uint64
	if before != nil {
		sequence = before.GetSequence()
	}
	if fields&TrackNonce != 0 && sequence != after.GetSequence() {
		recordField(addr, TrackNonce)
	}
	if fields&TrackBalance != 0 && !lockedBalance(before, tracker.blockTime).Equal(lockedBalance(after, tracker.blockTime)) {
		recordField(addr, TrackBalance)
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
