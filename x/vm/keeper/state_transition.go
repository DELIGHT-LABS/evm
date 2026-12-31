package keeper

import (
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	cmttypes "github.com/cometbft/cometbft/types"

	antetypes "github.com/cosmos/evm/ante/types"
	rpctypes "github.com/cosmos/evm/rpc/types"
	evmtrace "github.com/cosmos/evm/trace"
	"github.com/cosmos/evm/utils"
	"github.com/cosmos/evm/x/vm/statedb"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	"github.com/cosmos/evm/x/vm/types"

	errorsmod "cosmossdk.io/errors"
	"cosmossdk.io/math"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	consensustypes "github.com/cosmos/cosmos-sdk/x/consensus/types"
)

// NewEVMWithOverridePrecompiles creates a new EVM instance with opcode hooks and optionally overrides
// the precompiles call hook. If overridePrecompiles is true, the EVM will use the keeper's static precompiles
// for call hooks; otherwise, it will use the recipient-specific precompile hook.
// This is useful for scenarios such as eth_call, state overrides, or testing where custom precompile logic is needed.
// The function sets up the block context, transaction context, and VM configuration before returning the EVM instance.
// Direct callers must explicitly connect a tracer manager to both StateDB's
// context and tracingHooks; this constructor does not install global factories
// or emit transaction-boundary events. See the x/vm/tracer package documentation.
func (k *Keeper) NewEVMWithOverridePrecompiles(
	ctx sdk.Context,
	msg core.Message,
	cfg *statedb.EVMConfig,
	tracingHooks *tracing.Hooks,
	stateDB vm.StateDB,
	overridePrecompiles bool,
) *vm.EVM {
	evm, _ := k.newEVMWithOverridePrecompiles(ctx, msg, cfg, tracingHooks, stateDB, overridePrecompiles)
	return evm
}

func (k *Keeper) newEVMWithOverridePrecompiles(
	ctx sdk.Context,
	msg core.Message,
	cfg *statedb.EVMConfig,
	tracingHooks *tracing.Hooks,
	stateDB vm.StateDB,
	overridePrecompiles bool,
) (*vm.EVM, func()) {
	ctx, span := ctx.StartSpan(tracer, "NewEVMWithOverridePrecompiles", trace.WithAttributes(
		attribute.Bool("override_precompiles", overridePrecompiles),
		attribute.String("from", msg.From.Hex()),
	))
	defer span.End()
	ctx = k.SetConsensusParamsInCtx(ctx)
	blockCtx := vm.BlockContext{
		CanTransfer: core.CanTransfer,
		Transfer:    core.Transfer,
		GetHash:     k.GetHashFn(ctx),
		Coinbase:    cfg.CoinBase,
		GasLimit:    antetypes.BlockGasLimit(ctx),
		BlockNumber: big.NewInt(ctx.BlockHeight()),
		Time:        uint64(ctx.BlockHeader().Time.Unix()), //#nosec G115 -- int overflow is not a concern here
		Difficulty:  big.NewInt(0),                         // unused. Only required in PoW context
		BaseFee:     cfg.BaseFee,
		Random:      &common.MaxHash, // need to be different than nil to signal it is after the merge and pick up the right opcodes
	}

	if manager, ok := vmtracer.FromContext(ctx); ok {
		blockCtx.Transfer = func(db vm.StateDB, from, to common.Address, amount *uint256.Int, rules *params.Rules) {
			core.Transfer(db, from, to, amount, rules)
			manager.RecordNativeTransfer(from, to, amount.ToBig())
		}
	}

	ethCfg := types.GetEthChainConfig()
	txCtx := core.NewEVMTxContext(&msg)
	if tracingHooks == nil {
		tracingHooks = k.Tracer(ctx, msg, ethCfg)
	}
	vmConfig := k.VMConfig(ctx, msg, cfg, tracingHooks)

	signer := msg.From
	accessControl := types.NewRestrictedPermissionPolicy(&cfg.Params.AccessControl, signer)

	// Set hooks for the EVM opcodes
	evmHooks := types.NewDefaultOpCodesHooks()
	evmHooks.AddCreateHooks(
		accessControl.GetCreateHook(signer),
	)
	evmHooks.AddCallHooks(
		accessControl.GetCallHook(signer),
	)
	if overridePrecompiles {
		evmHooks.AddCallHooks(
			k.GetPrecompilesCallHook(ctx),
		)
	} else {
		evmHooks.AddCallHooks(
			k.GetPrecompileRecipientCallHook(ctx),
		)
	}
	restoreCodeReader := func() {}
	evm := vm.NewEVMWithHooks(evmHooks, blockCtx, txCtx, stateDB, ethCfg, vmConfig)
	if manager, ok := vmtracer.FromContext(ctx); ok {
		restoreCodeReader = manager.SetCodeReader(func(addr common.Address) []byte {
			if !ethCfg.IsPrague(evm.Context.BlockNumber, evm.Context.Time) {
				return nil
			}
			for _, precompile := range evm.ActivePrecompiles() {
				if addr == precompile {
					return nil
				}
			}
			return stateDB.GetCode(addr)
		})
	}
	return evm, restoreCodeReader
}

// NewEVM generates a go-ethereum VM from the provided Message fields and the chain parameters
// (ChainConfig and module Params). It additionally sets the validator operator address as the
// coinbase address to make it available for the COINBASE opcode, even though there is no
// beneficiary of the coinbase transaction (since we're not mining).
// Like NewEVMWithOverridePrecompiles, this is a low-level constructor and does
// not initialize a composable tracer manager. See the x/vm/tracer package docs.
//
// NOTE: the RANDOM opcode is currently not supported since it requires
// RANDAO implementation. See https://github.com/evmos/ethermint/pull/1520#pullrequestreview-1200504697
// for more information.
func (k *Keeper) NewEVM(
	ctx sdk.Context,
	msg core.Message,
	cfg *statedb.EVMConfig,
	tracingHooks *tracing.Hooks,
	stateDB vm.StateDB,
) *vm.EVM {
	ctx, span := ctx.StartSpan(tracer, "NewEVM")
	defer span.End()
	return k.NewEVMWithOverridePrecompiles(
		ctx,
		msg,
		cfg,
		tracingHooks,
		stateDB,
		true,
	)
}

// GetHashFn implements vm.GetHashFunc for Ethermint. It handles 3 cases:
//  1. The requested height matches the current height from context (and thus same epoch number)
//  2. The requested height is from an previous height from the same chain epoch
//  3. The requested height is from a height greater than the latest one
func (k Keeper) GetHashFn(ctx sdk.Context) vm.GetHashFunc {
	return func(height uint64) common.Hash {
		h, err := utils.SafeInt64(height)
		if err != nil {
			k.Logger(ctx).Error("failed to cast height to int64", "error", err)
			return common.Hash{}
		}

		ctx, span := ctx.StartSpan(tracer, "GetHashFnInner", trace.WithAttributes(attribute.Int64("height", h)))
		defer span.End()

		switch {
		case ctx.BlockHeight() == h:
			// Case 1: The requested height matches the one from the context so we can retrieve the header
			// hash directly from the context.
			// Note: The headerHash is only set at begin block, it will be nil in case of a query context
			headerHash := ctx.HeaderHash()
			if len(headerHash) != 0 {
				return common.BytesToHash(headerHash)
			}

			// only recompute the hash if not set (eg: checkTxState)
			contextBlockHeader := ctx.BlockHeader()
			header, err := cmttypes.HeaderFromProto(&contextBlockHeader)
			if err != nil {
				k.Logger(ctx).Error("failed to cast CometBFT header from proto", "error", err)
				return common.Hash{}
			}

			headerHash = header.Hash()
			return common.BytesToHash(headerHash)

		case ctx.BlockHeight() > h:
			// Case 2: The requested height is historical, query EIP-2935 contract storage for that
			// see: https://github.com/cosmos/evm/issues/406
			return k.GetHeaderHash(ctx, height)
		default:
			// Case 3: The requested height is greater than the latest one, return empty hash
			return common.Hash{}
		}
	}
}

func calculateCumulativeGasFromEthResponse(meter storetypes.GasMeter, res *types.MsgEthereumTxResponse) uint64 {
	cumulativeGasUsed := res.GasUsed
	if meter != nil {
		limit := meter.Limit()
		cumulativeGasUsed += meter.GasConsumed()
		if cumulativeGasUsed > limit {
			cumulativeGasUsed = limit
		}
	}
	return cumulativeGasUsed
}

// ApplyTransaction runs and attempts to perform a state transition with the given transaction (i.e Message), that will
// only be persisted (committed) to the underlying KVStore if the transaction does not fail.
//
// # Gas tracking
//
// Ethereum consumes gas according to the EVM opcodes instead of general reads and writes to store. Because of this, the
// state transition needs to ignore the SDK gas consumption mechanism defined by the GasKVStore and instead consume the
// amount of gas used by the VM execution. The amount of gas used is tracked by the EVM and returned in the execution
// result.
//
// Prior to the execution, the starting tx gas meter is saved and replaced with an infinite gas meter in a new context
// to ignore the SDK gas consumption config values (read, write, has, delete).
// After the execution, the gas used from the message execution will be added to the starting gas consumed, taking into
// consideration the amount of gas returned. Finally, the context is updated with the EVM gas consumed value prior to
// returning.
//
// For relevant discussion see: https://github.com/cosmos/cosmos-sdk/discussions/9072
func (k *Keeper) ApplyTransaction(ctx sdk.Context, tx *ethtypes.Transaction) (response *types.MsgEthereumTxResponse, err error) {
	ctx, span := ctx.StartSpan(tracer, "ApplyTransaction", trace.WithAttributes(
		attribute.String("hash", tx.Hash().String()),
	))
	defer func() { evmtrace.EndSpanErr(span, err) }()
	cfg, err := k.EVMConfig(ctx, ctx.BlockHeader().ProposerAddress)
	if err != nil {
		return nil, errorsmod.Wrap(err, "failed to load evm config")
	}
	txConfig := k.TxConfig(ctx, tx.Hash())

	// get the signer according to the chain rules from the config and block height
	signer := ethtypes.MakeSigner(types.GetEthChainConfig(), big.NewInt(ctx.BlockHeight()), uint64(ctx.BlockTime().Unix())) //#nosec G115 -- int overflow is not a concern here
	msg, err := core.TransactionToMessage(tx, signer, cfg.BaseFee)
	if err != nil {
		return nil, errorsmod.Wrap(err, "failed to return ethereum transaction as core message")
	}

	var rpcHooks *tracing.Hooks
	var result *txCandidateResult
	if t := deliveryTraceFromContext(ctx); t != nil && t.prepared != nil && t.index == ctx.TxIndex() && t.targets[t.index].Hash == tx.Hash() {
		rpcHooks = t.prepared.deferred.hooks
		if diff := t.prepared.prestateDiff; diff != nil {
			ctx = diff.ObserveWrites(ctx)
		}
		defer func() { t.finish(ctx, txConfig, result, err) }()
	}

	result, err = k.runTxCandidate(ctx, txCandidateInput{
		preGas:   PreExecutionGasFromContext(ctx),
		msg:      *msg,
		tx:       tx,
		cfg:      cfg,
		txConfig: txConfig,
		tracer:   rpcHooks,
	})
	if result != nil && (result.hookFailed || result.outOfGas || result.tracerOutOfGas) {
		chargedGas := ctx.GasMeter().Limit()
		if err == nil && result.response != nil {
			chargedGas = result.response.GasUsed
		}
		k.Logger(ctx).Error(
			"tx post processing failed",
			"tx_hash", txConfig.TxHash.Hex(),
			"tx_type", tx.Type(),
			"tx_index", txConfig.TxIndex,
			"evm_raw_gas_used", result.rawEVMGas,
			"tracer_gas_used", result.tracerGas,
			"post_hook_gas_used", result.hookGas,
			"charged_gas_used", chargedGas,
			"gas_limit", msg.GasLimit,
			"out_of_gas", result.outOfGas || result.tracerOutOfGas,
		)
	}
	if err != nil {
		// when a transaction contains multiple msg, as long as one of the msg fails
		// all gas will be deducted. so is not msg.Gas()
		k.ResetGasMeterAndConsumeGas(ctx, ctx.GasMeter().Limit())
		return nil, errorsmod.Wrap(err, "failed to apply ethereum core message")
	}
	if err := k.finalizeTransactionGas(ctx, *msg, result); err != nil {
		return nil, err
	}
	return result.response, nil
}

type messageResult struct {
	response             *types.MsgEthereumTxResponse
	rawEVMGas            uint64
	tracerGas            uint64
	tracerBudgetExceeded bool
	tracerOutOfGas       bool
	executionRefund      uint64
	cause                error
}

// applyDomainRejection discards only the applied refund earned inside a
// successful CALL/CREATE. Independent failures remain Go errors.
func (r *messageResult) applyDomainRejection(cause error, evmSucceeded bool) bool {
	data, ok := types.DomainRevertData(cause)
	if !ok {
		return false
	}
	if evmSucceeded {
		r.rawEVMGas += r.executionRefund
		r.executionRefund = 0
		r.response.GasUsed = max(r.response.GasUsed, r.rawEVMGas)
	}
	r.response.VmError = vm.ErrExecutionReverted.Error()
	r.response.Ret = data
	r.response.Logs = nil
	return true
}

func (r messageResult) isIntrinsicOrFloorGasShortfall(err error) bool {
	return r.response == nil && r.cause == nil && isGasValidationError(err, false)
}

// ApplyMessage executes a message with an empty TxConfig.
// Direct callers must explicitly initialize composable tracing in the context,
// StateDB, and tracingHooks. Prefer ApplyTransaction or CallEVM/CallEVMWithData
// when applicable; see the x/vm/tracer package documentation for manual setup.
// Note: if you call this from a precompile context, ensure that
// you use the existing stateDB.
func (k *Keeper) ApplyMessage(ctx sdk.Context, stateDB *statedb.StateDB, msg core.Message, tracingHooks *tracing.Hooks, commit, callFromPrecompile, internal bool) (*types.MsgEthereumTxResponse, error) {
	result, err := k.applyMessage(ctx, stateDB, msg, tracingHooks, commit, callFromPrecompile, internal)
	return result.response, err
}

func (k *Keeper) applyMessage(ctx sdk.Context, stateDB *statedb.StateDB, msg core.Message, tracingHooks *tracing.Hooks, commit, callFromPrecompile, internal bool) (messageResult, error) {
	ctx, span := ctx.StartSpan(tracer, "ApplyMessage", trace.WithAttributes(
		attribute.Bool("commit", commit),
		attribute.Bool("internal", internal),
		attribute.String("from", msg.From.Hex()),
	))
	defer span.End()
	cfg, err := k.EVMConfig(ctx, ctx.BlockHeader().ProposerAddress)
	if err != nil {
		return messageResult{}, errorsmod.Wrap(err, "failed to load evm config")
	}

	txConfig := statedb.NewEmptyTxConfig()
	return k.executeMessage(ctx, stateDB, txCandidateInput{msg: msg, cfg: cfg, txConfig: txConfig, tracer: tracingHooks}, commit, callFromPrecompile, internal)
}

// ApplyMessageWithConfig executes a single message using the caller's StateDB
// and configuration. The caller is responsible for transaction prechecks and
// state isolation. Transaction delivery and RPC simulations use runTxCandidate
// to manage receipts, post-transaction hooks and gas settlement.
//
// # Tracer parameter
//
// tracingHooks dispatches EVM tracing callbacks. Nil selects the keeper's legacy
// tracer option; it does not initialize a composable tracer manager or invoke
// SetGlobalTracerFactories registrations. Direct callers must put a manager in
// the execution/StateDB context and pass that manager's hooks explicitly. See
// the x/vm/tracer package documentation for recommended APIs and manual setup.
//
// # Commit parameter
//
// If commit is true and execution succeeds, commit the StateDB or flush it to the
// cache context when called from a precompile. If commit is false, leave the
// supplied StateDB uncommitted.
func (k *Keeper) ApplyMessageWithConfig(ctx sdk.Context, stateDB *statedb.StateDB, msg core.Message, tracingHooks *tracing.Hooks, commit bool, callFromPrecompile bool, cfg *statedb.EVMConfig, txConfig statedb.TxConfig, internal bool, overrides *rpctypes.StateOverride) (*types.MsgEthereumTxResponse, error) {
	ctx = k.prepareOverrideContext(ctx, overrides)
	result, err := k.executeMessage(ctx, stateDB, txCandidateInput{msg: msg, cfg: cfg, txConfig: txConfig, tracer: tracingHooks, overrides: overrides}, commit, callFromPrecompile, internal)
	return result.response, err
}

// prepareOverrideContext binds a fresh map for StateOverride.Apply to update
// in place. Never apply moves to a map inherited from another execution.
func (k *Keeper) prepareOverrideContext(ctx sdk.Context, overrides *rpctypes.StateOverride) sdk.Context {
	if overrides == nil {
		return ctx
	}
	blockTime := uint64(ctx.BlockTime().Unix()) // #nosec G115 -- matches EVM block time
	rules := types.GetEthChainConfig().Rules(big.NewInt(ctx.BlockHeight()), true, blockTime)
	precompiles := vm.ActivePrecompiledContracts(rules)
	coldStaticAddresses := make(map[common.Address]struct{})
	params := k.GetParams(ctx)
	for _, precompileAddr := range params.ActiveStaticPrecompiles {
		address := common.HexToAddress(precompileAddr)
		if precompile, found := k.precompiles[address]; found {
			// The normal CallHook loads these only after the opcode charges for access.
			if _, warm := precompiles[address]; !warm {
				coldStaticAddresses[address] = struct{}{}
			}
			precompiles[address] = precompile
		}
	}
	// Explicit moves keep their existing initial warmth at the new address.
	for _, account := range *overrides {
		if account.MovePrecompileTo != nil {
			delete(coldStaticAddresses, *account.MovePrecompileTo)
		}
	}
	return withOverriddenPrecompiles(ctx, overriddenPrecompiles{
		contracts: precompiles, coldStaticAddresses: coldStaticAddresses,
	})
}

// executeMessage runs the shared EVM core. Only direct callers commit here.
func (k *Keeper) executeMessage(ctx sdk.Context, stateDB *statedb.StateDB, input txCandidateInput, commit, callFromPrecompile, internal bool) (result messageResult, err error) {
	msg, cfg, txConfig := input.msg, input.cfg, input.txConfig
	tracingHooks, tx := input.tracer, input.tx
	var (
		ret   []byte // return bytes from evm execution
		vmErr error  // vm errors do not effect consensus and are therefore not assigned to err
	)

	ctx, span := ctx.StartSpan(tracer, "ApplyMessageWithConfig", trace.WithAttributes(
		attribute.String("hash", txConfig.TxHash.String()),
		attribute.Int("tx_index", int(txConfig.TxIndex)),
		attribute.Bool("commit", commit),
		attribute.Bool("internal", internal),
	))
	defer func() { evmtrace.EndSpanErr(span, err) }()

	if stateDB == nil {
		return messageResult{}, types.ErrNilStateDB
	}
	ethCfg := types.GetEthChainConfig()
	precompiles := overriddenPrecompilesFromContext(ctx)
	if err := input.overrides.Apply(stateDB, precompiles.contracts); err != nil {
		return messageResult{}, errorsmod.Wrap(err, "failed to apply state override")
	}
	evm, restoreCodeReader := k.newEVMWithOverridePrecompiles(ctx, msg, cfg, tracingHooks, stateDB, precompiles.contracts == nil)
	defer func() {
		if restoreCodeReader != nil {
			restoreCodeReader()
		}
	}()
	// Gas limit suffices for the floor data cost (EIP-7623)
	rules := ethCfg.Rules(evm.Context.BlockNumber, true, evm.Context.Time)
	if precompiles.contracts != nil {
		evm.WithPrecompiles(precompiles.contracts)
	}

	leftoverGas := msg.GasLimit

	// Allow the tracer captures the tx level events, mainly the gas consumption.
	vmCfg := evm.Config
	if vmCfg.Tracer != nil && vmCfg.Tracer.OnTxStart != nil {
		if tx == nil {
			// Native message calls have no signed transaction envelope.
			tx = ethtypes.NewTx(&ethtypes.LegacyTx{
				To: msg.To, Nonce: msg.Nonce, Data: msg.Data, Value: msg.Value,
				Gas: msg.GasLimit, GasPrice: msg.GasPrice,
			})
		}
		vmCfg.Tracer.OnTxStart(evm.GetVMContext(), tx, msg.From)
	}
	// Nested hooks share the journal but do not own its transaction boundary.
	manager, hasManager := vmtracer.FromContext(ctx)
	ownsTxBoundary := hasManager && tracingHooks == manager.Hooks()

	txEnded := false
	finishTx := func() {
		txEnded = true
		if vmCfg.Tracer != nil && vmCfg.Tracer.OnTxEnd != nil {
			endErr := vmErr
			if endErr == nil {
				endErr = err
			}
			vmCfg.Tracer.OnTxEnd(&ethtypes.Receipt{GasUsed: msg.GasLimit - leftoverGas}, endErr)
		}
	}
	// Early failures still incur tracer work, but have no EVM response.
	defer func() {
		if txEnded {
			return
		}
		finishTx()
		if ownsTxBoundary {
			if cause := manager.ExecutionError(); cause != nil {
				result.cause, err = cause, cause
			}
			result.tracerGas, result.tracerBudgetExceeded = manager.CollectExecutionGas(msg.GasLimit)
		}
	}()

	sender := vm.AccountRef(msg.From)
	contractCreation := msg.To == nil
	isLondon := ethCfg.IsLondon(evm.Context.BlockNumber)

	upfrontGas, err := k.calculateUpfrontGas(ctx, msg, ethCfg, input.preGas, rules.IsPrague)
	if err != nil {
		return messageResult{}, err
	}
	// Include ante work once in used gas and the refund cap, like intrinsic
	// gas. The original limit still governs fees, minimum charge and OOG.
	leftoverGas -= upfrontGas
	if input.preGas != 0 && vmCfg.Tracer != nil && vmCfg.Tracer.OnGasChange != nil {
		vmCfg.Tracer.OnGasChange(msg.GasLimit, leftoverGas, tracing.GasChangeTxIntrinsicGas)
	}

	execSnapshot := stateDB.Snapshot()
	// access list preparation is moved from ante handler to here, because it's needed when `ApplyMessage` is called
	// under contexts where ante handlers are not run, for example `eth_call` and `eth_estimateGas`.
	// If we're in a nested precompile scenario, then we don't want to prepare the stateDB a second time.
	if !callFromPrecompile {
		warmPrecompiles := evm.ActivePrecompiles()
		if len(precompiles.coldStaticAddresses) != 0 {
			warmPrecompiles = slices.DeleteFunc(warmPrecompiles, func(addr common.Address) bool {
				_, cold := precompiles.coldStaticAddresses[addr]
				return cold
			})
		}
		stateDB.Prepare(rules, msg.From, common.Address{}, msg.To, warmPrecompiles, msg.AccessList)
	}

	convertedValue, err := utils.Uint256FromBigInt(msg.Value)
	if err != nil {
		return messageResult{}, err
	}

	var preExecutionRefund uint64
	if contractCreation {
		// take over the nonce management from evm:
		// - reset sender's nonce to msg.Nonce() before calling evm.
		// - increase sender's nonce by one no matter the result.
		stateDB.SetNonce(sender.Address(), msg.Nonce, tracing.NonceChangeEoACall)
		var contractAddr common.Address
		preExecutionRefund = stateDB.GetRefund()
		ret, contractAddr, leftoverGas, vmErr = evm.Create(sender.Address(), msg.Data, leftoverGas, convertedValue)
		// Only increment nonce if it wasn't already incremented during evm.Create()
		// (e.g., by nested contract creations through EIP-7702 delegation)
		if stateDB.GetNonce(sender.Address()) == msg.Nonce {
			stateDB.SetNonce(sender.Address(), msg.Nonce+1, tracing.NonceChangeContractCreator)
		}
		if vmErr == nil {
			span.AddEvent("contract_creation", trace.WithAttributes(attribute.String("contract_address", contractAddr.String())))
		}
	} else {
		// Native estimates may bypass RPC sender preparation.
		if input.isSimulation() && stateDB.GetNonce(msg.From) != msg.Nonce+1 {
			stateDB.SetNonce(msg.From, msg.Nonce+1, tracing.NonceChangeEoACall)
		}
		// Apply EIP-7702 authorizations.
		if msg.SetCodeAuthorizations != nil {
			for _, auth := range msg.SetCodeAuthorizations {
				// Note errors are ignored, we simply skip invalid authorizations here.
				if err := k.applyAuthorization(ctx, &auth, stateDB, ethCfg.ChainID); err != nil {
					k.Logger(ctx).Debug("failed to apply authorization", "error", err, "authorization", auth)
				}
			}
		}

		// Perform convenience warming of sender's delegation target. Although the
		// sender is already warmed in Prepare(..), it's possible a delegation to
		// the account was deployed during this transaction. To handle correctly,
		// simply wait until the final state of delegations is determined before
		// performing the resolution and warming.
		if addr, ok := ethtypes.ParseDelegation(stateDB.GetCode(*msg.To)); ok {
			stateDB.AddAddressToAccessList(addr)
		}
		preExecutionRefund = stateDB.GetRefund()
		ret, leftoverGas, vmErr = evm.Call(sender.Address(), *msg.To, msg.Data, leftoverGas, convertedValue)
	}

	refundQuotient := params.RefundQuotient

	// After EIP-3529: refunds are capped to gasUsed / 5
	if isLondon {
		refundQuotient = params.RefundQuotientEIP3529
	}

	// calculate gas refund
	if msg.GasLimit < leftoverGas {
		return messageResult{}, errorsmod.Wrap(types.ErrGasOverflow, "apply message")
	}
	// refund gas
	maxUsedGas := msg.GasLimit - leftoverGas
	var refund, executionRefund uint64
	if !internal {
		// Internal calls are not charged for refunds.
		// Refunds earned during internal calls remain in the StateDB and are applied
		// once, EIP-3529-capped, at the end of the outer transaction.
		refund = GasToRefund(stateDB.GetRefund(), maxUsedGas, refundQuotient)
		// Pre-execution adjustments (e.g. EIP-7702) share the same refund cap.
		executionRefund = refund - min(preExecutionRefund, refund)
	}

	// update leftoverGas and temporaryGasUsed with refund amount
	leftoverGas += refund
	temporaryGasUsed := maxUsedGas - refund

	// EVM execution error needs to be available for the JSON-RPC client
	var vmError string
	if vmErr != nil {
		vmError = vmErr.Error()
		span.AddEvent("vm_error", trace.WithAttributes(attribute.String("vm_err", vmError)))
	}

	isAmsterdam := ethCfg.IsAmsterdam(evm.Context.BlockNumber, evm.Context.Time)
	if isAmsterdam && !callFromPrecompile && !hasActiveTracingCall(ctx, stateDB) {
		// A shared StateDB keeps pending destructions until the outer
		// transaction ends. Only that boundary emits the remaining burn logs.
		stateDB.EmitLogsForBurnAccounts()
	}
	// calculate a minimum amount of gas to be charged to sender if GasLimit
	// is considerably higher than GasUsed to stay more aligned with CometBFT gas mechanics
	// for more info https://github.com/evmos/ethermint/issues/1085
	minGasMultiplier := cfg.FeeMarketParams.MinGasMultiplier
	if internal {
		minGasMultiplier = math.LegacyZeroDec()
	}
	gasUsed, err := calculateChargedGas(msg.GasLimit, temporaryGasUsed, 0, minGasMultiplier)
	if err != nil {
		return messageResult{}, err
	}
	// reset leftoverGas, to be used by the tracingHooks
	leftoverGas = msg.GasLimit - gasUsed

	finishTx()
	if ownsTxBoundary {
		if journal := manager.Journal(); journal != nil && manager.ExecutionError() == nil {
			manager.LatchError(journal.FinalizeExecution(ctx, &ethtypes.Receipt{GasUsed: gasUsed}, vmErr))
		}
	}

	// if the execution reverted, we return the revert reason as the return data
	if vmError == vm.ErrExecutionReverted.Error() {
		ret = evm.ReturnData()
	}
	response := &types.MsgEthereumTxResponse{
		GasUsed:        gasUsed,
		MaxUsedGas:     maxUsedGas,
		VmError:        vmError,
		Ret:            ret,
		Logs:           types.NewLogsFromEth(stateDB.Logs()),
		Hash:           txConfig.TxHash.Hex(),
		BlockHash:      ctx.HeaderHash(),
		BlockTimestamp: evm.Context.Time,
	}
	restoreCodeReader()
	restoreCodeReader = nil

	result = messageResult{
		response:        response,
		rawEVMGas:       temporaryGasUsed,
		executionRefund: executionRefund,
	}
	var rejectionErr error
	if hasManager {
		if cause := manager.ExecutionError(); cause != nil {
			result.cause = cause
			if !result.applyDomainRejection(cause, vmErr == nil) {
				// Discard successful output and logs, but preserve an independent
				// VM failure and its revert data alongside the observer error.
				response.Logs = nil
				if vmErr == nil {
					response.Ret = nil
				}
				rejectionErr = errorsmod.Wrap(cause, "EVM execution rejected")
			}
		}
	}
	if ownsTxBoundary {
		// Settle after any refund reversal, outside the EVM refund cap. Nested
		// calls share the root's global tracers and must not drain them early.
		result.tracerGas, result.tracerBudgetExceeded = manager.CollectExecutionGas(msg.GasLimit - result.rawEVMGas)
		response.GasUsed = max(response.GasUsed, result.rawEVMGas+result.tracerGas)
		// Exceptional halts (e.g. INVALID) already burn the whole frame.
		// Don't turn them into retryable gas shortfalls during estimation.
		parentViewOOG := isParentViewOutOfGas(result.cause)
		viewBudgetExhausted := parentViewOOG && (result.tracerBudgetExceeded || result.rawEVMGas+result.tracerGas >= msg.GasLimit)
		if ((result.tracerBudgetExceeded && rejectionErr == nil) || viewBudgetExhausted) &&
			(vmErr == nil || errors.Is(vmErr, vm.ErrExecutionReverted)) {
			rejectionErr = nil
			result.tracerBudgetExceeded = true
			result.tracerOutOfGas = true
			result.cause = nil
			response.VmError = vm.ErrOutOfGas.Error()
			response.Ret, response.Logs = nil, nil
		}
	}
	// A caller may reuse this StateDB after a tracer rejects a successful call.
	if vmErr == nil && (response.Failed() || rejectionErr != nil) {
		stateDB.RevertToSnapshot(execSnapshot)
	}
	if rejectionErr != nil {
		return result, rejectionErr
	}

	// The dirty states in `StateDB` is either committed or discarded after return.
	if commit && !response.Failed() {
		failureGas := maxUsedGas + min(result.tracerGas, msg.GasLimit-maxUsedGas)
		// In a precompile context, flush without collapsing the cache stack.
		if callFromPrecompile {
			if err := stateDB.FlushToCacheCtx(); err != nil {
				// The EVM work has already been performed, so the measured gas
				// must be charged even though the flush failed. Otherwise, a
				// post-execution error would silently drop all the gas
				// consumed by the EVM call from the outer Cosmos gas meter.
				//
				// Charge the full amount of gas used (maxUsedGas), without the
				// refund, because gas refunds are only earned when the state
				// changes actually commit. Charging the refunded amount
				// (temporaryGasUsed) instead would let a caller inflate
				// stateDB refunds (fully refundable on internal calls) and
				// repeat cheaply, since the failing commit discards the very
				// state changes that earned the refund.
				ctx.GasMeter().ConsumeGas(failureGas, "apply evm message")
				return messageResult{}, errorsmod.Wrap(err, "failed to flush stateDB to cacheCtx")
			}
		} else {
			if err := stateDB.Commit(); err != nil {
				// See the comment on the FlushToCacheCtx error branch above.
				ctx.GasMeter().ConsumeGas(failureGas, "apply evm message")
				return messageResult{}, errorsmod.Wrap(err, "failed to commit stateDB")
			}
		}
	}
	return result, nil
}

func hasActiveTracingCall(ctx sdk.Context, stateDB *statedb.StateDB) bool {
	if manager, ok := vmtracer.FromContext(ctx); ok && manager.HasActiveCall() {
		return true
	}
	if stateDB != nil {
		if manager, ok := vmtracer.FromContext(stateDB.GetContext()); ok && manager.HasActiveCall() {
			return true
		}
	}
	return false
}

// SetConsensusParamsInCtx will return the original context if consensus params already exist in it, otherwise, it will
// query the consensus params from the consensus params keeper and then set it in context.
func (k *Keeper) SetConsensusParamsInCtx(ctx sdk.Context) sdk.Context {
	cp := ctx.ConsensusParams()
	if cp.Block != nil {
		return ctx
	}

	res, err := k.consensusKeeper.Params(ctx, &consensustypes.QueryParamsRequest{})
	if err != nil {
		return ctx
	}
	return ctx.WithConsensusParams(*res.Params)
}

// applyAuthorization applies an EIP-7702 code delegation to the state.
func (k *Keeper) applyAuthorization(ctx sdk.Context, auth *ethtypes.SetCodeAuthorization, state vm.StateDB, chainID *big.Int) (err error) {
	ctx, span := ctx.StartSpan(tracer, "applyAuthorization", trace.WithAttributes(
		attribute.String("delegate_address", auth.Address.Hex()),
		attribute.Int64("nonce", int64(auth.Nonce)), //nolint:gosec // G115
	))
	defer func() { evmtrace.EndSpanErr(span, err) }()
	authority, err := k.validateAuthorization(ctx, auth, state, chainID)
	if err != nil {
		return err
	}

	// If the account already exists in state, refund the new account cost
	// charged in the intrinsic calculation.
	if state.Exist(authority) {
		state.AddRefund(params.CallNewAccountGas - params.TxAuthTupleGas)
	}

	// Update nonce and account code.
	state.SetNonce(authority, auth.Nonce+1, tracing.NonceChangeAuthorization)
	if auth.Address == (common.Address{}) {
		// Delegation to zero address means clear.
		state.SetCode(authority, nil, tracing.CodeChangeAuthorizationClear)
		return nil
	}

	// Otherwise install delegation to auth.Address.
	state.SetCode(authority, ethtypes.AddressToDelegation(auth.Address), tracing.CodeChangeAuthorization)

	return nil
}

// validateAuthorization validates an EIP-7702 authorization against the state.
func (k *Keeper) validateAuthorization(ctx sdk.Context, auth *ethtypes.SetCodeAuthorization, state vm.StateDB, chainID *big.Int) (authority common.Address, err error) {
	_, span := ctx.StartSpan(tracer, "validateAuthorization", trace.WithAttributes(
		attribute.String("delegate_address", auth.Address.Hex()),
		attribute.Int64("nonce", int64(auth.Nonce)), //nolint:gosec // G115
	))
	defer func() { evmtrace.EndSpanErr(span, err) }()
	// Verify chain ID is null or equal to current chain ID.
	if !auth.ChainID.IsZero() && auth.ChainID.CmpBig(chainID) != 0 {
		return authority, core.ErrAuthorizationWrongChainID
	}
	// Limit nonce to 2^64-1 per EIP-2681.
	if auth.Nonce+1 < auth.Nonce {
		return authority, core.ErrAuthorizationNonceOverflow
	}
	// Validate signature values and recover authority.
	authority, err = auth.Authority()
	if err != nil {
		return authority, fmt.Errorf("%w: %v", core.ErrAuthorizationInvalidSignature, err)
	}
	// Check the authority account
	//  1) doesn't have code or has exisiting delegation
	//  2) matches the auth's nonce
	//
	// Note it is added to the access list even if the authorization is invalid.
	state.AddAddressToAccessList(authority)
	code := state.GetCode(authority)
	if _, ok := ethtypes.ParseDelegation(code); len(code) != 0 && !ok {
		return authority, core.ErrAuthorizationDestinationHasCode
	}
	if have := state.GetNonce(authority); have != auth.Nonce {
		return authority, core.ErrAuthorizationNonceMismatch
	}
	return authority, nil
}
