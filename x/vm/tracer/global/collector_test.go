package global

import (
	"bytes"
	"crypto/sha256"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	vmtracer "github.com/cosmos/evm/x/vm/tracer"
)

func transferLog(asset, from, to common.Address, amount int64) *ethtypes.Log {
	return &ethtypes.Log{
		Address: asset,
		Topics:  []common.Hash{crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)")), common.BytesToHash(from.Bytes()), common.BytesToHash(to.Bytes())},
		Data:    common.LeftPadBytes(big.NewInt(amount).Bytes(), 32),
	}
}

func TestRequestsNativeTransfersAndLogsStayDistinct(t *testing.T) {
	m, c := rawManager(t, 100)
	from, to, token := common.HexToAddress("0xaa"), common.HexToAddress("0xbb"), common.HexToAddress("0xcc")
	input := append([]byte{0xa9, 5, 0x9c, 0xbb}, common.LeftPadBytes(to.Bytes(), 32)...)
	input = append(input, common.LeftPadBytes(big.NewInt(7).Bytes(), 32)...)
	m.Hooks().OnEnter(0, byte(vm.CALL), from, token, input, 100, big.NewInt(7))
	m.RecordNativeTransfer(from, to, big.NewInt(7))
	log := transferLog(token, from, to, 7)
	m.Hooks().OnLog(log)
	m.Hooks().OnLog(log)
	m.Hooks().OnExit(0, nil, 0, vm.ErrExecutionReverted, true)
	facts := c.Observations()
	kinds := []vmtracer.ObservationKind{vmtracer.CallEnter, vmtracer.ERC20Call, vmtracer.NativeTransfer, vmtracer.Log, vmtracer.Log, vmtracer.CallExit}
	require.Len(t, facts, len(kinds))
	for i, e := range facts {
		require.Equal(t, kinds[i], e.Kind)
		require.Equal(t, uint64(i+1), e.ObservationID)
		require.Equal(t, uint64(1), e.CallID)
		require.True(t, e.Status.Reverted)
	}
	require.Equal(t, input, facts[1].Input)
	require.Equal(t, from, facts[1].Caller)
	require.Equal(t, token, facts[1].Target)
	require.Equal(t, from, facts[2].From)
	require.Equal(t, to, facts[2].To)
	require.Equal(t, int64(7), facts[2].Amount.Int64())
	require.NotEqual(t, facts[3].ObservationID, facts[4].ObservationID)
	assertMarooTraceStructure(t, facts)
	facts[1].Input[0] = 0
	facts[2].Amount.SetInt64(99)
	facts[3].Log.Data[0] = 99
	input[0] = 0
	log.Data[0] = 99
	require.Equal(t, byte(0xa9), c.Observations()[1].Input[0])
	require.Equal(t, int64(7), c.Observations()[2].Amount.Int64())
	require.Equal(t, byte(0), c.Observations()[3].Log.Data[0])
	require.NoError(t, c.Error())
}

func TestTokenAnnotationsOnlyBelongToCalls(t *testing.T) {
	for _, op := range []vm.OpCode{vm.CALL, vm.DELEGATECALL, vm.CALLCODE, vm.STATICCALL, vm.CREATE, vm.CREATE2} {
		t.Run(op.String(), func(t *testing.T) {
			m, c := rawManager(t, 100)
			input := []byte{0xa9, 5, 0x9c, 0xbb}
			m.Hooks().OnEnter(0, byte(op), common.Address{}, common.Address{}, input, 100, big.NewInt(7))
			m.Hooks().OnExit(0, nil, 0, nil, false)
			facts := c.Observations()
			count := 2
			if op == vm.CALL {
				count = 3
				require.Equal(t, vmtracer.ERC20Call, facts[1].Kind)
				require.Equal(t, input, facts[1].Input)
			}
			require.Len(t, facts, count)
			require.Empty(t, nativeRecords(facts))
			require.NoError(t, c.Error())
			assertMarooTraceStructure(t, facts)
		})
	}
}

func TestLogsRemainUninterpreted(t *testing.T) {
	m, c := rawManager(t, 100)
	from, to, token := common.HexToAddress("0xaa"), common.HexToAddress("0xbb"), common.HexToAddress("0xcc")
	m.Hooks().OnEnter(0, byte(vm.CALL), from, token, nil, 100, nil)
	malformed := transferLog(token, from, to, 7)
	malformed.Data = []byte{7}
	nonfungible := transferLog(token, from, to, 7)
	nonfungible.Topics = append(nonfungible.Topics, common.HexToHash("0x1"))
	nonfungible.Data = nil
	logs := []*ethtypes.Log{transferLog(token, from, to, 7), malformed, nonfungible, ethtypes.EthTransferLog(from, to, uint256.NewInt(7)), transferLog(token, common.Address{}, to, 5), transferLog(token, to, common.Address{}, 3)}
	for _, log := range logs {
		m.Hooks().OnLog(log)
	}
	m.Hooks().OnExit(0, nil, 0, nil, false)
	facts := c.Observations()
	require.Len(t, facts, len(logs)+2)
	require.Empty(t, nativeRecords(facts))
	for i, log := range logs {
		require.Equal(t, vmtracer.Log, facts[i+1].Kind)
		require.Equal(t, log.Address, facts[i+1].Log.Address)
		require.Equal(t, log.Topics, facts[i+1].Log.Topics)
		if len(log.Topics) == 3 && log.Topics[0] == erc20TransferTopic && len(log.Data) == 32 {
			require.Equal(t, log.Data, facts[i+1].Log.Data)
			require.False(t, facts[i+1].HasLogDataDigest)
		} else {
			require.Nil(t, facts[i+1].Log.Data)
			require.True(t, facts[i+1].HasLogDataDigest)
			require.Equal(t, sha256.Sum256(log.Data), facts[i+1].LogDataDigest)
		}
	}
	require.NoError(t, c.Error())
	assertMarooTraceStructure(t, facts)
}

func TestSelfDestructMovementUsesEnclosingCall(t *testing.T) {
	m, c := rawManager(t, 100)
	from, to := common.HexToAddress("0xaa"), common.HexToAddress("0xbb")
	m.Hooks().OnEnter(0, byte(vm.CALL), to, from, nil, 100, nil)
	m.Hooks().OnEnter(1, byte(vm.SELFDESTRUCT), from, to, nil, 0, big.NewInt(7))
	m.Hooks().OnExit(1, nil, 0, nil, false)
	call, ok := c.CurrentCall()
	require.True(t, ok)
	require.Equal(t, uint64(1), call.CallID)
	m.Hooks().OnExit(0, nil, 0, nil, false)
	facts := c.Observations()
	require.Len(t, facts, 3)
	require.Equal(t, vmtracer.NativeTransfer, facts[1].Kind)
	require.Equal(t, byte(vm.SELFDESTRUCT), facts[1].Opcode)
	require.Equal(t, uint64(1), facts[1].CallID)
	require.Equal(t, from, facts[1].From)
	require.Equal(t, to, facts[1].To)
	require.NoError(t, c.Error())
	assertMarooTraceStructure(t, facts)
}

func TestCurrentCallStatusDuringCallExit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		streamOnly bool
	}{
		{name: "retained"},
		{name: "stream_only", streamOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Setup: Read the active frame while each exit is being delivered.
			c, err := NewCollectorWithOptions(DefaultObservationBudget, CollectorOptions{StreamOnly: tc.streamOnly})
			require.NoError(t, err)
			restore := c.SetCodeReader(func(common.Address) []byte { return nil })
			var statuses []vmtracer.CallStatus
			unsubscribe, err := c.Observe(func(e vmtracer.Observation) error {
				if e.Kind == vmtracer.CallExit {
					current, ok := c.CurrentCall()
					require.True(t, ok)
					require.Equal(t, e.CallID, current.CallID)
					require.Equal(t, e.Status, current.Status)
					statuses = append(statuses, current.Status)
				}
				return nil
			})
			require.NoError(t, err)

			// Cleanup: Remove the observer and restore the code reader.
			t.Cleanup(restore)
			t.Cleanup(unsubscribe)

			// Test: The parent handles its child's revert and succeeds.
			hooks := c.Hooks()
			hooks.OnEnter(0, byte(vm.CALL), common.Address{}, common.Address{}, nil, 1000, nil)
			hooks.OnEnter(1, byte(vm.CALL), common.Address{}, common.Address{}, nil, 500, nil)
			hooks.OnExit(1, nil, 100, vm.ErrExecutionReverted, true)
			hooks.OnExit(0, nil, 200, nil, false)

			// Assert: Each frame reports its own outcome before it leaves the stack.
			require.NoError(t, c.Error())
			require.Equal(t, []vmtracer.CallStatus{
				{Exited: true, Reverted: true, Error: vm.ErrExecutionReverted},
				{Exited: true, Success: true},
			}, statuses)
			_, active := c.CurrentCall()
			require.False(t, active)
		})
	}
}

func TestCollectorErrorsAreSeparateFromEnforcement(t *testing.T) {
	c := NewCollector()
	c.Hooks().OnEnter(0, byte(vm.CALL), common.Address{}, common.Address{}, nil, 100, nil)
	require.ErrorContains(t, c.Error(), "code reader")
	require.NoError(t, c.ExecutionError())
	rejection := vm.ErrExecutionReverted
	c.LatchError(rejection)
	require.ErrorIs(t, c.ExecutionError(), rejection)
	c.Hooks().OnBalanceChange(common.Address{}, big.NewInt(1), big.NewInt(2), tracing.BalanceChangeTransfer)
	c.Hooks().OnExit(0, nil, 0, nil, false)
	require.ErrorIs(t, c.Error(), rejection)
}

func TestCollectorObservationBudgetNilReceiver(t *testing.T) {
	var c *txTraceCollector
	require.Zero(t, c.ObservationBudget())
}

func TestCollectorObservationBudgetBoundary(t *testing.T) {
	const budget = 2
	for _, name := range []string{"passive", "policy observer"} {
		t.Run(name, func(t *testing.T) {
			// Setup: Use the same explicit cap for passive and policy collection.
			_, c := rawManager(t, budget)
			var observed []uint64
			if name == "policy observer" {
				unsubscribe, err := c.Observe(func(event vmtracer.Observation) error {
					observed = append(observed, event.ObservationID)
					return nil
				})
				require.NoError(t, err)
				// Cleanup: Remove the policy observer after this subtest.
				t.Cleanup(unsubscribe)
			}

			// Test: Fill the journal exactly to its configured cap.
			for i := 0; i < budget; i++ {
				c.Hooks().OnLog(&ethtypes.Log{})
			}
			atLimit := c.Observations()

			// Assertion: Reaching the cap preserves every record and raises no error.
			require.Equal(t, uint64(budget), c.ObservationBudget())
			require.Len(t, atLimit, budget)
			require.NoError(t, c.Error())
			require.NoError(t, c.ExecutionError())

			// Test: Submit one observation beyond the cap.
			c.Hooks().OnLog(&ethtypes.Log{})

			// Assertion: Overflow preserves the journal and rejects execution only with a policy observer.
			require.Equal(t, atLimit, c.Observations())
			require.ErrorContains(t, c.Error(), "raw observation budget exceeded")
			if name == "policy observer" {
				require.ErrorContains(t, c.ExecutionError(), "raw observation budget exceeded")
				require.Equal(t, []uint64{1, 2}, observed)
			} else {
				require.NoError(t, c.ExecutionError())
			}
		})
	}
}

func nativeRecords(events []vmtracer.Observation) []vmtracer.Observation {
	var out []vmtracer.Observation
	for _, e := range events {
		if e.Kind == vmtracer.NativeTransfer {
			out = append(out, e)
		}
	}
	return out
}

// Mirror the consumer's structural requirements: one request annotation per
// CALL call, identical calldata, active-call ownership and distinct nonzero
// observation IDs. The adapter can retain every ID instead of synthesizing one.
func assertMarooTraceStructure(t *testing.T, events []vmtracer.Observation) {
	t.Helper()
	calls := map[uint64]vmtracer.Observation{}
	annotated := map[uint64]bool{}
	seen := map[uint64]bool{}
	var stack []uint64
	for _, e := range events {
		require.NotZero(t, e.ObservationID)
		require.False(t, seen[e.ObservationID])
		seen[e.ObservationID] = true
		if e.Kind == vmtracer.BalanceChange {
			continue
		} // diagnostic, not an asset observation
		if e.Kind == vmtracer.CallEnter {
			parent := uint64(0)
			if len(stack) > 0 {
				parent = stack[len(stack)-1]
			}
			require.Equal(t, parent, e.ParentCallID)
			require.Contains(t, []byte{byte(vm.CALL), byte(vm.DELEGATECALL), byte(vm.CALLCODE), byte(vm.STATICCALL), byte(vm.CREATE), byte(vm.CREATE2)}, e.Opcode)
			calls[e.CallID] = e
			stack = append(stack, e.CallID)
			continue
		}
		require.NotEmpty(t, stack)
		require.Equal(t, stack[len(stack)-1], e.CallID)
		switch e.Kind {
		case vmtracer.ERC20Call:
			enter := calls[e.CallID]
			require.Equal(t, byte(vm.CALL), enter.Opcode)
			require.False(t, annotated[e.CallID])
			annotated[e.CallID] = true
			require.Equal(t, enter.Caller, e.Caller)
			require.Equal(t, enter.Target, e.Target)
			require.True(t, bytes.Equal(enter.Input, e.Input))
		case vmtracer.NativeTransfer:
			require.NotNil(t, e.Amount)
		case vmtracer.Log:
			require.NotNil(t, e.Log)
		case vmtracer.CallExit:
			stack = stack[:len(stack)-1]
		default:
			t.Fatalf("unsupported input kind %s", e.Kind)
		}
	}
	require.Empty(t, stack)
}

func TestCompactCollectorBoundsPayloads(t *testing.T) {
	entryPoint := common.HexToAddress("0xee")
	sender := common.HexToAddress("0xaa")
	target := common.HexToAddress("0xbb")
	token := common.HexToAddress("0xcc")

	c, err := NewCollectorWithOptions(DefaultObservationBudget, CollectorOptions{
		FullInputPredicate: func(depth int, caller, _ common.Address, opcode byte, _ []byte) bool {
			return depth == 1 && caller == entryPoint && opcode == byte(vm.CALL)
		},
		InputDigestPredicate: func(depth int, caller, _ common.Address, _ byte) bool {
			return depth == 3 && caller == entryPoint
		},
	})
	require.NoError(t, err)
	c.SetCodeReader(func(common.Address) []byte { return nil })

	largePayload := bytes.Repeat([]byte{0x42}, 1<<20) // 1 MiB
	largeOutput := bytes.Repeat([]byte{0x99}, 1<<20)  // 1 MiB

	// depth 0: ordinary call with 1 MiB input -> truncated to 4B; 1 MiB output -> nil
	genericInput := append([]byte{0x12, 0x34, 0x56, 0x78}, largePayload...)
	c.Hooks().OnEnter(0, byte(vm.CALL), sender, entryPoint, genericInput, 1_000_000, nil)

	// depth 1: FullInputPredicate matches -> full input preserved (<= 1 MiB)
	innerInput := append([]byte{0xde, 0xad, 0xbe, 0xef}, bytes.Repeat([]byte{0x11}, 512)...)
	c.Hooks().OnEnter(1, byte(vm.CALL), entryPoint, entryPoint, innerInput, 900_000, nil)

	// depth 2: ERC-20 transferFrom with 1 MiB input -> truncated to 100B
	erc20Input := append([]byte{0x23, 0xb8, 0x72, 0xdd}, largePayload...)
	c.Hooks().OnEnter(2, byte(vm.CALL), entryPoint, token, erc20Input, 800_000, nil)

	// Logs: 1 MiB generic log -> Data=nil + SHA-256 digest; 3-topic ERC-20 Transfer -> 32B preserved
	genericLog := &ethtypes.Log{
		Address: target,
		Topics:  []common.Hash{common.HexToHash("0x1234")},
		Data:    largePayload,
	}
	c.Hooks().OnLog(genericLog)
	erc20Log := transferLog(token, sender, target, 42)
	c.Hooks().OnLog(erc20Log)

	// depth 3: InputDigestPredicate matches -> 4B Input + SHA-256 of full input
	execCalldata := append([]byte{0xaa, 0xbb, 0xcc, 0xdd}, bytes.Repeat([]byte{0x77}, 300)...)
	c.Hooks().OnEnter(3, byte(vm.CALL), entryPoint, sender, execCalldata, 500_000, nil)
	c.Hooks().OnExit(3, largeOutput, 100, vm.ErrExecutionReverted, true) // reverted depth > 1 releases Input

	c.Hooks().OnExit(2, largeOutput, 200, nil, false)
	c.Hooks().OnExit(1, largeOutput, 300, nil, false)
	c.Hooks().OnExit(0, largeOutput, 400, nil, false)

	facts := c.Observations()
	require.NoError(t, c.Error())

	// 0: depth 0 CallEnter -> 4B
	require.Equal(t, vmtracer.CallEnter, facts[0].Kind)
	require.Equal(t, genericInput[:DefaultInputPrefixBytes], facts[0].Input)
	require.False(t, facts[0].HasInputDigest)

	// 1: depth 1 CallEnter -> full input via FullInputPredicate
	require.Equal(t, vmtracer.CallEnter, facts[1].Kind)
	require.Equal(t, innerInput, facts[1].Input)

	// 2: depth 2 ERC-20 CallEnter -> 100B, 3: ERC20Call -> 100B
	require.Equal(t, vmtracer.CallEnter, facts[2].Kind)
	require.Equal(t, erc20Input[:ERC20InputPrefixBytes], facts[2].Input)
	require.Equal(t, vmtracer.ERC20Call, facts[3].Kind)
	require.Equal(t, erc20Input[:ERC20InputPrefixBytes], facts[3].Input)

	// 4: generic 1 MiB log -> Data nil + SHA-256 digest
	require.Equal(t, vmtracer.Log, facts[4].Kind)
	require.Nil(t, facts[4].Log.Data)
	require.True(t, facts[4].HasLogDataDigest)
	require.Equal(t, sha256.Sum256(largePayload), facts[4].LogDataDigest)

	// 5: ERC-20 Transfer 32B log -> preserved
	require.Equal(t, vmtracer.Log, facts[5].Kind)
	require.Equal(t, erc20Log.Data, facts[5].Log.Data)
	require.False(t, facts[5].HasLogDataDigest)

	// 6: depth 3 CallEnter -> reverted keeps bounded 4B selector and InputDigest
	require.Equal(t, vmtracer.CallEnter, facts[6].Kind)
	require.Equal(t, execCalldata[:DefaultInputPrefixBytes], facts[6].Input)
	require.True(t, facts[6].HasInputDigest)
	require.Equal(t, sha256.Sum256(execCalldata), facts[6].InputDigest)

	// All CallExit observations drop Output
	for _, f := range facts {
		if f.Kind == vmtracer.CallExit {
			require.Nil(t, f.Output)
		}
	}
}

func TestRevertedNestedCallsPreserveBoundedInputPrefix(t *testing.T) {
	caller := common.HexToAddress("0xaa")
	target := common.HexToAddress("0xbb")
	token := common.HexToAddress("0xcc")

	c, err := NewCollectorWithOptions(DefaultObservationBudget, CollectorOptions{
		FullInputPredicate: func(depth int, _, _ common.Address, _ byte, _ []byte) bool {
			return depth == 2
		},
	})
	require.NoError(t, err)
	c.SetCodeReader(func(common.Address) []byte { return nil })

	largeTail := bytes.Repeat([]byte{0x5a}, 512)
	erc20Input := append([]byte{0x23, 0xb8, 0x72, 0xdd}, largeTail...)
	genericInput := append([]byte{0xde, 0xad, 0xbe, 0xef}, largeTail...)

	hooks := c.Hooks()
	hooks.OnEnter(0, byte(vm.CALL), caller, target, []byte{0x01, 0x02, 0x03, 0x04}, 1_000_000, nil)
	hooks.OnEnter(1, byte(vm.CALL), target, caller, []byte{0x05, 0x06, 0x07, 0x08}, 800_000, nil)

	// Reverted depth-2 ERC-20 call: full input released down to 100B prefix, matching ERC20Call.Input.
	hooks.OnEnter(2, byte(vm.CALL), caller, token, erc20Input, 300_000, nil)
	hooks.OnExit(2, nil, 100_000, vm.ErrExecutionReverted, true)

	// Reverted depth-2 generic call: full input released down to 4B selector.
	hooks.OnEnter(2, byte(vm.CALL), caller, target, genericInput, 300_000, nil)
	hooks.OnExit(2, nil, 100_000, vm.ErrExecutionReverted, true)

	hooks.OnExit(1, nil, 400_000, nil, false)
	hooks.OnExit(0, nil, 500_000, nil, false)

	facts := c.Observations()
	require.NoError(t, c.Error())
	assertMarooTraceStructure(t, facts)

	// facts[2] = ERC-20 CallEnter, facts[3] = ERC20Call, facts[5] = generic CallEnter
	raw := c.(*txTraceCollector)
	require.Equal(t, vmtracer.CallEnter, facts[2].Kind)
	require.Equal(t, erc20Input[:ERC20InputPrefixBytes], facts[2].Input)
	require.Equal(t, ERC20InputPrefixBytes, cap(raw.events[2].Input))
	require.True(t, facts[2].InputTruncated)
	require.Equal(t, vmtracer.ERC20Call, facts[3].Kind)
	require.Equal(t, facts[2].Input, facts[3].Input)
	require.Equal(t, ERC20InputPrefixBytes, cap(raw.events[3].Input), "ERC20Call must not retain large backing array")
	require.True(t, facts[3].InputTruncated)

	require.Equal(t, vmtracer.CallEnter, facts[5].Kind)
	require.Equal(t, genericInput[:DefaultInputPrefixBytes], facts[5].Input)
	require.True(t, facts[5].InputTruncated)

	// InputDigestPredicate must skip inputs larger than MaxFullInputBytes.
	cDigest, err := NewCollectorWithOptions(DefaultObservationBudget, CollectorOptions{
		InputDigestPredicate: func(int, common.Address, common.Address, byte) bool { return true },
	})
	require.NoError(t, err)
	cDigest.SetCodeReader(func(common.Address) []byte { return nil })
	oversized := make([]byte, MaxFullInputBytes+1)
	cDigest.Hooks().OnEnter(0, byte(vm.CALL), caller, target, oversized, 100_000, nil)
	cDigest.Hooks().OnExit(0, nil, 10_000, nil, false)
	digestFacts := cDigest.Observations()
	require.False(t, digestFacts[0].HasInputDigest)
	require.True(t, digestFacts[0].InputTruncated)
}

func TestStreamOnlyCollectorDeliversEventsWithoutRetainingJournal(t *testing.T) {
	c, err := NewCollectorWithOptions(10, CollectorOptions{StreamOnly: true})
	require.NoError(t, err)
	c.SetCodeReader(func(common.Address) []byte { return nil })

	var streamed []vmtracer.Observation
	var observedCurrent vmtracer.Observation
	var hasCurrent bool
	unsub, err := c.Observe(func(e vmtracer.Observation) error {
		streamed = append(streamed, e)
		if e.Kind == vmtracer.NativeTransfer {
			observedCurrent, hasCurrent = c.CurrentCall()
		}
		return nil
	})
	require.NoError(t, err)
	defer unsub()

	from, to, token := common.HexToAddress("0xaa"), common.HexToAddress("0xbb"), common.HexToAddress("0xcc")
	c.Hooks().OnEnter(0, byte(vm.CALL), from, token, []byte{0xa9, 0x05, 0x9c, 0xbb}, 1000, big.NewInt(5))
	c.RecordNativeTransfer(from, to, big.NewInt(5))
	c.Hooks().OnEnter(1, byte(vm.SELFDESTRUCT), token, to, nil, 0, big.NewInt(2))
	c.Hooks().OnExit(1, nil, 0, nil, false)
	c.Hooks().OnLog(transferLog(token, from, to, 9))
	c.Hooks().OnExit(0, nil, 500, vm.ErrExecutionReverted, true)

	require.NoError(t, c.Error())
	require.Nil(t, c.Observations())
	require.True(t, hasCurrent)
	require.Equal(t, uint64(1), observedCurrent.CallID)
	require.Equal(t, token, observedCurrent.Target)

	_, activeAfterExit := c.CurrentCall()
	require.False(t, activeAfterExit)

	raw := c.(*txTraceCollector)
	require.Empty(t, raw.events)
	require.Empty(t, raw.calls)
	require.Empty(t, raw.activeFrames)

	kinds := []vmtracer.ObservationKind{
		vmtracer.CallEnter,
		vmtracer.ERC20Call,
		vmtracer.NativeTransfer,
		vmtracer.NativeTransfer, // SELFDESTRUCT
		vmtracer.Log,
		vmtracer.CallExit,
	}
	require.Len(t, streamed, len(kinds))
	for i, kind := range kinds {
		require.Equal(t, kind, streamed[i].Kind)
		require.Equal(t, uint64(1), streamed[i].CallID)
		require.Equal(t, token, streamed[i].ExecutionAddress)
	}
	require.True(t, streamed[len(streamed)-1].Status.Reverted)
	require.False(t, streamed[0].Status.Reverted)

	// Enforce observation budget even without retaining c.events.
	capped, err := NewCollectorWithOptions(2, CollectorOptions{StreamOnly: true})
	require.NoError(t, err)
	capped.SetCodeReader(func(common.Address) []byte { return nil })
	_, err = capped.Observe(func(vmtracer.Observation) error { return nil })
	require.NoError(t, err)
	capped.Hooks().OnEnter(0, byte(vm.CALL), from, to, nil, 100, nil)
	capped.Hooks().OnLog(&ethtypes.Log{Address: to})
	capped.Hooks().OnLog(&ethtypes.Log{Address: to}) // exceeds budget=2
	capped.Hooks().OnExit(0, nil, 0, nil, false)
	require.ErrorContains(t, capped.ExecutionError(), "raw observation budget exceeded")
}

func TestCollectorKeepsParentFrameWhenChildIsSkipped(t *testing.T) {
	for _, tc := range []struct {
		name       string
		streamOnly bool
	}{
		{name: "retained"},
		{name: "stream only", streamOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewCollectorWithOptions(1, CollectorOptions{StreamOnly: tc.streamOnly})
			require.NoError(t, err)
			c.SetCodeReader(func(common.Address) []byte { return nil })
			hooks := c.Hooks()
			caller, parent, child := common.HexToAddress("0xaa"), common.HexToAddress("0xbb"), common.HexToAddress("0xcc")
			hooks.OnEnter(0, byte(vm.CALL), caller, parent, nil, 1000, nil)
			hooks.OnEnter(1, byte(vm.CALL), parent, child, nil, 500, nil)
			hooks.OnEnter(2, byte(vm.SELFDESTRUCT), child, caller, nil, 0, big.NewInt(1))
			hooks.OnExit(2, nil, 0, nil, false)
			_, active := c.CurrentCall()
			require.False(t, active)

			hooks.OnExit(1, nil, 100, vm.ErrExecutionReverted, true)
			current, active := c.CurrentCall()
			require.True(t, active)
			require.Equal(t, parent, current.Target)
			require.False(t, current.Status.Exited)

			hooks.OnExit(0, nil, 300, nil, false)
			_, active = c.CurrentCall()
			require.False(t, active)
			require.ErrorContains(t, c.Error(), "raw observation budget exceeded")
			if !tc.streamOnly {
				observations := c.Observations()
				require.Len(t, observations, 1)
				require.Equal(t, vmtracer.CallStatus{Exited: true, Success: true}, observations[0].Status)
			}
		})
	}
}

func TestSingleSubscriberSnapshotSemantics(t *testing.T) {
	c, err := NewCollectorWithOptions(DefaultObservationBudget, CollectorOptions{StreamOnly: true})
	require.NoError(t, err)
	c.SetCodeReader(func(common.Address) []byte { return nil })

	secondCalls := 0
	var unsubFirst func()
	firstCalls := 0
	unsubFirst, err = c.Observe(func(vmtracer.Observation) error {
		firstCalls++
		unsubFirst()
		_, err := c.Observe(func(vmtracer.Observation) error {
			secondCalls++
			return nil
		})
		return err
	})
	require.NoError(t, err)

	c.Hooks().OnEnter(0, byte(vm.CALL), common.HexToAddress("0x1"), common.HexToAddress("0x2"), nil, 100, nil)
	require.Equal(t, 1, firstCalls)
	require.Equal(t, 0, secondCalls, "subscriber added mid-dispatch must not see current event")

	c.Hooks().OnExit(0, nil, 50, nil, false)
	require.Equal(t, 1, firstCalls)
	require.Equal(t, 1, secondCalls)
}

func TestSubscriberMutationsAreIsolated(t *testing.T) {
	for _, tc := range []struct {
		name       string
		streamOnly bool
	}{
		{name: "retained"},
		{name: "stream only", streamOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewCollectorWithOptions(10, CollectorOptions{StreamOnly: tc.streamOnly})
			require.NoError(t, err)
			c.SetCodeReader(func(common.Address) []byte { return nil })
			_, err = c.Observe(func(e vmtracer.Observation) error {
				switch e.Kind {
				case vmtracer.CallEnter:
					e.Input[0] = 0xff
				case vmtracer.Log:
					e.Log.Address = common.Address{}
					e.Log.Topics[0] = common.Hash{}
					e.Log.Data[0] = 0xff
				}
				return nil
			})
			require.NoError(t, err)

			from, to := common.HexToAddress("0xaa"), common.HexToAddress("0xbb")
			input := []byte{1, 2, 3, 4}
			hooks := c.Hooks()
			hooks.OnEnter(0, byte(vm.CALL), from, to, input, 1000, nil)
			current, ok := c.CurrentCall()
			require.True(t, ok)
			require.Equal(t, input, current.Input)

			var received []vmtracer.Observation
			_, err = c.Observe(func(e vmtracer.Observation) error {
				received = append(received, e)
				return nil
			})
			require.NoError(t, err)
			hooks.OnEnter(1, byte(vm.CALL), to, from, input, 500, nil)
			log := transferLog(to, from, to, 3)
			hooks.OnLog(log)
			hooks.OnExit(1, nil, 100, nil, false)
			hooks.OnExit(0, nil, 200, nil, false)

			require.Len(t, received, 4)
			require.Equal(t, input, received[0].Input)
			require.Equal(t, log, received[1].Log)
			if !tc.streamOnly {
				observations := c.Observations()
				require.Len(t, observations, 5)
				require.Equal(t, input, observations[0].Input)
				require.Equal(t, input, observations[1].Input)
				require.Equal(t, log, observations[2].Log)
			}
		})
	}
}

func TestSingleStreamSubscriberOwnsLogPayload(t *testing.T) {
	c, err := NewCollectorWithOptions(10, CollectorOptions{StreamOnly: true})
	require.NoError(t, err)
	c.SetCodeReader(func(common.Address) []byte { return nil })
	var received []*ethtypes.Log
	_, err = c.Observe(func(e vmtracer.Observation) error {
		if e.Kind == vmtracer.Log {
			received = append(received, e.Log)
			marker := byte(len(received) & 0xff)
			e.Log.Data[0] = marker
			e.Log.Topics[0] = common.Hash{marker}
		}
		return nil
	})
	require.NoError(t, err)

	from, to := common.HexToAddress("0xaa"), common.HexToAddress("0xbb")
	log := transferLog(to, from, to, 7)
	originalTopic := log.Topics[0]
	hooks := c.Hooks()
	hooks.OnEnter(0, byte(vm.CALL), from, to, nil, 1000, nil)
	hooks.OnLog(log)
	hooks.OnLog(log)
	hooks.OnExit(0, nil, 500, nil, false)

	require.Len(t, received, 2)
	require.Equal(t, byte(1), received[0].Data[0])
	require.Equal(t, byte(2), received[1].Data[0])
	require.Equal(t, common.Hash{1}, received[0].Topics[0])
	require.Equal(t, common.Hash{2}, received[1].Topics[0])
	require.Equal(t, byte(0), log.Data[0])
	require.Equal(t, originalTopic, log.Topics[0])
	require.NoError(t, c.Error())
}

func TestSkipBalanceChangesAndInputSlabIsolation(t *testing.T) {
	c, err := NewCollectorWithOptions(DefaultObservationBudget, CollectorOptions{
		StreamOnly:         true,
		SkipBalanceChanges: true,
	})
	require.NoError(t, err)
	c.SetCodeReader(func(common.Address) []byte { return nil })
	require.Nil(t, c.Hooks().OnBalanceChange)

	var inputs [][]byte
	_, err = c.Observe(func(e vmtracer.Observation) error {
		if e.Kind == vmtracer.CallEnter {
			inputs = append(inputs, e.Input)
		}
		return nil
	})
	require.NoError(t, err)

	a := []byte{0x11, 0x22, 0x33, 0x44, 0x55}
	b := []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee}
	hooks := c.Hooks()
	hooks.OnEnter(0, byte(vm.CALL), common.Address{}, common.Address{}, a, 100, nil)
	hooks.OnEnter(1, byte(vm.CALL), common.Address{}, common.Address{}, b, 100, nil)
	hooks.OnExit(1, nil, 50, nil, false)
	hooks.OnExit(0, nil, 50, nil, false)

	require.Len(t, inputs, 2)
	// Appending to the first 3-index slab slice must not corrupt the second slice.
	inputs[0] = append(inputs[0], 0xff)
	require.Equal(t, []byte{0x11, 0x22, 0x33, 0x44, 0xff}, inputs[0])
	require.Equal(t, []byte{0xaa, 0xbb, 0xcc, 0xdd}, inputs[1])

	// Direct copySmallInput check: cap must equal len ([:n:n]) so append cannot overwrite adjacent slab bytes.
	raw := c.(*txTraceCollector)
	first := raw.copySmallInput([]byte{1, 2, 3, 4})
	second := raw.copySmallInput([]byte{5, 6, 7, 8})
	require.Equal(t, 4, cap(first))
	first = append(first, 0x99)
	require.Equal(t, []byte{1, 2, 3, 4, 0x99}, first)
	require.Equal(t, []byte{5, 6, 7, 8}, second)
}

func BenchmarkCollectorEmit(b *testing.B) {
	from, to := common.HexToAddress("0xaa"), common.HexToAddress("0xbb")
	input := []byte{0x12, 0x34, 0x56, 0x78}
	for _, streamOnly := range []bool{false, true} {
		name := "retained"
		if streamOnly {
			name = "stream_only"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				c, _ := NewCollectorWithOptions(DefaultObservationBudget, CollectorOptions{StreamOnly: streamOnly})
				c.SetCodeReader(func(common.Address) []byte { return nil })
				_, _ = c.Observe(func(vmtracer.Observation) error { return nil })
				hooks := c.Hooks()
				hooks.OnEnter(0, byte(vm.CALL), from, to, input, 1_000_000, nil)
				for range 1000 {
					hooks.OnEnter(1, byte(vm.CALL), to, from, input, 10_000, nil)
					hooks.OnExit(1, nil, 100, nil, false)
				}
				hooks.OnExit(0, nil, 100_000, nil, false)
			}
		})
	}
}
