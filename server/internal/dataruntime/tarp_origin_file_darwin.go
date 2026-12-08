package dataruntime

import "os"

func openAnonymousOriginFile(*os.File) (*os.File, error) {
	return nil, nil // Darwin needs the same-volume named fallback.
}
