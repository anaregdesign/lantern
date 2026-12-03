//go:build !linux

package rowrun

import (
	"errors"
	"os"
	"syscall"
)

func openRowRunFile(directory string) (*os.File, error) {
	return openUnlinkedRowRunFile(directory)
}

func isReadOnlyPlanDir(err error) bool { return errors.Is(err, syscall.EROFS) }
