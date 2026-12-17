package backend

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/ethereum/go-ethereum/common"

	abci "github.com/cometbft/cometbft/abci/types"
	cmtrpc "github.com/cometbft/cometbft/rpc/core/types"
	cmtstate "github.com/cometbft/cometbft/state"
	cmttypes "github.com/cometbft/cometbft/types"

	rpctypes "github.com/cosmos/evm/rpc/types"
	vmkeeper "github.com/cosmos/evm/x/vm/keeper"
	evmtypes "github.com/cosmos/evm/x/vm/types"
)

// ReplayApp is implemented by apps embedding a BaseApp with historical delivery support.
type ReplayApp interface {
	ReplayBlockPrefix(context.Context, *abci.RequestFinalizeBlock, int, func(context.Context) context.Context) ([]*abci.ExecTxResult, error)
	GetEVMKeeper() *vmkeeper.Keeper
}

// finalizeRequest reconstructs the consensus inputs, including voting power
// (which is not present in the commit signatures).
func (b *Backend) finalizeRequest(ctx context.Context, block *cmttypes.Block, blockHash []byte) (*abci.RequestFinalizeBlock, error) {
	if block.Height <= 1 || block.LastCommit == nil || len(block.LastCommit.Signatures) == 0 {
		return nil, fmt.Errorf("cannot replay block %d without a parent commit: tracing the initial block is unsupported", block.Height)
	}
	parent := block.Height - 1
	count := len(block.LastCommit.Signatures)
	validators := make([]*cmttypes.Validator, 0, count)
	perPage := 100
	for page := 1; len(validators) < count; page++ {
		res, err := b.RPCClient.Validators(ctx, &parent, &page, &perPage)
		if err != nil {
			return nil, err
		}
		if res == nil || res.BlockHeight != parent || res.Total != count || len(res.Validators) == 0 || len(validators)+len(res.Validators) > count {
			return nil, fmt.Errorf("incomplete validator set at height %d", parent)
		}
		for _, v := range res.Validators {
			if v == nil || v.PubKey == nil {
				return nil, fmt.Errorf("missing validator at height %d", parent)
			}
		}
		validators = append(validators, res.Validators...)
	}
	return &abci.RequestFinalizeBlock{
		Height: block.Height, Time: block.Time, Hash: blockHash,
		Txs: block.Txs.ToSliceOfBytes(), NextValidatorsHash: block.NextValidatorsHash,
		ProposerAddress: block.ProposerAddress, Misbehavior: block.Evidence.Evidence.ToABCI(),
		// Comet only checks equality with initialHeight. A signed parent
		// commit excludes the initial block even when the chain starts above 1.
		DecidedLastCommit: cmtstate.BuildLastCommitInfo(block, &cmttypes.ValidatorSet{Validators: validators}, 1),
	}, nil
}

func (b *Backend) traceDelivery(ctx context.Context, cometBlock *cmtrpc.ResultBlock, last int, hash *common.Hash, config *rpctypes.TraceConfig) ([]*evmtypes.TxTraceResult, error) {
	block := cometBlock.Block
	cfg := b.convertConfig(config)
	if cfg.Limit < 0 {
		return nil, fmt.Errorf("negative trace output limit %d", cfg.Limit)
	}
	if _, err := vmkeeper.ParseTraceTimeout(cfg.Timeout); err != nil {
		return nil, err
	}
	if cfg.TracerJsonConfig != "" && !json.Valid([]byte(cfg.TracerJsonConfig)) {
		return nil, fmt.Errorf("invalid tracer config JSON")
	}
	if err := vmkeeper.ValidateNativeTracerConfig(cfg.Tracer, json.RawMessage(cfg.TracerJsonConfig)); err != nil {
		return nil, fmt.Errorf("invalid %s config: %w", cfg.Tracer, err)
	}
	history, err := b.CometBlockResultByNumber(ctx, &block.Height)
	if err != nil {
		return nil, err
	}
	if history == nil || history.Height != block.Height || len(history.TxsResults) != len(block.Txs) {
		return nil, fmt.Errorf("missing transaction results for block %d", block.Height)
	}
	targets := make(map[int]vmkeeper.DeliveryTraceTarget)
	lastTarget := -1
	var ethIndex, logIndex uint
	decode := b.ClientCtx.TxConfig.TxDecoder()
	for i, recorded := range history.TxsResults[:last+1] {
		if recorded == nil {
			return nil, fmt.Errorf("missing transaction result at index %d in block %d", i, block.Height)
		}
		if !evmtypes.TxSucessOrExpectedFailure(recorded) {
			continue
		}
		tx, err := decode(block.Txs[i])
		if err != nil {
			return nil, fmt.Errorf("failed to decode transaction %d in block %d: %w", i, block.Height, err)
		}
		for _, msg := range tx.GetMsgs() {
			if eth, ok := msg.(*evmtypes.MsgEthereumTx); ok {
				if hash == nil || i == last {
					targets[i] = vmkeeper.DeliveryTraceTarget{Hash: eth.Hash(), EthIndex: ethIndex, LogOffset: logIndex}
					lastTarget = i
				}
				ethIndex++
				if recorded.Code == 0 && i < last {
					response, err := evmtypes.DecodeTxResponse(recorded.Data)
					if err != nil {
						return nil, fmt.Errorf("decode logs at transaction %d: %w", i, err)
					}
					logIndex += uint(len(response.Logs))
				}
			}
		}
	}
	if hash != nil {
		if actual, ok := targets[last]; !ok || actual.Hash != *hash {
			return nil, fmt.Errorf("transaction %s not included at index %d", hash.Hex(), last)
		}
	}
	out := make([]*evmtypes.TxTraceResult, 0, len(targets))
	if len(targets) == 0 {
		return out, nil
	}
	req, err := b.finalizeRequest(ctx, block, cometBlock.BlockID.Hash)
	if err != nil {
		return nil, err
	}
	observer := b.ReplayApp.GetEVMKeeper().NewDeliveryTrace(cfg, targets)
	defer observer.Close()
	// Transactions after the last selected EVM message cannot affect its trace.
	results, err := b.ReplayApp.ReplayBlockPrefix(vmkeeper.WithDeliveryTrace(ctx, observer), req, lastTarget, nil)
	if err != nil {
		return nil, err
	}
	if len(results) != lastTarget+1 {
		return nil, fmt.Errorf("incomplete replay of block %d", block.Height)
	}
	for i, got := range results {
		want := history.TxsResults[i]
		if err := compareDeliveryResult(got, want); err != nil {
			return nil, fmt.Errorf("delivery replay differs from block %d at transaction %d: %w", block.Height, i, err)
		}
		if _, ok := targets[i]; ok {
			if got.Code != 0 {
				out = append(out, &evmtypes.TxTraceResult{Error: fmt.Sprintf("delivery failed: %s", got.Log)})
			} else {
				out = append(out, observer.Result(i))
			}
		}
	}
	return out, nil
}

func compareDeliveryResult(got, want *abci.ExecTxResult) error {
	switch {
	case got == nil:
		return fmt.Errorf("missing replay result")
	case got.Code != want.Code || got.Codespace != want.Codespace:
		return fmt.Errorf("codespace/code: got %q/%d, want %q/%d", got.Codespace, got.Code, want.Codespace, want.Code)
	case got.GasUsed != want.GasUsed || got.GasWanted != want.GasWanted:
		return fmt.Errorf("gas used/wanted: got %d/%d, want %d/%d", got.GasUsed, got.GasWanted, want.GasUsed, want.GasWanted)
	case !bytes.Equal(got.Data, want.Data):
		return fmt.Errorf("data: got %d bytes (sha256 %x), want %d bytes (sha256 %x)",
			len(got.Data), sha256.Sum256(got.Data), len(want.Data), sha256.Sum256(want.Data))
	default:
		return nil
	}
}
