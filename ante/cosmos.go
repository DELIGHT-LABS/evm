package ante

import (
	cosmosante "github.com/cosmos/evm/ante/cosmos"
	evmante "github.com/cosmos/evm/ante/evm"
	feemarkettypes "github.com/cosmos/evm/x/feemarket/types"
	evmtypes "github.com/cosmos/evm/x/vm/types"
	ibcante "github.com/cosmos/ibc-go/v11/modules/core/ante"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/auth/ante"
	sdkvesting "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
)

type feeParamsKey struct{}

func checkDynamicFee(ctx sdk.Context, tx sdk.Tx) (sdk.Coins, int64, error) {
	params := ctx.Value(feeParamsKey{}).(*feemarkettypes.Params)
	check := evmante.NewDynamicFeeChecker(params)
	return check(ctx, tx)
}

// newCosmosAnteHandler creates the default ante handler for Cosmos transactions
func newCosmosAnteHandler(ctx sdk.Context, options HandlerOptions, deduct ante.DeductFeeDecorator) sdk.AnteHandler {
	feemarketParams := options.FeeMarketKeeper.GetParams(ctx)

	decorators := []sdk.AnteDecorator{
		cosmosante.NewRejectMessagesDecorator(), // reject MsgEthereumTxs
		cosmosante.NewAuthzLimiterDecorator( // disable the Msg types that cannot be included on an authz.MsgExec msgs field
			sdk.MsgTypeURL(&evmtypes.MsgEthereumTx{}),
			sdk.MsgTypeURL(&sdkvesting.MsgCreateVestingAccount{}),
		),
		ante.NewSetUpContextDecorator(),
		ante.NewExtensionOptionsDecorator(options.ExtensionOptionChecker),
		ante.NewValidateBasicDecorator(),
		ante.NewTxTimeoutHeightDecorator(),
		ante.NewValidateMemoDecorator(options.AccountKeeper),
		cosmosante.NewMinGasPriceDecorator(&feemarketParams),
		ante.NewConsumeGasForTxSizeDecorator(options.AccountKeeper),
		deduct,
		// SetPubKeyDecorator must be called before all signature verification decorators
		ante.NewSetPubKeyDecorator(options.AccountKeeper),
		ante.NewValidateSigCountDecorator(options.AccountKeeper),
		ante.NewSigGasConsumeDecorator(options.AccountKeeper, options.SigGasConsumer),
		ante.NewSigVerificationDecorator(options.AccountKeeper, options.SignModeHandler),
		ante.NewIncrementSequenceDecorator(options.AccountKeeper),
	}
	if options.IBCKeeper != nil {
		decorators = append(decorators, ibcante.NewRedundantRelayDecorator(options.IBCKeeper))
	}
	handler := sdk.ChainAnteDecorators(decorators...)
	if !options.DynamicFeeChecker {
		return handler
	}
	return func(ctx sdk.Context, tx sdk.Tx, sim bool) (sdk.Context, error) {
		// Reuse the pre-setup read so fee checking incurs no extra KV gas.
		return handler(ctx.WithValue(feeParamsKey{}, &feemarketParams), tx, sim)
	}
}
