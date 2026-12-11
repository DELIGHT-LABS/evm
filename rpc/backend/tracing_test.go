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
)

func TestTraceBlockRejectsUnavailableTransactionResults(t *testing.T) {
	unavailable := errors.New("block results unavailable")
	for _, tc := range []struct {
		name        string
		results     *rpc.ResultBlockResults
		upstreamErr error
	}{
		{name: "fetch error", upstreamErr: unavailable},
		{name: "nil block results"},
		{name: "wrong number of results", results: &rpc.ResultBlockResults{TxsResults: []*abci.ExecTxResult{{}}}},
		{name: "nil transaction result", results: &rpc.ResultBlockResults{TxsResults: []*abci.ExecTxResult{nil, {}}}},
		{name: "undecodable included transaction", results: &rpc.ResultBlockResults{TxsResults: []*abci.ExecTxResult{{}, {}}}},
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
				require.Error(t, err)
				if tc.upstreamErr != nil {
					require.ErrorIs(t, err, tc.upstreamErr)
				}
				require.Nil(t, trace)
			})
		})
	}
}
