//go:build linux

package security

import "golang.org/x/sys/unix"

func machineSocketPeerUID(fd int) (int, bool) {
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil || cred == nil {
		return 0, false
	}
	return int(cred.Uid), true
}
