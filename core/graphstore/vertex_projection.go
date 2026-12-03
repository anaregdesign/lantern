package graphstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// VertexMetadata is the narrow retained state used by TTL and write
// admission. It is defined independently of the Vertex payload.
type VertexMetadata struct {
	Expiration time.Time
	HLC        hlc.Timestamp
}

// GetVertexMetadata reports physical presence, including expired rows,
// without loading the application payload.
func (r *Rows[K, V]) GetVertexMetadata(snap *tarp.Snapshot, gen uint64, key K) (VertexMetadata, bool, error) {
	return r.readVertexMetadata(snap, gen, key, nil)
}

func (r *Rows[K, V]) readVertexMetadata(snap *tarp.Snapshot, gen uint64, key K, charge func(int) error) (VertexMetadata, bool, error) {
	physical, err := r.vertexKey(gen, rowcodec.VertexMetadataFamily, key)
	if err != nil {
		return VertexMetadata{}, false, err
	}
	return rowcodec.ReadCharged(snap, physical, func(data []byte) (VertexMetadata, error) {
		expiration, ts, err := parseVertexProjection(data)
		return VertexMetadata{Expiration: expiration, HLC: ts}, err
	}, charge)
}

func parseVertexProjection(data []byte) (time.Time, hlc.Timestamp, error) {
	if len(data) != rowcodec.MetadataSize {
		return time.Time{}, hlc.Timestamp{}, fmt.Errorf("%w: invalid vertex projection size", ErrInvalidRow)
	}
	return rowcodec.ParseMetadata(data)
}

// ScanRange reads DATA directly. Use the ordered key iterator and the same
// snapshot's cached point reads for this narrow, repeatedly accessed family.
func projectedEntries(ctx context.Context, snap *tarp.Snapshot, bounds scanBounds, reverse bool) iter.Seq2[tarp.Entry, error] {
	return func(yield func(tarp.Entry, error) bool) {
		for k, err := range snap.KeysRange(ctx, bounds.lower, bounds.upper, scanOptions(reverse)...) {
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			value, err := snap.Get(k)
			if err != nil {
				if errors.Is(err, tarp.ErrNotFound) {
					err = fmt.Errorf("%w: missing indexed vertex metadata", ErrInvalidRow)
				}
				yield(tarp.Entry{}, err)
				return
			}
			if !yield(tarp.Entry{Key: k, Value: value}, nil) {
				return
			}
		}
	}
}

// VerifiedVertexBytes checks the narrow ordered projection against the retained
// Vertex records, yielding the original application bytes without decoding
// the payload. Expired records are included.
func (r *Rows[K, V]) VerifiedVertexBytes(ctx context.Context, snap *tarp.Snapshot, gen uint64) iter.Seq2[VertexEntry[K, []byte], error] {
	return r.VerifiedVertexBytesMatching(ctx, snap, gen, nil)
}

// VerifiedVertexBytesMatching verifies selected Vertex primary and projection
// rows in physical key order. A caller supplying includes owns the applied
// key set and must keep it stable across both scans. Unselected rows contribute
// no values or proof of presence to the result.
func (r *Rows[K, V]) VerifiedVertexBytesMatching(ctx context.Context, snap *tarp.Snapshot, gen uint64, includes func(K) bool) iter.Seq2[VertexEntry[K, []byte], error] {
	return func(yield func(VertexEntry[K, []byte], error) bool) {
		for row, err := range r.verifiedVertexRecordsMatching(ctx, snap, gen, includes) {
			if !yield(row.entry, err) || err != nil {
				return
			}
		}
	}
}

type verifiedVertexRecord[K comparable] struct {
	encodedKey []byte
	entry      VertexEntry[K, []byte]
}

func (r *Rows[K, V]) verifiedVertexRecords(ctx context.Context, snap *tarp.Snapshot, gen uint64) iter.Seq2[verifiedVertexRecord[K], error] {
	return r.verifiedVertexRecordsMatching(ctx, snap, gen, nil)
}

func (r *Rows[K, V]) verifiedVertexRecordsMatching(ctx context.Context, snap *tarp.Snapshot, gen uint64, includes func(K) bool) iter.Seq2[verifiedVertexRecord[K], error] {
	return func(yield func(verifiedVertexRecord[K], error) bool) {
		var zero verifiedVertexRecord[K]
		first, err := rowcodec.FamilyPrefix(gen, rowcodec.VertexFamily)
		if err != nil {
			yield(zero, err)
			return
		}
		projection, err := rowcodec.FamilyPrefix(gen, rowcodec.VertexMetadataFamily)
		if err != nil {
			yield(zero, err)
			return
		}
		if err := verifyGraphFamilyBounds(ctx, snap, gen, first); err != nil {
			yield(zero, err)
			return
		}
		vertices, metadata := prefixBounds(first), prefixBounds(projection)
		metadataRows := r.filterVertexRecords(snap.ScanRange(ctx, metadata.lower, metadata.upper), includes)
		next, stop := iter.Pull2(metadataRows)
		defer stop()
		for row, err := range snap.ScanRange(ctx, vertices.lower, vertices.upper) {
			if err != nil {
				yield(zero, err)
				return
			}
			k, err := r.decodeVertexKey(row.Key)
			if err != nil {
				yield(zero, err)
				return
			}
			if includes != nil && !includes(k) {
				continue
			}
			meta, err, ok := next()
			if err != nil {
				yield(zero, err)
				return
			}
			if !ok {
				yield(zero, fmt.Errorf("%w: missing vertex projection", ErrInvalidRow))
				return
			}
			expiry, ts, err := rowcodec.ParseMetadata(row.Value)
			if err != nil {
				yield(zero, err)
				return
			}
			encodedKey := row.Key[len(first):]
			if !bytes.Equal(encodedKey, meta.Key[len(projection):]) || !bytes.Equal(row.Value[:rowcodec.MetadataSize], meta.Value) {
				yield(zero, fmt.Errorf("%w: mismatched vertex projection", ErrInvalidRow))
				return
			}
			if !yield(verifiedVertexRecord[K]{encodedKey, VertexEntry[K, []byte]{
				Key: k, Vertex: Vertex[[]byte]{Value: row.Value[rowcodec.MetadataSize:], Expiration: expiry, HLC: ts},
			}}, nil) {
				return
			}
		}
		if _, err, ok := next(); err != nil {
			yield(zero, err)
		} else if ok {
			yield(zero, fmt.Errorf("%w: unowned vertex projection", ErrInvalidRow))
		}
	}
}

func (r *Rows[K, V]) filterVertexRecords(entries iter.Seq2[tarp.Entry, error], includes func(K) bool) iter.Seq2[tarp.Entry, error] {
	if includes == nil {
		return entries
	}
	return func(yield func(tarp.Entry, error) bool) {
		for row, err := range entries {
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			key, err := r.decodeVertexKey(row.Key)
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			if includes(key) && !yield(row, nil) {
				return
			}
		}
	}
}

// Each declared deadline family owns its full prefix. The watermark owns
// only its exact key. Check the unassigned ranges without visiting index rows.
func verifyGraphFamilyBounds(ctx context.Context, snap *tarp.Snapshot, gen uint64, first []byte) error {
	watermark, err := rowcodec.FamilyPrefix(gen, rowcodec.VertexExpiryFamily)
	if err != nil {
		return err
	}
	unknown := func(lower, upper []byte) error {
		if bytes.Equal(lower, upper) {
			return nil
		}
		for _, err := range snap.KeysRange(ctx, lower, upper) {
			if err != nil {
				return err
			}
			return fmt.Errorf("%w: unknown graph row family", ErrInvalidRow)
		}
		return nil
	}
	header := prefixBounds(first[:len(first)-1])
	if err := unknown(header.lower, first); err != nil {
		return err
	}
	lower := append(watermark, 0)
	for _, index := range tombstoneDeadlineIndexes {
		prefix := deadlineRowPrefix(gen, index.family)
		if err := unknown(lower, prefix); err != nil {
			return err
		}
		if _, err := index.ready(ctx, snap, gen); err != nil {
			return err
		}
		_, lower = tarp.PrefixRange(prefix)
	}
	if err := unknown(lower, header.upper); err != nil {
		return err
	}
	_, err = VertexExpiryWatermark(ctx, snap, gen)
	return err
}

// VerifiedVertices is the recovery traversal. Each verified payload is
// decoded once before rebuilding the serving indexes.
func (r *Rows[K, V]) VerifiedVertices(ctx context.Context, snap *tarp.Snapshot, gen uint64) iter.Seq2[VertexEntry[K, V], error] {
	return func(yield func(VertexEntry[K, V], error) bool) {
		for row, err := range r.VerifiedVertexBytes(ctx, snap, gen) {
			if err != nil {
				yield(VertexEntry[K, V]{}, err)
				return
			}
			v, err := r.DecodeVertexBytes(row.Key, row.Vertex)
			if err != nil {
				yield(VertexEntry[K, V]{}, err)
				return
			}
			if !yield(VertexEntry[K, V]{row.Key, v}, nil) {
				return
			}
		}
	}
}
