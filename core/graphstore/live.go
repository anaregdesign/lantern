package graphstore

import (
	"bytes"
	"context"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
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
	v, found, err := r.getVertex(snap, generation, key, charge)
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
// Expiration is zero when any live source is permanent, or the last source
// deadline otherwise. Earlier deadlines can change the visible weight.
func (r *Rows[K, V]) EdgeAt(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], now time.Time) (EdgeDetail, error) {
	return r.EdgeAtWithReadCharge(ctx, snap, gen, key, now, nil)
}

// EdgeAtWithReadCharge charges endpoint probes, the Edge header and every
// canonical Source row, including expired ones. The ordered lookup uses one
// smaller derived key per Source in addition to the charged canonical row.
func (r *Rows[K, V]) EdgeAtWithReadCharge(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], now time.Time, charge func(int) error) (EdgeDetail, error) {
	summary, err := r.edgeSummaryAt(ctx, snap, gen, key, now, charge)
	return summary.detail(), err
}

// BackupEdgeAt projects the visible aggregate for graph-only backup. The
// folded value uses the last finite deadline if one exists, so it does not
// restore a finite weight as a permanent one.
func (r *Rows[K, V]) BackupEdgeAt(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], now time.Time) (EdgeDetail, error) {
	summary, err := r.edgeSummaryAt(ctx, snap, gen, key, now, nil)
	return summary.backupDetail(), err
}

func (r *Rows[K, V]) edgeSummaryAt(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], now time.Time, charge func(int) error) (EdgeSummary, error) {
	var result EdgeSummary
	if err := ctx.Err(); err != nil {
		return result, err
	}
	for _, endpoint := range []K{key.Tail, key.Head} {
		found, err := r.HasVertexAtWithReadCharge(snap, gen, endpoint, now, charge)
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
	return r.FoldEdgeSources(ctx, snap, gen, key, edge, now, charge)
}

// FoldEdgeSources summarizes live sources for a header on the pinned cut.
// Certified cuts stream the order projection. The caller owns any endpoint
// visibility check and keeps the header, source reads and TTL instant aligned.
func (r *Rows[K, V]) FoldEdgeSources(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], edge Edge, now time.Time, charge func(int) error) (EdgeSummary, error) {
	var result EdgeSummary
	ordered, err := hasSourceOrder(snap, gen)
	if err != nil {
		return result, err
	}
	if ordered {
		return r.foldOrderedSources(ctx, snap, gen, key, edge, now, charge)
	}
	var sources []SourceEntry
	for entry, err := range r.edgeSources(ctx, snap, gen, key, edge, charge) {
		if err != nil {
			return result, err
		}
		if cache.IsLiveAt(entry.Source.Expiration, now) {
			sources = append(sources, entry)
		}
	}
	return foldSources(sources), nil
}

func foldSources(sources []SourceEntry) EdgeSummary {
	var result EdgeSummary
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
