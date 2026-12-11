package integration

import (
	"encoding/json"
	"fmt"
	"math/big"
	"math/rand"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmtrpc "github.com/cometbft/cometbft/rpc/core/types"
	cmttypes "github.com/cometbft/cometbft/types"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/evm/evmd"
	"github.com/cosmos/evm/indexer"
	"github.com/cosmos/evm/rpc/backend"
	"github.com/cosmos/evm/rpc/backend/mocks"
	rpctypes "github.com/cosmos/evm/rpc/types"
	"github.com/cosmos/evm/testutil/integration/evm/network"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	"cosmossdk.io/log/v2"

	"github.com/cosmos/cosmos-sdk/client"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
)

func TestHistoricalDeliveryRPC(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	payer := crypto.PubkeyToAddress(key.PublicKey)
	funder := secp256k1.GenPrivKey()
	from := sdk.AccAddress(funder.PubKey().Address())
	nw := network.NewUnitTestNetwork(createNetworkApp, network.WithPreFundedAccounts(from))
	app := nw.CoreApp().(*evmd.EVMD)
	enc := nw.GetEncodingConfig()
	ctx := nw.GetContext()
	denom := nw.GetBaseDenom()
	fund := sdk.NewInt64Coin(denom, 1_000_000_000_000_000)
	fromAccount := app.AccountKeeper.GetAccount(ctx, from)
	send, err := sims.GenSignedMockTx(rand.New(rand.NewSource(1)), enc.TxConfig, []sdk.Msg{
		banktypes.NewMsgSend(from, payer.Bytes(), sdk.NewCoins(fund)),
	}, sdk.NewCoins(sdk.NewInt64Coin(denom, 500_000_000_000_000)), 500000, ctx.ChainID(),
		[]uint64{fromAccount.GetAccountNumber()}, []uint64{fromAccount.GetSequence()}, funder)
	require.NoError(t, err)
	raw, err := enc.TxConfig.TxEncoder()(send)
	require.NoError(t, err)
	txs := cmttypes.Txs{raw}
	to := common.HexToAddress("0x1234")
	var lastHash common.Hash
	signer := ethtypes.LatestSignerForChainID(nw.GetEIP155ChainID())
	for nonce := uint64(0); nonce < 2; nonce++ {
		tx, err := ethtypes.SignNewTx(key, signer, &ethtypes.LegacyTx{
			To: &to, Gas: 100000, GasPrice: big.NewInt(1_000_000_000), Value: big.NewInt(1), Nonce: nonce,
		})
		require.NoError(t, err)
		lastHash = tx.Hash()
		var msg vmtypes.MsgEthereumTx
		require.NoError(t, msg.FromSignedEthereumTx(tx, signer))
		wrapped, err := msg.BuildTx(enc.TxConfig.NewTxBuilder(), denom)
		require.NoError(t, err)
		raw, err := enc.TxConfig.TxEncoder()(wrapped)
		require.NoError(t, err)
		txs = append(txs, raw)
	}

	var replaying bool
	var observed []uint64
	app.EVMKeeper.SetHooks(deliveryPostHook(func(ctx sdk.Context, _ *ethtypes.Receipt) error {
		seq := app.AccountKeeper.GetAccount(ctx, payer.Bytes()).GetSequence()
		if replaying {
			observed = append(observed, seq)
		}
		if seq == 1 {
			return traceDenial{}
		}
		return nil
	}))
	block := &cmttypes.Block{
		Header: cmttypes.Header{Height: app.LastBlockHeight() + 1, Time: ctx.BlockTime().Add(time.Second), ProposerAddress: ctx.BlockHeader().ProposerAddress, ValidatorsHash: ctx.BlockHeader().ValidatorsHash},
		Data:   cmttypes.Data{Txs: txs}, LastCommit: &cmttypes.Commit{Height: app.LastBlockHeight(), Signatures: []cmttypes.CommitSig{{BlockIDFlag: cmttypes.BlockIDFlagCommit}}},
	}
	pk, err := nw.GetValidators()[0].ConsPubKey()
	require.NoError(t, err)
	cometKey, err := cryptocodec.ToCmtPubKeyInterface(pk)
	require.NoError(t, err)
	val := cmttypes.NewValidator(cometKey, 1)
	recorded, err := app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: block.Height, Time: block.Time, Hash: block.Hash(), Txs: txs.ToSliceOfBytes(), ProposerAddress: block.ProposerAddress,
		DecidedLastCommit: abci.CommitInfo{Votes: []abci.VoteInfo{{Validator: cmttypes.TM2PB.Validator(val), BlockIdFlag: cmtproto.BlockIDFlagCommit}}},
	})
	require.NoError(t, err)
	for _, result := range recorded.TxResults {
		require.Zero(t, result.Code, result.Log)
	}
	_, err = app.Commit()
	require.NoError(t, err)
	replaying = true
	clientCtx := client.Context{}.WithTxConfig(enc.TxConfig).WithCodec(enc.Codec)
	logger := log.NewNopLogger()
	db := dbm.NewMemDB()
	defer db.Close()
	idx := indexer.NewKVIndexer(db, logger, clientCtx)
	require.NoError(t, idx.IndexBlock(block, recorded.TxResults))
	comet := mocks.NewClient(t)
	parent := block.Height - 1
	comet.On("Validators", mock.Anything, &parent, mock.Anything, mock.Anything).Return(&cmtrpc.ResultValidators{BlockHeight: parent, Total: 1, Validators: []*cmttypes.Validator{val}}, nil)
	resBlock := &cmtrpc.ResultBlock{Block: block, BlockID: cmttypes.BlockID{Hash: block.Hash()}}
	comet.On("Block", mock.Anything, &block.Height).Return(resBlock, nil)
	comet.On("BlockResults", mock.Anything, &block.Height).Return(&cmtrpc.ResultBlockResults{Height: block.Height, TxsResults: recorded.TxResults}, nil)
	b := &backend.Backend{ClientCtx: clientCtx, Indexer: idx, RPCClient: comet, Logger: logger, ReplayApp: app}
	config := &rpctypes.TraceConfig{TraceConfig: vmtypes.TraceConfig{Tracer: "callTracer"}}
	traces, err := b.TraceBlock(t.Context(), rpctypes.BlockNumber(block.Height), config, resBlock)
	require.NoError(t, err)
	require.Len(t, traces, 2)
	require.Empty(t, traces[0].Error)
	first, err := json.Marshal(traces[0].Result)
	require.NoError(t, err)
	require.Contains(t, string(first), "execution reverted")
	require.Contains(t, string(first), "0xdead")
	one, err := b.TraceTransaction(t.Context(), lastHash, config)
	require.NoError(t, err)
	require.Empty(t, traces[1].Error)
	require.Equal(t, traces[1].Result, one)
	require.Equal(t, []uint64{1, 2, 1, 2}, observed)

	diff, err := b.TraceTransaction(t.Context(), lastHash, &rpctypes.TraceConfig{
		TraceConfig:  vmtypes.TraceConfig{Tracer: "prestateTracer"},
		TracerConfig: json.RawMessage(`{"diffMode":true}`),
	})
	require.NoError(t, err)
	data, err := json.Marshal(diff)
	require.NoError(t, err)
	var balances struct {
		Pre, Post map[common.Address]struct {
			Nonce   uint64
			Balance string
		}
	}
	require.NoError(t, json.Unmarshal(data, &balances))
	require.Equal(t, uint64(1), balances.Pre[payer].Nonce)
	require.Equal(t, uint64(2), balances.Post[payer].Nonce)
	committed, err := app.CreateQueryContext(block.Height, false)
	require.NoError(t, err)
	want := app.BankKeeper.GetBalance(committed, payer.Bytes(), denom).Amount.BigInt()
	require.Equal(t, fmt.Sprintf("%#x", want), balances.Post[payer].Balance)
}
