package backend

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	abci "github.com/cometbft/cometbft/abci/types"
	tmrpctypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/cometbft/cometbft/types"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/evm/crypto/ethsecp256k1"
	"github.com/cosmos/evm/indexer"
	"github.com/cosmos/evm/rpc/backend/mocks"
	rpctypes "github.com/cosmos/evm/rpc/types"
	evmtypes "github.com/cosmos/evm/x/vm/types"

	"cosmossdk.io/log/v2"

	"github.com/cosmos/cosmos-sdk/crypto"
	errortypes "github.com/cosmos/cosmos-sdk/types/errors"
)

func (s *TestSuite) TestTraceTransaction() {
	msgEthereumTx, _ := s.buildEthereumTx()
	txHash := msgEthereumTx.AsTransaction().Hash()

	priv, _ := ethsecp256k1.GenerateKey()
	from := common.BytesToAddress(priv.PubKey().Address().Bytes())
	armor := crypto.EncryptArmorPrivKey(priv, "", "eth_secp256k1")
	_ = s.backend.ClientCtx.Keyring.ImportPrivKey("test_key", armor, "")

	ethSigner := ethtypes.LatestSigner(s.backend.ChainConfig())

	txEncoder := s.backend.ClientCtx.TxConfig.TxEncoder()

	msgEthereumTx.From = from.Bytes()
	_ = msgEthereumTx.Sign(ethSigner, s.signer)

	baseDenom := evmtypes.GetEVMCoinDenom()

	tx, _ := msgEthereumTx.BuildTx(s.backend.ClientCtx.TxConfig.NewTxBuilder(), baseDenom)
	txBz, _ := txEncoder(tx)

	testCases := []struct {
		name          string
		registerMock  func()
		block         *types.Block
		responseBlock []*abci.ExecTxResult
	}{
		{
			"fail - tx not found",
			func() {},
			&types.Block{Header: types.Header{Height: 1}, Data: types.Data{Txs: []types.Tx{}}},
			[]*abci.ExecTxResult{
				{
					Code: 0,
					Events: []abci.Event{
						{Type: evmtypes.EventTypeEthereumTx, Attributes: []abci.EventAttribute{
							{Key: "ethereumTxHash", Value: txHash.Hex()},
							{Key: "txIndex", Value: "0"},
							{Key: "amount", Value: "1000"},
							{Key: "txGasUsed", Value: "21000"},
							{Key: "txHash", Value: ""},
							{Key: "recipient", Value: "0x775b87ef5D82ca211811C1a02CE0fE0CA3a455d7"},
						}},
					},
				},
			},
		},
		{
			"fail - block not found",
			func() {
				// var header metadata.MD
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				RegisterBlockError(client, 1)
			},
			&types.Block{Header: types.Header{Height: 1}, Data: types.Data{Txs: []types.Tx{txBz}}},
			[]*abci.ExecTxResult{
				{
					Code: 0,
					Events: []abci.Event{
						{Type: evmtypes.EventTypeEthereumTx, Attributes: []abci.EventAttribute{
							{Key: "ethereumTxHash", Value: txHash.Hex()},
							{Key: "txIndex", Value: "0"},
							{Key: "amount", Value: "1000"},
							{Key: "txGasUsed", Value: "21000"},
							{Key: "txHash", Value: ""},
							{Key: "recipient", Value: "0x775b87ef5D82ca211811C1a02CE0fE0CA3a455d7"},
						}},
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		s.Run(fmt.Sprintf("case %s", tc.name), func() {
			s.SetupTest() // reset test and queries
			tc.registerMock()

			db := dbm.NewMemDB()
			s.backend.Indexer = indexer.NewKVIndexer(db, log.NewNopLogger(), s.backend.ClientCtx)

			err := s.backend.Indexer.IndexBlock(tc.block, tc.responseBlock)
			s.Require().NoError(err)
			_, err = s.backend.TraceTransaction(s.Ctx(), txHash, nil)
			s.Require().Error(err)
		})
	}
}

func (s *TestSuite) TestTraceCall() {
	msgEthTx, _ := s.buildEthereumTx()

	testCases := []struct {
		name          string
		registerMock  func()
		args          evmtypes.TransactionArgs
		blockNrOrHash rpctypes.BlockNumberOrHash
		config        *rpctypes.TraceCallConfig
		expResult     interface{}
		expPass       bool
	}{
		{
			"pass - trace call with block number",
			func() {
				var (
					QueryClient = s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
					client      = s.backend.ClientCtx.Client.(*mocks.Client)
					height      = int64(1)
				)
				RegisterHeader(client, &height, nil)
				RegisterTraceCall(QueryClient, msgEthTx)
			},
			evmtypes.TransactionArgs{
				From: &common.Address{0x1},
				To:   &common.Address{0x2},
			},
			rpctypes.BlockNumberOrHash{
				BlockNumber: func() *rpctypes.BlockNumber {
					bn := rpctypes.BlockNumber(1)
					return &bn
				}(),
			},
			&rpctypes.TraceCallConfig{},
			map[string]interface{}{"test": "trace_call"},
			true,
		},
		{
			"pass - trace call with block hash",
			func() {
				var (
					QueryClient = s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
					client      = s.backend.ClientCtx.Client.(*mocks.Client)
					height      = int64(1)
				)
				blockHash := common.Hash{} // Use zero hash to match RegisterHeaderByHash
				_ = RegisterHeaderByHash(client, blockHash, blockHash.Bytes())
				RegisterHeader(client, &height, nil)
				RegisterTraceCall(QueryClient, msgEthTx)
			},
			evmtypes.TransactionArgs{
				From: &common.Address{0x1},
				To:   &common.Address{0x2},
			},
			rpctypes.BlockNumberOrHash{
				BlockHash: func() *common.Hash {
					h := common.Hash{} // Use zero hash to match RegisterHeaderByHash
					return &h
				}(),
			},
			&rpctypes.TraceCallConfig{},
			map[string]interface{}{"test": "trace_call"},
			true,
		},
		{
			"pass - trace call with callTracer",
			func() {
				var (
					QueryClient = s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
					client      = s.backend.ClientCtx.Client.(*mocks.Client)
					height      = int64(1)
				)
				RegisterHeader(client, &height, nil)
				RegisterTraceCallWithTracer(QueryClient, msgEthTx, "callTracer")
			},
			evmtypes.TransactionArgs{
				From: &common.Address{0x1},
				To:   &common.Address{0x2},
			},
			rpctypes.BlockNumberOrHash{
				BlockNumber: func() *rpctypes.BlockNumber {
					bn := rpctypes.BlockNumber(1)
					return &bn
				}(),
			},
			&rpctypes.TraceCallConfig{
				TraceConfig: rpctypes.TraceConfig{
					TraceConfig: evmtypes.TraceConfig{
						Tracer: "callTracer",
					},
				},
			},
			map[string]interface{}{"type": "CALL"},
			true,
		},
		{
			"pass - trace call with state overrides",
			func() {
				var (
					QueryClient = s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
					client      = s.backend.ClientCtx.Client.(*mocks.Client)
					height      = int64(1)
				)
				RegisterHeader(client, &height, nil)
				RegisterTraceCallWithOverrides(QueryClient, []byte(`{"0x0000000000000000000000000000000000000002":{"code":"0x00"}}`))
			},
			evmtypes.TransactionArgs{
				From: &common.Address{0x1},
				To:   &common.Address{0x2},
			},
			rpctypes.BlockNumberOrHash{
				BlockNumber: func() *rpctypes.BlockNumber {
					bn := rpctypes.BlockNumber(1)
					return &bn
				}(),
			},
			&rpctypes.TraceCallConfig{
				StateOverrides: []byte(`{"0x0000000000000000000000000000000000000002":{"code":"0x00"}}`),
			},
			map[string]interface{}{"test": "trace_call"},
			true,
		},
		{
			"fail - invalid block number or hash",
			func() {},
			evmtypes.TransactionArgs{
				From: &common.Address{0x1},
				To:   &common.Address{0x2},
			},
			rpctypes.BlockNumberOrHash{
				BlockNumber: nil,
				BlockHash:   nil,
			},
			nil,
			nil,
			false,
		},
		{
			"fail - block not found",
			func() {
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				height := int64(1)
				RegisterHeaderError(client, &height)
			},
			evmtypes.TransactionArgs{
				From: &common.Address{0x1},
				To:   &common.Address{0x2},
			},
			rpctypes.BlockNumberOrHash{
				BlockNumber: func() *rpctypes.BlockNumber {
					bn := rpctypes.BlockNumber(1)
					return &bn
				}(),
			},
			nil,
			nil,
			false,
		},
		{
			"fail - query client error",
			func() {
				var (
					QueryClient = s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
					client      = s.backend.ClientCtx.Client.(*mocks.Client)
					height      = int64(1)
				)
				RegisterHeader(client, &height, nil)
				RegisterTraceCallError(QueryClient)
			},
			evmtypes.TransactionArgs{
				From: &common.Address{0x1},
				To:   &common.Address{0x2},
			},
			rpctypes.BlockNumberOrHash{
				BlockNumber: func() *rpctypes.BlockNumber {
					bn := rpctypes.BlockNumber(1)
					return &bn
				}(),
			},
			nil,
			nil,
			false,
		},
	}

	for _, tc := range testCases {
		s.Run(fmt.Sprintf("case %s", tc.name), func() {
			s.SetupTest() // reset test and queries
			tc.registerMock()

			result, err := s.backend.TraceCall(s.Ctx(), tc.args, tc.blockNrOrHash, tc.config)

			if tc.expPass {
				s.Require().NoError(err)
				s.Require().Equal(tc.expResult, result)
			} else {
				s.Require().Error(err)
			}
		})
	}
}

func (s *TestSuite) TestTraceBlock() {
	_, bz := s.buildEthereumTx()
	empty := &tmrpctypes.ResultBlock{Block: types.MakeBlock(1, nil, nil, nil)}
	results, err := s.backend.TraceBlock(s.Ctx(), 1, nil, empty)
	s.Require().NoError(err)
	s.Require().Equal([]*evmtypes.TxTraceResult{}, results)

	block := &tmrpctypes.ResultBlock{Block: types.MakeBlock(1, []types.Tx{bz}, nil, nil)}
	RegisterBlockResultsError(s.backend.ClientCtx.Client.(*mocks.Client), 1)
	_, err = s.backend.TraceBlock(s.Ctx(), 1, nil, block)
	s.Require().ErrorIs(err, errortypes.ErrInvalidRequest)
}
