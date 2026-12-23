package statedb

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"

	"github.com/cosmos/evm/x/vm/store/overrides"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
)

// AttachTracerManager makes manager available to precompiles without replacing
// other execution-scoped values in the StateDB contexts. If the cache context
// has already been created, it is updated as well.
func (s *StateDB) AttachTracerManager(manager *vmtracer.Manager) {
	if manager == nil {
		return
	}
	s.ctx = vmtracer.WithManager(s.ctx, manager)
	if s.writeCache != nil {
		s.cacheCtx = vmtracer.WithManager(s.cacheCtx, manager)
		if !s.nestedPrecompile {
			s.initPrecompileBudget()
		}
	}
}

// DetachTracerManager ends execution observations before trace-only settlement.
func (s *StateDB) DetachTracerManager() {
	s.ctx = vmtracer.WithoutManager(s.ctx)
	if s.writeCache != nil {
		s.cacheCtx = vmtracer.WithoutManager(s.cacheCtx)
	}
	if !s.nestedPrecompile && s.precompileScope != nil {
		s.precompileScope.resolve = nil
	}
}

// PrepareTraceResult reads surviving native writes without publishing the cache.
// Only fields explicitly written by the journal take precedence over the cache.
func (s *StateDB) PrepareTraceResult() {
	if s.writeCache == nil {
		return
	}
	s.ctx = s.ctx.WithMultiStore(s.cacheCtx.MultiStore())
	writes := s.journal.accountWrites()
	for addr, obj := range s.stateObjects {
		if s.journal.dirties[addr] == 0 && obj.overrideStorage == nil {
			delete(s.stateObjects, addr)
			continue
		}
		clear(obj.originStorage)
		if obj.selfDestructed {
			continue
		}
		account := s.keeper.GetAccount(s.ctx, addr)
		if account == nil {
			continue
		}
		fields := writes[addr]
		if fields&overrides.TrackBalance == 0 {
			obj.account.Balance = account.Balance
		}
		if fields&overrides.TrackNonce == 0 {
			obj.account.Nonce = account.Nonce
		}
		if fields&overrides.TrackCode == 0 {
			obj.account.CodeHash, obj.code = account.CodeHash, nil
		}
	}
}

// Rollback mutates the StateDB journal directly and does not emit fresh balance
// or log observations. Call exit observations carry the rollback decision.
func (s *StateDB) tracingHooks() *tracing.Hooks {
	if manager, ok := vmtracer.FromContext(s.ctx); ok {
		return manager.Hooks()
	}
	return nil
}

func (s *StateDB) traceBalance(addr common.Address, previous, current *big.Int, reason tracing.BalanceChangeReason) {
	if previous.Cmp(current) == 0 {
		return
	}
	if hooks := s.tracingHooks(); hooks != nil && hooks.OnBalanceChange != nil {
		hooks.OnBalanceChange(addr, previous, current, reason)
	}
}
