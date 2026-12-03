package keeper

import (
	"github.com/cosmos/evm/x/vm/statedb"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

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
