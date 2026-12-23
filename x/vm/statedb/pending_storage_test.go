package statedb

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestPendingStorageTracksChangedSlots(t *testing.T) {
	obj := newObject(&StateDB{journal: newJournal()}, common.Address{1}, Account{})
	first, last := common.Hash{1}, common.Hash{2}
	original, updated := common.Hash{11}, common.Hash{22}
	obj.SetStorage(Storage{last: original})

	require.Equal(t, original, obj.SetState(last, original))
	require.Nil(t, obj.pendingStorage)
	require.Empty(t, obj.dirtyStorage)

	require.Equal(t, original, obj.SetState(last, updated))
	require.Equal(t, []common.Hash{last}, obj.sortedPendingStorageKeys())
	require.Equal(t, updated, obj.SetState(last, updated))
	require.Equal(t, 1, obj.db.journal.length())

	zero := common.Hash{}
	require.Equal(t, updated, obj.SetState(last, zero))
	require.Equal(t, []common.Hash{last}, obj.sortedPendingStorageKeys())
	require.Equal(t, zero, obj.SetState(first, updated))
	require.Equal(t, []common.Hash{first, last}, obj.sortedPendingStorageKeys())
	require.Equal(t, Storage{first: updated, last: zero}, obj.dirtyStorage)
	require.Equal(t, original, obj.GetCommittedState(last))

	obj.SetStorage(Storage{first: original})
	require.Nil(t, obj.pendingStorage)
	require.Empty(t, obj.dirtyStorage)
	require.Equal(t, original, obj.GetState(first))
	require.Equal(t, zero, obj.GetState(last))
}

func TestPendingStorageInternalSetter(t *testing.T) {
	obj := newObject(&StateDB{journal: newJournal()}, common.Address{1}, Account{})
	key, value := common.Hash{1}, common.Hash{2}
	obj.setState(key, value)
	require.Equal(t, value, obj.GetState(key))
	require.Nil(t, obj.pendingStorage)
	require.Zero(t, obj.db.journal.length())
}
