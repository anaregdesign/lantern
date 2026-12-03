//go:build !darwin && !linux && !windows

package filewal

import (
	"errors"
	"os"
)

func lockFileWALLease(*os.File) error {
	return errors.New("mutationlog: FileWAL lease is unsupported on this platform")
}
