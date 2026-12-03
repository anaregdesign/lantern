package graphstore

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/tarp"
)

// ContributionTombstoneWitness identifies one certified Contribution D4 cut
// in the same open database. It is independent of Vertex floor changes.
type ContributionTombstoneWitness struct {
	db                *DB
	lineage, revision uint64
}

// Certified reports whether the witness belongs to a completed projection.
func (w ContributionTombstoneWitness) Certified() bool { return w.revision != 0 }

func (db *DB) contributionTombstoneWitness(lineage, revision uint64) ContributionTombstoneWitness {
	if revision == 0 {
		return ContributionTombstoneWitness{}
	}
	return ContributionTombstoneWitness{db: db, lineage: lineage, revision: revision}
}

// ContributionTombstoneWitness returns the witness of this borrowed exact cut.
func (v *ReadView) ContributionTombstoneWitness(ctx context.Context) (ContributionTombstoneWitness, error) {
	index := tombstoneDeadlineIndexes[contributionDeadlineIndex]
	if v == nil || v.Snapshot == nil {
		return ContributionTombstoneWitness{}, ErrGenerationChanged
	}
	revision, err := index.revision(ctx, v.Snapshot, v.Generation)
	return v.db.contributionTombstoneWitness(v.Lineage(), revision), err
}

// CertifiedContributionTombstone reads the exact primary and its companion on
// a caller-certified cut. The caller owns the cut witness and pin.
func (r *Rows[K, V]) CertifiedContributionTombstone(ctx context.Context, cut GenerationRows, key FloorKey[K]) (Floor, error) {
	if cut.generationCut == nil || cut.snapshot == nil || key.Kind != ContributionTombstone {
		return Floor{}, ErrInvalidRow
	}
	index := tombstoneDeadlineIndexes[contributionDeadlineIndex]
	primary, err := r.floorKey(cut.generation, key)
	if err != nil {
		return Floor{}, err
	}
	value, err := cut.snapshot.GetContext(ctx, primary)
	if errors.Is(err, tarp.ErrNotFound) {
		return Floor{}, nil
	}
	if err != nil {
		return Floor{}, err
	}
	floor, err := decodeFloor(ContributionTombstone, value)
	if err != nil {
		return Floor{}, err
	}
	err = index.checkCompanion(ctx, cut.snapshot, cut.generation, primary, floor.Expiration)
	return floor, err
}

// OldestContributionTombstoneDeadlineExcluding uses one checked ordered
// successor per masked key and at most one additional candidate.
func (r *Rows[K, V]) OldestContributionTombstoneDeadlineExcluding(ctx context.Context, cut GenerationRows, excluded map[FloorKey[K]]struct{}) (time.Time, bool, error) {
	index := tombstoneDeadlineIndexes[contributionDeadlineIndex]
	if len(excluded) == 0 {
		return index.oldest(ctx, cut, nil)
	}
	return index.oldest(ctx, cut, func(row tarp.Entry) (bool, error) {
		key, err := r.decodeFloorKey(ContributionTombstone, row.Key)
		_, masked := excluded[key]
		return masked, err
	})
}

// OldestContributionTombstoneDeadline reads the checked minimum on this recovery cut.
func (r RecoveryRows[K, V]) OldestContributionTombstoneDeadline(ctx context.Context) (time.Time, bool, error) {
	return tombstoneDeadlineIndexes[contributionDeadlineIndex].oldest(ctx, r.cut, nil)
}

// TombstoneWitnesses join independent floor owners in a single Graph publication.
type TombstoneWitnesses struct {
	Vertex       VertexTombstoneWitness
	Contribution ContributionTombstoneWitness
	Edge         EdgeTombstoneWitness
}

// Certified reports whether any floor owner requires checked publication.
func (w TombstoneWitnesses) Certified() bool {
	return w.Vertex.Certified() || w.Contribution.Certified() || w.Edge.Certified()
}
