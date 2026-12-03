package dataruntime

import (
	"context"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/application/graphread"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

const (
	// A Vertex has one oneof and at most two WKT children. Account for
	// decoded and namespace-mapped message shells, per-position result
	// slices, the distinct-key plan, and allocator rounding.
	vertexPositionBytes = 2 << 10
	// Stored payloads include the immutable protobuf key. Two times the
	// payload covers the retained variable fields and backing-array growth;
	// fetch/decode additionally overlaps owned Tarp bytes, decoder buffers,
	// and key encoding scratch for this one lookup.
	vertexRetainedFactor = 2
	vertexFetchFactor    = 8
)

type vertexMaterialization struct {
	reserve  rpcwire.ResponseMaterialization
	base     uint64
	retained uint64
}

func (s *Executor) readVertexResults(ctx context.Context, keys []string) ([]*pb.Vertex, []string, error) {
	borrow := borrowVertexRead(s.withPriorGraphRows)
	copyValue := func(vertex *pb.Vertex) (*pb.Vertex, error) { return detachedGraphVertex(vertex), nil }
	if reserve := rpcwire.ResponseMaterializationFrom(ctx); reserve != nil && s.runtime.GraphStore() != nil {
		materialization := vertexMaterialization{reserve: reserve, base: vertexPositionBytes * uint64(len(keys))}
		if err := reserve(materialization.base); err != nil {
			return nil, nil, err
		}
		borrow = materialization.borrow(s.withPriorGraphRows)
		copyValue = materialization.copyValue
	}
	return graphread.GetVertices(ctx, borrow, keys, vertexReadResult, copyValue)
}

func (b *vertexMaterialization) borrow(capture func(context.Context, func(graphRead) error) error) graphread.BorrowVertices[*pb.Vertex] {
	return borrowVertexRead(func(ctx context.Context, visit func(graphRead) error) error {
		return capture(ctx, func(read graphRead) error {
			// GetVertices clears the discarded cut's result references
			// before reading. The HTTP owner keeps its prior high-water.
			b.retained = b.base
			read.vertexMaterialization = b
			return visit(read)
		})
	})
}

func (b *vertexMaterialization) fetch(ctx context.Context, read graphRead, key string) (*pb.Vertex, bool, error) {
	keyScratch := vertexFetchFactor * uint64(len(key))
	if err := b.reserve(b.retained + keyScratch); err != nil {
		return nil, false, err
	}
	header, found, err := read.rows.GetVertexHeader(ctx, read.cut.Snapshot, read.cut.Generation, key)
	if err != nil || !found {
		return nil, false, graphReadError(err)
	}
	if header.PayloadBytes > tarpstorage.GraphMaxRecordBytes {
		return nil, false, graphReadError(graphstore.ErrInvalidRow)
	}
	retained := b.retained
	if cache.IsLiveAt(header.Metadata.Expiration, read.now) {
		retained += vertexRetainedFactor * header.PayloadBytes
	}
	if err := b.reserve(retained + keyScratch + vertexFetchFactor*header.PayloadBytes); err != nil {
		return nil, false, err
	}
	b.retained = retained
	// Retain the normal full-read validation, including for elapsed rows.
	// Header sizing and the verified attachment both borrow this exact pin.
	vertex, found, err := read.rows.VertexAt(read.cut.Rows(), key, read.now)
	return vertex, found, graphReadError(err)
}

func (b *vertexMaterialization) copyValue(vertex *pb.Vertex) (*pb.Vertex, error) {
	if vertex == nil {
		return nil, nil
	}
	// Clone copies mutable byte and unknown fields. Immutable keys and
	// string values share the decoded storage, including the logical key
	// substring selected later by namespace mapping.
	variable := uint64(len(vertex.GetBytes())) + uint64(len(vertex.ProtoReflect().GetUnknown()))
	if expiry := vertex.GetExpiration(); expiry != nil {
		variable += uint64(len(expiry.ProtoReflect().GetUnknown()))
	}
	if stamp := vertex.GetTimestamp(); stamp != nil {
		variable += uint64(len(stamp.ProtoReflect().GetUnknown()))
	}
	if duration := vertex.GetDuration(); duration != nil {
		variable += uint64(len(duration.ProtoReflect().GetUnknown()))
	}
	retained := b.retained + vertexRetainedFactor*variable
	if err := b.reserve(retained); err != nil {
		return nil, err
	}
	b.retained = retained
	return detachedGraphVertex(vertex), nil
}
