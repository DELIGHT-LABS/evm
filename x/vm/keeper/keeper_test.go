package keeper_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"

	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmttime "github.com/cometbft/cometbft/types/time"

	"github.com/cosmos/evm/testutil/constants"
	vmkeeper "github.com/cosmos/evm/x/vm/keeper"
	vmtypes "github.com/cosmos/evm/x/vm/types"
	"github.com/cosmos/evm/x/vm/types/mocks"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
)

type KeeperTestSuite struct {
	suite.Suite

	ctx             sdk.Context
	bankKeeper      *mocks.BankKeeper
	accKeeper       *mocks.AccountKeeper
	stakingKeeper   *mocks.StakingKeeper
	fmKeeper        *mocks.FeeMarketKeeper
	erc20Keeper     *mocks.Erc20Keeper
	vmKeeper        *vmkeeper.Keeper
	consensusKeeper *mocks.ConsensusParamsKeeper
}

func TestKeeperTestSuite(t *testing.T) {
	suite.Run(t, new(KeeperTestSuite))
}

func (suite *KeeperTestSuite) SetupTest() {
	key := storetypes.NewKVStoreKey(vmtypes.StoreKey)
	oKey := storetypes.NewObjectStoreKey(vmtypes.ObjectKey)
	allKeys := []storetypes.StoreKey{key, oKey}
	testCtx := testutil.DefaultContextWithObjectStore(suite.T(), key,
		storetypes.NewTransientStoreKey("store_test"), oKey)
	ctx := testCtx.Ctx.WithBlockHeader(cmtproto.Header{Time: cmttime.Now()})
	encCfg := moduletestutil.MakeTestEncodingConfig()

	// storeService := runtime.NewKVStoreService(key)
	authority := sdk.AccAddress("foobar")

	suite.bankKeeper = mocks.NewBankKeeper(suite.T())
	suite.accKeeper = mocks.NewAccountKeeper(suite.T())
	suite.stakingKeeper = mocks.NewStakingKeeper(suite.T())
	suite.fmKeeper = mocks.NewFeeMarketKeeper(suite.T())
	suite.erc20Keeper = mocks.NewErc20Keeper(suite.T())
	suite.consensusKeeper = mocks.NewConsensusParamsKeeper(suite.T())
	suite.ctx = ctx

	suite.accKeeper.On("GetModuleAddress", vmtypes.ModuleName).Return(sdk.AccAddress("evm"))
	suite.vmKeeper = vmkeeper.NewKeeper(
		encCfg.Codec,
		key,
		oKey,
		allKeys,
		authority,
		suite.accKeeper,
		suite.bankKeeper,
		suite.stakingKeeper,
		suite.fmKeeper,
		suite.consensusKeeper,
		suite.erc20Keeper,
		constants.EighteenDecimalsChainID,
		"",
	)
}

func (suite *KeeperTestSuite) TestDeleteAccountWithStakingPositions() {
	// a contract address with pending staking claims must not be deletable,
	// regardless of which combination of staking positions it holds
	addr := common.HexToAddress("0x4bf7a202cD56FC6c4D84a862a43DDFa9F7AaEF3e")
	code := []byte("contract code")
	codeHash := crypto.Keccak256(code)
	suite.vmKeeper.SetCodeHash(suite.ctx, addr.Bytes(), codeHash)
	suite.vmKeeper.SetCode(suite.ctx, codeHash, code)

	cosmosAddr := sdk.AccAddress(addr.Bytes())
	suite.accKeeper.On("GetModulePermissions").Return(map[string]authtypes.PermissionsForAddress{})
	suite.bankKeeper.On("BlockedAddr", cosmosAddr).Return(false)
	suite.accKeeper.On("GetAccount", mock.Anything, cosmosAddr).
		Return(authtypes.NewBaseAccountWithAddress(cosmosAddr))

	delegation := stakingtypes.Delegation{
		DelegatorAddress: cosmosAddr.String(),
		ValidatorAddress: sdk.ValAddress("validator").String(),
	}
	redelegation := stakingtypes.Redelegation{
		DelegatorAddress:    cosmosAddr.String(),
		ValidatorSrcAddress: sdk.ValAddress("validatorA").String(),
		ValidatorDstAddress: sdk.ValAddress("validatorB").String(),
	}
	unbondingDelegation := stakingtypes.UnbondingDelegation{
		DelegatorAddress: cosmosAddr.String(),
		ValidatorAddress: sdk.ValAddress("validator").String(),
	}

	testCases := []struct {
		name                 string
		delegations          []stakingtypes.Delegation
		redelegations        []stakingtypes.Redelegation
		unbondingDelegations []stakingtypes.UnbondingDelegation
	}{
		{
			"delegations only",
			[]stakingtypes.Delegation{delegation},
			nil,
			nil,
		},
		{
			"redelegations only",
			nil,
			[]stakingtypes.Redelegation{redelegation},
			nil,
		},
		{
			"unbonding delegations only",
			nil,
			nil,
			[]stakingtypes.UnbondingDelegation{unbondingDelegation},
		},
		{
			"delegations and redelegations",
			[]stakingtypes.Delegation{delegation},
			[]stakingtypes.Redelegation{redelegation},
			nil,
		},
		{
			"delegations and unbonding delegations",
			[]stakingtypes.Delegation{delegation},
			nil,
			[]stakingtypes.UnbondingDelegation{unbondingDelegation},
		},
		{
			"redelegations and unbonding delegations",
			nil,
			[]stakingtypes.Redelegation{redelegation},
			[]stakingtypes.UnbondingDelegation{unbondingDelegation},
		},
		{
			"delegations, redelegations and unbonding delegations",
			[]stakingtypes.Delegation{delegation},
			[]stakingtypes.Redelegation{redelegation},
			[]stakingtypes.UnbondingDelegation{unbondingDelegation},
		},
	}

	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			suite.stakingKeeper.ExpectedCalls = suite.stakingKeeper.ExpectedCalls[:0]
			suite.stakingKeeper.On("GetAllDelegatorDelegations", mock.Anything, cosmosAddr).
				Return(tc.delegations, nil)
			suite.stakingKeeper.On("GetRedelegations", mock.Anything, cosmosAddr, mock.Anything).
				Return(tc.redelegations, nil)
			suite.stakingKeeper.On("GetAllUnbondingDelegations", mock.Anything, cosmosAddr).
				Return(tc.unbondingDelegations, nil)

			err := suite.vmKeeper.DeleteAccount(suite.ctx, addr)
			suite.Require().Error(err)
			suite.Require().ErrorContains(err, "staking positions")
			// the auth account must still exist
			suite.Require().NotNil(suite.accKeeper.GetAccount(suite.ctx, cosmosAddr))
		})
	}
}

func (suite *KeeperTestSuite) TestDeleteNewContractGuards() {
	suite.Run("rejects reserved module address even when unmaterialized", func() {
		suite.SetupTest()
		modAddr := authtypes.NewModuleAddress("feemarket")
		ethAddr := common.BytesToAddress(modAddr.Bytes())
		suite.bankKeeper.On("BlockedAddr", modAddr).Return(false)
		suite.accKeeper.On("GetModulePermissions").Return(map[string]authtypes.PermissionsForAddress{
			"feemarket": authtypes.NewPermissionsForAddress("feemarket", nil),
		})

		err := suite.vmKeeper.DeleteNewContract(suite.ctx, ethAddr)
		suite.Require().Error(err)
		suite.Require().ErrorContains(err, "is not allowed to be self-destructed")
	})

	suite.Run("rejects blocked address (e.g. precompile) without account store lookup", func() {
		suite.SetupTest()
		addr := common.HexToAddress(vmtypes.Bech32PrecompileAddress)
		cosmosAddr := sdk.AccAddress(addr.Bytes())
		suite.bankKeeper.On("BlockedAddr", cosmosAddr).Return(true)

		err := suite.vmKeeper.DeleteNewContract(suite.ctx, addr)
		suite.Require().Error(err)
		suite.Require().ErrorContains(err, "is not allowed to be self-destructed")
	})

	suite.Run("rejects materialized module account even if not blocked or in permissions table", func() {
		suite.SetupTest()
		modAddr := authtypes.NewModuleAddress("custom_module")
		ethAddr := common.BytesToAddress(modAddr.Bytes())
		modAcc := authtypes.NewEmptyModuleAccount("custom_module")

		suite.bankKeeper.On("BlockedAddr", modAddr).Return(false)
		suite.accKeeper.On("GetModulePermissions").Return(map[string]authtypes.PermissionsForAddress{})
		suite.accKeeper.On("GetAccount", mock.Anything, modAddr).Return(modAcc)

		err := suite.vmKeeper.DeleteNewContract(suite.ctx, ethAddr)
		suite.Require().Error(err)
		suite.Require().ErrorContains(err, "is not allowed to be self-destructed")
	})

	suite.Run("rejects active EOA with recorded public key", func() {
		suite.SetupTest()
		addr := common.HexToAddress("0x4bf7a202cD56FC6c4D84a862a43DDFa9F7AaEF3e")
		cosmosAddr := sdk.AccAddress(addr.Bytes())
		acct := authtypes.NewBaseAccountWithAddress(cosmosAddr)
		suite.Require().NoError(acct.SetPubKey(secp256k1.GenPrivKey().PubKey()))

		suite.bankKeeper.On("BlockedAddr", cosmosAddr).Return(false)
		suite.accKeeper.On("GetModulePermissions").Return(map[string]authtypes.PermissionsForAddress{})
		suite.accKeeper.On("GetAccount", mock.Anything, cosmosAddr).Return(acct)

		err := suite.vmKeeper.DeleteNewContract(suite.ctx, addr)
		suite.Require().Error(err)
		suite.Require().ErrorContains(err, "only smart contracts can be self-destructed")
	})

	suite.Run("rejects EIP-7702 delegated EOA", func() {
		suite.SetupTest()
		addr := common.HexToAddress("0x4bf7a202cD56FC6c4D84a862a43DDFa9F7AaEF3e")
		cosmosAddr := sdk.AccAddress(addr.Bytes())
		delegation := ethtypes.AddressToDelegation(common.HexToAddress("0x1111111111111111111111111111111111111111"))
		codeHash := crypto.Keccak256(delegation)
		suite.vmKeeper.SetCodeHash(suite.ctx, addr.Bytes(), codeHash)
		suite.vmKeeper.SetCode(suite.ctx, codeHash, delegation)

		suite.accKeeper.On("GetModulePermissions").Return(map[string]authtypes.PermissionsForAddress{})
		suite.bankKeeper.On("BlockedAddr", cosmosAddr).Return(false)
		suite.accKeeper.On("GetAccount", mock.Anything, cosmosAddr).
			Return(authtypes.NewBaseAccountWithAddress(cosmosAddr))

		err := suite.vmKeeper.DeleteNewContract(suite.ctx, addr)
		suite.Require().Error(err)
		suite.Require().ErrorContains(err, "only smart contracts can be self-destructed")
	})

	suite.Run("rejects constructor self-destruct with staking positions", func() {
		suite.SetupTest()
		addr := common.HexToAddress("0x4bf7a202cD56FC6c4D84a862a43DDFa9F7AaEF3e")
		cosmosAddr := sdk.AccAddress(addr.Bytes())
		suite.accKeeper.On("GetModulePermissions").Return(map[string]authtypes.PermissionsForAddress{})
		suite.bankKeeper.On("BlockedAddr", cosmosAddr).Return(false)
		suite.accKeeper.On("GetAccount", mock.Anything, cosmosAddr).
			Return(authtypes.NewBaseAccountWithAddress(cosmosAddr))
		suite.stakingKeeper.On("GetAllDelegatorDelegations", mock.Anything, cosmosAddr).
			Return([]stakingtypes.Delegation{{DelegatorAddress: cosmosAddr.String(), ValidatorAddress: sdk.ValAddress("val").String()}}, nil)

		err := suite.vmKeeper.DeleteNewContract(suite.ctx, addr)
		suite.Require().Error(err)
		suite.Require().ErrorContains(err, "staking positions")
	})

	suite.Run("DeleteAccount still rejects EOA with empty code", func() {
		suite.SetupTest()
		addr := common.HexToAddress("0x4bf7a202cD56FC6c4D84a862a43DDFa9F7AaEF3e")
		cosmosAddr := sdk.AccAddress(addr.Bytes())
		suite.accKeeper.On("GetModulePermissions").Return(map[string]authtypes.PermissionsForAddress{})
		suite.bankKeeper.On("BlockedAddr", cosmosAddr).Return(false)
		suite.accKeeper.On("GetAccount", mock.Anything, cosmosAddr).
			Return(authtypes.NewBaseAccountWithAddress(cosmosAddr))

		err := suite.vmKeeper.DeleteAccount(suite.ctx, addr)
		suite.Require().Error(err)
		suite.Require().ErrorContains(err, "only smart contracts can be self-destructed")
	})
}

func (suite *KeeperTestSuite) TestAddPreinstalls() {
	testCases := []struct {
		name        string
		malleate    func()
		preinstalls []vmtypes.Preinstall
		err         error
	}{
		{
			"Default pass",
			func() {
				suite.accKeeper.On("GetAccount", mock.Anything, mock.Anything).Return(nil)
				suite.accKeeper.On("NewAccountWithAddress", mock.Anything,
					mock.Anything).Return(authtypes.NewBaseAccountWithAddress(sdk.AccAddress("evm")), nil)
				suite.accKeeper.On("SetAccount", mock.Anything, mock.Anything).Return()
			},
			vmtypes.DefaultPreinstalls,
			nil,
		},
		{
			"Acc already exists -- expect error",
			func() {
				suite.accKeeper.ExpectedCalls = suite.accKeeper.ExpectedCalls[:0]
				suite.accKeeper.On("GetAccount", mock.Anything, mock.Anything).Return(authtypes.NewBaseAccountWithAddress(sdk.AccAddress("evm")))
			},
			vmtypes.DefaultPreinstalls,
			vmtypes.ErrInvalidPreinstall,
		},
	}
	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			tc.malleate()
			err := suite.vmKeeper.AddPreinstalls(suite.ctx, vmtypes.DefaultPreinstalls)
			if tc.err != nil {
				suite.Require().ErrorContains(err, tc.err.Error())
			} else {
				suite.Require().NoError(err)
			}
		})
	}
}
