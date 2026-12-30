package statedb

import (
	"fmt"

	"github.com/cosmos/evm/x/vm/store/snapshotmulti"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	"github.com/cosmos/evm/x/vm/types"
)

// A chain's execution journal may supply a resolver for authenticated bundles.
// The application owns EntryPoint authentication, operation indices and hook
// identity. The EVM never infers a new budget from an address or selector.
type userOpBudgetProvider interface {
	UserOpPrecompileBudget() func() (index uint64, sessionHook, ok bool)
}

type precompileCallScopeKey struct{}

// Nested StateDBs share the top-level resolver and counts, including when a
// nested execution detaches its own tracer. Reverts never refund call quotas.
// An isolated scope (used by discard-only branches) enforces MaxPrecompileCalls
// independently without binding to any enclosing tracer's UserOp budget.
type precompileCallScope struct {
	calls          uint64
	manager        *vmtracer.Manager
	resolve        func() (index uint64, sessionHook, ok bool)
	ops            map[uint64]*userOpCalls
	journalEnabled bool
	isolated       bool
}

type userOpCalls struct {
	calls uint64
	hooks uint64
}

// Only the trusted EntryPoint's session open and close get reserved slots.
const maxSessionHooks = 2

func (s *StateDB) initPrecompileBudget() {
	store, ok := s.snapshotter.(*snapshotmulti.Store)
	if !ok || s.ctx.Context() == nil {
		return
	}
	scope := s.precompileScope
	if scope == nil || scope.isolated {
		return
	}
	if s.nestedPrecompile {
		if scope.journalEnabled {
			store.EnableJournal()
		}
		return
	}
	manager, ok := vmtracer.FromContext(s.ctx)
	if !ok {
		return
	}
	if scope.manager != manager {
		// The UserOp indices and resolver belong to this execution. The unscoped
		// call count and native snapshots belong to the StateDB across executions.
		scope.manager = manager
		scope.resolve = nil
		scope.ops = nil
	}
	if scope.resolve != nil {
		return
	}
	if provider, ok := manager.Journal().(userOpBudgetProvider); ok {
		if resolve := provider.UserOpPrecompileBudget(); resolve != nil && (scope.journalEnabled || store.EnableJournal()) {
			scope.journalEnabled = true
			scope.resolve = resolve
		}
	}
}

func (s *StateDB) chargePrecompileCall() error {
	if s.precompileScope == nil {
		s.precompileScope = new(precompileCallScope)
	}
	scope := s.precompileScope
	count := &scope.calls
	if scope.resolve != nil {
		if index, hook, ok := scope.resolve(); ok {
			if scope.ops == nil {
				scope.ops = make(map[uint64]*userOpCalls)
			}
			op := scope.ops[index]
			if op == nil {
				op = new(userOpCalls)
				scope.ops[index] = op
			}
			// A native child can inherit the outer hook's active frame, but
			// cannot spend another reservation on behalf of the EntryPoint.
			if hook && !s.nestedPrecompile {
				if op.hooks >= maxSessionHooks {
					return fmt.Errorf("max UserOp session hooks (%d) reached", maxSessionHooks)
				}
				op.hooks++
				return nil
			}
			count = &op.calls
		}
	}
	if *count >= types.MaxPrecompileCalls {
		return fmt.Errorf("max calls to precompiles (%d) reached", types.MaxPrecompileCalls)
	}
	*count++
	return nil
}
