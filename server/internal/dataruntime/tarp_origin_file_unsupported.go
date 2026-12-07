//go:build !linux && !darwin

package dataruntime

import (
	"context"
	"errors"
	"os"
)

func (*originScratchFiles) open(context.Context, string) (*os.File, error) {
	return nil, errors.New("anonymous Origin recovery storage is unsupported on this platform")
}

func (*originScratchFiles) close() error { return nil }
