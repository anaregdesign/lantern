package tarpstorage

import (
	"context"
	"errors"
	"iter"

	"github.com/anaregdesign/tarp"
)

// ErrReadWorkspace reports a refusal before an ordered engine cursor is opened.
var ErrReadWorkspace = errors.New("tarp storage: live read workspace exhausted")

// RecordProfile identifies the explicit MaxRecordBytes limit of a Lantern
// store. Borrow only snapshots opened with that limit or a smaller one.
type RecordProfile uint8

const (
	GraphRecords RecordProfile = iota
	SearchRecords
)

type materialization struct {
	maxRecord int64
	points    chan struct{}
	cursors   chan struct{}
}

// Each point permit accounts for one indexed DATA read, its owned result
// (including a cache clone), and lookup/bounds keys. Each cursor permit
// accounts for range bounds, the engine's active key group, and one yielded
// row. Tarp bounds each wide allocation by the encoded record limit; B-tree
// cursors copy at most one overflow key or one fixed group of inline keys.
// Cursor permits span yield; point permits never span an iterator callback.
var recordWork = [...]materialization{
	GraphRecords:  {GraphMaxRecordBytes, make(chan struct{}, 2), make(chan struct{}, 16)},
	SearchRecords: {searchMaxRecordBytes, make(chan struct{}, 4), make(chan struct{}, 16)},
}

// Read returns an owned row. The profile admits transient engine work before
// the read; check admits its exact width into caller-owned work before handoff.
func (p RecordProfile) Read(ctx context.Context, snap *tarp.Snapshot, key []byte, check func(int64) error) ([]byte, error) {
	return p.read(ctx, snap, key, check, false)
}

// Verify reads DATA from the same pin even if the current value is cached.
func (p RecordProfile) Verify(ctx context.Context, snap *tarp.Snapshot, key []byte, check func(int64) error) ([]byte, error) {
	return p.read(ctx, snap, key, check, true)
}

func (p RecordProfile) read(ctx context.Context, snap *tarp.Snapshot, key []byte, check func(int64) error, verify bool) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	work := &recordWork[p]
	select {
	case work.points <- struct{}{}:
		defer func() { <-work.points }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var value []byte
	var err error
	if !verify || int64(len(key)) >= work.maxRecord {
		// An oversized key cannot match; Get checks the pin and its
		// oversized-key condition before building a lookup string.
		value, err = snap.GetContext(ctx, key)
	} else {
		value, err = verifyRow(ctx, snap, key)
	}
	if err != nil {
		return nil, err
	}
	if int64(len(value)) > work.maxRecord-int64(len(key)) {
		return nil, tarp.ErrTooLarge
	}
	if check != nil {
		if err := check(int64(len(value))); err != nil {
			return nil, err
		}
	}
	return value, nil
}

func verifyRow(ctx context.Context, snap *tarp.Snapshot, key []byte) ([]byte, error) {
	if len(key) == 0 {
		return nil, tarp.ErrEmptyKey
	}
	// No other key is in [key, key+NUL), including extensions of key.
	upper := make([]byte, len(key)+1)
	copy(upper, key)
	for row, err := range snap.ScanRange(ctx, key, upper) {
		if err != nil {
			return nil, err
		}
		return row.Value, nil
	}
	return nil, tarp.ErrNotFound
}

// Keys checks the ordered key before handing it to the caller. A separate
// cursor permit allows point reads during yield. Refuse rather than deadlock
// if a merge or other nested iterator runs out of cursor permits.
func (p RecordProfile) Keys(ctx context.Context, snap *tarp.Snapshot, lower, upper []byte, check func(int) error, opts ...tarp.ScanOption) iter.Seq2[[]byte, error] {
	return orderedRange(p, ctx, lower, upper, func(lo, hi []byte) iter.Seq2[[]byte, error] {
		return snap.KeysRange(ctx, lo, hi, opts...)
	}, func(key []byte) error {
		if int64(len(key)) >= recordWork[p].maxRecord {
			return tarp.ErrCorrupt
		}
		if check != nil {
			return check(len(key))
		}
		return nil
	})
}

// Scan verifies DATA and streams at most one additional owned row at a time.
// Callers that retain rows across iterations must charge that backing.
func (p RecordProfile) Scan(ctx context.Context, snap *tarp.Snapshot, lower, upper []byte, opts ...tarp.ScanOption) iter.Seq2[tarp.Entry, error] {
	return orderedRange(p, ctx, lower, upper, func(lo, hi []byte) iter.Seq2[tarp.Entry, error] {
		return snap.ScanRange(ctx, lo, hi, opts...)
	}, nil)
}

func orderedRange[T any](p RecordProfile, ctx context.Context, lower, upper []byte,
	scan func([]byte, []byte) iter.Seq2[T, error], check func(T) error,
) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		if err := ctx.Err(); err != nil {
			yield(zero, err)
			return
		}
		work := &recordWork[p]
		select {
		case work.cursors <- struct{}{}:
			defer func() { <-work.cursors }()
		default:
			yield(zero, ErrReadWorkspace)
			return
		}
		// No stored key can be as long as an entire record. Truncating
		// at that width preserves its comparison to every stored key.
		limit := int(work.maxRecord)
		lo, hi := lower[:min(len(lower), limit)], upper[:min(len(upper), limit)]
		for row, err := range scan(lo, hi) {
			if err == nil && check != nil {
				err = check(row)
			}
			if err != nil {
				yield(zero, err)
				return
			}
			if !yield(row, nil) {
				return
			}
		}
	}
}
