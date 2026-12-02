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
	"github.com/anaregdesign/lantern/core/hlc"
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

func readRow[T any](snap *tarp.Snapshot, key []byte, decode func([]byte) (T, error)) (T, bool, error) {
	return readChargedRow(snap, key, decode, nil)
}

func readChargedRow[T any](snap *tarp.Snapshot, key []byte, decode func([]byte) (T, error), charge func(int) error) (T, bool, error) {
	var zero T
	value, err := snap.Get(key)
	absent := errors.Is(err, tarp.ErrNotFound)
	if err != nil && !absent {
		return zero, false, err
	}
	if charge != nil {
		if chargeErr := charge(len(key) + len(value)); chargeErr != nil {
			return zero, false, chargeErr
		}
	}
	if absent {
		return zero, false, nil
	}
	result, err := decode(value)
	if err != nil {
		return zero, false, err
	}
	return result, true, nil
}

func (r *Rows[K, V]) GetVertex(snap *tarp.Snapshot, gen uint64, k K) (Vertex[V], bool, error) {
	key, err := r.vertexKey(gen, vertexFamily, k)
	if err != nil {
		return Vertex[V]{}, false, err
	}
	return readRow(snap, key, func(data []byte) (Vertex[V], error) { return r.decodeVertex(k, data) })
}

// GetVertexBytes reads a physical Vertex and its original application bytes.
func (r *Rows[K, V]) GetVertexBytes(snap *tarp.Snapshot, gen uint64, k K) (Vertex[[]byte], bool, error) {
	key, err := r.vertexKey(gen, vertexFamily, k)
	if err != nil {
		return Vertex[[]byte]{}, false, err
	}
	return readRow(snap, key, func(data []byte) (Vertex[[]byte], error) {
		expiration, stamp, err := parseMetadata(data)
		if err != nil {
			return Vertex[[]byte]{}, err
		}
		return Vertex[[]byte]{Value: data[metadataSize:], Expiration: expiration, HLC: stamp}, nil
	})
}

func (r *Rows[K, V]) PutVertex(b Writer, gen uint64, k K, v Vertex[V]) error {
	key, err := r.vertexKey(gen, vertexFamily, k)
	if err != nil {
		return err
	}
	data, err := r.encodeVertex(k, v)
	if err != nil {
		return err
	}
	// The small projection shares the entire commit (including generation
	// switches), and can answer TTL without ever loading a Vertex payload.
	projection, err := r.vertexKey(gen, vertexMetadataFamily, k)
	if err != nil {
		return err
	}
	b, err = r.vertexWriter(b, k, key, data)
	if err != nil {
		return err
	}
	b.Put(key, data)
	b.Put(projection, data[:metadataSize])
	return nil
}

func (r *Rows[K, V]) DeleteVertex(b Writer, gen uint64, k K) error {
	key, err := r.vertexKey(gen, vertexFamily, k)
	if err != nil {
		return err
	}
	projection, err := r.vertexKey(gen, vertexMetadataFamily, k)
	if err != nil {
		return err
	}
	b, err = r.vertexWriter(b, k, key, nil)
	if err != nil {
		return err
	}
	b.Delete(key)
	b.Delete(projection)
	return nil
}

func (r *Rows[K, V]) GetEdge(snap *tarp.Snapshot, gen uint64, k EdgeKey[K]) (Edge, bool, error) {
	key, err := r.edgeKey(gen, edgeFamily, k)
	if err != nil {
		return Edge{}, false, err
	}
	return readRow(snap, key, decodeEdge)
}

// VerifyNoEdgeRows proves complete absence of the bucket, including the
// incoming projection and both Source families, on one pinned cut.
func (r *Rows[K, V]) VerifyNoEdgeRows(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K]) error {
	primary, incoming, err := r.edgeKeys(gen, key)
	if err != nil {
		return err
	}
	for _, physical := range [][]byte{primary, incoming} {
		if _, err := snap.Get(physical); err == nil {
			return fmt.Errorf("%w: Edge bucket is not absent", ErrInvalidRow)
		} else if !errors.Is(err, tarp.ErrNotFound) {
			return err
		}
	}
	for _, family := range [...]byte{sourceFamily, sourceOrderFamily} {
		prefix, err := r.edgeKey(gen, family, key)
		if err != nil {
			return err
		}
		bounds := prefixBounds(prefix)
		for _, err := range snap.KeysRange(ctx, bounds.lower, bounds.upper) {
			if err != nil {
				return err
			}
			return fmt.Errorf("%w: orphan Source rows without an Edge", ErrInvalidRow)
		}
	}
	return ctx.Err()
}

func (r *Rows[K, V]) PutEdge(b Writer, gen uint64, k EdgeKey[K], e Edge) error {
	key, incoming, err := r.edgeKeys(gen, k)
	if err != nil {
		return err
	}
	b.Put(key, encodeEdge(e))
	b.Put(incoming, nil)
	return nil
}

// UpdateEdge replaces an existing Edge header without changing its incoming
// key. Use PutEdge when there may be no previously committed header.
func (r *Rows[K, V]) UpdateEdge(b Writer, gen uint64, k EdgeKey[K], e Edge) error {
	key, err := r.edgeKey(gen, edgeFamily, k)
	if err != nil {
		return err
	}
	b.Put(key, encodeEdge(e))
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

func decodeSourceRow(row tarp.Entry) (sourceTuple, SourceEntry, error) {
	tuple, err := sourceTupleCodec.Decode(row.Key)
	if err != nil {
		return tuple, SourceEntry{}, fmt.Errorf("%w: decode source key: %w", ErrInvalidRow, err)
	}
	id, err := sourceIdentity(tuple.Kind, tuple.Identity)
	if err != nil {
		return tuple, SourceEntry{}, err
	}
	source, err := id.decode(row.Value)
	return tuple, SourceEntry{ID: id, Source: source}, err
}

// GetSource reads one reset, local or replicated source by its exact identity.
func (r *Rows[K, V]) GetSource(snap *tarp.Snapshot, gen uint64, k EdgeKey[K], id SourceID) (Source, bool, error) {
	key, err := r.sourceKey(gen, sourceFamily, k, id)
	if err != nil {
		return Source{}, false, err
	}
	return readRow(snap, key, id.decode)
}

// PutSource writes a canonical row without a derived
// ordering key. Use ReplaceSource for writes to certified generations.
func (r *Rows[K, V]) PutSource(b Writer, gen uint64, k EdgeKey[K], id SourceID, s Source) error {
	if s.DerivedAggregate && !id.IsReset() {
		return fmt.Errorf("%w: aggregate provenance on Add", ErrInvalidRow)
	}
	key, err := r.sourceKey(gen, sourceFamily, k, id)
	if err != nil {
		return err
	}
	b.Put(key, encodeSource(s))
	return nil
}

// DeleteSource removes an identity from an uncertified generation. Use
// ReplaceSource with the previous value when the order projection exists.
func (r *Rows[K, V]) DeleteSource(b Writer, gen uint64, k EdgeKey[K], id SourceID) error {
	key, err := r.sourceKey(gen, sourceFamily, k, id)
	if err != nil {
		return err
	}
	b.Delete(key)
	return nil
}
