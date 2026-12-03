package graphstore

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
)

// RecoveryRows reads graph recovery inputs from one selected generation. It
// borrows the snapshot from DB.Read or Generation.Inspect for its lifetime.
type RecoveryRows[K comparable, V any] struct {
	rows *Rows[K, V]
	cut  GenerationRows
}

// Recovery binds the graph codec and immutable cut without opening the
// active database, building indexes or reclaiming expired rows.
func (r *Rows[K, V]) Recovery(cut GenerationRows) RecoveryRows[K, V] {
	return RecoveryRows[K, V]{rows: r, cut: cut}
}

// Vertices verifies paired payload/metadata rows before decoding each Vertex.
// Physical rows retain their HLC and expiration, including elapsed deadlines.
func (r RecoveryRows[K, V]) Vertices(ctx context.Context) iter.Seq2[VertexEntry[K, V], error] {
	return r.rows.VerifiedVertices(ctx, r.cut.snapshot, r.cut.generation)
}

// VisitVerticesWithBarriers merges the verified Vertex stream with permanent
// Vertex floors. Each floor is visited once, before its matching Vertex, and
// the Vertex visitor learns whether the same key has a floor. The streams
// share one cut and retain only the current records.
func (r RecoveryRows[K, V]) VisitVerticesWithBarriers(ctx context.Context, visitVertex func(VertexEntry[K, V], bool) error, visitBarrier func(FloorEntry[K]) error) error {
	return r.VisitSizedVerticesWithBarriers(ctx, func(row VertexEntry[K, V], _ int, hasBarrier bool) error {
		return visitVertex(row, hasBarrier)
	}, visitBarrier)
}

// VisitSizedVerticesWithBarriers includes the exact encoded payload length
// from the verified primary, without re-encoding or retaining that payload.
func (r RecoveryRows[K, V]) VisitSizedVerticesWithBarriers(ctx context.Context, visitVertex func(VertexEntry[K, V], int, bool) error, visitBarrier func(FloorEntry[K]) error) error {
	next, stop := iter.Pull2(r.FloorsOfKind(ctx, VertexBarrier))
	defer stop()
	var barrier FloorEntry[K]
	var barrierKey string
	var more bool
	advance := func() error {
		var err error
		barrier, err, more = next()
		if err != nil || !more {
			return err
		}
		barrierKey, err = r.rows.encodeKey(barrier.Key.Key)
		return err
	}
	if err := advance(); err != nil {
		return err
	}
	for raw, err := range r.rows.VerifiedVertexBytes(ctx, r.cut.snapshot, r.cut.generation) {
		if err != nil {
			return err
		}
		vertex, err := r.rows.DecodeVertexBytes(raw.Key, raw.Vertex)
		if err != nil {
			return err
		}
		v := VertexEntry[K, V]{Key: raw.Key, Vertex: vertex}
		matched := false
		if more {
			vertexKey, err := r.rows.encodeKey(v.Key)
			if err != nil {
				return err
			}
			for more && !matched {
				cmp := strings.Compare(barrierKey, vertexKey)
				if cmp > 0 {
					break
				}
				matched = cmp == 0
				if err := visitBarrier(barrier); err != nil {
					return err
				}
				if err := advance(); err != nil {
					return err
				}
			}
		}
		if err := visitVertex(v, len(raw.Vertex.Value), matched); err != nil {
			return err
		}
	}
	for more {
		if err := visitBarrier(barrier); err != nil {
			return err
		}
		if err := advance(); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// HasSourceOrder reports whether this cut supports ordered recovery.
func (r RecoveryRows[K, V]) HasSourceOrder() (bool, error) {
	return hasSourceOrder(r.cut.snapshot, r.cut.generation)
}

// Edges streams live and retained Source summaries at now. It requires the
// Source-order marker. Exhaust the sequence to verify complete Source coverage.
func (r RecoveryRows[K, V]) Edges(ctx context.Context, now time.Time) iter.Seq2[EdgeRecoverySummary[K], error] {
	return r.rows.EdgeRecoverySummaries(ctx, r.cut.snapshot, r.cut.generation, now)
}

// LegacyEdgeBuckets reads the original per-bucket representation on the
// active cut that predates its ordered projection. A hidden generation must
// supply the verifiable Source order and cannot use this unbounded fallback.
func (r RecoveryRows[K, V]) LegacyEdgeBuckets(ctx context.Context) iter.Seq2[EdgeBucket[K], error] {
	if r.cut.hidden {
		return func(yield func(EdgeBucket[K], error) bool) {
			yield(EdgeBucket[K]{}, fmt.Errorf("%w: a staged graph requires Source order", ErrInvalidRow))
		}
	}
	return r.rows.EdgeBuckets(ctx, r.cut.snapshot, r.cut.generation, "")
}

// Floors streams all causal barriers and tombstones, including expired rows.
func (r RecoveryRows[K, V]) Floors(ctx context.Context) iter.Seq2[FloorEntry[K], error] {
	return r.rows.Floors(ctx, r.cut.snapshot, r.cut.generation)
}

// FloorsOfKind streams one retained causal family from the pinned cut.
func (r RecoveryRows[K, V]) FloorsOfKind(ctx context.Context, kind FloorKind) iter.Seq2[FloorEntry[K], error] {
	return r.rows.FloorsOfKind(ctx, r.cut.snapshot, r.cut.generation, kind)
}

// GetFloor reads one causal record from the bound generation.
func (r RecoveryRows[K, V]) GetFloor(key FloorKey[K]) (Floor, bool, error) {
	return r.rows.GetFloor(r.cut.snapshot, r.cut.generation, key)
}

// EdgeCausalFloors reads the D3 and D4 preimages from this recovery cut.
func (r RecoveryRows[K, V]) EdgeCausalFloors(ctx context.Context, key EdgeKey[K]) (EdgeCausalFloors, error) {
	return r.rows.ReadEdgeCausalFloors(ctx, r.cut, key)
}

// OldestVertexTombstoneDeadline reports the exact minimum on this recovery
// cut and whether the ordered tombstone projection has been certified.
func (r RecoveryRows[K, V]) OldestVertexTombstoneDeadline(ctx context.Context) (time.Time, bool, error) {
	return r.cut.OldestVertexTombstoneDeadline(ctx)
}

// GetVertexMetadata reads liveness and HLC without hydrating the payload.
func (r RecoveryRows[K, V]) GetVertexMetadata(key K) (VertexMetadata, bool, error) {
	return r.rows.GetVertexMetadata(r.cut.snapshot, r.cut.generation, key)
}

// GetTopologyStats reads the topology census on this recovery cut.
func (r RecoveryRows[K, V]) GetTopologyStats() (TopologyStats, bool, error) {
	return r.rows.GetTopologyStats(r.cut.snapshot, r.cut.generation)
}

// GetTopologyDegree reads endpoint incidence on this recovery cut.
func (r RecoveryRows[K, V]) GetTopologyDegree(key K) (TopologyDegree, error) {
	return r.rows.GetTopologyDegree(r.cut.snapshot, r.cut.generation, key)
}

// ExpiredVertices streams elapsed Vertex metadata from a verified cut.
// Replacing a payload does not require reading or decoding its prior value.
func (r RecoveryRows[K, V]) ExpiredVertices(ctx context.Context, now time.Time) iter.Seq2[VertexExpiry[K], error] {
	return func(yield func(VertexExpiry[K], error) bool) {
		var zero VertexExpiry[K]
		prefix, err := rowcodec.FamilyPrefix(r.cut.generation, rowcodec.VertexMetadataFamily)
		if err != nil {
			yield(zero, err)
			return
		}
		bounds := prefixBounds(prefix)
		for row, err := range r.cut.snapshot.ScanRange(ctx, bounds.lower, bounds.upper) {
			if err != nil {
				yield(zero, err)
				return
			}
			expiration, stamp, err := parseVertexProjection(row.Value)
			if err != nil {
				yield(zero, err)
				return
			}
			if expiration.IsZero() || now.Before(expiration) {
				continue
			}
			key, err := r.rows.decodeVertexKey(row.Key)
			if err != nil {
				yield(zero, err)
				return
			}
			if !yield(VertexExpiry[K]{Key: key, Metadata: VertexMetadata{Expiration: expiration, HLC: stamp}}, nil) {
				return
			}
		}
	}
}

// EdgeHeaders reads each physical Edge header from the pinned cut.
func (r RecoveryRows[K, V]) EdgeHeaders(ctx context.Context) iter.Seq2[EdgeEntry[K], error] {
	return r.rows.Edges(ctx, r.cut.snapshot, r.cut.generation, "", "", nil, false)
}

// GetEdge reads one physical Edge header from the bound cut.
func (r RecoveryRows[K, V]) GetEdge(edge EdgeKey[K]) (Edge, bool, error) {
	return r.rows.GetEdge(r.cut.snapshot, r.cut.generation, edge)
}

// SummarizeEdgeSources obtains the canonical fold from this pinned cut
// without materializing the Edge's Source set.
func (r RecoveryRows[K, V]) SummarizeEdgeSources(ctx context.Context, key EdgeKey[K], edge Edge, now time.Time) (EdgeRecoverySummary[K], error) {
	return r.rows.SummarizeEdgeSources(ctx, r.cut.snapshot, r.cut.generation, key, edge, now, nil)
}

// GetSource reads one exact Source identity from the bound cut.
func (r RecoveryRows[K, V]) GetSource(edge EdgeKey[K], id SourceID) (Source, bool, error) {
	return r.rows.GetSource(r.cut.snapshot, r.cut.generation, edge, id)
}

// Sources reads the physical identities of an Edge one Source at a time.
func (r RecoveryRows[K, V]) Sources(ctx context.Context, edge EdgeKey[K]) iter.Seq2[SourceEntry, error] {
	return r.rows.Sources(ctx, r.cut.snapshot, r.cut.generation, edge)
}

// OrderedSources reads a retained bucket in its certified fold order.
func (r RecoveryRows[K, V]) OrderedSources(ctx context.Context, key EdgeKey[K], edge Edge) iter.Seq2[SourceEntry, error] {
	return func(yield func(SourceEntry, error) bool) {
		ready, err := r.HasSourceOrder()
		if err == nil && !ready {
			err = ErrInvalidRow
		}
		if err != nil {
			yield(SourceEntry{}, err)
			return
		}
		stopped := errors.New("stop ordered recovery Source scan")
		err = r.rows.scanOrderedEdgeSources(ctx, r.cut.snapshot, r.cut.generation, key, edge.LastOrdinal, nil, &edgeSourceFold{
			visit: func(id SourceID, source Source) error {
				if !yield(SourceEntry{ID: id, Source: source}, nil) {
					return stopped
				}
				return nil
			},
		})
		if err != nil && err != stopped {
			yield(SourceEntry{}, err)
		}
	}
}
