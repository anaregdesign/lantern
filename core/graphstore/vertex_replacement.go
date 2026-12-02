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
	maxSnapshotVertexDescriptorChanges  = 512
	maxSnapshotVertexDescriptorKeyBytes = 4 << 20
)

// GraphVertexReplacement proves the existing live Vertex descriptors can be
// kept, with bounded deadline updates and isolated live insertions.
type GraphVertexReplacement[K comparable] struct {
	expirations []cache.ColdExpirationChange[K]
	insertions  []SnapshotVertexInsertion[K]
}

// SnapshotVertexInsertion carries the cold membership needed after selection.
// The payload and HLC stay owned by the selected generation.
type SnapshotVertexInsertion[K comparable] struct {
	Key        K
	Expiration time.Time
	Clocked    bool
}

// ExpirationChanges returns nil when the current deadlines can be kept.
func (r *GraphVertexReplacement[K]) ExpirationChanges() iter.Seq[cache.ColdExpirationChange[K]] {
	if len(r.expirations) == 0 {
		return nil
	}
	return slices.Values(r.expirations)
}

// VertexInsertions returns nil when no new descriptor is needed.
func (r *GraphVertexReplacement[K]) VertexInsertions() iter.Seq[SnapshotVertexInsertion[K]] {
	if len(r.insertions) == 0 {
		return nil
	}
	return slices.Values(r.insertions)
}

// CompareGraphVertexReplacementShape compares cuts borrowed from InspectBase.
// The caller must supply a verified hidden graph normalized at the application
// time. Existing Vertex identities, liveness and clock membership must remain
// intact. A new identity must be live, isolated and free of Vertex floors.
// All non-Vertex records must stay exact. A nil plan leaves ordinary recovery available.
func (r *Rows[K, V]) CompareGraphVertexReplacementShape(ctx context.Context, active, staged GenerationRows, at time.Time) (*GraphVertexReplacement[K], error) {
	return r.compareGraphVertexReplacementShape(ctx, active, staged, at, nil)
}

// CompareGraphVertexReplacementWithSourceAppends also admits the same bounded
// live Source pairs as CompareGraphSourceAppends. The caller must own
// protected Edge provenance and certify the active projection independently.
func (r *Rows[K, V]) CompareGraphVertexReplacementWithSourceAppends(
	ctx context.Context, active, staged GenerationRows, at time.Time,
) (map[EdgeKey[K]]int, *GraphVertexReplacement[K], error) {
	// The comparison checks cut validity before the insertion proof uses ID.
	if staged.generationCut == nil {
		return nil, nil, ctx.Err()
	}
	var plan *GraphVertexReplacement[K]
	counts, matched, err := r.compareWithGraphSourceAppends(staged.ID(), at, nil, func(inserts *GraphSourceInsertions) (bool, error) {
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
	var keyBytes int
	reserve := func(encodedKey []byte) bool {
		if len(plan.expirations)+len(plan.insertions) == maxSnapshotVertexDescriptorChanges ||
			len(encodedKey) > maxSnapshotVertexDescriptorKeyBytes-keyBytes {
			return false
		}
		keyBytes += len(encodedKey)
		return true
	}
	next, stop := iter.Pull2(r.verifiedVertexRecords(ctx, active.snapshot, active.generation))
	defer stop()
	old, err, more := next()
	if err != nil {
		return nil, err
	}
	for replacement, err := range r.verifiedVertexRecords(ctx, staged.snapshot, staged.generation) {
		if err != nil {
			return nil, err
		}
		after := replacement.entry.Vertex
		if !cache.IsLiveAt(after.Expiration, at) {
			return nil, ctx.Err()
		}
		order := -1
		if more {
			order = bytes.Compare(replacement.encodedKey, old.encodedKey)
		}
		if order > 0 {
			return nil, ctx.Err()
		}
		if order < 0 {
			if !reserve(replacement.encodedKey) {
				return nil, ctx.Err()
			}
			key, err := r.encodeKey(replacement.entry.Key)
			if err != nil {
				return nil, err
			}
			if !bytes.Equal(appendRowKeyString(nil, key), replacement.encodedKey) {
				return nil, ErrInvalidRow
			}
			isolated, err := staged.isolatedVertex(ctx, replacement.encodedKey)
			if err != nil || !isolated {
				return nil, err
			}
			if _, err := r.decodeVertexValue(replacement.entry.Key, after.Expiration, after.Value); err != nil {
				return nil, err
			}
			plan.insertions = append(plan.insertions, SnapshotVertexInsertion[K]{
				Key: replacement.entry.Key, Expiration: after.Expiration, Clocked: after.HLC != (hlc.Timestamp{}),
			})
			continue
		}
		before := old.entry.Vertex
		if !cache.IsLiveAt(before.Expiration, at) || (before.HLC == (hlc.Timestamp{})) != (after.HLC == (hlc.Timestamp{})) {
			return nil, ctx.Err()
		}
		expirationChanged := !before.Expiration.Equal(after.Expiration)
		if expirationChanged {
			if !reserve(replacement.encodedKey) {
				return nil, ctx.Err()
			}
			plan.expirations = append(plan.expirations, cache.ColdExpirationChange[K]{
				Key: replacement.entry.Key, Before: before.Expiration, After: after.Expiration,
			})
		}
		if expirationChanged || !bytes.Equal(before.Value, after.Value) {
			if _, err := r.decodeVertexValue(replacement.entry.Key, after.Expiration, after.Value); err != nil {
				return nil, err
			}
		}
		old, err, more = next()
		if err != nil {
			return nil, err
		}
	}
	if more {
		return nil, ctx.Err()
	}
	matched, err := compareGraphRecords(ctx, staged.nonVertexGraphRecords(ctx), active.nonVertexGraphRecords(ctx), inserts, nil)
	if !matched || err != nil {
		return nil, err
	}
	return &plan, nil
}

// Check physical adjacency in both directions, including dangling and empty
// Edges. The complete non-Vertex comparison extends the staged absence proof
// to the predecessor. A topology row or a retained Vertex floor also owns
// state that this insertion plan cannot change.
func (v GenerationRows) isolatedVertex(ctx context.Context, encodedKey []byte) (bool, error) {
	for _, family := range [...]byte{edgeFamily, incomingEdgeFamily, topologyFamily, byte(VertexBarrier), byte(VertexTombstone)} {
		prefix := binary.BigEndian.AppendUint64([]byte{graphDomain}, v.generation)
		prefix = append(append(prefix, family), encodedKey...)
		lower, upper := tarp.PrefixRange(prefix)
		for _, err := range v.snapshot.KeysRange(ctx, lower, upper) {
			return false, err
		}
	}
	return true, ctx.Err()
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
