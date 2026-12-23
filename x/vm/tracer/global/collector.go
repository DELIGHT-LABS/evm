package global

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"

	vmtracer "github.com/cosmos/evm/x/vm/tracer"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// Collector retains attempts, raw facts and current call outcomes in one
// execution journal. Session queries reference these same records.
type Collector interface {
	vmtracer.Journal
	Observe(vmtracer.Observer) (func(), error)
	ObservationBudget() uint64
}

// CollectorOptions configures optional call-boundary predicates and retention
// behavior for the transaction-trace collector.
type CollectorOptions struct {
	// StreamOnly disables retaining the observation slice in memory and keeps
	// only active call frames (O(call depth) memory). Observations() returns
	// nil in this mode; consumers receive all events via Observe(...) and can
	// still query CurrentCall() while a call is active.
	StreamOnly bool

	// SkipBalanceChanges omits the OnBalanceChange EVM hook when the consumer
	// does not need balance-delta diagnostics, avoiding callback dispatch,
	// big.Int allocations, and observation-budget consumption.
	SkipBalanceChanges bool

	// FullInputPredicate allows retaining full calldata (up to
	// MaxFullInputBytes) for specific authenticated call boundaries.
	FullInputPredicate func(depth int, caller, target common.Address, opcode byte, input []byte) bool

	// InputDigestPredicate computes a SHA-256 digest of the full input before
	// truncation and stores it in Observation.InputDigest.
	InputDigestPredicate func(depth int, caller, target common.Address, opcode byte) bool
}

// txTraceCollector owns the execution journal, including reverted attempts.
type txTraceCollector struct {
	events            []vmtracer.Observation
	calls             []observationCall
	activeFrames      []vmtracer.Observation
	stack             []uint64
	inputSlab         []byte
	subscribers       []observationSubscriber
	nextCall          uint64
	nextObservationID uint64
	nextSubscriber    uint64
	eventCount        uint64
	maxEvents         uint64
	budgetExceeded    bool
	skippedDepth      uint64
	opts              CollectorOptions
	code              func(common.Address) []byte
	err               error
	executionErr      error
	coverageFailed    bool
}

type observationCall struct {
	index            int
	parent           uint64
	depth            int
	opcode           byte
	executionAddress common.Address
	codeAddress      common.Address
	codeAddressKnown bool
	status           vmtracer.CallStatus
}

type observationSubscriber struct {
	id uint64
	fn vmtracer.Observer
}

const (
	DefaultObservationBudget uint64 = 100_000

	DefaultInputPrefixBytes = 4
	ERC20InputPrefixBytes   = 100
	MaxFullInputBytes       = 1 << 20

	inputSlabChunkSize = 4096
)

var (
	erc20TransferSelector     = []byte{0xa9, 0x05, 0x9c, 0xbb}
	erc20TransferFromSelector = []byte{0x23, 0xb8, 0x72, 0xdd}
	erc20TransferTopic        = common.HexToHash("0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef")
)

// NewCollector creates the default transaction-trace collector.
func NewCollector() Collector {
	c, _ := NewCollectorWithBudget(DefaultObservationBudget)
	return c
}

func NewCollectorWithBudget(budget uint64) (Collector, error) {
	return NewCollectorWithOptions(budget, CollectorOptions{})
}

func NewCollectorWithOptions(budget uint64, opts CollectorOptions) (Collector, error) {
	if budget == 0 {
		return nil, errors.New("collector requires a positive budget")
	}
	return &txTraceCollector{
		maxEvents: budget,
		opts:      opts,
	}, nil
}

// Hooks returns the EVM callbacks used by the collector.
func (c *txTraceCollector) Hooks() *tracing.Hooks {
	if c == nil {
		return nil
	}
	hooks := &tracing.Hooks{
		OnEnter: c.onEnter,
		OnExit:  c.onExit,
		OnLog: func(log *ethtypes.Log) {
			if c.budgetExceeded {
				return
			}
			c.emitObservation(captureLog(log))
		},
	}
	if !c.opts.SkipBalanceChanges {
		hooks.OnBalanceChange = func(addr common.Address, prev, next *big.Int, reason tracing.BalanceChangeReason) {
			if c.budgetExceeded {
				return
			}
			c.emitObservation(vmtracer.Observation{
				Kind:            vmtracer.BalanceChange,
				Target:          addr,
				PreviousBalance: prev,
				CurrentBalance:  next,
				BalanceReason:   reason,
			})
		}
	}
	return hooks
}

func (*txTraceCollector) TakeExecutionGas() uint64 { return 0 }

// FinalizeExecution leaves final checks to applications embedding the collector.
func (*txTraceCollector) FinalizeExecution(sdk.Context, *ethtypes.Receipt, error) error {
	return nil
}

func (c *txTraceCollector) Error() error {
	if c == nil {
		return nil
	}

	// A single cause must keep its ABI and gas classification. Only join
	// independent failures, not a collection error reported back by Observe.
	if c.err == nil || errors.Is(c.executionErr, c.err) {
		return c.executionErr
	}
	if c.executionErr == nil {
		return c.err
	}
	return errors.Join(c.err, c.executionErr)
}

// LatchError retains execution errors across EVM and observer rollback.
func (c *txTraceCollector) LatchError(err error) {
	if c != nil && c.executionErr == nil {
		c.executionErr = err
	}
}

// ExecutionError reports enforcement errors, including incomplete observation
// coverage while a policy observer is installed. Passive tracing errors alone
// do not change ordinary VM execution.
func (c *txTraceCollector) ExecutionError() error {
	if c == nil {
		return nil
	}

	if c.coverageFailed {
		return c.Error()
	}
	return c.executionErr
}

func (c *txTraceCollector) collectionError(err error) {
	if c == nil || err == nil {
		return
	}
	if c.err == nil {
		c.err = err
	}
	if len(c.subscribers) > 0 {
		c.coverageFailed = true
	}
}

func (c *txTraceCollector) LastObservationID() uint64 {
	if c == nil {
		return 0
	}

	return c.nextObservationID
}

// ObservationBudget returns the maximum number of raw observations this collector can store.
func (c *txTraceCollector) ObservationBudget() uint64 {
	if c == nil {
		return 0
	}

	return c.maxEvents
}

// SetCodeReader supplies the current StateDB code at call entry. Keeper binds
// it before execution, including state overrides and EIP-7702 authorizations.
func (c *txTraceCollector) SetCodeReader(reader func(common.Address) []byte) func() {
	if c == nil {
		return func() {}
	}

	previous := c.code
	c.code = reader

	return func() { c.code = previous }
}

func (c *txTraceCollector) callByID(id uint64) *observationCall {
	if id == 0 || id > uint64(len(c.calls)) {
		return nil
	}
	return &c.calls[id-1]
}

// status combines the local outcome with any enclosing rollback. Attempts
// remain stored; a later parent revert changes their effective status on read.
func (c *txTraceCollector) status(id uint64) vmtracer.CallStatus {
	f := c.callByID(id)
	if f == nil {
		return vmtracer.CallStatus{}
	}

	result := f.status
	for parent := f.parent; parent != 0; {
		p := c.callByID(parent)
		if p == nil {
			break
		}
		if p.status.Reverted {
			result.Reverted = true
			result.Success = false
			break
		}
		parent = p.parent
	}

	return result
}

// CurrentCall returns the active call's facts without requiring caller-side
// stack reconstruction. It does not infer AA evidence.
func (c *txTraceCollector) CurrentCall() (vmtracer.Observation, bool) {
	if c == nil || c.skippedDepth > 0 {
		return vmtracer.Observation{}, false
	}

	if c.opts.StreamOnly {
		if len(c.activeFrames) == 0 {
			return vmtracer.Observation{}, false
		}
		return cloneObservation(c.activeFrames[len(c.activeFrames)-1]), true
	}

	f := c.callByID(c.currentObservationCall())
	if f == nil || f.index >= len(c.events) {
		return vmtracer.Observation{}, false
	}

	e := cloneObservation(c.events[f.index])
	e.Status = c.status(e.CallID)

	return e, true
}

// Observe subscribes to the same observations stored in the journal. It can be
// installed at a precompile boundary; no separate collector or identity exists.
// Each subscriber receives its own copy of the observation data.
func (c *txTraceCollector) Observe(fn vmtracer.Observer) (func(), error) {
	if c == nil || fn == nil {
		return nil, errors.New("observations not enabled or nil observer")
	}

	if c.err != nil {
		c.coverageFailed = true
		return nil, c.err
	}

	c.nextSubscriber++
	id := c.nextSubscriber
	c.subscribers = append(c.subscribers, observationSubscriber{
		id: id,
		fn: fn,
	})

	return func() {
		for i, sub := range c.subscribers {
			if sub.id == id {
				c.subscribers = append(c.subscribers[:i], c.subscribers[i+1:]...)
				return
			}
		}
	}, nil
}

func (c *txTraceCollector) Observations() []vmtracer.Observation {
	if c == nil || c.opts.StreamOnly {
		return nil
	}

	out := make([]vmtracer.Observation, len(c.events))

	for i, e := range c.events {
		out[i] = cloneObservation(e)
		out[i].Status = c.status(e.CallID)
	}

	return out
}

func (c *txTraceCollector) currentObservationCall() uint64 {
	if c != nil {
		for _, v := range slices.Backward(c.stack) {
			if v != 0 {
				return v
			}
		}
	}

	return 0
}

func (c *txTraceCollector) emitObservation(e vmtracer.Observation) bool {
	if c == nil {
		return false
	}

	c.nextObservationID++
	if c.budgetExceeded {
		return false
	}
	if c.eventCount >= c.maxEvents {
		c.budgetExceeded = true
		c.collectionError(errors.New("raw observation budget exceeded"))
		return false
	}
	c.eventCount++

	e.ObservationID = c.nextObservationID
	if e.CallID == 0 {
		e.CallID = c.currentObservationCall()
	}

	if e.Kind != vmtracer.CallEnter {
		if c.opts.StreamOnly {
			if len(c.activeFrames) > 0 {
				enter := c.activeFrames[len(c.activeFrames)-1]
				if enter.CallID == e.CallID {
					e.ParentCallID = enter.ParentCallID
					e.Depth = enter.Depth
					e.ExecutionAddress = enter.ExecutionAddress
					e.CodeAddress = enter.CodeAddress
					e.CodeAddressKnown = enter.CodeAddressKnown
				}
			}
		} else if f := c.callByID(e.CallID); f != nil {
			e.ParentCallID = f.parent
			e.Depth = f.depth
			e.ExecutionAddress = f.executionAddress
			e.CodeAddress = f.codeAddress
			e.CodeAddressKnown = f.codeAddressKnown
		}
	}

	// While an observation is emitted live, no enclosing ancestor has exited or
	// reverted yet. CallExit already carries its local status from onExit; all
	// other live observations have an active zero status.
	if !c.opts.StreamOnly {
		e = cloneObservationValues(e)
		c.events = append(c.events, e)
	}

	switch len(c.subscribers) {
	case 0:
	case 1:
		sub := c.subscribers[0]
		// captureLog owns the payload, so a single stream-only subscriber can take it directly.
		if !c.opts.StreamOnly || e.Kind != vmtracer.Log {
			e = cloneObservation(e)
		}
		c.LatchError(sub.fn(e))
	default:
		subscribers := append([]observationSubscriber(nil), c.subscribers...)
		for _, sub := range subscribers {
			c.LatchError(sub.fn(cloneObservation(e)))
		}
	}
	return true
}

func (c *txTraceCollector) onEnter(depth int, typ byte, from, to common.Address, input []byte, gas uint64, value *big.Int) {
	if c == nil {
		return
	}
	if c.budgetExceeded {
		c.skippedDepth++
		return
	}

	// geth's SELFDESTRUCT enter/exit pair is synthetic, not a call.
	// Attribute the executed movement to the still-active enclosing call so the
	// exported call tree contains only CALL/CREATE-family entries.
	if typ == byte(vm.SELFDESTRUCT) {
		if c.currentObservationCall() == 0 {
			c.collectionError(errors.New("selfdestruct outside recorded call"))
		}

		if from != to && value != nil && value.Sign() > 0 {
			c.emitObservation(vmtracer.Observation{
				Kind:   vmtracer.NativeTransfer,
				From:   from,
				To:     to,
				Amount: value,
				Opcode: typ,
			})
		}

		c.stack = append(c.stack, 0)
		return
	}

	isERC20Call := isERC20TransferCall(typ, input)

	storedInput, inputTruncated, inputDigest, hasInputDigest := c.captureCallInput(depth, typ, from, to, input, isERC20Call)

	parent := c.currentObservationCall()
	c.nextCall++
	e := vmtracer.Observation{
		ObservationID:    c.nextObservationID + 1,
		Kind:             vmtracer.CallEnter,
		Depth:            depth,
		CallID:           c.nextCall,
		ParentCallID:     parent,
		Opcode:           typ,
		Caller:           from,
		Target:           to,
		ExecutionAddress: to,
		CodeAddress:      to,
		Input:            storedInput,
		InputTruncated:   inputTruncated,
		InputDigest:      inputDigest,
		HasInputDigest:   hasInputDigest,
		Gas:              gas,
		Value:            value,
	}

	if typ == byte(vm.DELEGATECALL) || typ == byte(vm.CALLCODE) {
		e.ExecutionAddress = from
	}

	switch {
	case typ == byte(vm.CREATE) || typ == byte(vm.CREATE2):
		e.CodeAddressKnown = true

	case c.code != nil:
		e.CodeAddressKnown = true
		if addr, ok := ethtypes.ParseDelegation(c.code(to)); ok {
			e.CodeAddress = addr
		}

	default:
		c.collectionError(errors.New("code reader unavailable at call entry"))
	}

	if c.opts.StreamOnly {
		c.activeFrames = append(c.activeFrames, cloneObservationValues(e))
	} else {
		c.calls = append(c.calls, observationCall{
			index:            len(c.events),
			parent:           parent,
			depth:            depth,
			opcode:           typ,
			executionAddress: e.ExecutionAddress,
			codeAddress:      e.CodeAddress,
			codeAddressKnown: e.CodeAddressKnown,
		})
	}
	c.stack = append(c.stack, e.CallID)
	if !c.emitObservation(e) {
		if c.opts.StreamOnly {
			c.activeFrames[len(c.activeFrames)-1] = vmtracer.Observation{}
			c.activeFrames = c.activeFrames[:len(c.activeFrames)-1]
		} else {
			c.calls = c.calls[:len(c.calls)-1]
		}
		c.nextCall--
		c.stack = c.stack[:len(c.stack)-1]
		c.skippedDepth++
		return
	}

	if isERC20Call {
		erc20Input := storedInput
		if len(erc20Input) > ERC20InputPrefixBytes {
			erc20Input = c.copySmallInput(erc20Input[:ERC20InputPrefixBytes])
		}
		c.emitObservation(vmtracer.Observation{
			Kind:           vmtracer.ERC20Call,
			Caller:         from,
			Target:         to,
			Input:          erc20Input,
			InputTruncated: len(erc20Input) < len(input),
			Opcode:         typ,
		})
	}
}

func (c *txTraceCollector) onExit(_ int, _ []byte, gas uint64, err error, reverted bool) {
	if c == nil {
		return
	}
	if c.skippedDepth > 0 {
		c.skippedDepth--
		return
	}

	if len(c.stack) > 0 && c.stack[len(c.stack)-1] == 0 {
		c.stack = c.stack[:len(c.stack)-1]
		return
	}

	id := c.currentObservationCall()
	if id == 0 {
		c.collectionError(errors.New("call exit without call"))
		return
	}

	status := vmtracer.CallStatus{
		Exited:   true,
		Success:  err == nil && !reverted,
		Reverted: reverted,
		Error:    err,
	}

	if c.opts.StreamOnly {
		top := len(c.activeFrames) - 1
		c.activeFrames[top].Status = status
		c.emitObservation(vmtracer.Observation{
			Kind:     vmtracer.CallExit,
			CallID:   id,
			Status:   status,
			Gas:      gas,
			Err:      err,
			Reverted: reverted,
		})
		c.activeFrames[top] = vmtracer.Observation{}
		c.activeFrames = c.activeFrames[:top]
		c.stack = c.stack[:len(c.stack)-1]
		return
	}

	f := c.callByID(id)
	f.status = status

	c.emitObservation(vmtracer.Observation{
		Kind:     vmtracer.CallExit,
		CallID:   id,
		Status:   status,
		Gas:      gas,
		Err:      err,
		Reverted: reverted,
	})

	if reverted && f.index < len(c.events) && f.depth > 1 {
		in := c.events[f.index].Input
		prefixLen := DefaultInputPrefixBytes
		if isERC20TransferCall(f.opcode, in) {
			prefixLen = ERC20InputPrefixBytes
		}
		if len(in) > prefixLen {
			c.events[f.index].Input = c.copySmallInput(in[:prefixLen])
			c.events[f.index].InputTruncated = true
		}
	}

	c.stack = c.stack[:len(c.stack)-1]
}

// RecordNativeTransfer is called only after the EVM Transfer function executes.
// Balance callbacks are separate facts and are never tuple-deduplicated or paired.
func (c *txTraceCollector) RecordNativeTransfer(from, to common.Address, value *big.Int) {
	if c == nil || c.budgetExceeded || value == nil || value.Sign() == 0 {
		return
	}

	var opcode byte
	if c.opts.StreamOnly {
		if len(c.activeFrames) == 0 {
			c.collectionError(errors.New("movement outside recorded call"))
			return
		}
		opcode = c.activeFrames[len(c.activeFrames)-1].Opcode
	} else {
		f := c.callByID(c.currentObservationCall())
		if f == nil {
			c.collectionError(errors.New("movement outside recorded call"))
			return
		}
		opcode = f.opcode
	}

	if opcode != byte(vm.CALL) && opcode != byte(vm.CREATE) && opcode != byte(vm.CREATE2) {
		c.collectionError(fmt.Errorf("movement in unsupported opcode %x", opcode))
		return
	}

	c.emitObservation(vmtracer.Observation{
		Kind:   vmtracer.NativeTransfer,
		From:   from,
		To:     to,
		Amount: value,
		Opcode: opcode,
	})
}

func isERC20TransferCall(opcode byte, input []byte) bool {
	return opcode == byte(vm.CALL) && len(input) >= 4 &&
		(bytes.Equal(input[:4], erc20TransferSelector) || bytes.Equal(input[:4], erc20TransferFromSelector))
}

func (c *txTraceCollector) captureCallInput(depth int, typ byte, from, to common.Address, input []byte, isERC20Call bool) ([]byte, bool, [32]byte, bool) {
	var inputDigest [32]byte
	hasInputDigest := false
	if c.opts.InputDigestPredicate != nil && len(input) <= MaxFullInputBytes && c.opts.InputDigestPredicate(depth, from, to, typ) {
		inputDigest = sha256.Sum256(input)
		hasInputDigest = true
	}

	switch {
	case c.opts.FullInputPredicate != nil &&
		c.opts.FullInputPredicate(depth, from, to, typ, input) &&
		len(input) <= MaxFullInputBytes:
		return bytes.Clone(input), false, inputDigest, hasInputDigest
	case isERC20Call:
		prefix := input[:min(len(input), ERC20InputPrefixBytes)]
		return c.copySmallInput(prefix), len(prefix) < len(input), inputDigest, hasInputDigest
	default:
		prefix := input[:min(len(input), DefaultInputPrefixBytes)]
		return c.copySmallInput(prefix), len(prefix) < len(input), inputDigest, hasInputDigest
	}
}

func (c *txTraceCollector) copySmallInput(src []byte) []byte {
	if src == nil {
		return nil
	}
	n := len(src)
	if n == 0 {
		return []byte{}
	}
	if len(c.inputSlab) < n {
		c.inputSlab = make([]byte, inputSlabChunkSize)
	}
	out := c.inputSlab[:n:n]
	copy(out, src)
	c.inputSlab = c.inputSlab[n:]
	return out
}

func captureLog(log *ethtypes.Log) vmtracer.Observation {
	if log == nil {
		return vmtracer.Observation{Kind: vmtracer.Log}
	}
	l := *log
	l.Topics = append([]common.Hash(nil), log.Topics...)
	if len(log.Topics) == 3 && log.Topics[0] == erc20TransferTopic && len(log.Data) == 32 {
		l.Data = bytes.Clone(log.Data)
		return vmtracer.Observation{
			Kind: vmtracer.Log,
			Log:  &l,
		}
	}
	digest := sha256.Sum256(log.Data)
	l.Data = nil
	return vmtracer.Observation{
		Kind:             vmtracer.Log,
		Log:              &l,
		LogDataDigest:    digest,
		HasLogDataDigest: true,
	}
}

func cloneObservationValues(e vmtracer.Observation) vmtracer.Observation {
	if e.Value != nil {
		e.Value = new(big.Int).Set(e.Value)
	}
	if e.PreviousBalance != nil {
		e.PreviousBalance = new(big.Int).Set(e.PreviousBalance)
	}
	if e.CurrentBalance != nil {
		e.CurrentBalance = new(big.Int).Set(e.CurrentBalance)
	}
	if e.Amount != nil {
		e.Amount = new(big.Int).Set(e.Amount)
	}
	if e.UserOperation != nil {
		u := *e.UserOperation
		e.UserOperation = &u
	}
	return e
}

func cloneObservation(e vmtracer.Observation) vmtracer.Observation {
	e = cloneObservationValues(e)
	e.Input = bytes.Clone(e.Input)
	if e.Log != nil {
		l := *e.Log
		l.Topics = append([]common.Hash(nil), l.Topics...)
		l.Data = bytes.Clone(l.Data)
		e.Log = &l
	}
	return e
}
