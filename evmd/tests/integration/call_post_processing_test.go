package integration

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	cmtrpctypes "github.com/cometbft/cometbft/rpc/core/types"
	tmtypes "github.com/cometbft/cometbft/types"

	"github.com/cosmos/evm"
	"github.com/cosmos/evm/rpc/backend"
	"github.com/cosmos/evm/rpc/backend/mocks"
	"github.com/cosmos/evm/rpc/namespaces/ethereum/debug"
	"github.com/cosmos/evm/rpc/namespaces/ethereum/eth"
	rpctypes "github.com/cosmos/evm/rpc/types"
	testapp "github.com/cosmos/evm/testutil/app"
	"github.com/cosmos/evm/testutil/integration/evm/network"
	"github.com/cosmos/evm/utils"
	vmkeeper "github.com/cosmos/evm/x/vm/keeper"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	vmglobal "github.com/cosmos/evm/x/vm/tracer/global"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	"github.com/cosmos/cosmos-sdk/server"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// Only the transport is replaced: these methods execute the real keeper queries.
type callPostProcessingQueryClient struct {
	vmtypes.QueryClient
	ctx    sdk.Context
	keeper *vmkeeper.Keeper
}

func (c callPostProcessingQueryClient) EthCall(ctx context.Context, req *vmtypes.EthCallRequest, _ ...grpc.CallOption) (*vmtypes.MsgEthereumTxResponse, error) {
	return c.keeper.EthCall(c.ctx.WithContext(ctx), req)
}

func (c callPostProcessingQueryClient) EstimateGas(ctx context.Context, req *vmtypes.EthCallRequest, _ ...grpc.CallOption) (*vmtypes.EstimateGasResponse, error) {
	return c.keeper.EstimateGas(c.ctx.WithContext(ctx), req)
}

func (c callPostProcessingQueryClient) TraceCall(ctx context.Context, req *vmtypes.QueryTraceCallRequest, _ ...grpc.CallOption) (*vmtypes.QueryTraceCallResponse, error) {
	return c.keeper.TraceCall(c.ctx.WithContext(ctx), req)
}

type callPostProcessingHooks struct {
	keeper      *vmkeeper.Keeper
	target      common.Address
	runOnRevert bool
	failure     error
	gas         uint64
	calls       []common.Hash
	storageHook func(sdk.Context)
}

func (h *callPostProcessingHooks) PostTxProcessing(ctx sdk.Context, _ common.Address, _ core.Message, receipt *ethtypes.Receipt) error {
	if receipt.Status != ethtypes.ReceiptStatusSuccessful && !h.runOnRevert {
		h.calls = append(h.calls, common.Hash{})
		return nil
	}
	h.calls = append(h.calls, h.keeper.GetState(ctx, h.target, common.Hash{}))
	if h.storageHook != nil {
		h.storageHook(ctx)
	} else {
		h.keeper.SetState(ctx, h.target, common.HexToHash("0x2"), common.HexToHash("0x7").Bytes())
	}
	ctx.GasMeter().ConsumeGas(h.gas, "test post-processing")
	return h.failure
}

func (h *callPostProcessingHooks) EstimatePostTxProcessing(ctx sdk.Context, sender common.Address, msg core.Message, receipt *ethtypes.Receipt) error {
	return h.PostTxProcessing(ctx, sender, msg, receipt)
}

const callRPCGasCap = 200_000

var createNetworkApp = testapp.ToEvmAppCreator[evm.IntegrationNetworkApp](CreateEvmd, "evm.IntegrationNetworkApp")

type callRPCFixture struct {
	app    evm.EvmApp
	ctx    sdk.Context
	keeper *vmkeeper.Keeper
	target common.Address
	hooks  *callPostProcessingHooks
	client *rpc.Client
	height string
}

func setupCallRPCFixture(t *testing.T) callRPCFixture {
	t.Helper()
	fixture := newCallRPCFixture(t)
	fixture.keeper.SetHooks(fixture.hooks)
	return fixture
}

func newCallRPCFixture(t *testing.T) callRPCFixture {
	t.Helper()

	nw := network.NewUnitTestNetwork(createNetworkApp)
	ctx := nw.GetContext()
	keeper := nw.App.GetEVMKeeper()
	target := common.HexToAddress("0x1234")
	state := nw.GetStateDB()
	state.SetCode(target, common.FromHex("0x6001600055601260005360016000f3"), tracing.CodeChangeUnspecified)
	require.NoError(t, state.Commit())

	hooks := &callPostProcessingHooks{keeper: keeper, target: target}
	header := &tmtypes.Header{Height: ctx.BlockHeight(), Time: ctx.BlockTime()}
	comet := mocks.NewClient(t)
	comet.On("Header", mock.Anything, &header.Height).Return(&cmtrpctypes.ResultHeader{Header: header}, nil)
	serverCtx := server.NewDefaultContext()
	b := &backend.Backend{
		RPCClient:   comet,
		QueryClient: &rpctypes.QueryClient{QueryClient: callPostProcessingQueryClient{ctx: ctx, keeper: keeper}},
		Logger:      serverCtx.Logger,
		EvmChainID:  vmtypes.GetEthChainConfig().ChainID,
	}
	b.Cfg.JSONRPC.GasCap = callRPCGasCap
	rpcServer := rpc.NewServer()
	t.Cleanup(rpcServer.Stop)
	require.NoError(t, rpcServer.RegisterName("eth", eth.NewPublicAPI(serverCtx.Logger, b)))
	require.NoError(t, rpcServer.RegisterName("debug", debug.NewAPI(serverCtx, b, false)))
	client := rpc.DialInProc(rpcServer)
	t.Cleanup(client.Close)

	blockHeight, err := utils.SafeUint64(header.Height)
	require.NoError(t, err)
	return callRPCFixture{
		app:    nw.App,
		ctx:    ctx,
		keeper: keeper,
		target: target,
		hooks:  hooks,
		client: client,
		height: hexutil.EncodeUint64(blockHeight),
	}
}

func TestPreExecutionGasDelivery(t *testing.T) {
	f := newCallRPCFixture(t)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	to := common.HexToAddress("0x5678")
	args := vmtypes.TransactionArgs{From: &sender, To: &to}
	const cost = 12_345
	f.keeper.SetSimulationPreValidator(func(_ sdk.Context, msg core.Message) (uint64, error) {
		if msg.GasLimit == params.TxGas {
			return 0, vmtypes.NewEstimateGasBudgetError(sdkerrors.ErrOutOfGas)
		}
		return cost, nil
	})
	var estimate hexutil.Uint64
	require.NoError(t, f.client.Call(&estimate, "eth_estimateGas", args, f.height))
	require.EqualValues(t, params.TxGas+cost, estimate)
	nw := network.NewUnitTestNetwork(createNetworkApp, network.WithPreFundedAccounts(sender.Bytes()))
	signer := ethtypes.LatestSignerForChainID(nw.GetEIP155ChainID())
	tx, err := ethtypes.SignNewTx(key, signer,
		&ethtypes.LegacyTx{To: &to, Gas: uint64(estimate), GasPrice: big.NewInt(params.InitialBaseFee)})
	require.NoError(t, err)
	var msg vmtypes.MsgEthereumTx
	require.NoError(t, msg.FromSignedEthereumTx(tx, signer))
	enc := nw.GetEncodingConfig()
	wrapped, err := msg.BuildTx(enc.TxConfig.NewTxBuilder(), nw.GetBaseDenom())
	require.NoError(t, err)
	raw, err := enc.TxConfig.TxEncoder()(wrapped)
	require.NoError(t, err)
	ante := func(check bool, gas uint64) (sdk.Context, error) {
		ctx, _ := nw.GetContext().CacheContext()
		ctx = vmkeeper.WithPreExecutionGas(ctx.WithTxBytes(raw).WithIsCheckTx(check), gas)
		return nw.App.GetAnteHandler()(ctx, wrapped, false)
	}
	for _, check := range []bool{true, false} {
		for _, extra := range []uint64{cost + 1, ^uint64(0)} {
			_, err := ante(check, extra)
			require.ErrorIs(t, err, sdkerrors.ErrOutOfGas)
		}
	}
	ctx, err := ante(false, cost)
	require.NoError(t, err)
	result, err := nw.App.GetEVMKeeper().ApplyTransaction(ctx, tx)
	require.NoError(t, err)
	require.False(t, result.Failed())
	require.EqualValues(t, estimate, result.GasUsed)
	require.EqualValues(t, estimate, result.MaxUsedGas)
	require.EqualValues(t, estimate, ctx.GasMeter().GasConsumed())
}

func TestEstimateGasRPCPreservesExecutionOutcome(t *testing.T) {
	fixture := setupCallRPCFixture(t)
	keeper, target, hooks := fixture.keeper, fixture.target, fixture.hooks
	client, height := fixture.client, fixture.height

	for _, tc := range []struct {
		name          string
		failure       error
		gas           hexutil.Uint64
		data          *hexutil.Bytes
		wantPreflight bool
	}{
		{name: "hook intrinsic gas", failure: core.ErrIntrinsicGas},
		{name: "wrapped hook floor data gas", failure: fmt.Errorf("policy hook: %w", core.ErrFloorDataGas)},
		{name: "outer intrinsic gas", gas: 21000, data: &hexutil.Bytes{1}, wantPreflight: true},
		{name: "outer floor data gas", gas: 21016, data: &hexutil.Bytes{1}, wantPreflight: true},
		{name: "outer VM out of gas", gas: 21001},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hooks.failure, hooks.calls = tc.failure, nil
			args := vmtypes.TransactionArgs{To: &target, Data: tc.data}
			if tc.gas != 0 {
				args.Gas = &tc.gas
			}
			var estimate hexutil.Uint64
			err := client.Call(&estimate, "eth_estimateGas", args, height)
			if tc.failure != nil {
				require.ErrorContains(t, err, tc.failure.Error())
				require.NotContains(t, err.Error(), "gas required exceeds allowance")
			} else {
				require.ErrorContains(t, err, fmt.Sprintf("gas required exceeds allowance (%d)", tc.gas))
			}
			if tc.wantPreflight {
				require.Empty(t, hooks.calls, "outer gas validation must reject before the post-hook")
			}
		})
	}

	t.Run("policy revert at balance-limited cap", func(t *testing.T) {
		hooks.failure, hooks.calls = traceDenial{}, nil
		sender := common.HexToAddress("0x5678")
		price := big.NewInt(params.InitialBaseFee)
		// Fund half of the RPC gas cap, but enough to execute the contract and hook.
		balance := (*hexutil.Big)(new(big.Int).Mul(big.NewInt(100_000), price))
		overrides := rpctypes.StateOverride{sender: {Balance: &balance}}
		args := vmtypes.TransactionArgs{From: &sender, To: &target, GasPrice: (*hexutil.Big)(price)}
		var estimate hexutil.Uint64
		err := client.Call(&estimate, "eth_estimateGas", args, height, overrides)
		var dataErr rpc.DataError
		require.ErrorAs(t, err, &dataErr)
		require.Equal(t, "0xdead", dataErr.ErrorData())
	})

	t.Run("global tracer policy revert at balance-limited cap", func(t *testing.T) {
		hooks.failure, hooks.calls, hooks.runOnRevert = nil, nil, true
		t.Cleanup(func() {
			hooks.runOnRevert = false
			keeper.SetGlobalTracerFactories()
		})
		const balanceGasCap uint64 = 100_000
		sender := common.HexToAddress("0x5678")
		price := big.NewInt(params.InitialBaseFee)
		balance := (*hexutil.Big)(new(big.Int).Mul(new(big.Int).SetUint64(balanceGasCap), price))
		overrides := rpctypes.StateOverride{sender: {Balance: &balance}}
		args := vmtypes.TransactionArgs{From: &sender, To: &target, GasPrice: (*hexutil.Big)(price)}

		var probedGas uint64
		var evmErr error
		keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.Tracer) {
			probedGas = info.Message.GasLimit
			ctx, tr := vmglobal.TxTraceFactory(ctx, info)
			return ctx, &finalizingTrace{
				Collector: tr.(vmglobal.Collector),
				failure:   traceDenial{},
				end:       func(err error) { evmErr = err },
			}
		})

		var estimate hexutil.Uint64
		err := client.Call(&estimate, "eth_estimateGas", args, height, overrides)
		require.Less(t, probedGas, uint64(callRPCGasCap))
		require.Equal(t, balanceGasCap, probedGas)
		require.NoError(t, evmErr)
		require.NotEmpty(t, hooks.calls, "the successful post-hook must run after the policy revert")
		var dataErr rpc.DataError
		require.ErrorAs(t, err, &dataErr)
		require.NotContains(t, err.Error(), "gas required exceeds allowance")
		require.Equal(t, "0xdead", dataErr.ErrorData())
	})
}

func TestEstimateGasRetriesMarkedObserverBudget(t *testing.T) {
	fixture := setupCallRPCFixture(t)
	const minGas = 120_000
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	args := vmtypes.TransactionArgs{From: &sender, To: &fixture.target}
	budgetErr := vmtypes.NewEstimateGasBudgetError(fmt.Errorf("reader: %w", sdkerrors.ErrOutOfGas))
	fixture.keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.Tracer) {
		ctx, tr := vmglobal.TxTraceFactory(ctx, info)
		var failure error
		if info.Message.GasLimit < minGas {
			failure = budgetErr
		}
		return ctx, &finalizingTrace{Collector: tr.(vmglobal.Collector), failure: failure}
	})

	var estimate hexutil.Uint64
	require.NoError(t, fixture.client.Call(&estimate, "eth_estimateGas", args, fixture.height))
	require.EqualValues(t, minGas, estimate)
	tx, err := ethtypes.SignNewTx(key, ethtypes.LatestSignerForChainID(vmtypes.GetEthChainConfig().ChainID),
		&ethtypes.LegacyTx{To: args.To, Gas: uint64(estimate), GasPrice: new(big.Int)})
	require.NoError(t, err)
	result, err := fixture.keeper.ApplyTransaction(fixture.ctx, tx)
	require.NoError(t, err)
	require.False(t, result.Failed(), result.VmError)

	gas := hexutil.Uint64(minGas - 1)
	args.Gas = &gas
	require.ErrorContains(t, fixture.client.Call(&estimate, "eth_estimateGas", args, fixture.height),
		fmt.Sprintf("gas required exceeds allowance (%d)", gas))

	budgetErr = errors.Join(budgetErr, errors.New("storage unavailable"))
	require.ErrorContains(t, fixture.client.Call(&estimate, "eth_estimateGas", args, fixture.height), "storage unavailable")
}

func TestPostHookPreservesInnerDomainRevert(t *testing.T) {
	f := setupCallRPCFixture(t)
	cause := rpctypes.NewTxRejectError(sdkerrors.ErrOutOfGas, common.FromHex("0xdeadbeef"))
	f.keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.Tracer) {
		if info.Message.From != f.target {
			return ctx, nil
		}
		ctx, tr := vmglobal.TxTraceFactory(ctx, info)
		return ctx, &finalizingTrace{Collector: tr.(vmglobal.Collector), failure: cause}
	})
	f.hooks.storageHook = func(ctx sdk.Context) {
		_, f.hooks.failure = f.keeper.CallEVMViewWithData(ctx, f.target, &f.target, nil, nil)
		require.ErrorIs(t, f.hooks.failure, cause)
		require.ErrorIs(t, f.hooks.failure, sdkerrors.ErrOutOfGas)
	}
	var output hexutil.Bytes
	err := f.client.Call(&output, "eth_call", vmtypes.TransactionArgs{To: &f.target}, f.height)
	var revert rpc.DataError
	require.ErrorAs(t, err, &revert)
	require.Equal(t, "0xdeadbeef", revert.ErrorData())
}
