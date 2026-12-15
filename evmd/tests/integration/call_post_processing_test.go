package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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

	sdkmath "cosmossdk.io/math"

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

func TestSimulationPreExecution(t *testing.T) {
	f := newCallRPCFixture(t)
	sender := common.HexToAddress("0x2345")
	balance := (*hexutil.Big)(big.NewInt(1_000_000))
	nonce, gas := hexutil.Uint64(7), hexutil.Uint64(80_000)
	// Return gasleft() and the sender's balance.
	code := hexutil.Bytes(common.FromHex("0x5a600052333160205260406000f3"))
	overrides := rpctypes.StateOverride{sender: {Balance: &balance, Nonce: &nonce}, f.target: {Code: &code}}
	args := vmtypes.TransactionArgs{From: &sender, To: &f.target, Gas: &gas, GasPrice: (*hexutil.Big)(big.NewInt(2))}
	const cost = 10_000
	var execution vmtracer.ExecutionInfo
	f.keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.Tracer) {
		execution = info
		return ctx, nil
	})
	f.keeper.SetSimulationPreValidator(func(ctx sdk.Context, msg core.Message) (uint64, error) {
		if f.keeper.GetBalance(ctx, sender).Uint64() != 1_000_000 || f.keeper.GetNonce(ctx, sender) != 7 {
			return 0, errors.New("validator saw prepared sender")
		}
		view, err := f.keeper.CallEVMViewWithData(ctx, sender, msg.To, nil, nil)
		if err != nil {
			return 0, err
		}
		if execution.Mode != vmtracer.ModeView || execution.PostTxHooks || execution.PreExecutionGas != 0 ||
			len(view.Ret) != 64 || new(big.Int).SetBytes(view.Ret[32:]).Uint64() != 1_000_000 {
			return 0, errors.New("internal view did not see isolated overrides")
		}
		return cost, nil
	})
	var output hexutil.Bytes
	require.NoError(t, f.client.Call(&output, "eth_call", args, f.height, overrides))
	require.Equal(t, vmtracer.ModeCall, execution.Mode)
	require.EqualValues(t, cost, execution.PreExecutionGas)
	require.Len(t, output, 64)
	require.EqualValues(t, 80_000-21_000-cost-2, new(big.Int).SetBytes(output[:32]).Uint64())
	require.EqualValues(t, 840_000, new(big.Int).SetBytes(output[32:]).Uint64())
	var trace struct{ Output hexutil.Bytes }
	config := map[string]any{"tracer": "callTracer", "stateOverrides": overrides}
	require.NoError(t, f.client.Call(&trace, "debug_traceCall", args, f.height, config))
	require.Equal(t, vmtracer.ModeTraceCall, execution.Mode)
	require.Equal(t, output, trace.Output)
	var estimate hexutil.Uint64
	require.NoError(t, f.client.Call(&estimate, "eth_estimateGas", args, f.height, overrides))
	require.Equal(t, vmtracer.ModeEstimateGas, execution.Mode)
	require.Greater(t, uint64(estimate), uint64(21_000+cost))
	args.Gas = &estimate
	require.NoError(t, f.client.Call(&output, "eth_call", args, f.height, overrides))
	require.Zero(t, f.keeper.GetNonce(f.ctx, sender))
	require.True(t, f.keeper.GetBalance(f.ctx, sender).IsZero())
}

func TestSimulationGasErrorStatus(t *testing.T) {
	nw := network.NewUnitTestNetwork(createNetworkApp)
	ctx, keeper := nw.GetContext(), nw.App.GetEVMKeeper()
	hooks := &callPostProcessingHooks{keeper: keeper}
	keeper.SetHooks(hooks)
	for _, tc := range []struct {
		name    string
		gas     uint64
		preGas  uint64
		hookErr error
		want    codes.Code
	}{
		{"intrinsic", 21_000, 0, nil, codes.InvalidArgument},
		{"intrinsic with ante", 21_000, 1, nil, codes.InvalidArgument},
		{"floor data", 21_016, 0, nil, codes.InvalidArgument},
		{"hook intrinsic", 100_000, 0, core.ErrIntrinsicGas, codes.Internal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hooks.failure = tc.hookErr
			keeper.SetSimulationPreValidator(func(sdk.Context, core.Message) (uint64, error) {
				return tc.preGas, nil
			})
			args := []byte(`{"to":"0x0000000000000000000000000000000000001234","data":"0x01"}`)
			_, callErr := keeper.EthCall(ctx, &vmtypes.EthCallRequest{Args: args, GasCap: tc.gas})
			_, traceErr := keeper.TraceCall(ctx, &vmtypes.QueryTraceCallRequest{
				Args: args, GasCap: tc.gas, BlockNumber: ctx.BlockHeight(), BlockTime: ctx.BlockTime(),
			})
			for _, err := range []error{callErr, traceErr} {
				require.Equal(t, tc.want, status.Code(err), "%v", err)
			}
		})
	}
}

func TestTraceCallPreparationErrors(t *testing.T) {
	f := newCallRPCFixture(t)
	sender := common.HexToAddress("0x2345")
	price := (*hexutil.Big)(big.NewInt(2))
	for _, tc := range []struct {
		feeCap *hexutil.Big
		want   string
	}{
		{price, "both gasPrice"},
		{nil, "insufficient funds"},
	} {
		args := vmtypes.TransactionArgs{From: &sender, To: &f.target, GasPrice: price, MaxFeePerGas: tc.feeCap}
		var out json.RawMessage
		err := f.client.Call(&out, "debug_traceCall", args, f.height)
		require.ErrorContains(t, err, "InvalidArgument")
		require.ErrorContains(t, err, tc.want)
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

func TestPreExecutionRejectionRPC(t *testing.T) {
	f := newCallRPCFixture(t)
	f.keeper.SetSimulationPreValidator(func(sdk.Context, core.Message) (uint64, error) {
		return 0, traceDenial{}
	})
	for _, method := range []string{"eth_call", "eth_estimateGas", "debug_traceCall"} {
		err := f.client.Call(nil, method, vmtypes.TransactionArgs{To: &f.target}, f.height)
		var data rpc.DataError
		require.ErrorAs(t, err, &data, method)
		require.Equal(t, "0xdead", data.ErrorData(), method)
		var code rpc.Error
		require.ErrorAs(t, err, &code)
		require.Equal(t, -32000, code.ErrorCode())
	}
}

func TestCallRPCBlockFeeParity(t *testing.T) {
	f := newCallRPCFixture(t)
	market := f.app.GetFeeMarketKeeper()
	p := market.GetParams(f.ctx)
	p.NoBaseFee, p.EnableHeight = false, 0
	p.BaseFee = sdkmath.LegacyNewDec(1_000_000_000)
	p.MinGasPrice = sdkmath.LegacyZeroDec()
	require.NoError(t, market.SetParams(f.ctx, p))
	market.SetBlockGasWanted(f.ctx, 0)
	require.False(t, p.BaseFee.Equal(market.CalculateBaseFee(f.ctx)))
	base := f.keeper.GetBaseFee(f.ctx)
	require.Positive(t, base.Sign())
	// Return the BASEFEE and GASPRICE words in that order.
	code := hexutil.Bytes(common.FromHex("0x486000523a60205260406000f3"))
	overrides := rpctypes.StateOverride{f.target: {Code: &code}}
	for _, paid := range []bool{true, false} {
		args := vmtypes.TransactionArgs{To: &f.target}
		want := make([]byte, 64)
		if paid {
			balance := (*hexutil.Big)(new(big.Int).Exp(big.NewInt(10), big.NewInt(21), nil))
			overrides[args.GetFrom()] = rpctypes.OverrideAccount{Balance: &balance}
			args.MaxFeePerGas = (*hexutil.Big)(new(big.Int).Mul(base, big.NewInt(2)))
			args.MaxPriorityFeePerGas = (*hexutil.Big)(big.NewInt(7))
			base.FillBytes(want[:32])
			new(big.Int).Add(base, big.NewInt(7)).FillBytes(want[32:])
		}
		var output hexutil.Bytes
		require.NoError(t, f.client.Call(&output, "eth_call", args, f.height, overrides))
		require.Equal(t, hexutil.Bytes(want), output)
		var trace struct{ Output hexutil.Bytes }
		require.NoError(t, f.client.Call(&trace, "debug_traceCall", args, f.height, map[string]any{
			"tracer": "callTracer", "stateOverrides": overrides,
		}))
		require.Equal(t, output, trace.Output)
	}
}

func TestTraceCallWithGasPriceIncludesAuthorityInPrestate(t *testing.T) {
	f := newCallRPCFixture(t)

	// Use a separate signer so only the authorization references this account.
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	authority := crypto.PubkeyToAddress(key.PublicKey)
	auth, err := ethtypes.SignSetCode(key, ethtypes.SetCodeAuthorization{
		ChainID: *uint256.MustFromBig(vmtypes.GetEthChainConfig().ChainID),
		Address: f.target,
	})
	require.NoError(t, err)

	sender := common.HexToAddress("0x2345")
	gas := hexutil.Uint64(100_000)
	args := vmtypes.TransactionArgs{
		From:              &sender,
		To:                &f.target,
		Gas:               &gas,
		GasPrice:          (*hexutil.Big)(big.NewInt(2)),
		AuthorizationList: []ethtypes.SetCodeAuthorization{auth},
	}
	balance := (*hexutil.Big)(big.NewInt(1_000_000))
	traceConfig := map[string]any{
		"tracer": "prestateTracer",
		"stateOverrides": rpctypes.StateOverride{
			sender:    {Balance: &balance},
			authority: {Balance: &balance},
		},
	}

	var prestate map[common.Address]struct{}
	require.NoError(t, f.client.Call(&prestate, "debug_traceCall", args, f.height, traceConfig))
	require.Contains(t, prestate, authority)
}

func TestCallRPCCreateOverrideNonce(t *testing.T) {
	f := setupCallRPCFixture(t)
	sender := common.HexToAddress("0x2345")
	nonce := hexutil.Uint64(7)
	overrides := rpctypes.StateOverride{sender: {Nonce: &nonce}}
	// Return the address of the contract being created as its runtime code.
	initCode := hexutil.Bytes(common.FromHex("0x306000526014600cf3"))
	args := vmtypes.TransactionArgs{From: &sender, Data: &initCode}
	want := crypto.CreateAddress(sender, uint64(nonce))
	var estimate hexutil.Uint64
	require.NoError(t, f.client.Call(&estimate, "eth_estimateGas", args, f.height, overrides))
	args.Gas = &estimate
	var output hexutil.Bytes
	require.NoError(t, f.client.Call(&output, "eth_call", args, f.height, overrides))
	require.Equal(t, hexutil.Bytes(want.Bytes()), output)
	var trace struct {
		To     common.Address
		Output hexutil.Bytes
	}
	require.NoError(t, f.client.Call(&trace, "debug_traceCall", args, f.height, map[string]any{
		"tracer": "callTracer", "stateOverrides": overrides,
	}))
	require.Equal(t, want, trace.To)
	require.Equal(t, output, trace.Output)
	require.Zero(t, f.keeper.GetNonce(f.ctx, sender))
	require.Nil(t, f.keeper.GetAccount(f.ctx, want))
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

func TestCallRPCsPreservePostProcessingOutcome(t *testing.T) {
	fixture := setupCallRPCFixture(t)
	ctx, keeper, target, hooks := fixture.ctx, fixture.keeper, fixture.target, fixture.hooks
	client, height := fixture.client, fixture.height

	for _, tc := range []struct {
		name          string
		failure       error
		overrideCode  string
		gas           hexutil.Uint64
		hookGas       uint64
		wantVMError   error
		wantOutput    string
		wantHookState common.Hash
	}{
		{
			name: "domain rejection", failure: traceDenial{}, wantVMError: vm.ErrExecutionReverted,
			wantOutput: "0xdead", wantHookState: common.HexToHash("0x1"),
		},
		{name: "Go error", failure: encodedInfrastructure{}, wantHookState: common.HexToHash("0x1")},
		{name: "success", wantOutput: "0x12", wantHookState: common.HexToHash("0x1")},
		{
			name: "VM revert with state override", overrideCode: "0x6001600055603460005360016000fd",
			wantVMError: vm.ErrExecutionReverted, wantOutput: "0x34",
		},
		{
			name: "VM out of gas", gas: 21001,
			wantVMError: vm.ErrOutOfGas, wantOutput: "0x",
		},
		{
			name: "hook out of gas", hookGas: 200000,
			wantVMError: vm.ErrOutOfGas, wantOutput: "0x", wantHookState: common.HexToHash("0x1"),
		},
	} {
		hooks.failure, hooks.gas, hooks.calls = tc.failure, tc.hookGas, nil
		args := vmtypes.TransactionArgs{To: &target}
		if tc.gas != 0 {
			args.Gas = &tc.gas
		}
		callParams := []any{args, height}
		traceConfig := map[string]any{"tracer": "callTracer"}
		if tc.overrideCode != "" {
			code := hexutil.Bytes(common.FromHex(tc.overrideCode))
			overrides := rpctypes.StateOverride{target: {Code: &code}}
			callParams = append(callParams, overrides)
			traceConfig["stateOverrides"] = overrides
		}
		t.Run(tc.name+"/eth_call", func(t *testing.T) {
			var output hexutil.Bytes
			err := client.Call(&output, "eth_call", callParams...)
			switch {
			case tc.wantVMError == vm.ErrExecutionReverted:
				var dataErr rpc.DataError
				require.ErrorAs(t, err, &dataErr)
				require.Equal(t, tc.wantOutput, dataErr.ErrorData())
			case tc.wantVMError != nil:
				require.ErrorContains(t, err, tc.wantVMError.Error())
			case tc.failure != nil:
				require.ErrorContains(t, err, tc.failure.Error())
			default:
				require.NoError(t, err)
				require.Equal(t, tc.wantOutput, output.String())
			}
		})
		t.Run(tc.name+"/debug_traceCall", func(t *testing.T) {
			var result struct {
				Error  string        `json:"error"`
				Output hexutil.Bytes `json:"output"`
			}
			err := client.Call(&result, "debug_traceCall", args, height, traceConfig)
			switch {
			case tc.wantVMError != nil:
				require.NoError(t, err)
				require.Equal(t, tc.wantVMError.Error(), result.Error)
				require.Equal(t, tc.wantOutput, result.Output.String())
			case tc.failure != nil:
				require.ErrorContains(t, err, tc.failure.Error())
			default:
				require.NoError(t, err)
				require.Empty(t, result.Error)
				require.Equal(t, tc.wantOutput, result.Output.String())
			}
		})
		require.Equal(t, []common.Hash{tc.wantHookState, tc.wantHookState}, hooks.calls, tc.name)
		require.Equal(t, common.Hash{}, keeper.GetState(ctx, target, common.Hash{}), tc.name)
		require.Equal(t, common.Hash{}, keeper.GetState(ctx, target, common.HexToHash("0x2")), tc.name)
	}

}
