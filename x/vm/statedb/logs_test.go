package statedb

import (
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

func TestLogsByAddress(t *testing.T) {
	a, b, c := common.Address{1}, common.Address{2}, common.Address{3}
	require.Nil(t, (*StateDB)(nil).LogsByAddress(a))
	require.Nil(t, new(StateDB).LogsByAddress(a))

	ctx := sdk.Context{}.WithContext(t.Context()).WithEventManager(sdk.NewEventManager())
	db := New(ctx, nil, NewEmptyTxConfig())
	emit := func(addrs ...common.Address) {
		for _, addr := range addrs {
			db.AddLog(&ethtypes.Log{Address: addr})
		}
	}
	check := func(count int) {
		t.Helper()
		require.Len(t, db.Logs(), count)
		want := make(map[common.Address][]*ethtypes.Log)
		for _, log := range db.Logs() {
			want[log.Address] = append(want[log.Address], log)
		}
		require.Len(t, db.logsByAddress, len(want))
		for _, addr := range []common.Address{a, b, c} {
			got := db.LogsByAddress(addr)
			if want[addr] == nil {
				require.Nil(t, got, "address %s", addr)
			} else {
				require.True(t, slices.Equal(want[addr], got), "address %s", addr)
			}
		}
	}

	check(0)
	outer := db.Snapshot()
	emit(a, b, a)
	check(3)
	inner := db.Snapshot()
	emit(a, c)
	check(5)

	db.RevertToSnapshot(inner)
	check(3)
	// Reuse both log indices, one with the same emitter and one with a different one.
	emit(a, b)
	check(5)

	db.RevertToSnapshot(outer)
	check(0)
	emit(c, b, c, a, b)
	check(5)
}
