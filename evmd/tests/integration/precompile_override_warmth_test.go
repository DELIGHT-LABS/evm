package integration

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	precompilecommon "github.com/cosmos/evm/precompiles/common"
	rpctypes "github.com/cosmos/evm/rpc/types"
	"github.com/cosmos/evm/x/vm/statedb"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

func TestSimulationStaticPrecompileWarmth(t *testing.T) {
	native := common.HexToAddress("0xfffe")
	identity := common.HexToAddress("0x04")
	unrelated := common.HexToAddress("0x9876")
	f, code := newStaticPrecompileWarmthFixture(t, map[common.Address]byte{native: 0x99})
	const childGas = 1000

	baselineData := hexutil.Bytes(common.LeftPadBytes(native.Bytes(), 32))
	baselineArgs := vmtypes.TransactionArgs{To: &f.target, Data: &baselineData}
	var baselineEstimate hexutil.Uint64
	require.NoError(t, f.client.Call(&baselineEstimate, "eth_estimateGas", baselineArgs, f.height))

	replacement := hexutil.Bytes(common.FromHex("607760005360016000f3"))
	accessList := ethtypes.AccessList{{Address: native, StorageKeys: []common.Hash{}}}
	const cold = params.ColdAccountAccessCostEIP2929
	const warm = params.WarmStorageReadCostEIP2929
	for _, tc := range []struct {
		name         string
		callee       common.Address
		overrides    rpctypes.StateOverride
		accessList   *ethtypes.AccessList
		firstAccess  uint64
		wantByte     byte
		sameEstimate bool
	}{
		{name: "omitted", callee: native, firstAccess: cold, wantByte: 0x99},
		{name: "empty", callee: native, overrides: rpctypes.StateOverride{}, firstAccess: cold, wantByte: 0x99, sameEstimate: true},
		{name: "empty target account", callee: native, overrides: rpctypes.StateOverride{f.target: {}}, firstAccess: cold, wantByte: 0x99, sameEstimate: true},
		{name: "same target code", callee: native, overrides: rpctypes.StateOverride{f.target: {Code: &code}}, firstAccess: cold, wantByte: 0x99, sameEstimate: true},
		{name: "unrelated code", callee: native, overrides: rpctypes.StateOverride{unrelated: {Code: &replacement}}, firstAccess: cold, wantByte: 0x99, sameEstimate: true},
		{name: "access list", callee: native, overrides: rpctypes.StateOverride{}, accessList: &accessList, firstAccess: warm, wantByte: 0x99},
		{name: "standard precompile", callee: identity, overrides: rpctypes.StateOverride{}, firstAccess: warm, wantByte: 0x42},
		{name: "replace standard precompile", callee: identity, overrides: rpctypes.StateOverride{identity: {Code: &replacement}}, firstAccess: cold, wantByte: 0x77},
		{name: "move static precompile", callee: unrelated, overrides: rpctypes.StateOverride{native: {MovePrecompileTo: &unrelated}}, firstAccess: warm, wantByte: 0x99},
		{name: "move onto static precompile", callee: native, overrides: rpctypes.StateOverride{identity: {MovePrecompileTo: &native}}, firstAccess: warm, wantByte: 0x42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := hexutil.Bytes(common.LeftPadBytes(tc.callee.Bytes(), 32))
			args := vmtypes.TransactionArgs{To: &f.target, Data: &data, AccessList: tc.accessList}
			traceConfig := map[string]any{}
			rpcArgs := []any{args, f.height}
			if tc.overrides != nil {
				traceConfig["stateOverrides"] = tc.overrides
				rpcArgs = append(rpcArgs, tc.overrides)
			}

			var result struct {
				Failed     bool
				StructLogs []struct {
					Op      string
					GasCost uint64
				}
			}
			require.NoError(t, f.client.Call(&result, "debug_traceCall", args, f.height, traceConfig))
			require.False(t, result.Failed)
			var callCosts []uint64
			for _, step := range result.StructLogs {
				if step.Op == "CALL" {
					callCosts = append(callCosts, step.GasCost)
				}
			}
			assert.Equal(t, []uint64{childGas + tc.firstAccess, childGas + warm}, callCosts)

			var estimate hexutil.Uint64
			require.NoError(t, f.client.Call(&estimate, "eth_estimateGas", rpcArgs...))
			if tc.sameEstimate {
				assert.Equal(t, baselineEstimate, estimate)
			}
			args.Gas = &estimate
			rpcArgs[0] = args
			var out hexutil.Bytes
			require.NoError(t, f.client.Call(&out, "eth_call", rpcArgs...))
			require.Equal(t, hexutil.Bytes{tc.wantByte, tc.wantByte}, out)
		})
	}
}

func TestSimulationStaticPrecompileWarmthInView(t *testing.T) {
	native := common.HexToAddress("0xfffe")
	source := common.HexToAddress("0xfffd")
	f, _ := newStaticPrecompileWarmthFixture(t, map[common.Address]byte{native: 0x99, source: 0x77})

	var viewGas uint64
	var viewOutput []byte
	f.keeper.SetSimulationPreValidator(func(ctx sdk.Context, msg core.Message) (uint64, error) {
		view, err := f.keeper.CallEVMViewWithData(ctx, msg.From, msg.To, msg.Data, nil)
		if err != nil {
			return 0, err
		}
		viewGas, viewOutput = view.GasUsed, view.Ret
		return 0, nil
	})

	data := hexutil.Bytes(common.LeftPadBytes(native.Bytes(), 32))
	args := vmtypes.TransactionArgs{From: &f.target, To: &f.target, Data: &data}
	callView := func(overrides rpctypes.StateOverride, wantByte byte) uint64 {
		t.Helper()
		rpcArgs := []any{args, f.height}
		if overrides != nil {
			rpcArgs = append(rpcArgs, overrides)
		}
		viewGas, viewOutput = 0, nil
		var out hexutil.Bytes
		require.NoError(t, f.client.Call(&out, "eth_call", rpcArgs...))
		require.Equal(t, hexutil.Bytes{wantByte, wantByte}, out)
		require.Equal(t, []byte(out), viewOutput)
		return viewGas
	}

	omittedGas := callView(nil, 0x99)
	emptyGas := callView(rpctypes.StateOverride{}, 0x99)
	require.Equal(t, omittedGas, emptyGas, "empty override must preserve nested view gas")

	movedGas := callView(rpctypes.StateOverride{source: {MovePrecompileTo: &native}}, 0x77)
	const coldSurcharge = params.ColdAccountAccessCostEIP2929 - params.WarmStorageReadCostEIP2929
	require.Equal(t, omittedGas, movedGas+coldSurcharge, "the moved precompile must start warm in the nested view")
}

func newStaticPrecompileWarmthFixture(t *testing.T, precompiles map[common.Address]byte) (callRPCFixture, hexutil.Bytes) {
	t.Helper()
	f := newCallRPCFixture(t)
	vmParams := f.keeper.GetParams(f.ctx)
	for addr, output := range precompiles {
		f.keeper.RegisterStaticPrecompile(addr, &nativeBudgetProbe{
			Precompile: precompilecommon.Precompile{ContractAddress: addr},
			read:       func(sdk.Context) ([]byte, error) { return []byte{output}, nil },
		})
		vmParams.ActiveStaticPrecompiles = append(vmParams.ActiveStaticPrecompiles, addr.Hex())
	}
	require.NoError(t, f.keeper.SetParams(f.ctx, vmParams))

	// Call the address in calldata twice with 1,000 gas and input 0x42.
	// Return the first byte of each call's output.
	code := hexutil.Bytes(common.FromHex(
		"6042600053" + // mstore8(0, 0x42)
			"600160016001600060006000356103e8f150" + // call(..., outOffset=1, outSize=1)
			"600160026001600060006000356103e8f150" + // call(..., outOffset=2, outSize=1)
			"60026001f3")) // return(1, 2)
	state := statedb.New(f.ctx, f.keeper, statedb.NewEmptyTxConfig())
	state.SetCode(f.target, code, tracing.CodeChangeUnspecified)
	require.NoError(t, state.Commit())
	return f, code
}
