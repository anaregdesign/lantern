//go:build !darwin && !linux

package security

func machineSocketPeerUID(int) (int, bool) { return 0, false }
