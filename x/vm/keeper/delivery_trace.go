package keeper

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/cosmos/evm/x/vm/statedb"
	"github.com/cosmos/evm/x/vm/types"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// DeliveryTraceTarget identifies an indexed Ethereum transaction. Its index
// among Ethereum transactions can differ from the SDK transaction index.
type DeliveryTraceTarget struct {
	Hash     common.Hash
	EthIndex uint
}

// DeliveryTrace observes selected EVM transactions during one sequential SDK replay.
// Targets are keyed by the original Cosmos transaction index.
type DeliveryTrace struct {
	keeper   *Keeper
	config   *types.TraceConfig
	targets  map[int]DeliveryTraceTarget
	results  map[int]*types.TxTraceResult
	prepared *queryTrace
	index    int
}

func (k *Keeper) NewDeliveryTrace(config *types.TraceConfig, targets map[int]DeliveryTraceTarget) *DeliveryTrace {
	return &DeliveryTrace{keeper: k, config: config, targets: targets, results: make(map[int]*types.TxTraceResult)}
}

func (t *DeliveryTrace) Result(index int) *types.TxTraceResult {
	if result := t.results[index]; result != nil {
		return result
	}
	return &types.TxTraceResult{Error: fmt.Sprintf("EVM execution did not produce a trace at transaction %d", index)}
}

func (t *DeliveryTrace) Close() {
	if t.prepared != nil {
		t.prepared.close(nil)
		t.prepared = nil
	}
}

// ObserveDeliveryAnte captures the prestate before fee deduction and sequence
// advancement. Observer reads use a separate gas meter; delivery keeps its own.
func ObserveDeliveryAnte(ctx sdk.Context, msg *types.MsgEthereumTx, baseFee *big.Int) sdk.Context {
	t := deliveryTraceFromContext(ctx)
	if t == nil {
		return ctx
	}
	index := ctx.TxIndex()
	target, selected := t.targets[index]
	if !selected || target.Hash != msg.Hash() {
		return ctx
	}
	t.Close()
	prepared, err := t.keeper.prepareQueryTrace(ctx, msg.AsMessage(baseFee), traceTxConfig{
		txConfig: statedb.NewTxConfig(target.Hash, target.EthIndex), traceConfig: t.config,
	})
	if err != nil {
		t.results[index] = &types.TxTraceResult{Error: err.Error()}
		return ctx
	}
	t.index, t.prepared = index, prepared
	prepared.start()
	return ctx.WithMultiStore(prepared.ctx.MultiStore())
}

func (t *DeliveryTrace) finish(ctx sdk.Context, cfg statedb.TxConfig, response *types.MsgEthereumTxResponse, candidate *txCandidateResult, deliveryErr error) {
	defer t.Close()
	if deliveryErr != nil || response == nil {
		t.results[t.index] = &types.TxTraceResult{Error: "EVM execution incomplete"}
		if deliveryErr != nil {
			t.results[t.index].Error = deliveryErr.Error()
		}
		return
	}
	if candidate == nil {
		candidate = &txCandidateResult{messageResult: messageResult{response: response}}
	}
	if candidate.receipt == nil {
		candidate.receipt = &ethtypes.Receipt{GasUsed: response.GasUsed}
		if !response.Failed() {
			candidate.receipt.Status = ethtypes.ReceiptStatusSuccessful
		}
	}
	// Tracer reads must not contribute to either SDK gas meter.
	finalState := statedb.New(buildTraceCtx(ctx, ctx.GasMeter().Limit()), t.keeper, cfg)
	out, err := t.prepared.result(response.VmError, candidate, finalState)
	if err != nil {
		t.results[t.index] = &types.TxTraceResult{Error: err.Error()}
		return
	}
	t.results[t.index] = &types.TxTraceResult{Result: *out}
}
