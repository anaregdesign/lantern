package graphstore

import (
	"bytes"
	"context"
	"iter"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

func checkReplayFloorWidth(width int64) error {
	if width == 0 { // Scratch can encode a deletion mask.
		return nil
	}
	return checkFloorWidth(width)
}

// Merge one immutable floor family with explicit scratch replacements and
// deletion masks, holding just one entry from each ordered stream.
func (r *Rows[K, V]) visitReplayFloors(ctx context.Context, original *ReadView, edited *tarp.Snapshot,
	scratchID uint64, kind FloorKind, verifyOriginal func(tarp.Entry) error, emit func(FloorEntry[K]) error,
) error {
	base := deadlineRowPrefix(original.Generation, byte(kind))
	scratch := deadlineRowPrefix(scratchID, byte(kind))
	next, stop := iter.Pull2(rowcodec.ScanSized(ctx, edited, edited.KeysPrefix(ctx, scratch), checkReplayFloorWidth))
	defer stop()
	edit, editErr, more := next()
	visit := func(row tarp.Entry) error {
		if len(row.Value) == 0 {
			return nil
		}
		key, err := r.decodeFloorKey(kind, row.Key)
		if err != nil {
			return err
		}
		floor, err := decodeFloor(kind, row.Value)
		if err != nil {
			return err
		}
		return emit(FloorEntry[K]{Key: key, Floor: floor})
	}
	for row, err := range scanFloorRows(ctx, original.Snapshot, base) {
		if err != nil {
			return err
		}
		if verifyOriginal != nil {
			if err := verifyOriginal(row); err != nil {
				return err
			}
		}
		var masked bool
		for more {
			if editErr != nil {
				return editErr
			}
			order := bytes.Compare(edit.Key[len(scratch):], row.Key[len(base):])
			if order > 0 {
				break
			}
			if err := visit(edit); err != nil {
				return err
			}
			edit, editErr, more = next()
			if order == 0 {
				masked = true
				break
			}
		}
		if !masked {
			if err := visit(row); err != nil {
				return err
			}
		}
	}
	for more {
		if editErr != nil {
			return editErr
		}
		if err := visit(edit); err != nil {
			return err
		}
		edit, editErr, more = next()
	}
	return ctx.Err()
}
