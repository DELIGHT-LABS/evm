package global

import (
	"math/big"

	"github.com/ethereum/go-ethereum/params"

	"github.com/cosmos/evm/utils"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	"github.com/cosmos/evm/x/vm/types"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

type txTraceContextKey struct{}

type txTraceContext struct {
	txIndex   uint64
	collector Collector
}

// TxTraceFactory creates a standard transaction-wide collector. Applications
// can pass this function to keeper.SetGlobalTracerFactories to opt in to
// call, asset movement, balance and log collection.
// The returned collector exposes its effective limit via ObservationBudget.
func TxTraceFactory(ctx sdk.Context, execution vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
	return TxTraceFactoryWithOptions(CollectorOptions{})(ctx, execution)
}

// TxTraceFactoryWithOptions returns a GlobalFactory that creates a collector
// configured with opts and a gas-derived observation budget.
func TxTraceFactoryWithOptions(opts CollectorOptions) vmtracer.GlobalFactory {
	return func(ctx sdk.Context, execution vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
		collector, _ := NewCollectorWithOptions(txObservationBudget(ctx, execution.Message.GasLimit), opts)
		return WithCollector(ctx, execution.TxIndex, collector), collector
	}
}

const (
	// A zero-value CALL costs at least 40 gas for up to eight records,
	// including destruction and boundary burn records.
	gasPerRecord = params.CallGasFrontier / 8
	rootRecords  = 12 // Seven root records plus the same five destruction records.

	// MaxObservationBudget caps the gas-derived collector budget at the
	// 25,000,000-gas default RPC cap equivalent so uncapped query defaults
	// (such as math.MaxUint64/2) cannot allocate unbounded trace records.
	MaxObservationBudget uint64 = rootRecords + 25_000_000/gasPerRecord
)

// txObservationBudget bounds record count under the standard non-Verkle gas
// schedule and the metered native producers. The legacy budget is a floor for
// callers that omit gas metadata and for compatibility with existing callers,
// while MaxObservationBudget caps uncapped query/RPC defaults.
func txObservationBudget(ctx sdk.Context, gasLimit uint64) uint64 {
	if cfg := types.GetChainConfig(); cfg != nil && cfg.VerkleTime != nil {
		blockTime, err := utils.SafeUint64(ctx.BlockHeader().Time.Unix())
		if err != nil || cfg.EthereumConfig(nil).IsVerkle(big.NewInt(ctx.BlockHeight()), blockTime) {
			return DefaultObservationBudget
		}
	}

	return min(MaxObservationBudget, max(DefaultObservationBudget, rootRecords+gasLimit/gasPerRecord))
}

// WithCollector stores a collector for the current EVM transaction in ctx. The
// value is available only through the returned execution context and contexts
// derived from it; committing an SDK cache context does not copy it to the
// parent context.
func WithCollector(ctx sdk.Context, txIndex uint64, collector Collector) sdk.Context {
	return ctx.WithValue(txTraceContextKey{}, txTraceContext{
		txIndex:   txIndex,
		collector: collector,
	})
}

// GetTxTrace returns the ordered journal and latched error for txIndex.
// The error must be checked even when an EVM call caught a child revert.
func GetTxTrace(ctx sdk.Context, txIndex uint64) ([]vmtracer.Observation, error) {
	trace, ok := ctx.Value(txTraceContextKey{}).(txTraceContext)
	if !ok || trace.txIndex != txIndex || trace.collector == nil {
		return nil, nil
	}
	return trace.collector.Observations(), trace.collector.Error()
}
