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

	t.Run("prestate diff after EVM revert", func(t *testing.T) {
		slot := common.HexToHash("0x2")
		initial := common.HexToHash("0x3")
		keeper.SetState(ctx, target, slot, initial.Bytes())
		hooks.runOnRevert = true
		// Read the hook's slot, write a different slot, then revert.
		args := vmtypes.TransactionArgs{To: &target}
		for _, tc := range []struct {
			name    string
			failure error
			hookGas uint64
			unread  bool
		}{
			{name: "successful hook"},
			{name: "successful hook writes unread slot", unread: true},
			{name: "rejected hook", failure: traceDenial{}},
			{name: "out of gas hook", hookGas: 200000},
		} {
			t.Run(tc.name, func(t *testing.T) {
				hooks.failure, hooks.gas, hooks.calls = tc.failure, tc.hookGas, nil
				type account struct {
					Storage map[common.Hash]common.Hash
				}
				var diff struct {
					Pre  map[common.Address]account
					Post map[common.Address]account
				}
				code := hexutil.Bytes(common.FromHex("0x60025450600160005560006000fd"))
				if tc.unread {
					// Write slot zero and revert without reading the hook's slot.
					code = common.FromHex("0x600160005560006000fd")
				}
				config := map[string]any{
					"tracer":         "prestateTracer",
					"tracerConfig":   map[string]bool{"diffMode": true},
					"stateOverrides": rpctypes.StateOverride{target: {Code: &code}},
				}
				require.NoError(t, client.Call(&diff, "debug_traceCall", args, height, config))
				require.Equal(t, []common.Hash{{}}, hooks.calls, "the hook must see the reverted EVM write rolled back")
				if tc.failure == nil && tc.hookGas == 0 {
					require.Equal(t, map[common.Hash]common.Hash{slot: initial}, diff.Pre[target].Storage)
					require.Equal(t, map[common.Hash]common.Hash{slot: common.HexToHash("0x7")}, diff.Post[target].Storage)
				} else {
					require.Empty(t, diff.Pre[target].Storage)
					require.Empty(t, diff.Post[target].Storage)
				}
				require.Equal(t, initial, keeper.GetState(ctx, target, slot))
				require.Equal(t, common.Hash{}, keeper.GetState(ctx, target, common.Hash{}))
			})
		}
	})

	t.Run("prestate diff excludes override-only changes", func(t *testing.T) {
		hooks.failure, hooks.gas, hooks.calls = nil, 0, nil
		code := hexutil.Bytes(common.FromHex("0x6000545000")) // Read slot zero, then stop.
		overriddenStorage := map[common.Hash]common.Hash{{}: common.HexToHash("0x9")}
		args := vmtypes.TransactionArgs{To: &target}
		config := map[string]any{
			"tracer":       "prestateTracer",
			"tracerConfig": map[string]bool{"diffMode": true},
			"stateOverrides": rpctypes.StateOverride{
				target: {Code: &code, StateDiff: &overriddenStorage},
			},
		}
		type account struct {
			Code    hexutil.Bytes
			Storage map[common.Hash]common.Hash
		}
		var diff struct {
			Pre  map[common.Address]account
			Post map[common.Address]account
		}
		require.NoError(t, client.Call(&diff, "debug_traceCall", args, height, config))
		require.Equal(t, map[common.Hash]common.Hash{common.HexToHash("0x2"): common.HexToHash("0x7")}, diff.Post[target].Storage)
		require.NotContains(t, diff.Pre[target].Storage, common.Hash{})
		require.Empty(t, diff.Post[target].Code)
		require.Equal(t, common.Hash{}, keeper.GetState(ctx, target, common.Hash{}))
	})

	t.Run("prestate diff preserves override baseline after rollback", func(t *testing.T) {
		slot := common.HexToHash("0x2")
		override := common.HexToHash("0x9")
		hookValue := common.HexToHash("0x7")
		args := vmtypes.TransactionArgs{To: &target}
		for _, tc := range []struct {
			name        string
			initial     common.Hash
			revert      bool
			runOnRevert bool
			failure     error
			hookGas     uint64
			wantChange  bool
		}{
			{name: "reverted read", revert: true},
			{name: "successful hook changes overridden slot", revert: true, runOnRevert: true, wantChange: true},
			{name: "successful hook writes original value", initial: hookValue, revert: true, runOnRevert: true, wantChange: true},
			{name: "rejected hook", failure: traceDenial{}},
			{name: "hook out of gas", hookGas: 200000},
		} {
			t.Run(tc.name, func(t *testing.T) {
				initial := tc.initial
				if initial == (common.Hash{}) {
					initial = common.HexToHash("0x3")
				}
				keeper.SetState(ctx, target, slot, initial.Bytes())
				hooks.runOnRevert, hooks.failure, hooks.gas, hooks.calls = tc.runOnRevert, tc.failure, tc.hookGas, nil
				code := hexutil.Bytes(common.FromHex("0x6002545000")) // Read slot two and stop.
				if tc.revert {
					code = common.FromHex("0x6002545060006000fd") // Read slot two and revert.
				}
				stateDiff := map[common.Hash]common.Hash{slot: override}
				config := map[string]any{
					"tracer":       "prestateTracer",
					"tracerConfig": map[string]bool{"diffMode": true},
					"stateOverrides": rpctypes.StateOverride{
						target: {Code: &code, StateDiff: &stateDiff},
					},
				}
				type account struct {
					Code    hexutil.Bytes
					Storage map[common.Hash]common.Hash
				}
				var diff struct {
					Pre  map[common.Address]account
					Post map[common.Address]account
				}
				require.NoError(t, client.Call(&diff, "debug_traceCall", args, height, config))
				if tc.wantChange {
					require.Equal(t, map[common.Hash]common.Hash{slot: override}, diff.Pre[target].Storage)
					require.Equal(t, map[common.Hash]common.Hash{slot: hookValue}, diff.Post[target].Storage)
					require.Empty(t, diff.Post[target].Code)
				} else {
					require.NotContains(t, diff.Pre, target)
					require.NotContains(t, diff.Post, target)
				}
				require.Equal(t, initial, keeper.GetState(ctx, target, slot))
			})
		}
	})

	t.Run("prestate diff preserves full storage overrides", func(t *testing.T) {
		slot := common.HexToHash("0x2")
		stored := common.HexToHash("0x3")
		overridden := common.HexToHash("0x9")
		hookValue := common.HexToHash("0x7")
		keeper.SetState(ctx, target, slot, stored.Bytes())
		hooks.failure, hooks.gas, hooks.runOnRevert = nil, 0, true
		t.Cleanup(func() { hooks.storageHook = nil })

		for _, tc := range []struct {
			name      string
			bytecode  string
			omitSlot  bool
			hookWrite func(sdk.Context)
			wantPre   map[common.Hash]common.Hash
			wantPost  map[common.Hash]common.Hash
		}{
			{name: "read only", bytecode: "0x6002545000"},
			{name: "read omitted slot", bytecode: "0x6002545000", omitSlot: true},
			{
				name: "reverted call then hook publishes original SDK value", bytecode: "0x6002545060006000fd",
				hookWrite: func(ctx sdk.Context) {
					child, write := ctx.CacheContext()
					keeper.SetState(child, target, slot, stored.Bytes())
					write()
				},
				wantPre: map[common.Hash]common.Hash{slot: overridden}, wantPost: map[common.Hash]common.Hash{slot: stored},
			},
			{
				name: "reverted call then hook discards original SDK value", bytecode: "0x6002545060006000fd",
				hookWrite: func(ctx sdk.Context) {
					child, _ := ctx.CacheContext()
					keeper.SetState(child, target, slot, stored.Bytes())
				},
			},
			{
				name: "EVM writes original SDK value", bytecode: "0x600360025500",
				wantPre: map[common.Hash]common.Hash{slot: overridden}, wantPost: map[common.Hash]common.Hash{slot: stored},
			},
			{
				name: "successful hook publishes nested write", bytecode: "0x6002545000",
				hookWrite: func(ctx sdk.Context) {
					child, write := ctx.CacheContext()
					keeper.SetState(child, target, slot, hookValue.Bytes())
					write()
				},
				wantPre: map[common.Hash]common.Hash{slot: overridden}, wantPost: map[common.Hash]common.Hash{slot: hookValue},
			},
			{
				name: "hook discards nested write", bytecode: "0x6002545000",
				hookWrite: func(ctx sdk.Context) {
					child, _ := ctx.CacheContext()
					keeper.SetState(child, target, slot, hookValue.Bytes())
				},
			},
			{
				name: "successful hook deletes slot", bytecode: "0x6002545000",
				hookWrite: func(ctx sdk.Context) { keeper.DeleteState(ctx, target, slot) },
				wantPre:   map[common.Hash]common.Hash{slot: overridden},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var hookReads []common.Hash
				hooks.storageHook = func(hookCtx sdk.Context) {
					hookReads = append(hookReads, keeper.GetState(hookCtx, target, slot))
					if tc.hookWrite != nil {
						tc.hookWrite(hookCtx)
					}
				}
				hooks.calls = nil
				code := hexutil.Bytes(common.FromHex(tc.bytecode))
				storage := map[common.Hash]common.Hash{}
				if !tc.omitSlot {
					storage[slot] = overridden
				}
				config := map[string]any{
					"tracer":       "prestateTracer",
					"tracerConfig": map[string]bool{"diffMode": true},
					"stateOverrides": rpctypes.StateOverride{
						target: {Code: &code, State: &storage},
					},
				}
				type account struct {
					Storage map[common.Hash]common.Hash
				}
				var diff struct {
					Pre  map[common.Address]account
					Post map[common.Address]account
				}
				args := vmtypes.TransactionArgs{To: &target}
				var standalone json.RawMessage
				require.NoError(t, client.Call(&standalone, "debug_traceCall", args, height, config))
				require.NoError(t, json.Unmarshal(standalone, &diff))
				require.Len(t, hooks.calls, 1)
				require.Equal(t, []common.Hash{stored}, hookReads, "the override must not change SDK reads in the hook")
				if tc.wantPre != nil {
					require.Equal(t, tc.wantPre, diff.Pre[target].Storage)
				} else {
					require.NotContains(t, diff.Pre, target)
				}
				switch {
				case tc.wantPost != nil:
					require.Equal(t, tc.wantPost, diff.Post[target].Storage)
				case tc.wantPre == nil:
					require.NotContains(t, diff.Post, target)
				default:
					require.Empty(t, diff.Post[target].Storage)
				}

				config["tracer"] = "muxTracer"
				config["tracerConfig"] = json.RawMessage(`{
					"prestateTracer":{"diffMode":true},
					"muxTracer":{
						"prestateTracer":{"diffMode":true},
						"muxTracer":{"prestateTracer":{"diffMode":true,"disableStorage":true}}
					}
				}`)
				var mux struct {
					Prestate json.RawMessage `json:"prestateTracer"`
					Nested   struct {
						Prestate json.RawMessage `json:"prestateTracer"`
						Nested   struct {
							Prestate json.RawMessage `json:"prestateTracer"`
						} `json:"muxTracer"`
					} `json:"muxTracer"`
				}
				require.NoError(t, client.Call(&mux, "debug_traceCall", args, height, config))
				require.JSONEq(t, string(standalone), string(mux.Prestate))
				require.JSONEq(t, string(standalone), string(mux.Nested.Prestate))
				require.JSONEq(t, `{"pre":{},"post":{}}`, string(mux.Nested.Nested.Prestate))
				require.Equal(t, stored, keeper.GetState(ctx, target, slot))
			})
		}
	})
}
