package statedb_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/cosmos/evm/x/vm/statedb"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

func TestNativeCacheReadsParentUpdatesAfterRead(t *testing.T) {
	for _, mode := range []string{"child", "nested_child", "wrap", "nested_wrap"} {
		t.Run(mode, func(t *testing.T) {
			db, ctx, keeper := newNativeCacheDB(t)
			action, err := db.BeginNativeAction()
			require.NoError(t, err)
			parent, writeParent := action.CacheContext()
			key := []byte("balance")
			parentKV := parent.KVStore(keeper.key)
			parentKV.Set(key, []byte("40"))
			child, _ := parent.CacheContext()
			kv := child.MultiStore().GetKVStore(keeper.key)
			switch mode {
			case "nested_child":
				nested, _ := child.CacheContext()
				kv = nested.MultiStore().GetKVStore(keeper.key)
			case "wrap":
				kv = kv.CacheWrap().(storetypes.KVStore)
			case "nested_wrap":
				kv = kv.CacheWrap().(storetypes.KVStore).CacheWrap().(storetypes.KVStore)
			}
			require.Equal(t, []byte("40"), kv.Get(key))

			// Clean reads must follow parent changes without writing the child back.
			parentKV.Delete(key)
			require.False(t, kv.Has(key))
			parentKV.Set(key, []byte("20"))
			require.True(t, kv.Has(key))
			require.Equal(t, []byte("20"), kv.Get(key))
			require.Nil(t, action.KVStore(keeper.key).Get(key))
			writeParent()
			require.NoError(t, db.Commit())
			require.Equal(t, []byte("20"), ctx.KVStore(keeper.key).Get(key))
		})
	}
}

type codeAwareAtomicKeeper struct {
	*atomicTestKeeper
}

func (k *codeAwareAtomicKeeper) GetAccount(ctx sdk.Context, addr common.Address) *statedb.Account {
	acc := k.atomicTestKeeper.GetAccount(ctx, addr)
	if acc == nil {
		return nil
	}
	acc.CodeHash = k.store(ctx).Get(append([]byte("hash:"), addr.Bytes()...))
	return acc
}

func (k *codeAwareAtomicKeeper) SetAccount(ctx sdk.Context, addr common.Address, acc statedb.Account) error {
	if err := k.atomicTestKeeper.SetAccount(ctx, addr, acc); err != nil {
		return err
	}
	if len(acc.CodeHash) > 0 {
		k.store(ctx).Set(append([]byte("hash:"), addr.Bytes()...), acc.CodeHash)
	}
	return nil
}

func (k *codeAwareAtomicKeeper) SetCode(ctx sdk.Context, codeHash, code []byte) {
	k.store(ctx).Set(append([]byte("code:"), codeHash...), code)
}

func (k *codeAwareAtomicKeeper) GetCode(ctx sdk.Context, codeHash common.Hash) []byte {
	return k.store(ctx).Get(append([]byte("code:"), codeHash.Bytes()...))
}

func TestNativeCacheReadsCodeFromCacheCtx(t *testing.T) {
	_, ctx, base := newNativeCacheDB(t)
	keeper := &codeAwareAtomicKeeper{atomicTestKeeper: base}
	db := statedb.New(ctx, keeper, emptyTxConfig)
	contract := common.HexToAddress("0x99")
	code := []byte{0x60, 0x00, 0x60, 0x00, 0xf3}
	codeHash := crypto.Keccak256Hash(code)

	frame := db.Snapshot()
	action, err := db.BeginNativeAction()
	require.NoError(t, err)
	keeper.SetCode(action, codeHash.Bytes(), code)
	require.NoError(t, keeper.SetAccount(action, contract, statedb.Account{
		Balance:  uint256.NewInt(1),
		CodeHash: codeHash.Bytes(),
	}))

	require.Equal(t, code, db.GetCode(contract))
	require.Equal(t, len(code), db.GetCodeSize(contract))

	db.RevertToSnapshot(frame)
	require.Nil(t, db.GetCode(contract))
	require.Zero(t, db.GetCodeSize(contract))
	require.NoError(t, db.Commit())
	require.Nil(t, keeper.GetCode(ctx, codeHash))
}
