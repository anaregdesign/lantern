//go:build linux || darwin

package privatefile

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// CheckSameVolume verifies the filesystem identity of two open handles.
func CheckSameVolume(anchor, file *os.File) error {
	var a, b unix.Stat_t
	var aFS, bFS unix.Statfs_t
	if err := errors.Join(unix.Fstat(int(anchor.Fd()), &a), unix.Fstat(int(file.Fd()), &b),
		unix.Fstatfs(int(anchor.Fd()), &aFS), unix.Fstatfs(int(file.Fd()), &bFS)); err != nil {
		return err
	}
	if a.Dev != b.Dev || aFS.Fsid != bFS.Fsid {
		return errSiblingVolume
	}
	return nil
}
