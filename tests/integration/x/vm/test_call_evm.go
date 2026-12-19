package vm

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"

	"github.com/cosmos/evm/contracts"
	"github.com/cosmos/evm/server/config"
	testconstants "github.com/cosmos/evm/testutil/constants"
	utiltx "github.com/cosmos/evm/testutil/tx"
	"github.com/cosmos/evm/x/erc20/types"
	"github.com/cosmos/evm/x/vm/statedb"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	vmglobaltracer "github.com/cosmos/evm/x/vm/tracer/global"
	evmtypes "github.com/cosmos/evm/x/vm/types"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

func (s *KeeperTestSuite) TestCallEVM() {
	wcosmosEVMContract := common.HexToAddress(testconstants.WEVMOSContractMainnet)
	testCases := []struct {
		name     string
		method   string
		stateDB  *statedb.StateDB
		expPass  bool
		expError string
	}{
		{
			"unknown method",
			"",
			nil,
			false,
			"",
		},
		{
			"pass",
			"balanceOf",
			nil,
			true,
			"",
		},
		{
			"fail with nil statedb",
			"balanceOf",
			nil,
			false,
			"stateDB cannot be nil",
		},
	}
	for _, tc := range testCases {
		s.SetupTest() // reset

		erc20 := contracts.ERC20MinterBurnerDecimalsContract.ABI
		account := utiltx.GenerateAddress()

		var stateDB *statedb.StateDB
		if tc.stateDB == nil && tc.name != "fail with nil statedb" {
			stateDB = statedb.New(s.Network.GetContext(), s.Network.App.GetEVMKeeper(), statedb.NewEmptyTxConfig())
		} else {
			stateDB = tc.stateDB
		}

		res, err := s.Network.App.GetEVMKeeper().CallEVM(s.Network.GetContext(), stateDB, erc20, types.ModuleAddress, wcosmosEVMContract, false, false, nil, tc.method, account)
		if tc.expPass {
			s.Require().IsTypef(&evmtypes.MsgEthereumTxResponse{}, res, tc.name)
			s.Require().NoError(err)
		} else {
			s.Require().Error(err)
			if tc.expError != "" {
				s.Require().Contains(err.Error(), tc.expError)
			}
		}
	}
}

func (s *KeeperTestSuite) TestCallEVMWithData() {
	erc20 := contracts.ERC20MinterBurnerDecimalsContract.ABI
	wcosmosEVMContract := common.HexToAddress(testconstants.WEVMOSContractMainnet)

	// Deployments run from a dedicated EOA rather than a module account.
	// It also fails in practice: contract creation bumps the sender's nonce,
	// SetAccount writes nonce and balance together, and the EVM commit path may
	// not write a module account's balance.
	deployer := common.BytesToAddress([]byte("vm-test-deployer"))
	// The sender's sequence is read before the message runs, so the account has to exist.
	ensureDeployer := func() {
		ctx := s.Network.GetContext()
		ak := s.Network.App.GetAccountKeeper()
		accAddr := sdk.AccAddress(deployer.Bytes())
		if ak.GetAccount(ctx, accAddr) == nil {
			ak.SetAccount(ctx, ak.NewAccountWithAddress(ctx, accAddr))
		}
	}

	testCases := []struct {
		name     string
		from     common.Address
		malleate func() []byte
		deploy   bool
		useNilDB bool
		expPass  bool
		expError string
	}{
		{
			name: "pass with unknown method",
			from: types.ModuleAddress,
			malleate: func() []byte {
				account := utiltx.GenerateAddress()
				data, _ := erc20.Pack("", account)
				return data
			},
			deploy:   false,
			useNilDB: false,
			expPass:  true,
			expError: "",
		},
		{
			name: "pass",
			from: types.ModuleAddress,
			malleate: func() []byte {
				account := utiltx.GenerateAddress()
				data, _ := erc20.Pack("balanceOf", account)
				return data
			},
			deploy:   false,
			useNilDB: false,
			expPass:  true,
			expError: "",
		},
		{
			name: "pass with empty data",
			from: types.ModuleAddress,
			malleate: func() []byte {
				return []byte{}
			},
			deploy:   false,
			useNilDB: false,
			expPass:  true,
			expError: "",
		},
		{
			name: "fail empty sender",
			from: common.Address{},
			malleate: func() []byte {
				return []byte{}
			},
			deploy:   false,
			useNilDB: false,
			expPass:  false,
			expError: "",
		},
		{
			name: "fail with nil statedb",
			from: types.ModuleAddress,
			malleate: func() []byte {
				account := utiltx.GenerateAddress()
				data, _ := erc20.Pack("balanceOf", account)
				return data
			},
			deploy:   false,
			useNilDB: true,
			expPass:  false,
			expError: "stateDB cannot be nil",
		},
		{
			name: "deploy",
			from: deployer,
			malleate: func() []byte {
				ensureDeployer()
				ctorArgs, _ := contracts.ERC20MinterBurnerDecimalsContract.ABI.Pack("", "test", "test", uint8(18))
				data := append(contracts.ERC20MinterBurnerDecimalsContract.Bin, ctorArgs...) //nolint:gocritic
				return data
			},
			deploy:   true,
			useNilDB: false,
			expPass:  true,
			expError: "",
		},
		{
			name: "fail deploy",
			from: deployer,
			malleate: func() []byte {
				ensureDeployer()
				params := s.Network.App.GetEVMKeeper().GetParams(s.Network.GetContext())
				params.AccessControl.Create = evmtypes.AccessControlType{
					AccessType: evmtypes.AccessTypeRestricted,
				}
				_ = s.Network.App.GetEVMKeeper().SetParams(s.Network.GetContext(), params)
				ctorArgs, _ := contracts.ERC20MinterBurnerDecimalsContract.ABI.Pack("", "test", "test", uint8(18))
				data := append(contracts.ERC20MinterBurnerDecimalsContract.Bin, ctorArgs...) //nolint:gocritic
				return data
			},
			deploy:   true,
			useNilDB: false,
			expPass:  false,
			expError: "does not have permission to deploy contracts",
		},
		{
			name: "fail deploy with nil statedb",
			from: deployer,
			malleate: func() []byte {
				ensureDeployer()
				ctorArgs, _ := contracts.ERC20MinterBurnerDecimalsContract.ABI.Pack("", "test", "test", uint8(18))
				data := append(contracts.ERC20MinterBurnerDecimalsContract.Bin, ctorArgs...) //nolint:gocritic
				return data
			},
			deploy:   true,
			useNilDB: true,
			expPass:  false,
			expError: "stateDB cannot be nil",
		},
	}

	for _, tc := range testCases {
		s.Run(fmt.Sprintf("Case %s", tc.name), func() {
			s.SetupTest() // reset

			data := tc.malleate()
			var res *evmtypes.MsgEthereumTxResponse
			var err error

			var stateDB *statedb.StateDB
			if !tc.useNilDB {
				stateDB = statedb.New(s.Network.GetContext(), s.Network.App.GetEVMKeeper(), statedb.NewEmptyTxConfig())
			}

			if tc.deploy {
				res, err = s.Network.App.GetEVMKeeper().CallEVMWithData(s.Network.GetContext(), stateDB, tc.from, nil, data, true, false, nil)
			} else {
				res, err = s.Network.App.GetEVMKeeper().CallEVMWithData(s.Network.GetContext(), stateDB, tc.from, &wcosmosEVMContract, data, false, false, nil)
			}

			if tc.expPass {
				s.Require().IsTypef(&evmtypes.MsgEthereumTxResponse{}, res, tc.name)
				s.Require().NoError(err)
			} else {
				s.Require().Error(err)
				if tc.expError != "" {
					s.Require().Contains(err.Error(), tc.expError)
				}
			}
		})
	}
}

func (s *KeeperTestSuite) TestCallEVMWithDataGasBoundedByTxGasMeter() {
	s.SetupTest() // reset

	deployer := common.BytesToAddress([]byte("vm-test-deployer"))
	ctx := s.Network.GetContext()
	ak := s.Network.App.GetAccountKeeper()
	accAddr := sdk.AccAddress(deployer.Bytes())
	if ak.GetAccount(ctx, accAddr) == nil {
		ak.SetAccount(ctx, ak.NewAccountWithAddress(ctx, accAddr))
	}

	ctorArgs, err := contracts.ERC20MinterBurnerDecimalsContract.ABI.Pack("", "test", "test", uint8(18))
	s.Require().NoError(err)
	data := append(contracts.ERC20MinterBurnerDecimalsContract.Bin, ctorArgs...) //nolint:gocritic

	// The tx's gas meter holds far less gas than deploying this contract
	// requires, so the bounded internal call must fail the intrinsic gas
	// check instead of executing the deployment with the default gas cap.
	gasMeter := storetypes.NewGasMeter(100_000)
	txCtx := ctx.WithGasMeter(gasMeter)
	stateDB := statedb.New(txCtx, s.Network.App.GetEVMKeeper(), statedb.NewEmptyTxConfig())

	_, err = s.Network.App.GetEVMKeeper().CallEVMWithData(txCtx, stateDB, deployer, nil, data, true, false, nil)
	s.Require().Error(err)
	s.Require().Contains(err.Error(), "intrinsic gas")

	// The tx gas meter is never exceeded, i.e. the EVM was not able to
	// perform more gas than the tx paid for.
	s.Require().False(gasMeter.IsPastLimit())
}

func (s *KeeperTestSuite) TestCallEVMWithDataUsesEffectiveTraceGasLimit() {
	const spent = uint64(10_000)
	for _, tc := range []struct {
		name      string
		parentGas uint64
		cap       *big.Int
		wantGas   uint64
	}{
		{name: "default cap", parentGas: config.DefaultGasCap + 2*spent, wantGas: config.DefaultGasCap},
		{name: "explicit cap", parentGas: 100_000, cap: big.NewInt(80_000), wantGas: 80_000},
		{name: "parent gas remaining", parentGas: 70_000, cap: big.NewInt(80_000), wantGas: 60_000},
	} {
		s.Run(tc.name, func() {
			// Setup: Give a standalone native call a partially used SDK gas meter.
			s.SetupTest()
			k := s.Network.App.GetEVMKeeper()
			ctx := s.Network.GetContext().
				WithGasMeter(storetypes.NewGasMeter(tc.parentGas)).
				WithKVGasConfig(storetypes.GasConfig{}).
				WithTransientKVGasConfig(storetypes.GasConfig{})
			ctx.GasMeter().ConsumeGas(spent, "prior SDK work")
			sender := s.Keyring.GetAddr(0)
			target := s.Keyring.GetAddr(1)
			db := statedb.New(ctx, k, statedb.NewEmptyTxConfig())
			var gasLimits []uint64
			var collector vmglobaltracer.Collector
			k.SetGlobalTracerFactories(func(ctx sdk.Context, execution vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
				gasLimits = append(gasLimits, execution.Message.GasLimit)
				ctx, tracer := vmglobaltracer.TxTraceFactory(ctx, execution)
				collector = tracer.(vmglobaltracer.Collector)
				return ctx, tracer
			})

			// Cleanup: Remove the test factory after this case.
			s.T().Cleanup(func() { k.SetGlobalTracerFactories() })

			// Test: Execute an internal call to an account with no code.
			response, err := k.CallEVMWithData(ctx, db, sender, &target, nil, false, false, tc.cap)

			// Assert: The factory gets the effective limit and the SDK pays only actual gas.
			s.Require().NoError(err)
			s.Require().NotNil(response)
			s.Require().False(response.Failed())
			s.Require().Equal([]uint64{tc.wantGas}, gasLimits)
			s.Require().Equal(params.TxGas, response.GasUsed)
			s.Require().Equal(spent+response.GasUsed, ctx.GasMeter().GasConsumed())
			s.Require().NotNil(collector)
			s.Require().NoError(collector.Error())
			trace := collector.Observations()
			s.Require().Len(trace, 2)
			s.Require().Equal(vmtracer.CallEnter, trace[0].Kind)
			s.Require().Equal(tc.wantGas-params.TxGas, trace[0].Gas)
			s.Require().Equal(vmtracer.CallExit, trace[1].Kind)
			s.Require().True(trace[1].Status.Success)
		})
	}
}
