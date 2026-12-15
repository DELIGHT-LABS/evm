package integration

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	rpctypes "github.com/cosmos/evm/rpc/types"
	"github.com/cosmos/evm/testutil/integration/evm/network"
	vmkeeper "github.com/cosmos/evm/x/vm/keeper"
	"github.com/cosmos/evm/x/vm/statedb"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	vmglobal "github.com/cosmos/evm/x/vm/tracer/global"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// Exercise native reentry while the real StateDB publishes to the app keeper.
type reenteringAccountKeeper struct {
	*vmkeeper.Keeper
	reenter func(common.Address)
}

func (k reenteringAccountKeeper) SetAccount(ctx sdk.Context, addr common.Address, account statedb.Account) error {
	k.reenter(addr)
	return k.Keeper.SetAccount(ctx, addr, account)
}

func TestApplyMessageReaderLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name     string
		nested   bool
		gas      uint64
		override bool
	}{
		{"commit", false, 200000, false},
		{"flush", true, 200000, false},
		{"intrinsic rejection", false, 1, false},
		{"nested intrinsic rejection", true, 1, false},
		{"override rejection", false, 200000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nw := network.NewUnitTestNetwork(createNetworkApp)
			keeper := nw.App.GetEVMKeeper()
			ctx, _ := nw.GetContext().CacheContext()
			cfg, err := keeper.EVMConfig(ctx, ctx.BlockHeader().ProposerAddress)
			require.NoError(t, err)
			target := common.HexToAddress("0x4567")
			probe := common.HexToAddress("0x5678")
			parentImpl := common.HexToAddress("0x6789")
			nextImpl := common.HexToAddress("0x789a")
			msg := core.Message{To: &target, GasLimit: tc.gas, Value: big.NewInt(0), GasPrice: big.NewInt(0)}
			manager := vmtracer.New(nil)
			ctx = vmtracer.WithManager(ctx, manager)
			ctx, raw := vmglobal.TxTraceFactory(ctx, vmtracer.ExecutionInfo{Message: msg, Commit: true})
			collector := raw.(vmglobal.Collector)
			var ends []error
			var cause error
			if tc.gas == 1 {
				cause = traceDenial{}
			}
			var finalized int
			manager.InstallGlobal(&finalizingTrace{
				Collector: collector,
				failure:   cause,
				end:       func(err error) { ends = append(ends, err) },
				finalize: func(receipt *types.Receipt, err error) error {
					require.Len(t, ends, 1)
					require.NoError(t, err)
					require.Positive(t, receipt.GasUsed)
					require.Empty(t, keeper.GetState(ctx, target, common.Hash{}))
					finalized++
					return nil
				},
			})
			txConfig := statedb.NewEmptyTxConfig()
			parentDB := statedb.New(ctx, keeper, txConfig)
			parentDB.SetCode(probe, types.AddressToDelegation(parentImpl), tracing.CodeChangeUnspecified)
			parentDB.SetCode(parentImpl, common.FromHex("0x604260005360016000f3"), tracing.CodeChangeUnspecified)
			parentEVM := keeper.NewEVM(ctx, msg, cfg, manager.NestedHooks(), parentDB)
			continuation := parentEVM
			db := statedb.New(ctx, reenteringAccountKeeper{Keeper: keeper, reenter: func(addr common.Address) {
				if addr != target {
					return
				}
				output, _, err := parentEVM.Call(common.Address{}, probe, nil, 50000, uint256.NewInt(0))
				require.NoError(t, err)
				require.Equal(t, []byte{0x42}, output)
				nextDB := statedb.New(ctx, keeper, txConfig)
				nextDB.SetCode(probe, types.AddressToDelegation(nextImpl), tracing.CodeChangeUnspecified)
				nextDB.SetCode(nextImpl, common.FromHex("0x604360005360016000f3"), tracing.CodeChangeUnspecified)
				continuation = keeper.NewEVM(ctx, msg, cfg, manager.NestedHooks(), nextDB)
			}}, txConfig)
			db.SetCode(target, common.FromHex("0x600160005500"), tracing.CodeChangeUnspecified)
			var overrides *rpctypes.StateOverride
			if tc.override {
				storage := map[common.Hash]common.Hash{}
				overrides = &rpctypes.StateOverride{target: {State: &storage, StateDiff: &storage}}
			}
			hooks := manager.Hooks()
			if tc.nested {
				_, err := db.GetCacheContext()
				require.NoError(t, err)
				hooks = manager.NestedHooks()
				manager.LatchError(cause)
			}

			response, err := keeper.ApplyMessageWithConfig(ctx, db, msg, hooks, true, tc.nested, cfg, txConfig, false, overrides)
			if tc.override || tc.nested || tc.gas == 1 {
				require.Zero(t, finalized)
			} else {
				require.Equal(t, 1, finalized)
			}

			wantAddresses := []common.Address{parentImpl, nextImpl}
			wantOutput := []byte{0x43}
			switch {
			case tc.override:
				require.ErrorContains(t, err, "failed to apply state override")
				require.Nil(t, response)
				require.Empty(t, ends)
			case tc.gas == 1 && tc.nested:
				require.ErrorIs(t, err, core.ErrIntrinsicGas)
				require.Nil(t, response)
				require.Empty(t, ends)
				require.ErrorIs(t, manager.ExecutionError(), cause)
			case tc.gas == 1:
				require.ErrorIs(t, err, cause)
				require.Nil(t, response)
				require.Len(t, ends, 1)
				require.ErrorIs(t, ends[0], core.ErrIntrinsicGas)
				require.ErrorIs(t, manager.ExecutionError(), cause)
			default:
				require.NoError(t, err)
				require.False(t, response.Failed())
				stateCtx := ctx
				if tc.nested {
					stateCtx, err = db.GetCacheContext()
					require.NoError(t, err)
					require.Empty(t, ends)
					require.Equal(t, common.Hash{}, keeper.GetState(ctx, target, common.Hash{}))
				} else {
					require.Len(t, ends, 1)
					require.NoError(t, ends[0])
				}
				require.Equal(t, common.HexToHash("0x1"), keeper.GetState(stateCtx, target, common.Hash{}))
			}
			if tc.override || tc.gas == 1 {
				wantAddresses = []common.Address{parentImpl}
				wantOutput = []byte{0x42}
				require.Equal(t, common.Hash{}, keeper.GetState(ctx, target, common.Hash{}))
			}
			output, _, err := continuation.Call(common.Address{}, probe, nil, 50000, uint256.NewInt(0))
			require.NoError(t, err)
			require.Equal(t, wantOutput, output)
			var codeAddresses []common.Address
			for _, observation := range collector.Observations() {
				if observation.Kind == vmtracer.CallEnter && observation.Target == probe {
					codeAddresses = append(codeAddresses, observation.CodeAddress)
				}
			}
			require.Equal(t, wantAddresses, codeAddresses)
		})
	}
}

func TestApplicationFinalizationBeforeInternalCommit(t *testing.T) {
	sender := common.HexToAddress("0x1234")
	target := common.HexToAddress("0x5678")
	nw := network.NewUnitTestNetwork(createNetworkApp, network.WithPreFundedAccounts(sender.Bytes()))
	keeper := nw.App.GetEVMKeeper()
	var outcomes []error
	keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.Tracer) {
		ctx, raw := vmglobal.TxTraceFactory(ctx, info)
		return ctx, &finalizingTrace{
			Collector: raw.(vmglobal.Collector),
			finalize: func(_ *types.Receipt, err error) error {
				outcomes = append(outcomes, err)
				return traceDenial{}
			},
		}
	})
	for _, tc := range []struct {
		code string
		want error
	}{
		{"0x600160005500", nil},
		{"0x60006000fd", vm.ErrExecutionReverted},
		{"0x5b600056", vm.ErrOutOfGas},
	} {
		ctx, _ := nw.GetContext().CacheContext()
		db := statedb.New(ctx, keeper, statedb.NewEmptyTxConfig())
		db.SetCode(target, common.FromHex(tc.code), tracing.CodeChangeUnspecified)
		outcomes = nil
		res, err := keeper.CallEVMWithData(ctx, db, sender, &target, nil, true, false, big.NewInt(100_000))
		require.ErrorIs(t, err, traceDenial{})
		require.Equal(t, []byte{0xde, 0xad}, res.Ret)
		require.Equal(t, []error{tc.want}, outcomes)
		require.Empty(t, keeper.GetState(ctx, target, common.Hash{}))
	}
}

func TestViewPreservesObserverFailureBeforeGasValidation(t *testing.T) {
	sender := common.HexToAddress("0x1234")
	target := common.HexToAddress("0x5678")
	nw := network.NewUnitTestNetwork(createNetworkApp, network.WithPreFundedAccounts(sender.Bytes()))
	keeper := nw.App.GetEVMKeeper()
	failure := errors.New("observer unavailable")
	keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.Tracer) {
		ctx, raw := vmglobal.TxTraceFactory(ctx, info)
		journal := raw.(vmglobal.Collector)
		return ctx, &finalizingTrace{
			Collector: journal,
			start:     func(*tracing.VMContext) { journal.LatchError(failure) },
			finalize: func(*types.Receipt, error) error {
				t.Fatal("must not finalize after an observer failure")
				return nil
			},
		}
	})
	for _, gas := range []int64{1, 100_000} {
		_, err := keeper.CallEVMViewWithData(nw.GetContext(), sender, &target, nil, big.NewInt(gas))
		require.ErrorIs(t, err, failure)
	}
}
