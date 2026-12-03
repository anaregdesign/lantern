package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

const vertexTombstoneDeadlineMarker = "vertex-tombstone-deadline-v1"

const vertexDeadlineTimeBytes = 12

// This S family is GraphStore-owned. The revision is local publication
// evidence, so equivalent Graph images can differ in their witness.
const vertexTombstoneRevisionFamily byte = 255

func vertexDeadlinePrefix(gen uint64, family byte) []byte {
	return rowcodec.AppendHeader(nil, rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: gen, Family: family})
}

func appendVertexDeadlineTime(dst []byte, deadline time.Time) []byte {
	// Flipping the seconds sign bit gives byte order the same order as time.
	// UnixNano cannot represent the domain of the primary metadata codec.
	dst = binary.BigEndian.AppendUint64(dst, uint64(deadline.Unix())^(1<<63))
	return binary.BigEndian.AppendUint32(dst, uint32(deadline.Nanosecond()))
}

func vertexDeadlineKey(gen uint64, primary []byte, deadline time.Time) []byte {
	prefix := vertexDeadlinePrefix(gen, rowcodec.VertexTombstoneDeadlineFamily)
	return append(appendVertexDeadlineTime(prefix, deadline), primary[len(prefix):]...)
}

func vertexDeadlineReady(ctx context.Context, snap *tarp.Snapshot, gen uint64) (bool, error) {
	revision, err := readVertexTombstoneRevision(ctx, snap, gen)
	return revision != 0, err
}

func vertexTombstoneRevisionKey(gen uint64) []byte {
	return append(ServicePrefix(gen), vertexTombstoneRevisionFamily)
}

func readVertexTombstoneRevision(ctx context.Context, snap *tarp.Snapshot, gen uint64) (uint64, error) {
	key := vertexDeadlinePrefix(gen, rowcodec.VertexTombstoneDeadlineFamily)
	value, err := snap.GetContext(ctx, key)
	switch {
	case errors.Is(err, tarp.ErrNotFound):
		return 0, nil
	case err != nil:
		return 0, err
	case string(value) != vertexTombstoneDeadlineMarker:
		return 0, fmt.Errorf("%w: invalid Vertex tombstone deadline marker", ErrInvalidRow)
	}
	value, err = snap.GetContext(ctx, vertexTombstoneRevisionKey(gen))
	if err != nil && !errors.Is(err, tarp.ErrNotFound) {
		return 0, err
	}
	if len(value) != 8 || binary.BigEndian.Uint64(value) == 0 {
		return 0, fmt.Errorf("%w: invalid Vertex tombstone revision", ErrInvalidRow)
	}
	return binary.BigEndian.Uint64(value), nil
}

func stageNextVertexTombstoneRevision(writer Writer, gen, revision uint64) error {
	if revision == math.MaxUint64 {
		return fmt.Errorf("%w: exhausted Vertex tombstone revisions", ErrInvalidRow)
	}
	writer.Put(vertexTombstoneRevisionKey(gen), binary.BigEndian.AppendUint64(nil, revision+1))
	return nil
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
	if err := checkVertexDeadlineCompanion(ctx, cut.snapshot, cut.generation, primary, floor.Expiration); err != nil {
		return Floor{}, true, err
	}
	return floor, true, nil
}

func checkVertexDeadlineCompanion(ctx context.Context, snap *tarp.Snapshot, gen uint64, primary []byte, deadline time.Time) error {
	value, err := snap.GetContext(ctx, vertexDeadlineKey(gen, primary, deadline))
	if errors.Is(err, tarp.ErrNotFound) || err == nil && len(value) != 0 {
		return fmt.Errorf("%w: Vertex tombstone has no exact deadline row", ErrInvalidRow)
	}
	return err
}

// readVertexDeadline returns the exact primary row for a projected deadline.
// The primary still owns the HLC and all causality and retention semantics.
func readVertexDeadline(ctx context.Context, snap *tarp.Snapshot, gen uint64, projected tarp.Entry) (tarp.Entry, time.Time, error) {
	var row tarp.Entry
	prefix := vertexDeadlinePrefix(gen, rowcodec.VertexTombstoneDeadlineFamily)
	if len(projected.Value) != 0 || len(projected.Key) <= len(prefix)+vertexDeadlineTimeBytes || !bytes.HasPrefix(projected.Key, prefix) {
		return row, time.Time{}, fmt.Errorf("%w: malformed Vertex tombstone deadline", ErrInvalidRow)
	}
	encodedTime := projected.Key[len(prefix):]
	seconds := int64(binary.BigEndian.Uint64(encodedTime) ^ (1 << 63))
	nanos := binary.BigEndian.Uint32(encodedTime[8:])
	if nanos >= 1e9 {
		return row, time.Time{}, fmt.Errorf("%w: malformed Vertex tombstone deadline time", ErrInvalidRow)
	}
	deadline := time.Unix(seconds, int64(nanos)).UTC()
	row.Key = append(vertexDeadlinePrefix(gen, byte(VertexTombstone)), encodedTime[vertexDeadlineTimeBytes:]...)
	if _, err := rowcodec.VertexTupleCodec.Decode(row.Key); err != nil {
		return row, deadline, fmt.Errorf("%w: invalid Vertex tombstone deadline identity: %w", ErrInvalidRow, err)
	}
	value, err := snap.GetContext(ctx, row.Key)
	if errors.Is(err, tarp.ErrNotFound) {
		return row, deadline, fmt.Errorf("%w: Vertex tombstone deadline has no primary row", ErrInvalidRow)
	}
	if err != nil {
		return row, deadline, err
	}
	floor, err := decodeFloor(VertexTombstone, value)
	if err != nil {
		return row, deadline, err
	}
	if !floor.Expiration.Equal(deadline) {
		return row, deadline, fmt.Errorf("%w: Vertex tombstone deadline differs from primary row", ErrInvalidRow)
	}
	row.Value = value
	return row, deadline, nil
}

// The plan retains primary rows so the publication path still checks the
// exact HLC and deadline against its writer cut before applying reclamation.
func discoverVertexDeadlineRows(ctx context.Context, snap *tarp.Snapshot, now time.Time, plan *ExpiryPlan) error {
	cursor := &plan.next
	prefix := vertexDeadlinePrefix(cursor.generation, rowcodec.VertexTombstoneDeadlineFamily)
	lower := append(bytes.Clone(prefix), 0)
	if bytes.HasPrefix(cursor.after, prefix) {
		lower = append(bytes.Clone(cursor.after), 0)
	}
	_, upper := tarp.PrefixRange(appendVertexDeadlineTime(prefix, now))
	var scannedBytes int
	for projected, err := range snap.ScanRange(ctx, lower, upper) {
		if err != nil {
			return err
		}
		row, _, err := readVertexDeadline(ctx, snap, cursor.generation, projected)
		if err != nil {
			return err
		}
		cost := len(projected.Key) + len(row.Key) + len(row.Value)
		// Keep progress for a single valid record that exceeds the page budget.
		if plan.scanned > 0 && scannedBytes+cost > expiryChunkBytes {
			return nil
		}
		plan.rows = append(plan.rows, row)
		cursor.after = projected.Key
		scannedBytes += cost
		plan.scanned++
		if plan.scanned >= expiryChunkRows || scannedBytes >= expiryChunkBytes {
			return nil
		}
	}
	cursor.family++
	cursor.after = nil
	return ctx.Err()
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
	prefix := vertexDeadlinePrefix(v.generation, rowcodec.VertexTombstoneDeadlineFamily)
	lo, hi := tarp.PrefixRange(prefix)
	for row, err := range v.snapshot.ScanRange(ctx, append(lo, 0), hi) {
		if err != nil {
			return time.Time{}, true, err
		}
		primary, deadline, err := readVertexDeadline(ctx, v.snapshot, v.generation, row)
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

// Verify both directions on a single cut. A full table or a table-sized
// membership set need not be retained during startup or generation selection.
func verifyVertexDeadlines(ctx context.Context, snap *tarp.Snapshot, gen uint64, hidden bool) error {
	ready, err := vertexDeadlineReady(ctx, snap, gen)
	if err != nil {
		return err
	}
	if !ready {
		// Interrupted active builds can resume on the next startup. An
		// unpublished generation must either finish its build or have no
		// projection rows before it becomes the selected generation.
		if hidden {
			_, err := snap.GetContext(ctx, vertexTombstoneRevisionKey(gen))
			if !errors.Is(err, tarp.ErrNotFound) {
				if err != nil {
					return err
				}
				return fmt.Errorf("%w: Vertex tombstone revision without a deadline marker", ErrInvalidRow)
			}
			prefix := vertexDeadlinePrefix(gen, rowcodec.VertexTombstoneDeadlineFamily)
			for _, err := range snap.KeysPrefix(ctx, prefix) {
				if err != nil {
					return err
				}
				return fmt.Errorf("%w: partial Vertex tombstone deadline projection", ErrInvalidRow)
			}
		}
		return ctx.Err()
	}
	primary := vertexDeadlinePrefix(gen, byte(VertexTombstone))
	for row, err := range snap.ScanPrefix(ctx, primary) {
		if err != nil {
			return err
		}
		floor, err := decodeFloor(VertexTombstone, row.Value)
		if err != nil {
			return err
		}
		if err := checkVertexDeadlineCompanion(ctx, snap, gen, row.Key, floor.Expiration); err != nil {
			return err
		}
	}
	prefix := vertexDeadlinePrefix(gen, rowcodec.VertexTombstoneDeadlineFamily)
	lo, hi := tarp.PrefixRange(prefix)
	for row, err := range snap.ScanRange(ctx, append(lo, 0), hi) {
		if err != nil {
			return err
		}
		if _, _, err := readVertexDeadline(ctx, snap, gen, row); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// EnsureVertexTombstoneDeadlines builds or validates the active projection
// under the writer gate. A stopped build has no completion marker and can be
// restarted. Existing readers of an unmarked cut continue reading primary D4.
func (db *DB) EnsureVertexTombstoneDeadlines(ctx context.Context) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	snap, err := db.derivedBuildSnapshot(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = snap.Close() }()
	return buildVertexDeadlines(ctx, snap, db.head.active, func(writer *generationWriter) error {
		return db.apply(&writer.batch)
	})
}

// BuildVertexTombstoneDeadlines stages the derived rows for a hidden generation
// after the caller finishes its primary D4 writes. The caller owns and must
// keep those rows unchanged until generation selection.
func (g *Generation) BuildVertexTombstoneDeadlines(ctx context.Context) error {
	return g.Inspect(ctx, func(_, staged GenerationRows) error {
		return buildVertexDeadlines(ctx, staged.snapshot, g.id, func(writer *generationWriter) error {
			return g.applyBatch(ctx, writer)
		})
	})
}

func buildVertexDeadlines(ctx context.Context, snap *tarp.Snapshot, gen uint64, apply func(*generationWriter) error) error {
	ready, err := vertexDeadlineReady(ctx, snap, gen)
	if err != nil {
		return err
	}
	if ready {
		return verifyVertexDeadlines(ctx, snap, gen, false)
	}
	batch := newGenerationBatch(ctx, gen, expiryChunkRows, expiryChunkBytes, apply)
	prefix := vertexDeadlinePrefix(gen, rowcodec.VertexTombstoneDeadlineFamily)
	for key, err := range snap.KeysPrefix(ctx, prefix) {
		if err != nil {
			return err
		}
		batch.Delete(key)
		if err := batch.Err(); err != nil {
			return err
		}
	}
	primary := vertexDeadlinePrefix(gen, byte(VertexTombstone))
	for row, err := range snap.ScanPrefix(ctx, primary) {
		if err != nil {
			return err
		}
		if _, err := rowcodec.VertexTupleCodec.Decode(row.Key); err != nil {
			return fmt.Errorf("%w: invalid Vertex tombstone identity: %w", ErrInvalidRow, err)
		}
		floor, err := decodeFloor(VertexTombstone, row.Value)
		if err != nil {
			return err
		}
		batch.Put(vertexDeadlineKey(gen, row.Key, floor.Expiration), nil)
		if err := batch.Err(); err != nil {
			return err
		}
	}
	// Flush data first. Completion and its starting revision must become
	// visible together, including when the last data chunk filled the batch.
	if err := batch.Flush(); err != nil {
		return err
	}
	if err := stageNextVertexTombstoneRevision(batch, gen, 0); err != nil {
		return err
	}
	batch.Put(prefix, []byte(vertexTombstoneDeadlineMarker))
	return batch.Flush()
}

// Stage secondary edits from a final primary row and its exact writer
// preimage. Distinct primary keys cannot produce the same secondary row.
func stageVertexDeadline(ctx context.Context, snap *tarp.Snapshot, gen uint64, writer Writer, key, value []byte, remove bool) (bool, error) {
	var next, old Floor
	var err error
	if !remove {
		next, err = decodeFloor(VertexTombstone, value)
		if err != nil {
			return false, err
		}
	}
	raw, err := snap.GetContext(ctx, key)
	if err == nil {
		old, err = decodeFloor(VertexTombstone, raw)
	} else if errors.Is(err, tarp.ErrNotFound) {
		err = nil
	}
	if err != nil {
		return false, err
	}
	if old.Expiration.Equal(next.Expiration) {
		return old.HLC != next.HLC, nil
	}
	if !old.Expiration.IsZero() {
		writer.Delete(vertexDeadlineKey(gen, key, old.Expiration))
	}
	if !next.Expiration.IsZero() {
		writer.Put(vertexDeadlineKey(gen, key, next.Expiration), nil)
	}
	return true, nil
}
