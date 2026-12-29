package statedb

import (
	"fmt"
	"slices"

	"github.com/cosmos/evm/x/vm/types"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// BeginNativeAction checkpoints the root cache before native code can open SDK
// child caches. A rejected call must not create a snapshot layer.
func (s *StateDB) BeginNativeAction() (sdk.Context, error) {
	if err := s.checkPrecompileCallLimit(); err != nil {
		return sdk.Context{}, err
	}
	ctx, err := s.GetCacheContext()
	if err != nil {
		return sdk.Context{}, err
	}
	if err := s.reservePrecompileCall(); err != nil {
		return sdk.Context{}, err
	}
	s.appendPrecompileCheckpoint(s.MultiStoreSnapshot())
	return ctx, nil
}

func (s *StateDB) checkPrecompileCallLimit() error {
	if s.precompileScope.calls != nil && *s.precompileScope.calls >= types.MaxPrecompileCalls {
		return fmt.Errorf("max calls to precompiles (%d) reached", types.MaxPrecompileCalls)
	}
	return nil
}

func (s *StateDB) reservePrecompileCall() error {
	if err := s.checkPrecompileCallLimit(); err != nil {
		return err
	}
	if s.precompileScope.calls == nil {
		s.precompileScope.calls = new(uint64)
	}
	*s.precompileScope.calls++
	return nil
}

func (s *StateDB) appendPrecompileCheckpoint(snapshot int) {
	events := s.cacheCtx.EventManager()
	s.journal.append(precompileCallChange{
		store:                   s.snapshotter,
		snapshot:                snapshot,
		events:                  events,
		prevEvents:              cloneEvents(events.Events()),
		prevProcessedEventCount: s.processedEventsCount,
	})
}

func cloneEvents(events sdk.Events) sdk.Events {
	if len(events) == 0 {
		return nil
	}
	cloned := make(sdk.Events, len(events))
	for i, ev := range events {
		ev.Attributes = slices.Clone(ev.Attributes)
		cloned[i] = ev
	}
	return cloned
}
