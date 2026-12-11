package graphstore

import (
	"bytes"
	"context"
	"fmt"
	"iter"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/topology"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

type scanBounds struct{ lower, upper []byte }

func prefixBounds(prefix []byte) scanBounds {
	lower, upper := tarp.PrefixRange(prefix)
	return scanBounds{lower, upper}
}

func (s scanBounds) intersect(other scanBounds) scanBounds {
	if bytes.Compare(other.lower, s.lower) > 0 {
		s.lower = other.lower
	}
	if len(other.upper) > 0 && (len(s.upper) == 0 || bytes.Compare(other.upper, s.upper) < 0) {
		s.upper = other.upper
	}
	return s
}

func (s scanBounds) after(cursor []byte, reverse bool) scanBounds {
	if reverse {
		return s.intersect(scanBounds{upper: cursor})
	}
	// Appending a zero is the first possible byte string strictly above
	// cursor. The complete cursor is never repeated in either direction.
	return s.intersect(scanBounds{lower: append(cursor, 0)})
}

func scanOptions(reverse bool) []tarp.ScanOption {
	if reverse {
		return []tarp.ScanOption{tarp.WithReverse()}
	}
	return nil
}

const graphImageFamilyOffset = 1 + 8

// scanGraphImageRows keeps physical key order for image digests and validates
// physical rows before yielding them. A scan that includes Vertices must cover
// their complete family so its ordered header proof uses the same cut.
func scanGraphImageRows(ctx context.Context, snap *tarp.Snapshot, gen uint64, keys iter.Seq2[[]byte, error],
	includeVertices bool, checkEdgeWidth func(int64) error,
) iter.Seq2[tarp.Entry, error] {
	return func(yield func(tarp.Entry, error) bool) {
		var nextHeader func() (tarp.Entry, error, bool)
		if includeVertices {
			prefix, err := rowcodec.FamilyPrefix(gen, rowcodec.VertexMetadataFamily)
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			next, stop := iter.Pull2(projectedEntries(ctx, snap, snap.KeysPrefix(ctx, prefix), true))
			defer stop()
			nextHeader = next
		}
		readAttachment := func(key []byte) ([]byte, error) {
			if nextHeader == nil {
				return nil, ErrInvalidRow
			}
			header, err, found := nextHeader()
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, fmt.Errorf("%w: Vertex attachment has no image header", ErrInvalidRow)
			}
			proof, err := matchVertexHeader(key, header, graphImageFamilyOffset+1)
			if err != nil {
				return nil, err
			}
			value, err := readAdmittedVertexAttachment(ctx, snap, key, proof.PayloadBytes)
			if err != nil {
				return nil, err
			}
			_, err = matchVertexAttachment(proof, value)
			return value, err
		}
		for key, err := range keys {
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			if len(key) <= graphImageFamilyOffset {
				yield(tarp.Entry{}, ErrInvalidManifest)
				return
			}
			var value []byte
			if key[graphImageFamilyOffset] == rowcodec.VertexFamily {
				value, err = readAttachment(key)
			} else {
				value, err = tarpstorage.GraphRecords.Verify(ctx, snap, key, func(width int64) error {
					return checkGraphImageWidth(key, width, checkEdgeWidth)
				})
			}
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			if !yield(tarp.Entry{Key: key, Value: value}, nil) {
				return
			}
		}
		if nextHeader != nil {
			if _, err, more := nextHeader(); err != nil {
				yield(tarp.Entry{}, err)
			} else if more {
				yield(tarp.Entry{}, fmt.Errorf("%w: image Vertex header has no attachment", ErrInvalidRow))
			}
		}
	}
}

func checkGraphImageWidth(key []byte, width int64, checkEdgeWidth func(int64) error) error {
	family := key[graphImageFamilyOffset]
	switch family {
	case rowcodec.EdgeFamily:
		return checkEdgeWidth(width)
	case rowcodec.SourceFamily:
		return checkSourceValueWidth(width)
	case byte(VertexBarrier), byte(EdgeBarrier), byte(VertexTombstone), byte(EdgeTombstone), byte(ContributionTombstone):
		return checkFloorWidth(width)
	case rowcodec.VertexMetadataFamily:
		return checkVertexHeaderSize(width)
	case rowcodec.IncomingEdgeFamily, rowcodec.SourceOrderFamily:
		return rowcodec.RequireValueWidth(0, "Graph index row")(width)
	case rowcodec.TopologyFamily:
		return rowcodec.RequireValueWidth(topology.CountsSize, "topology row")(width)
	case rowcodec.VertexExpiryFamily:
		return rowcodec.RequireValueWidth(vertexDeadlineTimeBytes, "Vertex expiry watermark")(width)
	case rowcodec.VertexTombstoneDeadlineFamily, rowcodec.ContributionTombstoneDeadlineFamily, rowcodec.EdgeTombstoneDeadlineFamily:
		index := tombstoneDeadlineIndexes[family-rowcodec.VertexTombstoneDeadlineFamily]
		if len(key) == graphImageFamilyOffset+1 {
			return rowcodec.RequireValueWidth(int64(len(index.marker)), "tombstone deadline marker")(width)
		}
		return index.checkProjectedWidth(width)
	case rowcodec.SourceRetirementFamily:
		return retirementRecordAdmission(width)
	default:
		return nil
	}
}

// GraphStore owns the final four service families. Keep opaque service
// records on their streaming scan and admit the fixed controls separately.
func scanGraphImageServices(ctx context.Context, snap *tarp.Snapshot, gen uint64) iter.Seq2[tarp.Entry, error] {
	prefix := ServicePrefix(gen)
	lower, upper := tarp.PrefixRange(prefix)
	controls := append(prefix, edgeFloorCensusFamily)
	return func(yield func(tarp.Entry, error) bool) {
		for row, err := range snap.ScanRange(ctx, lower, controls) {
			if err == nil && len(row.Key) <= len(lower) {
				err = ErrInvalidManifest
			}
			if !yield(row, err) || err != nil {
				return
			}
		}
		keys := tarpstorage.GraphRecords.Keys(ctx, snap, controls, upper, func(width int) error {
			if width != len(controls) {
				return fmt.Errorf("%w: malformed Graph service control key", ErrInvalidRow)
			}
			return nil
		})
		for key, err := range keys {
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			width, label := int64(8), "tombstone revision"
			if key[len(lower)] == edgeFloorCensusFamily {
				width, label = edgeFloorCensusBytes, "Edge floor census"
			}
			value, err := tarpstorage.GraphRecords.Verify(ctx, snap, key, rowcodec.RequireValueWidth(width, label))
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			if !yield(tarp.Entry{Key: key, Value: value}, nil) {
				return
			}
		}
	}
}

// Vertices walks physical Vertex rows. Prefix applies to the key projection
// before escaping, including embedded NUL. Reverse flips the ordering and
// direction of the exclusive cursor. The caller evaluates TTL at its read cut.
func (r *Rows[K, V]) Vertices(ctx context.Context, snap *tarp.Snapshot, gen uint64, prefix string, after *K, reverse bool) iter.Seq2[VertexEntry[K, V], error] {
	return func(yield func(VertexEntry[K, V], error) bool) {
		var zero VertexEntry[K, V]
		bounds := func(family byte, p []byte) (scanBounds, error) {
			bounds := prefixBounds(append(bytes.Clone(p), tarp.EncodeOrderedStringPrefix(prefix)...))
			if after != nil {
				cursor, err := r.vertexKey(gen, family, *after)
				if err != nil {
					return scanBounds{}, err
				}
				bounds = bounds.after(cursor, reverse)
			}
			return bounds, nil
		}
		for row, err := range r.vertexRecordsInBounds(ctx, snap, gen, reverse, nil, bounds, nil, nil) {
			if err != nil {
				yield(zero, err)
				return
			}
			value, err := r.DecodeVertexBytes(row.Key, row.Vertex)
			if err != nil {
				yield(zero, err)
				return
			}
			if !yield(VertexEntry[K, V]{row.Key, value}, nil) {
				return
			}
		}
	}
}

func (r *Rows[K, V]) decodeEdgeKey(k rowcodec.EdgeTuple) (EdgeKey[K], error) {
	tail, err := r.decodeKey(k.Tail)
	if err != nil {
		return EdgeKey[K]{}, err
	}
	head, err := r.decodeKey(k.Head)
	return EdgeKey[K]{Tail: tail, Head: head}, err
}

func (r *Rows[K, V]) yieldEdges(rows iter.Seq2[tarp.Entry, error], yield func(EdgeEntry[K], error) bool) bool {
	var zero EdgeEntry[K]
	for row, err := range rows {
		if err != nil {
			yield(zero, err)
			return false
		}
		k, err := rowcodec.EdgeTupleCodec.Decode(row.Key)
		if err != nil {
			yield(zero, fmt.Errorf("%w: decode edge key: %w", ErrInvalidRow, err))
			return false
		}
		key, err := r.decodeEdgeKey(k)
		if err != nil {
			yield(zero, fmt.Errorf("%w: decode edge identity: %w", ErrInvalidRow, err))
			return false
		}
		value, err := decodeEdge(row.Value)
		if err != nil {
			yield(zero, err)
			return false
		}
		if !yield(EdgeEntry[K]{key, value}, nil) {
			return false
		}
	}
	return true
}

func (r *Rows[K, V]) edgeScanBounds(gen uint64, tailPrefix string, after *EdgeKey[K], reverse bool) (scanBounds, error) {
	prefix, err := rowcodec.FamilyPrefix(gen, rowcodec.EdgeFamily)
	if err != nil {
		return scanBounds{}, err
	}
	bounds := prefixBounds(append(prefix, tarp.EncodeOrderedStringPrefix(tailPrefix)...))
	if after != nil {
		cursor, err := r.edgeKey(gen, rowcodec.EdgeFamily, *after)
		if err != nil {
			return scanBounds{}, err
		}
		bounds = bounds.after(cursor, reverse)
	}
	return bounds, nil
}

// EdgeHeadersAfterWithReadAdmission reserves the next encoded Edge key and
// maximum header width before fetching the header on the pinned cut.
func (r *Rows[K, V]) EdgeHeadersAfterWithReadAdmission(ctx context.Context, cut GenerationRows, after *EdgeKey[K],
	admit func(int) error,
) iter.Seq2[EdgeEntry[K], error] {
	return func(yield func(EdgeEntry[K], error) bool) {
		if cut.generationCut == nil || cut.snapshot == nil {
			yield(EdgeEntry[K]{}, ErrGenerationChanged)
			return
		}
		bounds, err := r.edgeScanBounds(cut.generation, "", after, false)
		if err != nil {
			yield(EdgeEntry[K]{}, err)
			return
		}
		keys := tarpstorage.GraphRecords.Keys(ctx, cut.snapshot, bounds.lower, bounds.upper, func(width int) error {
			return admit(width + scopedEdgeValueBytes)
		})
		r.yieldEdges(rowcodec.ScanSized(ctx, cut.snapshot, keys, checkEdgeValueWidth), yield)
	}
}

// Edges walks physical Edge headers in (tail, head) order. For a partial
// head it seeks each matching tail once, then reads only the matching head
// interval. KeysRange avoids loading values to discover the next tail.
func (r *Rows[K, V]) Edges(ctx context.Context, snap *tarp.Snapshot, gen uint64, tailPrefix, headPrefix string, after *EdgeKey[K], reverse bool) iter.Seq2[EdgeEntry[K], error] {
	return func(yield func(EdgeEntry[K], error) bool) {
		var zero EdgeEntry[K]
		bounds, err := r.edgeScanBounds(gen, tailPrefix, after, reverse)
		if err != nil {
			yield(zero, err)
			return
		}
		opts := scanOptions(reverse)
		if headPrefix == "" {
			r.yieldEdges(snap.ScanRange(ctx, bounds.lower, bounds.upper, opts...), yield)
			return
		}
		head := tarp.EncodeOrderedStringPrefix(headPrefix)
		for {
			var first []byte
			for key, err := range snap.KeysRange(ctx, bounds.lower, bounds.upper, opts...) {
				if err != nil {
					yield(zero, err)
					return
				}
				first = key
				break
			}
			if first == nil {
				return
			}
			k, err := rowcodec.EdgeTupleCodec.Decode(first)
			if err != nil {
				yield(zero, fmt.Errorf("%w: decode edge key: %w", ErrInvalidRow, err))
				return
			}
			tail, err := rowcodec.VertexTupleCodec.Encode(rowcodec.VertexTuple{Header: k.Header, Key: k.Tail})
			if err != nil {
				yield(zero, err)
				return
			}
			tailRange := prefixBounds(tail)
			match := bounds.intersect(prefixBounds(append(tail, head...)))
			if !r.yieldEdges(snap.ScanRange(ctx, match.lower, match.upper, opts...), yield) {
				return
			}
			if reverse {
				bounds.upper = tailRange.lower
			} else {
				bounds.lower = tailRange.upper
			}
		}
	}
}

// Sources enumerates the reset, local Adds by ordinal, and replicated Adds by
// ID. Use LiveSourceSummary to fold in canonical HLC and identity order.
func (r *Rows[K, V]) Sources(ctx context.Context, snap *tarp.Snapshot, gen uint64, k EdgeKey[K]) iter.Seq2[SourceEntry, error] {
	return r.sources(ctx, snap, gen, k, nil)
}

func (r *Rows[K, V]) sources(ctx context.Context, snap *tarp.Snapshot, gen uint64, k EdgeKey[K], charge func(int) error) iter.Seq2[SourceEntry, error] {
	return func(yield func(SourceEntry, error) bool) {
		selected, err := r.edgeSourceScopeOnCut(ctx, snap, gen, k)
		if err != nil {
			yield(SourceEntry{}, err)
			return
		}
		selectedSources(ctx, snap, selected, charge)(yield)
	}
}

func selectedSources(ctx context.Context, snap *tarp.Snapshot, selected EdgeSourceSelection, charge func(int) error) iter.Seq2[SourceEntry, error] {
	return func(yield func(SourceEntry, error) bool) {
		prefix, err := selected.prefix(rowcodec.SourceFamily)
		if err != nil {
			yield(SourceEntry{}, err)
			return
		}
		bounds := prefixBounds(prefix)
		ranges := oneSourceRange(bounds)
		if !selected.found {
			ranges, err = sourceRanges(ctx, snap, selected.pair.Header.Generation, rowcodec.SourceFamily, bounds)
			if err != nil {
				yield(SourceEntry{}, err)
				return
			}
		}
		for row, err := range scanOrderedSources(ctx, snap, ranges, charge) {
			if err != nil {
				yield(SourceEntry{}, err)
				return
			}
			if !yield(row.entry, nil) {
				return
			}
		}
	}
}

// DeleteSources stages removal of all previously committed source rows for a
// bucket. Queue any replacement rows after this method. The caller must
// serialize with other writes against the same snapshot.
func (r *Rows[K, V]) DeleteSources(ctx context.Context, snap *tarp.Snapshot, b Writer, gen uint64, k EdgeKey[K]) error {
	for row, err := range r.Sources(ctx, snap, gen, k) {
		if err != nil {
			return err
		}
		if err := r.ReplaceSource(b, gen, k, row.ID, &row.Source, nil); err != nil {
			return err
		}
	}
	return nil
}
