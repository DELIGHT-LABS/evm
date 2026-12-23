package keeper

import (
	"github.com/ethereum/go-ethereum/core/tracing"

	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	"github.com/cosmos/evm/x/vm/types"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// SetGlobalTracerFactories configures application-provided tracers that are
// installed for every top-level EVM execution. Cosmos EVM does not install a
// global tracer unless the embedding application calls this method.
func (k *Keeper) SetGlobalTracerFactories(factories ...vmtracer.GlobalFactory) *Keeper {
	k.globalTracerFactories = append([]vmtracer.GlobalFactory(nil), factories...)
	return k
}

// GlobalTracerFactories returns a copy of the currently configured global
// tracer factories.
func (k *Keeper) GlobalTracerFactories() []vmtracer.GlobalFactory {
	return append([]vmtracer.GlobalFactory(nil), k.globalTracerFactories...)
}

// prepareTracing preserves an explicitly selected tracer (such as a
// debug RPC tracer) while installing the application's global and session hooks.
func (k Keeper) prepareTracing(
	ctx sdk.Context,
	input txCandidateInput,
	commit bool,
) (sdk.Context, *tracing.Hooks) {
	base, msg, txConfig := input.tracer, input.msg, input.txConfig
	if base == nil && k.tracer != "" {
		base = k.Tracer(ctx, msg, types.GetEthChainConfig())
	}
	manager := vmtracer.New(base)
	ctx = vmtracer.WithManager(ctx, manager)
	execution := vmtracer.ExecutionInfo{
		Mode:            input.mode,
		PreExecutionGas: input.preGas,
		PostTxHooks:     k.HasHooks() && input.mode != vmtracer.ModeInternal && input.mode != vmtracer.ModeView,
		Message:         msg,
		TxHash:          txConfig.TxHash,
		TxIndex:         uint64(txConfig.TxIndex),
		Commit:          commit,
	}
	for _, factory := range k.globalTracerFactories {
		if factory == nil {
			continue
		}
		var executionTracer vmtracer.GlobalTracer
		ctx, executionTracer = factory(ctx, execution)
		manager.InstallGlobal(executionTracer)
	}
	return ctx, manager.Hooks()
}
