package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"iter"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

const (
	maxSnapshotVertexExpirationChanges  = 512
	maxSnapshotVertexExpirationKeyBytes = 4 << 20
)

// GraphVertexReplacement proves unchanged descriptor membership, with a
// bounded plan for live expiration changes on existing keys.
type GraphVertexReplacement[K comparable] struct {
	expirations []cache.ColdExpirationChange[K]
}

// ExpirationChanges returns nil when the current deadlines can be kept.
func (r *GraphVertexReplacement[K]) ExpirationChanges() iter.Seq[cache.ColdExpirationChange[K]] {
	if len(r.expirations) == 0 {
		return nil
	}
	return slices.Values(r.expirations)
}

// CompareGraphVertexReplacementShape compares cuts borrowed from InspectBase.
// The caller must supply a verified hidden graph normalized at the application
// time. Vertex identities, liveness, clock membership and all other Graph
// records must stay exact. A nil plan leaves ordinary recovery available.
func (r *Rows[K, V]) CompareGraphVertexReplacementShape(ctx context.Context, active, staged GenerationRows, at time.Time) (*GraphVertexReplacement[K], error) {
	return r.compareGraphVertexReplacementShape(ctx, active, staged, at, nil)
}

// CompareGraphVertexReplacementWithSourceAppends also admits the same bounded
// permanent Source pairs as CompareGraphSourceAppends. The caller must own
// protected Edge provenance and certify the active projection independently.
func (r *Rows[K, V]) CompareGraphVertexReplacementWithSourceAppends(
	ctx context.Context, active, staged GenerationRows, at time.Time,
) (map[EdgeKey[K]]int, *GraphVertexReplacement[K], error) {
	// The comparison checks cut validity before the insertion proof uses ID.
	if staged.generationCut == nil {
		return nil, nil, ctx.Err()
	}
	var plan *GraphVertexReplacement[K]
	counts, matched, err := r.compareWithGraphSourceAppends(staged.ID(), func(inserts *GraphSourceInsertions) (bool, error) {
		var err error
		plan, err = r.compareGraphVertexReplacementShape(ctx, active, staged, at, inserts)
		return plan != nil, err
	})
	if !matched || err != nil {
		return nil, nil, err
	}
	return counts, plan, nil
}

func (r *Rows[K, V]) compareGraphVertexReplacementShape(
	ctx context.Context, active, staged GenerationRows, at time.Time, inserts *GraphSourceInsertions,
) (*GraphVertexReplacement[K], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if at.IsZero() || active.generationCut == nil || staged.generationCut == nil ||
		active.snapshot == nil || active.snapshot != staged.snapshot || active.generation == staged.generation ||
		active.hidden || !staged.hidden {
		return nil, nil
	}
	var plan GraphVertexReplacement[K]
	var expirationKeyBytes int
	next, stop := iter.Pull2(r.verifiedVertexRecords(ctx, staged.snapshot, staged.generation))
	defer stop()
	for old, err := range r.verifiedVertexRecords(ctx, active.snapshot, active.generation) {
		if err != nil {
			return nil, err
		}
		replacement, err, more := next()
		if err != nil {
			return nil, err
		}
		if !more || !bytes.Equal(old.encodedKey, replacement.encodedKey) {
			return nil, ctx.Err()
		}
		before, after := old.entry.Vertex, replacement.entry.Vertex
		if !cache.IsLiveAt(before.Expiration, at) || !cache.IsLiveAt(after.Expiration, at) ||
			(before.HLC == (hlc.Timestamp{})) != (after.HLC == (hlc.Timestamp{})) {
			return nil, ctx.Err()
		}
		expirationChanged := !before.Expiration.Equal(after.Expiration)
		if expirationChanged {
			keyBytes := len(replacement.encodedKey)
			if len(plan.expirations) == maxSnapshotVertexExpirationChanges || keyBytes > maxSnapshotVertexExpirationKeyBytes-expirationKeyBytes {
				return nil, ctx.Err()
			}
			expirationKeyBytes += keyBytes
			plan.expirations = append(plan.expirations, cache.ColdExpirationChange[K]{
				Key: replacement.entry.Key, Before: before.Expiration, After: after.Expiration,
			})
		}
		if expirationChanged || !bytes.Equal(before.Value, after.Value) {
			if _, err := r.decodeVertexValue(replacement.entry.Key, after.Expiration, after.Value); err != nil {
				return nil, err
			}
		}
	}
	if _, err, more := next(); err != nil {
		return nil, err
	} else if more {
		return nil, ctx.Err()
	}
	matched, err := compareGraphRecords(ctx, staged.nonVertexGraphRecords(ctx), active.nonVertexGraphRecords(ctx), inserts, nil)
	if !matched || err != nil {
		return nil, err
	}
	return &plan, nil
}

// The Vertex and metadata ranges were already verified as pairs. Visit the
// remaining ranges in one key order, including Source primary and order
// families on opposite sides of the Vertex metadata.
func (v GenerationRows) nonVertexGraphRecords(ctx context.Context) iter.Seq2[tarp.Entry, error] {
	return func(yield func(tarp.Entry, error) bool) {
		for _, bounds := range v.nonVertexGraphBounds() {
			for row, err := range v.snapshot.ScanRange(ctx, bounds.lower, bounds.upper) {
				if !yield(row, err) || err != nil {
					return
				}
			}
		}
	}
}

func (v GenerationRows) nonVertexGraphBounds() [2]scanBounds {
	prefix := binary.BigEndian.AppendUint64([]byte{graphDomain}, v.generation)
	family := func(id byte) []byte { return append(append([]byte(nil), prefix...), id) }
	return [2]scanBounds{
		{family(edgeFamily), family(vertexMetadataFamily)},
		{family(incomingEdgeFamily), prefixBounds(prefix).upper},
	}
}
