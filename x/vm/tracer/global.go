package tracer

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

type ExecutionMode uint8

const (
	ModeDeliver ExecutionMode = iota
	ModeCall
	ModeEstimateGas
	ModeTraceCall
	ModeInternal
	ModeView
)

// ExecutionInfo identifies one top-level EVM execution.
type ExecutionInfo struct {
	Mode            ExecutionMode
	PreExecutionGas uint64
	// PostTxHooks indicates candidate hook settlement, including simulations.
	PostTxHooks bool
	Message     core.Message
	TxHash      common.Hash
	TxIndex     uint64
	Commit      bool
}

// GlobalTracer observes a root execution and transfers independently metered
// work to the EVM. TakeExecutionGas returns and clears any pending charge.
type GlobalTracer interface {
	Tracer
	TakeExecutionGas() uint64
}

type hooksTracer struct{ hooks *tracing.Hooks }

// FromHooks adapts geth hooks for observation without charging execution gas.
func FromHooks(hooks *tracing.Hooks) GlobalTracer { return hooksTracer{hooks} }

func (t hooksTracer) Hooks() *tracing.Hooks  { return t.hooks }
func (hooksTracer) TakeExecutionGas() uint64 { return 0 }

// GlobalFactory creates a tracer for one EVM execution. Applications can return
// a derived context to expose per-execution tracer state to their post-tx hooks.
// In simulations, factories run before state overrides are fully applied.
// Observe execution state in OnTxStart or later callbacks.
type GlobalFactory func(ctx sdk.Context, execution ExecutionInfo) (sdk.Context, GlobalTracer)

// InstallGlobal installs a tracer that observes the whole EVM execution.
// Global tracers normally live until the Manager is discarded.
func (m *Manager) InstallGlobal(tracer GlobalTracer) func() {
	if m == nil || tracer == nil {
		return func() {}
	}
	return m.install(tracer, nil)
}

// CollectExecutionGas drains every global tracer even when their sum exceeds budget.
func (m *Manager) CollectExecutionGas(budget uint64) (used uint64, exceeded bool) {
	if m == nil {
		return 0, false
	}
	for i := range m.globals {
		gas := m.globals[i].global.TakeExecutionGas()
		if gas > budget-used {
			used, exceeded = budget, true
		} else {
			used += gas
		}
	}
	return used, exceeded
}
