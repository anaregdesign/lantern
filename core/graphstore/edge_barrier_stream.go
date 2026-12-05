package graphstore

import (
	"bytes"
	"context"
	"fmt"
	"iter"
	"slices"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// EdgeBarrierEdit replaces the exact acknowledged predecessor of an Edge D3
// row. A zero stamp denotes absence.
type EdgeBarrierEdit struct{ Before, After hlc.Timestamp }

type orderedEdgeBarrierEdit[K comparable] struct {
	key    []byte
	row    FloorEntry[K]
	before hlc.Timestamp
}

// VerifiedEdgeBarriers streams primary D3 rows in their physical key order,
// merging only the supplied accepted edits. A complete walk verifies the
// certified base count and every edited predecessor, including absence. A
// scan of an unmarked cut may read its primary rows but cannot apply edits.
func (r *Rows[K, V]) VerifiedEdgeBarriers(ctx context.Context, cut GenerationRows,
	edits map[EdgeKey[K]]EdgeBarrierEdit,
) iter.Seq2[FloorEntry[K], error] {
	return func(yield func(FloorEntry[K], error) bool) {
		if err := r.walkEdgeBarriers(ctx, cut, edits, yield); err != nil {
			yield(FloorEntry[K]{}, err)
		}
	}
}

func (r *Rows[K, V]) walkEdgeBarriers(ctx context.Context, cut GenerationRows, edits map[EdgeKey[K]]EdgeBarrierEdit,
	yield func(FloorEntry[K], error) bool,
) error {
	if cut.generationCut == nil || cut.snapshot == nil {
		return ErrGenerationChanged
	}
	index := tombstoneDeadlineIndexes[edgeDeadlineIndex]
	revision, err := index.revision(ctx, cut.snapshot, cut.generation)
	if err != nil {
		return err
	}
	var census EdgeFloorCensus
	if revision != 0 {
		census, err = readEdgeFloorCensus(ctx, cut.snapshot, cut.generation, revision)
		if err != nil {
			return err
		}
	} else if len(edits) != 0 {
		return ErrGenerationChanged
	}
	ordered, err := r.orderEdgeBarrierEdits(ctx, cut.generation, edits)
	if err != nil {
		return err
	}
	emitEdit := func(edit orderedEdgeBarrierEdit[K], before hlc.Timestamp) (bool, error) {
		if edit.before != before {
			return false, fmt.Errorf("%w: Edge barrier differs from its original edit predecessor", ErrInvalidRow)
		}
		return edit.row.Floor.HLC == (hlc.Timestamp{}) || yield(edit.row, nil), nil
	}
	_, identityKeys := any(r.keys).(tarp.StringCodec)
	var count uint64
	for raw, err := range scanFloorRows(ctx, cut.snapshot, deadlineRowPrefix(cut.generation, byte(EdgeBarrier))) {
		if err != nil {
			return err
		}
		key, err := r.decodeFloorKey(EdgeBarrier, raw.Key)
		if err != nil {
			return fmt.Errorf("%w: decode Edge barrier key: %w", ErrInvalidRow, err)
		}
		if !identityKeys {
			canonical, err := r.floorKey(cut.generation, key)
			if err != nil {
				return fmt.Errorf("%w: encode Edge barrier key: %w", ErrInvalidRow, err)
			}
			if !bytes.Equal(canonical, raw.Key) {
				return fmt.Errorf("%w: noncanonical Edge barrier key", ErrInvalidRow)
			}
		}
		floor, err := decodeFloor(EdgeBarrier, raw.Value)
		if err != nil {
			return err
		}
		count++
		for len(ordered) != 0 && bytes.Compare(ordered[0].key, raw.Key) < 0 {
			if more, err := emitEdit(ordered[0], hlc.Timestamp{}); !more || err != nil {
				return err
			}
			ordered = ordered[1:]
		}
		if len(ordered) != 0 && bytes.Equal(ordered[0].key, raw.Key) {
			if more, err := emitEdit(ordered[0], floor.HLC); !more || err != nil {
				return err
			}
			ordered = ordered[1:]
		} else if !yield(FloorEntry[K]{Key: key, Floor: floor}, nil) {
			return nil
		}
	}
	if revision != 0 && count != census.Barriers {
		return fmt.Errorf("%w: Edge barrier count differs from the certified census", ErrInvalidRow)
	}
	for _, edit := range ordered {
		if err := ctx.Err(); err != nil {
			return err
		}
		if more, err := emitEdit(edit, hlc.Timestamp{}); !more || err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (r *Rows[K, V]) orderEdgeBarrierEdits(ctx context.Context, generation uint64, edits map[EdgeKey[K]]EdgeBarrierEdit) ([]orderedEdgeBarrierEdit[K], error) {
	ordered := make([]orderedEdgeBarrierEdit[K], 0, len(edits))
	for key, edit := range edits {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		floorKey := FloorKey[K]{Kind: EdgeBarrier, Tail: key.Tail, Head: key.Head}
		physical, err := r.floorKey(generation, floorKey)
		if err != nil {
			return nil, err
		}
		ordered = append(ordered, orderedEdgeBarrierEdit[K]{key: physical, before: edit.Before,
			row: FloorEntry[K]{Key: floorKey, Floor: Floor{HLC: edit.After}},
		})
	}
	slices.SortFunc(ordered, func(a, b orderedEdgeBarrierEdit[K]) int { return bytes.Compare(a.key, b.key) })
	for i := 1; i < len(ordered); i++ {
		if bytes.Equal(ordered[i-1].key, ordered[i].key) {
			return nil, fmt.Errorf("%w: duplicate encoded Edge barrier edit", ErrInvalidRow)
		}
	}
	return ordered, nil
}
