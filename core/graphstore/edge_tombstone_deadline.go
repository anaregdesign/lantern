package graphstore

import (
	"context"
	"iter"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// OldestEdgeTombstoneDeadlineExcluding resolves the checked minimum after
// masking at most one deadline per edited Edge. The optional predicate
// borrows each checked identity and must not retain it.
func (r *Rows[K, V]) OldestEdgeTombstoneDeadlineExcluding(ctx context.Context, cut GenerationRows, excluded func(EdgeKey[K]) bool) (time.Time, bool, error) {
	index := tombstoneDeadlineIndexes[edgeDeadlineIndex]
	if excluded == nil {
		return index.oldest(ctx, cut, nil)
	}
	return index.oldest(ctx, cut, func(row tarp.Entry) (bool, error) {
		key, err := r.decodeFloorKey(EdgeTombstone, row.Key)
		return err == nil && excluded(EdgeKey[K]{Tail: key.Tail, Head: key.Head}), err
	})
}

// EdgeTombstoneWitness identifies one certified Edge D3/D4 cut. Validation and
// advancement are independent of Vertex and Contribution floor publication.
type EdgeTombstoneWitness struct {
	db                *DB
	lineage, revision uint64
	barriers          uint64
	tombstones        uint64
}

// Certified reports whether this witness names a complete ordered projection.
func (w EdgeTombstoneWitness) Certified() bool { return w.revision != 0 }

func (db *DB) edgeTombstoneWitness(lineage, revision uint64, census EdgeFloorCensus) EdgeTombstoneWitness {
	if revision == 0 {
		return EdgeTombstoneWitness{}
	}
	return EdgeTombstoneWitness{
		db: db, lineage: lineage, revision: revision, barriers: census.Barriers, tombstones: census.Tombstones,
	}
}

// EdgeTombstoneWitness returns the Edge witness on this exact pinned cut.
func (v *ReadView) EdgeTombstoneWitness(ctx context.Context) (EdgeTombstoneWitness, error) {
	if v == nil || v.Snapshot == nil {
		return EdgeTombstoneWitness{}, ErrGenerationChanged
	}
	return v.db.readEdgeFloorWitness(ctx, v.Snapshot, v.Generation, v.Lineage())
}

func (db *DB) readEdgeFloorWitness(ctx context.Context, snap *tarp.Snapshot, gen, lineage uint64) (EdgeTombstoneWitness, error) {
	revision, err := tombstoneDeadlineIndexes[edgeDeadlineIndex].revision(ctx, snap, gen)
	if err != nil || revision == 0 {
		return EdgeTombstoneWitness{}, err
	}
	census, err := readEdgeFloorCensus(ctx, snap, gen, revision)
	if err != nil {
		return EdgeTombstoneWitness{}, err
	}
	return db.edgeTombstoneWitness(lineage, revision, census), nil
}

// EdgeCausalFloors contains the permanent D3 and retained D4 of one Edge.
// The caller pairs them with the bucket HLC on this same pinned cut.
type EdgeCausalFloors struct {
	Barrier   hlc.Timestamp
	Tombstone Floor
}

// ReadEdgeCausalFloors reads an Edge's exact durable preimage. A certified
// cut also proves the D4 deadline companion before the floor can be used.
func (r *Rows[K, V]) ReadEdgeCausalFloors(ctx context.Context, cut GenerationRows, key EdgeKey[K]) (EdgeCausalFloors, error) {
	if cut.generationCut == nil || cut.snapshot == nil {
		return EdgeCausalFloors{}, ErrGenerationChanged
	}
	return r.readEdgeCausalFloors(ctx, cut.snapshot, cut.generation, key)
}

func (r *Rows[K, V]) readEdgeCausalFloors(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K]) (EdgeCausalFloors, error) {
	barrierKey := FloorKey[K]{Kind: EdgeBarrier, Tail: key.Tail, Head: key.Head}
	barrier, _, err := r.getFloor(ctx, snap, gen, barrierKey)
	if err != nil {
		return EdgeCausalFloors{}, err
	}
	tombstoneKey := FloorKey[K]{Kind: EdgeTombstone, Tail: key.Tail, Head: key.Head}
	primary, err := r.floorKey(gen, tombstoneKey)
	if err != nil {
		return EdgeCausalFloors{}, err
	}
	tombstone, found, err := readFloor(ctx, snap, primary, EdgeTombstone)
	if err != nil {
		return EdgeCausalFloors{}, err
	}
	if !found {
		return EdgeCausalFloors{Barrier: barrier.HLC}, nil
	}
	index := tombstoneDeadlineIndexes[edgeDeadlineIndex]
	ready, err := index.ready(ctx, snap, gen)
	if err != nil {
		return EdgeCausalFloors{}, err
	}
	if ready {
		if err := index.checkCompanion(ctx, snap, gen, primary, tombstone.Expiration); err != nil {
			return EdgeCausalFloors{}, err
		}
	}
	return EdgeCausalFloors{Barrier: barrier.HLC, Tombstone: tombstone}, nil
}

// VerifiedEdgeTombstones streams Edge floors in primary key order and checks
// the matching deadline rows on cuts with a certified projection.
func (r *Rows[K, V]) VerifiedEdgeTombstones(ctx context.Context, cut GenerationRows) iter.Seq2[FloorEntry[K], error] {
	return func(yield func(FloorEntry[K], error) bool) {
		if cut.generationCut == nil || cut.snapshot == nil {
			yield(FloorEntry[K]{}, ErrGenerationChanged)
			return
		}
		index := tombstoneDeadlineIndexes[edgeDeadlineIndex]
		ready, err := index.ready(ctx, cut.snapshot, cut.generation)
		if err != nil {
			yield(FloorEntry[K]{}, err)
			return
		}
		for row, err := range r.FloorsOfKind(ctx, cut.snapshot, cut.generation, EdgeTombstone) {
			if err == nil && ready {
				primary, keyErr := r.floorKey(cut.generation, row.Key)
				err = keyErr
				if err == nil {
					err = index.checkCompanion(ctx, cut.snapshot, cut.generation, primary, row.Floor.Expiration)
				}
			}
			if !yield(row, err) || err != nil {
				return
			}
		}
	}
}
