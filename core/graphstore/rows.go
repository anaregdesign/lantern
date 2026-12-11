package graphstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"time"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

// Rows encodes one graph's physical records. Its methods borrow the caller's
// snapshot or write batch, so graph transitions, receipts and origin progress
// can share one commit. The caller serializes conflicting read-modify-writes
// and discards the entire batch on any preparation error.
type Rows[K comparable, V any] struct {
	keys     tarp.Codec[K]
	values   tarp.Codec[V]
	validate func(key K, value V, expiration time.Time) error
}

// NewRows binds deterministic, reversible codecs. The key codec supplies the
// projection whose byte order and raw byte prefixes scans use. StringCodec
// is the identity projection for string keys. Value codecs must preserve all
// distinct present values, including nil when supported by the application.
func NewRows[K comparable, V any](keys tarp.Codec[K], values tarp.Codec[V]) (*Rows[K, V], error) {
	if nilCodec(keys) || nilCodec(values) {
		return nil, fmt.Errorf("%w: nil graph codec", ErrInvalidRow)
	}
	return &Rows[K, V]{keys: keys, values: values}, nil
}

// NewValidatedRows additionally checks the application value against the
// graph identity and deadline whenever a full vertex is written or decoded.
// Metadata-only operations never load the value.
func NewValidatedRows[K comparable, V any](keys tarp.Codec[K], values tarp.Codec[V], validate func(K, V, time.Time) error) (*Rows[K, V], error) {
	r, err := NewRows(keys, values)
	if err != nil {
		return nil, err
	}
	if validate == nil {
		return nil, fmt.Errorf("%w: nil vertex validator", ErrInvalidRow)
	}
	r.validate = validate
	return r, nil
}

// ValueMatches compares an application value to its exact stored representation.
func (r *Rows[K, V]) ValueMatches(value V, stored []byte) (bool, error) {
	encoded, err := r.values.Encode(value)
	return err == nil && bytes.Equal(encoded, stored), err
}

func nilCodec(c any) bool {
	if c == nil {
		return true
	}
	v := reflect.ValueOf(c)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

type Vertex[V any] struct {
	Value      V
	Expiration time.Time
	HLC        hlc.Timestamp
}

type EdgeKey[K comparable] = graph.EdgeKey[K]

// Edge holds the reset floor and the high-water mark of local Add ordinals.
// Weight, TTL and aggregate provenance belong to Source rows.
type Edge struct {
	HLC         hlc.Timestamp
	LastOrdinal uint64
}

type Source struct {
	Weight           float32
	Expiration       time.Time
	HLC              hlc.Timestamp
	DerivedAggregate bool
}

// SourceID identifies the reset source (zero), an original replicated Add
// (ContribID) or a local Add (positive Ordinal).
type SourceID struct {
	ContribID [24]byte
	Ordinal   uint64
}

func (s Source) Equal(other Source) bool {
	return math.Float32bits(s.Weight) == math.Float32bits(other.Weight) &&
		s.Expiration.Equal(other.Expiration) && s.HLC == other.HLC && s.DerivedAggregate == other.DerivedAggregate
}

func (id SourceID) IsReset() bool { return id == (SourceID{}) }

type FloorKey[K comparable] struct {
	Kind            FloorKind
	Key, Tail, Head K
	ContribID       [24]byte
}

type Floor struct {
	HLC        hlc.Timestamp
	Expiration time.Time
}

type VertexEntry[K comparable, V any] struct {
	Key    K
	Vertex Vertex[V]
}
type EdgeEntry[K comparable] struct {
	Key  EdgeKey[K]
	Edge Edge
}
type SourceEntry struct {
	ID     SourceID
	Source Source
}
type FloorEntry[K comparable] struct {
	Key   FloorKey[K]
	Floor Floor
}

func (r *Rows[K, V]) GetVertex(snap *tarp.Snapshot, gen uint64, k K) (Vertex[V], bool, error) {
	vertex, found, err := r.GetVertexBytes(snap, gen, k)
	if err != nil || !found {
		return Vertex[V]{}, found, err
	}
	value, err := r.DecodeVertexBytes(k, vertex)
	return value, err == nil, err
}

// GetVertexBytes verifies the attached record against its authoritative
// header and returns the original application bytes from the same snapshot.
func (r *Rows[K, V]) GetVertexBytes(snap *tarp.Snapshot, gen uint64, k K) (Vertex[[]byte], bool, error) {
	return r.GetVertexBytesWithReadCharge(context.Background(), snap, gen, k, nil)
}

// GetVertexBytesWithReadCharge charges the encoded attachment key and the
// header's proven width before reading the attachment. The caller must admit
// key construction and the header probe before calling it.
func (r *Rows[K, V]) GetVertexBytesWithReadCharge(ctx context.Context, snap *tarp.Snapshot, gen uint64, k K, charge func(int) error) (Vertex[[]byte], bool, error) {
	header, retained, err := r.readVertexHeader(ctx, snap, gen, k, nil)
	if err != nil {
		return Vertex[[]byte]{}, false, err
	}
	key, err := r.vertexKey(gen, rowcodec.VertexFamily, k)
	if err != nil {
		return Vertex[[]byte]{}, false, err
	}
	var chargeErr error
	if charge != nil {
		cost := len(key)
		if retained {
			cost += rowcodec.MetadataSize
			if header.PayloadBytes > uint64(math.MaxInt-cost) {
				return Vertex[[]byte]{}, false, fmt.Errorf("%w: Vertex attachment size exceeds the read charge range", ErrInvalidRow)
			}
			cost += int(header.PayloadBytes)
		}
		chargeErr = charge(cost)
	}
	if chargeErr != nil || !retained {
		// A refusal still checks pair presence without loading the attachment.
		attached, err := rowExists(ctx, snap, string(key))
		if err != nil {
			return Vertex[[]byte]{}, false, err
		}
		if attached != retained {
			return Vertex[[]byte]{}, false, fmt.Errorf("%w: unpaired Vertex header and attachment", ErrInvalidRow)
		}
		return Vertex[[]byte]{}, false, chargeErr
	}
	data, err := tarpstorage.GraphRecords.Read(ctx, snap, key, func(size int64) error {
		if size < rowcodec.MetadataSize || uint64(size-rowcodec.MetadataSize) != header.PayloadBytes {
			return fmt.Errorf("%w: Vertex attachment size differs from its header", ErrInvalidRow)
		}
		return nil
	})
	if errors.Is(err, tarp.ErrNotFound) {
		err = fmt.Errorf("%w: Vertex header has no attachment", ErrInvalidRow)
	}
	if err != nil {
		return Vertex[[]byte]{}, false, err
	}
	vertex, err := matchVertexAttachment(header, data)
	return vertex, err == nil, err
}

func (r *Rows[K, V]) PutVertex(b Writer, gen uint64, k K, v Vertex[V]) error {
	key, err := r.vertexKey(gen, rowcodec.VertexFamily, k)
	if err != nil {
		return err
	}
	data, err := r.encodeVertex(k, v)
	if err != nil {
		return err
	}
	projection, err := r.vertexKey(gen, rowcodec.VertexMetadataFamily, k)
	if err != nil {
		return err
	}
	header, err := encodeVertexHeader(data)
	if err != nil {
		return err
	}
	b, err = r.vertexWriter(b, k, gen, data, header)
	if err != nil {
		return err
	}
	b.Put(key, data)
	b.Put(projection, header)
	return nil
}

func (r *Rows[K, V]) DeleteVertex(b Writer, gen uint64, k K) error {
	key, err := r.vertexKey(gen, rowcodec.VertexFamily, k)
	if err != nil {
		return err
	}
	projection, err := r.vertexKey(gen, rowcodec.VertexMetadataFamily, k)
	if err != nil {
		return err
	}
	b, err = r.vertexWriter(b, k, gen, nil, nil)
	if err != nil {
		return err
	}
	b.Delete(key)
	b.Delete(projection)
	return nil
}

func (r *Rows[K, V]) GetEdge(snap *tarp.Snapshot, gen uint64, k EdgeKey[K]) (Edge, bool, error) {
	key, err := r.edgeKey(gen, rowcodec.EdgeFamily, k)
	if err != nil {
		return Edge{}, false, err
	}
	header, found, err := readEdgeSourceHeader(context.Background(), snap, key, nil)
	return header.edge, found, err
}

// VerifyNoEdgeRows proves complete absence of the bucket, including the
// incoming projection and both Source families, on one pinned cut.
func (r *Rows[K, V]) VerifyNoEdgeRows(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K]) error {
	primary, incoming, err := r.edgeKeys(gen, key)
	if err != nil {
		return err
	}
	for _, row := range []struct {
		key        []byte
		checkWidth func(int64) error
	}{
		{primary, checkEdgeValueWidth},
		{incoming, rowcodec.RequireValueWidth(0, "incoming Edge row")},
	} {
		if _, err := tarpstorage.GraphRecords.Read(ctx, snap, row.key, row.checkWidth); err == nil {
			return fmt.Errorf("%w: Edge bucket is not absent", ErrInvalidRow)
		} else if !errors.Is(err, tarp.ErrNotFound) {
			return err
		}
	}
	for _, family := range [...]byte{rowcodec.SourceFamily, rowcodec.SourceOrderFamily} {
		prefix, err := r.edgeKey(gen, family, key)
		if err != nil {
			return err
		}
		ranges, err := sourceRanges(ctx, snap, gen, family, prefixBounds(prefix))
		if err != nil {
			return err
		}
		for bounds, err := range ranges {
			if err != nil {
				return err
			}
			for _, err := range snap.KeysRange(ctx, bounds.lower, bounds.upper) {
				if err != nil {
					return err
				}
				return fmt.Errorf("%w: orphan Source rows without an Edge", ErrInvalidRow)
			}
		}
	}
	return ctx.Err()
}

func (r *Rows[K, V]) PutEdge(b Writer, gen uint64, k EdgeKey[K], e Edge) error {
	key, incoming, err := r.edgeKeys(gen, k)
	if err != nil {
		return err
	}
	value, err := r.edgeValueForWriter(b, gen, k, e)
	if err != nil {
		return err
	}
	b.Put(key, value)
	b.Put(incoming, nil)
	return nil
}

// UpdateEdge replaces an existing Edge header without changing its incoming
// key. Use PutEdge when there may be no previously committed header.
func (r *Rows[K, V]) UpdateEdge(b Writer, gen uint64, k EdgeKey[K], e Edge) error {
	key, err := r.edgeKey(gen, rowcodec.EdgeFamily, k)
	if err != nil {
		return err
	}
	value, err := r.edgeValueForWriter(b, gen, k, e)
	if err != nil {
		return err
	}
	b.Put(key, value)
	return nil
}

// DeleteEdge stages deletion of the header and its incoming key. Call
// DeleteSources when removing the bucket's sources; resets can independently
// preserve newer contributions.
func (r *Rows[K, V]) DeleteEdge(b Writer, gen uint64, k EdgeKey[K]) error {
	key, incoming, err := r.edgeKeys(gen, k)
	if err != nil {
		return err
	}
	b.Delete(key)
	b.Delete(incoming)
	return nil
}

func (id SourceID) decode(data []byte) (Source, error) {
	s, err := decodeSource(data)
	if err == nil && s.DerivedAggregate && !id.IsReset() {
		return Source{}, fmt.Errorf("%w: aggregate provenance on Add", ErrInvalidRow)
	}
	return s, err
}

func decodeSourceRow(row tarp.Entry) (physicalSourceTuple, SourceEntry, error) {
	scoped, err := rowcodec.ScopedSourceTupleCodec.Decode(row.Key)
	if err == nil && scoped.Incarnation == 0 {
		return physicalSourceTuple{}, SourceEntry{}, fmt.Errorf("%w: zero scoped Source incarnation", ErrInvalidRow)
	}
	if err != nil {
		legacy, err := rowcodec.SourceTupleCodec.Decode(row.Key)
		if err != nil {
			return physicalSourceTuple{}, SourceEntry{}, fmt.Errorf("%w: decode source key: %w", ErrInvalidRow, err)
		}
		scoped = rowcodec.ScopedSourceTuple{Edge: legacy.Edge, Kind: legacy.Kind, Identity: legacy.Identity}
	}
	tuple := physicalSourceTuple{scoped}
	id, err := sourceIdentity(tuple.Kind, tuple.Identity)
	if err != nil {
		return tuple, SourceEntry{}, err
	}
	source, err := id.decode(row.Value)
	return tuple, SourceEntry{ID: id, Source: source}, err
}

// GetSource reads one reset, local or replicated source by its exact identity.
func (r *Rows[K, V]) GetSource(snap *tarp.Snapshot, gen uint64, k EdgeKey[K], id SourceID) (Source, bool, error) {
	selected, err := r.edgeSourceScopeOnCut(context.Background(), snap, gen, k)
	if err != nil {
		return Source{}, false, err
	}
	tuple, err := selected.sourceTuple(id)
	if err != nil {
		return Source{}, false, err
	}
	key, err := tuple.PrimaryKey()
	if err != nil {
		return Source{}, false, err
	}
	return rowcodec.ReadSized(context.Background(), snap, key, id.decode, nil, checkSourceValueWidth)
}

// PutSource writes a canonical row without a derived
// ordering key. Use ReplaceSource for writes to certified generations.
func (r *Rows[K, V]) PutSource(b Writer, gen uint64, k EdgeKey[K], id SourceID, s Source) error {
	if s.DerivedAggregate && !id.IsReset() {
		return fmt.Errorf("%w: aggregate provenance on Add", ErrInvalidRow)
	}
	tuple, err := r.sourceTupleForWriter(b, gen, k, id)
	if err != nil {
		return err
	}
	key, err := tuple.PrimaryKey()
	if err != nil {
		return err
	}
	b.Put(key, encodeSource(s))
	return nil
}

// DeleteSource removes an identity from an uncertified generation. Use
// ReplaceSource with the previous value when the order projection exists.
func (r *Rows[K, V]) DeleteSource(b Writer, gen uint64, k EdgeKey[K], id SourceID) error {
	tuple, err := r.sourceTupleForWriter(b, gen, k, id)
	if err != nil {
		return err
	}
	key, err := tuple.PrimaryKey()
	if err != nil {
		return err
	}
	b.Delete(key)
	return nil
}
