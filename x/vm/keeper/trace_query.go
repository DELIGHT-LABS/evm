package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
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
	done         chan struct{}
	closed       atomic.Bool
	span         trace.Span
}

func (k *Keeper) prepareQueryTrace(ctx sdk.Context, input txCandidateInput, traceConfig *types.TraceConfig) (_ *queryTrace, err error) {
	if traceConfig == nil {
		traceConfig = &types.TraceConfig{}
	}
	ctx, span := ctx.StartSpan(tracer, "prepareQueryTrace", trace.WithAttributes(
		attribute.String("tx_hash", input.txConfig.TxHash.Hex()),
		attribute.Int("tx_index", int(input.txConfig.TxIndex)), //#nosec G115 -- int overflow is not a concern here
		attribute.String("from", input.msg.From.Hex()),
	))
	defer func() {
		if err != nil {
			evmtrace.EndSpanErr(span, err)
		}
	}()

	timeout, err := ParseTraceTimeout(traceConfig.Timeout)
	if err != nil {
		return nil, err
	}
	var prestateTargets []prestate.Target
	var evmTracer *tracers.Tracer
	if traceConfig.Tracer == "" {
		var chainOverrides *ethparams.ChainConfig
		if traceConfig.Overrides != nil {
			chainOverrides = traceConfig.Overrides.EthereumConfig(types.GetEthChainConfig().ChainID)
		}
		log := logger.NewStructLogger(&logger.Config{
			EnableMemory: traceConfig.EnableMemory, DisableStorage: traceConfig.DisableStorage,
			DisableStack: traceConfig.DisableStack, EnableReturnData: traceConfig.EnableReturnData,
			Limit: int(traceConfig.Limit), Overrides: chainOverrides,
		})
		evmTracer = &tracers.Tracer{Hooks: log.Hooks(), GetResult: log.GetResult, Stop: log.Stop}
		synchronizeNativeTracer(evmTracer)
	} else {
		factory := queryTracerFactory{
			context: &tracers.Context{
				BlockHash: common.BytesToHash(ctx.HeaderHash()),
				TxIndex:   int(input.txConfig.TxIndex), //#nosec G115 -- int overflow is not a concern here
				TxHash:    input.txConfig.TxHash,
			},
			chainConfig: types.GetEthChainConfig(),
		}
		evmTracer, err = factory.newTracer(traceConfig.Tracer, json.RawMessage(traceConfig.TracerJsonConfig))
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		prestateTargets = factory.prestateTargets
	}

	deadline, cancel := context.WithTimeout(ctx.Context(), timeout)
	traceCtx := buildTraceCtx(ctx, input.msg.GasLimit)
	deferred := deferRootTrace(evmTracer.Hooks)
	var before *statedb.StateDB
	if input.isSimulation() {
		// Both debug callbacks and diff tracing start before fee and nonce.
		before, _, err = k.simulationBaseline(traceCtx, input)
		if err != nil {
			cancel()
			return nil, status.Error(codes.Internal, err.Error())
		}
		deferred.state.StateDB = before
	} else if ctx.IsReplay() {
		before = k.preAnteState(traceCtx, input)
		deferred.state.StateDB = before
	}
	var prestateDiff *prestate.Diff
	if len(prestateTargets) != 0 || (input.isSimulation() && k.HasHooks() && input.overrides != nil) {
		if before == nil {
			before = statedb.New(traceCtx, k, input.txConfig)
		}
		traceCtx, prestateDiff = prestate.PrepareAll(traceCtx, prestate.Config{Before: before, Store: k.storeKey}, prestateTargets...)
	}
	prepared := &queryTrace{
		ctx:          traceCtx,
		tracer:       evmTracer,
		deferred:     deferred,
		prestateDiff: prestateDiff,
		deadline:     deadline,
		cancel:       cancel,
		done:         make(chan struct{}),
		span:         span,
	}
	prepared.start()
	return prepared, nil
}

// ParseTraceTimeout returns the default for an omitted timeout.
func ParseTraceTimeout(value string) (time.Duration, error) {
	if value == "" {
		return defaultTraceTimeout, nil
	}
	timeout, err := time.ParseDuration(value)
	if err != nil {
		return 0, status.Errorf(codes.InvalidArgument, "timeout value: %s", err)
	}
	if timeout <= 0 {
		return 0, status.Errorf(codes.InvalidArgument, "timeout must be positive, got %s", timeout)
	}
	return timeout, nil
}

// start watches the timeout and request cancellation using the prepared
// tracer's final Stop callback.
func (t *queryTrace) start() {
	stop := t.tracer.Stop
	if stop == nil {
		return
	}
	go func() {
		select {
		case <-t.done:
			return
		case <-t.deadline.Done():
			if t.closed.Load() {
				return
			}
			stop(t.deadlineError())
		}
	}()
}

func (t *queryTrace) deadlineError() error {
	if t.deadline == nil {
		return nil
	}
	err := t.deadline.Err()
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("execution timeout")
	}
	return err
}

func (t *queryTrace) close(err error) {
	if t.closed.CompareAndSwap(false, true) && t.done != nil {
		close(t.done)
	}
	if t.cancel != nil {
		t.cancel()
	}
	if t.span != nil {
		evmtrace.EndSpanErr(t.span, err)
	}
}

func (t *queryTrace) result(candidate *txCandidateResult, finalState *statedb.StateDB) (json.RawMessage, error) {
	var resultState tracing.StateDB = finalState
	if t.prestateDiff != nil {
		if err := t.deadlineError(); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		var err error
		resultState, err = t.prestateDiff.Finish(finalState, candidate.traceOverrides)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
	}
	var finalErr error
	var output []byte
	switch candidate.response.VmError {
	case vm.ErrExecutionReverted.Error():
		finalErr, output = vm.ErrExecutionReverted, candidate.response.Ret
	case vm.ErrOutOfGas.Error():
		finalErr = vm.ErrOutOfGas
	}
	// An interrupted callTracer may never have recorded the root frame.
	if err := t.deadlineError(); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	t.deferred.finish(finalErr, output, candidate.receipt, resultState)
	result, err := t.tracer.GetResult()
	if stopped := t.deadlineError(); stopped != nil {
		return nil, status.Error(codes.Internal, stopped.Error())
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return result, nil
}
