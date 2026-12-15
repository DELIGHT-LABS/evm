package keeper

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/cosmos/evm/x/vm/types"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

type queryTrace struct {
	ctx      sdk.Context
	tracer   *tracers.Tracer
	deferred *deferredTraceHooks
	deadline context.Context
	cancel   context.CancelFunc
	span     trace.Span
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
	}
	prepared := &queryTrace{
		ctx:      traceCtx,
		tracer:   evmTracer,
		deferred: deferred,
		deadline: deadline,
		cancel:   cancel,
		span:     span,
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

func (t *queryTrace) result(candidate *txCandidateResult, finalState *statedb.StateDB) (json.RawMessage, error) {
	var resultState tracing.StateDB = finalState
	var finalErr error
	var output []byte
	switch candidate.response.VmError {
	case vm.ErrExecutionReverted.Error():
		finalErr, output = vm.ErrExecutionReverted, candidate.response.Ret
	case vm.ErrOutOfGas.Error():
		finalErr = vm.ErrOutOfGas
	}
	t.deferred.finish(finalErr, output, candidate.receipt, resultState)
	result, err := t.tracer.GetResult()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return result, nil
}
