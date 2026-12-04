package keeper

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/core"
	"github.com/stretchr/testify/require"

	"github.com/cosmos/evm/server/config"
	"github.com/cosmos/evm/x/vm/types"

	errorsmod "cosmossdk.io/errors"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

func TestCalculateCallGasLimit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		remaining uint64
		cap       *big.Int
		limit     uint64
	}{
		{"parent only", 30, nil, 30},
		{"nonpositive cap ignored", 30, big.NewInt(-1), 30},
		{"oversized cap", 30, new(big.Int).Lsh(big.NewInt(1), 64), 30},
		{"independent cap", 60, big.NewInt(30), 30},
		{"independent cap tied", 30, big.NewInt(30), 30},
		{"fixed ceiling", config.DefaultGasCap + 1, nil, config.DefaultGasCap},
		{"fixed ceiling tied", config.DefaultGasCap, nil, config.DefaultGasCap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.limit, calculateCallGasLimit(tc.remaining, tc.cap))
		})
	}
}

func TestEmptyViewBudgetBeforeSDKReads(t *testing.T) {
	ctx := sdk.Context{}.WithContext(context.Background()).WithGasMeter(storetypes.NewGasMeter(0))
	upper := withViewGasRetry(ctx, false)
	lower := withViewGasRetry(ctx, true)
	for _, tc := range []struct {
		name  string
		ctx   sdk.Context
		retry bool
	}{
		{"ordinary query", ctx, false},
		{"highest estimate", upper, false},
		{"lower probe", lower, true},
		{"nested lower probe", lower.WithGasMeter(storetypes.NewGasMeter(0)), true},
		{"nested highest estimate", upper.WithGasMeter(storetypes.NewGasMeter(0)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remaining, err := RemainingEVMViewGas(tc.ctx)
			require.Zero(t, remaining)
			require.ErrorIs(t, err, sdkerrors.ErrOutOfGas)
			space, code, _ := errorsmod.ABCIInfo(err, false)
			require.Equal(t, sdkerrors.ErrOutOfGas.Codespace(), space)
			require.Equal(t, sdkerrors.ErrOutOfGas.ABCICode(), code)
			require.Equal(t, tc.retry, types.IsEstimateGasBudgetError(err))
		})
	}
}

func TestPostHookPreservesViewFailureClassification(t *testing.T) {
	ctx := sdk.Context{}.WithContext(context.Background())
	_, outOfGas, err := executePostTxHooks(ctx, 100, func(hookCtx sdk.Context) error {
		hookCtx = withViewGasRetry(hookCtx, false)
		_, err := RemainingEVMViewGas(hookCtx.WithGasMeter(storetypes.NewGasMeter(0)))
		return err
	})
	require.False(t, outOfGas)
	require.ErrorIs(t, err, sdkerrors.ErrOutOfGas)
	require.False(t, types.IsEstimateGasBudgetError(err))

	other := errors.New("observer unavailable")
	_, outOfGas, err = executePostTxHooks(ctx, 0, func(hookCtx sdk.Context) error {
		_, err := RemainingEVMViewGas(withViewGasRetry(hookCtx, true))
		return errors.Join(err, other)
	})
	require.False(t, outOfGas)
	require.ErrorIs(t, err, other)
	require.False(t, types.IsEstimateGasBudgetError(err))
}

func TestIsIntrinsicGasShortfall(t *testing.T) {
	require.True(t, isIntrinsicGasShortfall(errorsmod.Wrap(core.ErrIntrinsicGas, "apply message")))
	require.True(t, isIntrinsicGasShortfall(errorsmod.Wrap(core.ErrFloorDataGas, "data floor")))
	require.False(t, isIntrinsicGasShortfall(errors.Join(core.ErrIntrinsicGas, errors.New("reader unavailable"))))
}
