//go:build darwin

package security

import "golang.org/x/sys/unix"

func machineSocketPeerUID(fd int) (int, bool) {
	cred, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil || cred == nil {
		return 0, false
	}
	return int(cred.Uid), true
}
