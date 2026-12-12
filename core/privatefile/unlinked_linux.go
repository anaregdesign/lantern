package privatefile

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func openUnnamed(dir *os.File) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), ".", unix.O_TMPFILE|unix.O_EXCL|unix.O_RDWR|unix.O_CLOEXEC, 0600)
	if err == nil {
		return os.NewFile(uintptr(fd), "anonymous private scratch"), nil
	}
	if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EISDIR) || errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	return nil, &os.PathError{Op: "open anonymous private scratch", Path: dir.Name(), Err: err}
}
