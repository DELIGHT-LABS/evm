package integration

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/cosmos/evm/testutil/integration/evm/network"
	"github.com/cosmos/evm/utils"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	vmglobal "github.com/cosmos/evm/x/vm/tracer/global"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

type traceDenial struct{}

func (traceDenial) Error() string      { return "denied" }
func (traceDenial) RevertData() []byte { return []byte{0xde, 0xad} }

type encodedInfrastructure struct{}

func (encodedInfrastructure) Error() string { return "storage unavailable" }

// encodedObserver preserves joined causes without carrying its own revert data.
type encodedObserver struct{ cause error }

func (e encodedObserver) Error() string   { return e.cause.Error() }
func (e encodedObserver) Unwrap() []error { return []error{encodedInfrastructure{}, e.cause} }

type finalizingTrace struct {
	vmglobal.Collector
	failure  error
	start    func(*tracing.VMContext)
	end      func(error)
	finalize func(*ethtypes.Receipt, error) error
}

func (t *finalizingTrace) FinalizeExecution(ctx sdk.Context, receipt *ethtypes.Receipt, err error) error {
	if t.finalize != nil {
		return t.finalize(receipt, err)
	}
	return t.Collector.FinalizeExecution(ctx, receipt, err)
}

func (t *finalizingTrace) Hooks() *tracing.Hooks {
	hooks := *t.Collector.Hooks()
	start := hooks.OnTxStart
	hooks.OnTxStart = func(ctx *tracing.VMContext, tx *ethtypes.Transaction, sender common.Address) {
		if start != nil {
			start(ctx, tx, sender)
		}
		if t.start != nil {
			t.start(ctx)
		}
	}
	end := hooks.OnTxEnd
	hooks.OnTxEnd = func(receipt *ethtypes.Receipt, err error) {
		if t.end != nil {
			t.end(err)
		}
		if end != nil {
			end(receipt, err)
		}
		if t.failure != nil {
			t.LatchError(t.failure)
		}
	}
	return &hooks
}

func TestDeliveryWithoutHooksClassifiesDomainFailures(t *testing.T) {
	nw := network.NewUnitTestNetwork(createNetworkApp)
	ctx := nw.GetContext()
	keeper := nw.App.GetEVMKeeper()
	require.False(t, keeper.HasHooks())
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	target := common.HexToAddress("0x4567")
	state := nw.GetStateDB()
	state.SetCode(target, common.FromHex("0x600160005500"), tracing.CodeChangeUnspecified)
	require.NoError(t, state.Commit())
	blockTime, err := utils.SafeUint64(ctx.BlockTime().Unix())
	require.NoError(t, err)
	signer := ethtypes.MakeSigner(vmtypes.GetEthChainConfig(), big.NewInt(ctx.BlockHeight()), blockTime)
	tx, err := ethtypes.SignNewTx(key, signer, &ethtypes.LegacyTx{To: &target, Gas: 200000, GasPrice: big.NewInt(0), Value: big.NewInt(0)})
	require.NoError(t, err)
	var failure error
	keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.Tracer) {
		ctx, tr := vmglobal.TxTraceFactory(ctx, info)
		return ctx, &finalizingTrace{Collector: tr.(vmglobal.Collector), failure: failure}
	})
	baselineCtx, _ := ctx.CacheContext()
	baselineCtx = baselineCtx.WithGasMeter(storetypes.NewGasMeter(200000))
	baseline, err := keeper.ApplyTransaction(baselineCtx, tx)
	require.NoError(t, err)
	require.False(t, baseline.Failed())
	require.Equal(t, common.HexToHash("0x1"), keeper.GetState(baselineCtx, target, common.Hash{}))
	for _, tc := range []struct {
		name   string
		cause  error
		reject bool
	}{
		{"observer rejects", encodedObserver{cause: encodedInfrastructure{}}, true},
		{"domain fails without committing", traceDenial{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure = tc.cause
			actualCtx, _ := ctx.CacheContext()
			actualCtx = actualCtx.WithGasMeter(storetypes.NewGasMeter(200000))
			actual, err := keeper.ApplyTransaction(actualCtx, tx)
			if tc.reject {
				require.ErrorContains(t, err, "EVM execution rejected")
				require.ErrorContains(t, err, "storage unavailable")
				require.Nil(t, actual)
				require.Equal(t, actualCtx.GasMeter().Limit(), actualCtx.GasMeter().GasConsumed())
			} else {
				require.NoError(t, err)
				require.True(t, actual.Failed())
				require.Equal(t, vm.ErrExecutionReverted.Error(), actual.VmError)
				require.Equal(t, []byte{0xde, 0xad}, actual.Ret)
				require.Positive(t, actual.GasUsed)
				require.Equal(t, actual.GasUsed, actualCtx.GasMeter().GasConsumed())
				require.Less(t, actualCtx.GasMeter().GasConsumed(), actualCtx.GasMeter().Limit())
			}
			actualCtx = actualCtx.WithGasMeter(storetypes.NewInfiniteGasMeter())
			require.Equal(t, common.Hash{}, keeper.GetState(actualCtx, target, common.Hash{}))
			require.Equal(t, common.Hash{}, keeper.GetState(ctx, target, common.Hash{}))
		})
	}
}

type unmarkedDomainError struct{}

func (unmarkedDomainError) Error() string      { return "unmarked domain rejection" }
func (unmarkedDomainError) RevertData() []byte { return []byte{0xde, 0xad} }

func TestUnmarkedDomainCauseIsFailedOutcome(t *testing.T) {
	nw := network.NewUnitTestNetwork(createNetworkApp)
	ctx := nw.GetContext()
	keeper := nw.App.GetEVMKeeper()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	target := common.HexToAddress("0x4567")
	state := nw.GetStateDB()
	state.SetCode(target, common.FromHex("0x600160005500"), tracing.CodeChangeUnspecified)
	require.NoError(t, state.Commit())
	blockTime, err := utils.SafeUint64(ctx.BlockTime().Unix())
	require.NoError(t, err)
	signer := ethtypes.MakeSigner(vmtypes.GetEthChainConfig(), big.NewInt(ctx.BlockHeight()), blockTime)
	tx, err := ethtypes.SignNewTx(key, signer, &ethtypes.LegacyTx{To: &target, Gas: 200000, GasPrice: big.NewInt(0), Value: big.NewInt(0)})
	require.NoError(t, err)

	keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.Tracer) {
		ctx, tr := vmglobal.TxTraceFactory(ctx, info)
		return ctx, &finalizingTrace{Collector: tr.(vmglobal.Collector), failure: unmarkedDomainError{}}
	})

	response, err := keeper.ApplyTransaction(ctx, tx)
	require.NoError(t, err, "expected unmarked domain error with revert data to yield failed receipt, not Go error")
	require.NotNil(t, response)
	require.True(t, response.Failed())
	require.Equal(t, "execution reverted", response.VmError)
	require.Equal(t, []byte{0xde, 0xad}, response.Ret)
	require.Equal(t, common.Hash{}, nw.GetStateDB().GetState(target, common.Hash{}), "state changes must not be committed on domain failure")
}
