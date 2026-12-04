package keeper

import (
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/core"

	"github.com/cosmos/evm/server/config"
	"github.com/cosmos/evm/x/vm/types"

	errorsmod "cosmossdk.io/errors"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// Keep view shortfalls distinct from the post-hook's own exhausted meter.
type viewOutOfGasError struct{ error }

func (e viewOutOfGasError) Unwrap() error { return e.error }
func (e viewOutOfGasError) Cause() error  { return e.error }

func wrapViewOutOfGas(ctx sdk.Context, cause error) error {
	allowViewGasRetry, estimating := viewGasRetryFromContext(ctx)
	if !estimating {
		return cause
	}
	err := viewOutOfGasError{cause}
	if allowViewGasRetry {
		return types.NewEstimateGasBudgetError(err)
	}
	return err
}

// RemainingEVMViewGas checks the budget before a caller performs metered SDK
// reads to prepare a view. Pass nil to the view itself unless it has a separate cap.
func RemainingEVMViewGas(ctx sdk.Context) (uint64, error) {
	remaining := ctx.GasMeter().GasRemaining()
	if remaining == 0 {
		return 0, wrapViewOutOfGas(ctx, errorsmod.Wrap(sdkerrors.ErrOutOfGas, "no gas remaining for EVM view call"))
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

func isIntrinsicGasShortfall(err error) bool {
	// A joined failure or a domain rejection is not a gas-only shortfall.
	for ; err != nil; err = errors.Unwrap(err) {
		if _, ok := err.(types.RevertDataCarrier); ok {
			return false
		}
		if err == core.ErrIntrinsicGas || err == core.ErrFloorDataGas {
			return true
		}
	}
	return false
}
