package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"iter"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
)

// CompareGraphVertexReplacementShape compares cuts borrowed from InspectBase.
// The caller must supply a verified hidden graph normalized at the application
// time. Vertex payloads and nonzero HLCs may change. Vertex identities, deadlines,
// clock membership, and all other Graph record keys and values must stay exact.
func (r *Rows[K, V]) CompareGraphVertexReplacementShape(ctx context.Context, active, staged GenerationRows, at time.Time) (bool, error) {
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
	return active.equalNonVertexGraphRecords(ctx, staged)
}

// The Vertex and metadata ranges were verified together above. Comparing the
// other ranges preserves the exact Edges, Sources, floors and projections
// from the normalized staged cut without rereading Vertex payloads.
func (v GenerationRows) equalNonVertexGraphRecords(ctx context.Context, other GenerationRows) (bool, error) {
	leftBounds, rightBounds := v.nonVertexGraphBounds(), other.nonVertexGraphBounds()
	const prefixSize = 1 + 8
	for i, left := range leftBounds {
		right := rightBounds[i]
		match, err := func() (bool, error) {
			next, stop := iter.Pull2(other.snapshot.ScanRange(ctx, right.lower, right.upper))
			defer stop()
			for row, err := range v.snapshot.ScanRange(ctx, left.lower, left.upper) {
				if err != nil {
					return false, err
				}
				peer, err, more := next()
				if err != nil {
					return false, err
				}
				if !more || !bytes.Equal(row.Key[prefixSize:], peer.Key[prefixSize:]) || !bytes.Equal(row.Value, peer.Value) {
					return false, ctx.Err()
				}
			}
			_, err, more := next()
			return !more, err
		}()
		if !match || err != nil {
			return false, err
		}
	}
	return true, ctx.Err()
}

func (v GenerationRows) nonVertexGraphBounds() [2]scanBounds {
	prefix := binary.BigEndian.AppendUint64([]byte{graphDomain}, v.generation)
	family := func(id byte) []byte { return append(append([]byte(nil), prefix...), id) }
	return [2]scanBounds{
		{family(edgeFamily), family(vertexMetadataFamily)},
		{family(incomingEdgeFamily), prefixBounds(prefix).upper},
	}
}
