package keeper

import (
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/cosmos/evm/server/config"
	evmtrace "github.com/cosmos/evm/trace"
	evmante "github.com/cosmos/evm/x/vm/ante"
	"github.com/cosmos/evm/x/vm/statedb"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	"github.com/cosmos/evm/x/vm/types"

	errorsmod "cosmossdk.io/errors"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// CallEVM performs a smart contract method call using given args.
// Note: if you call this from a precompile context, ensure that
// you use the existing stateDB.
func (k Keeper) CallEVM(ctx sdk.Context, stateDB *statedb.StateDB, abi abi.ABI, from, contract common.Address, commit, callFromPrecompile bool, gasCap *big.Int, method string, args ...interface{}) (_ *types.MsgEthereumTxResponse, err error) {
	ctx, span := ctx.StartSpan(tracer, "CallEVM", trace.WithAttributes(
		attribute.String("from", from.Hex()),
		attribute.String("contract", contract.Hex()),
		attribute.String("method", method),
		attribute.Bool("commit", commit),
	))
	defer func() { evmtrace.EndSpanErr(span, err) }()
	data, err := abi.Pack(method, args...)
	if err != nil {
		return nil, errorsmod.Wrap(
			types.ErrABIPack,
			errorsmod.Wrap(err, "failed to create transaction data").Error(),
		)
	}

	resp, err := k.CallEVMWithData(ctx, stateDB, from, &contract, data, commit, callFromPrecompile, gasCap)
	if err != nil {
		return resp, errorsmod.Wrapf(err, "contract call failed: method '%s', contract '%s'", method, contract)
	}
	return resp, nil
}

// CallEVMWithData performs a smart contract method call using contract data.
// Note: if you call this from a precompile context, ensure that
// you use the existing stateDB.
func (k Keeper) CallEVMWithData(ctx sdk.Context, stateDB *statedb.StateDB, from common.Address, contract *common.Address, data []byte, commit bool, callFromPrecompile bool, gasCap *big.Int) (_ *types.MsgEthereumTxResponse, err error) {
	res, _, _, err := k.callEVMWithData(ctx, stateDB, from, contract, data, commit, callFromPrecompile, gasCap, nil, vmtracer.ModeInternal)
	return res, err
}

// gasShortfall distinguishes an execution limited by gas from a Go error
// returned alongside a partial (possibly out-of-gas) response.
func (k Keeper) callEVMWithData(ctx sdk.Context, stateDB *statedb.StateDB, from common.Address, contract *common.Address, data []byte, commit bool, callFromPrecompile bool, gasCap *big.Int, viewNonce *uint64, mode vmtracer.ExecutionMode) (_ *types.MsgEthereumTxResponse, gasShortfall bool, chargedGas uint64, err error) {
	contractAddr := ""
	if contract != nil {
		contractAddr = contract.Hex()
	}
	ctx, span := ctx.StartSpan(tracer, "CallEVMWithData", trace.WithAttributes(
		attribute.String("from", from.Hex()),
		attribute.String("contract", contractAddr),
		attribute.Bool("commit", commit),
		attribute.Int("data_size", len(data)),
	))
	defer func() { evmtrace.EndSpanErr(span, err) }()
	gasLimit := config.DefaultGasCap
	if gasCap != nil && gasCap.Sign() > 0 {
		if gasCap.BitLen() <= 64 {
			provided := gasCap.Uint64()
			if provided < gasLimit {
				gasLimit = provided
			}
		}
	}
	callCtx := ctx
	if !callFromPrecompile {
		callCtx = evmante.BuildEvmExecutionCtx(ctx)
	}
	var nonce uint64
	if viewNonce != nil {
		nonce = *viewNonce
	} else {
		nonce, err = k.accountKeeper.GetSequence(callCtx, from.Bytes())
		if err != nil {
			return nil, false, 0, err
		}
	}

	// Cap the gas limit of this internal EVM call by the gas remaining on the
	// transaction's Cosmos gas meter.
	if remaining := ctx.GasMeter().GasRemaining(); remaining < gasLimit {
		gasLimit = remaining
	}

	msg := core.Message{
		From:       from,
		To:         contract,
		Nonce:      nonce,
		Value:      big.NewInt(0),
		GasLimit:   gasLimit,
		GasPrice:   big.NewInt(0),
		GasTipCap:  big.NewInt(0),
		GasFeeCap:  big.NewInt(0),
		Data:       data,
		AccessList: ethtypes.AccessList{},
	}
	txConfig := statedb.NewEmptyTxConfig()
	callCtx, tracingHooks := k.prepareCallEVMTracing(callCtx, stateDB, msg, txConfig, commit, mode)

	if stateDB != nil && !callFromPrecompile {
		stateCtx := stateDB.GetContext()
		zeroGasConfig := storetypes.GasConfig{}
		if stateCtx.KVGasConfig() != zeroGasConfig || stateCtx.TransientKVGasConfig() != zeroGasConfig {
			restoreGasContext := stateDB.OverrideGasContext(buildTraceCtx(stateCtx, gasLimit))
			defer restoreGasContext()
		}
	}

	execution, err := k.applyMessage(callCtx, stateDB, msg, tracingHooks, commit, callFromPrecompile, true)
	res := execution.response
	if err == nil && execution.cause != nil {
		err = errorsmod.Wrapf(&domainRejectionError{execution.cause}, "%s: %s", res.VmError, types.ErrVMExecution)
	}
	if err != nil {
		chargedGas = execution.tracerGas
		if res != nil {
			chargedGas = res.GasUsed
		}
		if chargedGas > 0 {
			ctx.GasMeter().ConsumeGas(chargedGas, "apply evm message")
		}
		return res, execution.isIntrinsicOrFloorGasShortfall(err), chargedGas, err
	}
	if res.Failed() {
		if execution.tracerOutOfGas {
			// Tracer settlement exhausted this call's cap, which may be
			// smaller than the parent's remaining SDK budget.
			ctx.GasMeter().ConsumeGas(res.GasUsed, "apply evm message")
		} else {
			k.ResetGasMeterAndConsumeGas(ctx, ctx.GasMeter().Limit())
		}
		return res, res.VmError == vm.ErrOutOfGas.Error(), res.GasUsed, errorsmod.Wrap(types.ErrVMExecution, res.VmError)
	}
	ctx.GasMeter().ConsumeGas(res.GasUsed, "apply evm message")
	return res, false, res.GasUsed, nil
}

// CallEVMViewWithData performs an isolated, non-committing EVM call and caps the
// execution at the caller's remaining gas. It charges actual EVM execution gas
// back to the caller, or the remaining parent budget when that budget causes OOG.
func (k *Keeper) CallEVMViewWithData(ctx sdk.Context, from common.Address, contract *common.Address, data []byte, gasCap *big.Int) (_ *types.MsgEthereumTxResponse, err error) {
	remainingGas, err := RemainingEVMViewGas(ctx)
	if err != nil {
		return nil, err
	}
	limit := calculateCallGasLimit(remainingGas, gasCap)

	execCtx := vmtracer.WithoutManager(buildTraceCtx(ctx, remainingGas))
	live := evmViewStateFromContext(execCtx)
	if live != nil {
		// Consume the binding: a new execution must not inherit the outer
		// observer's state as the source of its own nested view calls.
		execCtx = WithEVMViewState(execCtx, nil)
	}
	stateDB := statedb.NewBranch(execCtx, k, live)
	execCtx = stateDB.GetContext()
	var viewNonce *uint64
	if live != nil && stateDB.Exist(from) {
		nonce := stateDB.GetNonce(from)
		viewNonce = &nonce
	}

	res, gasShortfall, chargedGas, err := k.callEVMWithData(execCtx, stateDB, from, contract, data, false, false, new(big.Int).SetUint64(limit), viewNonce, vmtracer.ModeView)
	if gasShortfall && limit == remainingGas {
		ctx.GasMeter().ConsumeGas(remainingGas, "apply evm message")
		return res, wrapViewOutOfGas(ctx, errorsmod.Wrap(sdkerrors.ErrOutOfGas, err.Error()))
	}
	if chargedGas > 0 {
		ctx.GasMeter().ConsumeGas(chargedGas, "apply evm message")
	}
	return res, err
}

// domainRejectionError unwraps to the original Go error. Cosmos SDK error
// classification follows Cause instead and must still report ErrVMExecution.
type domainRejectionError struct{ error }

func (e *domainRejectionError) Unwrap() error { return e.error }
func (*domainRejectionError) Cause() error    { return types.ErrVMExecution }
