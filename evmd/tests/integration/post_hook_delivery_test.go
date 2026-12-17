package integration

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	abci "github.com/cometbft/cometbft/abci/types"
	cmtrpctypes "github.com/cometbft/cometbft/rpc/core/types"
	cmttypes "github.com/cometbft/cometbft/types"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/evm"
	"github.com/cosmos/evm/indexer"
	"github.com/cosmos/evm/rpc/backend"
	"github.com/cosmos/evm/rpc/backend/mocks"
	rpctypes "github.com/cosmos/evm/rpc/types"
	"github.com/cosmos/evm/testutil/constants"
	"github.com/cosmos/evm/testutil/integration/evm/network"
	feemarkettypes "github.com/cosmos/evm/x/feemarket/types"
	"github.com/cosmos/evm/x/vm/statedb"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	vmglobal "github.com/cosmos/evm/x/vm/tracer/global"
	vmtypes "github.com/cosmos/evm/x/vm/types"

	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"

	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
)

type deliveryPostHook func(sdk.Context, *ethtypes.Receipt) error

func (h deliveryPostHook) PostTxProcessing(ctx sdk.Context, _ common.Address, _ core.Message, receipt *ethtypes.Receipt) error {
	return h(ctx, receipt)
}

func (h deliveryPostHook) EstimatePostTxProcessing(ctx sdk.Context, sender common.Address, msg core.Message, receipt *ethtypes.Receipt) error {
	return h.PostTxProcessing(ctx, sender, msg, receipt)
}

func deliveryBackend(t *testing.T, nw *network.UnitTestNetwork, txBytes []byte, finalized *abci.ResponseFinalizeBlock, indexed bool) *backend.Backend {
	t.Helper()
	height := nw.App.LastBlockHeight()
	block := &cmttypes.Block{
		Header: cmttypes.Header{Height: height},
		Data:   cmttypes.Data{Txs: cmttypes.Txs{txBytes}},
	}
	encoding := nw.GetEncodingConfig()
	clientCtx := client.Context{}.WithTxConfig(encoding.TxConfig).WithCodec(encoding.Codec)
	db := dbm.NewMemDB()
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	logger := log.NewNopLogger()
	txIndexer := indexer.NewKVIndexer(db, logger, clientCtx)
	require.NoError(t, txIndexer.IndexBlock(block, finalized.TxResults))
	b := &backend.Backend{ClientCtx: clientCtx, Indexer: txIndexer, Logger: logger}
	if indexed {
		// Only the Comet transport is stubbed; use the actual finalized result and index.
		comet := mocks.NewClient(t)
		comet.On("Block", mock.Anything, &height).Return(&cmtrpctypes.ResultBlock{Block: block}, nil).Once()
		comet.On("BlockResults", mock.Anything, &height).Return(&cmtrpctypes.ResultBlockResults{
			Height: height, TxsResults: finalized.TxResults, FinalizeBlockEvents: finalized.Events,
		}, nil).Once()
		b.RPCClient = comet
		b.QueryClient = &rpctypes.QueryClient{QueryClient: nw.GetEvmClient()}
	}
	return b
}

func TestParentGasDelivery(t *testing.T) {
	const price = 1_000_000_000
	target, reader := common.HexToAddress("0x1234"), common.HexToAddress("0x4321")
	for _, tc := range []struct {
		name     string
		gas      uint64
		rejected bool
	}{
		{"FinalizeExecution", 50_000, false},
		{"OnTxEnd", 50_000, false},
		{"exact budget meter", 50_000, false},
		{"post hook", 50_000, false},
		{"sufficient", 200_000, false},
		{"joined", 50_000, true},
		{"invalid", 50_000, true},
		{"fixed cap", 50_000, true},
		{"tied cap", 50_000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, err := crypto.GenerateKey()
			require.NoError(t, err)
			payer := crypto.PubkeyToAddress(key.PublicKey)
			genesis := vmtypes.DefaultGenesisState()
			genesis.Params.EvmDenom = constants.ExampleAttoDenom
			genesis.Params.ExtendedDenomOptions = &vmtypes.ExtendedDenomOptions{ExtendedDenom: constants.ExampleAttoDenom}
			code := "0x600160005560006000a000" // SSTORE, LOG0
			if tc.name == "invalid" {
				code = "0xfe"
			}
			genesis.Preinstalls = []vmtypes.Preinstall{
				{Name: "target", Address: target.Hex(), Code: code},
				{Name: "reader", Address: reader.Hex(), Code: "0x6000620200005200"},
			}
			nw := network.NewUnitTestNetwork(createNetworkApp, network.WithPreFundedAccounts(payer.Bytes()),
				network.WithCustomGenesis(network.CustomGenesisState{vmtypes.ModuleName: genesis}))
			keeper, bank := nw.App.GetEVMKeeper(), nw.App.GetBankKeeper()
			denom := nw.GetBaseDenom()
			before := bank.GetBalance(nw.GetContext(), payer.Bytes(), denom).Amount
			if tc.name == "post hook" {
				keeper.SetHooks(deliveryPostHook(func(ctx sdk.Context, _ *ethtypes.Receipt) error {
					db := statedb.New(ctx, keeper, statedb.NewEmptyTxConfig())
					_, err := keeper.CallEVMWithData(ctx, db, target, &reader, nil, false, false, nil)
					return err
				}))
			} else {
				keeper.SetGlobalTracerFactories(func(ctx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
					if info.Mode != vmtracer.ModeDeliver {
						return ctx, nil
					}
					ctx, raw := vmglobal.TxTraceFactory(ctx, info)
					tr := &meteredTrace{finalizingTrace: &finalizingTrace{Collector: raw.(vmglobal.Collector)}}
					read := func(callCtx sdk.Context) error {
						var gasCap *big.Int
						switch tc.name {
						case "fixed cap":
							gasCap = big.NewInt(30_000)
						case "tied cap":
							gasCap = new(big.Int).SetUint64(callCtx.GasMeter().GasRemaining())
						}
						_, err := keeper.CallEVMViewWithData(callCtx, target, &reader, nil, gasCap)
						tr.pending = callCtx.GasMeter().GasConsumed()
						if tc.name == "joined" {
							return errors.Join(err, errors.New("observer unavailable"))
						}
						return err
					}
					if tc.name == "OnTxEnd" {
						tr.end = func(error) { tr.LatchError(read(ctx)) }
					} else {
						tr.finalize = func(receipt *ethtypes.Receipt, _ error) error {
							callCtx := ctx
							if tc.name == "exact budget meter" {
								remaining := uint64(0)
								if info.Message.GasLimit > receipt.GasUsed {
									remaining = info.Message.GasLimit - receipt.GasUsed
								}
								callCtx = ctx.WithGasMeter(storetypes.NewGasMeter(remaining))
							}
							return read(callCtx)
						}
					}
					return ctx, tr
				})
			}
			signer := ethtypes.LatestSignerForChainID(nw.GetEIP155ChainID())
			tx, err := ethtypes.SignNewTx(key, signer, &ethtypes.LegacyTx{To: &target, Gas: tc.gas, GasPrice: big.NewInt(price)})
			require.NoError(t, err)
			var msg vmtypes.MsgEthereumTx
			require.NoError(t, msg.FromSignedEthereumTx(tx, signer))
			encoding := nw.GetEncodingConfig()
			wrapped, err := msg.BuildTx(encoding.TxConfig.NewTxBuilder(), denom)
			require.NoError(t, err)
			raw, err := encoding.TxConfig.TxEncoder()(wrapped)
			require.NoError(t, err)
			block, err := nw.NextBlockWithTxs(raw)
			require.NoError(t, err)
			require.Len(t, block.TxResults, 1)
			result := block.TxResults[0]
			if tc.rejected {
				require.NotZero(t, result.Code)
				require.Contains(t, result.Log, "out of gas")
				if tc.name == "joined" {
					require.Contains(t, result.Log, "observer unavailable")
				}
				return
			}
			require.Equal(t, abci.CodeTypeOK, result.Code, result.Log)
			ctx, err := nw.App.GetBaseApp().CreateQueryContext(nw.App.LastBlockHeight(), false)
			require.NoError(t, err)
			require.EqualValues(t, 1, keeper.GetNonce(ctx, payer))
			require.Equal(t, sdkmath.NewInt(result.GasUsed).MulRaw(price), before.Sub(bank.GetBalance(ctx, payer.Bytes(), denom).Amount))
			receipt, err := deliveryBackend(t, nw, raw, block, true).GetTransactionReceipt(t.Context(), tx.Hash())
			require.NoError(t, err)
			if tc.name == "sufficient" {
				require.Equal(t, hexutil.Uint(ethtypes.ReceiptStatusSuccessful), receipt["status"])
				require.Equal(t, common.HexToHash("0x1"), keeper.GetState(ctx, target, common.Hash{}))
				return
			}
			require.Equal(t, hexutil.Uint(ethtypes.ReceiptStatusFailed), receipt["status"])
			require.Equal(t, hexutil.Uint64(tc.gas), receipt["gasUsed"])
			require.Empty(t, receipt["logs"])
			require.Equal(t, common.Hash{}, keeper.GetState(ctx, target, common.Hash{}))
			responses, err := vmtypes.DecodeTxResponses(result.Data)
			require.NoError(t, err)
			require.Equal(t, vm.ErrOutOfGas.Error(), responses[0].VmError)
			require.Empty(t, responses[0].Ret)
		})
	}
}

func TestPostHookDeliveryRejection(t *testing.T) {
	const (
		gasLimit = uint64(200_000)
		gasPrice = int64(1_000_000_000)
		txValue  = int64(19)
		// Eight PUSH1s, two cold slot initializations, a warm reset, and LOG0 (before refunds).
		evmGas = uint64(21_000 + 24 + 2*22_100 + 100 + 375)
	)
	policyArg, err := abi.NewType("uint256", "", nil)
	require.NoError(t, err)
	policyError := abi.NewError("PolicyDenied", abi.Arguments{{Type: policyArg}})
	policyArgs, err := policyError.Inputs.Pack(big.NewInt(7))
	require.NoError(t, err)
	revertData := slices.Concat(policyError.ID[:4], policyArgs)
	addressArg, err := abi.NewType("address", "", nil)
	require.NoError(t, err)
	limitError := abi.NewError("TransferLimit", abi.Arguments{{Type: addressArg}, {Type: policyArg}})
	limitArgs, err := limitError.Inputs.Pack(common.HexToAddress("0xbeef"), big.NewInt(23))
	require.NoError(t, err)
	limitData := slices.Concat(limitError.ID[:4], limitArgs)
	plainError := errors.New("post-hook execution failed")

	// Opaque producer payloads: neither their selector nor their arguments are EVM policy.
	for _, tc := range []struct {
		name                      string
		data                      []byte
		fromCollector             bool
		floorGas                  uint64
		exhaustAfterRefundRemoval bool
		hookErr                   error
	}{
		{"ABI_policy_revert_records_failed_receipt_and_refunds_unused_gas", revertData, false, 0, false, nil},
		{"post_hook_transfer_limit_applies_gas_floor", limitData, false, 120_000, false, nil},
		{"post_hook_denial_one_over_gas_limit_without_refund", revertData, false, 0, true, nil},
		{"global_collector_policy_denial_applies_gas_floor", revertData, true, 100_000, false, nil},
		{"global_collector_transfer_limit_charges_work_above_floor", limitData, true, 40_000, false, nil},
		{"plain_Go_error_rejects_delivery_and_charges_full_gas", nil, false, 0, false, plainError},
		{"joined_OOG_preserves_Go_error", nil, false, 0, false, errors.Join(sdkerrors.ErrOutOfGas, plainError)},
		{"ABI_rejection_with_OOG_cause", revertData, false, 0, false, rpctypes.NewTxRejectError(sdkerrors.ErrOutOfGas, revertData)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, err := crypto.GenerateKey()
			require.NoError(t, err)
			payer := crypto.PubkeyToAddress(key.PublicKey)
			target := common.HexToAddress("0x1234")
			hookRecipient := sdk.AccAddress(common.HexToAddress("0x2345").Bytes())
			evmGenesis := vmtypes.DefaultGenesisState()
			evmGenesis.Params.EvmDenom = constants.ExampleAttoDenom
			evmGenesis.Params.ExtendedDenomOptions = &vmtypes.ExtendedDenomOptions{ExtendedDenom: constants.ExampleAttoDenom}
			evmGenesis.Preinstalls = []vmtypes.Preinstall{
				// Leave slot 0 set for the hook; set and clear slot 1 to earn an EVM refund.
				{Name: "delivery fixture", Address: target.Hex(), Code: "0x60016000556001600155600060015560006000a000"},
			}
			feeGenesis := feemarkettypes.DefaultGenesisState()
			feeGenesis.Params.MinGasMultiplier = sdkmath.NewIntFromUint64(tc.floorGas).ToLegacyDec().QuoInt64(int64(gasLimit))
			var rejectionLogs bytes.Buffer
			nw := network.NewUnitTestNetwork(func(chainID string, evmChainID uint64, opts ...func(*baseapp.BaseApp)) evm.IntegrationNetworkApp {
				if tc.data == nil {
					logger := log.NewLogger(&rejectionLogs, log.OutputJSONOption(), log.FilterOption(func(module, level string) bool {
						return module != vmtypes.ModuleName || level != "error"
					}))
					return createEvmdWithLogger(logger, chainID, evmChainID, opts...)
				}
				return CreateEvmd(chainID, evmChainID, opts...)
			}, network.WithPreFundedAccounts(sdk.AccAddress(payer.Bytes())), network.WithCustomGenesis(network.CustomGenesisState{
				vmtypes.ModuleName: evmGenesis, feemarkettypes.ModuleName: feeGenesis,
			}))
			keeper, bank := nw.App.GetEVMKeeper(), nw.App.GetBankKeeper()

			denom := nw.GetBaseDenom()
			payerBefore := bank.GetBalance(nw.GetContext(), payer.Bytes(), denom).Amount
			upfrontFee := sdkmath.NewIntFromUint64(gasLimit).MulRaw(gasPrice)
			var hookStatus uint64
			var hookLogs int
			var hookStorage common.Hash
			var hookPayer, hookTarget sdkmath.Int
			var hookWriteErr error
			var hookGas uint64
			cause := tc.hookErr
			if cause == nil {
				cause = fmt.Errorf("policy evaluation: %w", vmtypes.NewRevertData(tc.data))
			}
			var collectorSawLog bool
			var reporter *meteredTrace
			var tracerGas uint64
			if tc.fromCollector {
				tracerGas = 5_000
				keeper.SetGlobalTracerFactories(func(ctx sdk.Context, execution vmtracer.ExecutionInfo) (sdk.Context, vmtracer.GlobalTracer) {
					ctx, tracer := vmglobal.TxTraceFactory(ctx, execution)
					collector := tracer.(vmglobal.Collector)
					_, err := collector.Observe(func(observation vmtracer.Observation) error {
						if observation.Kind == vmtracer.Log && observation.Log.Address == target {
							collectorSawLog = true
							return cause
						}
						return nil
					})
					collector.LatchError(err)
					reporter = &meteredTrace{finalizingTrace: &finalizingTrace{Collector: collector}, pending: tracerGas}
					return ctx, reporter
				})
			}
			keeper.SetHooks(deliveryPostHook(func(ctx sdk.Context, receipt *ethtypes.Receipt) error {
				if reporter != nil {
					ctx.GasMeter().ConsumeGas(reporter.pending, "legacy observer settlement")
				}
				hookStatus, hookLogs = receipt.Status, len(receipt.Logs)
				hookStorage = keeper.GetState(ctx, target, common.Hash{})
				hookPayer = bank.GetBalance(ctx, payer.Bytes(), denom).Amount
				hookTarget = bank.GetBalance(ctx, target.Bytes(), denom).Amount
				if !tc.fromCollector {
					coins := sdk.NewCoins(sdk.NewInt64Coin(denom, 7))
					hookWriteErr = bank.SendCoins(ctx, target.Bytes(), hookRecipient, coins)
					if hookWriteErr != nil {
						return hookWriteErr
					}
				}
				ctx.GasMeter().ConsumeGas(7_000, "post-hook policy work")
				if tc.exhaustAfterRefundRemoval {
					ctx.GasMeter().ConsumeGas(gasLimit-evmGas+1-ctx.GasMeter().GasConsumed(), "post-hook policy work")
				}
				hookGas = ctx.GasMeter().GasConsumed()
				if tc.fromCollector {
					return nil
				}
				return cause
			}))

			signer := ethtypes.LatestSignerForChainID(nw.GetEIP155ChainID())
			tx, err := ethtypes.SignNewTx(key, signer, &ethtypes.LegacyTx{
				To: &target, Gas: gasLimit, GasPrice: big.NewInt(gasPrice), Value: big.NewInt(txValue),
			})
			require.NoError(t, err)
			var msg vmtypes.MsgEthereumTx
			require.NoError(t, msg.FromSignedEthereumTx(tx, signer))
			encoding := nw.GetEncodingConfig()
			wrapped, err := msg.BuildTx(encoding.TxConfig.NewTxBuilder(), denom)
			require.NoError(t, err)
			txBytes, err := encoding.TxConfig.TxEncoder()(wrapped)
			require.NoError(t, err)

			finalized, err := nw.NextBlockWithTxs(txBytes)
			require.NoError(t, err)
			require.Len(t, finalized.TxResults, 1)
			result := finalized.TxResults[0]
			require.Equal(t, int64(gasLimit), result.GasWanted)
			require.NoError(t, hookWriteErr)
			require.GreaterOrEqual(t, hookGas, uint64(7_000), "the post-hook must account for its policy work")
			if tc.fromCollector {
				require.Equal(t, 1, reporter.drains)
				require.Zero(t, reporter.pending)
				require.True(t, collectorSawLog, "observer must reject after the EVM executed SSTORE and LOG0")
				require.Equal(t, ethtypes.ReceiptStatusFailed, hookStatus)
				require.Zero(t, hookLogs)
				require.Equal(t, common.Hash{}, hookStorage)
				require.Equal(t, payerBefore.Sub(upfrontFee), hookPayer)
				require.True(t, hookTarget.IsZero())
			} else {
				require.Equal(t, ethtypes.ReceiptStatusSuccessful, hookStatus)
				require.Equal(t, 1, hookLogs)
				require.Equal(t, common.HexToHash("0x1"), hookStorage)
				require.Equal(t, payerBefore.Sub(upfrontFee).SubRaw(txValue), hookPayer)
				require.Equal(t, sdkmath.NewInt(txValue), hookTarget)
			}

			height := nw.App.LastBlockHeight()
			committed, err := nw.App.GetBaseApp().CreateQueryContext(height, false)
			require.NoError(t, err)
			require.Equal(t, common.Hash{}, keeper.GetState(committed, target, common.Hash{}))
			require.True(t, bank.GetBalance(committed, target.Bytes(), denom).IsZero(), "EVM value transfer must roll back")
			require.True(t, bank.GetBalance(committed, hookRecipient, denom).IsZero(), "hook bank send must roll back")
			require.Equal(t, uint64(1), nw.App.GetAccountKeeper().GetAccount(committed, payer.Bytes()).GetSequence())

			b := deliveryBackend(t, nw, txBytes, finalized, tc.data != nil)

			chargedGas := gasLimit
			if tc.data != nil {
				require.Equal(t, abci.CodeTypeOK, result.Code, result.Log)
				responses, err := vmtypes.DecodeTxResponses(result.Data)
				require.NoError(t, err)
				require.Len(t, responses, 1)
				if tc.exhaustAfterRefundRemoval {
					require.Equal(t, gasLimit+1, evmGas+hookGas)
					require.Equal(t, vm.ErrOutOfGas.Error(), responses[0].VmError)
					require.Empty(t, responses[0].Ret)
				} else {
					require.Equal(t, vm.ErrExecutionReverted.Error(), responses[0].VmError)
					require.Equal(t, tc.data, responses[0].Ret)
					chargedGas = max(evmGas+tracerGas+hookGas, tc.floorGas)
					require.Less(t, chargedGas, gasLimit)
				}
				require.Empty(t, responses[0].Logs)
				require.Equal(t, chargedGas, responses[0].GasUsed)

				receipt, err := b.GetTransactionReceipt(t.Context(), tx.Hash())
				require.NoError(t, err)
				require.Equal(t, tx.Hash(), receipt["transactionHash"])
				require.Equal(t, hexutil.Uint(ethtypes.ReceiptStatusFailed), receipt["status"])
				require.Equal(t, hexutil.Uint64(chargedGas), receipt["gasUsed"])
				require.Equal(t, hexutil.Uint64(chargedGas), receipt["cumulativeGasUsed"])
				require.Empty(t, receipt["logs"])
				require.Equal(t, ethtypes.Bloom{}, receipt["logsBloom"])
			} else {
				require.Equal(t, uint32(1), result.Code, result.Log)
				require.Equal(t, "undefined", result.Codespace)
				require.Contains(t, result.Log, plainError.Error())
				require.Empty(t, result.Data)
				var loggedGas *int64
				for line := range bytes.Lines(rejectionLogs.Bytes()) {
					var event struct {
						Hash       string `json:"tx_hash"`
						ChargedGas *int64 `json:"charged_gas_used"`
					}
					require.NoError(t, json.Unmarshal(line, &event))
					if event.Hash == tx.Hash().Hex() && event.ChargedGas != nil {
						loggedGas = event.ChargedGas
					}
				}
				require.NotNil(t, loggedGas)
				require.Equal(t, result.GasUsed, *loggedGas)
				entry, err := b.Indexer.GetByTxHash(tx.Hash())
				require.ErrorContains(t, err, "tx not found")
				require.Nil(t, entry)
				receipt, err := b.GetTransactionReceipt(t.Context(), tx.Hash())
				require.NoError(t, err)
				require.Nil(t, receipt)
			}
			require.EqualValues(t, chargedGas, result.GasUsed)
			refund := sdkmath.NewIntFromUint64(gasLimit - chargedGas).MulRaw(gasPrice)
			wantFee := upfrontFee.Sub(refund)
			payerAfter := bank.GetBalance(committed, payer.Bytes(), denom).Amount
			collector := nw.App.GetAccountKeeper().GetModuleAddress(authtypes.FeeCollectorName)
			require.Equal(t, wantFee, payerBefore.Sub(payerAfter), "actual fee debited from payer")
			actualRefund := payerAfter.Sub(payerBefore.Sub(upfrontFee))
			require.Truef(t, refund.Equal(actualRefund), "payer refund: got %s, want %s", actualRefund, refund)
			require.Equal(t, wantFee, bank.GetBalance(committed, collector, denom).Amount)
		})
	}
}
