package graphstore

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

const sourceRetirementOrderSuffix = rowcodec.HLCSize + rowcodec.SourceIdentitySize

// EdgeSourceRetirementCursor resumes a bounded discovery fold for the same
// selected Source scope and observation time. It owns no read pin.
type EdgeSourceRetirementCursor[K comparable] struct {
	db                   *DB
	rows                 any
	generation, revision uint64
	rawRevision          uint64
	entry                EdgeEntry[K]
	selected             selectedSourceHeader
	at, latestElapsed    time.Time
	after                [sourceRetirementOrderSuffix]byte
	hasAfter             bool
	coverage             bool
	complete             bool
	dangling             bool
	ordered, primary     int
	encodedBytes         uint64
	live                 graph.EdgeSummary
}

// ScanEdgeSourceRetirementPage discovers a reclaimable Edge without holding
// a ReadView across pages. First fold ordered Sources and then verify that
// every primary was covered. A candidate still needs writer-cut validation.
func (r *Rows[K, V]) ScanEdgeSourceRetirementPage(
	ctx context.Context, view *ReadView, entry EdgeEntry[K], at time.Time, cursor *EdgeSourceRetirementCursor[K],
) (reclaimable, more bool, err error) {
	return r.scanEdgeSourceRetirementPage(ctx, view, entry, at, cursor, false)
}

// ScanDanglingEdgeSourceRetirementPage checks complete pair coverage for an
// Edge nominated for dangling collection. Live Sources still count toward
// the debt. The final writer rechecks whether an endpoint is absent or dead.
func (r *Rows[K, V]) ScanDanglingEdgeSourceRetirementPage(
	ctx context.Context, view *ReadView, entry EdgeEntry[K], at time.Time, cursor *EdgeSourceRetirementCursor[K],
) (reclaimable, more bool, err error) {
	return r.scanEdgeSourceRetirementPage(ctx, view, entry, at, cursor, true)
}

// ReclaimableByWeight reports whether a complete proof also satisfies the
// structural weight rule at its observation time.
func (c *EdgeSourceRetirementCursor[K]) ReclaimableByWeight() bool {
	return c.complete && c.live.Reclaimable()
}

func (r *Rows[K, V]) scanEdgeSourceRetirementPage(
	ctx context.Context, view *ReadView, entry EdgeEntry[K], at time.Time, cursor *EdgeSourceRetirementCursor[K], dangling bool,
) (reclaimable, more bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	selected, err := r.edgeSourceScopeOnCut(ctx, view.Snapshot, view.Generation, entry.Key)
	if err != nil {
		return false, false, err
	}
	if !selected.found || selected.header.edge != entry.Edge {
		return false, false, ErrGenerationChanged
	}
	rawRevision := view.db.lastRawRevision.Load()
	if cursor.db == nil {
		if rawRevision > view.Revision {
			return false, false, ErrGenerationChanged
		}
		ready, err := hasSourceOrder(view.Snapshot, view.Generation)
		if err != nil {
			return false, false, err
		}
		if !ready {
			return false, false, fmt.Errorf("%w: Source order missing at Edge retirement cut", ErrInvalidRow)
		}
		*cursor = EdgeSourceRetirementCursor[K]{
			db: view.Database(), rows: r, generation: view.Generation, revision: view.Revision, rawRevision: rawRevision,
			entry: entry, selected: selected.header, at: at, dangling: dangling,
		}
	} else if cursor.db != view.Database() || cursor.rows != r || cursor.generation != view.Generation ||
		!cursor.matchesRevision(view.Revision, rawRevision) || cursor.entry != entry || cursor.selected != selected.header ||
		cursor.dangling != dangling || !cursor.at.Equal(at) {
		return false, false, ErrGenerationChanged
	}

	family, suffixBytes := byte(rowcodec.SourceOrderFamily), sourceRetirementOrderSuffix
	if cursor.coverage {
		family, suffixBytes = rowcodec.SourceFamily, rowcodec.SourceIdentitySize
	}
	prefix, err := selected.prefix(family)
	if err != nil {
		return false, false, err
	}
	bounds := prefixBounds(prefix)
	if cursor.hasAfter {
		bounds = bounds.after(append(prefix[:len(prefix):len(prefix)], cursor.after[:suffixBytes]...), false)
	}
	var primary []byte
	if !cursor.coverage {
		primary = sourceKeyBuffer(prefix)
	}
	fold := edgeSourceFold{now: cursor.at, live: cursor.live}
	fold.visit = func(id SourceID, source Source) error {
		if !cache.IsLiveAt(source.Expiration, cursor.at) &&
			(cursor.latestElapsed.IsZero() || source.Expiration.After(cursor.latestElapsed)) {
			cursor.latestElapsed = source.Expiration
		}
		fold.addSource(source, id.ContribID != [24]byte{})
		return nil
	}
	keys := view.Snapshot.KeysRangeWithAdmission(ctx, bounds.lower, bounds.upper, func(keyBytes int) error {
		if keyBytes != len(prefix)+suffixBytes {
			return fmt.Errorf("%w: invalid retirement Source key size", ErrInvalidRow)
		}
		return nil
	})
	scanned := 0
	for key, err := range keys {
		if err != nil {
			return false, false, err
		}
		if scanned == expiryChunkRows {
			return false, true, nil
		}
		suffix := key[len(prefix):]
		if cursor.coverage {
			if cursor.primary == cursor.ordered {
				return false, false, fmt.Errorf("%w: Source missing from retirement order", ErrInvalidRow)
			}
			cursor.primary++
		} else {
			if cursor.ordered == math.MaxInt {
				return false, false, fmt.Errorf("%w: Source count exceeds the retirement limit", ErrInvalidRow)
			}
			if err := fold.add(ctx, view.Snapshot, primary, suffix, entry.Edge.LastOrdinal, nil); err != nil {
				return false, false, err
			}
			if !dangling && fold.live.Explicit {
				return false, false, nil
			}
			size := uint64(len(key)) + uint64(len(primary)+rowcodec.SourceIdentitySize+sourceSize)
			if size > math.MaxUint64-cursor.encodedBytes {
				return false, false, fmt.Errorf("%w: Source retirement bytes exceed the accounting range", ErrInvalidRow)
			}
			cursor.encodedBytes += size
			cursor.ordered++
			cursor.live = fold.live
		}
		copy(cursor.after[:], suffix)
		cursor.hasAfter = true
		scanned++
	}
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	if !cursor.coverage {
		if !dangling && !cursor.live.Reclaimable() {
			return false, false, nil
		}
		cursor.coverage, cursor.hasAfter = true, false
		return false, true, nil
	}
	if cursor.primary != cursor.ordered {
		return false, false, fmt.Errorf("%w: Source missing from retirement order", ErrInvalidRow)
	}
	cursor.complete = true
	return true, false, nil
}

// The same immutable cut can still finish discovery on its original pin.
// Moving to a newer cut additionally requires a scoped Edge and no raw Update.
func (c *EdgeSourceRetirementCursor[K]) matchesRevision(revision, rawRevision uint64) bool {
	return revision == c.revision || revision > c.revision && c.selected.incarnation != 0 &&
		rawRevision == c.rawRevision
}

type sourceRetirementWriter interface {
	activeSourceWriter
	stageSourceRetirementGeneration(uint64, sourceRetirementSample) error
}

// EdgeEndpointsLiveAt checks each endpoint's header and attachment
// identity without materializing its Vertex value.
func (r *Rows[K, V]) EdgeEndpointsLiveAt(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], at time.Time) (bool, error) {
	for _, endpoint := range [...]K{key.Tail, key.Head} {
		row, found, err := r.GetVertexHeader(ctx, snap, gen, endpoint)
		if err != nil || !found || !cache.IsLiveAt(row.Metadata.Expiration, at) {
			return false, err
		}
	}
	return true, nil
}

// StageProvenEdgeSourceRetirement stages a durable Source debt for the exact
// proved cut. The caller removes the Edge header and stages its topology and
// floor effects in this same commit. A busy slot or stale proof defers this
// retirement without touching the current writer.
func (r *Rows[K, V]) StageProvenEdgeSourceRetirement(
	ctx context.Context, db *DB, snap *tarp.Snapshot, b Writer, gen uint64,
	entry EdgeEntry[K], at time.Time, proof *EdgeSourceRetirementCursor[K],
) (bool, error) {
	// A Source expires at its deadline. The same live set is therefore valid
	// from the last elapsed deadline through, but excluding, the next one.
	if proof == nil || !proof.complete || proof.db != db || proof.rows != r || proof.generation != gen || proof.entry != entry ||
		proof.rawRevision != db.lastRawRevision.Load() ||
		!proof.latestElapsed.IsZero() && at.Before(proof.latestElapsed) ||
		!proof.live.Earliest.IsZero() && !at.Before(proof.live.Earliest) {
		return false, nil
	}
	cut, err := readManifest(func(key []byte) ([]byte, error) { return snap.GetContext(ctx, key) })
	if err != nil || cut.active != gen || cut.revision != db.CommittedRevision() ||
		!proof.matchesRevision(cut.revision, proof.rawRevision) || cut.sourceRetirement != 0 {
		return false, err
	}
	selected, err := r.edgeSourceScopeOnCut(ctx, snap, gen, entry.Key)
	if err != nil || !selected.found || selected.header != proof.selected || selected.header.incarnation == 0 {
		return false, err
	}
	if proof.dangling {
		live, err := r.EdgeEndpointsLiveAt(ctx, snap, gen, entry.Key, at)
		if err != nil || live {
			return false, err
		}
	}
	writer, ok := unwrapGraphWriter(b).(sourceRetirementWriter)
	if !ok {
		return false, fmt.Errorf("%w: Source retirement requires its selected writer", ErrInvalidManifest)
	}
	ownerDB, ownerSnap, ownerGen := writer.sourceWriteCut()
	if ownerDB != db || ownerSnap != snap || ownerGen != gen {
		return false, ErrGenerationChanged
	}
	if proof.ordered == 0 {
		return true, nil
	}
	debt := sourceRetirementDebt{
		edge: selected.pair, incarnation: selected.header.incarnation, lastOrdinal: entry.Edge.LastOrdinal,
		pairs: uint64(proof.ordered), encodedBytes: proof.encodedBytes,
	}
	key, err := sourceRetirementKey(gen)
	if err != nil {
		return false, err
	}
	value, err := debt.encode()
	if err != nil {
		return false, err
	}
	if err := writer.stageSourceRetirementGeneration(gen, debt.sample()); err != nil {
		return false, err
	}
	b.Put(key, value)
	return true, nil
}

// EdgeKeyFollows compares two buckets in the same order as Edges scans them.
func (r *Rows[K, V]) EdgeKeyFollows(gen uint64, key, previous EdgeKey[K]) (bool, error) {
	current, err := r.edgeKey(gen, rowcodec.EdgeFamily, key)
	if err != nil {
		return false, err
	}
	prior, err := r.edgeKey(gen, rowcodec.EdgeFamily, previous)
	return err == nil && bytes.Compare(current, prior) > 0, err
}
