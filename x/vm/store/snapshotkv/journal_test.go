package snapshotkv_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/store/v2/cachekv"
	"github.com/cosmos/cosmos-sdk/store/v2/dbadapter"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"

	"github.com/cosmos/evm/x/vm/store/snapshotkv"
)

func TestJournalNestedRollbackAndCommit(t *testing.T) {
	base := cachekv.NewStore(dbadapter.Store{DB: dbm.NewMemDB()})
	a, b := []byte("a"), []byte("b")
	base.Set(a, []byte("initial"))
	s := snapshotkv.NewJournalStore(base, storetypes.BytesIsZero, storetypes.BytesValueLen)
	kv := s.CurrentStore().(storetypes.KVStore)
	root := s.Snapshot()
	kv.Set(a, []byte("first"))
	kv.Set(a, []byte("second"))
	for i := range 100 {
		idx := s.Snapshot()
		kv.Delete(a)
		child := kv.CacheWrap().(storetypes.CacheKVStore)
		child.Set(b, []byte{byte(i)})
		child.Write()
		require.Equal(t, []byte{byte(i)}, kv.Get(b))
		s.RevertToSnapshot(idx)
		require.Equal(t, []byte("second"), kv.Get(a))
		require.False(t, kv.Has(b))
	}
	s.RevertToSnapshot(root)
	require.Equal(t, []byte("initial"), kv.Get(a))
	s.Snapshot()
	kv.Delete(a)
	kv.Set(b, []byte("survived"))
	require.True(t, base.Has(a))
	require.False(t, base.Has(b))
	s.Commit()
	require.False(t, base.Has(a))
	require.Equal(t, []byte("survived"), base.Get(b))
	require.Zero(t, s.Snapshot())
}

func TestJournalStoreValidationAndBounds(t *testing.T) {
	base := dbm.NewMemDB()
	parent := cachekv.NewStore(dbadapter.Store{DB: base})
	s := snapshotkv.NewJournalStore(parent, storetypes.BytesIsZero, storetypes.BytesValueLen)
	kv := s.CurrentStore().(storetypes.KVStore)

	s.Snapshot()
	require.Panics(t, func() { kv.Set([]byte("k"), nil) })
	require.Panics(t, func() { kv.Set(nil, []byte("v")) })
	require.Panics(t, func() { kv.Delete(nil) })

	require.Panics(t, func() { s.RevertToSnapshot(-1) })
	require.Panics(t, func() { s.RevertToSnapshot(1) })

	s.Commit()
	has, err := base.Has([]byte("k"))
	require.NoError(t, err)
	require.False(t, has, "panicking Set must not leave dirty entries")
}
