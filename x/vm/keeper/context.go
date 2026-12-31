package keeper

import (
	"context"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"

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

// EVMViewStateFromContext returns the live state bound by [WithEVMViewState],
// or nil if unset. Callers may inspect surviving logs via Logs or LogsByAddress.
// The returned state is read-only. Callers must not mutate it or retain it
// beyond the enclosing synchronous callback.
//
// For isolated EVM view execution, use [Keeper.CallEVMViewWithData].
// [statedb.NewBranch] preserves the supplied context's EVM view state binding
// and tracer manager.
func EVMViewStateFromContext(ctx sdk.Context) *statedb.StateDB {
	if ctx.Context() == nil {
		return nil
	}
	live, _ := ctx.Value(evmViewStateKey{}).(*statedb.StateDB)
	return live
}

// Nested views inherit the precompile set and its access-list rules.
type overriddenPrecompilesKey struct{}

type overriddenPrecompiles struct {
	contracts           vm.PrecompiledContracts
	coldStaticAddresses map[common.Address]struct{}
}

func withOverriddenPrecompiles(ctx sdk.Context, precompiles overriddenPrecompiles) sdk.Context {
	return ctx.WithValue(overriddenPrecompilesKey{}, precompiles)
}

func overriddenPrecompilesFromContext(ctx sdk.Context) overriddenPrecompiles {
	precompiles, _ := ctx.Value(overriddenPrecompilesKey{}).(overriddenPrecompiles)
	return precompiles
}

type preExecutionGasKey struct{}

// WithPreExecutionGas records the total cost of successful application checks
// for this transaction's single Ethereum message, before the ante meter resets.
func WithPreExecutionGas(ctx sdk.Context, gas uint64) sdk.Context {
	return ctx.WithValue(preExecutionGasKey{}, gas)
}

func PreExecutionGasFromContext(ctx sdk.Context) uint64 {
	gas, _ := ctx.Value(preExecutionGasKey{}).(uint64)
	return gas
}

type viewGasRetryKey struct{}

// Only estimate probes set this key; false marks the upper bound.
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
