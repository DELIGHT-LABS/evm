package keeper

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"

	"github.com/cosmos/evm/x/vm/tracer/prestate"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdktestutil "github.com/cosmos/cosmos-sdk/testutil"
)

func TestQueryTraceTimeoutStopsNestedMuxChildren(t *testing.T) {
	factory := queryTracerFactory{
		context:         &tracers.Context{},
		chainConfig:     params.AllDevChainProtocolChanges,
		observePrestate: true,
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
