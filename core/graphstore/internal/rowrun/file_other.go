//go:build !linux

package rowrun

import (
	"errors"
	"os"
	"syscall"
)

func openRowRunFile(directory string, exact bool) (*os.File, error) {
	return openUnlinkedRowRunFile(directory, exact)
}

func isReadOnlyPlanDir(err error) bool { return errors.Is(err, syscall.EROFS) }
