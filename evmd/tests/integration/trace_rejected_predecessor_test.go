package integration

import (
	"encoding/json"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	cmtrpctypes "github.com/cometbft/cometbft/rpc/core/types"
	cmttypes "github.com/cometbft/cometbft/types"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/evm/indexer"
	"github.com/cosmos/evm/rpc/backend"
	"github.com/cosmos/evm/rpc/backend/mocks"
	"github.com/cosmos/evm/rpc/namespaces/ethereum/debug"
	rpctypes "github.com/cosmos/evm/rpc/types"
	"github.com/cosmos/evm/testutil/integration/evm/network"
	"github.com/cosmos/evm/utils"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/server"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

type rejectTracePredecessorHook struct {
	hash common.Hash
	err  *error
}

func (h rejectTracePredecessorHook) PostTxProcessing(_ sdk.Context, _ common.Address, _ core.Message, receipt *ethtypes.Receipt) error {
	if receipt.TxHash == h.hash {
		return *h.err
	}
	return nil
}

func (h rejectTracePredecessorHook) EstimatePostTxProcessing(ctx sdk.Context, sender common.Address, msg core.Message, receipt *ethtypes.Receipt) error {
	return h.PostTxProcessing(ctx, sender, msg, receipt)
}

func TestTraceTransactionSkipsRejectedPredecessor(t *testing.T) {
	assertHistoricalTraceReplay(t, errors.New("predecessor rejected by post-tx hook"), nil, false)
}

func TestHistoricalTraceReplayState(t *testing.T) {
	t.Run("included policy revert", func(t *testing.T) {
		assertHistoricalTraceReplay(t, traceDenial{}, nil, false)
	})
	t.Run("included predecessor fails replay", func(t *testing.T) {
		assertHistoricalTraceReplay(t, nil, errors.New("predecessor state unavailable during replay"), false)
	})
	t.Run("only predecessor tracer result fails", func(t *testing.T) {
		assertHistoricalTraceReplay(t, nil, nil, true)
	})
}

func assertHistoricalTraceReplay(t *testing.T, deliveryError, replayError error, failResult bool) {
	t.Helper()
	ctx := t.Context()
	firstKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	secondKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	nw := network.NewUnitTestNetwork(createNetworkApp, network.WithPreFundedAccounts(
		sdk.AccAddress(crypto.PubkeyToAddress(firstKey.PublicKey).Bytes()),
		sdk.AccAddress(crypto.PubkeyToAddress(secondKey.PublicKey).Bytes()),
	))
	keeper := nw.App.GetEVMKeeper()
	encoding := nw.GetEncodingConfig()
	txConfig := encoding.TxConfig
	signer := ethtypes.LatestSignerForChainID(nw.GetEIP155ChainID())
	to := crypto.CreateAddress(crypto.PubkeyToAddress(secondKey.PublicKey), 0)
	// Deploy a contract that returns its own balance. A sends it 42; B reads
	// the balance without changing it, so B returns either 7 or 49.
	price := big.NewInt(1_000_000_000)
	deploy, err := ethtypes.SignNewTx(secondKey, signer, &ethtypes.LegacyTx{
		Gas: 200000, GasPrice: price, Value: big.NewInt(7),
		Data: common.FromHex("0x6009600c60003960096000f34760005260206000f3"),
	})
	require.NoError(t, err)
	first, err := ethtypes.SignNewTx(firstKey, signer, &ethtypes.LegacyTx{
		To: &to, Gas: 100000, GasPrice: price, Value: big.NewInt(42), Data: []byte{1},
	})
	require.NoError(t, err)
	second, err := ethtypes.SignNewTx(secondKey, signer, &ethtypes.LegacyTx{
		Nonce: 1, To: &to, Gas: 100000, GasPrice: price,
	})
	require.NoError(t, err)
	hookError := deliveryError
	keeper.SetHooks(rejectTracePredecessorHook{hash: first.Hash(), err: &hookError})

	encode := func(ethTx *ethtypes.Transaction) []byte {
		var msg vmtypes.MsgEthereumTx
		require.NoError(t, msg.FromSignedEthereumTx(ethTx, signer))
		tx, err := msg.BuildTx(txConfig.NewTxBuilder(), nw.GetBaseDenom())
		require.NoError(t, err)
		encoded, err := txConfig.TxEncoder()(tx)
		require.NoError(t, err)
		return encoded
	}
	deployment, err := nw.NextBlockWithTxs(encode(deploy))
	require.NoError(t, err)
	require.Len(t, deployment.TxResults, 1)
	require.True(t, deployment.TxResults[0].IsOK(), deployment.TxResults[0].Log)
	txs := cmttypes.Txs{encode(first), encode(second)}
	finalized, err := nw.NextBlockWithTxs(txs[0], txs[1])
	require.NoError(t, err)
	require.Len(t, finalized.TxResults, 2)
	var denial traceDenial
	policyRevert := errors.As(deliveryError, &denial)
	excluded := deliveryError != nil && !policyRevert
	require.Equal(t, !excluded, finalized.TxResults[0].IsOK(), finalized.TxResults[0].Log)
	if excluded {
		require.Contains(t, finalized.TxResults[0].Log, deliveryError.Error())
	}
	require.True(t, finalized.TxResults[1].IsOK(), finalized.TxResults[1].Log)
	deliveredB, err := vmtypes.DecodeTxResponse(finalized.TxResults[1].Data)
	require.NoError(t, err)
	require.False(t, deliveredB.Failed())
	wantBalance := int64(49)
	if deliveryError != nil {
		wantBalance = 7
	}
	require.Equal(t, common.BigToHash(big.NewInt(wantBalance)).Bytes(), deliveredB.Ret)
	if replayError != nil {
		hookError = replayError
	}

	blockCtx := nw.GetContext()
	height := blockCtx.BlockHeight()
	block := &cmttypes.Block{
		Header:     cmttypes.Header{Height: height, Time: blockCtx.BlockTime(), ProposerAddress: blockCtx.BlockHeader().ProposerAddress},
		Data:       cmttypes.Data{Txs: txs},
		LastCommit: &cmttypes.Commit{Height: height - 1},
	}
	comet := mocks.NewClient(t)
	var validators []*cmttypes.Validator
	for i, v := range nw.GetValidators() {
		pk, err := v.ConsPubKey()
		require.NoError(t, err)
		key, err := cryptocodec.ToCmtPubKeyInterface(pk)
		require.NoError(t, err)
		validators = append(validators, cmttypes.NewValidator(key, blockCtx.VoteInfos()[i].Validator.Power))
		block.LastCommit.Signatures = append(block.LastCommit.Signatures, cmttypes.CommitSig{BlockIDFlag: cmttypes.BlockIDFlagCommit})
	}
	parent := height - 1
	comet.On("Validators", mock.Anything, &parent, mock.Anything, mock.Anything).Return(&cmtrpctypes.ResultValidators{BlockHeight: parent, Total: len(validators), Validators: validators}, nil)
	comet.On("Block", mock.Anything, &height).Return(&cmtrpctypes.ResultBlock{
		Block: block, BlockID: cmttypes.BlockID{Hash: blockCtx.HeaderHash()},
	}, nil)
	comet.On("BlockResults", mock.Anything, &height).Return(&cmtrpctypes.ResultBlockResults{Height: height, TxsResults: finalized.TxResults}, nil)

	clientCtx := client.Context{}.WithClient(comet).WithTxConfig(txConfig).WithCodec(encoding.Codec)
	serverCtx := server.NewDefaultContext()
	db := dbm.NewMemDB()
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	txIndexer := indexer.NewKVIndexer(db, serverCtx.Logger, clientCtx)
	require.NoError(t, txIndexer.IndexBlock(block, finalized.TxResults))
	queryCtx, err := nw.App.GetBaseApp().CreateQueryContext(height-1, false)
	require.NoError(t, err)
	query := baseapp.NewQueryServerTestHelper(queryCtx, encoding.InterfaceRegistry)
	vmtypes.RegisterQueryServer(query, keeper)
	b := &backend.Backend{
		ReplayApp:   nw.CoreApp().(backend.ReplayApp),
		ClientCtx:   clientCtx,
		RPCClient:   comet,
		QueryClient: &rpctypes.QueryClient{QueryClient: vmtypes.NewQueryClient(query)},
		Indexer:     txIndexer,
		Logger:      serverCtx.Logger,
		EvmChainID:  nw.GetEIP155ChainID(),
	}
	firstReceipt, err := b.GetTransactionReceipt(ctx, first.Hash())
	require.NoError(t, err)
	secondReceipt, err := b.GetTransactionReceipt(ctx, second.Hash())
	require.NoError(t, err)
	wantIndex := 1
	if excluded {
		require.Nil(t, firstReceipt)
		_, err := txIndexer.GetByTxHash(first.Hash())
		require.Error(t, err)
		wantIndex = 0
	} else {
		wantStatus := ethtypes.ReceiptStatusSuccessful
		if policyRevert {
			wantStatus = ethtypes.ReceiptStatusFailed
		}
		require.Equal(t, hexutil.Uint(wantStatus), firstReceipt["status"])
		require.Equal(t, hexutil.Uint64(0), firstReceipt["transactionIndex"])
	}
	require.Equal(t, hexutil.Uint64(wantIndex), secondReceipt["transactionIndex"])

	rpcServer := rpc.NewServer()
	t.Cleanup(rpcServer.Stop)
	require.NoError(t, rpcServer.RegisterName("debug", debug.NewAPI(serverCtx, b, false)))
	rpcClient := rpc.DialInProc(rpcServer)
	t.Cleanup(rpcClient.Close)

	blockHeight, err := utils.SafeUint64(height)
	require.NoError(t, err)
	config := map[string]string{
		"tracer": `{
			fault: function() {},
			result: function(ctx) {
				return { index: ctx.txIndex, output: toHex(ctx.output), error: ctx.error };
			}
		}`,
	}
	if failResult {
		config["tracer"] = `{
			fault: function() {},
			result: function(ctx) {
				if (toHex(ctx.input) === "0x01") { throw Error("result only failure"); }
				return { index: ctx.txIndex, output: toHex(ctx.output), error: ctx.error };
			}
		}`
	}
	var blockTrace []struct {
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	blockErr := rpcClient.Call(&blockTrace, "debug_traceBlockByNumber", hexutil.EncodeUint64(blockHeight), config)
	var txTrace json.RawMessage
	err = rpcClient.Call(&txTrace, "debug_traceTransaction", second.Hash(), config)
	if replayError != nil {
		require.ErrorContains(t, err, "delivery replay differs")
		require.ErrorContains(t, blockErr, "delivery replay differs")
		require.Empty(t, blockTrace)
		return
	}
	require.NoError(t, blockErr)
	require.Len(t, blockTrace, wantIndex+1)
	require.NoError(t, err)
	require.Empty(t, blockTrace[wantIndex].Error)
	require.JSONEq(t, string(txTrace), string(blockTrace[wantIndex].Result))
	var observed struct {
		Index  *int
		Output string
		Error  string
	}
	require.NoError(t, json.Unmarshal(txTrace, &observed))
	require.Empty(t, observed.Error)
	require.NotNil(t, observed.Index)
	require.Equal(t, wantIndex, *observed.Index)
	require.Equal(t, hexutil.Encode(deliveredB.Ret), observed.Output)
	if policyRevert {
		require.Empty(t, blockTrace[0].Error)
		require.JSONEq(t, `{"index":0,"output":"0xdead","error":"execution reverted"}`, string(blockTrace[0].Result))
	}
	if failResult {
		require.Contains(t, blockTrace[0].Error, "result only failure")
		require.Empty(t, blockTrace[0].Result)
		require.ErrorContains(t, rpcClient.Call(&txTrace, "debug_traceTransaction", first.Hash(), config), "result only failure")
	}
}
