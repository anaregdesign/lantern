package graphstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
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
	_, identity := any(r.rows.keys).(tarp.StringCodec)
	next, stop := iter.Pull2(r.vertexBarriers(ctx, identity))
	defer stop()
	var barrier recoveryVertexBarrier[K]
	var more bool
	advance := func() error {
		var err error
		barrier, err, more = next()
		return err
	}
	emitBarrier := func() error {
		entry := barrier.entry
		if identity {
			key, err := r.rows.decodeFloorKey(VertexBarrier, barrier.raw)
			if err != nil {
				return fmt.Errorf("%w: decode causal key: %w", ErrInvalidRow, err)
			}
			entry.Key = key
		}
		return visitBarrier(entry)
	}
	if err := advance(); err != nil {
		return err
	}
	for vertex, err := range r.rows.verifiedVertexRecords(ctx, r.cut.snapshot, r.cut.generation) {
		if err != nil {
			return err
		}
		matched := false
		if more {
			var vertexKey string
			if !identity {
				vertexKey, err = r.rows.encodeKey(vertex.entry.Key)
				if err != nil {
					return err
				}
			}
			for more && !matched {
				var cmp int
				if identity {
					cmp = bytes.Compare(barrier.raw[graphImageFamilyOffset+1:], vertex.ordered)
				} else {
					cmp = strings.Compare(barrier.key, vertexKey)
				}
				if cmp > 0 {
					break
				}
				matched = cmp == 0
				if err := emitBarrier(); err != nil {
					return err
				}
				if err := advance(); err != nil {
					return err
				}
			}
		}
		if err := visitVertex(vertex.entry, matched); err != nil {
			return err
		}
	}
	for more {
		if err := emitBarrier(); err != nil {
			return err
		}
		if err := advance(); err != nil {
			return err
		}
	}
	return ctx.Err()
}

type recoveryVertexBarrier[K comparable] struct {
	entry FloorEntry[K]
	raw   []byte
	key   string
}

func (r RecoveryRows[K, V]) vertexBarriers(ctx context.Context, identity bool) iter.Seq2[recoveryVertexBarrier[K], error] {
	return func(yield func(recoveryVertexBarrier[K], error) bool) {
		var zero recoveryVertexBarrier[K]
		if !identity {
			for entry, err := range r.FloorsOfKind(ctx, VertexBarrier) {
				if err != nil {
					yield(zero, err)
					return
				}
				key, err := r.rows.encodeKey(entry.Key.Key)
				if !yield(recoveryVertexBarrier[K]{entry: entry, key: key}, err) || err != nil {
					return
				}
			}
			return
		}
		prefix, err := rowcodec.FamilyPrefix(r.cut.generation, byte(VertexBarrier))
		if err != nil {
			yield(zero, err)
			return
		}
		for row, err := range scanFloorRows(ctx, r.cut.snapshot, prefix) {
			if err != nil {
				yield(zero, err)
				return
			}
			// Canonical ordered fields preserve logical string order, so the
			// lookahead need not decode its key until the visitor consumes it.
			if err := rowcodec.ValidateVertexKeyField(row.Key[len(prefix):]); err != nil {
				yield(zero, fmt.Errorf("decode causal key: %w", err))
				return
			}
			floor, err := decodeFloor(VertexBarrier, row.Value)
			if err != nil {
				yield(zero, err)
				return
			}
			if !yield(recoveryVertexBarrier[K]{entry: FloorEntry[K]{Floor: floor}, raw: row.Key}, nil) {
				return
			}
		}
	}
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

// VerifyEmptyUnorderedEdgeStorage allows an active cut with no Edge state
// to recover before it has an order marker. A staged cut requires the marker.
func (r RecoveryRows[K, V]) VerifyEmptyUnorderedEdgeStorage(ctx context.Context) error {
	if r.cut.hidden {
		return fmt.Errorf("%w: staged graph requires Source order", ErrInvalidRow)
	}
	for _, family := range []byte{rowcodec.EdgeFamily, rowcodec.SourceFamily, rowcodec.SourceOrderFamily} {
		prefix, err := rowcodec.FamilyPrefix(r.cut.generation, family)
		if err != nil {
			return err
		}
		for _, err := range r.cut.snapshot.KeysPrefix(ctx, prefix) {
			if err != nil {
				return err
			}
			return fmt.Errorf("%w: Edge recovery requires certified Source order", ErrInvalidRow)
		}
	}
	return ctx.Err()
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
