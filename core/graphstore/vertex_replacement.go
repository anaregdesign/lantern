package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"iter"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// CompareGraphVertexReplacementShape compares cuts borrowed from InspectBase.
// The caller must supply a verified hidden graph normalized at the application
// time. Vertex payloads and nonzero HLCs may change. Vertex identities, deadlines,
// clock membership, and all other Graph record keys and values must stay exact.
func (r *Rows[K, V]) CompareGraphVertexReplacementShape(ctx context.Context, active, staged GenerationRows, at time.Time) (bool, error) {
	return r.compareGraphVertexReplacementShape(ctx, active, staged, at, nil)
}

// CompareGraphVertexReplacementWithSourceAppends also admits the same bounded
// permanent Source pairs as CompareGraphSourceAppends. The caller must own
// protected Edge provenance and certify the active projection independently.
func (r *Rows[K, V]) CompareGraphVertexReplacementWithSourceAppends(
	ctx context.Context, active, staged GenerationRows, at time.Time,
) (map[EdgeKey[K]]int, bool, error) {
	// The comparison checks cut validity before the insertion proof uses ID.
	if staged.generationCut == nil {
		return nil, false, ctx.Err()
	}
	return r.compareWithGraphSourceAppends(staged.ID(), func(inserts *GraphSourceInsertions) (bool, error) {
		return r.compareGraphVertexReplacementShape(ctx, active, staged, at, inserts)
	})
}

func (r *Rows[K, V]) compareGraphVertexReplacementShape(
	ctx context.Context, active, staged GenerationRows, at time.Time, inserts *GraphSourceInsertions,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if at.IsZero() || active.generationCut == nil || staged.generationCut == nil ||
		active.snapshot == nil || active.snapshot != staged.snapshot || active.generation == staged.generation ||
		active.hidden || !staged.hidden {
		return false, nil
	}
	next, stop := iter.Pull2(r.verifiedVertexRecords(ctx, staged.snapshot, staged.generation))
	defer stop()
	for old, err := range r.verifiedVertexRecords(ctx, active.snapshot, active.generation) {
		if err != nil {
			return false, err
		}
		replacement, err, more := next()
		if err != nil {
			return false, err
		}
		if !more || !bytes.Equal(old.encodedKey, replacement.encodedKey) {
			return false, ctx.Err()
		}
		before, after := old.entry.Vertex, replacement.entry.Vertex
		if !before.Expiration.Equal(after.Expiration) ||
			(!after.Expiration.IsZero() && !after.Expiration.After(at)) ||
			(before.HLC == (hlc.Timestamp{})) != (after.HLC == (hlc.Timestamp{})) {
			return false, ctx.Err()
		}
		if !bytes.Equal(before.Value, after.Value) {
			if _, err := r.decodeVertexValue(replacement.entry.Key, after.Expiration, after.Value); err != nil {
				return false, err
			}
		}
	}
	if _, err, more := next(); err != nil {
		return false, err
	} else if more {
		return false, ctx.Err()
	}
	return compareGraphRecords(ctx, staged.nonVertexGraphRecords(ctx), active.nonVertexGraphRecords(ctx), inserts, nil)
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
