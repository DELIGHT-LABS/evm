//go:build test

package keeper

// DisableVirtualFeeCollectionForTest selects regular bank transfers on a test app.
func (k *Keeper) DisableVirtualFeeCollectionForTest() {
	k.virtualFeeCollection = false
}
