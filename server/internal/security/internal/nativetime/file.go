//go:build darwin || linux

package nativetime

import (
	"errors"
	"io"
	"os"
)

// ReadFile reads a bounded, nonempty host input using a read-only file descriptor.
func ReadFile(path string, limit int64) (raw []byte, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			raw = nil
			err = errors.Join(err, ErrUnusable)
		}
	}()
	raw, err = io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(raw) == 0 || int64(len(raw)) > limit {
		return nil, ErrUnusable
	}
	return raw, nil
}
