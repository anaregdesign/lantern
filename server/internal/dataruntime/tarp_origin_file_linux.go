package dataruntime

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func openAnonymousOriginFile(dir *os.File) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), ".", unix.O_TMPFILE|unix.O_EXCL|unix.O_RDWR|unix.O_CLOEXEC, 0600)
	if err == nil {
		return os.NewFile(uintptr(fd), "anonymous Origin recovery"), nil
	}
	if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EISDIR) || errors.Is(err, unix.ENOENT) {
		return nil, nil // Same unsupported cases as the row-run writer.
	}
	return nil, &os.PathError{Op: "open anonymous Origin recovery", Path: dir.Name(), Err: err}
}
