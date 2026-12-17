package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/assert"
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
	vmkeeper "github.com/cosmos/evm/x/vm/keeper"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	"cosmossdk.io/log/v2"

	"github.com/cosmos/cosmos-sdk/client"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
)

type prefixRecorder struct {
	backend.ReplayApp
	last int
}

func (r *prefixRecorder) ReplayBlockPrefix(ctx context.Context, req *abci.RequestFinalizeBlock, last int, decorate func(context.Context) context.Context) ([]*abci.ExecTxResult, error) {
	r.last = last
	return r.ReplayApp.ReplayBlockPrefix(ctx, req, last, decorate)
}

func TestDeliveryTraceNewSender(t *testing.T) {
	nw := network.NewUnitTestNetwork(createNetworkApp)
	k, ctx := nw.App.GetEVMKeeper(), nw.GetContext()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	signer := ethtypes.LatestSignerForChainID(nw.GetEIP155ChainID())
	tx, err := ethtypes.SignNewTx(key, signer, &ethtypes.LegacyTx{Gas: 100_000, Data: common.FromHex("0x60016000f3")})
	require.NoError(t, err)
	var msg vmtypes.MsgEthereumTx
	require.NoError(t, msg.FromSignedEthereumTx(tx, signer))
	observer := k.NewDeliveryTrace(&vmtypes.TraceConfig{Tracer: "prestateTracer", TracerJsonConfig: `{"includeEmpty":true}`},
		map[int]vmkeeper.DeliveryTraceTarget{ctx.TxIndex(): {Hash: tx.Hash()}})
	defer observer.Close()
	ctx = ctx.WithReplay(true).WithContext(vmkeeper.WithDeliveryTrace(ctx.Context(), observer))
	require.Nil(t, k.GetAccount(ctx, sender))
	ctx = vmkeeper.ObserveDeliveryAnte(ctx, &msg, new(big.Int))
	// Model account creation and sequence advancement by ante.
	account := k.GetAccountOrEmpty(ctx, sender)
	account.Nonce = 1
	require.NoError(t, k.SetAccount(ctx, sender, account))
	_, err = k.ApplyTransaction(ctx, tx)
	require.NoError(t, err)
	result := observer.Result(ctx.TxIndex())
	require.Empty(t, result.Error)
	var pre map[common.Address]struct{ Nonce uint64 }
	require.NoError(t, json.Unmarshal(result.Result.(json.RawMessage), &pre))
	require.Contains(t, pre, sender)
	require.Zero(t, pre[sender].Nonce)
	require.Contains(t, pre, crypto.CreateAddress(sender, 0))
	require.NotContains(t, pre, crypto.CreateAddress(sender, 1))
}

func TestHistoricalDeliveryRPC(t *testing.T) {
	for _, kind := range []string{"transfer", "create", "setCode", "noHooks", "feeCollector"} {
		t.Run(kind, func(t *testing.T) { testHistoricalDelivery(t, kind) })
	}
}

func testHistoricalDelivery(t *testing.T, kind string) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	payer := crypto.PubkeyToAddress(key.PublicKey)
	funder := secp256k1.GenPrivKey()
	from := sdk.AccAddress(funder.PubKey().Address())
	nw := network.NewUnitTestNetwork(createNetworkApp, network.WithPreFundedAccounts(from))
	app := nw.CoreApp().(*evmd.EVMD)
	if kind == "feeCollector" {
		app.EVMKeeper.DisableVirtualFeeCollectionForTest()
	}
	enc := nw.GetEncodingConfig()
	ctx := nw.GetContext()
	denom := nw.GetBaseDenom()
	fund := sdk.NewInt64Coin(denom, 1_000_000_000_000_000)
	fromAccount := app.AccountKeeper.GetAccount(ctx, from)
	transfer := func(recipient common.Address, sequence uint64) []byte {
		t.Helper()
		send, err := sims.GenSignedMockTx(rand.New(rand.NewSource(1)), enc.TxConfig, []sdk.Msg{
			banktypes.NewMsgSend(from, recipient.Bytes(), sdk.NewCoins(fund)),
		}, sdk.NewCoins(sdk.NewInt64Coin(denom, 500_000_000_000_000)), 500000, ctx.ChainID(),
			[]uint64{fromAccount.GetAccountNumber()}, []uint64{sequence}, funder)
		require.NoError(t, err)
		raw, err := enc.TxConfig.TxEncoder()(send)
		require.NoError(t, err)
		return raw
	}
	txs := cmttypes.Txs{transfer(payer, fromAccount.GetSequence())}
	to := common.HexToAddress("0x1234")
	var lastHash common.Hash
	var authority common.Address
	signer := ethtypes.LatestSignerForChainID(nw.GetEIP155ChainID())
	for nonce := uint64(0); nonce < 2; nonce++ {
		legacy := &ethtypes.LegacyTx{
			To: &to, Gas: 100000, GasPrice: big.NewInt(1_000_000_000), Value: big.NewInt(1), Nonce: nonce,
		}
		var payload ethtypes.TxData = legacy
		if kind == "noHooks" {
			// Emit one log in the constructor and one in the following call.
			// The Cosmos transfer at index zero must not shift Ethereum indices.
			if nonce == 0 {
				legacy.To = nil
				legacy.Data = common.FromHex("0x60006000a06460006000a06000526005601bf3")
			} else {
				to = crypto.CreateAddress(payer, 0)
			}
		}
		if nonce == 1 {
			switch kind {
			case "feeCollector":
				to = common.BytesToAddress(app.AccountKeeper.GetModuleAddress(authtypes.FeeCollectorName))
				legacy.Value = new(big.Int)
			case "create":
				legacy.To = nil
				legacy.Data = common.FromHex("0x60016000f3")
			case "setCode":
				authKey, err := crypto.GenerateKey()
				require.NoError(t, err)
				authority = crypto.PubkeyToAddress(authKey.PublicKey)
				id := uint256.MustFromBig(nw.GetEIP155ChainID())
				auth, err := ethtypes.SignSetCode(authKey, ethtypes.SetCodeAuthorization{ChainID: *id, Address: to})
				require.NoError(t, err)
				payload = &ethtypes.SetCodeTx{
					ChainID: id, Nonce: nonce, To: to, Gas: legacy.Gas,
					GasFeeCap: uint256.MustFromBig(legacy.GasPrice), GasTipCap: uint256.MustFromBig(legacy.GasPrice),
					AuthList: []ethtypes.SetCodeAuthorization{auth},
				}
			}
		}
		tx, err := ethtypes.SignNewTx(key, signer, payload)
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

	lastEVM := len(txs) - 1
	if kind == "transfer" {
		// A trailing Cosmos transfer should not be part of the trace prefix.
		txs = append(txs, transfer(to, fromAccount.GetSequence()+1))
	}
	var liveCalls atomic.Int32
	var observed []uint64
	if kind != "noHooks" {
		app.EVMKeeper.SetHooks(deliveryPostHook(func(ctx sdk.Context, _ *ethtypes.Receipt) error {
			seq := app.AccountKeeper.GetAccount(ctx, payer.Bytes()).GetSequence()
			if ctx.IsReplay() {
				observed = append(observed, seq)
			} else {
				liveCalls.Add(1)
			}
			if seq == 1 {
				return traceDenial{}
			}
			return nil
		}))
	}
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
	if kind == "noHooks" {
		// TraceBlock also compares these patched responses byte-for-byte with replay.
		for i, result := range recorded.TxResults[1:] {
			response, err := vmtypes.DecodeTxResponse(result.Data)
			require.NoError(t, err)
			require.Len(t, response.Logs, 1)
			require.EqualValues(t, i, response.Logs[0].TxIndex)
			require.EqualValues(t, i, response.Logs[0].Index)
		}
	}
	_, err = app.Commit()
	require.NoError(t, err)
	// BlockSTM can retry delivery. Replays must not add any live calls.
	delivered := liveCalls.Load()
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
	if kind == "noHooks" {
		config.TracerConfig = json.RawMessage(`{"withLog":true}`)
	}
	recorder := &prefixRecorder{ReplayApp: app, last: -1}
	b.ReplayApp = recorder
	if kind == "transfer" {
		invalid := &rpctypes.TraceConfig{
			TraceConfig:  vmtypes.TraceConfig{Tracer: "prestateTracer"},
			TracerConfig: json.RawMessage(`{"diffMode":true,"includeEmpty":true}`),
		}
		invalidBlock, err := b.TraceBlock(t.Context(), rpctypes.BlockNumber(block.Height), invalid, resBlock)
		require.ErrorContains(t, err, "cannot use diffMode with includeEmpty")
		require.Nil(t, invalidBlock)
		invalidTx, err := b.TraceTransaction(t.Context(), lastHash, invalid)
		require.ErrorContains(t, err, "cannot use diffMode with includeEmpty")
		require.Nil(t, invalidTx)
		require.Equal(t, -1, recorder.last, "invalid tracer config must not replay the block prefix")
	}

	traces, err := b.TraceBlock(t.Context(), rpctypes.BlockNumber(block.Height), config, resBlock)
	b.ReplayApp = app
	require.NoError(t, err)
	require.Equal(t, lastEVM, recorder.last)
	require.Len(t, traces, 2)
	require.Empty(t, traces[0].Error)
	first, err := json.Marshal(traces[0].Result)
	require.NoError(t, err)
	if kind != "noHooks" {
		require.Positive(t, delivered)
		require.Contains(t, string(first), "execution reverted")
		require.Contains(t, string(first), "0xdead")
	}
	one, err := b.TraceTransaction(t.Context(), lastHash, config)
	require.NoError(t, err)
	require.Empty(t, traces[1].Error)
	require.Equal(t, traces[1].Result, one)
	if kind != "noHooks" {
		require.Equal(t, []uint64{1, 2, 1, 2}, observed)
	} else {
		var call struct{ Logs []struct{ Index string } }
		require.NoError(t, json.Unmarshal(traces[1].Result.(json.RawMessage), &call))
		require.Len(t, call.Logs, 1)
		require.Equal(t, "0x1", call.Logs[0].Index)
		// Concurrent requests must not share the tracer or publish their writes.
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				again, err := b.TraceTransaction(t.Context(), lastHash, config)
				assert.NoError(t, err)
				assert.Equal(t, one, again)
			})
		}
		wg.Wait()
	}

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

	// Ordinary and mux prestate tracers must see the same sender before
	// fee deduction and nonce advancement, even on repeated replay.
	for _, tracer := range []string{"prestateTracer", "muxTracer"} {
		cfg := &rpctypes.TraceConfig{TraceConfig: vmtypes.TraceConfig{Tracer: tracer}, TracerConfig: json.RawMessage(`{"includeEmpty":true}`)}
		if tracer == "muxTracer" {
			cfg.TracerConfig = json.RawMessage(`{"prestateTracer":{"includeEmpty":true},"callTracer":{}}`)
		}
		result, err := b.TraceTransaction(t.Context(), lastHash, cfg)
		require.NoError(t, err)
		raw, err := json.Marshal(result)
		require.NoError(t, err)
		if tracer == "muxTracer" {
			var children map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &children))
			raw = children["prestateTracer"]
		}
		var accounts map[common.Address]struct {
			Nonce   uint64
			Balance string
		}
		require.NoError(t, json.Unmarshal(raw, &accounts))
		require.Equal(t, balances.Pre[payer], accounts[payer])
		if kind == "feeCollector" {
			// The non-diff tracer first reads the recipient after ante deducted fees.
			require.NotEmpty(t, balances.Pre[to].Balance)
			require.Equal(t, balances.Pre[to].Balance, accounts[to].Balance)
		}
		prior := new(big.Int).Sub(fund.Amount.BigInt(), new(big.Int).Mul(big.NewInt(recorded.TxResults[1].GasUsed), big.NewInt(1_000_000_000)))
		if kind == "noHooks" {
			prior.Sub(prior, big.NewInt(1)) // constructor endowment
		}
		require.Equal(t, fmt.Sprintf("%#x", prior), accounts[payer].Balance)
		switch kind {
		case "create":
			require.Contains(t, accounts, crypto.CreateAddress(payer, 1))
			require.NotContains(t, accounts, crypto.CreateAddress(payer, 2))
		case "setCode":
			require.Contains(t, accounts, authority)
			require.Equal(t, uint64(1), app.EVMKeeper.GetNonce(committed, authority))
			require.Equal(t, ethtypes.AddressToDelegation(to), app.EVMKeeper.GetCode(committed, app.EVMKeeper.GetCodeHash(committed, authority)))
		}
	}
	require.Equal(t, delivered, liveCalls.Load())
	require.Equal(t, uint64(2), app.EVMKeeper.GetNonce(committed, payer))
	require.Equal(t, want, app.BankKeeper.GetBalance(committed, payer.Bytes(), denom).Amount.BigInt())
}
