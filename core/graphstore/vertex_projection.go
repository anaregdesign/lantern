package graphstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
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

// VertexHeader is the authoritative Vertex row. PayloadDigest commits to the
// original application bytes in its separate attachment, including an empty
// attachment for an implicit endpoint.
type VertexHeader struct {
	Metadata      VertexMetadata
	PayloadBytes  uint64
	PayloadDigest [sha256.Size]byte
}

const vertexHeaderSize = rowcodec.MetadataSize + 8 + sha256.Size

func encodeVertexHeader(attachment []byte) ([]byte, error) {
	if _, _, err := rowcodec.ParseMetadata(attachment); err != nil {
		return nil, err
	}
	payload := attachment[rowcodec.MetadataSize:]
	digest := sha256.Sum256(payload)
	header := append(make([]byte, 0, vertexHeaderSize), attachment[:rowcodec.MetadataSize]...)
	header = binary.BigEndian.AppendUint64(header, uint64(len(payload)))
	return append(header, digest[:]...), nil
}

func parseVertexHeader(data []byte) (VertexHeader, error) {
	if len(data) != vertexHeaderSize {
		return VertexHeader{}, fmt.Errorf("%w: invalid Vertex header size", ErrInvalidRow)
	}
	expiration, ts, err := rowcodec.ParseMetadata(data)
	if err != nil {
		return VertexHeader{}, err
	}
	result := VertexHeader{Metadata: VertexMetadata{Expiration: expiration, HLC: ts}, PayloadBytes: binary.BigEndian.Uint64(data[rowcodec.MetadataSize:])}
	copy(result.PayloadDigest[:], data[rowcodec.MetadataSize+8:])
	return result, nil
}

// GetVertexHeader checks the header and exact attachment key on one snapshot.
// The index proof does not load or verify the attachment's DATA bytes. A full
// read validates those bytes against the header before decoding them.
func (r *Rows[K, V]) GetVertexHeader(ctx context.Context, snap *tarp.Snapshot, gen uint64, key K) (VertexHeader, bool, error) {
	headerKey, err := r.vertexKey(gen, rowcodec.VertexMetadataFamily, key)
	if err != nil {
		return VertexHeader{}, false, err
	}
	var header VertexHeader
	data, err := snap.GetContext(ctx, headerKey)
	found := !errors.Is(err, tarp.ErrNotFound)
	if found {
		if err != nil {
			return VertexHeader{}, false, err
		}
		header, err = parseVertexHeader(data)
		if err != nil {
			return VertexHeader{}, false, err
		}
	}
	attachmentKey, err := r.vertexKey(gen, rowcodec.VertexFamily, key)
	if err != nil {
		return VertexHeader{}, false, err
	}
	attached, err := rowExists(ctx, snap, string(attachmentKey))
	if err != nil {
		return VertexHeader{}, false, err
	}
	if found != attached {
		return VertexHeader{}, false, fmt.Errorf("%w: unpaired Vertex header and attachment", ErrInvalidRow)
	}
	return header, found, nil
}

// GetVertexMetadata reports the authoritative header's metadata and
// presence, including expired rows. GetVertexHeader also checks the index
// for the attached payload.
func (r *Rows[K, V]) GetVertexMetadata(snap *tarp.Snapshot, gen uint64, key K) (VertexMetadata, bool, error) {
	return r.readVertexMetadata(snap, gen, key, nil)
}

func (r *Rows[K, V]) readVertexMetadata(snap *tarp.Snapshot, gen uint64, key K, charge func(int) error) (VertexMetadata, bool, error) {
	header, found, err := r.readVertexHeader(snap, gen, key, charge)
	return header.Metadata, found, err
}

func (r *Rows[K, V]) readVertexHeader(snap *tarp.Snapshot, gen uint64, key K, charge func(int) error) (VertexHeader, bool, error) {
	physical, err := r.vertexKey(gen, rowcodec.VertexMetadataFamily, key)
	if err != nil {
		return VertexHeader{}, false, err
	}
	return rowcodec.ReadCharged(snap, physical, parseVertexHeader, charge)
}

func parseVertexProjection(data []byte) (time.Time, hlc.Timestamp, error) {
	header, err := parseVertexHeader(data)
	return header.Metadata.Expiration, header.Metadata.HLC, err
}

func matchVertexAttachment(header VertexHeader, data []byte) (Vertex[[]byte], error) {
	expiration, ts, err := rowcodec.ParseMetadata(data)
	if err != nil {
		return Vertex[[]byte]{}, err
	}
	payload := data[rowcodec.MetadataSize:]
	if ts != header.Metadata.HLC || !expiration.Equal(header.Metadata.Expiration) || uint64(len(payload)) != header.PayloadBytes ||
		sha256.Sum256(payload) != header.PayloadDigest {
		return Vertex[[]byte]{}, fmt.Errorf("%w: Vertex attachment differs from its header", ErrInvalidRow)
	}
	return Vertex[[]byte]{Value: payload, Expiration: header.Metadata.Expiration, HLC: header.Metadata.HLC}, nil
}

func matchVertexPair(attachment, header tarp.Entry, prefixBytes int) (Vertex[[]byte], error) {
	proof, err := matchVertexHeader(attachment.Key, header, prefixBytes)
	if err != nil {
		return Vertex[[]byte]{}, err
	}
	return matchVertexAttachment(proof, attachment.Value)
}

func matchVertexHeader(attachmentKey []byte, header tarp.Entry, prefixBytes int) (VertexHeader, error) {
	if len(attachmentKey) <= prefixBytes || len(header.Key) <= prefixBytes ||
		!bytes.Equal(attachmentKey[prefixBytes:], header.Key[prefixBytes:]) {
		return VertexHeader{}, fmt.Errorf("%w: mismatched Vertex header key", ErrInvalidRow)
	}
	return parseVertexHeader(header.Value)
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

// VerifiedVertexBytes checks the ordered headers and attachments, yielding
// the original application bytes without decoding them. Expired records
// are included.
func (r *Rows[K, V]) VerifiedVertexBytes(ctx context.Context, snap *tarp.Snapshot, gen uint64) iter.Seq2[VertexEntry[K, []byte], error] {
	return r.VerifiedVertexBytesMatching(ctx, snap, gen, nil)
}

// VerifiedVertexBytesMatching verifies selected Vertex headers and attachments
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
	return r.vertexRecordsInBounds(ctx, snap, gen, false, includes, func(family byte, prefix []byte) (scanBounds, error) {
		if family == rowcodec.VertexFamily {
			if err := verifyGraphFamilyBounds(ctx, snap, gen, prefix); err != nil {
				return scanBounds{}, err
			}
		}
		return prefixBounds(prefix), nil
	}, nil)
}

// Pair ordered keys from each family on the same snapshot. Keeping the header
// as the pulled iterator avoids holding two large payloads while advancing it.
func (r *Rows[K, V]) vertexRecordsInBounds(ctx context.Context, snap *tarp.Snapshot, gen uint64, reverse bool,
	includes func(K) bool, bounds func(byte, []byte) (scanBounds, error), charge func(K, VertexHeader) error,
) iter.Seq2[verifiedVertexRecord[K], error] {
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
		vertices, err := bounds(rowcodec.VertexFamily, first)
		if err != nil {
			yield(zero, err)
			return
		}
		metadata, err := bounds(rowcodec.VertexMetadataFamily, projection)
		if err != nil {
			yield(zero, err)
			return
		}
		options := scanOptions(reverse)
		metadataRows := r.filterVertexRecords(snap.ScanRange(ctx, metadata.lower, metadata.upper, options...), includes)
		next, stop := iter.Pull2(metadataRows)
		defer stop()
		attachments := snap.ScanRange(ctx, vertices.lower, vertices.upper, options...)
		if charge != nil {
			attachments = func(yield func(tarp.Entry, error) bool) {
				for key, err := range snap.KeysRange(ctx, vertices.lower, vertices.upper, options...) {
					if !yield(tarp.Entry{Key: key}, err) || err != nil {
						return
					}
				}
			}
		}
		for row, err := range attachments {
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
			header, err := matchVertexHeader(row.Key, meta, len(first))
			if err != nil {
				yield(zero, err)
				return
			}
			if charge != nil {
				if err := charge(k, header); err != nil {
					yield(zero, err)
					return
				}
				row.Value, err = scanVertexAttachment(ctx, snap, row.Key)
				if err != nil {
					yield(zero, err)
					return
				}
			}
			vertex, err := matchVertexAttachment(header, row.Value)
			if err != nil {
				yield(zero, err)
				return
			}
			if !yield(verifiedVertexRecord[K]{row.Key[len(first):], VertexEntry[K, []byte]{
				Key: k, Vertex: vertex,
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

// Read the one admitted key through the same authoritative DATA scan as an
// uncharged range. A cached point value is insufficient for this validation.
func scanVertexAttachment(ctx context.Context, snap *tarp.Snapshot, key []byte) ([]byte, error) {
	upper := append(bytes.Clone(key), 0)
	for row, err := range snap.ScanRange(ctx, key, upper) {
		return row.Value, err
	}
	return nil, fmt.Errorf("%w: missing indexed Vertex attachment", ErrInvalidRow)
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
