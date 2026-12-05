package graphstore

import (
	"context"
	"encoding/binary"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

// TrackVertexWrites observes the encoded Vertex postimages for Search.
// The callback receives the logical identity, whether the row differs from
// the pinned preimage, and a borrowed encoded value (nil on Delete). It must
// not publish anything, because a caller may repeat the same batch plan.
func (r *Rows[K, V]) TrackVertexWrites(ctx context.Context, preimage *tarp.Snapshot, writer Writer, visit func(K, bool, []byte) error) *VertexWriteTracker[K, V] {
	return &VertexWriteTracker[K, V]{Writer: writer, rows: r, ctx: ctx, preimage: preimage, visit: visit}
}

// DecodeVertexPostimage decodes the value of a present Vertex row observed by
// TrackVertexWrites. Deletion outcomes have no value to decode.
func (r *Rows[K, V]) DecodeVertexPostimage(key K, value []byte) (Vertex[V], error) {
	return r.decodeVertex(key, value)
}

// VertexWriteTracker forwards writes and records read or decoding errors
// separately from the Writer, which has no error return.
type VertexWriteTracker[K comparable, V any] struct {
	Writer
	rows     *Rows[K, V]
	ctx      context.Context
	preimage *tarp.Snapshot
	visit    func(K, bool, []byte) error
	err      error
}

func (w *VertexWriteTracker[K, V]) underlyingGraphWriter() Writer {
	return w.Writer
}

func (w *VertexWriteTracker[K, V]) Put(key, value []byte) {
	w.observe(key, value)
	w.Writer.Put(key, value)
}

func (w *VertexWriteTracker[K, V]) Delete(key []byte) {
	w.observe(key, nil)
	w.Writer.Delete(key)
}

func (w *VertexWriteTracker[K, V]) observe(key, value []byte) {
	if w.err != nil || len(key) < 10 || key[0] != rowcodec.GraphDomain || key[9] != rowcodec.VertexFamily {
		return
	}
	k, err := w.rows.decodeVertexKey(key)
	if err != nil {
		w.err = err
		return
	}
	var header []byte
	if value != nil {
		header, err = encodeVertexHeader(value)
		if err != nil {
			w.err = err
			return
		}
	}
	w.err = w.observeVertex(k, binary.BigEndian.Uint64(key[1:9]), value, header)
}

// A typed Vertex writer already owns the identity and both physical rows.
// Observe its postimage once and let it write directly to the batch. A writer
// with different codecs, or a raw stager, stays on the physical-key adapter.
func (r *Rows[K, V]) vertexWriter(b Writer, k K, gen uint64, value, header []byte) (Writer, error) {
	if w, ok := b.(*VertexWriteTracker[K, V]); ok && w.rows == r {
		if w.err == nil {
			w.err = w.observeVertex(k, gen, value, header)
		}
		return w.Writer, w.err
	}
	return b, nil
}

func (w *VertexWriteTracker[K, V]) observeVertex(k K, gen uint64, value, header []byte) error {
	old, found, err := w.rows.GetVertexHeader(w.ctx, w.preimage, gen, k)
	if err != nil {
		return err
	}
	if header == nil {
		return w.visit(k, found, nil)
	}
	next, err := parseVertexHeader(header)
	if err != nil {
		return err
	}
	return w.visit(k, !found || old != next, value)
}

func (w *VertexWriteTracker[K, V]) Err() error { return w.err }
