package integration

import (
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
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cosmos/evm/testutil/integration/evm/network"
	"github.com/cosmos/evm/utils"
	vmkeeper "github.com/cosmos/evm/x/vm/keeper"
	"github.com/cosmos/evm/x/vm/statedb"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	vmglobal "github.com/cosmos/evm/x/vm/tracer/global"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

type traceDenial struct{}

func (traceDenial) Error() string      { return "denied" }
func (traceDenial) RevertData() []byte { return []byte{0xde, 0xad} }

type encodedInfrastructure struct{}

func (encodedInfrastructure) Error() string { return "storage unavailable" }

// encodedObserver preserves joined causes without carrying its own revert data.
type encodedObserver struct{ cause error }

func (e encodedObserver) Error() string   { return e.cause.Error() }
func (e encodedObserver) Unwrap() []error { return []error{encodedInfrastructure{}, e.cause} }

type policyTestHooks struct {
	keeper       *vmkeeper.Keeper
	failure      *error
	override     *error
	firstFailure *error
	target       common.Address
	gas          *uint64
}

func (h policyTestHooks) PostTxProcessing(ctx sdk.Context, _ common.Address, _ core.Message, receipt *ethtypes.Receipt) error {
	ctx.GasMeter().ConsumeGas(*h.gas, "test post hook")
	if receipt.Status != ethtypes.ReceiptStatusSuccessful {
		return nil
	}
	if *h.override != nil {
		return *h.override
	}
	if receipt.TransactionIndex == 0 && *h.firstFailure != nil {
		return *h.firstFailure
	}
	if *h.failure != nil {
		return *h.failure
	}
	h.keeper.SetState(ctx, h.target, common.HexToHash("0x2"), common.HexToHash("0x7").Bytes())
	return nil
}

func (h policyTestHooks) EstimatePostTxProcessing(ctx sdk.Context, sender common.Address, msg core.Message, receipt *ethtypes.Receipt) error {
	return h.PostTxProcessing(ctx, sender, msg, receipt)
}

type finalizingTrace struct {
	vmglobal.Collector
	failure error
	start   func(*tracing.VMContext)
	end     func(error)
}

func (t *finalizingTrace) Hooks() *tracing.Hooks {
	hooks := *t.Collector.Hooks()
	start := hooks.OnTxStart
	hooks.OnTxStart = func(ctx *tracing.VMContext, tx *ethtypes.Transaction, sender common.Address) {
		if start != nil {
			start(ctx, tx, sender)
		}
		if t.start != nil {
			t.start(ctx)
		}
	}
	end := hooks.OnTxEnd
	hooks.OnTxEnd = func(receipt *ethtypes.Receipt, err error) {
		if t.end != nil {
			t.end(err)
		}
		if end != nil {
			end(receipt, err)
		}
		if t.failure != nil {
			t.LatchError(t.failure)
		}
	}
	return &hooks
}

func TestHistoricalPolicyTrace(t *testing.T) {
	nw := network.NewUnitTestNetwork(createNetworkApp)
	ctx := nw.GetContext()
	keeper := nw.App.GetEVMKeeper()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	target := common.HexToAddress("0x1234")
	state := nw.GetStateDB()
	state.SetCode(target, common.FromHex("0x600160005500"), tracing.CodeChangeUnspecified)
	require.NoError(t, state.Commit())
	blockTime, err := utils.SafeUint64(ctx.BlockTime().Unix())
	require.NoError(t, err)
	signer := ethtypes.MakeSigner(vmtypes.GetEthChainConfig(), big.NewInt(ctx.BlockHeight()), blockTime)
	tx, err := ethtypes.SignNewTx(key, signer, &ethtypes.LegacyTx{To: &target, Gas: 200000, GasPrice: big.NewInt(0), Value: big.NewInt(0)})
	require.NoError(t, err)
	msg := &vmtypes.MsgEthereumTx{}
	msg.FromEthereumTx(tx)
	var failure error
	var hookFailure error
	var firstHookFailure error
	var infos []vmtracer.ExecutionInfo
	var observed []common.Hash
	var hookObserved []common.Hash
	var endings []error
	var hookGas uint64
	keeper.SetHooks(policyTestHooks{keeper: keeper, failure: &failure, override: &hookFailure, firstFailure: &firstHookFailure, target: target, gas: &hookGas})
	keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.Tracer) {
		infos = append(infos, info)
		ctx, tr := vmglobal.TxTraceFactory(ctx, info)
		return ctx, &finalizingTrace{Collector: tr.(vmglobal.Collector), failure: failure, end: func(err error) { endings = append(endings, err) }, start: func(ctx *tracing.VMContext) {
			observed = append(observed, ctx.StateDB.GetState(target, common.Hash{}))
			hookObserved = append(hookObserved, ctx.StateDB.GetState(target, common.HexToHash("0x2")))
		}}
	})
	// The keeper installs hooks once. Start each sequential case with fresh hook
	// inputs and observations, and discard its SDK writes with its cache.
	newCase := func(parent sdk.Context) (sdk.Context, *vmtypes.QueryTraceTxRequest) {
		failure, hookFailure, firstHookFailure, hookGas = nil, nil, nil, 0
		infos, observed, hookObserved, endings = nil, nil, nil, nil
		ctx, _ := parent.CacheContext()
		return ctx, &vmtypes.QueryTraceTxRequest{Msg: msg, BlockNumber: ctx.BlockHeight(), BlockTime: ctx.BlockTime(), BlockMaxGas: 30000000}
	}
	stateAt := func(ctx sdk.Context) *statedb.StateDB {
		return statedb.New(ctx, keeper, statedb.NewEmptyTxConfig())
	}
	for _, tracerName := range []string{"", "callTracer", "callTracerLegacy"} {
		t.Run(tracerName+" denial", func(t *testing.T) {
			ctx, req := newCase(ctx)
			failure = traceDenial{}
			req.TraceConfig = &vmtypes.TraceConfig{Tracer: tracerName}
			response, err := keeper.TraceTx(ctx, req)
			require.NoError(t, err)
			var result map[string]any
			require.NoError(t, json.Unmarshal(response.Data, &result))
			if tracerName == "" {
				require.Equal(t, true, result["failed"])
				require.Equal(t, "0xdead", result["returnValue"])
			} else {
				require.Equal(t, "execution reverted", result["error"])
				require.Equal(t, "0xdead", result["output"])
			}
			require.Equal(t, common.Hash{}, stateAt(ctx).GetState(target, common.Hash{}))
			require.True(t, infos[len(infos)-1].Commit)
		})
	}
	t.Run("infrastructure", func(t *testing.T) {
		ctx, req := newCase(ctx)
		for _, tc := range []struct {
			cause   error
			message string
		}{
			{errors.Join(traceDenial{}, errors.New("observer failure")), "observer failure"},
			{encodedInfrastructure{}, "storage unavailable"},
		} {
			failure = tc.cause
			deliveryCtx, _ := ctx.CacheContext()
			deliveryCtx = deliveryCtx.WithGasMeter(storetypes.NewGasMeter(200000))
			delivery, err := keeper.ApplyTransaction(deliveryCtx, tx)
			require.ErrorContains(t, err, tc.message)
			require.Nil(t, delivery)
			require.Equal(t, uint64(200000), deliveryCtx.GasMeter().GasConsumed())
			deliveryCtx = deliveryCtx.WithGasMeter(storetypes.NewInfiniteGasMeter())
			require.Equal(t, common.Hash{}, keeper.GetState(deliveryCtx, target, common.Hash{}))
			response, err := keeper.TraceTx(ctx, req)
			require.ErrorContains(t, err, tc.message)
			require.Nil(t, response)
		}
	})
	t.Run("trace matches delivery for domain failures and rejects", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			hook     error
			observer error
			reject   string
		}{
			{"hook encoded", traceDenial{}, nil, ""},
			{"hook mixed", errors.Join(traceDenial{}, encodedInfrastructure{}), nil, "storage unavailable"},
			{"hook plain", errors.New("hook unavailable"), nil, "hook unavailable"},
			{"reverted root encoded", nil, encodedObserver{cause: encodedInfrastructure{}}, "storage unavailable"},
			{"reverted root mixed", nil, encodedObserver{cause: errors.Join(traceDenial{}, encodedInfrastructure{})}, "storage unavailable"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, req := newCase(ctx)
				state := stateAt(ctx)
				code := "0x600160005500"
				hookFailure = tc.hook
				if tc.observer != nil {
					code = "0x601260005360016000fd"
				}
				state.SetCode(target, common.FromHex(code), tracing.CodeChangeUnspecified)
				require.NoError(t, state.Commit())
				if tc.observer != nil {
					baselineCtx, _ := ctx.CacheContext()
					baselineCtx = baselineCtx.WithGasMeter(storetypes.NewGasMeter(200000))
					response, err := keeper.ApplyTransaction(baselineCtx, tx)
					require.NoError(t, err)
					require.Equal(t, vm.ErrExecutionReverted.Error(), response.VmError)
					require.Equal(t, []byte{0x12}, response.Ret)
				}
				failure = tc.observer
				deliveryCtx, _ := ctx.CacheContext()
				deliveryCtx = deliveryCtx.WithGasMeter(storetypes.NewGasMeter(200000))
				delivery, err := keeper.ApplyTransaction(deliveryCtx, tx)
				req.TraceConfig = &vmtypes.TraceConfig{Tracer: "callTracer"}
				if tc.reject != "" {
					require.ErrorContains(t, err, "EVM execution rejected")
					require.ErrorContains(t, err, tc.reject)
					require.Nil(t, delivery)
					require.Equal(t, uint64(200000), deliveryCtx.GasMeter().GasConsumed())
					deliveryCtx = deliveryCtx.WithGasMeter(storetypes.NewInfiniteGasMeter())
					require.Equal(t, common.Hash{}, keeper.GetState(deliveryCtx, target, common.Hash{}))
					require.Equal(t, common.Hash{}, keeper.GetState(deliveryCtx, target, common.HexToHash("0x2")))
					response, err := keeper.TraceTx(ctx, req)
					require.ErrorContains(t, err, "EVM execution rejected")
					require.ErrorContains(t, err, tc.reject)
					require.Nil(t, response)
					return
				}
				require.NoError(t, err)
				require.True(t, delivery.Failed())
				require.Equal(t, vm.ErrExecutionReverted.Error(), delivery.VmError)
				require.Equal(t, []byte{0xde, 0xad}, delivery.Ret)
				require.Equal(t, common.Hash{}, keeper.GetState(deliveryCtx, target, common.Hash{}))
				require.Equal(t, common.Hash{}, keeper.GetState(deliveryCtx, target, common.HexToHash("0x2")))
				response, err := keeper.TraceTx(ctx, req)
				require.NoError(t, err)
				var result map[string]any
				require.NoError(t, json.Unmarshal(response.Data, &result))
				require.Equal(t, delivery.VmError, result["error"])
				traceGas, err := hexutil.DecodeUint64(result["gasUsed"].(string))
				require.NoError(t, err)
				require.Equal(t, delivery.GasUsed, traceGas)
				require.Equal(t, "0xdead", result["output"])
				require.Equal(t, common.Hash{}, stateAt(ctx).GetState(target, common.Hash{}))
				t.Logf("hook domain failure: VmError=%q Ret=%s GasUsed=%d TraceTx=%s; state unchanged", delivery.VmError, hexutil.Encode(delivery.Ret), delivery.GasUsed, response.Data)
			})
		}
	})
	t.Run("child failure and later sibling match delivery", func(t *testing.T) {
		ctx, _ := newCase(ctx)
		child := common.HexToAddress("0x4567")
		later := common.HexToAddress("0x4568")
		state := stateAt(ctx)
		state.SetCode(child, common.FromHex("0x60006000fd"), tracing.CodeChangeUnspecified)
		state.SetCode(later, common.FromHex("0x600160005500"), tracing.CodeChangeUnspecified)
		require.NoError(t, state.Commit())
		for _, caught := range []bool{true, false} {
			name := "uncaught"
			code := "0x6000600060006000600061456761fffff150600160005360016000fd"
			if caught {
				name = "caught"
				code = "0x6000600060006000600061456761fffff1506000600060006000600061456861fffff15000"
			}
			t.Run(name, func(t *testing.T) {
				ctx, req := newCase(ctx)
				state := stateAt(ctx)
				state.SetCode(target, common.FromHex(code), tracing.CodeChangeUnspecified)
				require.NoError(t, state.Commit())
				deliveryCtx, _ := ctx.CacheContext()
				delivery, err := keeper.ApplyTransaction(deliveryCtx, tx)
				require.NoError(t, err)
				require.Equal(t, !caught, delivery.Failed())
				req.TraceConfig = &vmtypes.TraceConfig{Tracer: "callTracer"}
				response, err := keeper.TraceTx(ctx, req)
				require.NoError(t, err)
				var result map[string]any
				require.NoError(t, json.Unmarshal(response.Data, &result))
				calls := result["calls"].([]any)
				require.Equal(t, "execution reverted", calls[0].(map[string]any)["error"])
				if caught {
					require.NotContains(t, result, "error")
					require.Len(t, calls, 2)
					require.NotContains(t, calls[1].(map[string]any), "error")
					require.Equal(t, common.HexToHash("0x1"), keeper.GetState(deliveryCtx, later, common.Hash{}))
				} else {
					require.Equal(t, delivery.VmError, result["error"])
					require.Equal(t, "0x"+common.Bytes2Hex(delivery.Ret), result["output"])
					require.Len(t, calls, 1)
					require.Equal(t, common.Hash{}, keeper.GetState(deliveryCtx, later, common.Hash{}))
				}
				require.Equal(t, common.Hash{}, stateAt(ctx).GetState(later, common.Hash{}))
			})
		}
	})
	t.Run("success", func(t *testing.T) {
		ctx, req := newCase(ctx)
		req.TraceConfig = &vmtypes.TraceConfig{}
		response, err := keeper.TraceTx(ctx, req)
		require.NoError(t, err)
		var result map[string]any
		require.NoError(t, json.Unmarshal(response.Data, &result))
		require.Equal(t, false, result["failed"])
		require.Len(t, endings, 1)
		require.NoError(t, endings[0])
		require.Equal(t, common.Hash{}, stateAt(ctx).GetState(target, common.Hash{}))
	})
	t.Run("invalid predecessor is skipped", func(t *testing.T) {
		ctx, req := newCase(ctx)
		invalid, err := ethtypes.SignNewTx(key, signer, &ethtypes.LegacyTx{To: &target, Gas: 1, GasPrice: big.NewInt(0), Value: big.NewInt(0)})
		require.NoError(t, err)
		predecessor := &vmtypes.MsgEthereumTx{}
		predecessor.FromEthereumTx(invalid)
		req.Predecessors = []*vmtypes.MsgEthereumTx{predecessor}
		response, err := keeper.TraceTx(ctx, req)
		require.NoError(t, err)
		var result map[string]any
		require.NoError(t, json.Unmarshal(response.Data, &result))
		require.Equal(t, false, result["failed"])
		require.Len(t, infos, 2)
		require.Len(t, endings, 2)
		require.ErrorIs(t, endings[0], core.ErrIntrinsicGas)
		require.NoError(t, endings[1])
		require.Equal(t, []common.Hash{{}, {}}, observed)
		require.Equal(t, common.Hash{}, stateAt(ctx).GetState(target, common.Hash{}))
		failure = errors.New("observer failure")
		_, err = keeper.TraceTx(ctx, req)
		require.ErrorContains(t, err, "observer failure")
	})
	t.Run("predecessor hook gas error aborts trace", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			cause error
		}{
			{"intrinsic", core.ErrIntrinsicGas},
			{"wrapped intrinsic", fmt.Errorf("hook: %w", core.ErrIntrinsicGas)},
			{"floor", core.ErrFloorDataGas},
			{"wrapped floor", fmt.Errorf("hook: %w", core.ErrFloorDataGas)},
			{"uint overflow", core.ErrGasUintOverflow},
			{"wrapped uint overflow", fmt.Errorf("hook: %w", core.ErrGasUintOverflow)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, req := newCase(ctx)
				firstHookFailure = tc.cause
				req.Predecessors = []*vmtypes.MsgEthereumTx{msg}
				traceCtx, _ := ctx.CacheContext()

				response, err := keeper.TraceTx(traceCtx, req)

				require.ErrorContains(t, err, tc.cause.Error())
				require.Equal(t, codes.Internal, status.Code(err))
				require.Nil(t, response)
				require.Len(t, infos, 1)
				require.Equal(t, []common.Hash{{}}, observed)
				require.Len(t, endings, 1)
				require.NoError(t, endings[0])
				require.Equal(t, common.Hash{}, keeper.GetState(traceCtx, target, common.Hash{}))
				require.Equal(t, common.Hash{}, keeper.GetState(ctx, target, common.Hash{}))
			})
		}
	})
	t.Run("trace call remains read only", func(t *testing.T) {
		ctx, _ := newCase(ctx)
		args, err := json.Marshal(map[string]string{"to": target.Hex(), "gas": "0x30d40"})
		require.NoError(t, err)
		call := &vmtypes.QueryTraceCallRequest{Args: args, GasCap: 200000, BlockNumber: ctx.BlockHeight(), BlockTime: ctx.BlockTime()}
		_, err = keeper.TraceCall(ctx, call)
		require.NoError(t, err)
		require.Len(t, infos, 1)
		require.False(t, infos[0].Commit)
		failure = traceDenial{}
		response, err := keeper.TraceCall(ctx, call)
		require.NoError(t, err)
		t.Logf("TraceCall=%s", response.Data)
		var result map[string]any
		require.NoError(t, json.Unmarshal(response.Data, &result))
		require.Equal(t, true, result["failed"])
		require.Equal(t, "0xdead", result["returnValue"])
		require.Len(t, infos, 2)
		require.False(t, infos[1].Commit)
		require.Equal(t, common.Hash{}, stateAt(ctx).GetState(target, common.Hash{}))
		require.Equal(t, common.Hash{}, stateAt(ctx).GetState(target, common.HexToHash("0x2")))
	})
	t.Run("call and estimate remain read only", func(t *testing.T) {
		ctx, _ := newCase(ctx)
		args, err := json.Marshal(map[string]string{"to": target.Hex(), "gas": "0x30d40"})
		require.NoError(t, err)
		request := &vmtypes.EthCallRequest{Args: args, GasCap: 200000}
		_, err = keeper.EthCall(ctx, request)
		require.NoError(t, err)
		_, err = keeper.EstimateGas(ctx, request)
		require.NoError(t, err)
		require.NotEmpty(t, infos)
		for _, info := range infos {
			require.False(t, info.Commit)
		}
		require.Equal(t, common.Hash{}, stateAt(ctx).GetState(target, common.Hash{}))
		require.Equal(t, common.Hash{}, stateAt(ctx).GetState(target, common.HexToHash("0x2")))
	})
	t.Run("estimate domain failure retains revert data without persisting state", func(t *testing.T) {
		ctx, _ := newCase(ctx)
		failure = traceDenial{}
		args, err := json.Marshal(map[string]string{"to": target.Hex(), "gas": "0x30d40"})
		require.NoError(t, err)

		response, err := keeper.EstimateGas(ctx, &vmtypes.EthCallRequest{Args: args, GasCap: 200000})

		require.NoError(t, err)
		require.NotNil(t, response)
		evmState := stateAt(ctx).GetState(target, common.Hash{})
		hookState := stateAt(ctx).GetState(target, common.HexToHash("0x2"))
		t.Logf("EstimateGas: err=%v VmError=%q Ret=%s Gas=%d EVM storage=%s hook storage=%s", err, response.VmError, hexutil.Encode(response.Ret), response.Gas, evmState, hookState)
		require.Equal(t, vm.ErrExecutionReverted.Error(), response.VmError)
		require.Equal(t, []byte{0xde, 0xad}, response.Ret)
		require.NotEmpty(t, infos)
		for _, info := range infos {
			require.False(t, info.Commit)
		}
		require.Equal(t, common.Hash{}, evmState)
		require.Equal(t, common.Hash{}, hookState)
	})
	t.Run("final tracer gas includes hook and hook out of gas", func(t *testing.T) {
		ctx, req := newCase(ctx)
		response, err := keeper.TraceTx(ctx, req)
		require.NoError(t, err)
		var before map[string]any
		require.NoError(t, json.Unmarshal(response.Data, &before))
		hookGas = 80000
		response, err = keeper.TraceTx(ctx, req)
		require.NoError(t, err)
		var after map[string]any
		require.NoError(t, json.Unmarshal(response.Data, &after))
		require.Greater(t, after["gas"].(float64), before["gas"].(float64))
		hookGas = 200000
		response, err = keeper.TraceTx(ctx, req)
		require.NoError(t, err)
		var out map[string]any
		require.NoError(t, json.Unmarshal(response.Data, &out))
		require.Equal(t, true, out["failed"])
		require.Equal(t, float64(200000), out["gas"])
		require.Equal(t, common.Hash{}, stateAt(ctx).GetState(target, common.Hash{}))
	})
	t.Run("preceding and block denial rollback", func(t *testing.T) {
		ctx, req := newCase(ctx)
		failure = traceDenial{}
		req.Predecessors = []*vmtypes.MsgEthereumTx{msg}
		_, err := keeper.TraceTx(ctx, req)
		require.NoError(t, err)
		require.Equal(t, []common.Hash{{}, {}}, observed)
		require.Len(t, infos, 2)
		require.True(t, infos[0].Commit)
		require.True(t, infos[1].Commit)
		observed, infos = nil, nil
		block, err := keeper.TraceBlock(ctx, &vmtypes.QueryTraceBlockRequest{Txs: []*vmtypes.MsgEthereumTx{msg, msg}, BlockNumber: ctx.BlockHeight(), BlockTime: ctx.BlockTime(), BlockMaxGas: 30000000})
		require.NoError(t, err)
		var results []struct {
			Result json.RawMessage `json:"result"`
			Error  string          `json:"error"`
		}
		require.NoError(t, json.Unmarshal(block.Data, &results))
		require.Len(t, results, 2)
		for _, result := range results {
			require.Empty(t, result.Error)
			require.Contains(t, string(result.Result), `"failed":true`)
		}
		require.Equal(t, []common.Hash{{}, {}}, observed)
		require.True(t, infos[0].Commit)
		require.True(t, infos[1].Commit)
		require.Equal(t, common.Hash{}, stateAt(ctx).GetState(target, common.Hash{}))
		failure = nil
		observed, hookObserved = nil, nil
		_, err = keeper.TraceBlock(ctx, &vmtypes.QueryTraceBlockRequest{Txs: []*vmtypes.MsgEthereumTx{msg, msg}, BlockNumber: ctx.BlockHeight(), BlockTime: ctx.BlockTime(), BlockMaxGas: 30000000})
		require.NoError(t, err)
		require.Equal(t, []common.Hash{{}, common.HexToHash("0x1")}, observed)
		require.Equal(t, []common.Hash{{}, common.HexToHash("0x7")}, hookObserved)
		require.Equal(t, common.Hash{}, stateAt(ctx).GetState(target, common.HexToHash("0x2")))
		require.Equal(t, common.Hash{}, stateAt(ctx).GetState(target, common.Hash{}))
	})
	t.Run("failed first transaction does not fail a later transaction", func(t *testing.T) {
		ctx, req := newCase(ctx)
		firstHookFailure = traceDenial{}
		req.TraceConfig = &vmtypes.TraceConfig{}
		req.Predecessors = []*vmtypes.MsgEthereumTx{msg}
		response, err := keeper.TraceTx(ctx, req)
		require.NoError(t, err)
		var targetResult map[string]any
		require.NoError(t, json.Unmarshal(response.Data, &targetResult))
		require.Equal(t, false, targetResult["failed"])
		require.Equal(t, []common.Hash{{}, {}}, observed)
		observed = nil
		block, err := keeper.TraceBlock(ctx, &vmtypes.QueryTraceBlockRequest{Txs: []*vmtypes.MsgEthereumTx{msg, msg}, BlockNumber: ctx.BlockHeight(), BlockTime: ctx.BlockTime(), BlockMaxGas: 30000000})
		require.NoError(t, err)
		var results []struct {
			Result json.RawMessage `json:"result"`
			Error  string          `json:"error"`
		}
		require.NoError(t, json.Unmarshal(block.Data, &results))
		require.Len(t, results, 2)
		for i, expected := range []bool{true, false} {
			require.Empty(t, results[i].Error)
			var entry map[string]any
			require.NoError(t, json.Unmarshal(results[i].Result, &entry))
			require.Equal(t, expected, entry["failed"])
			if i == 0 {
				require.Equal(t, "0xdead", entry["returnValue"])
			}
		}
		require.Equal(t, []common.Hash{{}, {}}, observed)
		require.Equal(t, common.Hash{}, stateAt(ctx).GetState(target, common.Hash{}))
	})
	t.Run("domain failure overrides existing VM revert", func(t *testing.T) {
		ctx, req := newCase(ctx)
		state := stateAt(ctx)
		state.SetCode(target, common.FromHex("0x601260005360016000fd"), tracing.CodeChangeUnspecified)
		require.NoError(t, state.Commit())
		failure = traceDenial{}
		req.TraceConfig = &vmtypes.TraceConfig{Tracer: "callTracer"}
		response, err := keeper.TraceTx(ctx, req)
		require.NoError(t, err)
		var result map[string]any
		require.NoError(t, json.Unmarshal(response.Data, &result))
		require.Equal(t, "execution reverted", result["error"])
		require.Equal(t, "0xdead", result["output"])
		require.Len(t, endings, 1)
		require.ErrorIs(t, endings[0], vm.ErrExecutionReverted)
	})
	t.Run("read-only reverted root classifies domain and observer errors", func(t *testing.T) {
		ctx, _ := newCase(ctx)
		state := stateAt(ctx)
		state.SetCode(target, common.FromHex("0x601260005360016000fd"), tracing.CodeChangeUnspecified)
		require.NoError(t, state.Commit())
		args, err := json.Marshal(map[string]string{"to": target.Hex(), "gas": "0x30d40"})
		require.NoError(t, err)
		failure = traceDenial{}
		semantic, err := keeper.EthCall(ctx, &vmtypes.EthCallRequest{Args: args, GasCap: 200000})
		require.NoError(t, err)
		require.True(t, semantic.Failed())
		require.Equal(t, "execution reverted", semantic.VmError)
		require.Equal(t, []byte{0xde, 0xad}, semantic.Ret)
		require.Equal(t, common.Hash{}, keeper.GetState(ctx, target, common.Hash{}))
		failure = encodedObserver{cause: encodedInfrastructure{}}
		response, err := keeper.EthCall(ctx, &vmtypes.EthCallRequest{Args: args, GasCap: 200000})
		require.ErrorContains(t, err, "storage unavailable")
		require.Nil(t, response)
		trace, err := keeper.TraceCall(ctx, &vmtypes.QueryTraceCallRequest{Args: args, GasCap: 200000, BlockNumber: ctx.BlockHeight(), BlockTime: ctx.BlockTime(), TraceConfig: &vmtypes.TraceConfig{Tracer: "callTracer"}})
		require.ErrorContains(t, err, "storage unavailable")
		require.Nil(t, trace)
		failure = errors.Join(traceDenial{}, errors.New("independent observer failure"))
		_, err = keeper.EthCall(ctx, &vmtypes.EthCallRequest{Args: args, GasCap: 200000})
		require.ErrorContains(t, err, "independent observer failure")
		_, err = keeper.TraceCall(ctx, &vmtypes.QueryTraceCallRequest{Args: args, GasCap: 200000, BlockNumber: ctx.BlockHeight(), BlockTime: ctx.BlockTime()})
		require.ErrorContains(t, err, "independent observer failure")
	})
	t.Run("read-only semantic denial materializes domain outcome", func(t *testing.T) {
		ctx, _ := newCase(ctx)
		state := stateAt(ctx)
		state.SetCode(target, common.FromHex("0x5b600056"), tracing.CodeChangeUnspecified)
		require.NoError(t, state.Commit())
		failure = traceDenial{}
		args, err := json.Marshal(map[string]string{"to": target.Hex(), "gas": "0x30d40"})
		require.NoError(t, err)
		response, err := keeper.EthCall(ctx, &vmtypes.EthCallRequest{Args: args, GasCap: 200000})
		require.NoError(t, err)
		require.True(t, response.Failed())
		require.Equal(t, vm.ErrExecutionReverted.Error(), response.VmError)
		require.Equal(t, []byte{0xde, 0xad}, response.Ret)
		require.Equal(t, common.Hash{}, keeper.GetState(ctx, target, common.Hash{}))
	})
	t.Run("committing internal call charges by failure origin", func(t *testing.T) {
		ctx, _ := newCase(ctx)
		sender := crypto.PubkeyToAddress(key.PublicKey)
		accounts := nw.App.GetAccountKeeper()
		accounts.SetAccount(ctx, accounts.NewAccountWithAddress(ctx, sender.Bytes()))
		const revertDead = "61dead6000526002601efd"
		denial := fmt.Errorf("policy check: %w", traceDenial{})
		for _, tc := range []struct {
			name, suffix string
			denial       error
		}{
			{"domain denial", "00", denial},
			{"contract revert", revertDead, nil},
			{"domain denial over contract revert", revertDead, denial},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, _ := newCase(ctx)
				state := stateAt(ctx)
				state.SetCode(target, common.FromHex("0x6001600055"+tc.suffix), tracing.CodeChangeUnspecified)
				require.NoError(t, state.Commit())
				failure = tc.denial
				callCtx := ctx.WithGasMeter(storetypes.NewGasMeter(10_000_000))
				meter := callCtx.GasMeter()
				meter.ConsumeGas(731, "prior SDK work")
				before := meter.GasConsumed()
				response, err := keeper.CallEVMWithData(callCtx, stateAt(callCtx), sender, &target, nil, true, false, big.NewInt(200_000))
				require.ErrorIs(t, err, vmtypes.ErrVMExecution)
				require.ErrorContains(t, err, "execution reverted")
				space, code, _ := errorsmod.ABCIInfo(err, false)
				require.Equal(t, vmtypes.ErrVMExecution.Codespace(), space)
				require.Equal(t, vmtypes.ErrVMExecution.ABCICode(), code)
				require.NotNil(t, response)
				require.True(t, response.Failed())
				require.Equal(t, "execution reverted", response.VmError)
				require.Equal(t, []byte{0xde, 0xad}, response.Ret)
				require.Positive(t, response.GasUsed)
				require.Less(t, response.GasUsed, uint64(200_000))
				if tc.denial == nil {
					require.NotErrorIs(t, err, denial)
					require.Equal(t, meter.Limit(), meter.GasConsumed())
				} else {
					require.ErrorIs(t, err, tc.denial)
					var typed traceDenial
					require.ErrorAs(t, err, &typed)
					require.ErrorContains(t, err, tc.denial.Error())
					data, ok := vmtypes.DomainRevertData(err)
					require.True(t, ok)
					require.Equal(t, response.Ret, data)
					require.Equal(t, response.GasUsed, meter.GasConsumed()-before)
				}
				require.Equal(t, common.Hash{}, keeper.GetState(ctx, target, common.Hash{}))
			})
		}
	})
	t.Run("VM error takes priority over later Go error at tx end", func(t *testing.T) {
		ctx, _ := newCase(ctx)
		state := stateAt(ctx)
		state.SetCode(target, common.FromHex("0x601260005360016000fd"), tracing.CodeChangeUnspecified)
		require.NoError(t, state.Commit())
		cfg, err := keeper.EVMConfig(ctx, ctx.BlockHeader().ProposerAddress)
		require.NoError(t, err)
		cfg.FeeMarketParams.MinGasMultiplier = sdkmath.LegacyNewDec(2)
		message, err := core.TransactionToMessage(tx, signer, cfg.BaseFee)
		require.NoError(t, err)
		var ends []error
		hooks := &tracing.Hooks{OnTxEnd: func(_ *ethtypes.Receipt, err error) { ends = append(ends, err) }}
		_, err = keeper.ApplyMessageWithConfig(ctx, stateAt(ctx), *message, hooks, false, false, cfg, statedb.NewEmptyTxConfig(), false, nil)
		require.Error(t, err)
		require.Len(t, ends, 1)
		require.ErrorIs(t, ends[0], vm.ErrExecutionReverted)
	})
	t.Run("direct execution keeps VM result and enforcement cause", func(t *testing.T) {
		ctx, _ := newCase(ctx)
		state := stateAt(ctx)
		state.SetCode(target, common.FromHex("0x601260005360016000fd"), tracing.CodeChangeUnspecified)
		require.NoError(t, state.Commit())
		cfg, err := keeper.EVMConfig(ctx, ctx.BlockHeader().ProposerAddress)
		require.NoError(t, err)
		message, err := core.TransactionToMessage(tx, signer, cfg.BaseFee)
		require.NoError(t, err)
		manager := vmtracer.New(nil)
		execCtx := vmtracer.WithManager(ctx, manager)
		txConfig := statedb.NewEmptyTxConfig()
		execCtx, raw := vmglobal.TxTraceFactory(execCtx, vmtracer.ExecutionInfo{Message: *message, Commit: true})
		manager.InstallGlobal(&finalizingTrace{Collector: raw.(vmglobal.Collector), failure: encodedObserver{cause: encodedInfrastructure{}}})
		stateDB := statedb.New(execCtx, keeper, txConfig)
		response, err := keeper.ApplyMessageWithConfig(execCtx, stateDB, *message, manager.Hooks(), true, false, cfg, txConfig, false, nil)
		require.ErrorContains(t, err, "storage unavailable")
		require.NotNil(t, response)
		require.Equal(t, "execution reverted", response.VmError)
		require.Equal(t, []byte{0x12}, response.Ret)
		require.Positive(t, response.GasUsed)
		require.Equal(t, common.Hash{}, stateAt(ctx).GetState(target, common.Hash{}))
	})
	t.Run("encoded observer failure survives invalid predecessor", func(t *testing.T) {
		ctx, req := newCase(ctx)
		req.TraceConfig = &vmtypes.TraceConfig{Tracer: "callTracer"}
		state := stateAt(ctx)
		state.SetCode(target, common.FromHex("0x601260005360016000fd"), tracing.CodeChangeUnspecified)
		require.NoError(t, state.Commit())
		invalid, err := ethtypes.SignNewTx(key, signer, &ethtypes.LegacyTx{To: &target, Gas: 1, GasPrice: big.NewInt(0), Value: big.NewInt(0)})
		require.NoError(t, err)
		predecessor := &vmtypes.MsgEthereumTx{}
		predecessor.FromEthereumTx(invalid)
		req.Predecessors = []*vmtypes.MsgEthereumTx{predecessor}
		for _, cause := range []error{encodedInfrastructure{}, errors.Join(traceDenial{}, encodedInfrastructure{})} {
			failure = encodedObserver{cause: cause}
			_, err := keeper.TraceTx(ctx, req)
			require.ErrorContains(t, err, "storage unavailable")
		}
	})
	t.Run("delivery remains committing", func(t *testing.T) {
		ctx, _ := newCase(ctx)
		state := stateAt(ctx)
		state.SetCode(target, common.FromHex("0x600160005500"), tracing.CodeChangeUnspecified)
		require.NoError(t, state.Commit())
		response, err := keeper.ApplyTransaction(ctx, tx)
		require.NoError(t, err)
		require.False(t, response.Failed())
		require.Len(t, infos, 1)
		require.True(t, infos[0].Commit)
		require.Equal(t, common.HexToHash("0x1"), stateAt(ctx).GetState(target, common.Hash{}))
		state = stateAt(ctx)
		state.SetState(target, common.Hash{}, common.Hash{})
		require.NoError(t, state.Commit())
		failure = traceDenial{}
		response, err = keeper.ApplyTransaction(ctx, tx)
		require.NoError(t, err)
		require.True(t, response.Failed())
		require.Equal(t, []byte{0xde, 0xad}, response.Ret)
		require.Equal(t, common.Hash{}, stateAt(ctx).GetState(target, common.Hash{}))
	})
}

func TestDeliveryWithoutHooksClassifiesDomainFailures(t *testing.T) {
	nw := network.NewUnitTestNetwork(createNetworkApp)
	ctx := nw.GetContext()
	keeper := nw.App.GetEVMKeeper()
	require.False(t, keeper.HasHooks())
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	target := common.HexToAddress("0x4567")
	state := nw.GetStateDB()
	state.SetCode(target, common.FromHex("0x600160005500"), tracing.CodeChangeUnspecified)
	require.NoError(t, state.Commit())
	blockTime, err := utils.SafeUint64(ctx.BlockTime().Unix())
	require.NoError(t, err)
	signer := ethtypes.MakeSigner(vmtypes.GetEthChainConfig(), big.NewInt(ctx.BlockHeight()), blockTime)
	tx, err := ethtypes.SignNewTx(key, signer, &ethtypes.LegacyTx{To: &target, Gas: 200000, GasPrice: big.NewInt(0), Value: big.NewInt(0)})
	require.NoError(t, err)
	var failure error
	keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.Tracer) {
		ctx, tr := vmglobal.TxTraceFactory(ctx, info)
		return ctx, &finalizingTrace{Collector: tr.(vmglobal.Collector), failure: failure}
	})
	baselineCtx, _ := ctx.CacheContext()
	baselineCtx = baselineCtx.WithGasMeter(storetypes.NewGasMeter(200000))
	baseline, err := keeper.ApplyTransaction(baselineCtx, tx)
	require.NoError(t, err)
	require.False(t, baseline.Failed())
	require.Equal(t, common.HexToHash("0x1"), keeper.GetState(baselineCtx, target, common.Hash{}))
	for _, tc := range []struct {
		name   string
		cause  error
		reject bool
	}{
		{"observer rejects", encodedObserver{cause: encodedInfrastructure{}}, true},
		{"domain fails without committing", traceDenial{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure = tc.cause
			actualCtx, _ := ctx.CacheContext()
			actualCtx = actualCtx.WithGasMeter(storetypes.NewGasMeter(200000))
			actual, err := keeper.ApplyTransaction(actualCtx, tx)
			if tc.reject {
				require.ErrorContains(t, err, "EVM execution rejected")
				require.ErrorContains(t, err, "storage unavailable")
				require.Nil(t, actual)
				require.Equal(t, actualCtx.GasMeter().Limit(), actualCtx.GasMeter().GasConsumed())
			} else {
				require.NoError(t, err)
				require.True(t, actual.Failed())
				require.Equal(t, vm.ErrExecutionReverted.Error(), actual.VmError)
				require.Equal(t, []byte{0xde, 0xad}, actual.Ret)
				require.Positive(t, actual.GasUsed)
				require.Equal(t, actual.GasUsed, actualCtx.GasMeter().GasConsumed())
				require.Less(t, actualCtx.GasMeter().GasConsumed(), actualCtx.GasMeter().Limit())
			}
			actualCtx = actualCtx.WithGasMeter(storetypes.NewInfiniteGasMeter())
			require.Equal(t, common.Hash{}, keeper.GetState(actualCtx, target, common.Hash{}))
			require.Equal(t, common.Hash{}, keeper.GetState(ctx, target, common.Hash{}))
		})
	}
}

type unmarkedDomainError struct{}

func (unmarkedDomainError) Error() string      { return "unmarked domain rejection" }
func (unmarkedDomainError) RevertData() []byte { return []byte{0xde, 0xad} }

func TestUnmarkedDomainCauseIsFailedOutcome(t *testing.T) {
	nw := network.NewUnitTestNetwork(createNetworkApp)
	ctx := nw.GetContext()
	keeper := nw.App.GetEVMKeeper()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	target := common.HexToAddress("0x4567")
	state := nw.GetStateDB()
	state.SetCode(target, common.FromHex("0x600160005500"), tracing.CodeChangeUnspecified)
	require.NoError(t, state.Commit())
	blockTime, err := utils.SafeUint64(ctx.BlockTime().Unix())
	require.NoError(t, err)
	signer := ethtypes.MakeSigner(vmtypes.GetEthChainConfig(), big.NewInt(ctx.BlockHeight()), blockTime)
	tx, err := ethtypes.SignNewTx(key, signer, &ethtypes.LegacyTx{To: &target, Gas: 200000, GasPrice: big.NewInt(0), Value: big.NewInt(0)})
	require.NoError(t, err)

	keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.Tracer) {
		ctx, tr := vmglobal.TxTraceFactory(ctx, info)
		return ctx, &finalizingTrace{Collector: tr.(vmglobal.Collector), failure: unmarkedDomainError{}}
	})

	response, err := keeper.ApplyTransaction(ctx, tx)
	require.NoError(t, err, "expected unmarked domain error with revert data to yield failed receipt, not Go error")
	require.NotNil(t, response)
	require.True(t, response.Failed())
	require.Equal(t, "execution reverted", response.VmError)
	require.Equal(t, []byte{0xde, 0xad}, response.Ret)
	require.Equal(t, common.Hash{}, nw.GetStateDB().GetState(target, common.Hash{}), "state changes must not be committed on domain failure")
}

func TestUnmarkedDomainCauseTraceMatchesDelivery(t *testing.T) {
	nw := network.NewUnitTestNetwork(createNetworkApp)
	ctx := nw.GetContext()
	keeper := nw.App.GetEVMKeeper()
	require.False(t, keeper.HasHooks())
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	target := common.HexToAddress("0x4567")
	initial := common.HexToHash("0x3")
	blockTime, err := utils.SafeUint64(ctx.BlockTime().Unix())
	require.NoError(t, err)
	signer := ethtypes.MakeSigner(vmtypes.GetEthChainConfig(), big.NewInt(ctx.BlockHeight()), blockTime)
	tx, err := ethtypes.SignNewTx(key, signer, &ethtypes.LegacyTx{To: &target, Gas: 200000, GasPrice: big.NewInt(0), Value: big.NewInt(0)})
	require.NoError(t, err)
	msg := &vmtypes.MsgEthereumTx{}
	msg.FromEthereumTx(tx)
	args, err := json.Marshal(map[string]string{"to": target.Hex(), "gas": "0x30d40"})
	require.NoError(t, err)
	var failure error
	var infos []vmtracer.ExecutionInfo
	keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.Tracer) {
		infos = append(infos, info)
		ctx, tr := vmglobal.TxTraceFactory(ctx, info)
		return ctx, &finalizingTrace{Collector: tr.(vmglobal.Collector), failure: failure}
	})

	for _, tc := range []struct {
		name    string
		code    string
		cause   error
		vmError string
		ret     []byte
	}{
		{"domain after write", "0x600160005500", unmarkedDomainError{}, vm.ErrExecutionReverted.Error(), []byte{0xde, 0xad}},
		{"domain overrides VM revert", "0x6001600055601260005360016000fd", unmarkedDomainError{}, vm.ErrExecutionReverted.Error(), []byte{0xde, 0xad}},
		{"VM revert control", "0x6001600055601260005360016000fd", nil, vm.ErrExecutionReverted.Error(), []byte{0x12}},
		{"VM fault control", "0x6001600055fe", nil, "invalid opcode: INVALID", nil},
	} {
		state := nw.GetStateDB()
		state.SetCode(target, common.FromHex(tc.code), tracing.CodeChangeUnspecified)
		state.SetState(target, common.Hash{}, initial)
		require.NoError(t, state.Commit())
		failure = tc.cause
		deliveryCtx, _ := ctx.CacheContext()
		delivery, err := keeper.ApplyTransaction(deliveryCtx, tx)
		require.NoError(t, err, tc.name)
		require.Equal(t, tc.vmError, delivery.VmError, tc.name)
		require.Equal(t, tc.ret, delivery.Ret, tc.name)
		require.Equal(t, initial, keeper.GetState(deliveryCtx, target, common.Hash{}), tc.name)

		for _, tracerName := range []string{"", "callTracer", "callTracerLegacy"} {
			config := &vmtypes.TraceConfig{Tracer: tracerName}
			infos = nil
			trace, err := keeper.TraceTx(ctx, &vmtypes.QueryTraceTxRequest{
				Msg: msg, BlockNumber: ctx.BlockHeight(), BlockTime: ctx.BlockTime(), BlockMaxGas: 30000000, TraceConfig: config,
			})
			require.NoError(t, err, tc.name, tracerName)
			t.Logf("%s %q TraceTx=%s", tc.name, tracerName, trace.Data)
			var result map[string]any
			require.NoError(t, json.Unmarshal(trace.Data, &result))
			if tracerName == "" {
				require.Equal(t, true, result["failed"], tc.name)
				require.Equal(t, hexutil.Encode(delivery.Ret), result["returnValue"], tc.name)
				require.Equal(t, float64(delivery.GasUsed), result["gas"], tc.name)
			} else {
				require.Equal(t, delivery.VmError, result["error"], tc.name)
				if len(delivery.Ret) == 0 {
					require.NotContains(t, result, "output", tc.name)
				} else {
					require.Equal(t, hexutil.Encode(delivery.Ret), result["output"], tc.name)
				}
				require.Equal(t, hexutil.EncodeUint64(delivery.GasUsed), result["gasUsed"], tc.name)
			}
			require.Len(t, infos, 1)
			require.True(t, infos[0].Commit)
			require.Equal(t, initial, keeper.GetState(ctx, target, common.Hash{}), tc.name)

			call, err := keeper.TraceCall(ctx, &vmtypes.QueryTraceCallRequest{
				Args: args, GasCap: 200000, BlockNumber: ctx.BlockHeight(), BlockTime: ctx.BlockTime(), TraceConfig: config,
			})
			require.NoError(t, err, tc.name, tracerName)
			t.Logf("%s %q TraceCall=%s", tc.name, tracerName, call.Data)
			var callResult map[string]any
			require.NoError(t, json.Unmarshal(call.Data, &callResult))
			if tracerName == "" {
				require.Equal(t, true, callResult["failed"], tc.name)
				require.Equal(t, hexutil.Encode(tc.ret), callResult["returnValue"], tc.name)
			} else {
				require.Equal(t, tc.vmError, callResult["error"], tc.name)
				if len(tc.ret) == 0 {
					require.NotContains(t, callResult, "output", tc.name)
				} else {
					require.Equal(t, hexutil.Encode(tc.ret), callResult["output"], tc.name)
				}
			}
			require.Len(t, infos, 2)
			require.False(t, infos[1].Commit)
			require.Equal(t, initial, keeper.GetState(ctx, target, common.Hash{}), tc.name)
		}

		call, err := keeper.TraceCall(ctx, &vmtypes.QueryTraceCallRequest{
			Args: args, GasCap: 200000, BlockNumber: ctx.BlockHeight(), BlockTime: ctx.BlockTime(),
			TraceConfig: &vmtypes.TraceConfig{Tracer: "prestateTracer", TracerJsonConfig: `{"diffMode":true}`},
		})
		require.NoError(t, err, tc.name)
		var diff struct {
			Post map[common.Address]struct {
				Storage map[common.Hash]common.Hash
			}
		}
		require.NoError(t, json.Unmarshal(call.Data, &diff))
		require.Empty(t, diff.Post[target].Storage, tc.name)
	}
}
