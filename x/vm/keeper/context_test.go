package keeper_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"

	"github.com/cosmos/evm/testutil/constants"
	feemarkettypes "github.com/cosmos/evm/x/feemarket/types"
	"github.com/cosmos/evm/x/vm/keeper"
	"github.com/cosmos/evm/x/vm/statedb"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

func TestEVMViewStateFromContext(t *testing.T) {
	require.Nil(t, keeper.EVMViewStateFromContext(sdk.Context{}))
	ctx := sdk.Context{}.WithContext(t.Context()).WithEventManager(sdk.NewEventManager())
	require.Nil(t, keeper.EVMViewStateFromContext(ctx))

	live := statedb.New(ctx, nil, statedb.NewEmptyTxConfig())
	bound := keeper.WithEVMViewState(ctx, live)
	surviving := &ethtypes.Log{Data: []byte{1}}
	live.AddLog(surviving)
	snapshot := live.Snapshot()
	live.AddLog(&ethtypes.Log{Data: []byte{2}})
	live.RevertToSnapshot(snapshot)

	got := keeper.EVMViewStateFromContext(bound)
	require.Same(t, live, got)
	require.Equal(t, []*ethtypes.Log{surviving}, got.Logs())
	require.Nil(t, keeper.EVMViewStateFromContext(keeper.WithEVMViewState(bound, nil)))
}

type viewStatePrecompile struct {
	mockPrecompiledContract
	sawClearedBinding bool
}

func (p *viewStatePrecompile) Run(evm *vm.EVM, _ *vm.Contract, _ bool) ([]byte, error) {
	ctx := evm.StateDB.(*statedb.StateDB).GetContext()
	p.sawClearedBinding = keeper.EVMViewStateFromContext(ctx) == nil
	return nil, nil
}

func (suite *KeeperTestSuite) TestCallEVMViewWithDataClearsLiveBinding() {
	ctx := suite.ctx.WithConsensusParams(cmtproto.ConsensusParams{Block: &cmtproto.BlockParams{MaxGas: -1}})
	k := suite.vmKeeper
	config := vmtypes.NewEVMConfigurator().WithEVMCoinInfo(constants.ChainsCoinInfo[constants.EighteenDecimalsChainID])
	suite.T().Cleanup(config.ResetTestConfig)
	suite.Require().NoError(config.Configure())
	fees := feemarkettypes.DefaultParams()
	suite.fmKeeper.On("GetParams", mock.Anything).Return(fees)
	suite.fmKeeper.On("GetBaseFee", mock.Anything).Return(fees.BaseFee)

	from, target := common.HexToAddress("0x1234"), common.HexToAddress("0x5678")
	probe := &viewStatePrecompile{mockPrecompiledContract: mockPrecompiledContract{address: target}}
	suite.erc20Keeper.On("GetERC20PrecompileInstance", mock.Anything, target).Return(probe, true, nil).Once()
	live := statedb.New(ctx, k, statedb.NewEmptyTxConfig())
	live.CreateAccount(from)
	live.CreateAccount(target)
	bound := keeper.WithEVMViewState(ctx, live)

	_, err := k.CallEVMViewWithData(bound, from, &target, nil, nil)
	suite.Require().NoError(err)
	suite.Require().True(probe.sawClearedBinding)
	suite.Require().Same(live, keeper.EVMViewStateFromContext(bound))
}
