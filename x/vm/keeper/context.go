package keeper

import (
	"context"

	"github.com/cosmos/evm/x/vm/statedb"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

type deliveryTraceKey struct{}

// WithDeliveryTrace binds the observer to this replay's parent context.
func WithDeliveryTrace(ctx context.Context, trace *DeliveryTrace) context.Context {
	return context.WithValue(ctx, deliveryTraceKey{}, trace)
}

func deliveryTraceFromContext(ctx sdk.Context) *DeliveryTrace {
	trace, _ := ctx.Value(deliveryTraceKey{}).(*DeliveryTrace)
	return trace
}

type evmViewStateKey struct{}

// WithEVMViewState binds the current EVM state as the read source for
// CallEVMViewWithData. Pass the derived context only to synchronous reads in
// the current callback; do not retain it beyond the enclosing execution.
func WithEVMViewState(ctx sdk.Context, live *statedb.StateDB) sdk.Context {
	return ctx.WithValue(evmViewStateKey{}, live)
}

func evmViewStateFromContext(ctx sdk.Context) *statedb.StateDB {
	live, _ := ctx.Value(evmViewStateKey{}).(*statedb.StateDB)
	return live
}

type viewGasRetryKey struct{}

// Only estimate probes set this key: false preserves the upper bound's failure,
// while true lets a view gas shortfall rule out just the current probe.
func withViewGasRetry(ctx sdk.Context, allowViewGasRetry bool) sdk.Context {
	return ctx.WithValue(viewGasRetryKey{}, allowViewGasRetry)
}

func viewGasRetryFromContext(ctx sdk.Context) (allowViewGasRetry, estimating bool) {
	if ctx.Context() == nil {
		return false, false
	}
	allowViewGasRetry, estimating = ctx.Value(viewGasRetryKey{}).(bool)
	return allowViewGasRetry, estimating
}
