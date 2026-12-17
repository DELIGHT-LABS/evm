package keeper

import (
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/core"
	"github.com/stretchr/testify/require"

	errorsmod "cosmossdk.io/errors"
)

func TestIsGasValidationError(t *testing.T) {
	require.True(t, isGasValidationError(errorsmod.Wrap(core.ErrIntrinsicGas, "apply message"), false))
	require.True(t, isGasValidationError(errorsmod.Wrap(core.ErrFloorDataGas, "data floor"), false))
	require.False(t, isGasValidationError(errors.Join(core.ErrIntrinsicGas, errors.New("reader unavailable")), false))
	overflow := errorsmod.Wrap(core.ErrGasUintOverflow, "intrinsic gas")
	require.False(t, isGasValidationError(overflow, false))
	require.True(t, isGasValidationError(overflow, true))
}
