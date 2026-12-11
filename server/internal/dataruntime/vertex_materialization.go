package dataruntime

import (
	"context"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/cache/lru"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/application/graphread"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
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
	// Keep the copy under the cache lock bounded independently of the budget.
	vertexDecodeCacheMaxPayloadBytes = 1 << 20
)

type vertexMaterialization struct {
	reserve     func(uint64) error
	finish      func(uint64) error
	base        uint64
	retained    uint64
	decodeCache *vertexDecodeCache
}

// A cache instance belongs to one serving GraphStore. The key includes exact
// row identity so a newer revision can reuse an unchanged, verified row.
type vertexDecodeCacheKey struct {
	generation uint64
	key        string
	digest     [32]byte
	expiration time.Time
	hlc        hlc.Timestamp
}

type vertexDecodeCache struct {
	mu     sync.Mutex
	limit  uint64
	values *lru.Cache[vertexDecodeCacheKey, *pb.Vertex]
}

func newVertexDecodeCache(limit uint64) *vertexDecodeCache {
	if limit == 0 {
		return nil
	}
	entries := int(min(limit/vertexPositionBytes, uint64(math.MaxInt)))
	return &vertexDecodeCache{limit: limit, values: lru.New[vertexDecodeCacheKey, *pb.Vertex](entries, limit)}
}

// ConfigureVertexDecodeCache installs the optional point-read cache before the
// serving runtime is published. Zero leaves the existing decoded read path.
func (r *ServingRuntime) ConfigureVertexDecodeCache(limit uint64) {
	r.vertexDecodeCache = newVertexDecodeCache(limit)
}

// VertexDecodeCacheStats reports the configured limit and current accounting.
func (r *ServingRuntime) VertexDecodeCacheStats() (uint64, lru.Stats) {
	c := r.vertexDecodeCache
	if c == nil {
		return 0, lru.Stats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.values == nil {
		return c.limit, lru.Stats{}
	}
	return c.limit, c.values.Stats()
}

func (c *vertexDecodeCache) get(key vertexDecodeCacheKey) *pb.Vertex {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.values == nil {
		return nil
	}
	value, _ := c.values.Get(key)
	return cloneCachedVertex(value)
}

// remember transfers the freshly decoded value to the cache if it fits. The
// request retains its fetch reservation while it takes an independent copy.
func (c *vertexDecodeCache) remember(key vertexDecodeCacheKey, value *pb.Vertex, payloadBytes uint64) *pb.Vertex {
	cost := vertexPositionBytes + vertexRetainedFactor*payloadBytes + 2*uint64(len(key.key))
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.values == nil {
		return value
	}
	if cost <= c.limit {
		key.key = strings.Clone(key.key)
	}
	if !c.values.Put(key, value, cost) {
		return value
	}
	return cloneCachedVertex(value)
}

// No request keeps a reference to a retained cache entry after unlocking.
// Protobuf Clone already copies mutable fields but can share strings.
func cloneCachedVertex(value *pb.Vertex) *pb.Vertex {
	if value == nil {
		return nil
	}
	result := detachedGraphVertex(value)
	result.Key = strings.Clone(result.Key)
	if text, ok := result.Value.(*pb.Vertex_String_); ok {
		text.String_ = strings.Clone(text.String_)
	}
	return result
}

func (c *vertexDecodeCache) close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.values = nil
}

func (s *Executor) readVertexResults(ctx context.Context, keys []string) ([]*pb.Vertex, []string, error) {
	reserve := requestbudget.ResponseMaterializationFrom(ctx)
	if reserve == nil || s.runtime.GraphStore() == nil {
		copyValue := func(vertex *pb.Vertex) (*pb.Vertex, error) { return detachedGraphVertex(vertex), nil }
		return graphread.GetVertices(ctx, borrowVertexRead(s.withPriorGraphRows), keys, vertexReadResult, copyValue)
	}
	materialization := newVertexMaterialization(ctx, reserve, vertexPositionBytes*uint64(len(keys)))
	materialization.decodeCache = s.runtime.vertexDecodeCache
	defer func() { _ = materialization.settle(0) }()
	if err := materialization.reserve(materialization.base); err != nil {
		return nil, nil, err
	}
	vertices, missing, err := graphread.GetVertices(ctx, materialization.borrow(s.withPriorGraphRows), keys, vertexReadResult, materialization.copyValue)
	if err != nil {
		return nil, nil, err
	}
	if err := materialization.settle(materialization.retained); err != nil {
		return nil, nil, err
	}
	return vertices, missing, nil
}

func newVertexMaterialization(ctx context.Context, reserve requestbudget.ResponseMaterialization, base uint64) vertexMaterialization {
	workspace := requestbudget.ResponseWorkspaceFrom(ctx)
	if workspace.Reserve != nil && workspace.Finish != nil {
		return vertexMaterialization{reserve: workspace.Reserve, finish: workspace.Finish, base: base}
	}
	return vertexMaterialization{reserve: reserve, base: base}
}

func (b *vertexMaterialization) settle(retained uint64) error {
	finish := b.finish
	b.finish = nil
	if finish == nil {
		return nil
	}
	return finish(retained)
}

func (b *vertexMaterialization) borrow(capture func(context.Context, func(graphRead) error) error) graphread.BorrowVertices[*pb.Vertex] {
	return borrowVertexRead(func(ctx context.Context, visit func(graphRead) error) error {
		return capture(ctx, func(read graphRead) error {
			// The application discards any earlier attempt's results.
			// The HTTP owner keeps its prior high-water.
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
	live := cache.IsLiveAt(header.Metadata.Expiration, read.now)
	if err := b.reserveAttachment(key, header, live, 0, 0); err != nil {
		return nil, false, err
	}
	// Retain the normal full-read validation, including for elapsed rows.
	// Header sizing and the verified attachment both borrow this exact pin.
	if b.decodeCache == nil || !live || header.PayloadBytes <= 1 ||
		header.PayloadBytes > vertexDecodeCacheMaxPayloadBytes || len(key) > vertexDecodeCacheMaxPayloadBytes {
		vertex, found, err := read.rows.VertexAt(read.cut.Rows(), key, read.now)
		return vertex, found, graphReadError(err)
	}
	row, found, err := read.rows.GetVertexBytes(read.cut.Snapshot, read.cut.Generation, key)
	if err != nil || !found {
		return nil, false, graphReadError(err)
	}
	identity := vertexDecodeCacheKey{generation: read.cut.Generation, key: key, digest: header.PayloadDigest,
		expiration: header.Metadata.Expiration, hlc: header.Metadata.HLC}
	if hit := b.decodeCache.get(identity); hit != nil {
		return hit, true, nil
	}
	decoded, err := read.rows.DecodeVertexBytes(key, row)
	if err != nil {
		return nil, false, graphReadError(err)
	}
	if decoded.Value == nil {
		return nil, true, nil
	}
	return b.decodeCache.remember(identity, decoded.Value, header.PayloadBytes), true, nil
}

// Two encoded keys and their transient copies can overlap while pairing
// a row with its header. Each admission budgets from the wider known key.
func vertexRangeKeyWork(encodedBytes int) uint64 {
	return vertexPositionBytes + vertexFetchFactor*uint64(encodedBytes)
}

func (b *vertexMaterialization) reserveRangeKeyWork(encodedBytes int) error {
	return b.reserve(b.retained + vertexRangeKeyWork(encodedBytes))
}

func (b *vertexMaterialization) reserveAttachment(key string, header graphstore.VertexHeader, keep bool, shell, keyWork uint64) error {
	if header.PayloadBytes > tarpstorage.GraphMaxRecordBytes {
		return graphReadError(graphstore.ErrInvalidRow)
	}
	retained := b.retained
	scratch := keyWork + vertexFetchFactor*(uint64(len(key))+header.PayloadBytes)
	if keep {
		retained += shell + vertexRetainedFactor*header.PayloadBytes
	} else {
		scratch += shell
	}
	if err := b.reserve(retained + scratch); err != nil {
		return err
	}
	b.retained = retained
	return nil
}

func (s *Executor) readVertexPage(ctx context.Context, page graphread.KeyPage) ([]*pb.Vertex, string, error) {
	reserve := requestbudget.ResponseMaterializationFrom(ctx)
	if reserve == nil || s.runtime.GraphStore() == nil {
		return graphread.ScanVertices(ctx, borrowVertexRead(s.withBoundedRangeRead), page, vertexReadResult)
	}
	materialization := newVertexMaterialization(ctx, reserve, vertexPositionBytes)
	defer func() { _ = materialization.settle(0) }()
	if err := materialization.reserve(materialization.base); err != nil {
		return nil, "", err
	}
	vertices, after, err := graphread.ScanVertices(ctx, materialization.borrow(s.withBoundedRangeRead), page, vertexReadResult)
	if err != nil {
		return nil, "", err
	}
	retained := materialization.retained
	if after != "" {
		// The cursor briefly owns escaped JSON, base64 and the public
		// namespace envelope for the same last key.
		cursorScratch := 64 * uint64(len(after)+32)
		retained += cursorScratch
		if err := materialization.reserve(retained); err != nil {
			return nil, "", err
		}
	}
	// The final cut is closed and no later attachment or replay can grow
	// this read's workspace. Namespace mapping and encoding still own the
	// detached response and the pending cursor.
	if err := materialization.settle(retained); err != nil {
		return nil, "", err
	}
	return vertices, after, nil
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
