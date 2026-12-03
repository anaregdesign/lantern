package rowrun

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func openRowRunFile(directory string, exact bool) (*os.File, error) {
	fd, err := unix.Open(directory, unix.O_TMPFILE|unix.O_RDWR|unix.O_CLOEXEC, 0600)
	if err == nil {
		return os.NewFile(uintptr(fd), "lantern row plan"), nil
	}
	if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EISDIR) || errors.Is(err, unix.ENOENT) {
		return openUnlinkedRowRunFile(directory, exact)
	}
	return nil, &os.PathError{Op: "open row plan", Path: directory, Err: err}
}

func isReadOnlyPlanDir(err error) bool { return errors.Is(err, unix.EROFS) }
