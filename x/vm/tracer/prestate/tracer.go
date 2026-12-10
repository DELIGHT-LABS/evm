package prestate

import (
	"bytes"
	"encoding/json"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/native"
	"github.com/holiman/uint256"

	vmtracer "github.com/cosmos/evm/x/vm/tracer"

	"github.com/cosmos/cosmos-sdk/codec"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// Config supplies the pre-execution state and mounted EVM store. Before must
// remain usable while the adapter records original values.
type Config struct {
	Codec     codec.BinaryCodec
	Before    tracing.StateDB
	Store     storetypes.StoreKey
	Overrides map[common.Address]OverrideTracking
}

// OverrideTracking identifies the fields supplied for one trace-call account.
type OverrideTracking uint8

const (
	TrackNonce OverrideTracking = 1 << iota
	TrackBalance
	TrackCode
	TrackStorage
	deletedAccount
)

// Target is a native diff-mode tracer and its own output options.
type Target struct {
	Tracer  *tracers.Tracer
	Options native.PrestateTracerConfig
}

type tracePrestateAccount struct {
	Balance  *hexutil.Big                `json:"balance,omitempty"`
	Code     hexutil.Bytes               `json:"code,omitempty"`
	CodeHash *common.Hash                `json:"codeHash,omitempty"`
	Nonce    uint64                      `json:"nonce,omitempty"`
	Storage  map[common.Hash]common.Hash `json:"storage,omitempty"`
	empty    bool
	exists   bool
}

// Diff coordinates observation and finalization for one traced execution.
type Diff struct {
	children   []*traceDiff
	tracker    *overrideWriteTracker
	resultBase tracing.StateDB
}

type traceDiff struct {
	config    native.PrestateTracerConfig
	before    tracing.StateDB
	after     tracing.StateDB
	accounts  map[common.Address]*tracePrestateAccount
	evmStore  storetypes.StoreKey
	recording bool
	err       error
	stopped   atomic.Pointer[traceStop]
}

type traceStop struct {
	err error
}

// PrepareAll adapts native prestate tracers using each target's options.
// Call it before constructing the execution's Manager and StateDB. Native start,
// opcode and stop callbacks are reused; the adapter owns completion and results.
//
// After execution and post-processing have published or rolled back their state,
// call Finish with that final state before GetResult.
func PrepareAll(ctx sdk.Context, config Config, targets ...Target) (sdk.Context, *Diff) {
	group := &Diff{children: make([]*traceDiff, 0, len(targets))}
	for _, target := range targets {
		state := &traceDiff{
			config: target.Options, before: config.Before,
			accounts: make(map[common.Address]*tracePrestateAccount), evmStore: config.Store, recording: true,
		}
		state.adapt(target.Tracer)
		group.children = append(group.children, state)
	}
	if len(targets) != 0 {
		ctx = group.ObserveWrites(ctx)
	}
	if len(config.Overrides) != 0 {
		ctx, group.tracker = withOverrideWriteTracking(ctx, config)
		group.resultBase = config.Before
	}
	return ctx, group
}

// ObserveWrites attaches the same recorder to a new delivery cache (the SDK
// creates separate branches for ante and message execution).
func (s *Diff) ObserveWrites(ctx sdk.Context) sdk.Context {
	return ctx.WithMultiStore(vmtracer.ObserveStoreWrites(ctx.MultiStore(), s.observeStore))
}

func (s *Diff) observeStore(store storetypes.StoreKey, key []byte) {
	for _, child := range s.children {
		child.observeStore(store, key)
	}
}

func (s *traceDiff) adapt(tracer *tracers.Tracer) {
	onStart, stop := tracer.OnTxStart, tracer.Stop
	tracer.OnTxStart = func(env *tracing.VMContext, tx *ethtypes.Transaction, from common.Address) {
		copyEnv := *env
		copyEnv.StateDB = &prestateReadState{StateDB: env.StateDB, trace: s}
		onStart(&copyEnv, tx, from)
	}
	tracer.OnTxEnd = nil
	tracer.GetResult = func() (json.RawMessage, error) {
		if err := s.traceError(); err != nil {
			return nil, err
		}
		raw, err := s.result()
		if stopped := s.traceError(); stopped != nil {
			return nil, stopped
		}
		return raw, err
	}
	tracer.Stop = func(err error) {
		if s.stopped.CompareAndSwap(nil, &traceStop{err: err}) {
			stop(err)
		}
	}
}

// Finish reads only invalidations from the selected candidate. A discarded
// execution may still have a surviving post-hook branch.
func (s *Diff) Finish(final tracing.StateDB, overridesDiscarded bool, finalStore storetypes.MultiStore) (tracing.StateDB, error) {
	if s.tracker != nil {
		final = resultOverrideState{final, s.resultBase, overridesDiscarded, s.tracker}
	}
	for _, child := range s.children {
		child.recording = false
		child.after = final
	}
	if s.tracker != nil && finalStore != nil {
		if err := s.tracker.collectWrites(finalStore); err != nil {
			return nil, err
		}
	}
	return final, nil
}

type resultOverrideState struct {
	tracing.StateDB
	before             tracing.StateDB
	overridesDiscarded bool
	tracker            *overrideWriteTracker
}

func (s resultOverrideState) keepsField(addr common.Address, field OverrideTracking) bool {
	return s.overridesDiscarded && s.tracker.config.Overrides[addr]&field != 0 && s.tracker.final.fields[addr]&(deletedAccount|field) == 0
}

func (s resultOverrideState) GetBalance(addr common.Address) *uint256.Int {
	if s.keepsField(addr, TrackBalance) {
		return s.before.GetBalance(addr)
	}
	return s.StateDB.GetBalance(addr)
}

func (s resultOverrideState) GetNonce(addr common.Address) uint64 {
	if s.keepsField(addr, TrackNonce) {
		return s.before.GetNonce(addr)
	}
	return s.StateDB.GetNonce(addr)
}

func (s resultOverrideState) GetCode(addr common.Address) []byte {
	if s.keepsField(addr, TrackCode) {
		return s.before.GetCode(addr)
	}
	return s.StateDB.GetCode(addr)
}

func (s resultOverrideState) GetCodeHash(addr common.Address) common.Hash {
	if s.keepsField(addr, TrackCode) {
		return s.before.GetCodeHash(addr)
	}
	hash := s.StateDB.GetCodeHash(addr)
	// A nonce, balance or storage override alone can create a virtual account.
	if hash == (common.Hash{}) && !s.StateDB.Exist(addr) && s.Exist(addr) {
		return ethtypes.EmptyCodeHash
	}
	return hash
}

func (s resultOverrideState) Exist(addr common.Address) bool {
	if s.StateDB.Exist(addr) {
		return true
	}
	return s.tracker.tracksAccount(addr) && !s.tracker.accountDeleted(addr) && s.before.Exist(addr)
}

func (s resultOverrideState) GetState(addr common.Address, key common.Hash) common.Hash {
	if s.tracker.keepsOverride(addr, key) {
		return s.before.GetState(addr, key)
	}
	return s.StateDB.GetState(addr, key)
}

func (s *traceDiff) traceError() error {
	if stopped := s.stopped.Load(); stopped != nil && stopped.err != nil {
		return stopped.err
	}
	return s.err
}

func (s *traceDiff) snapshot(db tracing.StateDB, addr common.Address) *tracePrestateAccount {
	balance, code := db.GetBalance(addr).ToBig(), common.CopyBytes(db.GetCode(addr))
	account := &tracePrestateAccount{
		Balance: (*hexutil.Big)(balance), Nonce: db.GetNonce(addr), Code: code,
		Storage: make(map[common.Hash]common.Hash), exists: db.Exist(addr),
	}
	hash := db.GetCodeHash(addr)
	if hash != (common.Hash{}) && hash != ethtypes.EmptyCodeHash {
		account.CodeHash = &hash
	}
	account.empty = balance.Sign() == 0 && account.Nonce == 0 && len(code) == 0
	if s.config.DisableCode {
		account.Code = nil
	}
	return account
}

func (s *traceDiff) observe(addr common.Address, slot *common.Hash) {
	if !s.recording || s.stopped.Load() != nil {
		return
	}
	account := s.accounts[addr]
	if account == nil {
		account = s.snapshot(s.before, addr)
		s.accounts[addr] = account
	}
	if slot != nil && !s.config.DisableStorage {
		if _, ok := account.Storage[*slot]; !ok {
			account.Storage[*slot] = s.before.GetState(addr, *slot)
		}
	}
}

func (s *traceDiff) result() (json.RawMessage, error) {
	pre, post := make(map[common.Address]*tracePrestateAccount), make(map[common.Address]*tracePrestateAccount)
	for addr, original := range s.accounts {
		if err := s.traceError(); err != nil {
			return nil, err
		}
		before := *original
		before.Storage = make(map[common.Hash]common.Hash)
		after := s.snapshot(s.after, addr)
		if !after.exists {
			if !before.empty {
				for key, value := range original.Storage {
					if value != (common.Hash{}) {
						before.Storage[key] = value
					}
				}
				pre[addr] = &before
			}
			continue
		}
		delta := &tracePrestateAccount{Storage: make(map[common.Hash]common.Hash)}
		modified := false
		if before.Balance.ToInt().Cmp(after.Balance.ToInt()) != 0 {
			delta.Balance, modified = after.Balance, true
		}
		if before.Nonce != after.Nonce {
			delta.Nonce, modified = after.Nonce, true
		}
		if beforeHash, afterHash := before.codeHash(), after.codeHash(); beforeHash != afterHash {
			delta.CodeHash, modified = &afterHash, true
		}
		if !bytes.Equal(before.Code, after.Code) {
			delta.Code, modified = after.Code, true
		}
		for key, value := range original.Storage {
			if err := s.traceError(); err != nil {
				return nil, err
			}
			next := s.after.GetState(addr, key)
			if value == next {
				continue
			}
			modified = true
			if value != (common.Hash{}) {
				before.Storage[key] = value
			}
			if next != (common.Hash{}) {
				delta.Storage[key] = next
			}
		}
		if modified {
			if !before.empty {
				pre[addr] = &before
			}
			post[addr] = delta
		}
	}
	return json.Marshal(struct {
		Pre  map[common.Address]*tracePrestateAccount `json:"pre"`
		Post map[common.Address]*tracePrestateAccount `json:"post"`
	}{pre, post})
}

func (a *tracePrestateAccount) codeHash() common.Hash {
	if a.CodeHash != nil {
		return *a.CodeHash
	}
	return common.Hash{}
}
