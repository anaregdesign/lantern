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
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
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
	if err := checkVertexHeaderSize(int64(len(data))); err != nil {
		return VertexHeader{}, err
	}
	expiration, ts, err := rowcodec.ParseMetadata(data)
	if err != nil {
		return VertexHeader{}, err
	}
	result := VertexHeader{Metadata: VertexMetadata{Expiration: expiration, HLC: ts}, PayloadBytes: binary.BigEndian.Uint64(data[rowcodec.MetadataSize:])}
	copy(result.PayloadDigest[:], data[rowcodec.MetadataSize+8:])
	return result, nil
}

func checkVertexHeaderSize(bytes int64) error {
	if bytes != vertexHeaderSize {
		return fmt.Errorf("%w: invalid Vertex header size", ErrInvalidRow)
	}
	return nil
}

// GetVertexHeader checks the header and exact attachment key on one snapshot.
// The index proof does not load or verify the attachment's DATA bytes. A full
// read validates those bytes against the header before decoding them.
func (r *Rows[K, V]) GetVertexHeader(ctx context.Context, snap *tarp.Snapshot, gen uint64, key K) (VertexHeader, bool, error) {
	header, found, err := r.readVertexHeader(ctx, snap, gen, key, nil)
	if err != nil {
		return VertexHeader{}, false, err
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
	header, found, err := r.readVertexHeader(context.Background(), snap, gen, key, charge)
	return header.Metadata, found, err
}

func (r *Rows[K, V]) readVertexHeader(ctx context.Context, snap *tarp.Snapshot, gen uint64, key K, charge func(int) error) (VertexHeader, bool, error) {
	physical, err := r.vertexKey(gen, rowcodec.VertexMetadataFamily, key)
	if err != nil {
		return VertexHeader{}, false, err
	}
	return rowcodec.ReadSized(ctx, snap, physical, parseVertexHeader, charge, checkVertexHeaderSize)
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

func matchVertexHeader(attachmentKey []byte, header tarp.Entry, prefixBytes int) (VertexHeader, error) {
	if len(attachmentKey) <= prefixBytes || len(header.Key) <= prefixBytes ||
		!bytes.Equal(attachmentKey[prefixBytes:], header.Key[prefixBytes:]) {
		return VertexHeader{}, fmt.Errorf("%w: mismatched Vertex header key", ErrInvalidRow)
	}
	return parseVertexHeader(header.Value)
}

// projectedEntries fetches narrow headers on the same cut as the ordered keys.
func projectedEntries(ctx context.Context, snap *tarp.Snapshot, keys iter.Seq2[[]byte, error], verifyData bool) iter.Seq2[tarp.Entry, error] {
	return func(yield func(tarp.Entry, error) bool) {
		read := tarpstorage.GraphRecords.Read
		if verifyData {
			read = tarpstorage.GraphRecords.Verify
		}
		for k, err := range keys {
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			value, err := read(ctx, snap, k, checkVertexHeaderSize)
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

func keysInBounds(ctx context.Context, snap *tarp.Snapshot, bounds scanBounds, reverse bool, admit func(int) error) iter.Seq2[[]byte, error] {
	options := scanOptions(reverse)
	return tarpstorage.GraphRecords.Keys(ctx, snap, bounds.lower, bounds.upper, admit, options...)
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
	return r.verifiedVertexBytes(ctx, snap, gen, includes, nil, nil)
}

// VerifiedVertexBytesWithReadCharge is the complete, ordered pair traversal,
// including elapsed rows. Admit each encoded key before decoding and charge
// the matched attachment before materializing its verified DATA.
func (r *Rows[K, V]) VerifiedVertexBytesWithReadCharge(ctx context.Context, snap *tarp.Snapshot, gen uint64, admitKey func(int) error, charge func(K, VertexHeader, int) error) iter.Seq2[VertexEntry[K, []byte], error] {
	return r.verifiedVertexBytes(ctx, snap, gen, nil, admitKey, charge)
}

func (r *Rows[K, V]) verifiedVertexBytes(ctx context.Context, snap *tarp.Snapshot, gen uint64, includes func(K) bool, admitKey func(int) error, charge func(K, VertexHeader, int) error) iter.Seq2[VertexEntry[K, []byte], error] {
	return r.vertexRecordsInBounds(ctx, snap, gen, false, includes, verifiedVertexBounds(ctx, snap, gen), charge, admitKey)
}

type vertexRecordPair[K comparable] struct {
	key         K
	physicalKey []byte
	header      VertexHeader
}

func (p vertexRecordPair[K]) encodedKey() []byte {
	return p.physicalKey[graphImageFamilyOffset+1:]
}

func (p vertexRecordPair[K]) read(ctx context.Context, snap *tarp.Snapshot) (Vertex[[]byte], error) {
	value, err := readAdmittedVertexAttachment(ctx, snap, p.physicalKey, p.header.PayloadBytes)
	if err != nil {
		return Vertex[[]byte]{}, err
	}
	return matchVertexAttachment(p.header, value)
}

func verifiedVertexBounds(ctx context.Context, snap *tarp.Snapshot, gen uint64) func(byte, []byte) (scanBounds, error) {
	return func(family byte, prefix []byte) (scanBounds, error) {
		if family == rowcodec.VertexFamily {
			if err := verifyGraphFamilyBounds(ctx, snap, gen, prefix); err != nil {
				return scanBounds{}, err
			}
		}
		return prefixBounds(prefix), nil
	}
}

func (r *Rows[K, V]) vertexRecordsInBounds(ctx context.Context, snap *tarp.Snapshot, gen uint64, reverse bool,
	includes func(K) bool, bounds func(byte, []byte) (scanBounds, error), charge func(K, VertexHeader, int) error, admitKey func(int) error,
) iter.Seq2[VertexEntry[K, []byte], error] {
	return func(yield func(VertexEntry[K, []byte], error) bool) {
		var zero VertexEntry[K, []byte]
		for pair, err := range r.vertexPairsInBounds(ctx, snap, gen, reverse, includes, bounds, admitKey) {
			if err == nil && charge != nil {
				err = charge(pair.key, pair.header, len(pair.physicalKey))
			}
			if err != nil {
				yield(zero, err)
				return
			}
			vertex, err := pair.read(ctx, snap)
			if err != nil {
				yield(zero, err)
				return
			}
			if !yield(VertexEntry[K, []byte]{Key: pair.key, Vertex: vertex}, nil) {
				return
			}
		}
	}
}

// The complete pair traversal can advance ordered headers without reading
// attachment DATA. Selective recovery still verifies all physical DATA.
func (r *Rows[K, V]) vertexPairsInBounds(ctx context.Context, snap *tarp.Snapshot, gen uint64, reverse bool,
	includes func(K) bool, bounds func(byte, []byte) (scanBounds, error), admitKey func(int) error,
) iter.Seq2[vertexRecordPair[K], error] {
	return func(yield func(vertexRecordPair[K], error) bool) {
		var zero vertexRecordPair[K]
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
		projections := keysInBounds(ctx, snap, metadata, reverse, admitKey)
		if includes != nil {
			projections = r.selectVertexProjectionKeys(ctx, snap, projections, includes)
		}
		next, stop := iter.Pull2(projectedEntries(ctx, snap, projections, true))
		defer stop()
		for physical, err := range keysInBounds(ctx, snap, vertices, reverse, admitKey) {
			if err != nil {
				yield(zero, err)
				return
			}
			k, err := r.decodeVertexKey(physical)
			if err != nil {
				yield(zero, err)
				return
			}
			if includes != nil && !includes(k) {
				if err := verifyDiscardedVertexDATA(ctx, snap, physical); err != nil {
					yield(zero, err)
					return
				}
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
			header, err := matchVertexHeader(physical, meta, len(first))
			if err != nil {
				yield(zero, err)
				return
			}
			if !yield(vertexRecordPair[K]{key: k, physicalKey: physical, header: header}, nil) {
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

// Verify the physical attachment and reject any width that differs from
// the exact width already admitted from its header.
func readAdmittedVertexAttachment(ctx context.Context, snap *tarp.Snapshot, key []byte, payloadBytes uint64) ([]byte, error) {
	value, err := tarpstorage.GraphRecords.Verify(ctx, snap, key, func(bytes int64) error {
		if bytes < rowcodec.MetadataSize || uint64(bytes-rowcodec.MetadataSize) != payloadBytes {
			return fmt.Errorf("%w: indexed Vertex attachment size differs from its header", ErrInvalidRow)
		}
		return nil
	})
	if errors.Is(err, tarp.ErrNotFound) {
		return nil, fmt.Errorf("%w: missing indexed Vertex attachment", ErrInvalidRow)
	}
	return value, err
}

func (r *Rows[K, V]) selectVertexProjectionKeys(ctx context.Context, snap *tarp.Snapshot, keys iter.Seq2[[]byte, error], includes func(K) bool) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		for physical, err := range keys {
			if err != nil {
				yield(nil, err)
				return
			}
			key, err := r.decodeVertexKey(physical)
			if err != nil {
				yield(nil, err)
				return
			}
			if !includes(key) {
				if err := verifyDiscardedVertexDATA(ctx, snap, physical); err != nil {
					yield(nil, err)
					return
				}
				continue
			}
			if !yield(physical, nil) {
				return
			}
		}
	}
}

// The applied overlay owns this identity. Check Tarp's indexed record bounds
// and physical DATA integrity without requiring a Graph pair or payload shape.
func verifyDiscardedVertexDATA(ctx context.Context, snap *tarp.Snapshot, key []byte) error {
	_, err := tarpstorage.GraphRecords.Verify(ctx, snap, key, func(int64) error { return nil })
	return err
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
	retirement, err := sourceRetirementPrefix(gen)
	if err != nil {
		return err
	}
	if err := unknown(lower, retirement); err != nil {
		return err
	}
	head, err := readManifest(ctx, snap)
	// Standalone Vertex rows have no manifest and own no Source retirement
	// records. A managed retirement still requires its exact locator.
	if err != nil && !errors.Is(err, tarp.ErrNotFound) {
		return err
	}
	_, retirementEnd := tarp.PrefixRange(retirement)
	if head.sourceRetirement == gen {
		if _, err := readSourceRetirementLedger(ctx, snap, head); err != nil {
			return err
		}
	} else if err := unknown(retirement, retirementEnd); err != nil {
		return err
	}
	if err := unknown(retirementEnd, header.upper); err != nil {
		return err
	}
	_, err = VertexExpiryWatermark(ctx, snap, gen)
	return err
}

// VerifiedVertices is the recovery traversal. Each verified payload is
// decoded once before rebuilding the serving indexes.
func (r *Rows[K, V]) VerifiedVertices(ctx context.Context, snap *tarp.Snapshot, gen uint64) iter.Seq2[VertexEntry[K, V], error] {
	return func(yield func(VertexEntry[K, V], error) bool) {
		for row, err := range r.verifiedVertexRecords(ctx, snap, gen) {
			if !yield(row.entry, err) || err != nil {
				return
			}
		}
	}
}

type verifiedVertexRecord[K comparable, V any] struct {
	entry   VertexEntry[K, V]
	ordered []byte
}

func (r *Rows[K, V]) verifiedVertexRecords(ctx context.Context, snap *tarp.Snapshot, gen uint64) iter.Seq2[verifiedVertexRecord[K, V], error] {
	return func(yield func(verifiedVertexRecord[K, V], error) bool) {
		var zero verifiedVertexRecord[K, V]
		for pair, err := range r.vertexPairsInBounds(ctx, snap, gen, false, nil, verifiedVertexBounds(ctx, snap, gen), nil) {
			if err != nil {
				yield(zero, err)
				return
			}
			raw, err := pair.read(ctx, snap)
			if err != nil {
				yield(zero, err)
				return
			}
			v, err := r.DecodeVertexBytes(pair.key, raw)
			if err != nil {
				yield(zero, err)
				return
			}
			if !yield(verifiedVertexRecord[K, V]{VertexEntry[K, V]{pair.key, v}, pair.encodedKey()}, nil) {
				return
			}
		}
	}
}
