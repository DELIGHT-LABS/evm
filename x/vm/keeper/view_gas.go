package keeper

import (
	"errors"
	"math/big"

	"github.com/cosmos/evm/server/config"
	"github.com/cosmos/evm/x/vm/types"

	errorsmod "cosmossdk.io/errors"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// parentGasShortfall marks an internal EVM call or isolated view that ran out
// of the enclosing caller's gas budget rather than an independent cap.
type parentGasShortfall struct {
	error
	view       bool
	estimating bool
}

func (e parentGasShortfall) Unwrap() error { return e.error }
func (e parentGasShortfall) Cause() error  { return e.error }

func wrapParentGasShortfall(ctx sdk.Context, cause error, view bool) error {
	allowRetry, estimating := viewGasRetryFromContext(ctx)
	err := parentGasShortfall{error: cause, view: view, estimating: estimating}
	if estimating && allowRetry {
		return types.NewEstimateGasBudgetError(err)
	}
	return err
}

func isParentViewOutOfGas(err error) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		switch e := err.(type) {
		case types.MultiErrorUnwrapper, types.RevertDataCarrier, *domainRejectionError:
			return false
		case parentGasShortfall:
			return e.view && !e.estimating
		}
	}
	return false
}

// RemainingEVMViewGas checks the budget before a caller performs metered SDK
// reads to prepare a view. Pass nil to the view itself unless it has a separate cap.
func RemainingEVMViewGas(ctx sdk.Context) (uint64, error) {
	remaining := ctx.GasMeter().GasRemaining()
	if remaining == 0 {
		return 0, wrapParentGasShortfall(ctx, errorsmod.Wrap(sdkerrors.ErrOutOfGas, "no gas remaining for EVM view call"), true)
	}
	return remaining, nil
}

func calculateCallGasLimit(remaining uint64, gasCap *big.Int) uint64 {
	ceiling := config.DefaultGasCap
	if gasCap != nil && gasCap.Sign() > 0 && gasCap.IsUint64() {
		ceiling = min(ceiling, gasCap.Uint64())
	}
	return min(remaining, ceiling)
}
