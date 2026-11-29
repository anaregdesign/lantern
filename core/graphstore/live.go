package graphstore

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/tarp"
)

// VertexAt reads through one pinned cut, keeping a live nil value distinct
// from an absent or expired vertex.
func (r *Rows[K, V]) VertexAt(snap *tarp.Snapshot, generation uint64, key K, now time.Time) (V, bool, error) {
	return r.VertexAtWithReadCharge(snap, generation, key, now, nil)
}

// VertexAtWithReadCharge calls charge with encoded key/value bytes before
// decoding each stored row. A missing key charges its probe.
func (r *Rows[K, V]) VertexAtWithReadCharge(snap *tarp.Snapshot, generation uint64, key K, now time.Time, charge func(int) error) (V, bool, error) {
	var zero V
	physical, err := r.vertexKey(generation, vertexFamily, key)
	if err != nil {
		return zero, false, err
	}
	v, found, err := readChargedRow(snap, physical, func(data []byte) (Vertex[V], error) { return r.decodeVertex(key, data) }, charge)
	if err != nil || !found || !cache.IsLiveAt(v.Expiration, now) {
		return zero, false, err
	}
	return v.Value, true, nil
}

// HasVertexAt checks TTL from the row header without decoding the application
// payload. It is used for keys-only scans and edge endpoint liveness.
func (r *Rows[K, V]) HasVertexAt(snap *tarp.Snapshot, gen uint64, key K, now time.Time) (bool, error) {
	return r.HasVertexAtWithReadCharge(snap, gen, key, now, nil)
}

// HasVertexAtWithReadCharge charges only the Vertex metadata lookup.
func (r *Rows[K, V]) HasVertexAtWithReadCharge(snap *tarp.Snapshot, gen uint64, key K, now time.Time, charge func(int) error) (bool, error) {
	physical, err := r.vertexKey(gen, vertexMetadataFamily, key)
	if err != nil {
		return false, err
	}
	expiry, found, err := readChargedRow(snap, physical, func(data []byte) (time.Time, error) {
		deadline, _, err := parseVertexProjection(data)
		return deadline, err
	}, charge)
	return found && cache.IsLiveAt(expiry, now), err
}

type EdgeDetail struct {
	Weight     float32
	Expiration time.Time
	Found      bool
}

// EdgeAt folds only this bucket's live sources and requires both endpoints in
// the same snapshot. Replicated weights sum in deterministic HLC/identity
// order; zero-HLC, zero-ID local events retain their insertion order.
func (r *Rows[K, V]) EdgeAt(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], now time.Time) (EdgeDetail, error) {
	return r.EdgeAtWithReadCharge(ctx, snap, gen, key, now, nil)
}

// EdgeAtWithReadCharge charges endpoint probes, the Edge header and every
// canonical Source row, including expired ones. The ordered lookup uses one
// smaller derived key per Source in addition to the charged canonical row.
func (r *Rows[K, V]) EdgeAtWithReadCharge(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], now time.Time, charge func(int) error) (EdgeDetail, error) {
	if err := ctx.Err(); err != nil {
		return EdgeDetail{}, err
	}
	found, err := r.HasVertexAtWithReadCharge(snap, gen, key.Tail, now, charge)
	if err != nil || !found {
		return EdgeDetail{}, err
	}
	return r.EdgeAtFromLiveEndpoint(ctx, snap, gen, key, key.Tail, now, charge)
}

// EdgeAtFromLiveEndpoint reads a neighbor of an endpoint already observed
// live on this snapshot, generation and time. It checks the other endpoint
// and charges the header and all canonical sources on the same cut.
func (r *Rows[K, V]) EdgeAtFromLiveEndpoint(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], live K, now time.Time, charge func(int) error) (EdgeDetail, error) {
	var result EdgeDetail
	if err := ctx.Err(); err != nil {
		return result, err
	}
	other := key.Head
	if live != key.Tail {
		if live != key.Head {
			return result, fmt.Errorf("%w: live Vertex is not an Edge endpoint", ErrInvalidRow)
		}
		other = key.Tail
	}
	if other != live {
		found, err := r.HasVertexAtWithReadCharge(snap, gen, other, now, charge)
		if err != nil || !found {
			return result, err
		}
	}
	physical, err := r.edgeKey(gen, edgeFamily, key)
	if err != nil {
		return result, err
	}
	edge, found, err := readChargedRow(snap, physical, decodeEdge, charge)
	if err != nil || !found {
		return result, err
	}
	summary, err := r.liveSourceSummary(ctx, snap, gen, key, edge, now, charge, false)
	return sourceDetail(summary), err
}

// LiveSourceSummary folds the sources in one pinned header at now, independent
// of endpoint liveness. A caller that already certified the source order
// requires its marker on the pinned cut, keeping that fold bounded.
func (r *Rows[K, V]) LiveSourceSummary(ctx context.Context, snap *tarp.Snapshot, gen uint64, edge EdgeEntry[K], now time.Time, requireOrder bool) (graph.EdgeSummary, error) {
	return r.liveSourceSummary(ctx, snap, gen, edge.Key, edge.Edge, now, nil, requireOrder)
}

func (r *Rows[K, V]) liveSourceSummary(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], edge Edge, now time.Time, charge func(int) error, requireOrder bool) (graph.EdgeSummary, error) {
	ordered, err := hasSourceOrder(snap, gen)
	if err != nil {
		return graph.EdgeSummary{}, err
	}
	if ordered {
		return r.foldOrderedSources(ctx, snap, gen, key, edge, now, charge)
	}
	if requireOrder {
		return graph.EdgeSummary{}, fmt.Errorf("%w: missing certified Source order", ErrInvalidRow)
	}
	var sources []SourceEntry
	for entry, err := range r.sources(ctx, snap, gen, key, charge) {
		if err != nil {
			return graph.EdgeSummary{}, err
		}
		sources, err = addLiveSource(sources, edge.LastOrdinal, entry, now)
		if err != nil {
			return graph.EdgeSummary{}, err
		}
	}
	return foldSources(sources), nil
}

func addLiveSource(sources []SourceEntry, lastOrdinal uint64, entry SourceEntry, now time.Time) ([]SourceEntry, error) {
	if entry.ID.Ordinal > lastOrdinal {
		return nil, ErrInvalidRow
	}
	if cache.IsLiveAt(entry.Source.Expiration, now) {
		sources = append(sources, entry)
	}
	return sources, nil
}

func foldSources(sources []SourceEntry) graph.EdgeSummary {
	var result graph.EdgeSummary
	slices.SortStableFunc(sources, func(a, b SourceEntry) int {
		if a.Source.HLC.Less(b.Source.HLC) {
			return -1
		}
		if b.Source.HLC.Less(a.Source.HLC) {
			return 1
		}
		return bytes.Compare(a.ID.ContribID[:], b.ID.ContribID[:])
	})
	for _, entry := range sources {
		result.AddSource(entry.Source.Weight, entry.Source.Expiration, entry.ID.ContribID != ([24]byte{}))
	}
	return result
}

func sourceDetail(s graph.EdgeSummary) EdgeDetail {
	return EdgeDetail{Weight: s.Weight, Expiration: s.Expiration(), Found: s.Weight != 0}
}
