package keeper_test

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"

	"github.com/cosmos/evm/testutil/constants"
	feemarkettypes "github.com/cosmos/evm/x/feemarket/types"
	"github.com/cosmos/evm/x/vm/keeper"
	"github.com/cosmos/evm/x/vm/statedb"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	vmglobal "github.com/cosmos/evm/x/vm/tracer/global"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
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

type budgetProbePrecompile struct {
	mockPrecompiledContract
	calls   uint64
	lastErr error
}

func (p *budgetProbePrecompile) Run(evm *vm.EVM, _ *vm.Contract, _ bool) ([]byte, error) {
	stateDB := evm.StateDB.(*statedb.StateDB)
	if _, err := stateDB.GetCacheContext(); err != nil {
		p.lastErr = err
		return nil, err
	}
	snapshot := stateDB.MultiStoreSnapshot()
	if err := stateDB.AddPrecompileFn(snapshot); err != nil {
		stateDB.RevertMultiStore(snapshot)
		p.lastErr = err
		return nil, err
	}
	p.calls++
	return nil, nil
}

type viewUserOpBudgetJournal struct {
	vmglobal.Collector
	providerCalls int
	resolveCalls  int
}

func (j *viewUserOpBudgetJournal) UserOpPrecompileBudget() func() (uint64, bool, bool) {
	j.providerCalls++
	return func() (uint64, bool, bool) {
		j.resolveCalls++
		return 0, false, true
	}
}

func (suite *KeeperTestSuite) TestCallEVMViewWithDataIsolatesPrecompileCallBudget() {
	config := vmtypes.NewEVMConfigurator().WithEVMCoinInfo(constants.ChainsCoinInfo[constants.EighteenDecimalsChainID])
	suite.T().Cleanup(config.ResetTestConfig)
	suite.Require().NoError(config.Configure())

	// Load N = CALLDATALOAD(0) and call precompile 0x5678 N times, reverting if any call fails.
	loopCode := common.FromHex("0x6000355b801560235760019003600060006000600060006156785af1156025576003565b005b60006000fd")

	for _, tc := range []struct {
		name         string
		userOpScoped bool
	}{
		{name: "unscoped"},
		{name: "userop_scoped", userOpScoped: true},
	} {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			ctx := suite.ctx.
				WithConsensusParams(cmtproto.ConsensusParams{Block: &cmtproto.BlockParams{MaxGas: -1}}).
				WithGasMeter(storetypes.NewGasMeter(5_000_000))
			k := suite.vmKeeper
			fees := feemarkettypes.DefaultParams()
			suite.fmKeeper.On("GetParams", mock.Anything).Return(fees)
			suite.fmKeeper.On("GetBaseFee", mock.Anything).Return(fees.BaseFee)

			from := common.HexToAddress("0x1234")
			target := common.HexToAddress("0x4321")
			precompileAddr := common.HexToAddress("0x5678")
			probe := &budgetProbePrecompile{mockPrecompiledContract: mockPrecompiledContract{address: precompileAddr}}
			suite.erc20Keeper.On("GetERC20PrecompileInstance", mock.Anything, target).Return(nil, false, nil)
			suite.erc20Keeper.On("GetERC20PrecompileInstance", mock.Anything, precompileAddr).Return(probe, true, nil)

			var outerJournal, viewJournal *viewUserOpBudgetJournal
			if tc.userOpScoped {
				outerJournal = &viewUserOpBudgetJournal{Collector: vmglobal.NewCollector()}
				manager := vmtracer.New(nil)
				manager.InstallGlobal(outerJournal)
				ctx = vmtracer.WithManager(ctx, manager)

				viewJournal = &viewUserOpBudgetJournal{Collector: vmglobal.NewCollector()}
				k.SetGlobalTracerFactories(func(factoryCtx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
					if info.Mode == vmtracer.ModeView {
						return factoryCtx, viewJournal
					}
					return factoryCtx, nil
				})
			}

			live := statedb.New(ctx, k, statedb.NewEmptyTxConfig())
			live.CreateAccount(from)
			live.CreateAccount(target)
			live.SetCode(target, loopCode, tracing.CodeChangeUnspecified)
			live.CreateAccount(precompileAddr)

			liveCacheCtx, err := live.GetCacheContext()
			suite.Require().NoError(err)

			// Consume 1 precompile call slot in the outer StateDB before invoking views.
			suite.Require().NoError(live.AddPrecompileFn(live.MultiStoreSnapshot()))
			if tc.userOpScoped {
				suite.Require().Equal(1, outerJournal.providerCalls)
				suite.Require().Equal(1, outerJournal.resolveCalls)
			}

			bound := keeper.WithEVMViewState(liveCacheCtx, live)

			// An untrusted view calling a stateful precompile MaxPrecompileCalls times
			// succeeds inside its own isolated scope.
			res, err := k.CallEVMViewWithData(bound, from, &target, common.BigToHash(new(big.Int).SetUint64(vmtypes.MaxPrecompileCalls)).Bytes(), nil)
			suite.Require().NoError(err)
			suite.Require().False(res.Failed(), res.VmError)
			suite.Require().Equal(vmtypes.MaxPrecompileCalls, probe.calls)

			// Exceeding MaxPrecompileCalls inside a single view is still rejected.
			probe.calls = 0
			probe.lastErr = nil
			res, err = k.CallEVMViewWithData(bound, from, &target, common.BigToHash(new(big.Int).SetUint64(vmtypes.MaxPrecompileCalls+1)).Bytes(), nil)
			suite.Require().Error(err)
			suite.Require().NotNil(res)
			suite.Require().True(res.Failed())
			suite.Require().Equal(vmtypes.MaxPrecompileCalls, probe.calls)
			suite.Require().ErrorContains(probe.lastErr, "max calls to precompiles")

			if tc.userOpScoped {
				suite.Require().Equal(1, outerJournal.providerCalls)
				suite.Require().Equal(1, outerJournal.resolveCalls)
				suite.Require().Zero(viewJournal.providerCalls)
				suite.Require().Zero(viewJournal.resolveCalls)
			}

			// The outer StateDB must still have its full remaining budget (MaxPrecompileCalls - 1).
			for i := uint64(1); i < vmtypes.MaxPrecompileCalls; i++ {
				suite.Require().NoError(live.AddPrecompileFn(live.MultiStoreSnapshot()), "outer call %d should succeed", i)
			}
			snap := live.MultiStoreSnapshot()
			suite.Require().ErrorContains(live.AddPrecompileFn(snap), "max calls to precompiles")
			live.RevertMultiStore(snap)
			if tc.userOpScoped {
				suite.Require().Equal(int(vmtypes.MaxPrecompileCalls)+1, outerJournal.resolveCalls)
			}
		})
	}
}
