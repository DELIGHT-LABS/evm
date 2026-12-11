package vm

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	gethvm "github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"

	precompilecommon "github.com/cosmos/evm/precompiles/common"
	"github.com/cosmos/evm/x/vm/keeper"
	"github.com/cosmos/evm/x/vm/statedb"
	vmtracer "github.com/cosmos/evm/x/vm/tracer"
	vmsession "github.com/cosmos/evm/x/vm/tracer/session"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

func (s *KeeperTestSuite) TestViewReadsLiveFrameWithoutPublishingWrites() {
	ctx := s.Network.GetContext()
	k := s.Network.App.GetEVMKeeper()
	sender, target := s.Keyring.GetAddr(0), common.HexToAddress("0x4321")
	slot := common.Hash{}
	setup := s.Network.GetStateDB()
	// Return storage[0].
	setup.SetCode(target, common.FromHex("0x60005460005260206000f3"), tracing.CodeChangeUnspecified)
	base := common.HexToHash("0x03")
	setup.SetState(target, slot, base)
	s.Require().NoError(setup.Commit())

	live := statedb.New(ctx, k, statedb.NewEmptyTxConfig())
	callbackCtx, err := live.GetCacheContext()
	s.Require().NoError(err)
	scoped := keeper.WithEVMViewState(callbackCtx, live)
	read := func(ctx sdk.Context) common.Hash {
		response, err := k.CallEVMViewWithData(ctx, sender, &target, nil, nil)
		s.Require().NoError(err)
		s.Require().False(response.Failed(), response.VmError)
		s.Require().Len(response.Ret, common.HashLength)
		return common.BytesToHash(response.Ret)
	}
	parent := live.Snapshot()
	// Unpublished code: load slot 0, temporarily set it to 7, return
	// the loaded value plus one. Neither the code nor writes may escape.
	live.SetCode(target, common.FromHex("0x600054600760005560010160005260206000f3"), tracing.CodeChangeUnspecified)
	live.SetState(target, slot, common.HexToHash("0x09"))
	child := live.Snapshot()
	live.SetState(target, slot, common.HexToHash("0x0b"))
	warmSlot := common.HexToHash("0x01") // The view only accesses slot 0.
	live.AddSlotToAccessList(target, warmSlot)
	live.SetTransientState(target, slot, base)
	s.Require().Equal(common.HexToHash("0x0c"), read(scoped))
	s.Require().Equal(common.HexToHash("0x0b"), live.GetState(target, slot))
	_, warm := live.SlotInAccessList(target, warmSlot)
	s.Require().True(warm)
	s.Require().Equal(base, live.GetTransientState(target, slot))
	live.RevertToSnapshot(child)
	s.Require().Equal(common.HexToHash("0x0a"), read(scoped))
	s.Require().Equal(common.HexToHash("0x09"), live.GetState(target, slot))
	s.Require().Equal(base, read(callbackCtx)) // same SDK branch, no live binding
	live.RevertToSnapshot(parent)
	s.Require().Equal(base, read(scoped))
	s.Require().Equal(base, k.GetState(ctx, target, slot))
}

func (s *KeeperTestSuite) TestViewCreateUsesLiveSenderNonce() {
	ctx, k := s.Network.GetContext(), s.Network.App.GetEVMKeeper()
	live := statedb.New(ctx, k, statedb.NewEmptyTxConfig())
	caller := common.HexToAddress("0x4322")
	live.SetNonce(caller, 7, tracing.NonceChangeUnspecified)
	created := crypto.CreateAddress(caller, 7)
	scoped := keeper.WithEVMViewState(ctx, live)
	// The init code returns ADDRESS, so the result identifies the nonce used by CREATE.
	response, err := k.CallEVMViewWithData(scoped, caller, nil, common.FromHex("0x3060005260206000f3"), nil)
	s.Require().NoError(err)
	s.Require().Equal(created, common.BytesToAddress(response.Ret))
	s.Require().False(live.Exist(created))
	s.Require().Equal(uint64(7), live.GetNonce(caller))
}

func (s *KeeperTestSuite) storageRows(db *statedb.StateDB, addr common.Address) [][2]common.Hash {
	s.T().Helper()
	var rows [][2]common.Hash
	s.Require().NoError(db.ForEachStorage(addr, func(key, value common.Hash) bool {
		rows = append(rows, [2]common.Hash{key, value})
		return true
	}))
	return rows
}

func (s *KeeperTestSuite) TestViewStorageBaseline() {
	ctx, k := s.Network.GetContext(), s.Network.App.GetEVMKeeper()
	target := common.HexToAddress("0x4321")
	one, two := common.HexToHash("0x1"), common.HexToHash("0x2")
	three, four := common.HexToHash("0x3"), common.HexToHash("0x4")
	setup := s.Network.GetStateDB()
	setup.SetState(target, two, two)
	setup.SetState(target, four, four)
	s.Require().NoError(setup.Commit())
	live := statedb.New(ctx, k, statedb.NewEmptyTxConfig())
	live.SetState(target, one, four)
	live.SetState(target, two, common.Hash{})
	live.SetState(target, three, two)
	view := statedb.NewBranch(ctx, k, live)

	s.Require().Equal([][2]common.Hash{{one, four}, {two, common.Hash{}}, {three, two}, {four, four}}, s.storageRows(view, target))
	var visited []common.Hash
	s.Require().NoError(view.ForEachStorage(target, func(key, _ common.Hash) bool {
		visited = append(visited, key)
		return false
	}))
	s.Require().Equal([]common.Hash{one}, visited)

	live.SetStorage(target, statedb.Storage{two: three})
	live.SetState(target, one, two)
	s.Require().Equal([][2]common.Hash{{one, two}, {two, three}}, s.storageRows(statedb.NewBranch(ctx, k, live), target))
	live.SetState(target, two, common.Hash{})
	s.Require().Equal([][2]common.Hash{{one, two}}, s.storageRows(statedb.NewBranch(ctx, k, live), target))
}

func (s *KeeperTestSuite) TestViewZeroSlotMatchesCommit() {
	ctx, k := s.Network.GetContext(), s.Network.App.GetEVMKeeper()
	target := s.Keyring.GetAddr(0)
	slot, value, zero := common.HexToHash("0x01"), common.HexToHash("0x07"), common.Hash{}
	for _, tc := range []struct {
		name                      string
		stored, revert, keepDirty bool
		wantRow                   bool
	}{
		{name: "clear last stored slot", stored: true, wantRow: true},
		{name: "set then clear new slot", wantRow: true},
		{name: "revert all writes to new slot", revert: true},
		{name: "revert slot with another account change", revert: true, keepDirty: true, wantRow: true},
	} {
		s.Run(tc.name, func() {
			branch, _ := ctx.CacheContext()
			if tc.stored {
				k.SetState(branch, target, slot, value.Bytes())
			}
			live := statedb.New(branch, k, statedb.NewEmptyTxConfig())
			if tc.keepDirty {
				live.SetNonce(target, live.GetNonce(target)+1, tracing.NonceChangeUnspecified)
			}
			snap := live.Snapshot()
			if !tc.stored {
				live.SetState(target, slot, value)
			}
			live.SetState(target, slot, zero)
			if tc.revert {
				live.RevertToSnapshot(snap)
			}

			view := statedb.NewBranch(branch, k, live)
			before, emptyBefore := s.storageRows(view, target), view.IsStorageEmpty(target)
			s.Require().NoError(live.Commit())
			committed := statedb.New(branch, k, statedb.NewEmptyTxConfig())
			after := s.storageRows(committed, target)
			if tc.wantRow {
				s.Require().Equal([][2]common.Hash{{slot, zero}}, after)
			} else {
				s.Require().Empty(after)
			}
			s.Equal(after, before)
			s.Equal(committed.IsStorageEmpty(target), emptyBefore)
		})
	}
}

func (s *KeeperTestSuite) TestViewPreservesStoredZeroSlotOnReadAndRevert() {
	ctx, k := s.Network.GetContext(), s.Network.App.GetEVMKeeper()
	target := s.Keyring.GetAddr(0)
	slot, other := common.HexToHash("0x01"), common.HexToHash("0x02")
	zero, value := common.Hash{}, common.HexToHash("0x07")
	k.SetState(ctx, target, slot, zero.Bytes()) // A physical SDK row, not an absent key.
	live := statedb.New(ctx, k, statedb.NewEmptyTxConfig())
	check := func(view *statedb.StateDB, want ...[2]common.Hash) {
		s.T().Helper()
		s.Equal(want, s.storageRows(view, target))
		s.Equal(len(want) == 0, view.IsStorageEmpty(target))
	}
	row := [2]common.Hash{slot, zero}
	check(statedb.NewBranch(ctx, k, live), row)
	s.Require().Equal(zero, live.GetState(target, other))
	check(statedb.NewBranch(ctx, k, live), row)
	s.Require().Equal(zero, live.GetState(target, slot))
	check(statedb.NewBranch(ctx, k, live), row)

	snapshot := live.Snapshot()
	live.SetState(target, slot, value)
	check(statedb.NewBranch(ctx, k, live), [2]common.Hash{slot, value})
	live.RevertToSnapshot(snapshot)
	check(statedb.NewBranch(ctx, k, live), row)

	// Clearing a nonzero origin writes a physical zero, including over an existing zero row.
	parent, _ := ctx.CacheContext()
	k.SetState(parent, target, slot, value.Bytes())
	live = statedb.New(parent, k, statedb.NewEmptyTxConfig())
	live.SetState(target, slot, zero)
	check(statedb.NewBranch(ctx, k, live), row)
}

func (s *KeeperTestSuite) TestViewReadsUncachedSlotFromChildContext() {
	ctx, k := s.Network.GetContext(), s.Network.App.GetEVMKeeper()
	target := s.Keyring.GetAddr(0)
	cached, uncached := common.HexToHash("0x01"), common.HexToHash("0x02")
	value := common.HexToHash("0x42")
	live := statedb.New(ctx, k, statedb.NewEmptyTxConfig())
	s.Require().Equal(common.Hash{}, live.GetState(target, cached))

	branch, _ := ctx.CacheContext()
	k.SetState(branch, target, cached, value.Bytes())
	k.SetState(branch, target, uncached, value.Bytes())
	view := statedb.NewBranch(branch, k, live)
	s.Require().Equal(common.Hash{}, view.GetState(target, cached))
	s.Require().Equal(value, view.GetState(target, uncached))
	var keys []common.Hash
	s.Require().NoError(view.ForEachStorage(target, func(key, _ common.Hash) bool {
		keys = append(keys, key)
		return true
	}))
	s.Require().Equal([]common.Hash{uncached}, keys)
	parentValue := common.HexToHash("0x99")
	k.SetState(ctx, target, uncached, parentValue.Bytes())
	s.Require().Equal(parentValue, live.GetState(target, uncached))

	live.SetStorage(target, statedb.Storage{})
	s.Require().Equal(common.Hash{}, statedb.NewBranch(branch, k, live).GetState(target, uncached))
}

type liveViewNativeProbe struct {
	precompilecommon.Precompile
	action precompilecommon.NativeAction
}

func (*liveViewNativeProbe) Name() string              { return "live-view-probe" }
func (*liveViewNativeProbe) RequiredGas([]byte) uint64 { return 0 }
func (p *liveViewNativeProbe) Run(evm *gethvm.EVM, contract *gethvm.Contract, _ bool) ([]byte, error) {
	return p.RunNativeAction(evm, contract, p.action)
}

func (s *KeeperTestSuite) TestObserverScopedViewIsolatesNativeWrites() {
	ctx := s.Network.GetContext()
	k := s.Network.App.GetEVMKeeper()
	sender := s.Keyring.GetAddr(0)
	target, native := common.HexToAddress("0x4321"), common.HexToAddress("0xfffe")
	slot := common.Hash{}
	fresh := common.HexToHash("0x07")
	probe := &liveViewNativeProbe{Precompile: precompilecommon.Precompile{ContractAddress: native}}
	probe.action = func(ctx sdk.Context) ([]byte, error) {
		k.SetState(ctx, target, slot, fresh.Bytes())
		ctx.EventManager().EmitEvent(sdk.NewEvent("live-view-probe"))
		// Without rebinding, the nested view must read this branch's 7, not the outer frame's 9.
		res, err := k.CallEVMViewWithData(ctx, sender, &target, []byte{1}, nil)
		if err != nil {
			return nil, err
		}
		return res.Ret, nil
	}
	k.RegisterStaticPrecompile(native, probe)
	params := k.GetParams(ctx)
	params.ActiveStaticPrecompiles = append(params.ActiveStaticPrecompiles, native.Hex())
	s.Require().NoError(k.SetParams(ctx, params))

	// With input: return slot 0. Without input: write 9, notify the
	// observer via LOG0, then revert the outer frame.
	setup := s.Network.GetStateDB()
	setup.SetCode(target, common.FromHex("0x36601357600960005560006000a060006000fd5b60005460005260206000f3"), tracing.CodeChangeUnspecified)
	s.Require().NoError(setup.Commit())
	var reads []common.Hash
	k.SetGlobalTracerFactories(func(factoryCtx sdk.Context, info vmtracer.ExecutionInfo) (sdk.Context, vmtracer.Tracer) {
		if !info.Commit {
			return factoryCtx, nil
		}
		var live *statedb.StateDB
		return factoryCtx, vmsession.New(&tracing.Hooks{
			OnTxStart: func(env *tracing.VMContext, _ *ethtypes.Transaction, _ common.Address) {
				live = env.StateDB.(*statedb.StateDB)
			},
			OnLog: func(_ *ethtypes.Log) {
				callbackCtx, err := live.GetCacheContext()
				s.Require().NoError(err)
				eventCount := len(callbackCtx.EventManager().Events())
				scoped := keeper.WithEVMViewState(callbackCtx, live)
				for _, addr := range []common.Address{target, native} {
					response, err := k.CallEVMViewWithData(scoped, sender, &addr, []byte{1}, nil)
					s.Require().NoError(err)
					reads = append(reads, common.BytesToHash(response.Ret))
				}
				s.Require().Equal(common.HexToHash("0x09"), live.GetState(target, slot))
				s.Require().Equal(common.Hash{}, k.GetState(callbackCtx, target, slot))
				s.Require().Len(callbackCtx.EventManager().Events(), eventCount)
			},
		})
	})
	response, err := k.CallEVMWithData(ctx.WithGasMeter(storetypes.NewGasMeter(500_000)), s.Network.GetStateDB(), sender, &target, nil, true, false, nil)
	s.Require().ErrorContains(err, gethvm.ErrExecutionReverted.Error())
	s.Require().True(response.Failed())
	s.Require().Equal([]common.Hash{common.HexToHash("0x09"), fresh}, reads)
	s.Require().Equal(common.Hash{}, k.GetState(ctx, target, slot))
}
