//go:build !darwin && !linux

package scratch

import (
	"errors"
	"syscall"
)

type volumeIdentity struct{}

func identifyVolumeConnection(syscall.RawConn) (volumeIdentity, uint64, error) {
	return volumeIdentity{}, 0, errors.New("scratch: volume reservation is unsupported on this platform")
}

func identifyDirectoryConnection(syscall.RawConn) (directoryIdentity, error) {
	return directoryIdentity{}, errors.New("scratch: directory recovery is unsupported on this platform")
}
