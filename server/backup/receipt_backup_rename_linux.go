//go:build linux

package backup

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func backupDirectoryUnlinked(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat != nil && stat.Nlink == 0
}

func renameReceiptBackupExclusive(oldPath, newPath string) (bool, error) {
	if err := unix.Renameat2(
		unix.AT_FDCWD,
		oldPath,
		unix.AT_FDCWD,
		newPath,
		unix.RENAME_NOREPLACE,
	); err != nil {
		return false, err
	}
	return true, nil
}
