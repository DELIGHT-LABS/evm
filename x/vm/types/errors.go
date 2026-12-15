package types

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	errorsmod "cosmossdk.io/errors"
)

const (
	codeErrInvalidState = uint32(iota) + 2 // NOTE: code 1 is reserved for internal errors
	codeErrInvalidChainConfig
	codeErrZeroAddress
	codeErrCreateDisabled
	codeErrCallDisabled
	codeErrInvalidAmount
	codeErrInvalidGasPrice
	codeErrInvalidGasFee
	codeErrVMExecution
	codeErrInvalidRefund
	codeErrInvalidGasCap
	codeErrInvalidBaseFee
	codeErrGasOverflow
	codeErrInvalidAccount
	codeErrInvalidGasLimit
	codeErrInactivePrecompile
	codeErrABIPack
	codeErrABIUnpack
	codeErrInvalidPreinstall
	codeErrNilStateDB
)

var (
	// ErrInvalidState returns an error resulting from an invalid Storage State.
	ErrInvalidState = errorsmod.Register(ModuleName, codeErrInvalidState, "invalid storage state")

	// ErrInvalidChainConfig returns an error resulting from an invalid ChainConfig.
	ErrInvalidChainConfig = errorsmod.Register(ModuleName, codeErrInvalidChainConfig, "invalid chain configuration")

	// ErrZeroAddress returns an error resulting from an zero (empty) ethereum Address.
	ErrZeroAddress = errorsmod.Register(ModuleName, codeErrZeroAddress, "invalid zero address")

	// ErrCreateDisabled returns an error if the EnableCreate parameter is false.
	ErrCreateDisabled = errorsmod.Register(ModuleName, codeErrCreateDisabled, "EVM create operation is disabled")

	// ErrCallDisabled returns an error if the EnableCall parameter is false.
	ErrCallDisabled = errorsmod.Register(ModuleName, codeErrCallDisabled, "EVM Call operation is disabled")

	// ErrInvalidAmount returns an error if a tx contains an invalid amount.
	ErrInvalidAmount = errorsmod.Register(ModuleName, codeErrInvalidAmount, "invalid transaction amount")

	// ErrInvalidGasPrice returns an error if an invalid gas price is provided to the tx.
	ErrInvalidGasPrice = errorsmod.Register(ModuleName, codeErrInvalidGasPrice, "invalid gas price")

	// ErrInvalidGasFee returns an error if the tx gas fee is out of bound.
	ErrInvalidGasFee = errorsmod.Register(ModuleName, codeErrInvalidGasFee, "invalid gas fee")

	// ErrVMExecution returns an error resulting from an error in EVM execution.
	ErrVMExecution = errorsmod.Register(ModuleName, codeErrVMExecution, "evm transaction execution failed")

	// ErrInvalidRefund returns an error if a the gas refund value is invalid.
	ErrInvalidRefund = errorsmod.Register(ModuleName, codeErrInvalidRefund, "invalid gas refund amount")

	// ErrInvalidGasCap returns an error if a the gas cap value is negative or invalid
	ErrInvalidGasCap = errorsmod.Register(ModuleName, codeErrInvalidGasCap, "invalid gas cap")

	// ErrInvalidBaseFee returns an error if a the base fee cap value is invalid
	ErrInvalidBaseFee = errorsmod.Register(ModuleName, codeErrInvalidBaseFee, "invalid base fee")

	// ErrGasOverflow returns an error if gas computation overlow/underflow
	ErrGasOverflow = errorsmod.Register(ModuleName, codeErrGasOverflow, "gas computation overflow/underflow")

	// ErrInvalidAccount returns an error if the account is not an EVM compatible account
	ErrInvalidAccount = errorsmod.Register(ModuleName, codeErrInvalidAccount, "account type is not a valid ethereum account")

	// ErrInvalidGasLimit returns an error if gas limit value is invalid
	ErrInvalidGasLimit = errorsmod.Register(ModuleName, codeErrInvalidGasLimit, "invalid gas limit")

	// ErrInactivePrecompile returns an error if a call is made to an inactive precompile
	ErrInactivePrecompile = errorsmod.Register(ModuleName, codeErrInactivePrecompile, "precompile not enabled")

	// ErrABIPack returns an error if the contract ABI packing fails
	ErrABIPack = errorsmod.Register(ModuleName, codeErrABIPack, "contract ABI pack failed")

	// ErrABIUnpack returns an error if the contract ABI unpacking fails
	ErrABIUnpack = errorsmod.Register(ModuleName, codeErrABIUnpack, "contract ABI unpack failed")

	// ErrInvalidPreinstall returns an error if a preinstall is invalid
	ErrInvalidPreinstall = errorsmod.Register(ModuleName, codeErrInvalidPreinstall, "invalid preinstall")

	// RevertSelector is selector of ErrExecutionReverted
	RevertSelector = crypto.Keccak256([]byte("Error(string)"))[:4]

	// ErrNilStateDB
	ErrNilStateDB = errorsmod.Register(ModuleName, codeErrNilStateDB, "stateDB cannot be nil")
)

// ChainIDMismatchError reports the expected and supplied EVM chain IDs.
// Transaction submission and simulation share this cause for ABI error mapping.
type ChainIDMismatchError struct {
	Expected *big.Int
	Actual   *big.Int
}

// NewChainIDMismatchError copies the expected and supplied chain IDs so later
// mutations of the inputs cannot change the error. Both inputs must be non-nil.
func NewChainIDMismatchError(expected, actual *big.Int) *ChainIDMismatchError {
	return &ChainIDMismatchError{
		Expected: new(big.Int).Set(expected),
		Actual:   new(big.Int).Set(actual),
	}
}

func (e *ChainIDMismatchError) Error() string {
	return fmt.Sprintf("chainId does not match node's (have=%v, want=%v)", e.Actual, e.Expected)
}

// RevertReasonBytes converts a message to ABI-encoded revert bytes.
func RevertReasonBytes(reason string) ([]byte, error) {
	typ, err := abi.NewType("string", "", nil)
	if err != nil {
		return nil, err
	}
	packed, err := (abi.Arguments{{Type: typ}}).Pack(reason)
	if err != nil {
		return nil, err
	}
	bz := make([]byte, 0, len(RevertSelector)+len(packed))
	bz = append(bz, RevertSelector...)
	bz = append(bz, packed...)
	return bz, nil
}

// NewExecErrorWithReason unpacks the revert return bytes and returns a wrapped error
// with the return reason.
func NewExecErrorWithReason(revertReason []byte) *RevertError {
	result := common.CopyBytes(revertReason)
	reason, errUnpack := abi.UnpackRevert(result)
	err := errors.New("execution reverted")
	if errUnpack == nil {
		err = fmt.Errorf("execution reverted: %v", reason)
	}
	return &RevertError{
		error:       err,
		revertBytes: result,
	}
}

// RevertError is an API error that encompass an EVM revert with JSON error
// code and a binary data blob.
type RevertError struct {
	error
	revertBytes []byte
}

// ErrorCode returns the JSON error code for a revert.
// See: https://github.com/ethereum/wiki/wiki/JSON-RPC-Error-Codes-Improvement-Proposal
func (e *RevertError) ErrorCode() int {
	return 3
}

// ErrorData returns the hex encoded revert reason.
func (e *RevertError) ErrorData() any {
	if len(e.revertBytes) == 0 {
		return "0x"
	}
	return hexutil.Encode(e.revertBytes)
}

// RevertData returns the raw ABI revert payload (selector + calldata tail).
func (e *RevertError) RevertData() []byte {
	if len(e.revertBytes) == 0 {
		return nil
	}
	return common.CopyBytes(e.revertBytes)
}

// MultiErrorUnwrapper exposes multiple underlying errors.
type MultiErrorUnwrapper interface {
	error
	Unwrap() []error
}

// RevertDataCarrier is an error that carries ABI-encoded revert data.
type RevertDataCarrier interface {
	error
	RevertData() []byte
}

// RevertWithData owns revert bytes and returns a copy from RevertData.
type RevertWithData struct {
	data []byte
}

func (e *RevertWithData) Error() string {
	return "execution reverted"
}

func (e *RevertWithData) RevertData() []byte {
	return common.CopyBytes(e.data)
}

// NewRevertData creates a RevertDataCarrier holding a copy of the non-empty bytes.
// If data is empty, it returns nil.
func NewRevertData(data []byte) RevertDataCarrier {
	if len(data) == 0 {
		return nil
	}
	return &RevertWithData{data: common.CopyBytes(data)}
}

type mixedExecutionError struct{ error }

func (e *mixedExecutionError) Unwrap() error { return e.error }

// classifyExecutionError follows only single-error wrappers. The outermost
// carrier owns the ABI, even on a join. An empty carrier masks deeper data
// but must not hide an independent failure further down the chain.
func classifyExecutionError(err error) (revertData []byte, needsMixedMarker bool) {
	seenCarrier := false
	for ; err != nil; err = errors.Unwrap(err) {
		if carrier, ok := err.(RevertDataCarrier); ok && !seenCarrier {
			if data := carrier.RevertData(); len(data) != 0 {
				return data, false
			}
			seenCarrier = true
		}
		switch err.(type) {
		case *mixedExecutionError:
			return nil, false
		case MultiErrorUnwrapper:
			return nil, true
		}
	}
	return nil, false
}

// DomainRevertData returns a copy of the execution's own non-empty revert data.
func DomainRevertData(err error) ([]byte, bool) {
	data, _ := classifyExecutionError(err)
	return common.CopyBytes(data), len(data) != 0
}

// MarkMixedExecutionError prevents RPC from treating one branch of an execution
// failure as the entire rejection. Ante may join equivalent SDK and Geth errors
// and therefore does not apply this marker.
func MarkMixedExecutionError(err error) error {
	if _, needsMarker := classifyExecutionError(err); needsMarker {
		return &mixedExecutionError{err}
	}
	return err
}

// IsMixedExecutionError reports whether execution marked a failure as mixed.
func IsMixedExecutionError(err error) bool {
	var mixed *mixedExecutionError
	return errors.As(err, &mixed)
}

type estimateGasBudgetError struct{ cause error }

func (e *estimateGasBudgetError) Error() string { return e.cause.Error() }
func (e *estimateGasBudgetError) Unwrap() error { return e.cause }
func (e *estimateGasBudgetError) Cause() error  { return e.cause }

// NewEstimateGasBudgetError marks a gas shortfall that rules out the current
// estimate candidate without ruling out higher candidates. The marker does not
// identify which gas limit caused the shortfall. It returns nil for a nil cause.
func NewEstimateGasBudgetError(cause error) error {
	if cause == nil {
		return nil
	}
	return &estimateGasBudgetError{cause: cause}
}

// IsEstimateGasBudgetError recognizes a marked cause through single-error
// wrappers. A join anywhere in the chain may carry an independent failure.
func IsEstimateGasBudgetError(err error) bool {
	marked := false
	for ; err != nil; err = errors.Unwrap(err) {
		switch err.(type) {
		case MultiErrorUnwrapper, RevertDataCarrier:
			return false
		case *estimateGasBudgetError:
			marked = true
		}
	}
	return marked
}
