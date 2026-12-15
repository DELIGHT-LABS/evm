package vm

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/holiman/uint256"

	"github.com/cosmos/evm/x/vm/statedb"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
)

func (s *KeeperTestSuite) TestBranchReadsParentEVMWithoutWritingSDKBalance() {
	ctx, k := s.Network.GetContext(), s.Network.App.GetEVMKeeper()
	target := s.Keyring.GetAddr(0)
	stored := k.SpendableCoin(ctx, target)
	parent := statedb.New(ctx, k, statedb.NewEmptyTxConfig())
	parent.SetBalance(target, uint256.NewInt(17), tracing.BalanceChangeUnspecified)
	child := statedb.NewBranch(ctx, k, parent)
	s.Require().Equal(uint256.NewInt(17), child.GetBalance(target))
	s.Require().Equal(stored, k.SpendableCoin(child.GetContext(), target))

	child.SetBalance(target, uint256.NewInt(24), tracing.BalanceChangeUnspecified)
	grandchild := statedb.NewBranch(child.GetContext(), k, child)
	s.Require().Equal(uint256.NewInt(24), grandchild.GetBalance(target))
	grandchild.SetBalance(target, uint256.NewInt(3), tracing.BalanceChangeUnspecified)
	s.Require().NoError(grandchild.Commit())
	s.Equal(uint256.NewInt(24), child.GetBalance(target))
	s.Equal(stored, k.SpendableCoin(child.GetContext(), target))
	s.Equal(uint256.NewInt(17), parent.GetBalance(target))
	s.Equal(stored, k.SpendableCoin(ctx, target))
}

func (s *KeeperTestSuite) TestBranchPublishesOnlyToWrappedNativeParent() {
	ctx, k := s.Network.GetContext(), s.Network.App.GetEVMKeeper()
	live := statedb.New(ctx, k, statedb.NewEmptyTxConfig())
	native, err := live.GetCacheContext()
	s.Require().NoError(err)
	snapshot := live.MultiStoreSnapshot()
	native = native.WithMultiStore(vmtracer.ObserveStoreWrites(native.MultiStore(), func(storetypes.StoreKey, []byte) {}))
	target, slot := s.Keyring.GetAddr(0), common.HexToHash("0x01")
	before := k.GetState(native, target, slot)
	value := common.HexToHash("0x42")
	child, publish := statedb.BranchContext(native)
	k.SetState(child, target, slot, value.Bytes())
	s.Require().Equal(before, k.GetState(native, target, slot))
	publish()
	s.Require().Equal(value, k.GetState(native, target, slot))
	s.Require().Equal(before, k.GetState(ctx, target, slot))
	live.RevertMultiStore(snapshot)
	s.Equal(before, k.GetState(native, target, slot))
}
