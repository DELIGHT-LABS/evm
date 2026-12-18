package vm

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/holiman/uint256"

	"github.com/cosmos/evm/x/vm/statedb"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	vmglobaltracer "github.com/cosmos/evm/x/vm/tracer/global"
)

func (s *KeeperTestSuite) TestIncrementalFlushNativeWritesAndRetry() {
	for _, journal := range []bool{false, true} {
		s.Run(fmt.Sprintf("journal=%t", journal), func() {
			s.SetupTest()
			ctx, k := s.Network.GetContext(), s.Network.App.GetEVMKeeper()
			addr, slot := s.Keyring.GetAddr(0), common.Hash{1}
			evmValue, nativeValue := common.Hash{2}, common.Hash{3}
			before := k.GetState(ctx, addr, slot)
			initialBalance := k.GetBalance(ctx, addr)
			wantBalance := new(uint256.Int).Add(initialBalance, uint256.NewInt(1))
			if journal {
				manager := vmtracer.New(nil)
				manager.InstallGlobal(nestedFlushBudgetTracer{vmglobaltracer.NewCollector()})
				ctx = vmtracer.WithManager(ctx, manager)
			}
			db := statedb.New(ctx, k, statedb.NewEmptyTxConfig())
			cache, err := db.GetCacheContext()
			s.Require().NoError(err)
			flush := func() {
				s.Require().NoError(db.AddPrecompileFn(db.MultiStoreSnapshot()))
				s.Require().NoError(db.FlushToCacheCtx())
			}
			db.SetState(addr, slot, evmValue)
			db.SetBalance(addr, wantBalance, tracing.BalanceChangeUnspecified)
			outer := db.Snapshot()
			flush()
			s.Require().Equal(evmValue, k.GetState(cache, addr, slot))
			s.Require().Equal(wantBalance, k.GetBalance(cache, addr))

			// A native write and a published child write can override the cache
			// while the EVM journal retains its own desired values.
			k.SetState(cache, addr, slot, nativeValue.Bytes())
			child, publish := statedb.BranchContext(cache)
			balance := new(uint256.Int).Add(wantBalance, uint256.NewInt(5))
			s.Require().NoError(k.SetBalance(child, addr, balance))
			publish()
			s.Require().Equal(nativeValue, k.GetState(cache, addr, slot))
			s.Require().Equal(balance, k.GetBalance(cache, addr))
			flush()
			s.Require().Equal(evmValue, k.GetState(cache, addr, slot))
			s.Require().Equal(wantBalance, k.GetBalance(cache, addr))

			db.RevertToSnapshot(outer)
			s.Require().Equal(before, k.GetState(cache, addr, slot))
			s.Require().Equal(initialBalance, k.GetBalance(cache, addr))
			s.Require().Equal(evmValue, db.GetState(addr, slot))
			flush()
			s.Require().Equal(evmValue, k.GetState(cache, addr, slot))
			s.Require().Equal(wantBalance, k.GetBalance(cache, addr))
			s.Require().Equal(before, k.GetState(ctx, addr, slot))
			s.Require().NoError(db.Commit())
			s.Require().Equal(evmValue, k.GetState(ctx, addr, slot))
			s.Require().Equal(wantBalance, k.GetBalance(ctx, addr))
		})
	}
}
