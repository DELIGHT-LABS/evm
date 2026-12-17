package keeper

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/cosmos/evm/x/vm/statedb"
	"github.com/cosmos/evm/x/vm/types"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
)

// DeliveryTraceTarget identifies an indexed Ethereum transaction. Its index
// among Ethereum transactions can differ from the SDK transaction index.
type DeliveryTraceTarget struct {
	Hash      common.Hash
	EthIndex  uint
	LogOffset uint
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
	if t == nil || !ctx.IsReplay() {
		return ctx
	}
	index := ctx.TxIndex()
	target, selected := t.targets[index]
	if !selected || target.Hash != msg.Hash() {
		return ctx
	}
	t.Close()
	message := msg.AsMessage(baseFee)
	cfg := statedb.NewTxConfig(target.Hash, target.EthIndex)
	prepared, err := t.keeper.prepareQueryTrace(ctx, txCandidateInput{msg: *message, txConfig: cfg}, t.config)
	if err != nil {
		t.results[index] = &types.TxTraceResult{Error: err.Error()}
		return ctx
	}
	t.index, t.prepared = index, prepared
	// Only debug callbacks see Ethereum indices; delivery owns the originals.
	if onLog := prepared.deferred.hooks.OnLog; onLog != nil {
		prepared.deferred.hooks.OnLog = func(log *ethtypes.Log) {
			onLog(target.traceLog(log))
		}
	}
	// deferRootTrace calls the original hooks with the final receipt.
	if onEnd := prepared.tracer.OnTxEnd; onEnd != nil {
		prepared.tracer.OnTxEnd = func(receipt *ethtypes.Receipt, err error) {
			onEnd(target.traceReceipt(receipt), err)
		}
	}
	return ctx.WithMultiStore(prepared.ctx.MultiStore())
}

func (t *DeliveryTrace) finish(ctx sdk.Context, cfg statedb.TxConfig, candidate *txCandidateResult, deliveryErr error) {
	defer t.Close()
	if deliveryErr != nil || candidate == nil || candidate.response == nil {
		t.results[t.index] = &types.TxTraceResult{Error: "EVM execution incomplete"}
		if deliveryErr != nil {
			t.results[t.index].Error = deliveryErr.Error()
		}
		return
	}
	// Tracer reads must not contribute to either SDK gas meter.
	finalState := statedb.New(buildTraceCtx(ctx, ctx.GasMeter().Limit()), t.keeper, cfg)
	out, err := t.prepared.result(candidate, finalState)
	if err != nil {
		t.results[t.index] = &types.TxTraceResult{Error: err.Error()}
		return
	}
	t.results[t.index] = &types.TxTraceResult{Result: out}
}

func (target DeliveryTraceTarget) traceLog(log *ethtypes.Log) *ethtypes.Log {
	cpy := *log
	cpy.TxIndex = target.EthIndex
	cpy.Index += target.LogOffset
	return &cpy
}

func (target DeliveryTraceTarget) traceReceipt(receipt *ethtypes.Receipt) *ethtypes.Receipt {
	if receipt == nil {
		return nil
	}
	cpy := *receipt
	cpy.TransactionIndex = target.EthIndex
	cpy.Logs = make([]*ethtypes.Log, len(receipt.Logs))
	for i, log := range receipt.Logs {
		cpy.Logs[i] = target.traceLog(log)
	}
	return &cpy
}

// The ante store is shared with delivery. Preserve absence as well as values:
// StateDB normally retries missing accounts after ante creates the sender.
type preAnteKeeper struct {
	statedb.Keeper
	accounts map[common.Address]*statedb.Account
}

func (k preAnteKeeper) GetAccount(ctx sdk.Context, addr common.Address) *statedb.Account {
	if account, ok := k.accounts[addr]; ok {
		return account
	}
	return k.Keeper.GetAccount(ctx, addr)
}

func (k *Keeper) preAnteState(ctx sdk.Context, input txCandidateInput) *statedb.StateDB {
	sender := input.msg.From
	accounts := map[common.Address]*statedb.Account{sender: k.GetAccount(ctx, sender)}
	if !k.virtualFeeCollection && input.hasGasPrice() {
		collector := common.BytesToAddress(k.accountKeeper.GetModuleAddress(authtypes.FeeCollectorName))
		accounts[collector] = k.GetAccount(ctx, collector)
	}
	return statedb.New(ctx, preAnteKeeper{k, accounts}, input.txConfig)
}
