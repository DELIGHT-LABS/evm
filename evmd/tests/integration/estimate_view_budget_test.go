package integration

import (
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"

	precompilecommon "github.com/cosmos/evm/precompiles/common"
	"github.com/cosmos/evm/x/vm/statedb"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	vmglobal "github.com/cosmos/evm/x/vm/tracer/global"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

func TestEstimatePostHookInternalCall(t *testing.T) {
	contract, err := abi.JSON(strings.NewReader(`[{"type":"function","name":"read","inputs":[]}]`))
	require.NoError(t, err)
	for _, method := range []string{"CallEVM", "CallEVMWithData"} {
		t.Run(method, func(t *testing.T) {
			f := newCallRPCFixture(t)
			reader := common.HexToAddress("0x4321")
			state := statedb.New(f.ctx, f.keeper, statedb.NewEmptyTxConfig())
			state.SetCode(reader, common.FromHex("0x6000620200005200"), tracing.CodeChangeUnspecified)
			require.NoError(t, state.Commit())
			var gasCap *big.Int
			var retried, passRemainingCap bool
			f.keeper.SetHooks(deliveryPostHook(func(ctx sdk.Context, _ *ethtypes.Receipt) error {
				db := statedb.New(ctx, f.keeper, statedb.NewEmptyTxConfig())
				if passRemainingCap {
					gasCap = new(big.Int).SetUint64(ctx.GasMeter().GasRemaining())
				}
				var err error
				if method == "CallEVM" {
					_, err = f.keeper.CallEVM(ctx, db, contract, f.target, reader, false, false, gasCap, "read")
				} else {
					_, err = f.keeper.CallEVMWithData(ctx, db, f.target, &reader, nil, false, false, gasCap)
				}
				retried = retried || vmtypes.IsEstimateGasBudgetError(err)
				return err
			}))
			args := vmtypes.TransactionArgs{To: &f.target}
			var estimate hexutil.Uint64
			require.NoError(t, f.client.Call(&estimate, "eth_estimateGas", args, f.height))
			require.True(t, retried)
			args.Gas = &estimate
			var output hexutil.Bytes
			require.NoError(t, f.client.Call(&output, "eth_call", args, f.height))
			retried, gasCap = false, big.NewInt(30_000)
			err := f.client.Call(&estimate, "eth_estimateGas", args, f.height)
			require.ErrorContains(t, err, "out of gas")
			require.NotContains(t, err.Error(), "gas required exceeds allowance")
			require.False(t, retried)

			// Passing the remaining hook budget explicitly tracks the parent
			// budget across probes and still succeeds.
			passRemainingCap, args.Gas = true, nil
			require.NoError(t, f.client.Call(&estimate, "eth_estimateGas", args, f.height))
			require.True(t, retried)
		})
	}
}

func TestMeteredViewCallAndEstimateBoundary(t *testing.T) {
	f := newCallRPCFixture(t)
	reader := common.HexToAddress("0x4321")
	state := statedb.New(f.ctx, f.keeper, statedb.NewEmptyTxConfig())
	state.SetCode(reader, common.FromHex("0x6000620200005200"), tracing.CodeChangeUnspecified)
	require.NoError(t, state.Commit())
	f.keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
		if info.Message.To == nil || *info.Message.To != f.target {
			return ctx, nil
		}
		ctx, raw := vmglobal.TxTraceFactory(ctx, info)
		tr := &meteredTrace{finalizingTrace: &finalizingTrace{Collector: raw.(vmglobal.Collector)}}
		tr.finalize = func(*ethtypes.Receipt, error) error {
			_, err := f.keeper.CallEVMViewWithData(ctx, f.target, &reader, nil, nil)
			tr.pending = ctx.GasMeter().GasConsumed()
			return err
		}
		return ctx, tr
	})
	gas := hexutil.Uint64(50_000)
	args := vmtypes.TransactionArgs{To: &f.target, Gas: &gas}
	var output hexutil.Bytes
	err := f.client.Call(&output, "eth_call", args, f.height)
	require.ErrorContains(t, err, vm.ErrOutOfGas.Error())
	require.NotContains(t, err.Error(), "execution rejected")
	var estimate hexutil.Uint64
	err = f.client.Call(&estimate, "eth_estimateGas", args, f.height)
	require.ErrorContains(t, err, "out of gas")
	require.NotContains(t, err.Error(), "gas required exceeds allowance")
}

func TestEstimateGasRetriesParentLimitedView(t *testing.T) {
	f := setupCallRPCFixture(t)
	reader := common.HexToAddress("0x4321")
	reverting, invalid := common.HexToAddress("0x4322"), common.HexToAddress("0x4323")
	state := statedb.New(f.ctx, f.keeper, statedb.NewEmptyTxConfig())
	// Memory expansion makes the getter cost more than the outer contract alone.
	state.SetCode(reader, common.FromHex("0x6000620200005200"), tracing.CodeChangeUnspecified)
	state.SetCode(reverting, common.FromHex("0x60006000fd"), tracing.CodeChangeUnspecified)
	state.SetCode(invalid, []byte{byte(vm.INVALID)}, tracing.CodeChangeUnspecified)
	require.NoError(t, state.Commit())

	target := reader
	var gasCap *big.Int
	var fixedMeter, sawRetry bool
	var viewErr, readerFailure error
	f.keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
		if info.Message.To != nil && *info.Message.To == invalid {
			ctx, collector := vmglobal.TxTraceFactory(ctx, info)
			return ctx, &meteredTrace{finalizingTrace: &finalizingTrace{Collector: collector.(vmglobal.Collector)}, pending: 1}
		}
		if info.Message.To != nil && *info.Message.To == reader && readerFailure != nil {
			ctx, collector := vmglobal.TxTraceFactory(ctx, info)
			return ctx, &finalizingTrace{Collector: collector.(vmglobal.Collector), failure: readerFailure}
		}
		if info.Message.To == nil || *info.Message.To != f.target {
			return ctx, nil
		}
		ctx, collector := vmglobal.TxTraceFactory(ctx, info)
		tr := &finalizingTrace{Collector: collector.(vmglobal.Collector)}
		tr.end = func(error) {
			viewCtx := ctx
			if fixedMeter {
				viewCtx = ctx.WithGasMeter(storetypes.NewGasMeter(30_000))
			}
			_, viewErr = f.keeper.CallEVMViewWithData(viewCtx, f.target, &target, nil, gasCap)
			if viewErr != nil {
				sawRetry = sawRetry || vmtypes.IsEstimateGasBudgetError(viewErr)
				tr.LatchError(viewErr)
			}
		}
		return ctx, tr
	})
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	args := vmtypes.TransactionArgs{From: &sender, To: &f.target}
	var estimate hexutil.Uint64
	require.NoError(t, f.client.Call(&estimate, "eth_estimateGas", args, f.height))
	require.True(t, sawRetry)
	tx, err := ethtypes.SignNewTx(key, ethtypes.LatestSignerForChainID(vmtypes.GetEthChainConfig().ChainID),
		&ethtypes.LegacyTx{To: args.To, Gas: uint64(estimate), GasPrice: new(big.Int)})
	require.NoError(t, err)
	response, err := f.keeper.ApplyTransaction(f.ctx, tx)
	require.NoError(t, err)
	require.False(t, response.Failed(), response.VmError)

	gas := hexutil.Uint64(50_000)
	args.Gas = &gas
	for _, tc := range []struct {
		name  string
		cap   *big.Int
		fixed bool
		to    common.Address
		fault error
	}{
		{name: "explicit cap", cap: big.NewInt(30_000), to: reader},
		{name: "explicit cap tied with parent", cap: new(big.Int).SetUint64(uint64(gas)), to: reader},
		{name: "fixed native meter", fixed: true, to: reader},
		{name: "contract revert", to: reverting},
		{name: "invalid opcode consumes the budget", to: invalid},
		{name: "observer failure alongside VM OOG", to: reader, fault: errors.New("observer unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gasCap, fixedMeter, target, readerFailure = tc.cap, tc.fixed, tc.to, tc.fault
			viewErr = nil
			err := f.client.Call(&estimate, "eth_estimateGas", args, f.height)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "gas required exceeds allowance")
			require.Error(t, viewErr)
			if tc.to == invalid {
				require.ErrorContains(t, viewErr, "invalid opcode")
			}
			require.False(t, vmtypes.IsEstimateGasBudgetError(viewErr))
			if tc.fault != nil {
				require.ErrorIs(t, viewErr, tc.fault)
			}
		})
	}

	gasCap, fixedMeter, target, readerFailure, viewErr = nil, false, reader, nil, nil
	var output hexutil.Bytes
	require.Error(t, f.client.Call(&output, "eth_call", args, f.height))
	require.ErrorIs(t, viewErr, sdkerrors.ErrOutOfGas)
	require.False(t, vmtypes.IsEstimateGasBudgetError(viewErr))
}

type nativeBudgetProbe struct {
	precompilecommon.Precompile
	read precompilecommon.NativeAction
}

func (*nativeBudgetProbe) Name() string              { return "native-budget-probe" }
func (*nativeBudgetProbe) RequiredGas([]byte) uint64 { return 0 }
func (p *nativeBudgetProbe) Run(evm *vm.EVM, contract *vm.Contract, _ bool) ([]byte, error) {
	return p.RunNativeAction(evm, contract, p.read)
}

func TestEstimateViewThroughNativeCall(t *testing.T) {
	f := setupCallRPCFixture(t)
	reader, native := common.HexToAddress("0x4321"), common.HexToAddress("0xfffe")
	relay := common.HexToAddress("0x4322")
	var viewErr error
	var retried bool
	f.keeper.RegisterStaticPrecompile(native, &nativeBudgetProbe{
		Precompile: precompilecommon.Precompile{ContractAddress: native},
		read: func(ctx sdk.Context) ([]byte, error) {
			_, viewErr = f.keeper.CallEVMViewWithData(ctx, f.target, &reader, nil, nil)
			if viewErr != nil {
				manager, ok := vmtracer.FromContext(ctx)
				require.True(t, ok)
				manager.LatchError(viewErr)
				retried = retried || vmtypes.IsEstimateGasBudgetError(viewErr)
			}
			return nil, viewErr
		},
	})
	params := f.keeper.GetParams(f.ctx)
	params.ActiveStaticPrecompiles = append(params.ActiveStaticPrecompiles, native.Hex())
	require.NoError(t, f.keeper.SetParams(f.ctx, params))

	call := func(to common.Address, gas []byte) []byte {
		code := append(common.FromHex("0x6000600060006000600073"), to.Bytes()...)
		code = append(code, gas...)
		return append(code, byte(vm.CALL), byte(vm.STOP))
	}
	allGas, fixed := []byte{byte(vm.GAS)}, common.FromHex("0x617530") // PUSH2 30,000
	for _, tc := range []struct {
		name    string
		to      common.Address
		gas     []byte
		canGrow bool
	}{
		{"forward remaining gas", native, allGas, true},
		{"forward half the remaining gas", native, []byte{byte(vm.PUSH1), 2, byte(vm.GAS), byte(vm.DIV)}, true},
		{"fixed call", native, fixed, false},
		{"fixed ancestor forwards remaining gas", relay, fixed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viewErr, retried = nil, false
			state := statedb.New(f.ctx, f.keeper, statedb.NewEmptyTxConfig())
			state.SetCode(reader, common.FromHex("0x6000620200005200"), tracing.CodeChangeUnspecified)
			state.SetCode(relay, call(native, allGas), tracing.CodeChangeUnspecified)
			state.SetCode(f.target, call(tc.to, tc.gas), tracing.CodeChangeUnspecified)
			require.NoError(t, state.Commit())
			var estimate hexutil.Uint64
			err := f.client.Call(&estimate, "eth_estimateGas", vmtypes.TransactionArgs{To: &f.target}, f.height)
			if tc.canGrow {
				require.NoError(t, err)
				var output hexutil.Bytes
				require.NoError(t, f.client.Call(&output, "eth_call", vmtypes.TransactionArgs{To: &f.target, Gas: &estimate}, f.height))
			} else {
				require.Error(t, err)
				require.Error(t, viewErr)
				require.NotContains(t, err.Error(), "gas required exceeds allowance")
			}
			require.Equal(t, tc.canGrow, retried)
		})
	}
}

func TestEstimateGasThroughNestedView(t *testing.T) {
	f := setupCallRPCFixture(t)
	outer, inner := common.HexToAddress("0x4321"), common.HexToAddress("0x4322")
	state := statedb.New(f.ctx, f.keeper, statedb.NewEmptyTxConfig())
	state.SetCode(outer, []byte{byte(vm.STOP)}, tracing.CodeChangeUnspecified)
	state.SetCode(inner, common.FromHex("0x6000620200005200"), tracing.CodeChangeUnspecified)
	require.NoError(t, state.Commit())

	var innerPassed, lowerFailed bool
	f.keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
		if info.Message.To == nil {
			return ctx, nil
		}
		var next common.Address
		switch *info.Message.To {
		case f.target:
			next = outer
		case outer:
			next = inner
		default:
			return ctx, nil
		}
		ctx, collector := vmglobal.TxTraceFactory(ctx, info)
		tr := &finalizingTrace{Collector: collector.(vmglobal.Collector)}
		tr.end = func(error) {
			_, err := f.keeper.CallEVMViewWithData(ctx, f.target, &next, nil, nil)
			if next == inner {
				lowerFailed = lowerFailed || (innerPassed && errors.Is(err, sdkerrors.ErrOutOfGas))
				innerPassed = innerPassed || err == nil
			}
			if err != nil {
				tr.LatchError(err)
			}
		}
		return ctx, tr
	})
	args := vmtypes.TransactionArgs{To: &f.target}
	var estimate hexutil.Uint64
	require.NoError(t, f.client.Call(&estimate, "eth_estimateGas", args, f.height))
	require.True(t, lowerFailed, "an inner view failed on a lower probe after succeeding at the upper bound")
	args.Gas = &estimate
	var output hexutil.Bytes
	require.NoError(t, f.client.Call(&output, "eth_call", args, f.height))
}

func TestEstimateViewGasTransferShortcut(t *testing.T) {
	for _, withHooks := range []bool{false, true} {
		name := "observer only"
		if withHooks {
			name = "with post hook"
		}
		t.Run(name, func(t *testing.T) {
			f := newCallRPCFixture(t)
			if withHooks {
				f.keeper.SetHooks(f.hooks)
			}
			checkViewGasTransferShortcut(t, f)
		})
	}
}

func checkViewGasTransferShortcut(t *testing.T, f callRPCFixture) {
	t.Helper()
	recipient, reader := common.HexToAddress("0x9876"), common.HexToAddress("0x4321")
	state := statedb.New(f.ctx, f.keeper, statedb.NewEmptyTxConfig())
	state.SetCode(reader, common.FromHex("0x6000620200005200"), tracing.CodeChangeUnspecified)
	require.NoError(t, state.Commit())

	const allowance = 200_000
	observerErr := errors.New("observer unavailable")
	var probes []uint64
	var failAt uint64
	var viewCap *big.Int
	f.keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
		if info.Message.To == nil || *info.Message.To != recipient {
			return ctx, nil
		}
		ctx, collector := vmglobal.TxTraceFactory(ctx, info)
		tr := &finalizingTrace{Collector: collector.(vmglobal.Collector)}
		tr.end = func(error) {
			gas := info.Message.GasLimit
			probes = append(probes, gas)
			_, err := f.keeper.CallEVMViewWithData(ctx, f.target, &reader, nil, viewCap)
			if err != nil {
				if gas == failAt {
					err = errors.Join(err, observerErr)
				}
				tr.LatchError(err)
			}
		}
		return ctx, tr
	})
	gas := hexutil.Uint64(allowance)
	args := vmtypes.TransactionArgs{To: &recipient, Gas: &gas}
	var estimate hexutil.Uint64
	require.NoError(t, f.client.Call(&estimate, "eth_estimateGas", args, f.height))
	require.Greater(t, uint64(estimate), params.TxGas)
	require.Greater(t, len(probes), 2)
	require.Equal(t, []uint64{params.TxGas, allowance}, probes[:2])

	// A second cause must stop both the 21k shortcut and a probe below a successful bound.
	for _, fail := range []uint64{params.TxGas, probes[2]} {
		probes, failAt = nil, fail
		require.ErrorContains(t, f.client.Call(&estimate, "eth_estimateGas", args, f.height), observerErr.Error())
		require.Equal(t, failAt, probes[len(probes)-1])
	}

	// Falling back from 21k is not evidence that the upper bound will succeed.
	probes, failAt, viewCap = nil, 0, big.NewInt(30_000)
	err := f.client.Call(&estimate, "eth_estimateGas", args, f.height)
	require.ErrorContains(t, err, "out of gas")
	require.NotContains(t, err.Error(), "gas required exceeds allowance")
	require.Equal(t, []uint64{params.TxGas, allowance}, probes)

	// A fixed cap below 21k rules out even the first probe.
	probes, viewCap = nil, big.NewInt(20_000)
	err = f.client.Call(&estimate, "eth_estimateGas", args, f.height)
	require.ErrorContains(t, err, "intrinsic gas too low")
	require.Equal(t, []uint64{params.TxGas}, probes)
}
