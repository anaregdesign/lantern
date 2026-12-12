//go:build !unix

package security

import "os"

func machineSocketOwner(os.FileInfo) (int, bool) {
	return 0, false
}
