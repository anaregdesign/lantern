package graphstore

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// Rows encodes one graph's physical records. Its methods borrow the caller's
// snapshot or write batch, so graph transitions, receipts and origin progress
// can share one commit. The caller serializes conflicting read-modify-writes
// and discards the entire batch on any preparation error.
type Rows[K comparable, V any] struct {
	keys        tarp.Codec[K]
	values      tarp.Codec[V]
	checkVertex func(K, Vertex[V]) error
}

// NewRows binds deterministic, reversible codecs. The key codec supplies the
// projection whose byte order and raw byte prefixes scans use. StringCodec
// is the identity projection for string keys. Value codecs must preserve all
// distinct present values, including nil when supported by the application.
// A value codec with ValidateVertexMetadata(K, Vertex[V]) error can check
// metadata repeated in its payload against the authoritative key and header.
func NewRows[K comparable, V any](keys tarp.Codec[K], values tarp.Codec[V]) (*Rows[K, V], error) {
	if nilCodec(keys) || nilCodec(values) {
		return nil, fmt.Errorf("%w: nil graph codec", ErrInvalidRow)
	}
	rows := &Rows[K, V]{keys: keys, values: values}
	if codec, ok := values.(interface{ ValidateVertexMetadata(K, Vertex[V]) error }); ok {
		rows.checkVertex = codec.ValidateVertexMetadata
	}
	return rows, nil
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

type EdgeKey[K comparable] struct{ Tail, Head K }

// Edge holds the surviving LWW floor and the high-water mark for distinct
// local Adds. The reset source is encoded alongside this header to keep a
// single-row fast path for an Edge written by Put alone.
type Edge struct {
	HLC          hlc.Timestamp
	LastOrdinal  uint64
	inlineSource *Source
}

// WithResetSource constructs a header with the supplied source at the reset
// identity. Runtime writers staging multiple kinds use StageEdgeSource.
func (e Edge) WithResetSource(source *Source) Edge {
	e.inlineSource = source
	return e
}

// ResetSource is a direct lookup of the source with the reset identity.
func (e Edge) ResetSource() (Source, bool) {
	if e.inlineSource == nil {
		return Source{}, false
	}
	return *e.inlineSource, true
}

type Source struct {
	Weight           float32
	Expiration       time.Time
	HLC              hlc.Timestamp
	DerivedAggregate bool
}

// SourceID addresses one contribution within an Edge. The zero identity is
// reserved for the contribution produced by a reset. An Add has either a
// replicated identity or a positive local ordinal.
type SourceID struct {
	ContribID [24]byte
	Ordinal   uint64
}

// IsReset reports whether the identity is assigned to a reset contribution.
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
	return r.getVertex(snap, gen, k, nil)
}

func (r *Rows[K, V]) getVertex(snap *tarp.Snapshot, gen uint64, k K, charge func(int) error) (Vertex[V], bool, error) {
	key, err := r.vertexKey(gen, vertexFamily, k)
	if err != nil {
		return Vertex[V]{}, false, err
	}
	return readChargedRow(snap, key, func(data []byte) (Vertex[V], error) {
		return r.decodeVertex(k, data)
	}, charge)
}

func (r *Rows[K, V]) PutVertex(b Writer, gen uint64, k K, v Vertex[V]) error {
	key, err := r.vertexKey(gen, vertexFamily, k)
	if err != nil {
		return err
	}
	if err := r.validateVertexMetadata(k, v); err != nil {
		return err
	}
	data, err := r.encodeVertex(v)
	if err != nil {
		return err
	}
	// The small projection shares the entire commit (including generation
	// switches), and can answer TTL without ever loading a Vertex payload.
	projection, err := r.vertexKey(gen, vertexMetadataFamily, k)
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
// DeleteSources when removing the bucket's Adds; resets can independently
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

func decodeAdd(data []byte) (Source, error) {
	s, err := decodeSource(data)
	if err == nil && s.DerivedAggregate {
		return Source{}, fmt.Errorf("%w: aggregate provenance on Add", ErrInvalidRow)
	}
	return s, err
}

func (r *Rows[K, V]) GetSource(snap *tarp.Snapshot, gen uint64, k EdgeKey[K], id SourceID) (Source, bool, error) {
	key, err := r.sourceKey(gen, sourceFamily, k, id)
	if err != nil {
		return Source{}, false, err
	}
	return readRow(snap, key, decodeAdd)
}

// PutSource writes the original canonical row format without a derived
// ordering key. Use ReplaceSource for writes to certified generations.
func (r *Rows[K, V]) PutSource(b Writer, gen uint64, k EdgeKey[K], id SourceID, s Source) error {
	if s.DerivedAggregate {
		return fmt.Errorf("%w: aggregate provenance on Add", ErrInvalidRow)
	}
	key, err := r.sourceKey(gen, sourceFamily, k, id)
	if err != nil {
		return err
	}
	b.Put(key, appendSource(nil, s))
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
