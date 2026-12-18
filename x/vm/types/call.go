package types

type CallType int

const (
	// RPC call type is used on requests to eth_estimateGas rpc API endpoint
	RPC CallType = iota + 1
	// Internal call type is used in case of smart contract methods calls
	Internal
)

// MaxPrecompileCalls is the maximum number of precompile calls
// issued by a top-level StateDB and its nested StateDBs per budget.
// An authenticated UserOp shares one budget across validation and execution.
// All unscoped calls retain the original transaction-wide budget.
const MaxPrecompileCalls uint64 = 20
