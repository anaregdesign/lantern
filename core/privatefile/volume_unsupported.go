//go:build !linux && !darwin && !windows

package privatefile

import "os"

// CheckSameVolume refuses when filesystem identity is unavailable.
func CheckSameVolume(*os.File, *os.File) error {
	return errSiblingVolume
}
