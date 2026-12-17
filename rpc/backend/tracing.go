package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"math"

	"github.com/ethereum/go-ethereum/common"
	"github.com/pkg/errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	tmrpctypes "github.com/cometbft/cometbft/rpc/core/types"

	rpctypes "github.com/cosmos/evm/rpc/types"
	evmtrace "github.com/cosmos/evm/trace"
	evmtypes "github.com/cosmos/evm/x/vm/types"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// TraceTransaction returns the tracer's JSON as json.RawMessage. Go callers
// expecting a decoded object must unmarshal it; the JSON-RPC representation is unchanged.
func (b *Backend) TraceTransaction(ctx context.Context, hash common.Hash, config *rpctypes.TraceConfig) (result interface{}, err error) {
	ctx, span := tracer.Start(ctx, "TraceTransaction", trace.WithAttributes(attribute.String("hash", hash.Hex())))
	defer func() { evmtrace.EndSpanErr(span, err) }()

	// Get transaction by hash
	transaction, err := b.GetTxByEthHash(ctx, hash)
	if err != nil {
		b.Logger.Debug("tx not found", "hash", hash)
		return nil, err
	}

	// check if block number is 0
	if transaction.Height == 0 {
		return nil, errors.New("genesis is not traceable")
	}

	blk, err := b.CometBlockByNumber(ctx, rpctypes.BlockNumber(transaction.Height))
	if err != nil {
		b.Logger.Debug("block not found", "height", transaction.Height)
		return nil, err
	}
	if blk == nil {
		return nil, fmt.Errorf("block not found at height %d", transaction.Height)
	}

	// check tx index is not out of bound
	if len(blk.Block.Txs) > math.MaxUint32 {
		return nil, fmt.Errorf("tx count %d is overfloing", len(blk.Block.Txs))
	}
	txsLen := uint32(len(blk.Block.Txs)) // #nosec G115 -- checked for int overflow already
	if txsLen <= transaction.TxIndex {
		b.Logger.Debug("tx index out of bounds", "index", transaction.TxIndex, "hash", hash.String(), "height", blk.Block.Height)
		return nil, fmt.Errorf("transaction not included in block %v", blk.Block.Height)
	}
	results, err := b.traceDelivery(ctx, blk, int(transaction.TxIndex), &hash, config)
	if err != nil {
		return nil, err
	}
	if results[0].Error != "" {
		return nil, errors.New(results[0].Error)
	}
	return results[0].Result, nil
}

func (b *Backend) convertConfig(config *rpctypes.TraceConfig) *evmtypes.TraceConfig {
	if config == nil {
		return &evmtypes.TraceConfig{}
	}
	cfg := config.TraceConfig
	cfg.TracerJsonConfig = string(config.TracerConfig)
	return &cfg
}

// TraceBlock configures a new tracer according to the provided configuration, and
// executes all the transactions contained within. The return value will be one item
// per transaction, dependent on the requested tracer.
func (b *Backend) TraceBlock(ctx context.Context, height rpctypes.BlockNumber,
	config *rpctypes.TraceConfig,
	block *tmrpctypes.ResultBlock,
) (result []*evmtypes.TxTraceResult, err error) {
	ctx, span := tracer.Start(ctx, "TraceBlock", trace.WithAttributes(attribute.Int64("height", height.Int64()), attribute.String("blockHash", common.BytesToHash(block.BlockID.Hash).Hex())))
	defer func() { evmtrace.EndSpanErr(span, err) }()

	txs := block.Block.Txs
	txsLength := len(txs)

	if txsLength == 0 {
		// If there are no transactions return empty array
		return []*evmtypes.TxTraceResult{}, nil
	}
	return b.traceDelivery(ctx, block, txsLength-1, nil, config)
}

// TraceCall executes a call with the given arguments and returns the structured logs
// created during the execution of EVM. It returns them as a JSON object.
func (b *Backend) TraceCall(
	ctx context.Context,
	args evmtypes.TransactionArgs,
	blockNrOrHash rpctypes.BlockNumberOrHash,
	config *rpctypes.TraceCallConfig,
) (result interface{}, err error) {
	var toAddr string
	if args.To != nil {
		toAddr = args.To.Hex()
	}
	ctx, span := tracer.Start(ctx, "TraceCall", trace.WithAttributes(attribute.String("from", args.GetFrom().Hex()), attribute.String("to", toAddr), attribute.String("blockNrOrHash", unwrapBlockNOrHash(blockNrOrHash))))
	defer func() { evmtrace.EndSpanErr(span, err) }()

	// Marshal tx args
	bz, err := json.Marshal(&args)
	if err != nil {
		return nil, err
	}

	// Get block number from blockNrOrHash
	blockNr, err := b.BlockNumberFromComet(ctx, blockNrOrHash)
	if err != nil {
		return nil, err
	}

	// Get the block to get necessary context
	header, err := b.CometHeaderByNumber(ctx, blockNr)
	if err != nil {
		b.Logger.Debug("block not found", "number", blockNr)
		return nil, err
	}

	traceCallRequest := evmtypes.QueryTraceCallRequest{
		Args:            bz,
		GasCap:          b.RPCGasCap(),
		ProposerAddress: sdk.ConsAddress(header.Header.ProposerAddress),
		BlockNumber:     header.Header.Height,
		BlockHash:       common.Bytes2Hex(header.Header.Hash()),
		BlockTime:       header.Header.Time,
		ChainId:         b.EvmChainID.Int64(),
	}

	if config != nil {
		traceCallRequest.TraceConfig = b.convertConfig(&config.TraceConfig)
		traceCallRequest.Overrides = config.StateOverrides
	}

	// get the context of provided block
	contextHeight := header.Header.Height
	if contextHeight < 1 {
		// In Ethereum, the genesis block height is 0, but in CometBFT, the genesis block height is 1.
		// So here we set the minimum requested height to 1.
		contextHeight = 1
	}

	// Use the block height as context for the query
	ctxWithHeight := rpctypes.WithQueryErrorCapture(rpctypes.ContextWithHeight(ctx, contextHeight))
	traceResult, err := b.QueryClient.TraceCall(ctxWithHeight, &traceCallRequest)
	if err != nil {
		return nil, resolveTxRejectError(rpctypes.FromQueryError(ctxWithHeight, err))
	}

	// Response format is unknown due to custom tracer config param
	// More information can be found here https://geth.ethereum.org/docs/dapp/tracing-filtered
	var decodedResult interface{}
	err = json.Unmarshal(traceResult.Data, &decodedResult)
	if err != nil {
		return nil, err
	}

	return decodedResult, nil
}
