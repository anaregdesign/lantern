package graphstore

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
)

// VertexAt reads through one pinned cut, keeping a live nil value distinct
// from an absent or expired vertex.
func (r *Rows[K, V]) VertexAt(view GenerationRows, key K, now time.Time) (V, bool, error) {
	return r.VertexAtWithReadCharge(view, key, now, nil)
}

// VertexAtWithReadCharge charges the encoded attachment key and length
// from the pinned header before fetching the payload. A missing Vertex
// charges its key probe. Admitted payloads still verify the attachment
// against the same header before decoding.
func (r *Rows[K, V]) VertexAtWithReadCharge(view GenerationRows, key K, now time.Time, charge func(int) error) (V, bool, error) {
	var zero V
	v, found, err := r.GetVertexBytesWithReadCharge(context.Background(), view.snapshot, view.generation, key, charge)
	if err != nil || !found {
		return zero, false, err
	}
	value, err := r.decodeVertexValue(key, v.Expiration, v.Value)
	if err != nil || !cache.IsLiveAt(v.Expiration, now) {
		return zero, false, err
	}
	return value, true, nil
}

// HasVertexAt checks TTL from the row header without decoding the application
// payload. It is used for keys-only scans and edge endpoint liveness.
func (r *Rows[K, V]) HasVertexAt(view GenerationRows, key K, now time.Time) (bool, error) {
	return r.HasVertexAtWithReadCharge(view, key, now, nil)
}

// HasVertexAtWithReadCharge charges only the Vertex metadata lookup.
func (r *Rows[K, V]) HasVertexAtWithReadCharge(view GenerationRows, key K, now time.Time, charge func(int) error) (bool, error) {
	meta, found, err := r.readVertexMetadata(view.snapshot, view.generation, key, charge)
	return found && cache.IsLiveAt(meta.Expiration, now), err
}

type EdgeDetail = graph.EdgeDetail

// EdgeAt folds only this bucket's live sources and requires both endpoints in
// the same snapshot. Replicated weights sum in deterministic HLC/identity
// order; zero-HLC, zero-ID local events retain their insertion order.
func (r *Rows[K, V]) EdgeAt(ctx context.Context, view GenerationRows, key EdgeKey[K], now time.Time) (EdgeDetail, error) {
	return r.EdgeAtWithReadCharge(ctx, view, key, now, nil)
}

// EdgeAtWithReadCharge charges endpoint probes, the Edge header and every
// canonical Source row, including expired ones. The ordered lookup uses one
// smaller derived key per Source in addition to the charged canonical row.
func (r *Rows[K, V]) EdgeAtWithReadCharge(ctx context.Context, view GenerationRows, key EdgeKey[K], now time.Time, charge func(int) error) (EdgeDetail, error) {
	return r.edgeAt(ctx, view, key, now, charge, false)
}

// OrderedEdgeAt folds a live Edge through its certified Source order. It
// refuses a live bucket on an uncertified cut before loading any Sources.
func (r *Rows[K, V]) OrderedEdgeAt(ctx context.Context, view GenerationRows, key EdgeKey[K], now time.Time) (EdgeDetail, error) {
	return r.OrderedEdgeAtWithReadCharge(ctx, view, key, now, nil)
}

// OrderedEdgeAtWithReadCharge applies the same read charges as EdgeAtWithReadCharge
// and requires the pinned Source order before folding a live bucket.
func (r *Rows[K, V]) OrderedEdgeAtWithReadCharge(ctx context.Context, view GenerationRows, key EdgeKey[K], now time.Time, charge func(int) error) (EdgeDetail, error) {
	return r.edgeAt(ctx, view, key, now, charge, true)
}

func (r *Rows[K, V]) edgeAt(ctx context.Context, view GenerationRows, key EdgeKey[K], now time.Time, charge func(int) error, requireOrder bool) (EdgeDetail, error) {
	if err := ctx.Err(); err != nil {
		return EdgeDetail{}, err
	}
	found, err := r.HasVertexAtWithReadCharge(view, key.Tail, now, charge)
	if err != nil || !found {
		return EdgeDetail{}, err
	}
	return r.edgeAtFromLiveEndpoint(ctx, view, key, key.Tail, now, charge, requireOrder)
}

// EdgeAtFromLiveEndpoint reads a neighbor of an endpoint already observed
// live on this snapshot, generation and time. It checks the other endpoint
// and charges the header and all canonical sources on the same cut.
func (r *Rows[K, V]) EdgeAtFromLiveEndpoint(ctx context.Context, view GenerationRows, key EdgeKey[K], live K, now time.Time, charge func(int) error) (EdgeDetail, error) {
	return r.edgeAtFromLiveEndpoint(ctx, view, key, live, now, charge, false)
}

// OrderedEdgeAtFromLiveEndpoint folds a neighbor through the certified Source
// order on a cut whose caller has already checked one endpoint.
func (r *Rows[K, V]) OrderedEdgeAtFromLiveEndpoint(ctx context.Context, view GenerationRows, key EdgeKey[K], live K, now time.Time, charge func(int) error) (EdgeDetail, error) {
	return r.edgeAtFromLiveEndpoint(ctx, view, key, live, now, charge, true)
}

func (r *Rows[K, V]) edgeAtFromLiveEndpoint(ctx context.Context, view GenerationRows, key EdgeKey[K], live K, now time.Time, charge func(int) error, requireOrder bool) (EdgeDetail, error) {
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
		found, err := r.HasVertexAtWithReadCharge(view, other, now, charge)
		if err != nil || !found {
			return result, err
		}
	}
	pair, err := r.edgeTuple(view.generation, rowcodec.EdgeFamily, key)
	if err != nil {
		return result, err
	}
	physical, err := rowcodec.EncodeEdgeKey(pair)
	if err != nil {
		return result, err
	}
	header, found, err := rowcodec.ReadCharged(ctx, view.snapshot, physical, decodeSourceSelectionHeader, charge)
	if err != nil || !found {
		return result, err
	}
	selected := EdgeSourceSelection{pair: pair, header: header, found: true}
	summary, err := r.liveSourceSummary(ctx, view, selected, now, charge, requireOrder)
	return sourceDetail(summary), err
}

// LiveSourceSummary folds the sources in one pinned header at now, independent
// of endpoint liveness. A caller that already certified the source order
// requires its marker on the pinned cut, keeping that fold bounded.
func (r *Rows[K, V]) LiveSourceSummary(ctx context.Context, view GenerationRows, edge EdgeEntry[K], now time.Time, requireOrder bool) (graph.EdgeSummary, error) {
	selected, err := r.edgeSourceScopeOnCut(ctx, view.snapshot, view.generation, edge.Key)
	if err != nil {
		return graph.EdgeSummary{}, err
	}
	if !selected.found || selected.header.edge != edge.Edge {
		return graph.EdgeSummary{}, ErrInvalidRow
	}
	return r.liveSourceSummary(ctx, view, selected, now, nil, requireOrder)
}

func (r *Rows[K, V]) liveSourceSummary(ctx context.Context, view GenerationRows, selected EdgeSourceSelection, now time.Time, charge func(int) error, requireOrder bool) (graph.EdgeSummary, error) {
	ordered, err := view.hasSourceOrder()
	if err != nil {
		return graph.EdgeSummary{}, err
	}
	lastOrdinal := selected.header.edge.LastOrdinal
	if ordered {
		prefix, err := selected.prefix(rowcodec.SourceOrderFamily)
		if err != nil {
			return graph.EdgeSummary{}, err
		}
		fold := edgeSourceFold{now: now}
		err = fold.scanRange(ctx, view.snapshot, prefix, prefixBounds(prefix), lastOrdinal, charge)
		return fold.live, err
	}
	if requireOrder {
		return graph.EdgeSummary{}, fmt.Errorf("%w: missing certified Source order", ErrInvalidRow)
	}
	var sources []SourceEntry
	for entry, err := range selectedSources(ctx, view.snapshot, selected, charge) {
		if err != nil {
			return graph.EdgeSummary{}, err
		}
		sources, err = addLiveSource(sources, lastOrdinal, entry, now)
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
