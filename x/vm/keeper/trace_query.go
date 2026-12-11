package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/logger"
	ethparams "github.com/ethereum/go-ethereum/params"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	evmtrace "github.com/cosmos/evm/trace"
	"github.com/cosmos/evm/x/vm/statedb"
	"github.com/cosmos/evm/x/vm/tracer/prestate"
	"github.com/cosmos/evm/x/vm/types"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

type queryTrace struct {
	ctx          sdk.Context
	tracer       *tracers.Tracer
	deferred     *deferredTraceHooks
	prestateDiff *prestate.Diff
	deadline     context.Context
	cancel       context.CancelFunc
	span         trace.Span
}

func (k *Keeper) prepareQueryTrace(ctx sdk.Context, msg *core.Message, config traceTxConfig) (_ *queryTrace, err error) {
	traceConfig := config.traceConfig
	if traceConfig == nil {
		traceConfig = &types.TraceConfig{}
	}
	ctx, span := ctx.StartSpan(tracer, "traceTxWithMsg", trace.WithAttributes(
		attribute.String("tx_hash", config.txConfig.TxHash.Hex()),
		attribute.Int("tx_index", int(config.txConfig.TxIndex)), //#nosec G115 -- int overflow is not a concern here
		attribute.String("from", msg.From.Hex()),
	))
	defer func() {
		if err != nil {
			evmtrace.EndSpanErr(span, err)
		}
	}()

	var chainOverrides *ethparams.ChainConfig
	if traceConfig.Overrides != nil {
		chainOverrides = traceConfig.Overrides.EthereumConfig(types.GetEthChainConfig().ChainID)
	}
	sLogger := logger.NewStructLogger(&logger.Config{
		EnableMemory:     traceConfig.EnableMemory,
		DisableStorage:   traceConfig.DisableStorage,
		DisableStack:     traceConfig.DisableStack,
		EnableReturnData: traceConfig.EnableReturnData,
		Limit:            int(traceConfig.Limit),
		Overrides:        chainOverrides,
	})
	evmTracer := &tracers.Tracer{
		Hooks:     sLogger.Hooks(),
		GetResult: sLogger.GetResult,
		Stop:      sLogger.Stop,
	}
	// Validate the timeout before constructing a caller-supplied tracer.
	timeout := defaultTraceTimeout
	if traceConfig.Timeout != "" {
		timeout, err = time.ParseDuration(traceConfig.Timeout)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "timeout value: %s", err.Error())
		}
		if timeout <= 0 {
			return nil, status.Errorf(codes.InvalidArgument, "timeout must be positive, got %s", timeout)
		}
	}
	var prestateTargets []prestate.Target
	if traceConfig.Tracer != "" {
		factory := queryTracerFactory{
			context: &tracers.Context{
				BlockHash: common.BytesToHash(ctx.HeaderHash()),
				TxIndex:   int(config.txConfig.TxIndex), //#nosec G115 -- int overflow is not a concern here
				TxHash:    config.txConfig.TxHash,
			},
			chainConfig:     types.GetEthChainConfig(),
			observePrestate: !config.simulate || k.HasHooks(),
		}
		evmTracer, err = factory.newTracer(traceConfig.Tracer, json.RawMessage(traceConfig.TracerJsonConfig))
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		prestateTargets = factory.prestateTargets
	}

	deadline, cancel := context.WithTimeout(ctx.Context(), timeout)
	traceCtx := buildTraceCtx(ctx, msg.GasLimit)
	observedCtx, prestateDiff, err := k.preparePrestateTrace(traceCtx, config, prestateTargets)
	if err != nil {
		cancel()
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &queryTrace{
		ctx:          observedCtx,
		tracer:       evmTracer,
		deferred:     deferRootTrace(evmTracer.Hooks),
		prestateDiff: prestateDiff,
		deadline:     deadline,
		cancel:       cancel,
		span:         span,
	}, nil
}

// start watches the timeout using the prepared tracer's final Stop callback.
func (t *queryTrace) start() {
	stop := t.tracer.Stop
	go func() {
		<-t.deadline.Done()
		if errors.Is(t.deadline.Err(), context.DeadlineExceeded) {
			stop(errors.New("execution timeout"))
		}
	}()
}

func (t *queryTrace) close(err error) {
	t.cancel()
	evmtrace.EndSpanErr(t.span, err)
}

func (t *queryTrace) result(vmError string, candidate *txCandidateResult, finalState *statedb.StateDB) (*any, error) {
	var resultState tracing.StateDB = finalState
	if t.prestateDiff != nil {
		var err error
		store := finalState.GetContext().MultiStore()
		if candidate.hookFailed || candidate.outOfGas {
			store = nil // No candidate writes survived.
		}
		resultState, err = t.prestateDiff.Finish(finalState, candidate.traceOverridesDiscarded, store)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
	}
	var finalErr error
	var output []byte
	switch vmError {
	case vm.ErrExecutionReverted.Error():
		finalErr, output = vm.ErrExecutionReverted, candidate.response.Ret
	case vm.ErrOutOfGas.Error():
		finalErr = vm.ErrOutOfGas
	}
	t.deferred.finish(finalErr, output, candidate.receipt, resultState)
	var result any
	result, err := t.tracer.GetResult()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &result, nil
}
