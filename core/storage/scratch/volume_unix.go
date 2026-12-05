//go:build darwin || linux

package scratch

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

type volumeIdentity struct {
	device uint64
	fsid   unix.Fsid
}

func identifyVolumeConnection(raw syscall.RawConn) (volumeIdentity, uint64, error) {
	var status unix.Stat_t
	var fs unix.Statfs_t
	var inspectErr error
	if err := raw.Control(func(fd uintptr) {
		inspectErr = unix.Fstat(int(fd), &status)
		if inspectErr == nil {
			inspectErr = unix.Fstatfs(int(fd), &fs)
		}
	}); err != nil {
		return volumeIdentity{}, 0, err
	}
	if inspectErr != nil {
		return volumeIdentity{}, 0, inspectErr
	}
	if fs.Bsize <= 0 {
		return volumeIdentity{}, 0, errors.New("scratch: filesystem returned an invalid block size")
	}
	return volumeIdentity{device: uint64(status.Dev), fsid: fs.Fsid}, uint64(fs.Bsize), nil
}

func identifyDirectoryConnection(raw syscall.RawConn) (directoryIdentity, error) {
	var status unix.Stat_t
	var inspectErr error
	if err := raw.Control(func(fd uintptr) { inspectErr = unix.Fstat(int(fd), &status) }); err != nil {
		return directoryIdentity{}, err
	}
	if inspectErr != nil {
		return directoryIdentity{}, inspectErr
	}
	if status.Mode&unix.S_IFMT != unix.S_IFDIR {
		return directoryIdentity{}, errors.New("scratch: recovery requires a directory")
	}
	return directoryIdentity{device: uint64(status.Dev), inode: uint64(status.Ino)}, nil
}
