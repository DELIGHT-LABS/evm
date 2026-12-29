package vm

import (
	"bytes"
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	ethparams "github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	bankprecompile "github.com/cosmos/evm/precompiles/bank"
	"github.com/cosmos/evm/precompiles/bech32"
	precompilecommon "github.com/cosmos/evm/precompiles/common"
	testconstants "github.com/cosmos/evm/testutil/constants"
	"github.com/cosmos/evm/testutil/integration/evm/network"
	testkeyring "github.com/cosmos/evm/testutil/keyring"
	utiltx "github.com/cosmos/evm/testutil/tx"
	testutiltypes "github.com/cosmos/evm/testutil/types"
	feemarkettypes "github.com/cosmos/evm/x/feemarket/types"
	"github.com/cosmos/evm/x/vm/statedb"
	"github.com/cosmos/evm/x/vm/types"

	"cosmossdk.io/math"

	"github.com/cosmos/cosmos-sdk/client"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	"github.com/cosmos/cosmos-sdk/store/v2/prefix"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	authtx "github.com/cosmos/cosmos-sdk/x/auth/tx"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
)

func (s *KeeperTestSuite) TestCreateAccount() {
	testCases := []struct {
		name     string
		addr     common.Address
		malleate func(vm.StateDB, common.Address)
		callback func(vm.StateDB, common.Address)
	}{
		{
			"create account",
			utiltx.GenerateAddress(),
			func(vmdb vm.StateDB, addr common.Address) {
				s.Require().False(vmdb.Exist(addr))
			},
			func(vmdb vm.StateDB, addr common.Address) {
				s.Require().True(vmdb.Exist(addr))
			},
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			vmdb := s.StateDB()
			tc.malleate(vmdb, tc.addr)
			vmdb.CreateAccount(tc.addr)
			tc.callback(vmdb, tc.addr)
		})
	}
}

func (s *KeeperTestSuite) TestAddBalance() {
	testCases := []struct {
		name   string
		amount *uint256.Int
		isNoOp bool
	}{
		{
			"positive amount",
			uint256.NewInt(100),
			false,
		},
		{
			"zero amount",
			uint256.NewInt(0),
			true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			vmdb := s.StateDB()
			prev := vmdb.GetBalance(s.Keyring.GetAddr(0))
			vmdb.AddBalance(s.Keyring.GetAddr(0), tc.amount, tracing.BalanceChangeUnspecified)
			post := vmdb.GetBalance(s.Keyring.GetAddr(0))

			if tc.isNoOp {
				s.Require().Equal(prev, post)
			} else {
				s.Require().Equal(new(uint256.Int).Add(prev, tc.amount), post)
			}
		})
	}
}

func (s *KeeperTestSuite) TestSubBalance() {
	testCases := []struct {
		name     string
		amount   *uint256.Int
		malleate func(vm.StateDB)
		isNoOp   bool
	}{
		{
			"positive amount, below zero",
			uint256.NewInt(100),
			func(vm.StateDB) {},
			false,
		},
		{
			"positive amount, above zero",
			uint256.NewInt(50),
			func(vmdb vm.StateDB) {
				vmdb.AddBalance(s.Keyring.GetAddr(0), uint256.NewInt(100), tracing.BalanceChangeUnspecified)
			},
			false,
		},
		{
			"zero amount",
			uint256.NewInt(0),
			func(vm.StateDB) {},
			true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			vmdb := s.StateDB()
			tc.malleate(vmdb)

			prev := vmdb.GetBalance(s.Keyring.GetAddr(0))
			vmdb.SubBalance(s.Keyring.GetAddr(0), tc.amount, tracing.BalanceChangeUnspecified)
			post := vmdb.GetBalance(s.Keyring.GetAddr(0))

			if tc.isNoOp {
				s.Require().Equal(prev, post)
			} else {
				s.Require().Equal(new(uint256.Int).Sub(prev, tc.amount), post)
			}
		})
	}
}

func (s *KeeperTestSuite) TestGetNonce() {
	testCases := []struct {
		name          string
		address       common.Address
		expectedNonce uint64
		malleate      func(vm.StateDB)
	}{
		{
			"account not found",
			utiltx.GenerateAddress(),
			0,
			func(vm.StateDB) {},
		},
		{
			"existing account",
			s.Keyring.GetAddr(0),
			1,
			func(vmdb vm.StateDB) {
				vmdb.SetNonce(s.Keyring.GetAddr(0), 1, tracing.NonceChangeUnspecified)
			},
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			vmdb := s.StateDB()
			tc.malleate(vmdb)

			nonce := vmdb.GetNonce(tc.address)
			s.Require().Equal(tc.expectedNonce, nonce)
		})
	}
}

func (s *KeeperTestSuite) TestSetNonce() {
	testCases := []struct {
		name     string
		address  common.Address
		nonce    uint64
		malleate func()
	}{
		{
			"new account",
			utiltx.GenerateAddress(),
			10,
			func() {},
		},
		{
			"existing account",
			s.Keyring.GetAddr(0),
			99,
			func() {},
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			vmdb := s.StateDB()
			vmdb.SetNonce(tc.address, tc.nonce, tracing.NonceChangeUnspecified)
			nonce := vmdb.GetNonce(tc.address)
			s.Require().Equal(tc.nonce, nonce)
		})
	}
}

func (s *KeeperTestSuite) TestGetCodeHash() {
	addr := utiltx.GenerateAddress()
	baseAcc := &authtypes.BaseAccount{Address: sdk.AccAddress(addr.Bytes()).String()}
	newAcc := s.Network.App.GetAccountKeeper().NewAccount(s.Network.GetContext(), baseAcc)
	s.Network.App.GetAccountKeeper().SetAccount(s.Network.GetContext(), newAcc)

	testCases := []struct {
		name     string
		address  common.Address
		expHash  common.Hash
		malleate func(vm.StateDB)
	}{
		{
			"account not found",
			utiltx.GenerateAddress(),
			common.Hash{},
			func(vm.StateDB) {},
		},
		{
			"account is not a smart contract",
			addr,
			common.BytesToHash(types.EmptyCodeHash),
			func(vm.StateDB) {},
		},
		{
			"existing account",
			s.Keyring.GetAddr(0),
			crypto.Keccak256Hash([]byte("codeHash")),
			func(vmdb vm.StateDB) {
				vmdb.SetCode(s.Keyring.GetAddr(0), []byte("codeHash"), 0x0)
			},
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			vmdb := s.StateDB()
			tc.malleate(vmdb)

			hash := vmdb.GetCodeHash(tc.address)
			s.Require().Equal(tc.expHash, hash)
		})
	}
}

func (s *KeeperTestSuite) TestSetCode() {
	addr := utiltx.GenerateAddress()
	baseAcc := &authtypes.BaseAccount{Address: sdk.AccAddress(addr.Bytes()).String()}
	newAcc := s.Network.App.GetAccountKeeper().NewAccount(s.Network.GetContext(), baseAcc)
	s.Network.App.GetAccountKeeper().SetAccount(s.Network.GetContext(), newAcc)

	testCases := []struct {
		name    string
		address common.Address
		code    []byte
		isNoOp  bool
	}{
		{
			"account not found",
			utiltx.GenerateAddress(),
			[]byte("code"),
			false,
		},
		{
			"account not a smart contract",
			addr,
			nil,
			true,
		},
		{
			"existing account",
			s.Keyring.GetAddr(0),
			[]byte("code"),
			false,
		},
		{
			"existing account, code deleted from store",
			s.Keyring.GetAddr(0),
			nil,
			false,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			vmdb := s.StateDB()
			prev := vmdb.GetCode(tc.address)
			vmdb.SetCode(tc.address, tc.code, 0x0)
			post := vmdb.GetCode(tc.address)

			if tc.isNoOp {
				s.Require().Equal(prev, post)
			} else {
				s.Require().Equal(tc.code, post)
			}

			s.Require().Equal(len(post), vmdb.GetCodeSize(tc.address))
		})
	}
}

func (s *KeeperTestSuite) TestKeeperSetOrDeleteCode() {
	testCases := []struct {
		name     string
		codeHash []byte
		code     []byte
	}{
		{
			"set code",
			[]byte("codeHash"),
			[]byte("this is the code"),
		},
		{
			"delete code",
			[]byte("codeHash"),
			nil,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.SetupTest()
			addr := utiltx.GenerateAddress()
			baseAcc := s.Network.App.GetAccountKeeper().NewAccountWithAddress(s.Network.GetContext(), addr.Bytes())
			s.Network.App.GetAccountKeeper().SetAccount(s.Network.GetContext(), baseAcc)
			ctx := s.Network.GetContext()
			if len(tc.code) == 0 {
				s.Network.App.GetEVMKeeper().DeleteCode(ctx, tc.codeHash)
			} else {
				s.Network.App.GetEVMKeeper().SetCode(ctx, tc.codeHash, tc.code)
			}
			key := s.Network.App.GetKey(types.StoreKey)
			store := prefix.NewStore(ctx.KVStore(key), types.KeyPrefixCode)
			code := store.Get(tc.codeHash)

			s.Require().Equal(tc.code, code)
		})
	}
}

func (s *KeeperTestSuite) TestRefund() {
	testCases := []struct {
		name      string
		malleate  func(vm.StateDB)
		expRefund uint64
		expPanic  bool
	}{
		{
			"success - add and subtract refund",
			func(vmdb vm.StateDB) {
				vmdb.AddRefund(11)
			},
			1,
			false,
		},
		{
			"fail - subtract amount > current refund",
			func(vm.StateDB) {
			},
			0,
			true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			vmdb := s.StateDB()
			tc.malleate(vmdb)

			if tc.expPanic {
				s.Require().Panics(func() { vmdb.SubRefund(10) })
			} else {
				vmdb.SubRefund(10)
				s.Require().Equal(tc.expRefund, vmdb.GetRefund())
			}
		})
	}
}

func (s *KeeperTestSuite) TestState() {
	testCases := []struct {
		name       string
		key, value common.Hash
	}{
		{
			"set state - delete from store",
			common.BytesToHash([]byte("key")),
			common.Hash{},
		},
		{
			"set state - update value",
			common.BytesToHash([]byte("key")),
			common.BytesToHash([]byte("value")),
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			vmdb := s.StateDB()
			vmdb.SetState(s.Keyring.GetAddr(0), tc.key, tc.value)
			value := vmdb.GetState(s.Keyring.GetAddr(0), tc.key)
			s.Require().Equal(tc.value, value)
		})
	}
}

func (s *KeeperTestSuite) TestCommittedState() {
	key := common.BytesToHash([]byte("key"))
	value1 := common.BytesToHash([]byte("value1"))
	value2 := common.BytesToHash([]byte("value2"))

	vmdb := s.StateDB()
	vmdb.SetState(s.Keyring.GetAddr(0), key, value1)
	err := vmdb.Commit()
	s.Require().NoError(err)

	vmdb = s.StateDB()
	vmdb.SetState(s.Keyring.GetAddr(0), key, value2)
	tmp := vmdb.GetState(s.Keyring.GetAddr(0), key)
	s.Require().Equal(value2, tmp)
	tmp = vmdb.GetCommittedState(s.Keyring.GetAddr(0), key)
	s.Require().Equal(value1, tmp)
	err = vmdb.Commit()
	s.Require().NoError(err)

	vmdb = s.StateDB()
	tmp = vmdb.GetCommittedState(s.Keyring.GetAddr(0), key)
	s.Require().Equal(value2, tmp)
}

func (s *KeeperTestSuite) TestSetAndGetCodeHash() {
	s.SetupTest()
}

func (s *KeeperTestSuite) TestSuicide() {
	keyring := testkeyring.New(1)
	s.Network = network.NewUnitTestNetwork(
		s.Create,
		network.WithPreFundedAccounts(keyring.GetAllAccAddrs()...),
	)

	firstAddressIndex := keyring.AddKey()
	firstAddress := keyring.GetAddr(firstAddressIndex)
	secondAddressIndex := keyring.AddKey()
	secondAddress := keyring.GetAddr(secondAddressIndex)

	code := []byte("code")
	db := s.Network.GetStateDB()
	// Add code to account
	db.SetCode(firstAddress, code, 0x0)
	s.Require().Equal(code, db.GetCode(firstAddress))
	// Add state to account
	for i := 0; i < 5; i++ {
		db.SetState(
			firstAddress,
			common.BytesToHash([]byte(fmt.Sprintf("key%d", i))),
			common.BytesToHash([]byte(fmt.Sprintf("value%d", i))),
		)
	}
	s.Require().NoError(db.Commit())
	db = s.Network.GetStateDB()

	// Add code and state to account 2
	db.SetCode(secondAddress, code, 0x0)
	s.Require().Equal(code, db.GetCode(secondAddress))
	for i := 0; i < 5; i++ {
		db.SetState(
			secondAddress,
			common.BytesToHash([]byte(fmt.Sprintf("key%d", i))),
			common.BytesToHash([]byte(fmt.Sprintf("value%d", i))),
		)
	}

	// Call Suicide
	db.SelfDestruct(firstAddress)

	// Check suicided is marked
	s.Require().True(db.HasSelfDestructed(firstAddress))

	// Commit state
	s.Require().NoError(db.Commit())
	db = s.Network.GetStateDB()

	// Check code is deleted
	s.Require().Nil(db.GetCode(firstAddress))

	// Check state is deleted
	var storage types.Storage
	s.Network.App.GetEVMKeeper().ForEachStorage(s.Network.GetContext(), firstAddress, func(key, value common.Hash) bool {
		storage = append(storage, types.NewState(key, value))
		return true
	})
	s.Require().Equal(0, len(storage))

	// Check account is deleted
	s.Require().Equal(common.Hash{}, db.GetCodeHash(firstAddress))

	// Check code is still present in addr2 and suicided is false
	s.Require().NotNil(db.GetCode(secondAddress))
	s.Require().False(db.HasSelfDestructed(secondAddress))
}

func (s *KeeperTestSuite) TestExist() {
	testCases := []struct {
		name     string
		address  common.Address
		malleate func(vm.StateDB)
		exists   bool
	}{
		{"success, account exists", s.Keyring.GetAddr(0), func(vm.StateDB) {}, true},
		{"success, has suicided", s.Keyring.GetAddr(0), func(vmdb vm.StateDB) {
			vmdb.SelfDestruct(s.Keyring.GetAddr(0))
		}, true},
		{"success, account doesn't exist", utiltx.GenerateAddress(), func(vm.StateDB) {}, false},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			vmdb := s.StateDB()
			tc.malleate(vmdb)

			s.Require().Equal(tc.exists, vmdb.Exist(tc.address))
		})
	}
}

func (s *KeeperTestSuite) TestEmpty() {
	testCases := []struct {
		name     string
		address  common.Address
		malleate func(vm.StateDB, common.Address)
		empty    bool
	}{
		{"empty, account exists", utiltx.GenerateAddress(), func(vmdb vm.StateDB, addr common.Address) { vmdb.CreateAccount(addr) }, true},
		{
			"not empty, positive balance",
			utiltx.GenerateAddress(),
			func(vmdb vm.StateDB, addr common.Address) {
				vmdb.AddBalance(addr, uint256.NewInt(100), tracing.BalanceChangeUnspecified)
			},
			false,
		},
		{"empty, account doesn't exist", utiltx.GenerateAddress(), func(vm.StateDB, common.Address) {}, true},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.SetupTest()
			vmdb := s.StateDB()
			tc.malleate(vmdb, tc.address)

			s.Require().Equal(tc.empty, vmdb.Empty(tc.address))
		})
	}
}

func (s *KeeperTestSuite) TestSnapshot() {
	key := common.BytesToHash([]byte("key"))
	value1 := common.BytesToHash([]byte("value1"))
	value2 := common.BytesToHash([]byte("value2"))

	testCases := []struct {
		name     string
		malleate func(vm.StateDB)
	}{
		{"simple revert", func(vmdb vm.StateDB) {
			revision := vmdb.Snapshot()
			s.Require().Zero(revision)

			vmdb.SetState(s.Keyring.GetAddr(0), key, value1)
			s.Require().Equal(value1, vmdb.GetState(s.Keyring.GetAddr(0), key))

			vmdb.RevertToSnapshot(revision)

			// reverted
			s.Require().Equal(common.Hash{}, vmdb.GetState(s.Keyring.GetAddr(0), key))
		}},
		{"nested snapshot/revert", func(vmdb vm.StateDB) {
			revision1 := vmdb.Snapshot()
			s.Require().Zero(revision1)

			vmdb.SetState(s.Keyring.GetAddr(0), key, value1)

			revision2 := vmdb.Snapshot()

			vmdb.SetState(s.Keyring.GetAddr(0), key, value2)
			s.Require().Equal(value2, vmdb.GetState(s.Keyring.GetAddr(0), key))

			vmdb.RevertToSnapshot(revision2)
			s.Require().Equal(value1, vmdb.GetState(s.Keyring.GetAddr(0), key))

			vmdb.RevertToSnapshot(revision1)
			s.Require().Equal(common.Hash{}, vmdb.GetState(s.Keyring.GetAddr(0), key))
		}},
		{"jump revert", func(vmdb vm.StateDB) {
			revision1 := vmdb.Snapshot()
			vmdb.SetState(s.Keyring.GetAddr(0), key, value1)
			vmdb.Snapshot()
			vmdb.SetState(s.Keyring.GetAddr(0), key, value2)
			vmdb.RevertToSnapshot(revision1)
			s.Require().Equal(common.Hash{}, vmdb.GetState(s.Keyring.GetAddr(0), key))
		}},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.SetupTest()
			vmdb := s.StateDB()
			tc.malleate(vmdb)
		})
	}
}

func (s *KeeperTestSuite) CreateTestTx(msg *types.MsgEthereumTx, priv cryptotypes.PrivKey) authsigning.Tx {
	option, err := codectypes.NewAnyWithValue(&types.ExtensionOptionsEthereumTx{})
	s.Require().NoError(err)

	clientCtx := client.Context{}.WithTxConfig(s.Network.App.GetTxConfig())
	ethSigner := ethtypes.LatestSignerForChainID(s.Network.GetEIP155ChainID())

	txBuilder := clientCtx.TxConfig.NewTxBuilder()
	builder, ok := txBuilder.(authtx.ExtensionOptionsTxBuilder)
	s.Require().True(ok)

	builder.SetExtensionOptions(option)

	err = msg.Sign(ethSigner, utiltx.NewSigner(priv))
	s.Require().NoError(err)

	err = txBuilder.SetMsgs(msg)
	s.Require().NoError(err)

	return txBuilder.GetTx()
}

func (s *KeeperTestSuite) TestAddLog() {
	addr, privKey := utiltx.NewAddrKey()
	toAddr := s.Keyring.GetAddr(0)
	ethTxParams := &types.EvmTxArgs{
		ChainID:  common.Big1,
		Nonce:    0,
		To:       &toAddr,
		Amount:   common.Big1,
		GasLimit: 100000,
		GasPrice: common.Big1,
		Input:    []byte("test"),
	}
	msg := types.NewTx(ethTxParams)
	msg.From = addr.Bytes()

	tx := s.CreateTestTx(msg, privKey)
	msg, _ = tx.GetMsgs()[0].(*types.MsgEthereumTx)
	txHash := msg.AsTransaction().Hash()

	ethTx2Params := &types.EvmTxArgs{
		ChainID:  common.Big1,
		Nonce:    2,
		To:       &toAddr,
		Amount:   common.Big1,
		GasLimit: 100000,
		GasPrice: common.Big1,
		Input:    []byte("test"),
	}
	msg2 := types.NewTx(ethTx2Params)
	msg2.From = addr.Bytes()

	ethTx3Params := &types.EvmTxArgs{
		ChainID:   big.NewInt(testconstants.EighteenDecimalsChainID),
		Nonce:     0,
		To:        &toAddr,
		Amount:    common.Big1,
		GasLimit:  100000,
		GasFeeCap: common.Big1,
		GasTipCap: common.Big1,
		Input:     []byte("test"),
	}
	msg3 := types.NewTx(ethTx3Params)
	msg3.From = addr.Bytes()

	tx3 := s.CreateTestTx(msg3, privKey)
	msg3, _ = tx3.GetMsgs()[0].(*types.MsgEthereumTx)
	txHash3 := msg3.AsTransaction().Hash()

	ethTx4Params := &types.EvmTxArgs{
		ChainID:   common.Big1,
		Nonce:     1,
		To:        &toAddr,
		Amount:    common.Big1,
		GasLimit:  100000,
		GasFeeCap: common.Big1,
		GasTipCap: common.Big1,
		Input:     []byte("test"),
	}
	msg4 := types.NewTx(ethTx4Params)
	msg4.From = addr.Bytes()

	testCases := []struct {
		name        string
		hash        common.Hash
		log, expLog *ethtypes.Log // pre and post populating log fields
		malleate    func(vm.StateDB)
	}{
		{
			"tx hash from message",
			txHash,
			&ethtypes.Log{
				Address: addr,
				Topics:  make([]common.Hash, 0),
			},
			&ethtypes.Log{
				Address: addr,
				Topics:  make([]common.Hash, 0),
			},
			func(vm.StateDB) {},
		},
		{
			"dynamicfee tx hash from message",
			txHash3,
			&ethtypes.Log{
				Address: addr,
				Topics:  make([]common.Hash, 0),
			},
			&ethtypes.Log{
				Address: addr,
				Topics:  make([]common.Hash, 0),
			},
			func(vm.StateDB) {},
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.SetupTest()
			vmdb := statedb.New(s.Network.GetContext(), s.Network.App.GetEVMKeeper(), statedb.NewTxConfig(
				tc.hash,
				0,
			))
			tc.malleate(vmdb)

			vmdb.AddLog(tc.log)
			logs := vmdb.Logs()
			s.Require().Equal(1, len(logs))
			s.Require().Equal(tc.expLog, logs[0])
		})
	}
}

func (s *KeeperTestSuite) TestPrepareAccessList() {
	dest := utiltx.GenerateAddress()
	precompiles := []common.Address{utiltx.GenerateAddress(), utiltx.GenerateAddress()}
	accesses := ethtypes.AccessList{
		{Address: utiltx.GenerateAddress(), StorageKeys: []common.Hash{common.BytesToHash([]byte("key"))}},
		{Address: utiltx.GenerateAddress(), StorageKeys: []common.Hash{common.BytesToHash([]byte("key1"))}},
	}

	rules := ethparams.Rules{
		IsHomestead:      true,
		IsEIP150:         true,
		IsEIP155:         true,
		IsEIP158:         true,
		IsByzantium:      true,
		IsConstantinople: true,
		IsPetersburg:     true,
		IsIstanbul:       true,
		IsBerlin:         true,
		IsLondon:         true,
		IsMerge:          true,
		IsShanghai:       true,
		IsCancun:         true,
		IsEIP2929:        true,
		IsPrague:         true,
	}

	vmdb := s.StateDB()
	vmdb.Prepare(rules, s.Keyring.GetAddr(0), common.Address{}, &dest, precompiles, accesses)

	s.Require().True(vmdb.AddressInAccessList(s.Keyring.GetAddr(0)))
	s.Require().True(vmdb.AddressInAccessList(dest))

	for _, precompile := range precompiles {
		s.Require().True(vmdb.AddressInAccessList(precompile))
	}

	for _, access := range accesses {
		for _, key := range access.StorageKeys {
			addrOK, slotOK := vmdb.SlotInAccessList(access.Address, key)
			s.Require().True(addrOK, access.Address.Hex())
			s.Require().True(slotOK, key.Hex())
		}
	}
}

func (s *KeeperTestSuite) TestAddAddressToAccessList() {
	testCases := []struct {
		name string
		addr common.Address
	}{
		{"new address", utiltx.GenerateAddress()},
		{"existing address", s.Keyring.GetAddr(0)},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			vmdb := s.StateDB()
			vmdb.AddAddressToAccessList(tc.addr)
			addrOk := vmdb.AddressInAccessList(tc.addr)
			s.Require().True(addrOk, tc.addr.Bytes())
		})
	}
}

func (s *KeeperTestSuite) TestAddSlotToAccessList() {
	testCases := []struct {
		name string
		addr common.Address
		slot common.Hash
	}{
		{"new address and slot (1)", utiltx.GenerateAddress(), common.BytesToHash([]byte("hash"))},
		{"new address and slot (2)", utiltx.GenerateAddress(), common.Hash{}},
		{"existing address and slot", s.Keyring.GetAddr(0), common.Hash{}},
		{"existing address, new slot", s.Keyring.GetAddr(0), common.BytesToHash([]byte("hash"))},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			vmdb := s.StateDB()
			vmdb.AddSlotToAccessList(tc.addr, tc.slot)
			addrOk, slotOk := vmdb.SlotInAccessList(tc.addr, tc.slot)
			s.Require().True(addrOk, tc.addr.Bytes())
			s.Require().True(slotOk, tc.slot.Hex())
		})
	}
}

// FIXME skip for now
// func (suite *KeeperTestSuite) _TestForEachStorage() {
// 	var storage types.Storage
//
// 	testCase := []struct {
// 		name      string
// 		malleate  func(vm.StateDB)
// 		callback  func(key, value common.Hash) (stop bool)
// 		expValues []common.Hash
// 	}{
// 		{
// 			"aggregate state",
// 			func(vmdb vm.StateDB) {
// 				for i := 0; i < 5; i++ {
// 					vmdb.SetState(suite.Keyring.GetAddr(0), common.BytesToHash([]byte(fmt.Sprintf("key%d", i))), common.BytesToHash([]byte(fmt.Sprintf("value%d", i))))
// 				}
// 			},
// 			func(key, value common.Hash) bool {
// 				storage = append(storage, types.NewState(key, value))
// 				return true
// 			},
// 			[]common.Hash{
// 				common.BytesToHash([]byte("value0")),
// 				common.BytesToHash([]byte("value1")),
// 				common.BytesToHash([]byte("value2")),
// 				common.BytesToHash([]byte("value3")),
// 				common.BytesToHash([]byte("value4")),
// 			},
// 		},
// 		{
// 			"filter state",
// 			func(vmdb vm.StateDB) {
// 				vmdb.SetState(suite.Keyring.GetAddr(0), common.BytesToHash([]byte("key")), common.BytesToHash([]byte("value")))
// 				vmdb.SetState(suite.Keyring.GetAddr(0), common.BytesToHash([]byte("filterkey")), common.BytesToHash([]byte("filtervalue")))
// 			},
// 			func(key, value common.Hash) bool {
// 				if value == common.BytesToHash([]byte("filtervalue")) {
// 					storage = append(storage, types.NewState(key, value))
// 					return false
// 				}
// 				return true
// 			},
// 			[]common.Hash{
// 				common.BytesToHash([]byte("filtervalue")),
// 			},
// 		},
// 	}
//
// 	for _, tc := range testCase {
// 		suite.Run(tc.name, func() {
// 			suite.SetupTest() // reset
// 			vmdb := suite.StateDB()
// 			tc.malleate(vmdb)
//
// 			err := vmdb.ForEachStorage(suite.Keyring.GetAddr(0), tc.callback)
// 			suite.Require().NoError(err)
// 			suite.Require().Equal(len(tc.expValues), len(storage), fmt.Sprintf("Expected values:\n%v\nStorage Values\n%v", tc.expValues, storage))
//
// 			vals := make([]common.Hash, len(storage))
// 			for i := range storage {
// 				vals[i] = common.HexToHash(storage[i].Value)
// 			}
//
// 			// TODO: not sure why Equals fails
// 			suite.Require().ElementsMatch(tc.expValues, vals)
// 		})
// 		storage = types.Storage{}
// 	}
// }

// TestGetAccountLocked verifies Keeper.GetAccount snapshots LockedCoins for
// the EVM denom into the Account at load time. The snapshot powers the commit
// path's bank-balance reconstruction without re-reading LockedCoins after a
// precompile may have mutated DelegatedVesting on a vesting account.
func (s *KeeperTestSuite) TestGetAccountLocked() {
	addr := utiltx.GenerateAddress()
	bondDenom := s.Network.GetBaseDenom()

	testCases := []struct {
		name      string
		malleate  func()
		expLocked *big.Int
	}{
		{
			"non-existent account returns nil",
			func() {},
			nil, // GetAccount returns nil entirely; checked separately
		},
		{
			"base account has zero Locked snapshot",
			func() {
				ctx := s.Network.GetContext()
				err := s.Network.App.GetBankKeeper().SendCoins(ctx, s.Keyring.GetAccAddr(0), addr.Bytes(), sdk.NewCoins(sdk.NewCoin(bondDenom, math.NewInt(100))))
				s.Require().NoError(err)
			},
			big.NewInt(0),
		},
		{
			"vesting account snapshots OriginalVesting at start time",
			func() {
				ctx := s.Network.GetContext()
				accAddr := sdk.AccAddress(addr.Bytes())
				err := s.Network.App.GetBankKeeper().SendCoins(ctx, s.Keyring.GetAccAddr(0), accAddr, sdk.NewCoins(sdk.NewCoin(bondDenom, math.NewInt(100))))
				s.Require().NoError(err)

				baseAccount := s.Network.App.GetAccountKeeper().GetAccount(ctx, accAddr).(*authtypes.BaseAccount)
				currTime := ctx.BlockTime().Unix()
				acc, err := vestingtypes.NewContinuousVestingAccount(baseAccount, sdk.NewCoins(sdk.NewCoin(bondDenom, math.NewInt(100))), currTime, currTime+100)
				s.Require().NoError(err)
				s.Network.App.GetAccountKeeper().SetAccount(ctx, acc)
			},
			big.NewInt(100),
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.SetupTest()
			tc.malleate()
			acc := s.Network.App.GetEVMKeeper().GetAccount(s.Network.GetContext(), addr)
			if tc.expLocked == nil {
				s.Require().Nil(acc, "expected nil account")
				return
			}
			s.Require().NotNil(acc, "expected non-nil account")
			locked := acc.LockedBalanceSnapshot()
			s.Require().NotNil(locked, "expected Locked snapshot to be populated")
			s.Require().Zero(tc.expLocked.Cmp(locked), "Locked snapshot mismatch: want %s got %s", tc.expLocked, locked)
		})
	}
}

func (s *KeeperTestSuite) TestSetBalance() {
	amount := common.U2560
	totalBalance := common.U2560
	addr := utiltx.GenerateAddress()

	testCases := []struct {
		name           string
		addr           common.Address
		malleate       func()
		expErr         bool
		expTotalAmount func() *uint256.Int
	}{
		{
			"mint to address",
			addr,
			func() {
				amount = uint256.NewInt(100)
			},
			false,
			func() *uint256.Int {
				return uint256.NewInt(100)
			},
		},
		{
			"mint to address, vesting account",
			addr,
			func() {
				ctx := s.Network.GetContext()
				accAddr := sdk.AccAddress(addr.Bytes())
				err := s.Network.App.GetBankKeeper().SendCoins(ctx, s.Keyring.GetAccAddr(0), accAddr, sdk.NewCoins(sdk.NewCoin(s.Network.GetBaseDenom(), math.NewInt(100))))
				s.Require().NoError(err)
				// replace with vesting account
				balanceResp, err := s.Handler.GetBalanceFromEVM(accAddr)
				s.Require().NoError(err)

				balance, ok := math.NewIntFromString(balanceResp.Balance)
				s.Require().True(ok)

				baseAccount := s.Network.App.GetAccountKeeper().GetAccount(ctx, accAddr).(*authtypes.BaseAccount)
				baseDenom := s.Network.GetBaseDenom()
				currTime := s.Network.GetContext().BlockTime().Unix()
				acc, err := vestingtypes.NewContinuousVestingAccount(baseAccount, sdk.NewCoins(sdk.NewCoin(baseDenom, balance)), s.Network.GetContext().BlockTime().Unix(), currTime+100)
				s.Require().NoError(err)
				s.Network.App.GetAccountKeeper().SetAccount(ctx, acc)

				spendable := s.Network.App.GetBankKeeper().SpendableCoin(ctx, accAddr, baseDenom).Amount
				s.Require().Equal(spendable.String(), "0")

				evmBalanceRes, err := s.Handler.GetBalanceFromEVM(accAddr)
				s.Require().NoError(err)
				evmBalance := evmBalanceRes.Balance
				s.Require().Equal(evmBalance, "0")

				tb, overflow := uint256.FromBig(s.Network.App.GetBankKeeper().GetBalance(ctx, accAddr, baseDenom).Amount.BigInt())
				s.Require().False(overflow)
				s.Require().Equal(tb.ToBig(), balance.BigInt())
				totalBalance = tb
				amount = uint256.NewInt(100)
			},
			false,
			func() *uint256.Int {
				return uint256.NewInt(0).Add(totalBalance, amount)
			},
		},
		{
			"burn from address",
			addr,
			func() {
				amount = uint256.NewInt(60)
			},
			false,
			func() *uint256.Int {
				return uint256.NewInt(60)
			},
		},
		{
			"burn from address, don't burn vesting amount",
			addr,
			func() {
				ctx := s.Network.GetContext()
				accAddr := sdk.AccAddress(addr.Bytes())
				err := s.Network.App.GetBankKeeper().SendCoins(ctx, s.Keyring.GetAccAddr(0), accAddr, sdk.NewCoins(sdk.NewCoin(s.Network.GetBaseDenom(), math.NewInt(100))))
				s.Require().NoError(err)
				// replace with vesting account
				balanceResp, err := s.Handler.GetBalanceFromEVM(accAddr)
				s.Require().NoError(err)

				balance, ok := math.NewIntFromString(balanceResp.Balance)
				s.Require().True(ok)

				baseAccount := s.Network.App.GetAccountKeeper().GetAccount(ctx, accAddr).(*authtypes.BaseAccount)
				baseDenom := s.Network.GetBaseDenom()
				currTime := s.Network.GetContext().BlockTime().Unix()
				acc, err := vestingtypes.NewContinuousVestingAccount(baseAccount, sdk.NewCoins(sdk.NewCoin(baseDenom, balance)), s.Network.GetContext().BlockTime().Unix(), currTime+100)
				s.Require().NoError(err)
				s.Network.App.GetAccountKeeper().SetAccount(ctx, acc)

				spendable := s.Network.App.GetBankKeeper().SpendableCoin(ctx, accAddr, baseDenom).Amount
				s.Require().Equal(spendable.String(), "0")

				evmBalanceRes, err := s.Handler.GetBalanceFromEVM(accAddr)
				s.Require().NoError(err)
				evmBalance := evmBalanceRes.Balance
				s.Require().Equal(evmBalance, "0")

				tb, overflow := uint256.FromBig(s.Network.App.GetBankKeeper().GetBalance(ctx, accAddr, baseDenom).Amount.BigInt())
				s.Require().False(overflow)
				s.Require().Equal(tb.ToBig(), balance.BigInt())
				totalBalance = tb
				amount = uint256.NewInt(0)
			},
			false,
			func() *uint256.Int {
				return uint256.NewInt(100)
			},
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.SetupTest()
			tc.malleate()
			err := s.Network.App.GetEVMKeeper().SetBalance(s.Network.GetContext(), tc.addr, amount)
			if tc.expErr {
				s.Require().Error(err)
			} else {
				balance := s.Network.App.GetEVMKeeper().GetBalance(s.Network.GetContext(), tc.addr)
				s.Require().NoError(err)
				expTotalAmount := tc.expTotalAmount()
				s.Require().Equal(expTotalAmount, balance)
				spendable := s.Network.App.GetEVMKeeper().SpendableCoin(s.Network.GetContext(), tc.addr)
				s.Require().Equal(amount, spendable)
			}
		})
	}
}

func (s *KeeperTestSuite) TestSetBalanceRejectsModuleAccounts() {
	type setup struct {
		addr    common.Address
		current *uint256.Int
	}

	cases := []struct {
		name     string
		prepare  func() setup
		amountFn func(current *uint256.Int) *uint256.Int
	}{
		{
			name: "mocked module account (isModule arm)",
			prepare: func() setup {
				ctx := s.Network.GetContext()
				ak := s.Network.App.GetAccountKeeper()
				acc := authtypes.NewEmptyModuleAccount("test-blocked-stale-overwrite", authtypes.Minter)
				ak.NewAccount(ctx, acc)
				ak.SetAccount(ctx, acc)
				modEth := common.BytesToAddress(acc.GetAddress().Bytes())
				return setup{
					addr:    modEth,
					current: s.Network.App.GetEVMKeeper().GetBalance(ctx, modEth),
				}
			},
			amountFn: func(_ *uint256.Int) *uint256.Int { return uint256.NewInt(12345) },
		},
		{
			name: "bonded_tokens_pool, decrease (isBlockedChange arm)",
			prepare: func() setup {
				modEth := common.BytesToAddress(authtypes.NewModuleAddress(stakingtypes.BondedPoolName).Bytes())
				return setup{
					addr:    modEth,
					current: s.Network.App.GetEVMKeeper().GetBalance(s.Network.GetContext(), modEth),
				}
			},
			amountFn: func(cur *uint256.Int) *uint256.Int {
				if cur.IsZero() {
					return uint256.NewInt(0)
				}
				return new(uint256.Int).Sub(cur, uint256.NewInt(1))
			},
		},
		{
			name: "unmaterialised module address, nonzero amount (reserved by name only)",
			prepare: func() setup {
				modEth := common.BytesToAddress(authtypes.NewModuleAddress(feemarkettypes.ModuleName).Bytes())
				return setup{
					addr:    modEth,
					current: s.Network.App.GetEVMKeeper().GetBalance(s.Network.GetContext(), modEth),
				}
			},
			amountFn: func(_ *uint256.Int) *uint256.Int { return uint256.NewInt(1) },
		},
		{
			name: "unmaterialised module address, equal amount (reserved by name only)",
			prepare: func() setup {
				modEth := common.BytesToAddress(authtypes.NewModuleAddress(feemarkettypes.ModuleName).Bytes())
				return setup{
					addr:    modEth,
					current: s.Network.App.GetEVMKeeper().GetBalance(s.Network.GetContext(), modEth),
				}
			},
			amountFn: func(cur *uint256.Int) *uint256.Int { return new(uint256.Int).Set(cur) },
		},
		{
			name: "bonded_tokens_pool, equal (isModule arm, isBlockedChange skipped)",
			prepare: func() setup {
				modEth := common.BytesToAddress(authtypes.NewModuleAddress(stakingtypes.BondedPoolName).Bytes())
				return setup{
					addr:    modEth,
					current: s.Network.App.GetEVMKeeper().GetBalance(s.Network.GetContext(), modEth),
				}
			},
			amountFn: func(cur *uint256.Int) *uint256.Int { return new(uint256.Int).Set(cur) },
		},
	}

	for _, tc := range cases {
		s.Run(tc.name, func() {
			s.SetupTest()
			st := tc.prepare()
			amount := tc.amountFn(st.current)

			err := s.Network.App.GetEVMKeeper().SetBalance(s.Network.GetContext(), st.addr, amount)
			s.Require().Error(err)
			s.Require().Contains(err.Error(), "is not allowed to receive funds")

			after := s.Network.App.GetEVMKeeper().GetBalance(s.Network.GetContext(), st.addr)
			s.Require().Equal(st.current, after)
		})
	}
}

func (s *KeeperTestSuite) TestSetAccountRejectsUnmaterialisedModuleAddress() {
	s.SetupTest()
	ctx := s.Network.GetContext()
	cosmosAddr := authtypes.NewModuleAddress(feemarkettypes.ModuleName)
	modEth := common.BytesToAddress(cosmosAddr.Bytes())

	// the module address is reserved in the permission table but has never
	// been materialised in x/auth
	s.Require().Nil(s.Network.App.GetAccountKeeper().GetAccount(ctx, cosmosAddr))
	s.Require().True(s.Network.App.GetBankKeeper().BlockedAddr(cosmosAddr))

	err := s.Network.App.GetEVMKeeper().SetAccount(ctx, modEth, statedb.Account{
		Nonce:    1,
		Balance:  uint256.NewInt(0),
		CodeHash: types.EmptyCodeHash,
	})
	s.Require().Error(err)
	s.Require().Contains(err.Error(), "is not allowed to receive funds")

	// the reserved address must not have been squatted by a BaseAccount
	s.Require().Nil(s.Network.App.GetAccountKeeper().GetAccount(ctx, cosmosAddr))
}

func (s *KeeperTestSuite) TestCallPrecompileWithoutAccount() {
	s.SetupTest()
	addr := common.HexToAddress(types.Bech32PrecompileAddress)
	cosmosAddr := sdk.AccAddress(addr.Bytes())

	// the precompile address is blocked in x/bank but has no account in x/auth
	// yet
	s.Require().Nil(s.Network.App.GetAccountKeeper().GetAccount(s.Network.GetContext(), cosmosAddr))
	s.Require().True(s.Network.App.GetBankKeeper().BlockedAddr(cosmosAddr))

	// a real transaction to the precompile must succeed and leave an account behind
	res, err := s.Factory.ExecuteContractCall(
		s.Keyring.GetPrivKey(0),
		types.EvmTxArgs{To: &addr},
		testutiltypes.CallArgs{
			ContractABI: bech32.ABI,
			MethodName:  bech32.HexToBech32Method,
			Args:        []interface{}{s.Keyring.GetAddr(0), testconstants.ExampleBech32Prefix},
		},
	)
	s.Require().NoError(err)
	s.Require().True(res.IsOK(), res.Log)

	s.Require().NoError(s.Network.NextBlock())
	s.Require().NotNil(s.Network.App.GetAccountKeeper().GetAccount(s.Network.GetContext(), cosmosAddr))
}

func (s *KeeperTestSuite) TestSetBalanceAllowsEOA() {
	s.SetupTest()
	addr := utiltx.GenerateAddress()
	amount := uint256.NewInt(12345)

	err := s.Network.App.GetEVMKeeper().SetBalance(s.Network.GetContext(), addr, amount)
	s.Require().NoError(err)

	got := s.Network.App.GetEVMKeeper().GetBalance(s.Network.GetContext(), addr)
	s.Require().Equal(amount, got)
}

func (s *KeeperTestSuite) TestSetBalanceWithLocked() {
	amount := common.U2560
	var locked *big.Int
	addr := utiltx.GenerateAddress()

	testCases := []struct {
		name           string
		addr           common.Address
		malleate       func()
		expErr         bool
		expTotalAmount func() *uint256.Int
		expSpendable   func() *uint256.Int
	}{
		{
			"non vesting account: locked overrides reread",
			addr,
			func() {
				amount = uint256.NewInt(100)
				locked = big.NewInt(50)
			},
			false,
			func() *uint256.Int {
				return uint256.NewInt(150)
			},
			func() *uint256.Int {
				// All funds are spendable on a non base account, the snapshot
				// only inflates the bank balance reconstruction.
				return uint256.NewInt(150)
			},
		},
		{
			"vesting account: locked snapshot beats current LockedCoins re-read",
			addr,
			func() {
				ctx := s.Network.GetContext()
				accAddr := sdk.AccAddress(addr.Bytes())
				err := s.Network.App.GetBankKeeper().SendCoins(ctx, s.Keyring.GetAccAddr(0), accAddr, sdk.NewCoins(sdk.NewCoin(s.Network.GetBaseDenom(), math.NewInt(100))))
				s.Require().NoError(err)

				baseAccount := s.Network.App.GetAccountKeeper().GetAccount(ctx, accAddr).(*authtypes.BaseAccount)
				baseDenom := s.Network.GetBaseDenom()
				currTime := s.Network.GetContext().BlockTime().Unix()

				// setup vesting account with 40 locked to simulate a spend
				acc, err := vestingtypes.NewContinuousVestingAccount(
					baseAccount,
					sdk.NewCoins(sdk.NewCoin(baseDenom, math.NewInt(40))),
					currTime, currTime+100,
				)
				s.Require().NoError(err)
				s.Network.App.GetAccountKeeper().SetAccount(ctx, acc)

				amount = uint256.NewInt(100)

				// override locked to 100
				locked = big.NewInt(100)
			},
			false,
			func() *uint256.Int {
				// ensure we used the override of 100
				return uint256.NewInt(200)
			},
			func() *uint256.Int {
				// spendable = bank balance − current LockedCoins = 200 − 40 = 160.
				return uint256.NewInt(160)
			},
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.SetupTest()

			tc.malleate()
			err := s.Network.App.GetEVMKeeper().SetBalanceWithLocked(s.Network.GetContext(), tc.addr, amount, locked)
			if tc.expErr {
				s.Require().Error(err)
				return
			}

			balance := s.Network.App.GetEVMKeeper().GetBalance(s.Network.GetContext(), tc.addr)
			s.Require().NoError(err)
			s.Require().Equal(tc.expTotalAmount(), balance)

			spendable := s.Network.App.GetEVMKeeper().SpendableCoin(s.Network.GetContext(), tc.addr)
			s.Require().Equal(tc.expSpendable(), spendable)
		})
	}
}

func (s *KeeperTestSuite) TestDeleteAccount() {
	var (
		ctx          sdk.Context
		contractAddr common.Address
	)
	supply := big.NewInt(100)

	testCases := []struct {
		name        string
		malleate    func() common.Address
		expPass     bool
		errContains string
	}{
		{
			name:        "remove address",
			malleate:    func() common.Address { return s.Keyring.GetAddr(0) },
			errContains: "only smart contracts can be self-destructed",
		},
		{
			name: "removing vested account should remove all balance (including locked)",
			malleate: func() common.Address {
				contractAccAddr := sdk.AccAddress(contractAddr.Bytes())
				err := s.Network.App.GetBankKeeper().SendCoins(ctx, s.Keyring.GetAccAddr(0), contractAccAddr, sdk.NewCoins(sdk.NewCoin(s.Network.GetBaseDenom(), math.NewInt(100))))
				s.Require().NoError(err)
				// replace with vesting account
				balanceResp, err := s.Handler.GetBalanceFromEVM(contractAccAddr)
				s.Require().NoError(err)

				balance, ok := math.NewIntFromString(balanceResp.Balance)
				s.Require().True(ok)

				ctx := s.Network.GetContext()
				baseAccount := s.Network.App.GetAccountKeeper().GetAccount(ctx, contractAccAddr).(*authtypes.BaseAccount)
				baseDenom := s.Network.GetBaseDenom()
				currTime := s.Network.GetContext().BlockTime().Unix()
				acc, err := vestingtypes.NewContinuousVestingAccount(baseAccount, sdk.NewCoins(sdk.NewCoin(baseDenom, balance)), s.Network.GetContext().BlockTime().Unix(), currTime+100)
				s.Require().NoError(err)
				s.Network.App.GetAccountKeeper().SetAccount(ctx, acc)

				spendable := s.Network.App.GetBankKeeper().SpendableCoin(ctx, contractAccAddr, baseDenom).Amount
				s.Require().Equal(spendable.String(), "0")

				evmBalanceRes, err := s.Handler.GetBalanceFromEVM(contractAccAddr)
				s.Require().NoError(err)
				evmBalance := evmBalanceRes.Balance
				s.Require().Equal(evmBalance, "0")

				totalBalance := s.Network.App.GetBankKeeper().GetBalance(ctx, contractAccAddr, baseDenom)
				s.Require().Equal(totalBalance.Amount, balance)
				return contractAddr
			},
			expPass: true,
		},
		{
			name:     "remove unexistent address - returns nil error",
			malleate: func() common.Address { return common.HexToAddress("unexistent_address") },
			expPass:  true,
		},
		{
			name:     "remove deployed contract",
			malleate: func() common.Address { return contractAddr },
			expPass:  true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.SetupTest()
			ctx = s.Network.GetContext()
			contractAddr = s.DeployTestContract(s.T(), ctx, s.Keyring.GetAddr(0), supply)

			addr := tc.malleate()

			err := s.Network.App.GetEVMKeeper().DeleteAccount(ctx, addr)
			if tc.expPass {
				s.Require().NoError(err, "expected deleting account to succeed")

				acc := s.Network.App.GetEVMKeeper().GetAccount(ctx, addr)
				s.Require().Nil(acc, "expected no account to be found after deleting")

				balance := s.Network.App.GetEVMKeeper().GetBalance(ctx, addr)
				s.Require().Equal(new(uint256.Int), balance, "expected balance to be zero after deleting account")
			} else {
				s.Require().ErrorContains(err, tc.errContains, "expected error to contain message")

				acc := s.Network.App.GetEVMKeeper().GetAccount(ctx, addr)
				s.Require().NotNil(acc, "expected account to still be found after failing to delete")
			}
		})
	}
}

// supplyGap returns the x/bank total supply of the EVM coin and the supply
// minus the sum of all balances of that coin.
func (s *KeeperTestSuite) supplyGap() (math.Int, math.Int) {
	ctx := s.Network.GetContext()
	bk := s.Network.App.GetBankKeeper()
	denom := types.GetEVMCoinExtendedDenom()
	supply := bk.GetSupply(ctx, denom).Amount
	sum := math.ZeroInt()
	bk.IterateAllBalances(ctx, func(_ sdk.AccAddress, coin sdk.Coin) bool {
		if coin.Denom == denom {
			sum = sum.Add(coin.Amount)
		}
		return false
	})
	return supply, supply.Sub(sum)
}

// newSupplyTestEVM returns an EVM on db, sent by the first keyring account.
func (s *KeeperTestSuite) newSupplyTestEVM(db *statedb.StateDB) *vm.EVM {
	ctx := s.Network.GetContext()
	ek := s.Network.App.GetEVMKeeper()
	cfg, err := ek.EVMConfig(ctx, ctx.BlockHeader().ProposerAddress)
	s.Require().NoError(err)
	return ek.NewEVM(ctx, core.Message{From: s.Keyring.GetAddr(0), GasPrice: big.NewInt(0)}, cfg, nil, db)
}

// TestSelfDestructBurnsDestroyedValue checks that value destroyed by an
// EIP-6780 same-tx create and self-destruct to itself is removed from the
// x/bank total supply.
func (s *KeeperTestSuite) TestSelfDestructBurnsDestroyedValue() {
	sender := s.Keyring.GetAddr(0)
	value := uint256.NewInt(1_000_000)
	supplyBefore, gap := s.supplyGap()
	s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)

	db := s.StateDB()
	machine := s.newSupplyTestEVM(db)
	// ADDRESS SELFDESTRUCT
	_, contract, _, err := machine.Create(sender, []byte{0x30, 0xff}, 1_000_000, value)
	s.Require().NoError(err)
	s.Require().True(db.HasSelfDestructed(contract))
	s.Require().NoError(db.Commit())

	supplyAfter, gap := s.supplyGap()
	s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)
	s.Require().Equal(supplyBefore.Sub(math.NewIntFromBigInt(value.ToBig())).String(), supplyAfter.String())
}

// TestSelfDestructBurnsValueFlushedByPrecompile checks that value destroyed by
// a same-tx self-destruct is burned on the final Commit when a precompile call
// flushed the StateDB, and deleted the contract, in between.
func (s *KeeperTestSuite) TestSelfDestructBurnsValueFlushedByPrecompile() {
	sender := s.Keyring.GetAddr(0)
	value := uint256.NewInt(1_000_000)
	supplyBefore, gap := s.supplyGap()
	s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)

	db := s.StateDB()
	machine := s.newSupplyTestEVM(db)
	// ADDRESS SELFDESTRUCT
	_, contract, _, err := machine.Create(sender, []byte{0x30, 0xff}, 1_000_000, value)
	s.Require().NoError(err)
	s.Require().True(db.HasSelfDestructed(contract))

	// A successful native query flushes the dirty objects.
	query, err := bankprecompile.ABI.Pack("totalSupply")
	s.Require().NoError(err)
	_, _, err = machine.Call(sender, common.HexToAddress(types.BankPrecompileAddress), query, 1_000_000, uint256.NewInt(0))
	s.Require().NoError(err)
	s.Require().NoError(db.Commit())

	supplyAfter, gap := s.supplyGap()
	s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)
	s.Require().Equal(supplyBefore.Sub(math.NewIntFromBigInt(value.ToBig())).String(), supplyAfter.String())
}

// TestSelfDestructRevertedBurnsNothing checks that nothing is burned when the
// call frame holding a same-tx self-destruct reverts.
func (s *KeeperTestSuite) TestSelfDestructRevertedBurnsNothing() {
	sender := s.Keyring.GetAddr(0)
	supplyBefore, _ := s.supplyGap()

	db := s.StateDB()
	machine := s.newSupplyTestEVM(db)
	// CREATE a child running ADDRESS SELFDESTRUCT with all the value, then REVERT.
	initCode := []byte{
		0x61, 0x30, 0xff, 0x60, 0x00, 0x52, // MSTORE(0, 0x30ff)
		0x60, 0x02, 0x60, 0x1e, 0x47, 0xf0, 0x50, // POP(CREATE(SELFBALANCE, 30, 2))
		0x60, 0x00, 0x60, 0x00, 0xfd, // REVERT(0, 0)
	}
	_, _, _, err := machine.Create(sender, initCode, 1_000_000, uint256.NewInt(1_000_000))
	s.Require().ErrorIs(err, vm.ErrExecutionReverted)
	s.Require().NoError(db.Commit())

	supplyAfter, gap := s.supplyGap()
	s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)
	s.Require().Equal(supplyBefore.String(), supplyAfter.String())
}

// TestSelfDestructFlushDoesNotBurnRecoverableValue checks that a balance a
// self-destructed contract holds when a precompile call flushes the StateDB is
// not burned, since the contract can still transfer it out later in the tx.
func (s *KeeperTestSuite) TestSelfDestructFlushDoesNotBurnRecoverableValue() {
	sender := s.Keyring.GetAddr(0)
	supplyBefore, _ := s.supplyGap()

	db := s.StateDB()
	machine := s.newSupplyTestEVM(db)
	// Deploy PUSH0 CALLDATALOAD SELFDESTRUCT as runtime code.
	initCode := []byte{
		0x60, 0x03, 0x60, 0x0c, 0x60, 0x00, 0x39,
		0x60, 0x03, 0x60, 0x00, 0xf3, 0x5f, 0x35, 0xff,
	}
	_, target, _, err := machine.Create(sender, initCode, 1_000_000, uint256.NewInt(0))
	s.Require().NoError(err)
	beneficiary := common.LeftPadBytes(sender.Bytes(), 32)
	_, _, err = machine.Call(sender, target, beneficiary, 1_000_000, uint256.NewInt(0))
	s.Require().NoError(err)
	s.Require().True(db.HasSelfDestructed(target))

	// Force-fund the target without executing its code.
	fundInit := append([]byte{0x73}, target.Bytes()...)
	fundInit = append(fundInit, 0xff)
	_, _, _, err = machine.Create(sender, fundInit, 1_000_000, uint256.NewInt(1_000_000))
	s.Require().NoError(err)
	s.Require().Equal(uint64(1_000_000), db.GetBalance(target).Uint64())

	// A successful native query flushes the dirty objects.
	query, err := bankprecompile.ABI.Pack("totalSupply")
	s.Require().NoError(err)
	_, _, err = machine.Call(sender, common.HexToAddress(types.BankPrecompileAddress), query, 1_000_000, uint256.NewInt(0))
	s.Require().NoError(err)

	// The target can still execute and return all value to the sender.
	_, _, err = machine.Call(sender, target, beneficiary, 1_000_000, uint256.NewInt(0))
	s.Require().NoError(err)
	s.Require().NoError(db.Commit())

	supplyAfter, gap := s.supplyGap()
	s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)
	s.Require().Equal(supplyBefore.String(), supplyAfter.String())
}

// TestSelfDestructBurnsLockedBalance checks that locked vesting coins held at
// an address before a contract is deployed there and self-destructed in the
// same tx are removed from the x/bank total supply.
func (s *KeeperTestSuite) TestSelfDestructBurnsLockedBalance() {
	sender := s.Keyring.GetAddr(0)
	ctx := s.Network.GetContext()
	ak := s.Network.App.GetAccountKeeper()
	bk := s.Network.App.GetBankKeeper()

	// Create a vesting account at the next CREATE address of the sender.
	target := crypto.CreateAddress(sender, s.StateDB().GetNonce(sender))
	locked := sdk.NewCoins(sdk.NewCoin(types.GetEVMCoinExtendedDenom(), math.NewInt(1_000_000)))
	vestingAcc, err := vestingtypes.NewContinuousVestingAccount(
		authtypes.NewBaseAccountWithAddress(target.Bytes()), locked,
		ctx.BlockTime().Unix(), ctx.BlockTime().Add(time.Hour).Unix(),
	)
	s.Require().NoError(err)
	ak.SetAccount(ctx, ak.NewAccount(ctx, vestingAcc))
	s.Require().NoError(bk.SendCoins(ctx, sender.Bytes(), target.Bytes(), locked))
	s.Require().True(bk.LockedCoins(ctx, target.Bytes()).Equal(locked))
	supplyBefore, gap := s.supplyGap()
	s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)

	// Deploy PUSH0 CALLDATALOAD SELFDESTRUCT there and self-destruct to itself.
	db := s.StateDB()
	machine := s.newSupplyTestEVM(db)
	initCode := []byte{
		0x60, 0x03, 0x60, 0x0c, 0x60, 0x00, 0x39,
		0x60, 0x03, 0x60, 0x00, 0xf3, 0x5f, 0x35, 0xff,
	}
	_, contract, _, err := machine.Create(sender, initCode, 1_000_000, uint256.NewInt(0))
	s.Require().NoError(err)
	s.Require().Equal(target, contract)
	_, _, err = machine.Call(sender, target, common.LeftPadBytes(target.Bytes(), 32), 1_000_000, uint256.NewInt(0))
	s.Require().NoError(err)
	s.Require().True(db.HasSelfDestructed(target))
	s.Require().NoError(db.Commit())

	supplyAfter, gap := s.supplyGap()
	s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)
	s.Require().Equal(supplyBefore.Sub(locked.AmountOf(types.GetEVMCoinExtendedDenom())).String(), supplyAfter.String())
}

// nativeDepositInPrecompileFlow mirrors Precompile.runNativeAction executing an
// x/bank transfer to target within an active EVM transaction.
func (s *KeeperTestSuite) nativeDepositInPrecompileFlow(db *statedb.StateDB, from, to common.Address, amount int64) {
	s.T().Helper()
	cacheCtx, err := db.GetCacheContext()
	s.Require().NoError(err)

	msSnap := db.MultiStoreSnapshot()
	s.Require().NoError(db.AddPrecompileFn(msSnap))
	s.Require().NoError(db.FlushToCacheCtx())

	bk := s.Network.App.GetBankKeeper()
	bh := precompilecommon.NewBalanceHandlerFactory(bk).NewBalanceHandler()
	bh.BeforeBalanceChange(cacheCtx)

	coins := sdk.NewCoins(sdk.NewCoin(types.GetEVMCoinExtendedDenom(), math.NewInt(amount)))
	s.Require().NoError(bk.SendCoins(cacheCtx, sdk.AccAddress(from.Bytes()), sdk.AccAddress(to.Bytes()), coins))
	s.Require().NoError(bh.AfterBalanceChange(cacheCtx, db))
}

// assertBurnLog directly exercises EmitLogsForBurnAccounts (independent of
// Amsterdam fork gating in ApplyMessageWithConfig) and checks that it appends
// one matching EIP-7708 EthBurnLog without duplicating an existing burn log.
func (s *KeeperTestSuite) assertBurnLog(db *statedb.StateDB, contract common.Address, amount uint64) {
	s.T().Helper()
	logsBefore := len(db.Logs())
	db.EmitLogsForBurnAccounts()
	logs := db.Logs()
	s.Require().Len(logs, logsBefore+1)

	expected := ethtypes.EthBurnLog(contract, uint256.NewInt(amount))
	got := logs[logsBefore]
	s.Require().Equal(expected.Address, got.Address)
	s.Require().Equal(expected.Topics, got.Topics)
	s.Require().Equal(expected.Data, got.Data)

	burnMatches := 0
	for _, l := range logs {
		if l.Address == expected.Address && slices.Equal(l.Topics, expected.Topics) && bytes.Equal(l.Data, expected.Data) {
			burnMatches++
		}
	}
	s.Require().Equal(1, burnMatches)
}

// TestConstructorSelfDestructWithPostSelfDestructNativeDeposit reproduces the
// reported bug: a contract self-destructs during its constructor (so no runtime
// code is stored), then receives a native x/bank deposit in the same tx. Final
// Commit must delete the contract account, burn the destroyed deposit from
// supply, and leave no leftover auth account.
func (s *KeeperTestSuite) TestConstructorSelfDestructWithPostSelfDestructNativeDeposit() {
	sender := s.Keyring.GetAddr(0)
	beneficiary := utiltx.GenerateAddress()
	createValue := uint256.NewInt(400_000)
	nativeDeposit := int64(250_000)

	supplyBefore, gap := s.supplyGap()
	s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)

	db := s.StateDB()
	machine := s.newSupplyTestEVM(db)

	// PUSH20 beneficiary SELFDESTRUCT
	initCode := append([]byte{0x73}, beneficiary.Bytes()...)
	initCode = append(initCode, 0xff)
	_, contract, _, err := machine.Create(sender, initCode, 1_000_000, createValue)
	s.Require().NoError(err)
	s.Require().True(db.HasSelfDestructed(contract))
	s.Require().True(db.IsNewContract(contract))
	s.Require().Empty(db.GetCode(contract))

	// Native x/bank deposit to the self-destructed constructor address in the same tx.
	s.nativeDepositInPrecompileFlow(db, sender, contract, nativeDeposit)
	s.Require().Equal(uint64(nativeDeposit), db.GetBalance(contract).Uint64())

	// EIP-7708 burn log should report the exact post-selfdestruct balance before commit.
	s.assertBurnLog(db, contract, uint64(nativeDeposit))

	s.Require().NoError(db.Commit())

	ctx := s.Network.GetContext()
	ek := s.Network.App.GetEVMKeeper()
	s.Require().Nil(ek.GetAccount(ctx, contract))
	s.Require().Nil(s.Network.App.GetAccountKeeper().GetAccount(ctx, sdk.AccAddress(contract.Bytes())))
	s.Require().True(ek.GetBalance(ctx, contract).IsZero())
	s.Require().Equal(createValue, ek.GetBalance(ctx, beneficiary))

	supplyAfter, gap := s.supplyGap()
	s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)
	s.Require().Equal(supplyBefore.Sub(math.NewInt(nativeDeposit)).String(), supplyAfter.String())
}

// TestConstructorSelfDestructOnPreFundedAddress verifies that deploying a
// constructor-SELFDESTRUCT contract to a pre-funded address (which already has
// a BaseAccount in x/auth and zero runtime code) succeeds on Commit for both
// external-beneficiary and self-beneficiary destruction.
func (s *KeeperTestSuite) TestConstructorSelfDestructOnPreFundedAddress() {
	testCases := []struct {
		name      string
		burnToSlf bool
	}{
		{name: "beneficiary receives pre-funded and creation value", burnToSlf: false},
		{name: "self-destruct to self burns pre-funded and creation value", burnToSlf: true},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.SetupTest()
			sender := s.Keyring.GetAddr(0)
			ctx := s.Network.GetContext()
			bk := s.Network.App.GetBankKeeper()

			prefund := int64(300_000)
			createValue := uint256.NewInt(200_000)
			target := crypto.CreateAddress(sender, s.StateDB().GetNonce(sender))
			s.Require().NoError(bk.SendCoins(
				ctx,
				sdk.AccAddress(sender.Bytes()),
				sdk.AccAddress(target.Bytes()),
				sdk.NewCoins(sdk.NewCoin(types.GetEVMCoinExtendedDenom(), math.NewInt(prefund))),
			))
			s.Require().NotNil(s.Network.App.GetAccountKeeper().GetAccount(ctx, sdk.AccAddress(target.Bytes())))

			supplyBefore, gap := s.supplyGap()
			s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)

			db := s.StateDB()
			machine := s.newSupplyTestEVM(db)
			beneficiary := utiltx.GenerateAddress()
			var initCode []byte
			if tc.burnToSlf {
				// ADDRESS SELFDESTRUCT
				initCode = []byte{0x30, 0xff}
			} else {
				// PUSH20 beneficiary SELFDESTRUCT
				initCode = append([]byte{0x73}, beneficiary.Bytes()...)
				initCode = append(initCode, 0xff)
			}

			_, contract, _, err := machine.Create(sender, initCode, 1_000_000, createValue)
			s.Require().NoError(err)
			s.Require().Equal(target, contract)
			s.Require().True(db.HasSelfDestructed(contract))
			s.Require().NoError(db.Commit())

			ctx = s.Network.GetContext()
			ek := s.Network.App.GetEVMKeeper()
			s.Require().Nil(ek.GetAccount(ctx, contract))
			s.Require().Nil(s.Network.App.GetAccountKeeper().GetAccount(ctx, sdk.AccAddress(contract.Bytes())))
			s.Require().True(ek.GetBalance(ctx, contract).IsZero())

			supplyAfter, gap := s.supplyGap()
			s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)
			if tc.burnToSlf {
				burned := math.NewInt(prefund).Add(math.NewIntFromBigInt(createValue.ToBig()))
				s.Require().Equal(supplyBefore.Sub(burned).String(), supplyAfter.String())
			} else {
				s.Require().Equal(supplyBefore.String(), supplyAfter.String())
				expectedBeneficiary := new(uint256.Int).Add(uint256.NewInt(uint64(prefund)), createValue)
				s.Require().Equal(expectedBeneficiary, ek.GetBalance(ctx, beneficiary))
			}
		})
	}
}

// TestConstructorSelfDestructAfterPrecompileFlushCleansAccountAndStorage checks
// that if a constructor writes storage and triggers a precompile flush before
// executing SELFDESTRUCT, Commit cleans up the flushed auth account, balance,
// and storage slots.
func (s *KeeperTestSuite) TestConstructorSelfDestructAfterPrecompileFlushCleansAccountAndStorage() {
	sender := s.Keyring.GetAddr(0)
	beneficiary := utiltx.GenerateAddress()
	storageKey := common.HexToHash("0x01")
	value := uint256.NewInt(150_000)

	supplyBefore, gap := s.supplyGap()
	s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)

	db := s.StateDB()
	machine := s.newSupplyTestEVM(db)

	// Build real initcode:
	//   SSTORE(0x01, 0xdeadbeef)
	//   MSTORE(0, selector("totalSupply()"))
	//   ok := STATICCALL(gas, BankPrecompileAddress, 28, 4, 0, 0)
	//   if !ok { INVALID }
	//   SELFDESTRUCT(beneficiary)
	selector := bankprecompile.ABI.Methods["totalSupply"].ID
	bankPrecompileAddr := common.HexToAddress(types.BankPrecompileAddress)
	initCode := []byte{
		0x63, 0xde, 0xad, 0xbe, 0xef, // PUSH4 0xdeadbeef
		0x60, 0x01, // PUSH1 0x01
		0x55,                                                     // SSTORE
		0x63, selector[0], selector[1], selector[2], selector[3], // PUSH4 selector
		0x60, 0x00, // PUSH1 0x00
		0x52,       // MSTORE (selector at bytes 28..31)
		0x60, 0x00, // retSize = 0
		0x60, 0x00, // retOffset = 0
		0x60, 0x04, // argsSize = 4
		0x60, 0x1c, // argsOffset = 28
		0x73, // PUSH20 BankPrecompileAddress
	}
	initCode = append(initCode, bankPrecompileAddr.Bytes()...)
	initCode = append(initCode, 0x5a, 0xfa) // GAS, STATICCALL
	const jumpDest byte = 51
	s.Require().Equal(int(jumpDest), len(initCode)+4)
	initCode = append(initCode,
		0x60, jumpDest, // PUSH1 jumpDest
		0x57, // JUMPI
		0xfe, // INVALID
		0x5b, // JUMPDEST
		0x73, // PUSH20 beneficiary
	)
	initCode = append(initCode, beneficiary.Bytes()...)
	initCode = append(initCode, 0xff) // SELFDESTRUCT

	_, contract, _, err := machine.Create(sender, initCode, 1_000_000, value)
	s.Require().NoError(err)
	s.Require().True(db.HasSelfDestructed(contract))
	s.Require().True(db.IsNewContract(contract))

	// Verify the precompile call actually flushed BaseAccount and storage to cacheCtx mid-constructor.
	cacheCtx, err := db.GetCacheContext()
	s.Require().NoError(err)
	s.Require().NotNil(s.Network.App.GetAccountKeeper().GetAccount(cacheCtx, sdk.AccAddress(contract.Bytes())))
	s.Require().Equal(common.HexToHash("0xdeadbeef"), s.Network.App.GetEVMKeeper().GetState(cacheCtx, contract, storageKey))

	s.Require().NoError(db.Commit())

	ctx := s.Network.GetContext()
	ek := s.Network.App.GetEVMKeeper()
	s.Require().Nil(ek.GetAccount(ctx, contract))
	s.Require().Nil(s.Network.App.GetAccountKeeper().GetAccount(ctx, sdk.AccAddress(contract.Bytes())))
	s.Require().Equal(common.Hash{}, ek.GetState(ctx, contract, storageKey))
	s.Require().Equal(value, ek.GetBalance(ctx, beneficiary))

	supplyAfter, gap := s.supplyGap()
	s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)
	s.Require().Equal(supplyBefore.String(), supplyAfter.String())
}

// TestConstructorSelfDestructBurnsLockedBalance verifies that a pre-funded
// vesting account (holding locked EVM coins) targeted by a constructor
// SELFDESTRUCT to self is deleted cleanly and its locked EVM balance is burned
// from x/bank total supply.
func (s *KeeperTestSuite) TestConstructorSelfDestructBurnsLockedBalance() {
	sender := s.Keyring.GetAddr(0)
	ctx := s.Network.GetContext()
	ak := s.Network.App.GetAccountKeeper()
	bk := s.Network.App.GetBankKeeper()

	target := crypto.CreateAddress(sender, s.StateDB().GetNonce(sender))
	locked := sdk.NewCoins(sdk.NewCoin(types.GetEVMCoinExtendedDenom(), math.NewInt(1_000_000)))
	vestingAcc, err := vestingtypes.NewContinuousVestingAccount(
		authtypes.NewBaseAccountWithAddress(target.Bytes()), locked,
		ctx.BlockTime().Unix(), ctx.BlockTime().Add(time.Hour).Unix(),
	)
	s.Require().NoError(err)
	ak.SetAccount(ctx, ak.NewAccount(ctx, vestingAcc))
	s.Require().NoError(bk.SendCoins(ctx, sender.Bytes(), target.Bytes(), locked))
	s.Require().True(bk.LockedCoins(ctx, target.Bytes()).Equal(locked))

	supplyBefore, gap := s.supplyGap()
	s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)

	db := s.StateDB()
	machine := s.newSupplyTestEVM(db)
	// ADDRESS SELFDESTRUCT (constructor self-destruct without runtime code)
	_, contract, _, err := machine.Create(sender, []byte{0x30, 0xff}, 1_000_000, uint256.NewInt(0))
	s.Require().NoError(err)
	s.Require().Equal(target, contract)
	s.Require().True(db.HasSelfDestructed(contract))
	s.Require().Empty(db.GetCode(contract))
	s.Require().NoError(db.Commit())

	ctx = s.Network.GetContext()
	ek := s.Network.App.GetEVMKeeper()
	s.Require().Nil(ek.GetAccount(ctx, contract))
	s.Require().Nil(ak.GetAccount(ctx, sdk.AccAddress(contract.Bytes())))
	s.Require().True(ek.GetBalance(ctx, contract).IsZero())

	supplyAfter, gap := s.supplyGap()
	s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)
	s.Require().Equal(supplyBefore.Sub(locked.AmountOf(types.GetEVMCoinExtendedDenom())).String(), supplyAfter.String())
}

// TestConstructorSelfDestructRepeatedFlushAndFinalCommit checks idempotency and
// supply accounting across multiple native deposits and repeated FlushToCacheCtx
// calls before the final Commit.
func (s *KeeperTestSuite) TestConstructorSelfDestructRepeatedFlushAndFinalCommit() {
	sender := s.Keyring.GetAddr(0)
	beneficiary := utiltx.GenerateAddress()
	deposit1 := int64(110_000)
	deposit2 := int64(90_000)

	supplyBefore, gap := s.supplyGap()
	s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)

	db := s.StateDB()
	machine := s.newSupplyTestEVM(db)
	initCode := append([]byte{0x73}, beneficiary.Bytes()...)
	initCode = append(initCode, 0xff)
	_, contract, _, err := machine.Create(sender, initCode, 1_000_000, uint256.NewInt(0))
	s.Require().NoError(err)

	bk := s.Network.App.GetBankKeeper()
	denom := types.GetEVMCoinExtendedDenom()

	// Deposit #1 -> flush (deletes deposit #1 in cacheCtx) -> extra idempotent flush.
	// Intermediate flushes must not burn total supply prematurely.
	s.nativeDepositInPrecompileFlow(db, sender, contract, deposit1)
	cacheCtx, err := db.GetCacheContext()
	s.Require().NoError(err)
	s.Require().Equal(uint64(deposit1), s.Network.App.GetEVMKeeper().GetBalance(cacheCtx, contract).Uint64())

	s.Require().NoError(db.FlushToCacheCtx())
	s.Require().Nil(s.Network.App.GetAccountKeeper().GetAccount(cacheCtx, sdk.AccAddress(contract.Bytes())))
	s.Require().True(s.Network.App.GetEVMKeeper().GetBalance(cacheCtx, contract).IsZero())
	s.Require().Equal(supplyBefore.String(), bk.GetSupply(cacheCtx, denom).Amount.String())

	s.Require().NoError(db.FlushToCacheCtx())
	s.Require().Equal(supplyBefore.String(), bk.GetSupply(cacheCtx, denom).Amount.String())

	// Deposit #2 -> in-memory StateDB holds cumulative sum; cacheCtx holds deposit #2 until flush.
	s.nativeDepositInPrecompileFlow(db, sender, contract, deposit2)
	s.Require().Equal(uint64(deposit1+deposit2), db.GetBalance(contract).Uint64())
	s.Require().Equal(uint64(deposit2), s.Network.App.GetEVMKeeper().GetBalance(cacheCtx, contract).Uint64())

	// EIP-7708 burn log reports the total burned balance once.
	s.assertBurnLog(db, contract, uint64(deposit1+deposit2))

	s.Require().NoError(db.FlushToCacheCtx())
	s.Require().Equal(supplyBefore.String(), bk.GetSupply(cacheCtx, denom).Amount.String())
	s.Require().NoError(db.Commit())

	ctx := s.Network.GetContext()
	ek := s.Network.App.GetEVMKeeper()
	s.Require().Nil(ek.GetAccount(ctx, contract))
	s.Require().Nil(s.Network.App.GetAccountKeeper().GetAccount(ctx, sdk.AccAddress(contract.Bytes())))
	s.Require().True(ek.GetBalance(ctx, contract).IsZero())

	supplyAfter, gap := s.supplyGap()
	s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)
	s.Require().Equal(supplyBefore.Sub(math.NewInt(deposit1+deposit2)).String(), supplyAfter.String())
}

// TestConstructorSelfDestructRollbackConsistency verifies that Snapshot /
// RevertToSnapshot preserves account, balance, destroyed-balance, and event
// consistency around constructor SELFDESTRUCT and native deposits.
func (s *KeeperTestSuite) TestConstructorSelfDestructRollbackConsistency() {
	s.Run("reverted inner deposit and flush after outer constructor selfdestruct", func() {
		s.SetupTest()
		sender := s.Keyring.GetAddr(0)
		beneficiary := utiltx.GenerateAddress()
		outerDeposit := int64(100_000)
		innerDeposit := int64(75_000)
		postRevertDeposit := int64(25_000)

		supplyBefore, gap := s.supplyGap()
		s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)

		db := s.StateDB()
		machine := s.newSupplyTestEVM(db)
		initCode := append([]byte{0x73}, beneficiary.Bytes()...)
		initCode = append(initCode, 0xff)
		_, contract, _, err := machine.Create(sender, initCode, 1_000_000, uint256.NewInt(0))
		s.Require().NoError(err)

		// Outer native deposit #1.
		s.nativeDepositInPrecompileFlow(db, sender, contract, outerDeposit)
		cacheCtx, err := db.GetCacheContext()
		s.Require().NoError(err)
		eventsBeforeSnap := append(sdk.Events(nil), cacheCtx.EventManager().Events()...)
		// Record exact IsEventProcessed boundary for every index 0..N prior to snapshot.
		eventCountBeforeSnap := len(eventsBeforeSnap)
		processedBeforeSnap := make([]bool, eventCountBeforeSnap+1)
		for i := 0; i <= eventCountBeforeSnap; i++ {
			processedBeforeSnap[i] = db.IsEventProcessed(i)
		}

		// Inner frame snapshots, flushes/deletes deposit #1, deposits #2, then reverts.
		rev := db.Snapshot()
		s.nativeDepositInPrecompileFlow(db, sender, contract, innerDeposit)
		s.Require().Equal(uint64(outerDeposit+innerDeposit), db.GetBalance(contract).Uint64())
		s.Require().Greater(len(cacheCtx.EventManager().Events()), eventCountBeforeSnap)
		// Verify the inner flush actually advanced the processed-event boundary before revert.
		processedChanged := false
		for i := 0; i <= eventCountBeforeSnap; i++ {
			if db.IsEventProcessed(i) != processedBeforeSnap[i] {
				processedChanged = true
				break
			}
		}
		s.Require().True(processedChanged, "inner flush should advance processedEventsCount")
		db.RevertToSnapshot(rev)

		// Immediately after revert: cacheCtx balance, events, and exact processed-event boundary are restored.
		s.Require().Equal(uint64(outerDeposit), db.GetBalance(contract).Uint64())
		s.Require().Equal(uint64(outerDeposit), s.Network.App.GetEVMKeeper().GetBalance(cacheCtx, contract).Uint64())
		s.Require().Equal(eventsBeforeSnap, cacheCtx.EventManager().Events())
		for i := 0; i <= eventCountBeforeSnap; i++ {
			s.Require().Equal(processedBeforeSnap[i], db.IsEventProcessed(i), "IsEventProcessed(%d) mismatch after revert", i)
		}

		// A subsequent deposit after revert must be applied exactly once (no double-counting).
		s.nativeDepositInPrecompileFlow(db, sender, contract, postRevertDeposit)
		s.Require().Equal(uint64(outerDeposit+postRevertDeposit), db.GetBalance(contract).Uint64())

		// EIP-7708 burn log must reflect only outerDeposit + postRevertDeposit (excluding reverted innerDeposit).
		s.assertBurnLog(db, contract, uint64(outerDeposit+postRevertDeposit))

		// Only outerDeposit + postRevertDeposit must be burned on final Commit.
		s.Require().NoError(db.Commit())

		ctx := s.Network.GetContext()
		ek := s.Network.App.GetEVMKeeper()
		s.Require().Nil(ek.GetAccount(ctx, contract))
		s.Require().True(ek.GetBalance(ctx, contract).IsZero())

		supplyAfter, gap := s.supplyGap()
		s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)
		s.Require().Equal(supplyBefore.Sub(math.NewInt(outerDeposit+postRevertDeposit)).String(), supplyAfter.String())
	})

	s.Run("reverted constructor selfdestruct on pre-funded address preserves account", func() {
		s.SetupTest()
		sender := s.Keyring.GetAddr(0)
		ctx := s.Network.GetContext()
		bk := s.Network.App.GetBankKeeper()

		prefund := int64(250_000)
		target := crypto.CreateAddress(sender, s.StateDB().GetNonce(sender))
		s.Require().NoError(bk.SendCoins(
			ctx,
			sdk.AccAddress(sender.Bytes()),
			sdk.AccAddress(target.Bytes()),
			sdk.NewCoins(sdk.NewCoin(types.GetEVMCoinExtendedDenom(), math.NewInt(prefund))),
		))

		supplyBefore, gap := s.supplyGap()
		s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)

		db := s.StateDB()
		machine := s.newSupplyTestEVM(db)

		rev := db.Snapshot()
		_, contract, _, err := machine.Create(sender, []byte{0x30, 0xff}, 1_000_000, uint256.NewInt(50_000))
		s.Require().NoError(err)
		s.Require().Equal(target, contract)

		// Flush inside reverted frame, then revert.
		cacheCtx, err := db.GetCacheContext()
		s.Require().NoError(err)
		msSnap := db.MultiStoreSnapshot()
		s.Require().NoError(db.AddPrecompileFn(msSnap))
		s.Require().NoError(db.FlushToCacheCtx())
		s.Require().Nil(s.Network.App.GetAccountKeeper().GetAccount(cacheCtx, sdk.AccAddress(target.Bytes())))

		db.RevertToSnapshot(rev)
		s.Require().NoError(db.Commit())

		ctx = s.Network.GetContext()
		ek := s.Network.App.GetEVMKeeper()
		s.Require().NotNil(ek.GetAccount(ctx, target))
		s.Require().Equal(uint64(prefund), ek.GetBalance(ctx, target).Uint64())

		supplyAfter, gap := s.supplyGap()
		s.Require().True(gap.IsZero(), "supply/balances gap: %s", gap)
		s.Require().Equal(supplyBefore.String(), supplyAfter.String())
	})
}

// TestSelfDestructProtectionsPreserved checks that existing protections for
// EOAs, EIP-7702 delegated EOAs, module accounts, blocked precompiles, and
// staking positions are preserved even with same-tx constructor self-destruct
// support.
func (s *KeeperTestSuite) TestSelfDestructProtectionsPreserved() {
	s.Run("ordinary EOA cannot be self-destructed via StateDB", func() {
		s.SetupTest()
		eoa := s.Keyring.GetAddr(0)
		balBefore := s.Network.App.GetEVMKeeper().GetBalance(s.Network.GetContext(), eoa)

		db := s.StateDB()
		db.SelfDestruct(eoa)
		err := db.Commit()
		s.Require().Error(err)
		s.Require().ErrorContains(err, "only smart contracts can be self-destructed")

		ctx := s.Network.GetContext()
		s.Require().NotNil(s.Network.App.GetEVMKeeper().GetAccount(ctx, eoa))
		s.Require().Equal(balBefore, s.Network.App.GetEVMKeeper().GetBalance(ctx, eoa))
	})

	s.Run("EIP-7702 delegated EOA cannot be self-destructed", func() {
		s.SetupTest()
		eoa := s.Keyring.GetAddr(0)
		target := utiltx.GenerateAddress()
		delegationCode := ethtypes.AddressToDelegation(target)

		// Persist delegation code on EOA.
		db := s.StateDB()
		db.SetCode(eoa, delegationCode, tracing.CodeChangeAuthorization)
		s.Require().NoError(db.Commit())

		// Attempting to self-destruct the delegated EOA (even if marked newContract) must fail.
		db = s.StateDB()
		db.CreateContract(eoa)
		db.SelfDestruct(eoa)
		err := db.Commit()
		s.Require().Error(err)
		s.Require().ErrorContains(err, "only smart contracts can be self-destructed")

		ctx := s.Network.GetContext()
		ek := s.Network.App.GetEVMKeeper()
		s.Require().NotNil(ek.GetAccount(ctx, eoa))
		s.Require().Equal(delegationCode, ek.GetCode(ctx, ek.GetCodeHash(ctx, eoa)))
	})

	s.Run("active EOA with recorded public key cannot be deleted via DeleteNewContract", func() {
		s.SetupTest()
		eoa := s.Keyring.GetAddr(0)
		ctx := s.Network.GetContext()
		ak := s.Network.App.GetAccountKeeper()
		acct := ak.GetAccount(ctx, sdk.AccAddress(eoa.Bytes()))
		s.Require().NotNil(acct)
		s.Require().NoError(acct.SetPubKey(s.Keyring.GetPrivKey(0).PubKey()))
		ak.SetAccount(ctx, acct)
		balBefore := s.Network.App.GetEVMKeeper().GetBalance(ctx, eoa)

		err := s.Network.App.GetEVMKeeper().DeleteNewContract(ctx, eoa)
		s.Require().Error(err)
		s.Require().ErrorContains(err, "only smart contracts can be self-destructed")
		s.Require().NotNil(ak.GetAccount(ctx, sdk.AccAddress(eoa.Bytes())))
		s.Require().Equal(balBefore, s.Network.App.GetEVMKeeper().GetBalance(ctx, eoa))
	})

	s.Run("materialized and unmaterialized module accounts cannot be self-destructed", func() {
		s.SetupTest()
		bondedPool := common.BytesToAddress(authtypes.NewModuleAddress(stakingtypes.BondedPoolName).Bytes())
		feemarketMod := common.BytesToAddress(authtypes.NewModuleAddress(feemarkettypes.ModuleName).Bytes())

		for _, modAddr := range []common.Address{bondedPool, feemarketMod} {
			db := s.StateDB()
			if !db.Exist(modAddr) {
				db.CreateAccount(modAddr)
			}
			db.CreateContract(modAddr)
			db.SelfDestruct(modAddr)
			err := db.Commit()
			s.Require().Error(err)
			s.Require().ErrorContains(err, "is not allowed to be self-destructed")
		}

		ctx := s.Network.GetContext()
		s.Require().NotNil(s.Network.App.GetAccountKeeper().GetAccount(ctx, authtypes.NewModuleAddress(stakingtypes.BondedPoolName)))
		s.Require().Nil(s.Network.App.GetAccountKeeper().GetAccount(ctx, authtypes.NewModuleAddress(feemarkettypes.ModuleName)))
	})

	s.Run("same-tx EIP-7702 delegated EOA cannot be self-destructed", func() {
		s.SetupTest()
		eoa := s.Keyring.GetAddr(0)
		target := utiltx.GenerateAddress()
		delegationCode := ethtypes.AddressToDelegation(target)

		db := s.StateDB()
		db.SetCode(eoa, delegationCode, tracing.CodeChangeAuthorization)
		db.CreateContract(eoa)
		db.SelfDestruct(eoa)
		err := db.Commit()
		s.Require().Error(err)
		s.Require().ErrorContains(err, "only smart contracts can be self-destructed")

		ctx := s.Network.GetContext()
		ek := s.Network.App.GetEVMKeeper()
		s.Require().NotNil(ek.GetAccount(ctx, eoa))
		s.Require().Empty(ek.GetCode(ctx, ek.GetCodeHash(ctx, eoa)))
	})

	s.Run("blocked precompile address cannot be self-destructed", func() {
		s.SetupTest()
		precompileAddr := common.HexToAddress(types.Bech32PrecompileAddress)
		cosmosAddr := sdk.AccAddress(precompileAddr.Bytes())

		// Unmaterialized precompile address.
		db := s.StateDB()
		db.CreateAccount(precompileAddr)
		db.CreateContract(precompileAddr)
		db.SelfDestruct(precompileAddr)
		err := db.Commit()
		s.Require().Error(err)
		s.Require().ErrorContains(err, "is not allowed to be self-destructed")
		s.Require().Nil(s.Network.App.GetAccountKeeper().GetAccount(s.Network.GetContext(), cosmosAddr))

		// Materialized precompile address.
		ctx := s.Network.GetContext()
		acc := s.Network.App.GetAccountKeeper().NewAccountWithAddress(ctx, cosmosAddr)
		s.Network.App.GetAccountKeeper().SetAccount(ctx, acc)
		db = s.StateDB()
		db.CreateContract(precompileAddr)
		db.SelfDestruct(precompileAddr)
		err = db.Commit()
		s.Require().Error(err)
		s.Require().ErrorContains(err, "is not allowed to be self-destructed")
		s.Require().NotNil(s.Network.App.GetAccountKeeper().GetAccount(s.Network.GetContext(), cosmosAddr))
	})

	s.Run("same-tx constructor self-destruct with staking position is rejected", func() {
		s.SetupTest()
		sender := s.Keyring.GetAddr(0)
		ctx := s.Network.GetContext()

		// Prepare a contract address and give it a real delegation via x/staking.
		contract := crypto.CreateAddress(sender, s.StateDB().GetNonce(sender))
		contractAcc := sdk.AccAddress(contract.Bytes())
		stakeAmt := math.NewInt(1_000_000)
		s.Require().NoError(s.Network.App.GetBankKeeper().SendCoins(
			ctx,
			sdk.AccAddress(sender.Bytes()),
			contractAcc,
			sdk.NewCoins(sdk.NewCoin(s.Network.GetBaseDenom(), stakeAmt)),
		))
		vals, err := s.Network.App.GetStakingKeeper().GetAllValidators(ctx)
		s.Require().NoError(err)
		s.Require().NotEmpty(vals)
		_, err = s.Network.App.GetStakingKeeper().Delegate(ctx, contractAcc, stakeAmt, stakingtypes.Unbonded, vals[0], true)
		s.Require().NoError(err)

		db := s.StateDB()
		machine := s.newSupplyTestEVM(db)
		_, created, _, err := machine.Create(sender, []byte{0x30, 0xff}, 1_000_000, uint256.NewInt(0))
		s.Require().NoError(err)
		s.Require().Equal(contract, created)

		err = db.Commit()
		s.Require().Error(err)
		s.Require().ErrorContains(err, "staking positions")

		// Account and staking position must remain intact after failed atomic Commit.
		ctx = s.Network.GetContext()
		s.Require().NotNil(s.Network.App.GetAccountKeeper().GetAccount(ctx, contractAcc))
		dels, err := s.Network.App.GetStakingKeeper().GetAllDelegatorDelegations(ctx, contractAcc)
		s.Require().NoError(err)
		s.Require().NotEmpty(dels)
	})
}
