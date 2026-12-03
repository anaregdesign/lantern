package graphstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/tarp"
)

func vertexDeadlinePrefix(gen uint64, family byte) []byte {
	return deadlineRowPrefix(gen, family)
}

func vertexDeadlineKey(gen uint64, primary []byte, deadline time.Time) []byte {
	return tombstoneDeadlineIndexes[vertexDeadlineIndex].key(gen, primary, deadline)
}

func vertexDeadlineReady(ctx context.Context, snap *tarp.Snapshot, gen uint64) (bool, error) {
	return tombstoneDeadlineIndexes[vertexDeadlineIndex].ready(ctx, snap, gen)
}

func vertexTombstoneRevisionKey(gen uint64) []byte {
	return tombstoneDeadlineIndexes[vertexDeadlineIndex].revisionKey(gen)
}

func readVertexTombstoneRevision(ctx context.Context, snap *tarp.Snapshot, gen uint64) (uint64, error) {
	return tombstoneDeadlineIndexes[vertexDeadlineIndex].revision(ctx, snap, gen)
}

// VertexTombstoneRevision identifies physical D4 publication within this
// image. Zero means the deadline projection has not been certified. Active
// consumers pair the result with the owning ReadView's database and Lineage.
func (v GenerationRows) VertexTombstoneRevision(ctx context.Context) (uint64, error) {
	if v.generationCut == nil || v.snapshot == nil {
		return 0, ErrGenerationChanged
	}
	return readVertexTombstoneRevision(ctx, v.snapshot, v.generation)
}

// VertexTombstoneWitness identifies the certified D4 cut of one selected
// image. It is comparable across cuts borrowed from the same open database.
type VertexTombstoneWitness struct {
	db                *DB
	lineage, revision uint64
}

// Certified reports whether the witness was issued for a completed projection.
func (w VertexTombstoneWitness) Certified() bool { return w.revision != 0 }

func (db *DB) vertexTombstoneWitness(lineage, revision uint64) VertexTombstoneWitness {
	if revision == 0 {
		return VertexTombstoneWitness{}
	}
	return VertexTombstoneWitness{db: db, lineage: lineage, revision: revision}
}

// VertexTombstoneWitness returns the exact D4 witness of this pinned view.
func (v *ReadView) VertexTombstoneWitness(ctx context.Context) (VertexTombstoneWitness, error) {
	revision, err := v.Rows().VertexTombstoneRevision(ctx)
	return v.db.vertexTombstoneWitness(v.Lineage(), revision), err
}

// CertifiedVertexTombstone reads a physical D4 and verifies its companion on
// the same borrowed cut. On an unmarked cut it reports certified=false and
// leaves legacy membership to the caller. A zero Floor on a certified cut
// means no physical tombstone. An elapsed row remains present until reclaimed.
func (r *Rows[K, V]) CertifiedVertexTombstone(ctx context.Context, cut GenerationRows, key K) (Floor, bool, error) {
	if cut.generationCut == nil || cut.snapshot == nil {
		return Floor{}, false, ErrGenerationChanged
	}
	revision, err := cut.VertexTombstoneRevision(ctx)
	ready := revision != 0
	if err != nil || !ready {
		return Floor{}, false, err
	}
	primary, err := r.floorKey(cut.generation, FloorKey[K]{Kind: VertexTombstone, Key: key})
	if err != nil {
		return Floor{}, true, err
	}
	value, err := cut.snapshot.GetContext(ctx, primary)
	if errors.Is(err, tarp.ErrNotFound) {
		return Floor{}, true, nil
	}
	if err != nil {
		return Floor{}, true, err
	}
	floor, err := decodeFloor(VertexTombstone, value)
	if err != nil {
		return Floor{}, true, err
	}
	if err := tombstoneDeadlineIndexes[vertexDeadlineIndex].checkCompanion(ctx, cut.snapshot, cut.generation, primary, floor.Expiration); err != nil {
		return Floor{}, true, err
	}
	return floor, true, nil
}

// OldestVertexTombstoneDeadline reports the minimum physical D4 expiration of
// this exact generation. The second result reports projection certification;
// a certified empty table returns a zero deadline.
func (v GenerationRows) OldestVertexTombstoneDeadline(ctx context.Context) (time.Time, bool, error) {
	return v.oldestVertexTombstoneDeadline(ctx, nil)
}

// VerifyVertexTombstoneAdmission proves that the certified hidden graph was
// normalized at its original Snapshot application sample. Later handling
// must not reinterpret a retained floor against a new wall-clock sample.
func VerifyVertexTombstoneAdmission(ctx context.Context, snap *tarp.Snapshot, generation uint64, at time.Time) error {
	if snap == nil || at.IsZero() {
		return fmt.Errorf("%w: missing Vertex tombstone admission cut", ErrInvalidRow)
	}
	cut := GenerationRows{&generationCut{snapshot: snap, generation: generation, hidden: true}}
	oldest, certified, err := cut.OldestVertexTombstoneDeadline(ctx)
	if err != nil {
		return err
	}
	if !certified || !oldest.IsZero() && !at.Before(oldest) {
		return fmt.Errorf("%w: selected Graph has unnormalized Vertex tombstones at the Snapshot application time", ErrInvalidRow)
	}
	return nil
}

// OldestVertexTombstoneDeadlineExcluding uses the exact generation cut and
// skips only identities replaced by the caller's pending overlay. It checks
// at most len(excluded)+1 distinct entries of a certified projection.
func (r *Rows[K, V]) OldestVertexTombstoneDeadlineExcluding(ctx context.Context, v GenerationRows, excluded map[K]struct{}) (time.Time, bool, error) {
	if len(excluded) == 0 {
		return v.OldestVertexTombstoneDeadline(ctx)
	}
	return v.oldestVertexTombstoneDeadline(ctx, func(row tarp.Entry) (bool, error) {
		key, err := r.decodeFloorKey(VertexTombstone, row.Key)
		_, found := excluded[key.Key]
		return found, err
	})
}

func (v GenerationRows) oldestVertexTombstoneDeadline(ctx context.Context, skip func(tarp.Entry) (bool, error)) (time.Time, bool, error) {
	revision, err := v.VertexTombstoneRevision(ctx)
	if err != nil || revision == 0 {
		return time.Time{}, false, err
	}
	index := tombstoneDeadlineIndexes[vertexDeadlineIndex]
	prefix := deadlineRowPrefix(v.generation, index.family)
	lo, hi := tarp.PrefixRange(prefix)
	for row, err := range v.snapshot.ScanRange(ctx, append(lo, 0), hi) {
		if err != nil {
			return time.Time{}, true, err
		}
		primary, deadline, err := index.readPrimary(ctx, v.snapshot, v.generation, row)
		if err != nil {
			return time.Time{}, true, err
		}
		if skip != nil {
			masked, err := skip(primary)
			if err != nil {
				return time.Time{}, true, err
			}
			if masked {
				continue
			}
		}
		return deadline, true, nil
	}
	return time.Time{}, true, ctx.Err()
}

func verifyVertexDeadlines(ctx context.Context, snap *tarp.Snapshot, gen uint64, hidden bool) error {
	return tombstoneDeadlineIndexes[vertexDeadlineIndex].verify(ctx, snap, gen, hidden)
}

// EnsureVertexTombstoneDeadlines builds or validates the active Vertex
// projection under the writer gate.
func (db *DB) EnsureVertexTombstoneDeadlines(ctx context.Context) error {
	return db.ensureTombstoneDeadlines(ctx, tombstoneDeadlineIndexes[vertexDeadlineIndex:vertexDeadlineIndex+1])
}

// BuildVertexTombstoneDeadlines stages the derived rows after the caller
// finishes its primary Vertex D4 writes.
func (g *Generation) BuildVertexTombstoneDeadlines(ctx context.Context) error {
	return g.buildTombstoneDeadlines(ctx, tombstoneDeadlineIndexes[vertexDeadlineIndex:vertexDeadlineIndex+1])
}
