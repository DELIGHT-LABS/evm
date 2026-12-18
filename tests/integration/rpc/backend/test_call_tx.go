package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/stretchr/testify/mock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	rpcbackend "github.com/cosmos/evm/rpc/backend"
	"github.com/cosmos/evm/rpc/backend/mocks"
	rpctypes "github.com/cosmos/evm/rpc/types"
	"github.com/cosmos/evm/testutil/constants"
	"github.com/cosmos/evm/testutil/integration/evm/network"
	utiltx "github.com/cosmos/evm/testutil/tx"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	vmglobaltracer "github.com/cosmos/evm/x/vm/tracer/global"
	evmtypes "github.com/cosmos/evm/x/vm/types"

	"cosmossdk.io/math"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

func (s *TestSuite) TestResend() {
	txNonce := (hexutil.Uint64)(1)
	baseFee := math.NewInt(1)
	gasPrice := new(hexutil.Big)
	toAddr := utiltx.GenerateAddress()
	evmChainID := (*hexutil.Big)(s.backend.EvmChainID)
	height := int64(1)
	callArgs := evmtypes.TransactionArgs{
		From:                 nil,
		To:                   &toAddr,
		Gas:                  nil,
		GasPrice:             nil,
		MaxFeePerGas:         gasPrice,
		MaxPriorityFeePerGas: gasPrice,
		Value:                gasPrice,
		Nonce:                &txNonce,
		Input:                nil,
		Data:                 nil,
		AccessList:           nil,
		ChainID:              evmChainID,
	}

	testCases := []struct {
		name         string
		registerMock func()
		args         evmtypes.TransactionArgs
		gasPrice     *hexutil.Big
		gasLimit     *hexutil.Uint64
		expHash      common.Hash
		expPass      bool
	}{
		{
			"fail - Missing transaction nonce",
			func() {},
			evmtypes.TransactionArgs{
				Nonce: nil,
			},
			nil,
			nil,
			common.Hash{},
			false,
		},
		{
			"pass - Can't set Tx defaults BaseFee disabled",
			func() {
				var header metadata.MD
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				RegisterParams(QueryClient, &header, height)
				RegisterBlock(client, height, nil)
				RegisterBlockResults(client, 1)
				RegisterConsensusParams(client, height)
				RegisterValidatorAccount(QueryClient, sdk.AccAddress(utiltx.GenerateAddress().Bytes()))
				RegisterBaseFeeDisabled(QueryClient)
			},
			evmtypes.TransactionArgs{
				Nonce:   &txNonce,
				ChainID: callArgs.ChainID,
			},
			nil,
			nil,
			common.Hash{},
			true,
		},
		{
			"pass - Can't set Tx defaults",
			func() {
				var header metadata.MD
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				feeMarketClient := s.backend.QueryClient.FeeMarket.(*mocks.FeeMarketQueryClient)
				RegisterParams(QueryClient, &header, height)
				RegisterFeeMarketParams(feeMarketClient, 1)
				RegisterBlock(client, height, nil)
				RegisterBlockResults(client, 1)
				RegisterConsensusParams(client, height)
				RegisterValidatorAccount(QueryClient, sdk.AccAddress(utiltx.GenerateAddress().Bytes()))
				RegisterBaseFee(QueryClient, baseFee)
			},
			evmtypes.TransactionArgs{
				Nonce: &txNonce,
			},
			nil,
			nil,
			common.Hash{},
			true,
		},
		{
			"pass - MaxFeePerGas is nil",
			func() {
				var header metadata.MD
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				RegisterParams(QueryClient, &header, height)
				RegisterBlock(client, height, nil)
				RegisterBlockResults(client, 1)
				RegisterConsensusParams(client, height)
				RegisterValidatorAccount(QueryClient, sdk.AccAddress(utiltx.GenerateAddress().Bytes()))
				RegisterBaseFeeDisabled(QueryClient)
			},
			evmtypes.TransactionArgs{
				Nonce:                &txNonce,
				MaxPriorityFeePerGas: nil,
				GasPrice:             nil,
				MaxFeePerGas:         nil,
			},
			nil,
			nil,
			common.Hash{},
			true,
		},
		{
			"fail - GasPrice and (MaxFeePerGas or MaxPriorityPerGas specified)",
			func() {},
			evmtypes.TransactionArgs{
				Nonce:                &txNonce,
				MaxPriorityFeePerGas: nil,
				GasPrice:             gasPrice,
				MaxFeePerGas:         gasPrice,
			},
			nil,
			nil,
			common.Hash{},
			false,
		},
		{
			"fail - Block error",
			func() {
				var header metadata.MD
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				RegisterParams(QueryClient, &header, height)
				RegisterBlockError(client, height)
			},
			evmtypes.TransactionArgs{
				Nonce: &txNonce,
			},
			nil,
			nil,
			common.Hash{},
			false,
		},
		{
			"pass - MaxFeePerGas is nil",
			func() {
				var header metadata.MD
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				RegisterParams(QueryClient, &header, height)
				RegisterBlock(client, height, nil)
				RegisterBlockResults(client, 1)
				RegisterConsensusParams(client, height)
				RegisterValidatorAccount(QueryClient, sdk.AccAddress(utiltx.GenerateAddress().Bytes()))
				RegisterBaseFee(QueryClient, baseFee)
			},
			evmtypes.TransactionArgs{
				Nonce:                &txNonce,
				GasPrice:             nil,
				MaxPriorityFeePerGas: gasPrice,
				MaxFeePerGas:         gasPrice,
				ChainID:              callArgs.ChainID,
			},
			nil,
			nil,
			common.Hash{},
			true,
		},
		{
			"pass - Chain Id is nil",
			func() {
				var header metadata.MD
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				RegisterParams(QueryClient, &header, height)
				RegisterBlock(client, height, nil)
				RegisterBlockResults(client, 1)
				RegisterConsensusParams(client, height)
				RegisterValidatorAccount(QueryClient, sdk.AccAddress(utiltx.GenerateAddress().Bytes()))
				RegisterBaseFee(QueryClient, baseFee)
			},
			evmtypes.TransactionArgs{
				Nonce:                &txNonce,
				MaxPriorityFeePerGas: gasPrice,
				ChainID:              nil,
			},
			nil,
			nil,
			common.Hash{},
			true,
		},
		{
			"fail - Pending transactions error",
			func() {
				var header metadata.MD
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				RegisterBlock(client, height, nil)
				RegisterHeader(client, &height, nil)
				RegisterBlockResults(client, 1)
				RegisterConsensusParams(client, height)
				RegisterBaseFee(QueryClient, baseFee)
				RegisterEstimateGas(QueryClient, callArgs)
				RegisterParams(QueryClient, &header, height)
				RegisterValidatorAccount(QueryClient, sdk.AccAddress(utiltx.GenerateAddress().Bytes()))
				RegisterUnconfirmedTxsError(client, nil)
			},
			evmtypes.TransactionArgs{
				Nonce:                &txNonce,
				To:                   &toAddr,
				MaxFeePerGas:         gasPrice,
				MaxPriorityFeePerGas: gasPrice,
				Value:                gasPrice,
				Gas:                  nil,
				ChainID:              callArgs.ChainID,
			},
			gasPrice,
			nil,
			common.Hash{},
			false,
		},
		{
			"fail - Not Ethereum txs",
			func() {
				var header metadata.MD
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				RegisterBlock(client, height, nil)
				RegisterHeader(client, &height, nil)
				RegisterBlockResults(client, 1)
				RegisterConsensusParams(client, height)
				RegisterBaseFee(QueryClient, baseFee)
				RegisterEstimateGas(QueryClient, callArgs)
				RegisterParams(QueryClient, &header, height)
				RegisterValidatorAccount(QueryClient, sdk.AccAddress(utiltx.GenerateAddress().Bytes()))
				RegisterUnconfirmedTxsEmpty(client, nil)
			},
			evmtypes.TransactionArgs{
				Nonce:                &txNonce,
				To:                   &toAddr,
				MaxFeePerGas:         gasPrice,
				MaxPriorityFeePerGas: gasPrice,
				Value:                gasPrice,
				Gas:                  nil,
				ChainID:              callArgs.ChainID,
			},
			gasPrice,
			nil,
			common.Hash{},
			false,
		},
	}

	for _, tc := range testCases {
		s.Run(fmt.Sprintf("case %s", tc.name), func() {
			s.SetupTest() // reset test and queries
			tc.registerMock()

			hash, err := s.backend.Resend(s.Ctx(), tc.args, tc.gasPrice, tc.gasLimit)

			if tc.expPass {
				s.Require().Equal(tc.expHash, hash)
			} else {
				s.Require().Error(err)
			}
		})
	}
}

func (s *TestSuite) TestSendRawTransaction() {
	ethTx, _ := s.buildEthereumTx()

	emptyEvmChainIDTx := s.buildEthereumTxWithChainID(nil)
	invalidChainID := big.NewInt(1)
	// Sign the ethTx
	ethSigner := ethtypes.LatestSigner(s.backend.ChainConfig())
	err := ethTx.Sign(ethSigner, s.signer)
	s.Require().NoError(err)

	rlpEncodedBz, err := ethTx.AsTransaction().MarshalBinary()
	s.Require().NoError(err)
	evmDenom := evmtypes.GetEVMCoinDenom()

	testCases := []struct {
		name         string
		registerMock func()
		rawTx        func() []byte
		expHash      common.Hash
		expError     string
		expPass      bool
	}{
		{
			name:         "fail - empty bytes",
			registerMock: func() {},
			rawTx:        func() []byte { return []byte{} },
			expHash:      common.Hash{},
			expError:     "",
		},
		{
			name: "fail - invalid chain-id",
			registerMock: func() {
				s.backend.AllowUnprotectedTxs = false
			},
			rawTx: func() []byte {
				from, priv := utiltx.NewAddrKey()
				signer := utiltx.NewSigner(priv)
				invalidEvmChainIDTx := s.buildEthereumTxWithChainID(invalidChainID)
				invalidEvmChainIDTx.From = from.Bytes()
				err := invalidEvmChainIDTx.Sign(ethtypes.LatestSignerForChainID(invalidChainID), signer)
				s.Require().NoError(err)
				bytes, _ := rlp.EncodeToBytes(invalidEvmChainIDTx.AsTransaction())
				return bytes
			},
			expHash:  common.Hash{},
			expError: fmt.Sprintf("chainId does not match node's (have=%v, want=%v)", invalidChainID, constants.ExampleChainID.EVMChainID),
		},
		{
			name: "fail - unprotected tx",
			registerMock: func() {
				s.backend.AllowUnprotectedTxs = false
			},
			rawTx: func() []byte {
				bytes, _ := rlp.EncodeToBytes(emptyEvmChainIDTx.AsTransaction())
				return bytes
			},
			expHash:  common.Hash{},
			expError: errors.New("only replay-protected (EIP-155) transactions allowed over RPC").Error(),
		},
		{
			name: "fail - queue is full",
			registerMock: func() {
				cosmosTx, _ := ethTx.BuildTx(s.backend.ClientCtx.TxConfig.NewTxBuilder(), evmDenom)

				s.backend.AllowUnprotectedTxs = true
				RegisterMempoolInsert(s.T(), s.Mempool(), cosmosTx, errors.New("queue is full"))
			},
			rawTx: func() []byte {
				bytes, _ := rlp.EncodeToBytes(ethTx.AsTransaction())
				return bytes
			},
			expHash:  ethTx.Hash(),
			expError: "queue is full",
		},
		{
			name: "pass - Gets the correct transaction hash of the eth transaction",
			registerMock: func() {
				cosmosTx, _ := ethTx.BuildTx(s.backend.ClientCtx.TxConfig.NewTxBuilder(), evmDenom)
				s.backend.AllowUnprotectedTxs = true

				RegisterMempoolInsert(s.T(), s.Mempool(), cosmosTx, nil)
			},
			rawTx:   func() []byte { return rlpEncodedBz },
			expHash: ethTx.Hash(),
			expPass: true,
		},
		{
			name: "fail - no EVM mempool",
			registerMock: func() {
				s.backend.AllowUnprotectedTxs = true
				s.backend.Mempool = rpcbackend.NoOpMempool{}
			},
			rawTx:    func() []byte { return rlpEncodedBz },
			expHash:  common.Hash{},
			expError: rpctypes.ErrMempoolDisabled.Error(),
		},
	}

	for _, tc := range testCases {
		s.Run(fmt.Sprintf("case %s", tc.name), func() {
			s.SetupTest() // reset test and queries
			tc.registerMock()

			hash, err := s.backend.SendRawTransaction(s.Ctx(), tc.rawTx())

			if tc.expPass {
				s.Require().Equal(tc.expHash, hash)
			} else {
				s.Require().ErrorContains(err, tc.expError)
			}
		})
	}
}

func (s *TestSuite) TestDoCall() {
	_, bz := s.buildEthereumTx()
	gasPrice := (*hexutil.Big)(big.NewInt(1))
	toAddr := utiltx.GenerateAddress()
	evmChainID := (*hexutil.Big)(s.backend.EvmChainID)
	callArgs := evmtypes.TransactionArgs{
		From:                 nil,
		To:                   &toAddr,
		Gas:                  nil,
		GasPrice:             nil,
		MaxFeePerGas:         gasPrice,
		MaxPriorityFeePerGas: gasPrice,
		Value:                gasPrice,
		Input:                nil,
		Data:                 nil,
		AccessList:           nil,
		ChainID:              evmChainID,
	}
	argsBz, err := json.Marshal(callArgs)
	s.Require().NoError(err)

	overrides := json.RawMessage(`{
        "` + toAddr.Hex() + `": {
            "balance": "0x1000000000000000000",
            "nonce": "0x1",
            "code": "0x608060405234801561001057600080fd5b50600436106100365760003560e01c8063c6888fa11461003b578063c8e7ca2e14610057575b600080fd5b610055600480360381019061005091906100a3565b610075565b005b61005f61007f565b60405161006c91906100e1565b60405180910390f35b8060008190555050565b60008054905090565b600080fd5b6000819050919050565b61009d8161008a565b81146100a857600080fd5b50565b6000813590506100ba81610094565b92915050565b6000602082840312156100d6576100d5610085565b5b60006100e4848285016100ab565b91505092915050565b6100f68161008a565b82525050565b600060208201905061011160008301846100ed565b9291505056fea2646970667358221220c7d2d7c0b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b264736f6c634300080a0033",
            "storage": {
                "0x0000000000000000000000000000000000000000000000000000000000000000": "0x123"
            }
        }
    }`)
	invalidOverrides := json.RawMessage(`{"invalid": json}`)
	emptyOverrides := json.RawMessage(`{}`)
	testCases := []struct {
		name         string
		registerMock func()
		blockNum     rpctypes.BlockNumber
		callArgs     evmtypes.TransactionArgs
		overrides    *json.RawMessage
		expEthTx     *evmtypes.MsgEthereumTxResponse
		expPass      bool
	}{
		{
			"fail - Invalid request",
			func() {
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				height := int64(1)
				RegisterHeader(client, &height, bz)
				RegisterEthCallError(QueryClient, &evmtypes.EthCallRequest{Args: argsBz, ChainId: s.backend.EvmChainID.Int64()})
			},
			rpctypes.BlockNumber(1),
			callArgs,
			nil,
			&evmtypes.MsgEthereumTxResponse{},
			false,
		},
		{
			"pass - Returned transaction response",
			func() {
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				height := int64(1)
				RegisterHeader(client, &height, bz)
				RegisterEthCall(QueryClient, &evmtypes.EthCallRequest{Args: argsBz, ChainId: s.backend.EvmChainID.Int64()})
			},
			rpctypes.BlockNumber(1),
			callArgs,
			nil,
			&evmtypes.MsgEthereumTxResponse{},
			true,
		},
		{
			"pass - With state overrides",
			func() {
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				height := int64(1)
				RegisterHeader(client, &height, bz)
				expected := &evmtypes.EthCallRequest{
					Args:      argsBz,
					ChainId:   s.backend.EvmChainID.Int64(),
					Overrides: overrides,
				}
				RegisterEthCall(QueryClient, expected)
			},
			rpctypes.BlockNumber(1),
			callArgs,
			&overrides,
			&evmtypes.MsgEthereumTxResponse{},
			true,
		},
		{
			"fail - Invalid state overrides JSON",
			func() {
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				height := int64(1)
				RegisterHeader(client, &height, bz)
				expected := &evmtypes.EthCallRequest{
					Args:      argsBz,
					ChainId:   s.backend.EvmChainID.Int64(),
					Overrides: invalidOverrides,
				}
				RegisterEthCallError(QueryClient, expected)
			},
			rpctypes.BlockNumber(1),
			callArgs,
			&invalidOverrides,
			&evmtypes.MsgEthereumTxResponse{},
			false,
		},
		{
			"pass - Empty state overrides",
			func() {
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				height := int64(1)
				RegisterHeader(client, &height, bz)
				expected := &evmtypes.EthCallRequest{
					Args:      argsBz,
					ChainId:   s.backend.EvmChainID.Int64(),
					Overrides: emptyOverrides,
				}
				RegisterEthCall(QueryClient, expected)
			},
			rpctypes.BlockNumber(1),
			callArgs,
			&emptyOverrides,
			&evmtypes.MsgEthereumTxResponse{},
			true,
		},
	}

	for _, tc := range testCases {
		s.Run(fmt.Sprintf("case %s", tc.name), func() {
			s.SetupTest() // reset test and queries
			tc.registerMock()

			msgEthTx, err := s.backend.DoCall(s.Ctx(), tc.callArgs, tc.blockNum, tc.overrides)

			if tc.expPass {
				s.Require().NoError(err)
				s.Require().Equal(tc.expEthTx, msgEthTx)
			} else {
				s.Require().Error(err)
			}
		})
	}
}

func (s *TestSuite) TestDoCallUsesConfiguredGasCapInCollector() {
	// Setup: Connect the configured RPC backend to the app's EVM query handler.
	nw := network.New(s.create, s.options...)
	queryCtx := nw.GetQueryContext()
	const gasCap = uint64(50_000)
	rpcConfig := &s.backend.Cfg.JSONRPC
	previousCap := rpcConfig.GasCap
	rpcConfig.GasCap = gasCap
	k := nw.CoreApp().GetEVMKeeper()
	height := queryCtx.BlockHeight()
	header := RegisterHeader(s.backend.ClientCtx.Client.(*mocks.Client), &height, nil)
	header.Header.ProposerAddress = queryCtx.BlockHeader().ProposerAddress

	existingFactories := k.GlobalTracerFactories()
	var collector vmglobaltracer.Collector
	testFactory := func(ctx sdk.Context, execution vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
		s.Require().Equal(gasCap, execution.Message.GasLimit)
		if len(existingFactories) == 0 {
			ctx, tracer := vmglobaltracer.TxTraceFactory(ctx, execution)
			collector = tracer.(vmglobaltracer.Collector)
			return ctx, tracer
		}
		// Downstream apps (such as Maroo) register their own journal and
		// post-tx hooks. Keep their factories intact and observe via plain
		// hooks so the manager does not reject a second Journal.
		_, tracer := vmglobaltracer.TxTraceFactory(ctx, execution)
		collector = tracer.(vmglobaltracer.Collector)
		hooks := *collector.Hooks()
		origStart := hooks.OnTxStart
		hooks.OnTxStart = func(vmCtx *tracing.VMContext, tx *ethtypes.Transaction, from common.Address) {
			if vmCtx != nil && vmCtx.StateDB != nil {
				collector.SetCodeReader(vmCtx.StateDB.GetCode)
			}
			if origStart != nil {
				origStart(vmCtx, tx, from)
			}
		}
		return ctx, vmtracer.FromHooks(&hooks)
	}
	factories := append(append([]vmtracer.GlobalFactory(nil), existingFactories...), testFactory)
	k.SetGlobalTracerFactories(factories...)
	queryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
	queryClient.EXPECT().EthCall(mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, req *evmtypes.EthCallRequest, opts ...grpc.CallOption) (*evmtypes.MsgEthereumTxResponse, error) {
			s.Require().Equal(gasCap, req.GasCap)
			return nw.GetEvmClient().EthCall(queryCtx, req, opts...)
		}).Once()

	to := common.HexToAddress("0xeeef")
	requestedGas := hexutil.Uint64(2 * gasCap)

	// Cleanup: Restore the backend gas cap and original tracer factories.
	s.T().Cleanup(func() {
		rpcConfig.GasCap = previousCap
		k.SetGlobalTracerFactories(existingFactories...)
	})

	// Test: Submit an eth_call that asks for more gas than the configured cap.
	res, err := s.backend.DoCall(s.Ctx(), evmtypes.TransactionArgs{To: &to, Gas: &requestedGas}, rpctypes.BlockNumber(height), nil)

	// Assert: The call succeeds with the capped gas and a complete root trace.
	s.Require().NoError(err)
	s.Require().False(res.Failed())
	s.Require().NotNil(collector)
	s.Require().NoError(collector.Error())
	trace := collector.Observations()
	s.Require().Len(trace, 2)
	s.Require().Equal(vmtracer.CallEnter, trace[0].Kind)
	s.Require().Equal(gasCap-params.TxGas, trace[0].Gas)
	s.Require().Equal(vmtracer.CallExit, trace[1].Kind)
	s.Require().True(trace[1].Status.Success)
}

func (s *TestSuite) TestGasPrice() {
	defaultGasPrice := (*hexutil.Big)(big.NewInt(1))
	height := int64(1)
	testCases := []struct {
		name         string
		registerMock func()
		expGas       *hexutil.Big
		expPass      bool
	}{
		{
			"pass - get the default gas price",
			func() {
				var header metadata.MD
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				feeMarketClient := s.backend.QueryClient.FeeMarket.(*mocks.FeeMarketQueryClient)
				RegisterFeeMarketParams(feeMarketClient, 1)
				RegisterParams(QueryClient, &header, height)
				RegisterGlobalMinGasPrice(QueryClient, 1)
				RegisterBlock(client, height, nil)
				RegisterBlockResults(client, 1)
				RegisterConsensusParams(client, height)
				RegisterValidatorAccount(QueryClient, sdk.AccAddress(utiltx.GenerateAddress().Bytes()))
				RegisterBaseFee(QueryClient, math.NewInt(1))
			},
			defaultGasPrice,
			true,
		},
		{
			"fail - can't get gasFee, FeeMarketParams error",
			func() {
				var header metadata.MD
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				feeMarketClient := s.backend.QueryClient.FeeMarket.(*mocks.FeeMarketQueryClient)
				RegisterFeeMarketParamsError(feeMarketClient, 1)
				RegisterParams(QueryClient, &header, height)
				RegisterBlock(client, height, nil)
				RegisterBlockResults(client, 1)
				RegisterConsensusParams(client, height)
				RegisterValidatorAccount(QueryClient, sdk.AccAddress(utiltx.GenerateAddress().Bytes()))
				RegisterBaseFee(QueryClient, math.NewInt(1))
			},
			defaultGasPrice,
			false,
		},
	}

	for _, tc := range testCases {
		s.Run(fmt.Sprintf("case %s", tc.name), func() {
			s.SetupTest() // reset test and queries
			tc.registerMock()

			gasPrice, err := s.backend.GasPrice(s.Ctx())
			if tc.expPass {
				s.Require().Equal(tc.expGas, gasPrice)
			} else {
				s.Require().Error(err)
			}
		})
	}
}

func (s *TestSuite) TestEstimateGas() {
	gasPrice := (*hexutil.Big)(big.NewInt(1))
	toAddr := utiltx.GenerateAddress()
	evmChainID := (*hexutil.Big)(s.backend.EvmChainID)
	callArgs := evmtypes.TransactionArgs{
		From:                 nil,
		To:                   &toAddr,
		Gas:                  nil,
		GasPrice:             nil,
		MaxFeePerGas:         gasPrice,
		MaxPriorityFeePerGas: gasPrice,
		Value:                gasPrice,
		Input:                nil,
		Data:                 nil,
		AccessList:           nil,
		ChainID:              evmChainID,
	}
	argsBz, err := json.Marshal(callArgs)
	s.Require().NoError(err)

	overrides := json.RawMessage(`{
        "` + toAddr.Hex() + `": {
            "balance": "0x0"
        }
    }`)
	invalidOverrides := json.RawMessage(`{"invalid": json}`)
	emptyOverrides := json.RawMessage(`{}`)

	testCases := []struct {
		name         string
		registerMock func()
		callArgs     evmtypes.TransactionArgs
		overrides    *json.RawMessage
		expGas       hexutil.Uint64
		expPass      bool
	}{
		{
			"fail - Invalid request",
			func() {
				_, bz := s.buildEthereumTx()
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				height := int64(1)
				RegisterHeader(client, &height, bz)
				RegisterEstimateGasError(QueryClient, &evmtypes.EthCallRequest{Args: argsBz, ChainId: s.backend.EvmChainID.Int64()})
			},
			callArgs,
			nil,
			0,
			false,
		},
		{
			"pass - Returned gas estimate",
			func() {
				_, bz := s.buildEthereumTx()
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				height := int64(1)
				RegisterHeader(client, &height, bz)
				RegisterEstimateGas(QueryClient, callArgs)
			},
			callArgs,
			nil,
			21000,
			true,
		},
		{
			"pass - With state overrides",
			func() {
				_, bz := s.buildEthereumTx()
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				height := int64(1)
				RegisterHeader(client, &height, bz)
				expected := &evmtypes.EthCallRequest{
					Args:      argsBz,
					ChainId:   s.backend.EvmChainID.Int64(),
					Overrides: overrides,
				}
				RegisterEstimateGasWithOverrides(QueryClient, expected)
			},
			callArgs,
			&overrides,
			21000,
			true,
		},
		{
			"fail - Invalid state overrides JSON",
			func() {
				_, bz := s.buildEthereumTx()
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				height := int64(1)
				RegisterHeader(client, &height, bz)
				expected := &evmtypes.EthCallRequest{
					Args:      argsBz,
					ChainId:   s.backend.EvmChainID.Int64(),
					Overrides: invalidOverrides,
				}
				RegisterEstimateGasError(QueryClient, expected)
			},
			callArgs,
			&invalidOverrides,
			0,
			false,
		},
		{
			"pass - Empty state overrides",
			func() {
				_, bz := s.buildEthereumTx()
				client := s.backend.ClientCtx.Client.(*mocks.Client)
				QueryClient := s.backend.QueryClient.QueryClient.(*mocks.EVMQueryClient)
				height := int64(1)
				RegisterHeader(client, &height, bz)
				expected := &evmtypes.EthCallRequest{
					Args:      argsBz,
					ChainId:   s.backend.EvmChainID.Int64(),
					Overrides: emptyOverrides,
				}
				RegisterEstimateGasWithOverrides(QueryClient, expected)
			},
			callArgs,
			&emptyOverrides,
			21000,
			true,
		},
	}

	for _, tc := range testCases {
		s.Run(fmt.Sprintf("case %s", tc.name), func() {
			s.SetupTest() // reset test and queries
			tc.registerMock()

			blockNum := rpctypes.BlockNumber(1)
			blockNrOrHash := rpctypes.BlockNumberOrHash{BlockNumber: &blockNum}
			gas, err := s.backend.EstimateGas(s.Ctx(), tc.callArgs, &blockNrOrHash, tc.overrides)

			if tc.expPass {
				s.Require().NoError(err)
				s.Require().Equal(tc.expGas, gas)
			} else {
				s.Require().Error(err)
			}
		})
	}
}
