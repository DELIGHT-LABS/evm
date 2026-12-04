package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"math/bits"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	ethparams "github.com/ethereum/go-ethereum/params"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	tmproto "github.com/cometbft/cometbft/proto/tendermint/types"

	rpctypes "github.com/cosmos/evm/rpc/types"
	evmtrace "github.com/cosmos/evm/trace"
	"github.com/cosmos/evm/utils"
	evmante "github.com/cosmos/evm/x/vm/ante"
	"github.com/cosmos/evm/x/vm/statedb"
	"github.com/cosmos/evm/x/vm/types"

	sdkmath "cosmossdk.io/math"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

var _ types.QueryServer = Keeper{}

const (
	defaultTraceTimeout = 5 * time.Second
	// maxTracePredecessors is the maximum amount of transaction predecessors to be included in a trace Tx request.
	// This limit is chosen as a sensible default to prevent unbounded predecessor iteration.
	maxTracePredecessors = 10_000

	maxPredecessorGas = uint64(50_000_000)
)

// Account implements the Query/Account gRPC method. The method returns the
// *spendable* balance of the account in 18 decimals representation.
func (k Keeper) Account(c context.Context, req *types.QueryAccountRequest) (_ *types.QueryAccountResponse, err error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	ctx := sdk.UnwrapSDKContext(c)
	ctx, span := ctx.StartSpan(tracer, "Account", trace.WithAttributes(attribute.String("address", req.Address)))
	defer func() { evmtrace.EndSpanErr(span, err) }()

	if err := utils.ValidateAddress(req.Address); err != nil {
		return nil, status.Error(
			codes.InvalidArgument, err.Error(),
		)
	}

	addr := common.HexToAddress(req.Address)

	acct := k.GetAccountOrEmpty(ctx, addr)

	return &types.QueryAccountResponse{
		Balance:  acct.Balance.String(),
		CodeHash: common.BytesToHash(acct.CodeHash).Hex(),
		Nonce:    acct.Nonce,
	}, nil
}

func (k Keeper) CosmosAccount(c context.Context, req *types.QueryCosmosAccountRequest) (_ *types.QueryCosmosAccountResponse, err error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	ctx := sdk.UnwrapSDKContext(c)
	ctx, span := ctx.StartSpan(tracer, "CosmosAccount", trace.WithAttributes(attribute.String("address", req.Address)))
	defer func() { evmtrace.EndSpanErr(span, err) }()

	if err := utils.ValidateAddress(req.Address); err != nil {
		return nil, status.Error(
			codes.InvalidArgument, err.Error(),
		)
	}

	ethAddr := common.HexToAddress(req.Address)
	cosmosAddr := sdk.AccAddress(ethAddr.Bytes())

	account := k.accountKeeper.GetAccount(ctx, cosmosAddr)
	res := types.QueryCosmosAccountResponse{
		CosmosAddress: cosmosAddr.String(),
	}

	if account != nil {
		res.Sequence = account.GetSequence()
		res.AccountNumber = account.GetAccountNumber()
	}

	return &res, nil
}

// ValidatorAccount implements the Query/Balance gRPC method
func (k Keeper) ValidatorAccount(c context.Context, req *types.QueryValidatorAccountRequest) (_ *types.QueryValidatorAccountResponse, err error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	ctx := sdk.UnwrapSDKContext(c)
	ctx, span := ctx.StartSpan(tracer, "ValidatorAccount", trace.WithAttributes(attribute.String("address", req.ConsAddress)))
	defer func() { evmtrace.EndSpanErr(span, err) }()

	consAddr, err := sdk.ConsAddressFromBech32(req.ConsAddress)
	if err != nil {
		return nil, status.Error(
			codes.InvalidArgument, err.Error(),
		)
	}

	validator, err := k.stakingKeeper.GetValidatorByConsAddr(ctx, consAddr)
	if err != nil {
		return nil, fmt.Errorf("error while getting validator %s. %w", consAddr.String(), err)
	}

	valAddr := validator.GetOperator()
	addrBz, err := k.stakingKeeper.ValidatorAddressCodec().StringToBytes(valAddr)
	if err != nil {
		return nil, fmt.Errorf("error while getting validator %s. %w", consAddr.String(), err)
	}

	res := types.QueryValidatorAccountResponse{
		AccountAddress: sdk.AccAddress(addrBz).String(),
	}

	account := k.accountKeeper.GetAccount(ctx, addrBz)
	if account != nil {
		res.Sequence = account.GetSequence()
		res.AccountNumber = account.GetAccountNumber()
	}

	return &res, nil
}

// Balance implements the Query/Balance gRPC method. The method returns the 18
// decimal representation of the account's *spendable* balance.
func (k Keeper) Balance(c context.Context, req *types.QueryBalanceRequest) (_ *types.QueryBalanceResponse, err error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	ctx := sdk.UnwrapSDKContext(c)
	ctx, span := ctx.StartSpan(tracer, "Balance", trace.WithAttributes(attribute.String("address", req.Address)))
	defer func() { evmtrace.EndSpanErr(span, err) }()

	if err := utils.ValidateAddress(req.Address); err != nil {
		return nil, status.Error(
			codes.InvalidArgument,
			types.ErrZeroAddress.Error(),
		)
	}

	balanceInt := k.SpendableCoin(ctx, common.HexToAddress(req.Address))

	span.AddEvent("balance", trace.WithAttributes(attribute.String("balance", balanceInt.String())))

	return &types.QueryBalanceResponse{
		Balance: balanceInt.String(),
	}, nil
}

// Storage implements the Query/Storage gRPC method
func (k Keeper) Storage(c context.Context, req *types.QueryStorageRequest) (_ *types.QueryStorageResponse, err error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	ctx := sdk.UnwrapSDKContext(c)
	ctx, span := ctx.StartSpan(tracer, "Storage", trace.WithAttributes(
		attribute.String("address", req.Address),
		attribute.String("key", req.Key),
	))
	defer func() { evmtrace.EndSpanErr(span, err) }()

	if err := utils.ValidateAddress(req.Address); err != nil {
		return nil, status.Error(
			codes.InvalidArgument,
			types.ErrZeroAddress.Error(),
		)
	}

	address := common.HexToAddress(req.Address)
	key := common.HexToHash(req.Key)

	state := k.GetState(ctx, address, key)
	stateHex := state.Hex()

	return &types.QueryStorageResponse{
		Value: stateHex,
	}, nil
}

// Code implements the Query/Code gRPC method
func (k Keeper) Code(c context.Context, req *types.QueryCodeRequest) (_ *types.QueryCodeResponse, err error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	ctx := sdk.UnwrapSDKContext(c)
	ctx, span := ctx.StartSpan(tracer, "Code", trace.WithAttributes(
		attribute.String("address", req.Address),
	))
	defer func() { evmtrace.EndSpanErr(span, err) }()

	if err := utils.ValidateAddress(req.Address); err != nil {
		return nil, status.Error(
			codes.InvalidArgument,
			types.ErrZeroAddress.Error(),
		)
	}

	address := common.HexToAddress(req.Address)
	acct := k.GetAccountWithoutBalance(ctx, address)

	var code []byte
	if acct != nil && acct.HasCodeHash() {
		code = k.GetCode(ctx, common.BytesToHash(acct.CodeHash))
	}

	return &types.QueryCodeResponse{
		Code: code,
	}, nil
}

// Params implements the Query/Params gRPC method
func (k Keeper) Params(c context.Context, _ *types.QueryParamsRequest) (_ *types.QueryParamsResponse, err error) {
	ctx := sdk.UnwrapSDKContext(c)
	ctx, span := ctx.StartSpan(tracer, "Params", trace.WithAttributes())
	defer func() { evmtrace.EndSpanErr(span, err) }()

	params := k.GetParams(ctx)

	return &types.QueryParamsResponse{
		Params: params,
	}, nil
}

// EthCall implements eth_call rpc api.
func (k Keeper) EthCall(c context.Context, req *types.EthCallRequest) (_ *types.MsgEthereumTxResponse, err error) {
	defer func() { err = rpctypes.QueryError(c, err) }()
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	ctx := sdk.UnwrapSDKContext(c)
	ctx, span := ctx.StartSpan(tracer, "EthCall", trace.WithAttributes(attribute.String("proposer", req.ProposerAddress.String())))
	defer func() { evmtrace.EndSpanErr(span, err) }()

	var overrides *rpctypes.StateOverride
	if len(req.Overrides) > 0 {
		overrides = new(rpctypes.StateOverride)
		if err := json.Unmarshal(req.Overrides, overrides); err != nil {
			return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("invalid state overrides format: %s", err.Error()))
		}
	}

	var args types.TransactionArgs
	err = json.Unmarshal(req.Args, &args)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	cfg, err := k.EVMConfig(ctx, GetProposerAddress(ctx, req.ProposerAddress))
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	// ApplyMessageWithConfig expect correct nonce set in msg
	nonce := k.GetNonce(ctx, args.GetFrom())
	args.Nonce = (*hexutil.Uint64)(&nonce)

	if err := args.CallDefaults(req.GasCap, cfg.BaseFee, types.GetEthChainConfig().ChainID); err != nil {
		return nil, rpctypes.QueryErrorWithStatus(c, codes.InvalidArgument, err)
	}

	msg := args.ToMessage(cfg.BaseFee, false, false)
	candidate, err := k.runTxCandidate(ctx, txCandidateInput{
		msg:       *msg,
		txType:    args.TxType(ethtypes.LegacyTxType),
		cfg:       cfg,
		txConfig:  statedb.NewEmptyTxConfig(),
		overrides: overrides,
		simulate:  true,
	})
	if err != nil {
		return nil, rpctypes.QueryErrorWithStatus(c, codes.Internal, err)
	}

	return candidate.response, nil
}

// EstimateGas implements eth_estimateGas rpc api.
func (k Keeper) EstimateGas(c context.Context, req *types.EthCallRequest) (_ *types.EstimateGasResponse, err error) {
	defer func() { err = rpctypes.QueryError(c, err) }()
	return k.EstimateGasInternal(c, req, types.RPC)
}

// EstimateGasInternal returns the gas estimation for the corresponding request.
// This function is called from the RPC client (eth_estimateGas) and internally.
// When called from the RPC client, we need to reset the gas meter before
// simulating the transaction to have
// an accurate gas estimation for EVM extensions transactions.
func (k Keeper) EstimateGasInternal(c context.Context, req *types.EthCallRequest, fromType types.CallType) (_ *types.EstimateGasResponse, err error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	ctx := sdk.UnwrapSDKContext(c)
	ctx, span := ctx.StartSpan(tracer, "EstimateGasInternal", trace.WithAttributes(attribute.String("proposer", req.ProposerAddress.String())))
	defer func() { evmtrace.EndSpanErr(span, err) }()

	var overrides *rpctypes.StateOverride
	if len(req.Overrides) > 0 {
		overrides = new(rpctypes.StateOverride)
		if err := json.Unmarshal(req.Overrides, overrides); err != nil {
			return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("invalid state overrides format: %s", err.Error()))
		}
	}

	if req.GasCap < ethparams.TxGas {
		return nil, status.Errorf(codes.InvalidArgument, "gas cap cannot be lower than %d", ethparams.TxGas)
	}

	var args types.TransactionArgs
	err = json.Unmarshal(req.Args, &args)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Binary search the gas requirement, as it may be higher than the amount used
	var (
		lo     = ethparams.TxGas - 1
		hi     uint64
		gasCap uint64
	)

	// Determine the highest gas limit can be used during the estimation.
	if args.Gas != nil && uint64(*args.Gas) >= ethparams.TxGas {
		hi = uint64(*args.Gas)
	} else {
		// Query block gas limit
		params := ctx.ConsensusParams()
		if params.Block != nil && params.Block.MaxGas > 0 {
			hi = uint64(params.Block.MaxGas)
		} else {
			hi = req.GasCap
		}
	}

	// Recap the highest gas allowance with specified gascap.
	if req.GasCap != 0 && hi > req.GasCap {
		hi = req.GasCap
	}

	// Cap the gas allowance at the EIP-7825 transaction gas limit.
	if hi > ethparams.MaxTxGas && types.GetEthChainConfig().IsOsaka(big.NewInt(ctx.BlockHeight()), uint64(ctx.BlockTime().Unix())) { //#nosec G115 -- int overflow is not a concern here
		hi = ethparams.MaxTxGas
	}

	gasCap = hi
	cfg, err := k.EVMConfig(ctx, GetProposerAddress(ctx, req.ProposerAddress))
	if err != nil {
		return nil, status.Error(codes.Internal, "failed to load evm config")
	}

	txConfig := statedb.NewEmptyTxConfig()
	estimateCtx := ctx
	executionOverrides := overrides
	if overrides != nil {
		estimateCtx, executionOverrides, err = k.prepareEstimateSenderOverrides(ctx, args.GetFrom(), overrides, txConfig, hi)
		if err != nil {
			return nil, err
		}
	}

	// ApplyMessageWithConfig expects the effective nonce set in msg.
	nonce := k.GetNonce(estimateCtx, args.GetFrom())
	args.Nonce = (*hexutil.Uint64)(&nonce)

	if args.Gas == nil {
		args.Gas = new(hexutil.Uint64)
	}
	if err := args.CallDefaults(req.GasCap, cfg.BaseFee, types.GetEthChainConfig().ChainID); err != nil {
		return nil, rpctypes.QueryErrorWithStatus(c, codes.InvalidArgument, err)
	}
	// convert the tx args to an ethereum message
	msg := args.ToMessage(cfg.BaseFee, true, true)
	txType := args.TxType(ethtypes.LegacyTxType)

	// Recap the highest gas limit with account's available balance.
	if msg.GasFeeCap.BitLen() != 0 {
		baseDenom := types.GetEVMCoinDenom()

		balance := k.bankWrapper.SpendableCoin(estimateCtx, sdk.AccAddress(args.From.Bytes()), baseDenom)
		available := balance.Amount
		transfer := "0"
		if args.Value != nil {
			if args.Value.ToInt().Cmp(available.BigInt()) >= 0 {
				return nil, core.ErrInsufficientFundsForTransfer
			}
			available = available.Sub(sdkmath.NewIntFromBigInt(args.Value.ToInt()))
			transfer = args.Value.String()
		}
		allowance := available.Quo(sdkmath.NewIntFromBigInt(msg.GasFeeCap))

		// If the allowance is larger than maximum uint64, skip checking
		if allowance.IsUint64() && hi > allowance.Uint64() {
			k.Logger(ctx).Debug("Gas estimation capped by limited funds", "original", hi, "balance", balance,
				"sent", transfer, "maxFeePerGas", msg.GasFeeCap.String(), "fundable", allowance)

			hi = allowance.Uint64()
			if hi < ethparams.TxGas {
				return nil, core.ErrInsufficientFunds
			}
		}
	}

	hasHooks := k.HasHooks()
	var lastCandidate *txCandidateResult
	// NOTE: the errors from the executable below should be consistent with go-ethereum,
	// so we don't wrap them with the gRPC status code

	// create a helper to check if a gas allowance results in an executable transaction
	executable := func(gas uint64) (vmError bool, rsp *types.MsgEthereumTxResponse, err error) {
		if err = c.Err(); err != nil {
			return true, nil, err
		}
		// update the message with the new gas value
		msg.GasLimit = gas
		lastCandidate = nil

		tmpCtx := estimateCtx
		if fromType == types.RPC {
			tmpCtx, err = k.prepareEstimateCandidateContext(estimateCtx, *msg, nonce, hasHooks)
			if err != nil {
				return true, nil, err
			}
			tmpCtx = withViewGasRetry(tmpCtx, gas < hi)
		}
		candidate, candidateErr := k.runTxCandidate(tmpCtx, txCandidateInput{
			msg:       *msg,
			txType:    txType,
			cfg:       cfg,
			txConfig:  txConfig,
			overrides: executionOverrides,
			simulate:  true,
		})
		if candidateErr != nil {
			if types.IsEstimateGasBudgetError(candidateErr) {
				return true, nil, nil // Execution was limited by this gas candidate.
			}
			// Outer gas checks fail before an EVM response exists. Tracer
			// rejections and post-hook failures carry a response.
			if candidate != nil && candidate.response == nil &&
				(errors.Is(candidateErr, core.ErrIntrinsicGas) || errors.Is(candidateErr, core.ErrFloorDataGas)) {
				return true, nil, nil // Special case, raise gas limit
			}
			return true, nil, candidateErr // Bail out
		}
		if candidate == nil {
			return true, nil, fmt.Errorf("candidate execution returned no result")
		}
		lastCandidate = candidate
		if candidate.outOfGas {
			return true, candidate.response, nil
		}
		return candidate.response.Failed(), candidate.response, nil
	}

	// Adapted from go-ethereum gas estimator for early short-circuit and optimistic bounds:
	// https://github.com/ethereum/go-ethereum/blob/v1.16.2/eth/gasestimator/gasestimator.go

	// If the transaction is a plain value transfer, short circuit estimation and
	// directly try 21000. Returning 21000 without any execution is dangerous as
	// some tx field combos might bump the price up even for plain transfers (e.g.
	// unused access list items). Ever so slightly wasteful, but safer overall.
	shortcutSucceeded := false
	if len(msg.Data) == 0 && msg.To != nil {
		acct := k.GetAccountWithoutBalance(ctx, *msg.To)
		if acct == nil || !acct.HasCodeHash() {
			// This optional shortcut may fall back to the actual allowance, but
			// a shortfall at that allowance must be returned to the caller.
			failed, _, err := executable(ethparams.TxGas)
			if err != nil {
				return nil, err
			}
			if !failed {
				if !hasHooks {
					return &types.EstimateGasResponse{Gas: ethparams.TxGas}, nil
				}
				hi = ethparams.TxGas
				shortcutSucceeded = true
			}
		}
	}

	if !shortcutSucceeded {
		// We first execute the transaction at the highest allowable gas limit, since if this fails we
		// can return error immediately.
		failed, result, err := executable(hi)
		if err != nil {
			return nil, err
		}
		if failed {
			if result != nil && result.VmError == vm.ErrExecutionReverted.Error() {
				return &types.EstimateGasResponse{
					Ret:     result.Ret,
					VmError: result.VmError,
				}, nil
			}
			if hi == gasCap && result != nil && result.VmError != vm.ErrOutOfGas.Error() {
				return nil, errors.New(result.VmError)
			}
			return nil, fmt.Errorf("gas required exceeds allowance (%d)", hi)
		}

		// There's a fairly high chance for the transaction to execute successfully
		// with gasLimit set to the first execution's usedGas + gasRefund. Explicitly
		// check that gas amount and use as a limit for the binary search.
		optimisticUsed := result.MaxUsedGas
		if hasHooks && lastCandidate != nil {
			combinedRaw, carry := bits.Add64(lastCandidate.rawEVMGas, lastCandidate.hookGas, 0)
			if carry != 0 {
				return nil, fmt.Errorf("%w: raw EVM and hook gas", types.ErrGasOverflow)
			}
			optimisticUsed = max(result.MaxUsedGas, combinedRaw)
		}
		optimisticGasLimit := (optimisticUsed + ethparams.CallStipend) * 64 / 63
		if optimisticGasLimit < hi {
			failed, _, err = executable(optimisticGasLimit)
			if err != nil {
				return nil, err
			}
			if failed {
				lo = optimisticGasLimit
			} else {
				hi = optimisticGasLimit
			}
		}
	}

	// Binary search for the smallest gas limit that allows the tx to execute successfully.
	hi, err = types.BinSearch(lo, hi, executable)
	if err != nil {
		return nil, err
	}
	if hasHooks {
		failed, _, err := executable(hi)
		if err != nil {
			return nil, err
		}
		if failed {
			return nil, fmt.Errorf("final gas probe for %d failed", hi)
		}
	}
	return &types.EstimateGasResponse{Gas: hi}, nil
}

func (k *Keeper) prepareEstimateCandidateContext(
	parentCtx sdk.Context,
	msg core.Message,
	nonce uint64,
	deductFees bool,
) (sdk.Context, error) {
	ctx, _ := parentCtx.CacheContext()
	from := msg.From
	account := k.GetAccount(ctx, from)
	if account == nil {
		newAccount := k.accountKeeper.NewAccountWithAddress(ctx, from[:])
		k.accountKeeper.SetAccount(ctx, newAccount)
		account = statedb.NewEmptyAccount()
	}

	if deductFees {
		fees := txFeesFromGasPrice(msg.GasLimit, msg.GasPrice, types.GetEVMCoinDenom())
		if len(fees) > 0 {
			if err := k.DeductTxCostsFromUserBalance(ctx, fees, from); err != nil {
				return sdk.Context{}, err
			}
			account = k.GetAccount(ctx, from)
			if account == nil {
				return sdk.Context{}, fmt.Errorf("failed to prepare estimate account %s", from)
			}
		}
	}

	// EthIncrementSenderSequence runs after fee deduction during transaction delivery.
	account.Nonce = nonce + 1
	if err := k.SetAccount(ctx, from, *account); err != nil {
		return sdk.Context{}, err
	}

	// Exclude query preparation from the candidate's gas accounting.
	return buildTraceCtx(ctx, msg.GasLimit), nil
}

func (k *Keeper) prepareEstimateSenderOverrides(
	parentCtx sdk.Context,
	sender common.Address,
	overrides *rpctypes.StateOverride,
	txConfig statedb.TxConfig,
	gasLimit uint64,
) (sdk.Context, *rpctypes.StateOverride, error) {
	account, found := (*overrides)[sender]
	if !found || (account.Balance == nil && account.Nonce == nil) {
		return parentCtx, overrides, nil
	}

	// Materialize only the sender fields needed by the simulated ante flow.
	// Other overrides stay at EVM execution time to preserve their gas semantics.
	senderOverrides := rpctypes.StateOverride{
		sender: {
			Balance: account.Balance,
			Nonce:   account.Nonce,
		},
	}
	executionOverrides := make(rpctypes.StateOverride, len(*overrides))
	for address, overrideAccount := range *overrides {
		if address == sender {
			overrideAccount.Balance = nil
			overrideAccount.Nonce = nil
		}
		executionOverrides[address] = overrideAccount
	}

	ctx, _ := parentCtx.CacheContext()
	ctx = buildTraceCtx(ctx, gasLimit)
	stateDB := statedb.New(ctx, k, txConfig)
	blockTime := uint64(ctx.BlockTime().Unix()) // #nosec G115 -- int overflow is not a concern here
	rules := types.GetEthChainConfig().Rules(big.NewInt(ctx.BlockHeight()), true, blockTime)
	if _, err := k.applyStateOverrides(ctx, stateDB, rules, &senderOverrides); err != nil {
		return sdk.Context{}, nil, fmt.Errorf("failed to apply state override: %w", err)
	}
	if err := stateDB.Commit(); err != nil {
		return sdk.Context{}, nil, fmt.Errorf("failed to commit state override: %w", err)
	}

	return ctx, &executionOverrides, nil
}

type traceTxConfig struct {
	evmConfig      *statedb.EVMConfig
	txConfig       statedb.TxConfig
	traceConfig    *types.TraceConfig
	stateOverrides *rpctypes.StateOverride
	simulate       bool
}

// TraceTx configures a new tracer according to the provided configuration, and
// executes the given message in the provided environment. The return value will
// be tracer-dependent.
func (k Keeper) TraceTx(c context.Context, req *types.QueryTraceTxRequest) (_ *types.QueryTraceTxResponse, err error) {
	if req == nil || req.Msg == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	ctx := sdk.UnwrapSDKContext(c)
	ctx, _ = ctx.CacheContext()
	ctx, span := ctx.StartSpan(tracer, "TraceTx", trace.WithAttributes(
		attribute.Int64("block_number", req.BlockNumber),
		attribute.String("block_hash", req.BlockHash),
		attribute.Int("predecessor_count", len(req.Predecessors)),
	))
	defer func() { evmtrace.EndSpanErr(span, err) }()

	if req.TraceConfig != nil && req.TraceConfig.Limit < 0 {
		return nil, status.Errorf(codes.InvalidArgument, "output limit cannot be negative, got %d", req.TraceConfig.Limit)
	}

	if len(req.Predecessors) > maxTracePredecessors {
		return nil, status.Errorf(codes.InvalidArgument, "too many predecessors, got %d: limit %d", len(req.Predecessors), maxTracePredecessors)
	}

	// get the context of block beginning
	requestedHeight := req.BlockNumber
	if requestedHeight < 1 {
		// In Ethereum, the genesis block height is 0, but in CometBFT, the genesis block height is 1.
		// So here we set the minimum requested height to 1.
		requestedHeight = 1
	}

	// the caller sets the `ctx.BlockHeight()` to be `requestedHeight - 1`, so we can get the context of block beginning
	if requestedHeight > ctx.BlockHeight()+1 {
		return nil, status.Errorf(codes.FailedPrecondition, "requested height [%d] must be less than or equal to current height [%d]", requestedHeight, ctx.BlockHeight())
	}
	// TODO: ideally, this query should validate that the block hash, predecessor transactions, and main trace tx actually existed in the block requested.
	// These fields should not be defined by a user.
	// For now, since the backend uses this query to run its traces, we cannot do much here. This needs to be refactored
	// so that backend isn't using this method over gRPC, but directly.
	// see: https://linear.app/cosmoslabs/issue/EVM-149/some-xvm-queries-are-meant-to-be-internal
	ctx = ctx.WithBlockHeight(requestedHeight)
	ctx = ctx.WithBlockTime(req.BlockTime)
	ctx = ctx.WithHeaderHash(common.Hex2Bytes(req.BlockHash))

	// to get the base fee we only need the block max gas in the consensus params
	ctx = ctx.WithConsensusParams(tmproto.ConsensusParams{
		Block: &tmproto.BlockParams{MaxGas: req.BlockMaxGas},
	})

	cfg, err := k.EVMConfig(ctx, GetProposerAddress(ctx, req.ProposerAddress))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to load evm config: %s", err.Error())
	}

	// compute and use base fee of the height that is being traced
	baseFee := k.feeMarketWrapper.CalculateBaseFee(ctx)
	if baseFee != nil {
		cfg.BaseFee = baseFee
	}

	signer := ethtypes.MakeSigner(types.GetEthChainConfig(), big.NewInt(ctx.BlockHeight()), uint64(ctx.BlockTime().Unix())) //#nosec G115 -- int overflow is not a concern here
	txConfig := statedb.NewEmptyTxConfig()

	// gas used at this point corresponds to GetProposerAddress & CalculateBaseFee
	// need to reset gas meter per transaction to be consistent with tx execution
	// and avoid stacking the gas used of every predecessor in the same gas meter

	ctx = evmante.BuildEvmExecutionCtx(ctx).
		WithGasMeter(storetypes.NewGasMeter(maxPredecessorGas))
	for i, tx := range req.Predecessors {
		if tx == nil || tx.AsTransaction() == nil {
			return nil, status.Errorf(codes.Internal, "missing predecessor transaction at index %d", i)
		}
		ethTx := tx.AsTransaction()
		msg, err := core.TransactionToMessage(ethTx, signer, cfg.BaseFee)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to recover predecessor %s: %s", ethTx.Hash(), err)
		}
		msg.GasLimit = min(msg.GasLimit, maxPredecessorGas)
		txConfig.TxHash = ethTx.Hash()
		txConfig.TxIndex = uint(i)

		ctx = buildTraceCtx(ctx, msg.GasLimit)
		candidate, replayErr := k.runTxCandidate(ctx, txCandidateInput{msg: *msg, txType: ethTx.Type(), cfg: cfg, txConfig: txConfig})
		if err := predecessorReplayError(candidate, replayErr); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		if candidate != nil && candidate.response != nil {
			ctx.GasMeter().ConsumeGas(candidate.response.GasUsed, "evm predecessor tx")
		}
	}

	tx := req.Msg.AsTransaction()
	txConfig.TxIndex = uint(len(req.Predecessors))

	result, _, err := k.traceTx(ctx, signer, tx, traceTxConfig{
		evmConfig:   cfg,
		txConfig:    txConfig,
		traceConfig: req.TraceConfig,
	})
	if err != nil {
		// error will be returned with detail status from traceTx
		return nil, err
	}

	resultData, err := json.Marshal(result)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &types.QueryTraceTxResponse{
		Data: resultData,
	}, nil
}

// TraceBlock configures a new tracer according to the provided configuration, and
// executes the given message in the provided environment for all the transactions in the queried block.
// The return value will be tracer dependent.
func (k Keeper) TraceBlock(c context.Context, req *types.QueryTraceBlockRequest) (_ *types.QueryTraceBlockResponse, err error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	ctx := sdk.UnwrapSDKContext(c)
	ctx, _ = ctx.CacheContext()
	ctx, span := ctx.StartSpan(tracer, "TraceBlock", trace.WithAttributes(
		attribute.Int64("block_number", req.BlockNumber),
		attribute.String("block_hash", req.BlockHash),
		attribute.Int("tx_count", len(req.Txs)),
	))
	defer func() { evmtrace.EndSpanErr(span, err) }()

	if req.TraceConfig != nil && req.TraceConfig.Limit < 0 {
		return nil, status.Errorf(codes.InvalidArgument, "output limit cannot be negative, got %d", req.TraceConfig.Limit)
	}

	// get the context of block beginning
	contextHeight := req.BlockNumber
	if contextHeight < 1 {
		// In Ethereum, the genesis block height is 0, but in CometBFT, the genesis block height is 1.
		// So here we set the minimum requested height to 1.
		contextHeight = 1
	}

	ctx = ctx.WithBlockHeight(contextHeight)
	ctx = ctx.WithBlockTime(req.BlockTime)
	ctx = ctx.WithHeaderHash(common.Hex2Bytes(req.BlockHash))

	// to get the base fee we only need the block max gas in the consensus params
	ctx = ctx.WithConsensusParams(tmproto.ConsensusParams{
		Block: &tmproto.BlockParams{MaxGas: req.BlockMaxGas},
	})

	cfg, err := k.EVMConfig(ctx, GetProposerAddress(ctx, req.ProposerAddress))
	if err != nil {
		return nil, status.Error(codes.Internal, "failed to load evm config")
	}

	// compute and use base fee of height that is being traced
	baseFee := k.feeMarketWrapper.CalculateBaseFee(ctx)
	if baseFee != nil {
		cfg.BaseFee = baseFee
	}

	signer := ethtypes.MakeSigner(types.GetEthChainConfig(), big.NewInt(ctx.BlockHeight()), uint64(ctx.BlockTime().Unix())) //#nosec G115 -- int overflow is not a concern here
	txsLength := len(req.Txs)
	results := make([]*types.TxTraceResult, 0, txsLength)

	txConfig := statedb.NewEmptyTxConfig()

	var blocked string
	for i, tx := range req.Txs {
		if blocked != "" {
			results = append(results, &types.TxTraceResult{Error: blocked})
			continue
		}
		result := types.TxTraceResult{}
		txConfig.TxIndex = uint(i)
		var ethTx *ethtypes.Transaction
		if tx != nil {
			ethTx = tx.AsTransaction()
		}
		traceResult, replayComplete, err := k.traceTx(ctx, signer, ethTx, traceTxConfig{
			evmConfig:   cfg,
			txConfig:    txConfig,
			traceConfig: req.TraceConfig,
		})
		if err != nil {
			result.Error = err.Error()
			if !replayComplete {
				blocked = fmt.Sprintf("cannot trace after predecessor replay failed at index %d: %s", i, err)
			}
		} else {
			result.Result = traceResult
		}
		results = append(results, &result)
	}

	resultData, err := json.Marshal(results)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &types.QueryTraceBlockResponse{
		Data: resultData,
	}, nil
}

// TraceCall configures a new tracer according to the provided configuration, and
// executes the given call in the provided environment. The return value will
// be tracer dependent.
func (k Keeper) TraceCall(c context.Context, req *types.QueryTraceCallRequest) (_ *types.QueryTraceCallResponse, err error) {
	if req == nil || req.Args == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	ctx := sdk.UnwrapSDKContext(c)
	ctx, span := ctx.StartSpan(tracer, "TraceCall", trace.WithAttributes(
		attribute.Int64("block_number", req.BlockNumber),
		attribute.String("block_hash", req.BlockHash),
	))
	defer func() { evmtrace.EndSpanErr(span, err) }()

	if req.TraceConfig != nil && req.TraceConfig.Limit < 0 {
		return nil, status.Errorf(codes.InvalidArgument, "output limit cannot be negative, got %d", req.TraceConfig.Limit)
	}

	// get the context of block beginning
	requestedHeight := req.BlockNumber
	if requestedHeight < 1 {
		// In Ethereum, the genesis block height is 0, but in CometBFT, the genesis block height is 1.
		// So here we set the minimum requested height to 1.
		requestedHeight = 1
	}

	// the caller sets the `ctx.BlockHeight()` to be `requestedHeight - 1`, so we can get the context of block beginning
	if requestedHeight > ctx.BlockHeight()+1 {
		return nil, status.Errorf(codes.FailedPrecondition, "requested height [%d] must be less than or equal to current height [%d]", requestedHeight, ctx.BlockHeight())
	}

	ctx = ctx.WithBlockHeight(requestedHeight)
	ctx = ctx.WithBlockTime(req.BlockTime)
	ctx = ctx.WithHeaderHash(common.Hex2Bytes(req.BlockHash))

	cfg, err := k.EVMConfig(ctx, GetProposerAddress(ctx, req.ProposerAddress))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to load evm config: %s", err.Error())
	}

	// compute and use base fee of the height that is being traced
	baseFee := k.feeMarketWrapper.CalculateBaseFee(ctx)
	if baseFee != nil {
		cfg.BaseFee = baseFee
	}

	// Get empty tx config
	txConfig := statedb.NewEmptyTxConfig()

	// Get transaction msg from args
	var args types.TransactionArgs
	err = json.Unmarshal(req.Args, &args)
	if err != nil {
		return nil, err
	}
	nonce := k.GetNonce(ctx, args.GetFrom())
	args.Nonce = (*hexutil.Uint64)(&nonce)
	// Fill in default values for missing transaction fields (gas, gasPrice, value, etc.)
	if err := args.CallDefaults(req.GasCap, baseFee, types.GetEthChainConfig().ChainID); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	msg := args.ToMessage(baseFee, true, true)

	// Get state overrides
	var overrides *rpctypes.StateOverride
	if len(req.Overrides) > 0 {
		overrides = new(rpctypes.StateOverride)
		if err = json.Unmarshal(req.Overrides, overrides); err != nil {
			return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("invalid state overrides format: %s", err.Error()))
		}
	}

	prepared, err := k.prepareQueryTrace(ctx, msg, traceTxConfig{
		evmConfig:      cfg,
		txConfig:       txConfig,
		traceConfig:    req.GetTraceConfig(),
		stateOverrides: overrides,
		simulate:       true,
	})
	if err != nil {
		return nil, err
	}
	defer func() { prepared.close(err) }()
	prepared.start()

	candidate, err := k.runTxCandidate(prepared.ctx, txCandidateInput{
		msg:       *msg,
		txType:    args.TxType(ethtypes.LegacyTxType),
		cfg:       cfg,
		txConfig:  txConfig,
		overrides: overrides,
		simulate:  true,
		tracer:    prepared.deferred.hooks,
	})
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	var finalErr error
	var output []byte
	response := candidate.response
	switch response.VmError {
	case vm.ErrExecutionReverted.Error():
		finalErr, output = vm.ErrExecutionReverted, response.Ret
	case vm.ErrOutOfGas.Error():
		finalErr = vm.ErrOutOfGas
	}
	result, err := prepared.result(finalErr, output, candidate, candidate.traceState)
	if err != nil {
		return nil, err
	}

	resultData, err := json.Marshal(result)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &types.QueryTraceCallResponse{
		Data: resultData,
	}, nil
}

// traceTx reports whether replay can continue independently of tracer output.
func (k *Keeper) traceTx(
	ctx sdk.Context,
	signer ethtypes.Signer,
	tx *ethtypes.Transaction,
	config traceTxConfig,
) (_ *any, replayComplete bool, err error) {
	if tx == nil {
		return nil, false, status.Error(codes.Internal, "missing transaction")
	}
	config.txConfig.TxHash = tx.Hash()
	ctx, span := ctx.StartSpan(tracer, "traceTx", trace.WithAttributes(
		attribute.String("tx_hash", tx.Hash().Hex()),
	))
	defer func() { evmtrace.EndSpanErr(span, err) }()
	msg, err := core.TransactionToMessage(tx, signer, config.evmConfig.BaseFee)
	if err != nil {
		return nil, false, status.Error(codes.Internal, err.Error())
	}

	prepared, err := k.prepareQueryTrace(ctx, msg, config)
	if err != nil {
		return nil, false, err
	}
	defer func() { prepared.close(err) }()
	ctx = prepared.ctx
	prepared.start()
	result, err := k.runTxCandidate(ctx, txCandidateInput{msg: *msg, txType: tx.Type(), cfg: config.evmConfig, txConfig: config.txConfig, tracer: prepared.deferred.hooks})
	if err != nil {
		return nil, predecessorReplayError(result, err) == nil, status.Error(codes.Internal, err.Error())
	}
	var finalErr error
	var output []byte
	if result.outOfGas {
		finalErr, output = vm.ErrOutOfGas, nil
	} else if result.response.VmError == vm.ErrExecutionReverted.Error() {
		finalErr, output = vm.ErrExecutionReverted, result.response.Ret
	}
	if result.outOfGas && result.receipt == nil {
		result.receipt = &ethtypes.Receipt{GasUsed: msg.GasLimit, Status: ethtypes.ReceiptStatusFailed}
	}
	finalState := statedb.New(ctx, k, config.txConfig)
	traceResult, err := prepared.result(finalErr, output, result, finalState)
	return traceResult, true, err
}

// BaseFee implements the Query/BaseFee gRPC method
func (k Keeper) BaseFee(c context.Context, _ *types.QueryBaseFeeRequest) (*types.QueryBaseFeeResponse, error) {
	ctx := sdk.UnwrapSDKContext(c)
	ctx, span := ctx.StartSpan(tracer, "BaseFee")
	defer span.End()

	baseFee := k.GetBaseFee(ctx)

	res := &types.QueryBaseFeeResponse{}
	if baseFee != nil {
		aux := sdkmath.NewIntFromBigInt(baseFee)
		res.BaseFee = &aux
	}

	return res, nil
}

// GlobalMinGasPrice implements the Query/GlobalMinGasPrice gRPC method
func (k Keeper) GlobalMinGasPrice(c context.Context, _ *types.QueryGlobalMinGasPriceRequest) (*types.QueryGlobalMinGasPriceResponse, error) {
	ctx := sdk.UnwrapSDKContext(c)
	ctx, span := ctx.StartSpan(tracer, "GlobalMinGasPrice")
	defer span.End()
	minGasPrice := k.GetMinGasPrice(ctx).TruncateInt()
	return &types.QueryGlobalMinGasPriceResponse{MinGasPrice: minGasPrice}, nil
}

// Config implements the Query/Config gRPC method
func (k Keeper) Config(ctx context.Context, _ *types.QueryConfigRequest) (*types.QueryConfigResponse, error) {
	_, span := tracer.Start(ctx, "Config")
	defer span.End()
	config := types.GetChainConfig()
	config.Denom = types.GetEVMCoinDenom()
	config.Decimals = uint64(types.GetEVMCoinDecimals())

	return &types.QueryConfigResponse{Config: config}, nil
}

// buildTraceCtx builds a context for simulating or tracing transactions by:
// 1. assigning a new infinite gas meter with the provided gasLimit
// 2. calling BuildEvmExecutionCtx to set up gas configs consistent with Ethereum transaction execution.
func buildTraceCtx(ctx sdk.Context, gasLimit uint64) sdk.Context {
	return evmante.BuildEvmExecutionCtx(ctx).
		WithGasMeter(types.NewInfiniteGasMeterWithLimit(gasLimit))
}
