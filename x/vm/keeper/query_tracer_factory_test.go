package keeper

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cosmos/evm/x/vm/tracer/prestate"
	"github.com/cosmos/evm/x/vm/types"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdktestutil "github.com/cosmos/cosmos-sdk/testutil"
)

func TestNativeConfigValidationSkipsJSInMux(t *testing.T) {
	require.NoError(t, types.SetChainConfig(nil))
	t.Cleanup(types.NewEVMConfigurator().ResetTestConfig)
	// geth treats unregistered names as JS source.
	require.NoError(t, ValidateNativeTracerConfig("invalid JS", nil))
	require.NoError(t, ValidateNativeTracerConfig("muxTracer", json.RawMessage(`{
		"callTracer": {}, "muxTracer": {"invalid JS": {}}
	}`)))
}

func TestQueryTraceRejectsNonpositiveTimeoutBeforeTracerConfig(t *testing.T) {
	ctx := sdktestutil.DefaultContext(storetypes.NewKVStoreKey("evm"), storetypes.NewTransientStoreKey("transient"))
	k := &Keeper{}
	for _, timeout := range []string{"0s", "-1s"} {
		t.Run(timeout, func(t *testing.T) {
			trace, err := k.prepareQueryTrace(ctx, txCandidateInput{}, &types.TraceConfig{
				Tracer: "muxTracer", TracerJsonConfig: "{", Timeout: timeout,
			})
			require.Nil(t, trace)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.ErrorContains(t, err, "timeout must be positive")
		})
	}
}

func TestQueryTraceTimeoutStopsNestedMuxChildren(t *testing.T) {
	factory := queryTracerFactory{
		context:     &tracers.Context{},
		chainConfig: params.AllDevChainProtocolChanges,
	}
	mux, err := factory.newTracer("muxTracer", json.RawMessage(`{
		"prestateTracer":{"diffMode":true},
		"muxTracer":{"prestateTracer":{"diffMode":true}}
	}`))
	require.NoError(t, err)
	require.Len(t, factory.prestateTargets, 2)
	key := storetypes.NewKVStoreKey("evm")
	ctx := sdktestutil.DefaultContext(key, storetypes.NewTransientStoreKey("transient"))
	prestate.PrepareAll(ctx, prestate.Config{Store: key}, factory.prestateTargets...)

	stopped := make(chan struct{})
	stop := mux.Stop
	mux.Stop = func(err error) {
		stop(err)
		close(stopped)
	}
	deadline, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	trace := &queryTrace{tracer: mux, deadline: deadline}
	trace.start()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("timed-out trace did not stop the mux")
	}
	for _, target := range factory.prestateTargets {
		raw, err := target.Tracer.GetResult()
		require.EqualError(t, err, "execution timeout")
		require.Empty(t, raw)
	}
}

func TestQueryTraceParentCancelStopsNestedMuxChildren(t *testing.T) {
	factory := queryTracerFactory{
		context:     &tracers.Context{},
		chainConfig: params.AllDevChainProtocolChanges,
	}
	mux, err := factory.newTracer("muxTracer", json.RawMessage(`{
		"prestateTracer":{"diffMode":true},
		"muxTracer":{"prestateTracer":{"diffMode":true}}
	}`))
	require.NoError(t, err)
	require.Len(t, factory.prestateTargets, 2)
	key := storetypes.NewKVStoreKey("evm")
	ctx := sdktestutil.DefaultContext(key, storetypes.NewTransientStoreKey("transient"))
	prestate.PrepareAll(ctx, prestate.Config{Store: key}, factory.prestateTargets...)

	stopped := make(chan error, 1)
	stop := mux.Stop
	mux.Stop = func(err error) {
		stop(err)
		stopped <- err
	}
	parentCtx, cancelParent := context.WithCancel(context.Background())
	deadline, cancel := context.WithTimeout(parentCtx, time.Hour)
	trace := &queryTrace{
		tracer:   mux,
		deadline: deadline,
		cancel:   cancel,
		done:     make(chan struct{}),
	}
	defer trace.close(nil)
	trace.start()

	cancelParent()
	select {
	case stopErr := <-stopped:
		require.ErrorIs(t, stopErr, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("canceled trace did not stop the mux")
	}
	for _, target := range factory.prestateTargets {
		raw, err := target.Tracer.GetResult()
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, raw)
	}
}

func TestQueryTraceCloseDoesNotStopTracer(t *testing.T) {
	var stopCalled atomic.Bool
	deadline, cancel := context.WithTimeout(context.Background(), time.Hour)
	trace := &queryTrace{
		tracer:   &tracers.Tracer{Stop: func(error) { stopCalled.Store(true) }},
		deadline: deadline,
		cancel:   cancel,
		done:     make(chan struct{}),
	}
	trace.start()
	trace.close(nil)
	trace.close(nil)
	require.Eventually(t, func() bool {
		return deadline.Err() != nil
	}, time.Second, time.Millisecond)
	require.False(t, stopCalled.Load())
}
