//go:build !linux

package privatefile

import "os"

func openUnnamed(*os.File) (*os.File, error) { return nil, nil }
