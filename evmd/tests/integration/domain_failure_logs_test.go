package integration

import (
	"crypto/sha256"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/cosmos/evm/testutil/integration/evm/network"
	"github.com/cosmos/evm/x/vm/statedb"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	vmglobal "github.com/cosmos/evm/x/vm/tracer/global"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

type domainLogHooks struct {
	receipt    *ethtypes.Receipt
	logsAtHook int
	gasLimit   uint64
}

func (h *domainLogHooks) PostTxProcessing(ctx sdk.Context, _ common.Address, _ core.Message, receipt *ethtypes.Receipt) error {
	h.receipt = receipt
	h.gasLimit = ctx.GasMeter().Limit()
	h.logsAtHook = len(receipt.Logs)
	return nil
}

func (h *domainLogHooks) EstimatePostTxProcessing(ctx sdk.Context, sender common.Address, msg core.Message, receipt *ethtypes.Receipt) error {
	return h.PostTxProcessing(ctx, sender, msg, receipt)
}

func TestDomainFailurePreservesAuthorizationRefund(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	target := common.HexToAddress("0x4567")
	for _, denial := range []string{"none", "tracer", "hook"} {
		t.Run(denial, func(t *testing.T) {
			nw := network.NewUnitTestNetwork(createNetworkApp, network.WithPreFundedAccounts(sender.Bytes()))
			keeper := nw.App.GetEVMKeeper()
			const hookGas = 1_000
			switch denial {
			case "tracer":
				keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
					ctx, raw := vmglobal.TxTraceFactory(ctx, info)
					return ctx, &finalizingTrace{
						Collector: raw.(vmglobal.Collector),
						finalize:  func(*ethtypes.Receipt, error) error { return traceDenial{} },
					}
				})
			case "hook":
				keeper.SetHooks(deliveryPostHook(func(ctx sdk.Context, receipt *ethtypes.Receipt) error {
					require.Equal(t, ethtypes.ReceiptStatusSuccessful, receipt.Status)
					ctx.GasMeter().ConsumeGas(hookGas, "policy check")
					return traceDenial{}
				}))
			}
			id := uint256.MustFromBig(nw.GetEIP155ChainID())
			signer := ethtypes.LatestSignerForChainID(nw.GetEIP155ChainID())
			auth, err := ethtypes.SignSetCode(key, ethtypes.SetCodeAuthorization{ChainID: *id, Address: target, Nonce: 1})
			require.NoError(t, err)
			for _, tc := range []struct {
				name, code                      string
				limit, gross, success, rejected uint64
			}{
				// The 12,500 existing-account discount is capped at 20% of gross gas.
				{"capped", "0x00", 60_000, 46_000, 36_800, 36_800},
				// Set and clear a slot. Only success can refund more than 12,500.
				{"storage", "0x60016000556000600055", 80_000, 68_212, 54_570, 55_712},
				{"minimum", "0x00", 80_000, 46_000, 40_000, 40_000},
			} {
				t.Run(tc.name, func(t *testing.T) {
					db := nw.GetStateDB()
					db.SetCode(target, common.FromHex(tc.code), tracing.CodeChangeUnspecified)
					require.NoError(t, db.Commit())
					tx, err := ethtypes.SignNewTx(key, signer, &ethtypes.SetCodeTx{
						ChainID: id, To: sender, Gas: tc.limit, AuthList: []ethtypes.SetCodeAuthorization{auth},
						GasFeeCap: uint256.NewInt(1_000_000_000), GasTipCap: uint256.NewInt(1_000_000_000),
					})
					require.NoError(t, err)
					var msg vmtypes.MsgEthereumTx
					require.NoError(t, msg.FromSignedEthereumTx(tx, signer))
					enc := nw.GetEncodingConfig()
					wrapped, err := msg.BuildTx(enc.TxConfig.NewTxBuilder(), nw.GetBaseDenom())
					require.NoError(t, err)
					raw, err := enc.TxConfig.TxEncoder()(wrapped)
					require.NoError(t, err)
					ctx, _ := nw.GetContext().CacheContext()
					ctx, err = nw.App.GetAnteHandler()(ctx.WithTxBytes(raw).WithIsCheckTx(false), wrapped, false)
					require.NoError(t, err)
					res, err := keeper.ApplyTransaction(ctx, tx)
					require.NoError(t, err)
					require.Equal(t, tc.gross, res.MaxUsedGas)
					require.Equal(t, res.GasUsed, ctx.GasMeter().GasConsumed())
					if denial == "none" {
						require.False(t, res.Failed())
						require.Equal(t, tc.success, res.GasUsed)
						require.EqualValues(t, 2, keeper.GetNonce(ctx, sender))
					} else {
						require.Equal(t, vm.ErrExecutionReverted.Error(), res.VmError)
						require.Equal(t, traceDenial{}.RevertData(), res.Ret)
						want := tc.rejected
						if denial == "hook" && tc.name != "minimum" {
							want += hookGas
						}
						require.Equal(t, want, res.GasUsed)
						require.EqualValues(t, 1, keeper.GetNonce(ctx, sender))
						require.Empty(t, keeper.GetCode(ctx, keeper.GetCodeHash(ctx, sender)))
					}
				})
			}
		})
	}
}

func TestDomainFailureDiscardsEVMLogs(t *testing.T) {
	for _, boundary := range []string{"transaction without hooks", "transaction with hooks", "direct message"} {
		t.Run(boundary, func(t *testing.T) {
			nw := network.NewUnitTestNetwork(createNetworkApp)
			ctx := nw.GetContext()
			keeper := nw.App.GetEVMKeeper()
			hooks := &domainLogHooks{}
			if boundary == "transaction with hooks" {
				keeper.SetHooks(hooks)
			}
			require.Equal(t, boundary == "transaction with hooks", keeper.HasHooks())
			target := common.HexToAddress("0x4567")
			slot := common.Hash{}
			initial := common.HexToHash("0x3")
			state := nw.GetStateDB()
			// Clear a populated slot to earn a refund, then emit LOG0 and LOG1 and return 0x12.
			code := common.FromHex("0x6000600055601260005360016000a060ab60016000a160016000f3")
			state.SetCode(target, code, tracing.CodeChangeUnspecified)
			state.SetState(target, slot, initial)
			require.NoError(t, state.Commit())
			key, err := crypto.HexToECDSA("0000000000000000000000000000000000000000000000000000000000000001")
			require.NoError(t, err)
			signer := ethtypes.LatestSignerForChainID(vmtypes.GetEthChainConfig().ChainID)
			tx, err := ethtypes.SignNewTx(key, signer, &ethtypes.LegacyTx{To: &target, Gas: 40000, GasPrice: big.NewInt(0), Value: big.NewInt(0)})
			require.NoError(t, err)
			var controlGas, controlMaxGas uint64

			for _, tc := range []struct {
				name  string
				cause error
			}{
				{"success retains logs", nil},
				{"domain failure discards logs", unmarkedDomainError{}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					actualCtx, _ := ctx.CacheContext()
					actualCtx = actualCtx.WithGasMeter(storetypes.NewGasMeter(200000))
					var ends []error
					var collector vmglobal.Collector
					factory := func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
						ctx, raw := vmglobal.TxTraceFactory(ctx, info)
						collector = raw.(vmglobal.Collector)
						return ctx, &finalizingTrace{
							Collector: collector,
							failure:   tc.cause,
							end:       func(err error) { ends = append(ends, err) },
						}
					}
					var response *vmtypes.MsgEthereumTxResponse
					if boundary == "direct message" {
						cfg, err := keeper.EVMConfig(actualCtx, actualCtx.BlockHeader().ProposerAddress)
						require.NoError(t, err)
						message, err := core.TransactionToMessage(tx, signer, cfg.BaseFee)
						require.NoError(t, err)
						manager := vmtracer.New(nil)
						actualCtx = vmtracer.WithManager(actualCtx, manager)
						execCtx, tr := factory(actualCtx, vmtracer.ExecutionInfo{Message: *message, Commit: true})
						manager.InstallGlobal(tr)
						txConfig := statedb.NewEmptyTxConfig()
						db := statedb.New(execCtx, keeper, txConfig)
						response, err = keeper.ApplyMessageWithConfig(execCtx, db, *message, manager.Hooks(), true, false, cfg, txConfig, false, nil)
						require.NoError(t, err)
					} else {
						keeper.SetGlobalTracerFactories(factory)
						response, err = keeper.ApplyTransaction(actualCtx, tx)
						require.NoError(t, err)
						require.NotNil(t, response)
						require.Equal(t, response.GasUsed, actualCtx.GasMeter().GasConsumed())
					}
					require.NotNil(t, response)
					require.Len(t, ends, 1)
					require.NoError(t, ends[0], "the EVM must succeed before the domain cause is latched")
					var emitted []vmtracer.Observation
					for _, observation := range collector.Observations() {
						if observation.Kind == vmtracer.Log {
							emitted = append(emitted, observation)
						}
					}
					require.Len(t, emitted, 2)
					for _, observation := range emitted {
						require.NotNil(t, observation.Log)
						require.Equal(t, target, observation.Log.Address)
						require.Nil(t, observation.Log.Data)
						require.True(t, observation.HasLogDataDigest)
						require.Equal(t, sha256.Sum256([]byte{0x12}), observation.LogDataDigest)
					}
					require.Empty(t, emitted[0].Log.Topics)
					require.Equal(t, []common.Hash{common.HexToHash("0xab")}, emitted[1].Log.Topics)
					actualCtx = actualCtx.WithGasMeter(storetypes.NewInfiniteGasMeter())
					actualState := keeper.GetState(actualCtx, target, slot)
					t.Logf("code=%x EVMEnd=%v emitted=%d VmError=%q Ret=%x GasUsed=%d MaxUsedGas=%d responseLogs=%d state=%s parent=%s",
						code, ends[0], len(emitted), response.VmError, response.Ret, response.GasUsed, response.MaxUsedGas, len(response.Logs), actualState, keeper.GetState(ctx, target, slot))
					if hooks.receipt != nil {
						t.Logf("actual posthook receipt: atHookLogs=%d returnedLogs=%d status=%d gas=%d bloom=%x",
							hooks.logsAtHook, len(hooks.receipt.Logs), hooks.receipt.Status, hooks.receipt.GasUsed, hooks.receipt.Bloom)
					}
					require.Equal(t, initial, keeper.GetState(ctx, target, slot))
					if tc.cause == nil {
						require.False(t, response.Failed())
						require.Equal(t, []byte{0x12}, response.Ret)
						require.Len(t, response.Logs, 2)
						for _, log := range response.Logs {
							require.Equal(t, target.Hex(), log.Address)
							require.Equal(t, []byte{0x12}, log.Data)
						}
						require.Empty(t, response.Logs[0].Topics)
						require.Equal(t, []string{common.HexToHash("0xab").Hex()}, response.Logs[1].Topics)
						require.Equal(t, common.Hash{}, actualState)
						require.Less(t, response.GasUsed, response.MaxUsedGas)
						require.Positive(t, response.GasUsed)
						require.Less(t, response.GasUsed, tx.Gas())
						controlGas, controlMaxGas = response.GasUsed, response.MaxUsedGas
						if hooks.receipt != nil {
							require.Equal(t, 2, hooks.logsAtHook)
							require.Equal(t, vmtypes.LogsToEthereum(response.Logs), hooks.receipt.Logs)
							require.Equal(t, ethtypes.ReceiptStatusSuccessful, hooks.receipt.Status)
							require.NotEqual(t, ethtypes.Bloom{}, hooks.receipt.Bloom)
						}
					} else {
						require.True(t, response.Failed())
						require.Equal(t, vm.ErrExecutionReverted.Error(), response.VmError)
						require.Equal(t, []byte{0xde, 0xad}, response.Ret)
						require.Greater(t, response.GasUsed, controlGas)
						require.Equal(t, controlMaxGas, response.GasUsed)
						require.Equal(t, controlMaxGas, response.MaxUsedGas)
						require.Equal(t, initial, actualState)
						require.Empty(t, response.Logs, "domain failure must discard successfully executed LOG0 and LOG1")
						if hooks.receipt != nil {
							require.Equal(t, tx.Gas()-controlMaxGas, hooks.gasLimit)
							require.Empty(t, hooks.receipt.Logs)
							require.Equal(t, ethtypes.ReceiptStatusFailed, hooks.receipt.Status)
							require.Equal(t, ethtypes.Bloom{}, hooks.receipt.Bloom)
							require.Zero(t, hooks.logsAtHook, "posthooks must receive the failed outcome without EVM logs")
						}
					}
					if boundary == "transaction with hooks" {
						require.NotNil(t, hooks.receipt)
						require.Equal(t, response.GasUsed, hooks.receipt.GasUsed)
					}
				})
			}
		})
	}
}
