package keeper

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"

	rpctypes "github.com/cosmos/evm/rpc/types"
	"github.com/cosmos/evm/x/vm/statedb"
	"github.com/cosmos/evm/x/vm/store/overrides"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	"github.com/cosmos/evm/x/vm/types"

	errorsmod "cosmossdk.io/errors"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

type txCandidateInput struct {
	mode      vmtracer.ExecutionMode
	preGas    uint64
	msg       core.Message
	tx        *ethtypes.Transaction
	cfg       *statedb.EVMConfig
	txConfig  statedb.TxConfig
	overrides *rpctypes.StateOverride
	tracer    *tracing.Hooks

	// Internal gas estimates simulate execution without emulating RPC ante.
	internalEstimate bool
}

func (input *txCandidateInput) isSimulation() bool {
	return input.mode == vmtracer.ModeCall || input.mode == vmtracer.ModeTraceCall || input.mode == vmtracer.ModeEstimateGas
}

func (input *txCandidateInput) hasGasPrice() bool {
	return input.msg.GasPrice != nil && input.msg.GasPrice.Sign() > 0
}

// txCandidateResult holds EVM execution results, extended with receipt and hook
// data during transaction processing.
type txCandidateResult struct {
	messageResult
	receipt        *ethtypes.Receipt
	hookGas        uint64
	outOfGas       bool
	hookFailed     bool
	traceState     *statedb.StateDB
	traceOverrides overrides.Result
}

func (r *txCandidateResult) setChargedGas(gas uint64) {
	r.response.GasUsed = gas
	r.receipt.GasUsed = gas
}

// runTxCandidate owns RPC preparation and error classification. A nil result
// means preparation failed before execution started.
func (k *Keeper) runTxCandidate(ctx sdk.Context, input txCandidateInput) (*txCandidateResult, error) {
	if input.cfg == nil {
		return nil, fmt.Errorf("nil EVM config")
	}
	if !input.isSimulation() {
		return k.executeTxCandidate(ctx, input)
	}
	var tracker *overrides.Tracker
	if k.HasHooks() && input.overrides != nil {
		ctx, tracker = k.trackSimulationOverrides(ctx, input)
	}
	if input.internalEstimate {
		return k.executeTxCandidate(ctx, input)
	}

	ctx, err := k.prepareSimulation(ctx, &input)
	var result *txCandidateResult
	if err == nil {
		result, err = k.executeTxCandidate(ctx, input)
		if result != nil && input.tracer != nil {
			result.traceOverrides.Tracker = tracker
		}
	}
	return result, types.MarkMixedExecutionError(err)
}

func (k *Keeper) executeTxCandidate(parentCtx sdk.Context, input txCandidateInput) (*txCandidateResult, error) {
	// create a cache context to revert state. The cache context is only committed when both tx and hooks executed successfully.
	// Didn't use `Snapshot` because the context stack has exponential complexity on certain operations,
	// thus restricted to be used only inside `ApplyMessage`.
	candidateCtx, commitCandidate := statedb.BranchContext(parentCtx)
	hasHooks := k.HasHooks()
	traced := input.tracer != nil
	journalOnly := input.isSimulation() && !hasHooks
	evmCtx := candidateCtx
	if !journalOnly {
		evmCtx = buildTraceCtx(candidateCtx, input.msg.GasLimit)
	}

	// Bind the request-local map before tracing and StateDB capture the context.
	// executeMessage applies overrides in place before OnTxStart.
	evmCtx = k.prepareOverrideContext(evmCtx, input.overrides)
	evmCtx, tracingHooks := k.prepareTracing(evmCtx, input, !input.isSimulation())
	stateDB := statedb.New(evmCtx, k, input.txConfig)
	var traceSnapshot int
	if journalOnly && traced {
		onStart := tracingHooks.OnTxStart
		tracingHooks.OnTxStart = func(env *tracing.VMContext, tx *ethtypes.Transaction, from common.Address) {
			traceSnapshot = stateDB.Snapshot()
			if onStart != nil {
				onStart(env, tx, from)
			}
		}
	}
	input.tracer = tracingHooks
	execution, err := k.executeMessage(evmCtx, stateDB, input, false, false, false)
	result := &txCandidateResult{messageResult: execution}
	if err != nil {
		return result, err
	}
	response := result.response
	if response == nil {
		return result, fmt.Errorf("EVM execution returned no response")
	}
	if journalOnly && !traced {
		return result, nil
	}
	receipt := newCandidateReceipt(parentCtx, input, response, types.LogsToEthereum(response.Logs))
	result.receipt = receipt
	if journalOnly {
		if response.Failed() {
			stateDB.RevertToSnapshot(traceSnapshot)
		} else {
			stateDB.PrepareTraceResult()
		}
		// Refunds update the final trace state, not the finalized execution journal.
		stateDB.DetachTracerManager()
		result.traceState = stateDB
		return result, nil
	}

	traceCtx := parentCtx
	if input.isSimulation() && traced {
		result.traceOverrides.Reverted = true
		// Ante writes survive even when the hook cache is discarded.
		result.traceOverrides.Store = parentCtx.MultiStore()
		defer func() {
			result.traceState = statedb.New(traceCtx, k, input.txConfig)
		}()
	}
	evmSucceeded := !response.Failed()
	if evmSucceeded {
		if err := stateDB.Commit(); err != nil {
			return result, errorsmod.Wrap(err, "failed to commit stateDB")
		}
	}
	if result.tracerBudgetExceeded || (!hasHooks && !evmSucceeded) {
		return result, nil
	}

	activeCtx := evmCtx
	if response.Failed() {
		// If the tx failed we discard the old context and create a new one, so
		// PostTxProcessing can persist data even if the tx fails. Preserve the
		// execution context so post-tx hooks can still access tracer state.
		candidateCtx, commitCandidate = statedb.BranchContext(parentCtx)
		activeCtx = buildTraceCtx(candidateCtx, input.msg.GasLimit).
			WithContext(evmCtx.Context())
	}

	if hasHooks {
		if err := k.runCandidateHooks(activeCtx, input, result); err != nil || result.outOfGas {
			return result, err
		}
	}
	if response.Failed() {
		result.markReceiptFailed()
	} else {
		if hasHooks {
			receipt.Status = ethtypes.ReceiptStatusSuccessful
			receipt.Bloom = ethtypes.CreateBloom(receipt)
			response.Logs = types.NewLogsFromEth(receipt.Logs)
		}
		if len(receipt.Logs) > 0 {
			k.SetTxBloom(activeCtx, new(big.Int).SetBytes(receipt.Bloom.Bytes()))
		}
	}
	if !result.hookFailed {
		traceCtx = activeCtx
		if input.isSimulation() && traced {
			result.traceOverrides.Store = activeCtx.MultiStore()
			result.traceOverrides.Reverted = !evmSucceeded
		}
		if !input.isSimulation() {
			commitCandidate()
		}
	}
	return result, nil
}

func (k *Keeper) runCandidateHooks(activeCtx sdk.Context, input txCandidateInput, result *txCandidateResult) error {
	response, receipt := result.response, result.receipt
	evmSucceeded := !response.Failed()
	if !evmSucceeded && input.isSimulation() && input.overrides != nil {
		// Rebuild the override baseline without the discarded execution's writes.
		var err error
		activeCtx, err = k.withSimulationBaseline(activeCtx, input)
		if err != nil {
			return err
		}
	}
	hookLimit := input.msg.GasLimit - result.rawEVMGas - result.tracerGas
	hookGas, hookOutOfGas, hookErr := executePostTxHooks(activeCtx, hookLimit, func(hookCtx sdk.Context) error {
		if input.isSimulation() {
			return k.estimatePostTxProcessing(hookCtx, input.msg.From, input.msg, receipt)
		}
		return k.PostTxProcessing(hookCtx, input.msg.From, input.msg, receipt)
	})
	result.hookGas = hookGas

	switch {
	case hookOutOfGas:
		result.exhaustHookGas(input.msg.GasLimit)
		return nil
	case hookErr != nil:
		result.hookFailed = true
		if !result.applyDomainRejection(hookErr, evmSucceeded) {
			return errorsmod.Wrap(hookErr, "EVM execution rejected")
		}
	}

	chargedGas, err := calculateChargedGas(
		input.msg.GasLimit,
		result.rawEVMGas,
		result.tracerGas+result.hookGas,
		input.cfg.FeeMarketParams.MinGasMultiplier,
	)
	if err != nil {
		if errors.Is(err, types.ErrGasOverflow) {
			return err
		}
		result.exhaustHookGas(input.msg.GasLimit)
		return nil
	}
	result.setChargedGas(chargedGas)

	return nil
}

func newCandidateReceipt(parentCtx sdk.Context, input txCandidateInput, response *types.MsgEthereumTxResponse, logs []*ethtypes.Log) *ethtypes.Receipt {
	var contractAddr common.Address
	if input.msg.To == nil {
		contractAddr = crypto.CreateAddress(input.msg.From, input.msg.Nonce)
	}

	status := ethtypes.ReceiptStatusSuccessful
	if response.Failed() {
		status = ethtypes.ReceiptStatusFailed
	}
	receipt := &ethtypes.Receipt{
		Type:              input.tx.Type(),
		PostState:         nil,
		CumulativeGasUsed: calculateCumulativeGasFromEthResponse(parentCtx.GasMeter(), response),
		Logs:              logs,
		TxHash:            input.txConfig.TxHash,
		ContractAddress:   contractAddr,
		GasUsed:           response.GasUsed,
		BlockHash:         common.BytesToHash(parentCtx.HeaderHash()),
		BlockNumber:       big.NewInt(parentCtx.BlockHeight()),
		TransactionIndex:  input.txConfig.TxIndex,
		Status:            status,
	}
	receipt.Bloom = ethtypes.CreateBloom(receipt)
	return receipt
}

func (r *txCandidateResult) exhaustHookGas(limit uint64) {
	r.outOfGas = true
	r.setChargedGas(limit)
	r.response.VmError = vm.ErrOutOfGas.Error()
	r.response.Ret = nil
	r.markReceiptFailed()
}

func (r *txCandidateResult) markReceiptFailed() {
	r.response.Logs = nil
	r.receipt.Status = ethtypes.ReceiptStatusFailed
	r.receipt.Logs = nil
	r.receipt.Bloom = ethtypes.Bloom{}
}

func (k *Keeper) finalizeTransactionGas(ctx sdk.Context, msg core.Message, result *txCandidateResult) error {
	if result == nil || result.response == nil || result.receipt == nil {
		return fmt.Errorf("cannot finalize empty transaction candidate")
	}
	chargedGas := result.response.GasUsed
	previous := k.GetTransientGasUsed(ctx)
	if previous > ^uint64(0)-chargedGas {
		return errorsmod.Wrap(types.ErrGasOverflow, "transient gas used")
	}
	cumulative := previous + chargedGas

	result.receipt.CumulativeGasUsed = cumulative

	// refund gas to match the Ethereum gas consumption instead of the default SDK one.
	remainingGas := msg.GasLimit - chargedGas
	if err := k.RefundGas(ctx, msg, remainingGas, types.GetEVMCoinDenom()); err != nil {
		return errorsmod.Wrapf(err, "failed to refund leftover gas to sender %s", msg.From)
	}
	actualCumulative, err := k.AddTransientGasUsed(ctx, chargedGas)
	if err != nil {
		return errorsmod.Wrap(err, "failed to add transient gas used")
	}
	if actualCumulative != cumulative {
		return errorsmod.Wrapf(types.ErrGasOverflow, "transient gas mismatch: got %d, expected %d", actualCumulative, cumulative)
	}
	// reset the gas meter for current cosmos transaction
	k.ResetGasMeterAndConsumeGas(ctx, cumulative)
	return nil
}
