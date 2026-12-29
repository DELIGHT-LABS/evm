package common

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"

	"github.com/cosmos/evm/x/vm/statedb"

	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
)

// BalanceHandlerFactory is a factory struct to create BalanceHandler instances.
type BalanceHandlerFactory struct {
	bankKeeper BankKeeper
}

// NewBalanceHandler creates a new BalanceHandler instance.
func NewBalanceHandlerFactory(bankKeeper BankKeeper) *BalanceHandlerFactory {
	return &BalanceHandlerFactory{
		bankKeeper: bankKeeper,
	}
}

func (bhf BalanceHandlerFactory) NewBalanceHandler() *BalanceHandler {
	return &BalanceHandler{
		bankKeeper:    bhf.bankKeeper,
		prevEventsLen: 0,
	}
}

// BalanceHandler is a struct that handles balance changes in the Cosmos SDK context.
type BalanceHandler struct {
	bankKeeper    BankKeeper
	prevEventsLen int
}

// BeforeBalanceChange is called before any balance changes by precompile methods.
// It records the current number of events in the context to later process balance changes
// using the recorded events.
func (bh *BalanceHandler) BeforeBalanceChange(ctx sdk.Context) {
	bh.prevEventsLen = len(ctx.EventManager().Events())
}

// AfterBalanceChange validates balance events and imports loaded accounts'
// absolute balances from the active native view.
// Forwarded events can be observed repeatedly without applying a delta twice.
//
// NOTES: Balance change events involving BlockedAddresses are excluded from
// balance reconciliation. Module accounts and other blocked addresses may still
// appear in x/bank coin_spent/coin_received events emitted during keeper-level
// transfers; reconciling them into EVM StateDB is unnecessary and could lead to
// unintended account mutations. Their state changes remain managed directly by
// the underlying MultiStore.
func (bh *BalanceHandler) AfterBalanceChange(ctx sdk.Context, stateDB *statedb.StateDB) error {
	events := ctx.EventManager().Events()
	var addresses []common.Address

	for _, event := range events[bh.prevEventsLen:] {
		switch event.Type {
		case banktypes.EventTypeCoinSpent:
			spenderAddr, err := ParseAddress(event, banktypes.AttributeKeySpender)
			if err != nil {
				return fmt.Errorf("failed to parse spender address from event %q: %w", banktypes.EventTypeCoinSpent, err)
			}
			spenderEVMAddr, ok := addressToEVM(spenderAddr)
			if !ok || bh.bankKeeper.BlockedAddr(spenderAddr) {
				continue
			}

			amount, err := ParseAmount(event)
			if err != nil {
				return fmt.Errorf("failed to parse amount from event %q: %w", banktypes.EventTypeCoinSpent, err)
			}
			if amount.IsZero() {
				continue
			}

			addresses = append(addresses, spenderEVMAddr)

		case banktypes.EventTypeCoinReceived:
			receiverAddr, err := ParseAddress(event, banktypes.AttributeKeyReceiver)
			if err != nil {
				return fmt.Errorf("failed to parse receiver address from event %q: %w", banktypes.EventTypeCoinReceived, err)
			}
			receiverEVMAddr, ok := addressToEVM(receiverAddr)
			if !ok || bh.bankKeeper.BlockedAddr(receiverAddr) {
				continue
			}

			amount, err := ParseAmount(event)
			if err != nil {
				return fmt.Errorf("failed to parse amount from event %q: %w", banktypes.EventTypeCoinReceived, err)
			}
			if amount.IsZero() {
				continue
			}

			addresses = append(addresses, receiverEVMAddr)

		default:
			continue
		}
	}
	if len(addresses) != 0 {
		if err := stateDB.ReconcileNativeBalances(ctx, addresses...); err != nil {
			return err
		}
	}
	// Keep the legacy observation API consistent; balance correctness no
	// longer depends on event-manager-local indices surviving forwarding.
	for i := range events {
		if !stateDB.IsEventProcessed(i) {
			stateDB.MarkEventProcessed(i)
		}
	}

	return nil
}
