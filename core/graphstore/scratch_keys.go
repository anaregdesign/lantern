package graphstore

import (
	"context"
	"encoding/binary"
	"errors"
	"iter"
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
) error {
	if build == nil || verify == nil {
		return errors.New("graphstore: invalid ordered scratch key callbacks")
	}
	return WithOrderedScratchKeys(ctx, directory, width, maxKeys, func(add func([]byte) error) (bool, error) {
		return true, build(add)
	}, func(keys iter.Seq2[string, error]) error {
		for key, err := range keys {
			if err != nil {
				return err
			}
			if err := verify(key); err != nil {
				return err
			}
		}
		return nil
	})
}

// WithOrderedScratchKeys owns fixed-width scratch keys through a sealed read.
// Build may return false to discard the keys without sealing or using them.
// The add function and the sealed iterator are valid only in their respective
// callbacks. Only fixed-size sort runs reside in memory, and equal keys are
// preserved in byte order.
func WithOrderedScratchKeys(
	ctx context.Context, directory string, width int, maxKeys uint64,
	build func(add func([]byte) error) (bool, error), use func(iter.Seq2[string, error]) error,
) (err error) {
	const ordinalWidth = 8
	if directory == "" || build == nil || use == nil ||
		width <= 0 || width > math.MaxInt-ordinalWidth || uint64(width) > math.MaxUint32-ordinalWidth ||
		maxKeys > math.MaxInt64/(uint64(width)+ordinalWidth+rowrun.EditHeaderBytes) {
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
	shouldSeal, err := build(func(value []byte) error {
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
	})
	if err != nil || !shouldSeal {
		return err
	}
	if err := sorter.Seal(); err != nil {
		return err
	}
	return use(func(yield func(string, error) bool) {
		remaining := count
		for row, err := range sorter.Rows() {
			if err != nil {
				yield("", err)
				return
			}
			if remaining == 0 || len(row.Key) != width+ordinalWidth || len(row.Value) != 0 || row.Deleted {
				yield("", errors.New("graphstore: invalid sorted scratch row"))
				return
			}
			if !yield(row.Key[:width], nil) {
				return
			}
			remaining--
		}
		if remaining != 0 {
			yield("", errors.New("graphstore: incomplete sorted scratch keys"))
			return
		}
		if err := ctx.Err(); err != nil {
			yield("", err)
		}
	})
}
