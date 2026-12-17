package backend

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	abci "github.com/cometbft/cometbft/abci/types"
	rpc "github.com/cometbft/cometbft/rpc/core/types"
	comet "github.com/cometbft/cometbft/types"

	"github.com/cosmos/evm/rpc/backend/mocks"
	"github.com/cosmos/evm/rpc/types"
	vmtypes "github.com/cosmos/evm/x/vm/types"
)

func TestTraceBlockRejectsInvalidConfigBeforeFetchingHistory(t *testing.T) {
	require.NoError(t, vmtypes.SetChainConfig(nil))
	t.Cleanup(vmtypes.NewEVMConfigurator().ResetTestConfig)
	block := &comet.Block{Header: comet.Header{Height: 2}, Data: comet.Data{Txs: comet.Txs{{1}}}}
	b := setupMockBackend(t)
	for _, tc := range []struct {
		tracer, timeout, config, want string
	}{
		{"callTracer", "bad", "", "timeout value"},
		{"callTracer", "0s", "", "timeout must be positive"},
		{"callTracer", "-1s", "", "timeout must be positive"},
		{"callTracer", "1s", "{", "invalid tracer config JSON"},
		{"prestateTracer", "", `{"diffMode":true,"includeEmpty":true}`, "cannot use diffMode with includeEmpty"},
		{"muxTracer", "", `{"muxTracer":{"prestateTracer":{"diffMode":true,"includeEmpty":true}}}`, "cannot use diffMode with includeEmpty"},
	} {
		cfg := &types.TraceConfig{
			TraceConfig:  vmtypes.TraceConfig{Timeout: tc.timeout, Tracer: tc.tracer},
			TracerConfig: []byte(tc.config),
		}
		result, err := b.TraceBlock(t.Context(), 2, cfg, &rpc.ResultBlock{Block: block})
		require.ErrorContains(t, err, tc.want)
		require.Nil(t, result)
	}
}

func TestReplayRequiresParentCommit(t *testing.T) {
	b := &Backend{}
	for _, block := range []*comet.Block{
		{Header: comet.Header{Height: 1}, LastCommit: &comet.Commit{}},
		{Header: comet.Header{Height: 100}, LastCommit: &comet.Commit{}},
		{Header: comet.Header{Height: 100}},
	} {
		_, err := b.finalizeRequest(t.Context(), block, nil)
		require.ErrorContains(t, err, "without a parent commit")
	}
}

func TestDeliveryResultDiagnostics(t *testing.T) {
	want := &abci.ExecTxResult{Data: []byte("expected")}
	require.ErrorContains(t, compareDeliveryResult(nil, want), "missing replay result")
	require.ErrorContains(t, compareDeliveryResult(&abci.ExecTxResult{Code: 3, Codespace: "sdk"}, want), `got "sdk"/3, want ""/0`)
	require.ErrorContains(t, compareDeliveryResult(&abci.ExecTxResult{GasUsed: 1, GasWanted: 2}, want), "got 1/2, want 0/0")

	err := compareDeliveryResult(&abci.ExecTxResult{Data: []byte("redacted")}, want)
	require.ErrorContains(t, err, "8 bytes (sha256")
	require.NotContains(t, err.Error(), "redacted")
	require.NotContains(t, err.Error(), "expected")
}

func TestTraceBlockRejectsUnavailableTransactionResults(t *testing.T) {
	unavailable := errors.New("block results unavailable")
	const missingResults = "missing transaction results for block 2"
	for _, tc := range []struct {
		name        string
		results     *rpc.ResultBlockResults
		upstreamErr error
		wantErr     string
	}{
		{name: "fetch error", upstreamErr: unavailable},
		{name: "nil block results", wantErr: missingResults},
		{
			name:    "wrong height",
			results: &rpc.ResultBlockResults{Height: 1, TxsResults: []*abci.ExecTxResult{{}, {}}},
			wantErr: missingResults,
		},
		{
			name:    "wrong number of results",
			results: &rpc.ResultBlockResults{Height: 2, TxsResults: []*abci.ExecTxResult{{}}},
			wantErr: missingResults,
		},
		{
			name:    "nil transaction result",
			results: &rpc.ResultBlockResults{Height: 2, TxsResults: []*abci.ExecTxResult{nil, {}}},
			wantErr: "missing transaction result at index 0 in block 2",
		},
		{
			name:    "undecodable included transaction",
			results: &rpc.ResultBlockResults{Height: 2, TxsResults: []*abci.ExecTxResult{{}, {}}},
			wantErr: "failed to decode transaction 0 in block 2:",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			block := &comet.Block{
				Header: comet.Header{Height: 2},
				Data:   comet.Data{Txs: comet.Txs{[]byte{1}, []byte{2}}},
			}
			b := setupMockBackend(t)
			client := b.RPCClient.(*mocks.Client)
			client.EXPECT().BlockResults(mock.Anything, &block.Height).Return(tc.results, tc.upstreamErr).Once()
			require.NotPanics(t, func() {
				trace, err := b.TraceBlock(t.Context(), types.BlockNumber(block.Height), nil, &rpc.ResultBlock{Block: block})
				if tc.upstreamErr != nil {
					require.ErrorIs(t, err, tc.upstreamErr)
				} else {
					require.ErrorContains(t, err, tc.wantErr)
				}
				require.Nil(t, trace)
			})
		})
	}
}
