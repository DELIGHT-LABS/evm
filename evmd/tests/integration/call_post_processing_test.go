package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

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
	precompilecommon "github.com/cosmos/evm/precompiles/common"
	"github.com/cosmos/evm/rpc/backend"
	"github.com/cosmos/evm/rpc/backend/mocks"
	"github.com/cosmos/evm/rpc/namespaces/ethereum/debug"
	"github.com/cosmos/evm/rpc/namespaces/ethereum/eth"
	rpctypes "github.com/cosmos/evm/rpc/types"
	testapp "github.com/cosmos/evm/testutil/app"
	"github.com/cosmos/evm/testutil/integration/evm/network"
	"github.com/cosmos/evm/utils"
	erc20types "github.com/cosmos/evm/x/erc20/types"
	vmkeeper "github.com/cosmos/evm/x/vm/keeper"
	"github.com/cosmos/evm/x/vm/statedb"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	vmglobal "github.com/cosmos/evm/x/vm/tracer/global"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	sdkmath "cosmossdk.io/math"

	"github.com/cosmos/cosmos-sdk/server"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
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

func TestSimulationPreValidatorPrecompileOverrides(t *testing.T) {
	f := newCallRPCFixture(t)
	identity := common.HexToAddress("0x04")
	moved := common.HexToAddress("0x9876")
	data := hexutil.Bytes{0x42}
	code := hexutil.Bytes(common.FromHex("0x609960005360016000f3"))
	gas := hexutil.Uint64(100_000)
	var viewOutput hexutil.Bytes
	f.keeper.SetSimulationPreValidator(func(ctx sdk.Context, msg core.Message) (uint64, error) {
		view, err := f.keeper.CallEVMViewWithData(ctx, msg.From, msg.To, msg.Data, nil)
		if err != nil {
			return 0, err
		}
		viewOutput = view.Ret
		return 0, nil
	})
	for _, tc := range []struct {
		to        common.Address
		overrides rpctypes.StateOverride
		want      byte
	}{
		{identity, rpctypes.StateOverride{identity: {Code: &code}}, 0x99},
		{moved, rpctypes.StateOverride{identity: {MovePrecompileTo: &moved}}, 0x42},
		{identity, nil, 0x42},
	} {
		viewOutput = nil
		args := vmtypes.TransactionArgs{From: &f.target, To: &tc.to, Data: &data, Gas: &gas}
		var out hexutil.Bytes
		require.NoError(t, f.client.Call(&out, "eth_call", args, f.height, tc.overrides))
		require.Equal(t, hexutil.Bytes{tc.want}, out)
		require.Equal(t, out, viewOutput)
	}
}

func TestSimulationViewPreservesMovedPrecompileAfterERC20(t *testing.T) {
	f := newCallRPCFixture(t)
	token := common.HexToAddress("0x5678")
	erc20 := f.app.(evm.Erc20KeeperProvider).GetErc20Keeper()
	pair := erc20types.NewTokenPair(token, "utest", erc20types.OWNER_MODULE)
	require.NoError(t, erc20.SetToken(f.ctx, pair))
	require.NoError(t, erc20.EnableDynamicPrecompile(f.ctx, token))

	identity, moved := common.HexToAddress("0x04"), common.HexToAddress("0x9876")
	code := hexutil.Bytes(common.FromHex(
		"0x6318160ddd600052" + // totalSupply() selector at offset 28
			"600060006004601c6156785afa50" + // STATICCALL token
			"3d600053" + // save the ERC-20 return size at offset 0
			"6042600253" + // Identity input at offset 2
			"60016001600160026198765afa50" + // STATICCALL moved Identity, output at offset 1
			"60026000f3"))
	contract := common.HexToAddress("0x2345")
	overrides := rpctypes.StateOverride{
		identity: {MovePrecompileTo: &moved},
		contract: {Code: &code},
	}
	var viewOutput []byte
	f.keeper.SetSimulationPreValidator(func(ctx sdk.Context, msg core.Message) (uint64, error) {
		view, err := f.keeper.CallEVMViewWithData(ctx, msg.From, msg.To, nil, nil)
		if err != nil {
			return 0, err
		}
		viewOutput = view.Ret
		return 0, nil
	})
	args := vmtypes.TransactionArgs{From: &f.target, To: &contract}
	var out hexutil.Bytes
	require.NoError(t, f.client.Call(&out, "eth_call", args, f.height, overrides))
	require.Equal(t, []byte{32, 0x42}, viewOutput)
	require.Equal(t, hexutil.Bytes(viewOutput), out)
}

func TestSimulationPrecompileMoveAtTxStart(t *testing.T) {
	f := newCallRPCFixture(t)
	identity, moved := common.HexToAddress("0x04"), common.HexToAddress("0x9876")
	data := hexutil.Bytes{0x42}
	var got hexutil.Bytes
	var viewErr error
	f.keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
		if info.Mode != vmtracer.ModeCall {
			return ctx, nil
		}
		ctx, raw := vmglobal.TxTraceFactory(ctx, info)
		return ctx, &finalizingTrace{Collector: raw.(vmglobal.Collector), start: func(*tracing.VMContext) {
			view, err := f.keeper.CallEVMViewWithData(ctx, f.target, &moved, data, nil)
			viewErr = err
			if view != nil {
				got = view.Ret
			}
		}}
	})
	args := vmtypes.TransactionArgs{From: &f.target, To: &moved, Data: &data}
	var out hexutil.Bytes
	require.NoError(t, f.client.Call(&out, "eth_call", args, f.height, rpctypes.StateOverride{identity: {MovePrecompileTo: &moved}}))
	require.NoError(t, viewErr)
	require.Equal(t, data, out)
	require.Equal(t, out, got)
}

func TestSimulationHookPrecompileOverrides(t *testing.T) {
	f := setupCallRPCFixture(t)
	f.hooks.runOnRevert = true
	identity, moved := common.HexToAddress("0x04"), common.HexToAddress("0x9876")
	data := hexutil.Bytes{0x42}
	code := hexutil.Bytes(common.FromHex("0x609960005360016000f3"))
	revert := hexutil.Bytes(common.FromHex("0x60006000fd"))
	gas := hexutil.Uint64(150_000)
	for _, tc := range []struct {
		to        common.Address
		overrides rpctypes.StateOverride
		want      byte
	}{
		{moved, rpctypes.StateOverride{identity: {MovePrecompileTo: &moved}}, 0x42},
		{identity, rpctypes.StateOverride{identity: {Code: &code}}, 0x99},
		{identity, nil, 0x42},
	} {
		var got hexutil.Bytes
		var viewErr error
		f.hooks.storageHook = func(ctx sdk.Context) {
			view, err := f.keeper.CallEVMViewWithData(ctx, f.target, &tc.to, data, nil)
			viewErr = err
			if view != nil {
				got = view.Ret
			}
		}
		args := vmtypes.TransactionArgs{From: &f.target, To: &tc.to, Data: &data, Gas: &gas}
		var out hexutil.Bytes
		require.NoError(t, f.client.Call(&out, "eth_call", args, f.height, tc.overrides))
		require.NoError(t, viewErr)
		require.Equal(t, hexutil.Bytes{tc.want}, out)
		require.Equal(t, out, got)
		if tc.overrides != nil {
			got = nil
			args.To = &f.target
			tc.overrides[f.target] = rpctypes.OverrideAccount{Code: &revert}
			require.ErrorContains(t, f.client.Call(&out, "eth_call", args, f.height, tc.overrides), "execution reverted")
			require.NoError(t, viewErr)
			require.Equal(t, hexutil.Bytes{tc.want}, got)
		}
	}
}

func TestSimulationHookFullStorageOverride(t *testing.T) {
	f := setupCallRPCFixture(t)
	slot, hidden := common.Hash{}, common.HexToHash("0x01")
	base, override := common.HexToHash("0x03"), common.HexToHash("0x09")
	f.keeper.SetState(f.ctx, f.target, slot, base.Bytes())
	f.keeper.SetState(f.ctx, f.target, hidden, base.Bytes())
	sender := common.HexToAddress("0x2345")
	gas := hexutil.Uint64(180_000)
	args := vmtypes.TransactionArgs{From: &sender, To: &f.target, Gas: &gas}
	for _, tc := range []struct {
		name, write string
		want        common.Hash
	}{
		{"unchanged", "", override},
		{"EVM write", "6004600055", common.HexToHash("0x04")},
		{"EVM clear", "6000600055", common.Hash{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Only the outer call has empty calldata. Return slots 0 and 1.
			code := hexutil.Bytes(common.FromHex(fmt.Sprintf("0x3660%02x57%s5b60005460005260015460205260406000f3", 4+len(tc.write)/2, tc.write)))
			overrides := rpctypes.StateOverride{f.target: {Code: &code, State: &map[common.Hash]common.Hash{slot: override}}}
			var reads []hexutil.Bytes
			var viewErr error
			f.hooks.storageHook = func(ctx sdk.Context) {
				read := func(ctx sdk.Context) {
					view, err := f.keeper.CallEVMViewWithData(ctx, sender, &f.target, []byte{1}, nil)
					if err != nil {
						viewErr = err
						return
					}
					reads = append(reads, view.Ret)
				}
				read(ctx)
				child, publish := ctx.CacheContext()
				f.keeper.SetState(child, f.target, slot, base.Bytes())
				f.keeper.SetState(child, f.target, hidden, base.Bytes())
				read(child)
				read(ctx)
				publish()
				read(ctx)
				f.keeper.DeleteState(ctx, f.target, slot)
				read(ctx)
			}
			var out hexutil.Bytes
			require.NoError(t, f.client.Call(&out, "eth_call", args, f.height, overrides))
			require.NoError(t, viewErr)
			want := hexutil.Bytes(append(tc.want.Bytes(), (common.Hash{}).Bytes()...))
			written := hexutil.Bytes(append(base.Bytes(), base.Bytes()...))
			deleted := hexutil.Bytes(append((common.Hash{}).Bytes(), base.Bytes()...))
			wantReads := []hexutil.Bytes{want, written, want, written, deleted}
			require.Equal(t, want, out)
			require.Equal(t, wantReads, reads)
			reads = nil
			var trace struct{ Output hexutil.Bytes }
			require.NoError(t, f.client.Call(&trace, "debug_traceCall", args, f.height, map[string]any{
				"tracer": "callTracer", "stateOverrides": overrides,
			}))
			require.NoError(t, viewErr)
			require.Equal(t, want, trace.Output)
			require.Equal(t, wantReads, reads)

			// A probe starts with the same baseline even if an earlier hook
			// published a write in its own candidate.
			reads = nil
			f.hooks.storageHook = func(ctx sdk.Context) {
				view, err := f.keeper.CallEVMViewWithData(ctx, sender, &f.target, []byte{1}, nil)
				if err == nil && !view.Failed() {
					reads = append(reads, view.Ret)
				}
				f.keeper.SetState(ctx, f.target, slot, base.Bytes())
			}
			var estimate hexutil.Uint64
			require.NoError(t, f.client.Call(&estimate, "eth_estimateGas", args, f.height, overrides))
			require.NotEmpty(t, reads)
			for _, read := range reads {
				require.Equal(t, want, read)
			}
			require.Equal(t, base, f.keeper.GetState(f.ctx, f.target, slot))
		})
	}
}

func TestNestedSimulationStorageViews(t *testing.T) {
	f := setupCallRPCFixture(t)
	slot, added := common.Hash{}, common.HexToHash("0x1")
	override, dirty, written := common.HexToHash("0x09"), common.HexToHash("0x04"), common.HexToHash("0x07")
	code := hexutil.Bytes{0}
	overrides := rpctypes.StateOverride{f.target: {Code: &code, State: &map[common.Hash]common.Hash{slot: override}}}
	var reads, roots []common.Hash
	var masked, parentSlot common.Hash
	f.hooks.storageHook = func(ctx sdk.Context) {
		live := statedb.NewBranch(ctx, f.keeper, nil)
		live.SetState(f.target, slot, dirty)
		live.SetState(f.target, added, dirty)
		read := func(ctx sdk.Context, parent *statedb.StateDB) *statedb.StateDB {
			view := statedb.NewBranch(ctx, f.keeper, parent)
			reads = append(reads, view.GetState(f.target, slot))
			roots = append(roots, view.GetStorageRoot(f.target))
			return view
		}
		view := read(live.GetContext(), live)
		read(view.GetContext(), view)
		snapshot := view.Snapshot()
		view.SetState(f.target, slot, written)
		read(view.GetContext(), view)
		view.SetState(f.target, slot, common.Hash{})
		view.SetState(f.target, added, common.Hash{})
		read(view.GetContext(), view)
		view.RevertToSnapshot(snapshot)
		read(view.GetContext(), view)
		// Publishing an SDK cache does not replace a live EVM journal.
		child, publish := live.GetContext().CacheContext()
		f.keeper.SetState(child, f.target, slot, written.Bytes())
		read(child, live)
		publish()
		read(live.GetContext(), live)
		// A replacement on the middle branch masks both ancestor and SDK writes.
		view.SetStorage(f.target, statedb.Storage{slot: override})
		masked = read(view.GetContext(), view).GetState(f.target, added)
		parentSlot = live.GetState(f.target, added)
	}
	var out hexutil.Bytes
	require.NoError(t, f.client.Call(&out, "eth_call", vmtypes.TransactionArgs{To: &f.target}, f.height, overrides))
	require.Equal(t, []common.Hash{dirty, dirty, written, {}, dirty, dirty, dirty, override}, reads)
	require.Equal(t, roots[0], roots[1])
	require.NotEqual(t, roots[0], roots[2])
	require.Equal(t, ethtypes.EmptyRootHash, roots[3])
	require.Equal(t, roots[0], roots[4])
	require.Equal(t, roots[0], roots[5])
	require.Equal(t, roots[0], roots[6])
	require.NotEqual(t, roots[0], roots[7])
	require.Zero(t, masked)
	require.Equal(t, dirty, parentSlot)
}

func TestRevertedSimulationAccountViews(t *testing.T) {
	f := setupCallRPCFixture(t)
	f.hooks.runOnRevert = true
	sender := common.HexToAddress("0x2345")
	code := hexutil.Bytes(common.FromHex("0x60006000fd"))
	args := vmtypes.TransactionArgs{From: &sender, To: &f.target}
	bank := f.app.GetBankKeeper()
	coins := sdk.NewCoins(sdk.NewInt64Coin(vmtypes.GetEVMCoinExtendedDenom(), 7))
	require.NoError(t, bank.MintCoins(f.ctx, vmtypes.ModuleName, coins))
	var reads [][]byte
	var hookErr error
	f.hooks.storageHook = func(ctx sdk.Context) {
		child, publish := ctx.CacheContext()
		db := statedb.New(child, f.keeper, statedb.NewEmptyTxConfig())
		// Return the contract's balance. Replacing code must not discard
		// an unrelated balance override.
		db.SetCode(f.target, common.FromHex("0x4760005260206000f3"), tracing.CodeChangeUnspecified)
		if hookErr = db.Commit(); hookErr != nil {
			return
		}
		read := func(ctx sdk.Context) {
			view, err := f.keeper.CallEVMViewWithData(ctx, sender, &f.target, nil, nil)
			if err != nil {
				hookErr = err
				return
			}
			reads = append(reads, view.Ret)
		}
		read(child)
		publish()
		read(ctx)
		if err := bank.SendCoinsFromModuleToAccount(ctx, vmtypes.ModuleName, f.target.Bytes(), coins); err != nil {
			hookErr = err
			return
		}
		read(ctx)
	}
	for _, amount := range []int64{0, 42} {
		account := rpctypes.OverrideAccount{Code: &code}
		if amount != 0 {
			balance := (*hexutil.Big)(big.NewInt(amount))
			account.Balance = &balance
		}
		reads = nil
		var out hexutil.Bytes
		require.ErrorContains(t, f.client.Call(&out, "eth_call", args, f.height, rpctypes.StateOverride{f.target: account}), "execution reverted")
		require.NoError(t, hookErr)
		want := common.BigToHash(big.NewInt(amount)).Bytes()
		require.Equal(t, [][]byte{want, want, common.BigToHash(big.NewInt(7)).Bytes()}, reads)
	}
}

func TestRevertedSimulationCodeReassignment(t *testing.T) {
	f := setupCallRPCFixture(t)
	f.hooks.runOnRevert = true
	sender := common.HexToAddress("0x2345")
	code := hexutil.Bytes(common.FromHex("0x60006000fd"))
	var before, after *vmtypes.MsgEthereumTxResponse
	var beforeErr, hookErr error
	f.hooks.storageHook = func(ctx sdk.Context) {
		db := statedb.New(ctx, f.keeper, statedb.NewEmptyTxConfig())
		original := db.GetCode(f.target)
		db.SetNonce(f.target, 7, tracing.NonceChangeUnspecified)
		snapshot := db.Snapshot()
		db.SetCode(f.target, original, tracing.CodeChangeUnspecified)
		db.RevertToSnapshot(snapshot)
		// Persisting the nonce alone must leave the reverting override active.
		if hookErr = db.Commit(); hookErr != nil {
			return
		}
		before, beforeErr = f.keeper.CallEVMViewWithData(ctx, sender, &f.target, nil, nil)
		db = statedb.New(ctx, f.keeper, statedb.NewEmptyTxConfig())
		db.SetCode(f.target, original, tracing.CodeChangeUnspecified)
		if hookErr = db.Commit(); hookErr != nil {
			return
		}
		after, hookErr = f.keeper.CallEVMViewWithData(ctx, sender, &f.target, nil, nil)
	}
	var out hexutil.Bytes
	args := vmtypes.TransactionArgs{From: &sender, To: &f.target}
	require.ErrorContains(t, f.client.Call(&out, "eth_call", args, f.height, rpctypes.StateOverride{f.target: {Code: &code}}), "execution reverted")
	require.NoError(t, hookErr)
	require.ErrorIs(t, beforeErr, vmtypes.ErrVMExecution)
	require.NotNil(t, before)
	require.Equal(t, vm.ErrExecutionReverted.Error(), before.VmError)
	require.NotNil(t, after)
	require.Equal(t, []byte{0x12}, after.Ret)
}

func TestRevertedSimulationStorageViews(t *testing.T) {
	f := setupCallRPCFixture(t)
	f.hooks.runOnRevert = true
	slot, hidden := common.Hash{}, common.HexToHash("0x01")
	base, override := common.HexToHash("0x03"), common.HexToHash("0x09")
	f.keeper.SetState(f.ctx, f.target, hidden, base.Bytes())
	// The outer call writes 4 and reverts. A view with calldata reads slot 0.
	code := hexutil.Bytes(common.FromHex("0x36600e57600460005560006000fd5b60005460005260206000f3"))
	overrides := rpctypes.StateOverride{f.target: {Code: &code, State: &map[common.Hash]common.Hash{slot: override}}}
	sender := common.HexToAddress("0x2345")
	args := vmtypes.TransactionArgs{From: &sender, To: &f.target}
	var reads, roots []common.Hash
	var empty []bool
	var viewErr error
	readStorage := func(ctx sdk.Context) {
		view, err := f.keeper.CallEVMViewWithData(ctx, sender, &f.target, []byte{1}, nil)
		if err != nil {
			viewErr = err
			return
		}
		reads = append(reads, common.BytesToHash(view.Ret))
		db := statedb.NewBranch(ctx, f.keeper, nil)
		roots = append(roots, db.GetStorageRoot(f.target))
		empty = append(empty, db.IsStorageEmpty(f.target))
	}
	f.hooks.storageHook = func(ctx sdk.Context) {
		readStorage(ctx)
		f.keeper.DeleteState(ctx, f.target, slot)
		readStorage(ctx)
		child, _ := ctx.CacheContext()
		f.keeper.SetState(child, f.target, hidden, base.Bytes())
		readStorage(child)
		readStorage(ctx)
	}
	var out hexutil.Bytes
	require.ErrorContains(t, f.client.Call(&out, "eth_call", args, f.height, overrides), "execution reverted")
	require.NoError(t, viewErr)
	require.Equal(t, []common.Hash{override, {}, {}, {}}, reads)
	require.Equal(t, []bool{false, true, false, true}, empty)
	// Compare iteration with equivalent ordinary SDK storage, including the
	// child that explicitly published the otherwise masked chain value locally.
	chainRoot := statedb.NewBranch(f.ctx, f.keeper, nil).GetStorageRoot(f.target)
	ref, _ := f.ctx.CacheContext()
	f.keeper.DeleteState(ref, f.target, hidden)
	f.keeper.SetState(ref, f.target, slot, override.Bytes())
	overrideRoot := statedb.NewBranch(ref, f.keeper, nil).GetStorageRoot(f.target)
	require.Equal(t, []common.Hash{overrideRoot, ethtypes.EmptyRootHash, chainRoot, ethtypes.EmptyRootHash}, roots)

	// A reverted stateDiff is a baseline, not a live SSTORE. Hook writes
	// supersede it while unrelated SDK slots remain visible.
	overrides[f.target] = rpctypes.OverrideAccount{Code: &code, StateDiff: &map[common.Hash]common.Hash{slot: override}}
	reads, roots, empty = nil, nil, nil
	f.hooks.storageHook = func(ctx sdk.Context) {
		readStorage(ctx)
		f.keeper.SetState(ctx, f.target, slot, base.Bytes())
		readStorage(ctx)
		f.keeper.DeleteState(ctx, f.target, slot)
		readStorage(ctx)
	}
	require.ErrorContains(t, f.client.Call(&out, "eth_call", args, f.height, overrides), "execution reverted")
	require.NoError(t, viewErr)
	require.Equal(t, []common.Hash{override, base, {}}, reads)
	require.NotContains(t, empty, true)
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
	f.keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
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

func TestMuxTraceInterruptsJSResult(t *testing.T) {
	f := newCallRPCFixture(t)
	// Bound the loop even if a lock around the mux prevents Stop from running.
	js := `{fault:function(){}, result:function(){var end=Date.now()+3000; while(Date.now()<end){} return 1;}}`
	config := map[string]any{
		"tracer": "muxTracer", "timeout": "100ms",
		"tracerConfig": map[string]any{"callTracer": struct{}{}, js: struct{}{}},
	}
	var out map[string]any
	start := time.Now()
	err := f.client.Call(&out, "debug_traceCall", vmtypes.TransactionArgs{To: &f.target}, f.height, config)
	require.ErrorContains(t, err, "execution timeout")
	require.Less(t, time.Since(start), 2*time.Second)
}

func TestSimulationTracerGas(t *testing.T) {
	for _, hookGas := range []uint64{0, 2_000} {
		t.Run(fmt.Sprintf("hookGas=%d", hookGas), func(t *testing.T) {
			f := newCallRPCFixture(t)
			const cost = 4_000
			f.keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
				ctx, raw := vmglobal.TxTraceFactory(ctx, info)
				return ctx, &meteredTrace{finalizingTrace: &finalizingTrace{Collector: raw.(vmglobal.Collector)}, pending: cost}
			})
			if hookGas != 0 {
				f.keeper.SetHooks(deliveryPostHook(func(ctx sdk.Context, _ *ethtypes.Receipt) error {
					ctx.GasMeter().ConsumeGas(hookGas, "post-processing")
					return nil
				}))
			}
			to := common.HexToAddress("0x5678")
			args := vmtypes.TransactionArgs{To: &to}
			var estimate hexutil.Uint64
			require.NoError(t, f.client.Call(&estimate, "eth_estimateGas", args, f.height))
			require.EqualValues(t, params.TxGas+cost+hookGas, estimate)
			for _, gas := range []hexutil.Uint64{estimate, estimate - 1} {
				args.Gas = &gas
				var output hexutil.Bytes
				err := f.client.Call(&output, "eth_call", args, f.height)
				var call struct {
					GasUsed hexutil.Uint64
					Error   string
				}
				require.NoError(t, f.client.Call(&call, "debug_traceCall", args, f.height, map[string]any{"tracer": "callTracer"}))
				require.Equal(t, gas, call.GasUsed)
				if gas == estimate {
					require.NoError(t, err)
					require.Empty(t, call.Error)
				} else {
					require.ErrorContains(t, err, vm.ErrOutOfGas.Error())
					require.Equal(t, vm.ErrOutOfGas.Error(), call.Error)
				}
			}
		})
	}
}

func TestSimulationTracerGasPreservesDomainRejectionAfterInvalid(t *testing.T) {
	f := newCallRPCFixture(t)
	f.keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
		ctx, raw := vmglobal.TxTraceFactory(ctx, info)
		return ctx, &meteredTrace{
			finalizingTrace: &finalizingTrace{Collector: raw.(vmglobal.Collector), failure: traceDenial{}},
			pending:         1,
		}
	})
	target := common.HexToAddress("0x5678")
	code := hexutil.Bytes{byte(vm.INVALID)}
	overrides := rpctypes.StateOverride{target: {Code: &code}}
	for _, method := range []string{"eth_call", "eth_estimateGas"} {
		var out hexutil.Bytes
		err := f.client.Call(&out, method, vmtypes.TransactionArgs{To: &target}, f.height, overrides)
		var revert rpc.DataError
		require.ErrorAs(t, err, &revert, method)
		require.NotContains(t, err.Error(), "gas required exceeds allowance", method)
		require.Equal(t, "0xdead", revert.ErrorData(), method)
	}
}

func TestSimulationTracerGasOverridesDomainRejection(t *testing.T) {
	f := newCallRPCFixture(t)
	f.keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
		ctx, raw := vmglobal.TxTraceFactory(ctx, info)
		return ctx, &meteredTrace{
			finalizingTrace: &finalizingTrace{Collector: raw.(vmglobal.Collector), failure: traceDenial{}},
			pending:         100_000,
		}
	})

	lowGas := hexutil.Uint64(50_000)
	args := vmtypes.TransactionArgs{To: &f.target, Gas: &lowGas}
	var out hexutil.Bytes
	err := f.client.Call(&out, "eth_call", args, f.height)
	require.ErrorContains(t, err, vm.ErrOutOfGas.Error())
	var revert rpc.DataError
	if errors.As(err, &revert) {
		require.Nil(t, revert.ErrorData(), "gas exhaustion must not return domain revert data")
	}
	var call struct {
		GasUsed hexutil.Uint64
		Error   string
		Output  string
	}
	require.NoError(t, f.client.Call(&call, "debug_traceCall", args, f.height, map[string]any{"tracer": "callTracer"}))
	require.Equal(t, lowGas, call.GasUsed)
	require.Equal(t, vm.ErrOutOfGas.Error(), call.Error)
	require.Empty(t, call.Output)

	highGas := hexutil.Uint64(200_000)
	args.Gas = &highGas
	err = f.client.Call(&out, "eth_call", args, f.height)
	require.ErrorAs(t, err, &revert)
	require.Equal(t, "0xdead", revert.ErrorData())
}

func TestEstimateRechecksAfterTracerExhaustsZeroBudget(t *testing.T) {
	nw := network.NewUnitTestNetwork(createNetworkApp)
	keeper := nw.App.GetEVMKeeper()
	require.False(t, keeper.HasHooks())
	const candidate = params.TxGas + 1
	var probes int
	keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
		ctx, raw := vmglobal.TxTraceFactory(ctx, info)
		reporter := &meteredTrace{finalizingTrace: &finalizingTrace{Collector: raw.(vmglobal.Collector)}}
		switch info.Message.GasLimit {
		case params.TxGas:
			// No remaining budget: the charged amount is zero despite OOG.
			reporter.pending = 1
		case candidate:
			probes++
			if probes > 1 {
				reporter.pending = 2
			}
		}
		return ctx, reporter
	})
	_, err := keeper.EstimateGas(nw.GetContext(), &vmtypes.EthCallRequest{
		Args:   []byte(`{"to":"0x0000000000000000000000000000000000005678"}`),
		GasCap: 100_000,
	})
	require.ErrorContains(t, err, "final gas probe for 21001 failed")
	require.Equal(t, 2, probes)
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

func TestPaidTraceCallRefundAfterFinalization(t *testing.T) {
	f := newCallRPCFixture(t)
	f.keeper.DisableVirtualFeeCollectionForTest()
	var journal vmglobal.Collector
	var finalizedAt uint64
	f.keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
		ctx, tr := vmglobal.TxTraceFactory(ctx, info)
		journal = tr.(vmglobal.Collector)
		return ctx, &finalizingTrace{Collector: journal, finalize: func(*ethtypes.Receipt, error) error {
			finalizedAt = journal.LastObservationID()
			return nil
		}}
	})
	sender := common.HexToAddress("0x2345")
	gas := hexutil.Uint64(120_000)
	balance := (*hexutil.Big)(big.NewInt(1_000_000))
	args := vmtypes.TransactionArgs{From: &sender, To: &f.target, Gas: &gas, GasPrice: (*hexutil.Big)(big.NewInt(2))}
	var call struct{ GasUsed hexutil.Uint64 }
	require.NoError(t, f.client.Call(&call, "debug_traceCall", args, f.height, map[string]any{
		"tracer": "callTracer", "stateOverrides": rpctypes.StateOverride{sender: {Balance: &balance}},
	}))
	require.Less(t, call.GasUsed, gas)
	require.Positive(t, finalizedAt)
	require.Equal(t, finalizedAt, journal.LastObservationID())
}

func TestPaidTraceCallConstructorSelfDestruct(t *testing.T) {
	f := newCallRPCFixture(t)
	f.keeper.DisableVirtualFeeCollectionForTest()
	sender := common.HexToAddress("0x2345")
	balance := (*hexutil.Big)(big.NewInt(1_000_000))
	gas := hexutil.Uint64(120_000)
	initCode := hexutil.Bytes{byte(vm.CALLER), byte(vm.SELFDESTRUCT)}
	args := vmtypes.TransactionArgs{From: &sender, Data: &initCode, Gas: &gas, GasPrice: (*hexutil.Big)(big.NewInt(2))}
	var diff struct{ Pre, Post map[common.Address]struct{} }
	require.NoError(t, f.client.Call(&diff, "debug_traceCall", args, f.height, map[string]any{
		"tracer":         "prestateTracer",
		"tracerConfig":   map[string]bool{"diffMode": true},
		"stateOverrides": rpctypes.StateOverride{sender: {Balance: &balance}},
	}))
	created := crypto.CreateAddress(sender, 0)
	require.Contains(t, diff.Post, sender)
	require.NotContains(t, diff.Pre, created)
	require.NotContains(t, diff.Post, created)
}

func TestTraceCallOverrideOnlySelfDestruct(t *testing.T) {
	f := setupCallRPCFixture(t)
	sender := common.HexToAddress("0x2345")
	created := crypto.CreateAddress(sender, 0)
	balance := (*hexutil.Big)(big.NewInt(1))
	initCode := hexutil.Bytes{byte(vm.CALLER), byte(vm.SELFDESTRUCT)}
	args := vmtypes.TransactionArgs{From: &sender, Data: &initCode}
	var diff struct{ Pre, Post map[common.Address]struct{} }
	require.NoError(t, f.client.Call(&diff, "debug_traceCall", args, f.height, map[string]any{
		"tracer":         "prestateTracer",
		"tracerConfig":   map[string]bool{"diffMode": true},
		"stateOverrides": rpctypes.StateOverride{created: {Balance: &balance}},
	}))
	require.Contains(t, diff.Pre, created)
	require.NotContains(t, diff.Post, created)
}

func TestJournalTraceCallNativeWrites(t *testing.T) {
	f := newCallRPCFixture(t)
	f.keeper.DisableVirtualFeeCollectionForTest()
	native, sender := common.HexToAddress("0xfffe"), common.HexToAddress("0x2345")
	slot, value := common.Hash{}, common.HexToHash("0x77")
	var revert bool
	f.keeper.RegisterStaticPrecompile(native, &nativeBudgetProbe{
		Precompile: precompilecommon.Precompile{ContractAddress: native},
		read: func(ctx sdk.Context) ([]byte, error) {
			f.keeper.SetState(ctx, f.target, slot, value.Bytes())
			if err := f.keeper.SetBalance(ctx, f.target, uint256.NewInt(5)); err != nil {
				return nil, err
			}
			if revert {
				return nil, errors.New("discard native write")
			}
			return nil, nil
		},
	})
	params := f.keeper.GetParams(f.ctx)
	params.ActiveStaticPrecompiles = append(params.ActiveStaticPrecompiles, native.Hex())
	require.NoError(t, f.keeper.SetParams(f.ctx, params))
	gas := hexutil.Uint64(500_000)
	balance := (*hexutil.Big)(big.NewInt(10_000_000))
	nonce := hexutil.Uint64(7)
	for _, price := range []int64{0, 2} {
		args := vmtypes.TransactionArgs{From: &sender, To: &native, Gas: &gas, GasPrice: (*hexutil.Big)(big.NewInt(price))}
		for _, revert = range []bool{false, true} {
			var diff struct {
				Post map[common.Address]struct {
					Balance string
					Storage map[common.Hash]common.Hash
				}
			}
			require.NoError(t, f.client.Call(&diff, "debug_traceCall", args, f.height, map[string]any{
				"tracer":         "prestateTracer",
				"tracerConfig":   map[string]bool{"diffMode": true},
				"stateOverrides": rpctypes.StateOverride{sender: {Balance: &balance}, f.target: {Nonce: &nonce}},
			}))
			if revert {
				require.NotContains(t, diff.Post, f.target)
			} else {
				require.Equal(t, value, diff.Post[f.target].Storage[slot])
				require.Equal(t, "0x5", diff.Post[f.target].Balance)
			}
			require.Zero(t, f.keeper.GetState(f.ctx, f.target, slot))
		}
	}
}

func TestPaidTraceCallFinalBalance(t *testing.T) {
	collector := common.BytesToAddress(authtypes.NewModuleAddress(authtypes.FeeCollectorName))
	for _, tc := range []struct{ hooks, virtual bool }{
		{false, false}, {true, false}, {false, true}, {true, true},
	} {
		t.Run(fmt.Sprintf("hooks=%t/virtual=%t", tc.hooks, tc.virtual), func(t *testing.T) {
			f := newCallRPCFixture(t)
			if !tc.virtual {
				f.keeper.DisableVirtualFeeCollectionForTest()
			}
			if tc.hooks {
				f.keeper.SetHooks(f.hooks)
			}
			initial := f.keeper.GetBalance(f.ctx, collector).Uint64()
			sender := common.HexToAddress("0x2345")
			balance := (*hexutil.Big)(big.NewInt(1_000_000))
			gas := hexutil.Uint64(80_000)
			args := vmtypes.TransactionArgs{From: &sender, To: &f.target, Gas: &gas, GasPrice: (*hexutil.Big)(big.NewInt(2))}
			for _, code := range []string{"0x00", "0x60006000fd", "0x5b600056"} {
				runtime := hexutil.Bytes(common.FromHex(code))
				overrides := rpctypes.StateOverride{sender: {Balance: &balance}, f.target: {Code: &runtime}}
				if tc.hooks && !tc.virtual && code == "0x5b600056" {
					// With no refund, only the parent ante cache records the fee credit.
					unchanged := (*hexutil.Big)(new(big.Int).SetUint64(initial))
					overrides[collector] = rpctypes.OverrideAccount{Balance: &unchanged}
				}
				trace := func(out any, name string) {
					t.Helper()
					config := map[string]any{"tracer": name, "stateOverrides": overrides}
					if name == "prestateTracer" {
						config["tracerConfig"] = map[string]bool{"diffMode": true}
					}
					require.NoError(t, f.client.Call(out, "debug_traceCall", args, f.height, config))
				}
				var call struct{ GasUsed hexutil.Uint64 }
				trace(&call, "callTracer")
				want := uint64(1_000_000) - 2*uint64(call.GasUsed)
				var diff struct {
					Post map[common.Address]struct{ Balance hexutil.Uint64 }
				}
				trace(&diff, "prestateTracer")
				require.EqualValues(t, want, diff.Post[sender].Balance, code)
				var balances []string
				trace(&balances, fmt.Sprintf(`{step:function(){},fault:function(){},result:function(ctx,db){
					return [db.getBalance(ctx.from).toString(10),db.getBalance(toAddress("%s")).toString(10)]
				}}`, collector.Hex()))
				wantCollector := initial
				if !tc.virtual {
					wantCollector += 2 * uint64(call.GasUsed)
					require.EqualValues(t, wantCollector, diff.Post[collector].Balance, code)
				} else {
					require.NotContains(t, diff.Post, collector, code)
				}
				require.Equal(t, []string{fmt.Sprint(want), fmt.Sprint(wantCollector)}, balances, code)
			}
			require.True(t, f.keeper.GetBalance(f.ctx, sender).IsZero())
			require.Equal(t, initial, f.keeper.GetBalance(f.ctx, collector).Uint64())
		})
	}
}

func TestPaidTraceCallJournalStorageDiff(t *testing.T) {
	f := newCallRPCFixture(t)
	f.keeper.DisableVirtualFeeCollectionForTest()
	collector := common.BytesToAddress(authtypes.NewModuleAddress(authtypes.FeeCollectorName))
	initial := f.keeper.GetBalance(f.ctx, collector).Uint64()
	sender := common.HexToAddress("0x2345")
	balance := (*hexutil.Big)(big.NewInt(1_000_000))
	gas := hexutil.Uint64(80_000)
	args := vmtypes.TransactionArgs{From: &sender, To: &f.target, Gas: &gas, GasPrice: (*hexutil.Big)(big.NewInt(2))}
	slot := common.Hash{}
	state := map[common.Hash]common.Hash{slot: common.HexToHash("0x09")}
	for name, override := range map[string]rpctypes.OverrideAccount{
		"state":     {State: &state},
		"stateDiff": {StateDiff: &state},
	} {
		t.Run(name, func(t *testing.T) {
			var diff struct {
				Pre, Post map[common.Address]struct {
					Balance hexutil.Uint64
					Storage map[common.Hash]common.Hash
				}
			}
			require.NoError(t, f.client.Call(&diff, "debug_traceCall", args, f.height, map[string]any{
				"tracer":         "prestateTracer",
				"tracerConfig":   map[string]bool{"diffMode": true},
				"stateOverrides": rpctypes.StateOverride{sender: {Balance: &balance}, f.target: override},
			}))
			require.Equal(t, state[slot], diff.Pre[f.target].Storage[slot])
			require.Equal(t, common.HexToHash("0x01"), diff.Post[f.target].Storage[slot])
			charged := uint64(1_000_000) - uint64(diff.Post[sender].Balance)
			require.Positive(t, charged)
			require.EqualValues(t, initial+charged, diff.Post[collector].Balance)
		})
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

	// Internal estimates share candidate execution but skip RPC ante emulation.
	args, err := json.Marshal(vmtypes.TransactionArgs{To: &f.target})
	require.NoError(t, err)
	estimate, err := f.keeper.EstimateGasInternal(f.ctx, &vmtypes.EthCallRequest{
		Args: args, GasCap: callRPCGasCap, ProposerAddress: f.ctx.BlockHeader().ProposerAddress,
	}, vmtypes.Internal)
	require.NoError(t, err)
	require.Greater(t, estimate.Gas, params.TxGas)
	require.Empty(t, f.keeper.GetState(f.ctx, f.target, common.Hash{}))
}

func TestCallRPCVestingBalance(t *testing.T) {
	f := newCallRPCFixture(t)
	from, to := common.HexToAddress("0x2345"), common.HexToAddress("0x9876")
	const (
		total    = 2_000_000_000_000_000
		locked   = 1_800_000_000_000_000
		feeCap   = 20_000_000_000
		gasLimit = 80_000
		maxFee   = gasLimit * feeCap
	)
	accounts := f.app.GetAccountKeeper()
	base := accounts.NewAccountWithAddress(f.ctx, from.Bytes()).(*authtypes.BaseAccount)
	accounts.SetAccount(f.ctx, base)
	require.NoError(t, f.keeper.SetBalance(f.ctx, from, uint256.NewInt(total)))
	vesting, err := vestingtypes.NewDelayedVestingAccount(base,
		sdk.NewCoins(sdk.NewInt64Coin(vmtypes.GetEVMCoinDenom(), locked)), f.ctx.BlockTime().Unix()+3600)
	require.NoError(t, err)
	accounts.SetAccount(f.ctx, vesting)

	gas := hexutil.Uint64(gasLimit)
	args := vmtypes.TransactionArgs{
		From: &from, To: &to, Gas: &gas,
		MaxFeePerGas:         (*hexutil.Big)(big.NewInt(feeCap)),
		MaxPriorityFeePerGas: (*hexutil.Big)(big.NewInt(1_000_000_000)),
	}
	for _, tc := range []struct {
		name                 string
		override, value      int64
		canCall, canEstimate bool
	}{
		{"locked funds cannot cover minimum gas", 0, 0, false, false},
		{"estimate can lower gas limit", maxFee, 1, false, true},
		{"exact fee and value", maxFee + 1, 1, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args.Value = (*hexutil.Big)(big.NewInt(tc.value))
			overrides := rpctypes.StateOverride{}
			if tc.override != 0 {
				// EVM balance overrides replace the spendable amount only.
				balance := (*hexutil.Big)(big.NewInt(tc.override))
				overrides[from] = rpctypes.OverrideAccount{Balance: &balance}
			}
			for _, method := range []string{"eth_call", "debug_traceCall"} {
				var config any = overrides
				if method == "debug_traceCall" {
					config = map[string]any{"tracer": "callTracer", "stateOverrides": overrides}
				}
				err := f.client.Call(nil, method, args, f.height, config)
				if tc.canCall {
					require.NoError(t, err, method)
				} else {
					require.ErrorContains(t, err, core.ErrInsufficientFunds.Error(), method)
				}
			}
			var estimate hexutil.Uint64
			err := f.client.Call(&estimate, "eth_estimateGas", args, f.height, overrides)
			if tc.canEstimate {
				require.NoError(t, err)
				require.EqualValues(t, params.TxGas, estimate)
			} else {
				require.ErrorContains(t, err, core.ErrInsufficientFunds.Error())
			}
			require.Equal(t, uint256.NewInt(total-locked), f.keeper.SpendableCoin(f.ctx, from))
		})
	}
}

func TestCallRPCMixedExecutionError(t *testing.T) {
	f := setupCallRPCFixture(t)
	to := common.HexToAddress("0x9876")
	access := ethtypes.AccessList{{Address: to, StorageKeys: []common.Hash{}}}
	mixed := fmt.Errorf("policy: %w", errors.Join(traceDenial{}, encodedInfrastructure{}))
	var startErr, finalErr, preErr error
	f.keeper.SetSimulationPreValidator(func(sdk.Context, core.Message) (uint64, error) {
		return 0, preErr
	})
	f.keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
		ctx, raw := vmglobal.TxTraceFactory(ctx, info)
		journal := raw.(vmglobal.Collector)
		return ctx, &finalizingTrace{
			Collector: journal,
			start: func(*tracing.VMContext) {
				if info.Message.GasLimit == params.TxGas {
					journal.LatchError(startErr)
				}
			},
			finalize: func(*ethtypes.Receipt, error) error { return finalErr },
		}
	})
	for _, tc := range []struct {
		name    string
		failure *error
	}{
		{"pre-validation", &preErr},
		{"upfront gas validation", &startErr},
		{"finalization", &finalErr},
		{"post hook", &f.hooks.failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			*tc.failure = mixed
			defer func() { *tc.failure = nil }()
			for _, method := range []string{"eth_call", "eth_estimateGas", "debug_traceCall"} {
				args := vmtypes.TransactionArgs{To: &to, AccessList: &access}
				if startErr != nil && method != "eth_estimateGas" {
					gas := hexutil.Uint64(params.TxGas)
					args.Gas = &gas
				}
				err := f.client.Call(nil, method, args, f.height)
				require.ErrorContains(t, err, mixed.Error(), method)
				var data rpc.DataError
				if errors.As(err, &data) {
					require.Nil(t, data.ErrorData(), method)
				}
			}
		})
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

func TestTraceCallSenderNonce(t *testing.T) {
	for _, hooks := range []bool{false, true} {
		f := newCallRPCFixture(t)
		if hooks {
			f.keeper.SetHooks(f.hooks)
		}
		sender := common.HexToAddress("0x2345")
		nonce := hexutil.Uint64(7)
		for _, tc := range []struct {
			name, code string
			gas        hexutil.Uint64
			reject     bool
		}{
			{"success", "0x6002545000", 200000, false},
			{"revert", "0x6002545060006000fd", 200000, false},
			{"out of gas", "0x6002545000", 21001, false},
			{"hook rejection", "0x6002545000", 200000, true},
		} {
			if tc.reject && !hooks {
				continue
			}
			t.Run(fmt.Sprintf("%s/hooks=%t", tc.name, hooks), func(t *testing.T) {
				if tc.reject {
					f.hooks.failure = traceDenial{}
				}
				code := hexutil.Bytes(common.FromHex(tc.code))
				overrides := rpctypes.StateOverride{sender: {Nonce: &nonce}, f.target: {Code: &code}}
				args := vmtypes.TransactionArgs{From: &sender, To: &f.target, Gas: &tc.gas}
				var diff struct {
					Pre, Post map[common.Address]struct{ Nonce uint64 }
				}
				require.NoError(t, f.client.Call(&diff, "debug_traceCall", args, f.height, map[string]any{
					"tracer": "prestateTracer", "tracerConfig": map[string]bool{"diffMode": true}, "stateOverrides": overrides,
				}))
				require.EqualValues(t, 7, diff.Pre[sender].Nonce)
				require.EqualValues(t, 8, diff.Post[sender].Nonce)
				require.Nil(t, f.keeper.GetAccount(f.ctx, sender))
			})
		}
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

func TestCallRPCSelfAuthorization(t *testing.T) {
	for _, hooks := range []bool{false, true} {
		t.Run(fmt.Sprintf("hooks=%t", hooks), func(t *testing.T) {
			f := newCallRPCFixture(t)
			if hooks {
				f.keeper.SetHooks(f.hooks)
			}
			key, err := crypto.GenerateKey()
			require.NoError(t, err)
			sender := crypto.PubkeyToAddress(key.PublicKey)
			nonce := hexutil.Uint64(7)
			overrides := rpctypes.StateOverride{sender: {Nonce: &nonce}}
			// A self-authorization is checked after the sender's transaction nonce advances.
			auth, err := ethtypes.SignSetCode(key, ethtypes.SetCodeAuthorization{
				ChainID: *uint256.MustFromBig(vmtypes.GetEthChainConfig().ChainID),
				Address: f.target, Nonce: uint64(nonce) + 1,
			})
			require.NoError(t, err)
			args := vmtypes.TransactionArgs{From: &sender, To: &sender, AuthorizationList: []ethtypes.SetCodeAuthorization{auth}}
			var estimate hexutil.Uint64
			require.NoError(t, f.client.Call(&estimate, "eth_estimateGas", args, f.height, overrides))
			args.Gas = &estimate
			var output hexutil.Bytes
			require.NoError(t, f.client.Call(&output, "eth_call", args, f.height, overrides))
			require.Equal(t, hexutil.Bytes{0x12}, output)
			var trace struct{ Output hexutil.Bytes }
			require.NoError(t, f.client.Call(&trace, "debug_traceCall", args, f.height, map[string]any{
				"tracer": "callTracer", "stateOverrides": overrides,
			}))
			require.Equal(t, output, trace.Output)
			// Cosmos rolls back the delegation with a failed execution, but
			// the original transaction's nonce increment survives.
			revert := hexutil.Bytes(common.FromHex("0x60006000fd"))
			overrides[f.target] = rpctypes.OverrideAccount{Code: &revert}
			var diff struct {
				Post map[common.Address]struct {
					Nonce uint64
					Code  hexutil.Bytes
				}
			}
			require.NoError(t, f.client.Call(&diff, "debug_traceCall", args, f.height, map[string]any{
				"tracer": "prestateTracer", "tracerConfig": map[string]bool{"diffMode": true}, "stateOverrides": overrides,
			}))
			require.EqualValues(t, 8, diff.Post[sender].Nonce)
			require.Empty(t, diff.Post[sender].Code)
			require.Nil(t, f.keeper.GetAccount(f.ctx, sender))
		})
	}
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
		keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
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
	fixture.keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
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

func TestEstimatePreservesObserverFailureDuringGasValidation(t *testing.T) {
	to := common.HexToAddress("0x9876")
	data := hexutil.Bytes{1}
	access := ethtypes.AccessList{{Address: to, StorageKeys: []common.Hash{}}}
	for _, tc := range []struct {
		name    string
		args    vmtypes.TransactionArgs
		minimum uint64
	}{
		{"transfer shortcut", vmtypes.TransactionArgs{To: &to, AccessList: &access}, 23_400},
		{"calldata floor", vmtypes.TransactionArgs{To: &to, Data: &data}, 21_040},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCallRPCFixture(t)
			var failure error
			f.keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
				ctx, raw := vmglobal.TxTraceFactory(ctx, info)
				journal := raw.(vmglobal.Collector)
				return ctx, &finalizingTrace{
					Collector: journal,
					start: func(*tracing.VMContext) {
						if info.Message.GasLimit < tc.minimum {
							journal.LatchError(failure)
						}
					},
					finalize: func(*ethtypes.Receipt, error) error {
						if info.Message.GasLimit < tc.minimum {
							return errors.New("finalized after failed gas validation")
						}
						return nil
					},
				}
			})
			var estimate hexutil.Uint64
			estimateGas := func() error { return f.client.Call(&estimate, "eth_estimateGas", tc.args, f.height) }
			require.NoError(t, estimateGas())
			require.EqualValues(t, tc.minimum, estimate)
			failure = errors.New("storage unavailable")
			require.ErrorContains(t, estimateGas(), "storage unavailable")
			failure = errors.Join(vmtypes.NewEstimateGasBudgetError(core.ErrIntrinsicGas), failure)
			require.ErrorContains(t, estimateGas(), "storage unavailable")
			failure = rpctypes.NewTxRejectError(core.ErrIntrinsicGas, []byte{0xde, 0xad})
			var revert rpc.DataError
			require.ErrorAs(t, estimateGas(), &revert)
			require.Equal(t, "0xdead", revert.ErrorData())
			gas := hexutil.Uint64(tc.minimum - 1)
			tc.args.Gas = &gas
			for _, method := range []string{"eth_call", "debug_traceCall"} {
				require.ErrorAs(t, f.client.Call(nil, method, tc.args, f.height), &revert, method)
				require.Equal(t, "0xdead", revert.ErrorData(), method)
			}
		})
	}
}

func TestPostHookPreservesInnerDomainRevert(t *testing.T) {
	f := setupCallRPCFixture(t)
	cause := rpctypes.NewTxRejectError(sdkerrors.ErrOutOfGas, common.FromHex("0xdeadbeef"))
	f.keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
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

func TestPostHookOOGCauseAcrossCallRPCs(t *testing.T) {
	f := setupCallRPCFixture(t)
	gas := hexutil.Uint64(120_000)
	args := vmtypes.TransactionArgs{To: &f.target, Gas: &gas}
	for _, tc := range []struct {
		name    string
		failure error
	}{
		{"joined", errors.Join(sdkerrors.ErrOutOfGas, errors.New("storage unavailable"))},
		{"domain", rpctypes.NewTxRejectError(sdkerrors.ErrOutOfGas, []byte{0xde, 0xad})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.hooks.failure = tc.failure
			for _, method := range []string{"eth_call", "eth_estimateGas"} {
				var out hexutil.Bytes
				err := f.client.Call(&out, method, args, f.height)
				if tc.name == "joined" {
					require.ErrorContains(t, err, "storage unavailable", method)
					continue
				}
				var revert rpc.DataError
				require.ErrorAs(t, err, &revert, method)
				require.Equal(t, "0xdead", revert.ErrorData(), method)
			}
			var trace struct {
				Error   string
				Output  hexutil.Bytes
				GasUsed hexutil.Uint64
			}
			err := f.client.Call(&trace, "debug_traceCall", args, f.height, map[string]any{"tracer": "callTracer"})
			if tc.name == "joined" {
				require.ErrorContains(t, err, "storage unavailable")
				return
			}
			require.NoError(t, err)
			require.Equal(t, vm.ErrExecutionReverted.Error(), trace.Error)
			require.Equal(t, "0xdead", trace.Output.String())
			require.Less(t, trace.GasUsed, gas)
		})
	}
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
				require.JSONEq(t, `{"pre":{},"post":{"0x0000000000000000000000000000000000000000":{"nonce":1}}}`, string(mux.Nested.Nested.Prestate))
				require.Equal(t, stored, keeper.GetState(ctx, target, slot))
			})
		}
	})
}
