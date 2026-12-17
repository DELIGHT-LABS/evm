package global

import (
	"context"
	"errors"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"

	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	"github.com/cosmos/evm/x/vm/types"

	sdkmath "cosmossdk.io/math"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

func TestTxTraceContext(t *testing.T) {
	parent := sdk.Context{}.WithContext(context.Background())
	collector := NewCollector()
	collector.SetCodeReader(func(common.Address) []byte { return nil })
	ctx := WithCollector(parent, 7, collector)

	collector.Hooks().OnEnter(
		0,
		byte(vm.CALL),
		common.HexToAddress("0x1"),
		common.HexToAddress("0x2"),
		nil,
		0,
		big.NewInt(10),
	)

	trace, err := GetTxTrace(ctx, 7)
	require.NoError(t, err)
	require.Len(t, trace, 1)

	trace, err = GetTxTrace(ctx, 8)
	require.Nil(t, trace)
	require.NoError(t, err)

	trace, err = GetTxTrace(parent, 7)
	require.Nil(t, trace)
	require.NoError(t, err)
}

func TestTxTraceContextWithNilCollector(t *testing.T) {
	ctx := sdk.Context{}.WithContext(context.Background())
	ctx = WithCollector(ctx, 0, nil)

	trace, err := GetTxTrace(ctx, 0)
	require.Nil(t, trace)
	require.NoError(t, err)
}

func TestTxTraceFactory(t *testing.T) {
	ctx := sdk.Context{}.WithContext(context.Background())
	ctx, tracer := TxTraceFactory(ctx, vmtracer.ExecutionInfo{TxIndex: 3})
	require.NotNil(t, tracer)

	tracer.Hooks().OnEnter(
		0,
		byte(vm.CALL),
		common.HexToAddress("0x1"),
		common.HexToAddress("0x2"),
		nil,
		0,
		big.NewInt(1),
	)

	trace, err := GetTxTrace(ctx, 3)
	require.Len(t, trace, 1)
	require.ErrorContains(t, err, "code reader")
}

func TestTxTraceFactoryUsesExecutionGasBudget(t *testing.T) {
	// Setup: Run each gas limit through the production factory with a fresh collector.
	ctx := sdk.Context{}.WithContext(context.Background())
	run := func(gasLimit uint64, logCount int) uint64 {
		t.Helper()
		execCtx, tracer := TxTraceFactory(ctx, vmtracer.ExecutionInfo{
			Message: core.Message{GasLimit: gasLimit},
			TxIndex: 3,
		})
		collector, ok := tracer.(*txTraceCollector)
		require.True(t, ok)

		var observed []uint64
		unsubscribe, err := collector.Observe(func(event vmtracer.Observation) error {
			observed = append(observed, event.ObservationID)
			return nil
		})
		require.NoError(t, err)

		// Cleanup: Detach the observer at the end of this fixture run.
		defer unsubscribe()

		// Test: Model a root call with zero-data LOG0 observations after intrinsic gas.
		collector.SetCodeReader(func(common.Address) []byte { return nil })
		hooks := collector.Hooks()
		hooks.OnEnter(0, byte(vm.CALL), common.Address{}, common.Address{}, nil, gasLimit-params.TxGas, nil)
		var gasUsed uint64
		for i := 0; i < logCount; i++ {
			hooks.OnLog(&ethtypes.Log{})
			gasUsed += params.LogGas
		}
		hooks.OnExit(0, nil, gasUsed, nil, false)

		// Assertion: The journal and observer both receive the complete trace.
		journal, err := GetTxTrace(execCtx, 3)
		require.NoError(t, err)
		require.NoError(t, collector.ExecutionError())
		require.Len(t, journal, logCount+2)
		require.Len(t, observed, len(journal))
		for i, event := range journal {
			require.Equal(t, event.ObservationID, observed[i])
		}
		return collector.ObservationBudget()
	}

	// Test: Compare the legacy floor with an execution that needs a larger budget.
	smaller := run(params.TxGas, 0)
	larger := run(3_000_000, 3)

	// Assertion: Keep the legacy floor and apply the gas-derived budget above it.
	require.Equal(t, DefaultObservationBudget, smaller)
	require.Equal(t, uint64(600_012), larger)
}

func TestTxTraceFactoryGasBudgetBoundaries(t *testing.T) {
	ctx := sdk.Context{}.WithContext(context.Background())
	for _, tc := range []struct {
		name     string
		gasLimit uint64
		budget   uint64
	}{
		{name: "omitted gas", budget: DefaultObservationBudget},
		{name: "first limit above the floor", gasLimit: 499_945, budget: 100_001},
		{name: "just below ceiling", gasLimit: 24_999_995, budget: MaxObservationBudget - 1},
		{name: "exact ceiling", gasLimit: 25_000_000, budget: MaxObservationBudget},
		{name: "above ceiling", gasLimit: 25_000_005, budget: MaxObservationBudget},
		{name: "uncapped rpc default", gasLimit: math.MaxUint64 / 2, budget: MaxObservationBudget},
		{name: "max gas", gasLimit: math.MaxUint64, budget: MaxObservationBudget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Test: Create a collector through the existing factory for each input.
			_, tracer := TxTraceFactory(ctx, vmtracer.ExecutionInfo{Message: core.Message{GasLimit: tc.gasLimit}})

			// Assert: Consumers can read the effective budget through Collector.
			collector, ok := tracer.(Collector)
			require.True(t, ok)
			require.Equal(t, tc.budget, collector.ObservationBudget())
		})
	}
}

func TestTxTraceFactoryUsesLegacyBudgetOnVerkle(t *testing.T) {
	// Setup: Activate Verkle at the second execution's block time.
	chainConfig := types.DefaultChainConfig(1)
	activation := sdkmath.NewInt(2)
	chainConfig.VerkleTime = &activation
	require.NoError(t, types.SetChainConfig(chainConfig))

	// Cleanup: Restore the unconfigured test chain after this test.
	t.Cleanup(types.NewEVMConfigurator().ResetTestConfig)

	ctx := sdk.Context{}.WithContext(context.Background()).WithBlockHeight(1)
	execution := vmtracer.ExecutionInfo{Message: core.Message{GasLimit: 3_000_000}}

	// Test: Build collectors with missing time and on either side of the fork boundary.
	_, missing := TxTraceFactory(ctx, execution)
	_, before := TxTraceFactory(ctx.WithBlockTime(time.Unix(1, 0)), execution)
	_, after := TxTraceFactory(ctx.WithBlockTime(time.Unix(2, 0)), execution)

	// Assertion: The standard bound is only used before the witness gas schedule.
	require.Equal(t, DefaultObservationBudget, missing.(*txTraceCollector).maxEvents)
	require.Equal(t, uint64(600_012), before.(*txTraceCollector).maxEvents)
	require.Equal(t, DefaultObservationBudget, after.(*txTraceCollector).maxEvents)
}

func TestTxTraceFactoryPropagatesExecutionErrors(t *testing.T) {
	t.Run("observer rejection", func(t *testing.T) {
		// Setup: Install the factory tracer in the manager used for enforcement.
		ctx := sdk.Context{}.WithContext(context.Background())
		ctx, tracer := TxTraceFactory(ctx, vmtracer.ExecutionInfo{})
		manager := vmtracer.New(nil)
		manager.InstallGlobal(tracer)
		collector := tracer.(*txTraceCollector)
		rejection := errors.New("policy rejected observation")
		stop, err := collector.Observe(func(vmtracer.Observation) error { return rejection })
		require.NoError(t, err)
		// Cleanup: Detach the observer after the subtest.
		t.Cleanup(stop)

		// Test: Send an observation to the rejecting observer through the manager.
		manager.Hooks().OnLog(&ethtypes.Log{})

		// Assertion: The manager and journal both expose the original error.
		require.ErrorIs(t, manager.ExecutionError(), rejection)
		_, err = GetTxTrace(ctx, 0)
		require.ErrorIs(t, err, rejection)
	})

	t.Run("incomplete journal", func(t *testing.T) {
		// Setup: Install a policy observer and a factory tracer.
		ctx := sdk.Context{}.WithContext(context.Background())
		ctx, tracer := TxTraceFactory(ctx, vmtracer.ExecutionInfo{})
		manager := vmtracer.New(nil)
		manager.InstallGlobal(tracer)
		collector := tracer.(*txTraceCollector)
		stop, err := collector.Observe(func(vmtracer.Observation) error { return nil })
		require.NoError(t, err)
		// Cleanup: Detach the observer after the subtest.
		t.Cleanup(stop)

		// Test: Deliver a call exit without a recorded entrance.
		manager.Hooks().OnExit(0, nil, 0, nil, false)

		// Assertion: The journal error reaches the manager's pre-commit error check.
		require.ErrorContains(t, manager.ExecutionError(), "call exit without call")
		_, err = GetTxTrace(ctx, 0)
		require.ErrorContains(t, err, "call exit without call")
	})
}

func TestTxTraceFactoryWithOptionsAndGasBudget(t *testing.T) {
	ctx := sdk.Context{}.WithContext(context.Background())

	factory := TxTraceFactoryWithOptions(CollectorOptions{StreamOnly: true, SkipBalanceChanges: true})

	// Low gas limit floors at DefaultObservationBudget
	_, trLow := factory(ctx, vmtracer.ExecutionInfo{
		Message: core.Message{GasLimit: 100_000},
	})
	require.Equal(t, DefaultObservationBudget, trLow.(Collector).ObservationBudget())
	require.Nil(t, trLow.Hooks().OnBalanceChange)

	// Large gas limit scales up to MaxObservationBudget
	_, trHigh := factory(ctx, vmtracer.ExecutionInfo{
		Message: core.Message{GasLimit: math.MaxUint64 / 2},
	})
	require.Equal(t, MaxObservationBudget, trHigh.(Collector).ObservationBudget())
}
