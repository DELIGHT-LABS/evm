package keeper

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/cosmos/evm/x/vm/statedb"
	"github.com/cosmos/evm/x/vm/tracer/prestate"
	"github.com/cosmos/evm/x/vm/types"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

func (k *Keeper) preparePrestateTrace(ctx sdk.Context, traceConfig traceTxConfig, targets []prestate.Target) (sdk.Context, *prestate.Diff, error) {
	if len(targets) == 0 && (traceConfig.stateOverrides == nil || !traceConfig.simulate || !k.HasHooks()) {
		return ctx, nil, nil
	}
	tracked := make(map[common.Address]prestate.OverrideTracking)
	if overrides := traceConfig.stateOverrides; overrides != nil {
		for addr, override := range *overrides {
			var fields prestate.OverrideTracking
			if override.Code != nil {
				fields |= prestate.TrackCode
			}
			if override.Nonce != nil {
				fields |= prestate.TrackNonce
			}
			if override.Balance != nil && *override.Balance != nil {
				fields |= prestate.TrackBalance
			}
			if override.State != nil || (override.StateDiff != nil && len(*override.StateDiff) != 0) {
				fields |= prestate.TrackStorage
			}
			if fields != 0 {
				tracked[addr] = fields
			}
		}
	}
	if len(targets) == 0 && len(tracked) == 0 {
		return ctx, nil, nil
	}
	before := statedb.New(ctx, k, traceConfig.txConfig)
	if overrides := traceConfig.stateOverrides; overrides != nil {
		// Mirror the execution baseline without publishing overrides to the SDK.
		blockTime := uint64(ctx.BlockHeader().Time.Unix()) // #nosec G115 -- matches EVM block time
		rules := types.GetEthChainConfig().Rules(big.NewInt(ctx.BlockHeight()), true, blockTime)
		if _, err := k.applyStateOverrides(ctx, before, rules, overrides); err != nil {
			return ctx, nil, fmt.Errorf("failed to apply prestate overrides: %w", err)
		}
	}
	observed, diff := prestate.PrepareAll(ctx, prestate.Config{
		Before:    before,
		Codec:     k.cdc,
		Store:     k.storeKey,
		Overrides: tracked,
	}, targets...)
	return observed, diff, nil
}
