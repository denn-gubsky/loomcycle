//go:build !darwin && !linux

package worker

// freeDisk reads nothing here: the caller then keeps the bound that needs no
// answer.
func freeDisk(string) (int64, bool) { return 0, false }
