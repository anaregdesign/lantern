package graphstore

import (
	"context"
	"encoding/binary"
	"errors"
	"math"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowrun"
)

// VerifyOrderedScratchKeys collects and visits fixed-width keys in byte order.
// The caller supplies an upper bound on key count. Only fixed-size sort runs
// reside in memory, and temporary files are anonymous or unlinked before
// receiving data. Equal keys are preserved for the verifier.
func VerifyOrderedScratchKeys(
	ctx context.Context, directory string, width int, maxKeys uint64,
	build func(add func([]byte) error) error, verify func(string) error,
) (err error) {
	const ordinalWidth = 8
	const runOverhead = 13
	if directory == "" || build == nil || verify == nil ||
		width <= 0 || width > math.MaxInt-ordinalWidth || uint64(width) > math.MaxUint32-ordinalWidth ||
		maxKeys > math.MaxInt64/(uint64(width)+ordinalWidth+runOverhead) {
		return errors.New("graphstore: invalid ordered scratch key limits")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sorter := rowrun.NewInDirectory(ctx, directory, int64(width)+ordinalWidth)
	defer func() {
		err = errors.Join(err, sorter.Close())
	}()
	var count uint64
	key := make([]byte, width+ordinalWidth)
	if err := build(func(value []byte) error {
		if len(value) != width || count >= maxKeys {
			return errors.New("graphstore: ordered scratch key exceeds its limits")
		}
		copy(key, value)
		// The existing sorter coalesces identical physical keys. A unique
		// ordinal preserves evidence of logical duplicates through merges.
		binary.BigEndian.PutUint64(key[width:], count)
		if err := sorter.Set(key, nil, false); err != nil {
			return err
		}
		count++
		return nil
	}); err != nil {
		return err
	}
	if err := sorter.Seal(); err != nil {
		return err
	}
	remaining := count
	for row, err := range sorter.Rows() {
		if err != nil {
			return err
		}
		if remaining == 0 || len(row.Key) != width+ordinalWidth || len(row.Value) != 0 || row.Deleted {
			return errors.New("graphstore: invalid sorted scratch row")
		}
		if err := verify(row.Key[:width]); err != nil {
			return err
		}
		remaining--
	}
	if remaining != 0 {
		return errors.New("graphstore: incomplete sorted scratch keys")
	}
	return ctx.Err()
}
