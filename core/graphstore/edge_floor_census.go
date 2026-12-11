package graphstore

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

// EdgeFloorCensus is the certified scalar D3/D4 inventory from one pinned cut.
// Counts include retained rows awaiting expiry. The oldest deadline comes
// from the checked ordered D4 index on that same cut.
type EdgeFloorCensus struct {
	Barriers, Tombstones uint64
	OldestDeadline       time.Time
}

type edgeFloorDelta struct {
	barriers, tombstones int64
}

func (d *edgeFloorDelta) note(family byte, delta int64) {
	if FloorKind(family) == EdgeBarrier {
		d.barriers += delta
	} else {
		d.tombstones += delta
	}
}

const (
	edgeFloorCensusFamily byte = 252
	edgeFloorCensusBytes       = 3 * 8
)

func edgeFloorCensusKey(gen uint64) []byte {
	return append(ServicePrefix(gen), edgeFloorCensusFamily)
}

func readEdgeFloorCensus(ctx context.Context, snap *tarp.Snapshot, gen, revision uint64) (EdgeFloorCensus, error) {
	value, err := tarpstorage.GraphRecords.Read(ctx, snap, edgeFloorCensusKey(gen),
		rowcodec.RequireValueWidth(edgeFloorCensusBytes, "Edge floor census"))
	if err != nil && !errors.Is(err, tarp.ErrNotFound) && !errors.Is(err, ErrInvalidRow) {
		return EdgeFloorCensus{}, err
	}
	if err != nil || revision == 0 || binary.BigEndian.Uint64(value) != revision {
		return EdgeFloorCensus{}, fmt.Errorf("%w: Edge floor census differs from its revision", ErrInvalidRow)
	}
	return EdgeFloorCensus{Barriers: binary.BigEndian.Uint64(value[8:]), Tombstones: binary.BigEndian.Uint64(value[16:])}, nil
}

func putEdgeFloorCensus(w Writer, gen, revision uint64, census EdgeFloorCensus) {
	value := binary.BigEndian.AppendUint64(nil, revision)
	value = binary.BigEndian.AppendUint64(value, census.Barriers)
	w.Put(edgeFloorCensusKey(gen), binary.BigEndian.AppendUint64(value, census.Tombstones))
}

func updateEdgeFloorCount(before uint64, delta int64) (uint64, error) {
	if delta < 0 {
		change := uint64(-delta)
		if change <= before {
			return before - change, nil
		}
	} else if change := uint64(delta); change <= math.MaxUint64-before {
		return before + change, nil
	}
	return 0, fmt.Errorf("%w: invalid Edge floor census change", ErrInvalidRow)
}

func stageEdgeFloorCensus(w Writer, gen, revision uint64, before EdgeFloorCensus, delta edgeFloorDelta) (EdgeFloorCensus, error) {
	barriers, err := updateEdgeFloorCount(before.Barriers, delta.barriers)
	if err != nil {
		return EdgeFloorCensus{}, err
	}
	tombstones, err := updateEdgeFloorCount(before.Tombstones, delta.tombstones)
	if err != nil {
		return EdgeFloorCensus{}, err
	}
	after := EdgeFloorCensus{Barriers: barriers, Tombstones: tombstones}
	putEdgeFloorCensus(w, gen, revision+1, after)
	return after, nil
}

func countEdgeBarriers(ctx context.Context, snap *tarp.Snapshot, gen uint64) (uint64, error) {
	var count uint64
	for row, err := range scanFloorRows(ctx, snap, deadlineRowPrefix(gen, byte(EdgeBarrier))) {
		if err != nil {
			return 0, err
		}
		if _, err := decodeFloor(EdgeBarrier, row.Value); err != nil {
			return 0, err
		}
		count++
	}
	return count, ctx.Err()
}

// EdgeFloorCensus returns counts and the checked minimum on this view's
// exact Edge revision. A certified marker is insufficient without its census.
func (v *ReadView) EdgeFloorCensus(ctx context.Context) (EdgeFloorCensus, error) {
	if v == nil || v.Snapshot == nil {
		return EdgeFloorCensus{}, ErrGenerationChanged
	}
	return v.Rows().EdgeFloorCensus(ctx)
}

// EdgeFloorCensus reads the same scalar evidence on a pinned staged or active cut.
func (v GenerationRows) EdgeFloorCensus(ctx context.Context) (EdgeFloorCensus, error) {
	if v.generationCut == nil || v.snapshot == nil {
		return EdgeFloorCensus{}, ErrGenerationChanged
	}
	index := tombstoneDeadlineIndexes[edgeDeadlineIndex]
	revision, err := index.revision(ctx, v.snapshot, v.generation)
	if err != nil {
		return EdgeFloorCensus{}, err
	}
	census, err := readEdgeFloorCensus(ctx, v.snapshot, v.generation, revision)
	if err != nil {
		return EdgeFloorCensus{}, err
	}
	minimum, certified, err := index.oldest(ctx, v, nil)
	if err != nil {
		return EdgeFloorCensus{}, err
	}
	if !certified || minimum.IsZero() != (census.Tombstones == 0) {
		return EdgeFloorCensus{}, fmt.Errorf("%w: Edge floor census differs from its deadline projection", ErrInvalidRow)
	}
	census.OldestDeadline = minimum
	return census, nil
}
