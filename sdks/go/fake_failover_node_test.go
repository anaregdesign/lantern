package client

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/sdks/go/internal/replay"

	"connectrpc.com/connect"
)

// fakeNode is a failoverNode whose behaviour is driven by per-method
// function fields. Unset methods return zero values, so each test wires
// only the methods it exercises. It mirrors the fake used by the MCP
// failover tests before the logic moved into the SDK (#592).
type fakeNode struct {
	getCurrentUserIDFn        func(context.Context) (*string, error)
	getVertexFn               func(ctx context.Context, key string) (*Vertex, error)
	putVertexAtFn             func(ctx context.Context, key string, value any, expiration time.Time) (PutOutcome, error)
	putVertexIfAbsentAtFn     func(ctx context.Context, key string, value any, expiration time.Time) (PutOutcome, error)
	putVerticesFn             func(ctx context.Context, inputs []VertexInput) ([]VertexPutResult, error)
	putVerticesIfAbsentFn     func(ctx context.Context, inputs []VertexInput) ([]VertexPutResult, error)
	deleteVertexFn            func(ctx context.Context, key string) (bool, error)
	deleteVerticesFn          func(ctx context.Context, keys []string) (int, error)
	deleteEdgeFn              func(ctx context.Context, tail, head string) (bool, error)
	deleteEdgesFn             func(ctx context.Context, refs []EdgeRef) (int, error)
	deleteEdgeContributionsFn func(ctx context.Context, refs []EdgeContributionRef) ([]bool, int, error)
	deleteVerticesByPrefixFn  func(ctx context.Context, prefix string, opts ...DeleteByPrefixOption) (uint64, error)
	deleteEdgesByPrefixFn     func(ctx context.Context, opts ...DeleteEdgesByPrefixOption) (uint64, error)
	putEdgeAtFn               func(ctx context.Context, tail, head string, weight float32, expiration time.Time) (PutOutcome, error)
	putEdgesFn                func(ctx context.Context, inputs []EdgeInput) ([]EdgePutResult, error)
	searchPageFn              func(ctx context.Context, query string, opts ...SearchOption) (SearchPage, error)
	// addEdgeAtWithIDsFn / addEdgesWithIDsFn drive the id-accepting seams the
	// failover ring actually calls for additive writes (#916); the failover
	// AddEdge/AddEdgeAt/AddEdges methods route through these, so tests wire
	// them to observe the contrib ids passed down.
	addEdgeAtWithIDsFn                   func(ctx context.Context, tail, head string, weight float32, expiration time.Time, ids [][]byte) (float32, error)
	addEdgesWithIDsFn                    func(ctx context.Context, inputs []EdgeInput, ids [][]byte) ([]float32, error)
	getReceiptCapabilityFn               func(ctx context.Context) (ReceiptCapability, error)
	getReceiptStatusesFn                 func(ctx context.Context, ids []ReceiptOperationID) ([]ReceiptStatus, error)
	putVerticesWithReceiptFn             func(ctx context.Context, inputs []VertexInput, receiptContext ReceiptContext) ([]VertexPutReceiptResult, error)
	putVerticesIfAbsentWithReceiptFn     func(ctx context.Context, inputs []VertexInput, receiptContext ReceiptContext) ([]VertexPutReceiptResult, error)
	deleteVerticesWithReceiptFn          func(ctx context.Context, keys []string, receiptContext ReceiptContext) ([]VertexDeleteReceiptResult, error)
	deleteEdgesWithReceiptFn             func(ctx context.Context, refs []EdgeRef, receiptContext ReceiptContext) ([]EdgeDeleteReceiptResult, error)
	deleteEdgeContributionsWithReceiptFn func(ctx context.Context, refs []EdgeContributionRef, receiptContext ReceiptContext) ([]EdgeContributionDeleteReceiptResult, error)
	addEdgesWithReceiptFn                func(ctx context.Context, inputs []EdgeAddReceiptInput, receiptContext ReceiptContext) ([]EdgeAddReceiptResult, error)
	pingErr                              error
	closed                               int
}

func (f *fakeNode) GetCurrentUserID(ctx context.Context) (*string, error) {
	if f.getCurrentUserIDFn != nil {
		return f.getCurrentUserIDFn(ctx)
	}
	return nil, nil
}

func (f *fakeNode) PutVertex(context.Context, string, any, time.Duration) (PutOutcome, error) {
	return PutOutcomeAppliedAndLive, nil
}

func (f *fakeNode) PutVertexAt(ctx context.Context, key string, value any, expiration time.Time) (PutOutcome, error) {
	if f.putVertexAtFn != nil {
		return f.putVertexAtFn(ctx, key, value, expiration)
	}
	return PutOutcomeAppliedAndLive, nil
}
func (f *fakeNode) PutVertices(ctx context.Context, inputs []VertexInput) ([]VertexPutResult, error) {
	if f.putVerticesFn != nil {
		return f.putVerticesFn(ctx, inputs)
	}
	return nil, nil
}
func (f *fakeNode) PutVertexIfAbsent(context.Context, string, any, time.Duration) (PutOutcome, error) {
	return PutOutcomeAppliedAndLive, nil
}
func (f *fakeNode) PutVertexIfAbsentAt(ctx context.Context, key string, value any, expiration time.Time) (PutOutcome, error) {
	if f.putVertexIfAbsentAtFn != nil {
		return f.putVertexIfAbsentAtFn(ctx, key, value, expiration)
	}
	return PutOutcomeAppliedAndLive, nil
}
func (f *fakeNode) PutVerticesIfAbsent(ctx context.Context, inputs []VertexInput) ([]VertexPutResult, error) {
	if f.putVerticesIfAbsentFn != nil {
		return f.putVerticesIfAbsentFn(ctx, inputs)
	}
	return nil, nil
}
func (f *fakeNode) GetVertex(ctx context.Context, key string) (*Vertex, error) {
	if f.getVertexFn != nil {
		return f.getVertexFn(ctx, key)
	}
	return nil, nil
}
func (f *fakeNode) GetVertices(context.Context, []string) ([]*Vertex, []string, error) {
	return nil, nil, nil
}
func (f *fakeNode) DeleteVertex(ctx context.Context, key string) (bool, error) {
	if f.deleteVertexFn != nil {
		return f.deleteVertexFn(ctx, key)
	}
	return false, nil
}
func (f *fakeNode) DeleteVertices(ctx context.Context, keys []string) (int, error) {
	if f.deleteVerticesFn != nil {
		return f.deleteVerticesFn(ctx, keys)
	}
	return 0, nil
}
func (f *fakeNode) ScanVertices(context.Context, string, ...ScanOption) ([]*Vertex, []byte, error) {
	return nil, nil, nil
}
func (f *fakeNode) ScanVertexKeys(context.Context, string, ...ScanOption) ([]string, []byte, error) {
	return nil, nil, nil
}
func (f *fakeNode) SearchVertices(context.Context, string, ...SearchOption) ([]SearchHit, error) {
	return nil, nil
}
func (f *fakeNode) SearchVerticesPage(ctx context.Context, query string, opts ...SearchOption) (SearchPage, error) {
	if f.searchPageFn != nil {
		return f.searchPageFn(ctx, query, opts...)
	}
	return SearchPage{}, nil
}
func (f *fakeNode) CountVerticesByPrefix(context.Context, string) (uint64, error) { return 0, nil }
func (f *fakeNode) DeleteVerticesByPrefix(ctx context.Context, prefix string, opts ...DeleteByPrefixOption) (uint64, error) {
	if f.deleteVerticesByPrefixFn != nil {
		return f.deleteVerticesByPrefixFn(ctx, prefix, opts...)
	}
	return 0, nil
}
func (f *fakeNode) AddEdge(context.Context, string, string, float32, time.Duration) (float32, error) {
	return 0, nil
}
func (f *fakeNode) AddEdgeAt(context.Context, string, string, float32, time.Time) (float32, error) {
	return 0, nil
}
func (f *fakeNode) AddEdges(context.Context, []EdgeInput) ([]float32, error) { return nil, nil }
func (f *fakeNode) addEdgeAtWithIDs(ctx context.Context, tail, head string, weight float32, expiration time.Time, ids [][]byte) (float32, error) {
	if f.addEdgeAtWithIDsFn != nil {
		return f.addEdgeAtWithIDsFn(ctx, tail, head, weight, expiration, ids)
	}
	return 0, nil
}
func (f *fakeNode) addEdgesWithIDs(ctx context.Context, inputs []EdgeInput, ids [][]byte) ([]float32, error) {
	if f.addEdgesWithIDsFn != nil {
		return f.addEdgesWithIDsFn(ctx, inputs, ids)
	}
	return nil, nil
}
func (f *fakeNode) PutEdge(context.Context, string, string, float32, time.Duration) (PutOutcome, error) {
	return PutOutcomeAppliedAndLive, nil
}
func (f *fakeNode) PutEdgeAt(ctx context.Context, tail, head string, weight float32, expiration time.Time) (PutOutcome, error) {
	if f.putEdgeAtFn != nil {
		return f.putEdgeAtFn(ctx, tail, head, weight, expiration)
	}
	return PutOutcomeAppliedAndLive, nil
}
func (f *fakeNode) PutEdges(ctx context.Context, inputs []EdgeInput) ([]EdgePutResult, error) {
	if f.putEdgesFn != nil {
		return f.putEdgesFn(ctx, inputs)
	}
	return nil, nil
}
func (f *fakeNode) GetEdge(context.Context, string, string) (*Edge, error) { return nil, nil }
func (f *fakeNode) GetEdges(context.Context, []EdgeRef) ([]*Edge, []EdgeRef, error) {
	return nil, nil, nil
}
func (f *fakeNode) ScanEdges(context.Context, ...EdgeScanOption) ([]*Edge, []byte, error) {
	return nil, nil, nil
}
func (f *fakeNode) DeleteEdgesByPrefix(ctx context.Context, opts ...DeleteEdgesByPrefixOption) (uint64, error) {
	if f.deleteEdgesByPrefixFn != nil {
		return f.deleteEdgesByPrefixFn(ctx, opts...)
	}
	return 0, nil
}
func (f *fakeNode) DeleteEdge(ctx context.Context, tail, head string) (bool, error) {
	if f.deleteEdgeFn != nil {
		return f.deleteEdgeFn(ctx, tail, head)
	}
	return false, nil
}
func (f *fakeNode) DeleteEdges(ctx context.Context, refs []EdgeRef) (int, error) {
	if f.deleteEdgesFn != nil {
		return f.deleteEdgesFn(ctx, refs)
	}
	return 0, nil
}
func (f *fakeNode) DeleteEdgeContributions(ctx context.Context, refs []EdgeContributionRef) ([]bool, int, error) {
	if f.deleteEdgeContributionsFn != nil {
		return f.deleteEdgeContributionsFn(ctx, refs)
	}
	return nil, 0, nil
}
func (f *fakeNode) GetReceiptCapability(ctx context.Context) (ReceiptCapability, error) {
	if f.getReceiptCapabilityFn != nil {
		return f.getReceiptCapabilityFn(ctx)
	}
	return ReceiptCapability{}, nil
}
func (f *fakeNode) GetReceiptStatuses(ctx context.Context, ids []ReceiptOperationID) ([]ReceiptStatus, error) {
	if f.getReceiptStatusesFn != nil {
		return f.getReceiptStatusesFn(ctx, ids)
	}
	return nil, nil
}
func (f *fakeNode) PutVerticesWithReceipt(
	ctx context.Context,
	inputs []VertexInput,
	receiptContext ReceiptContext,
) ([]VertexPutReceiptResult, error) {
	if f.putVerticesWithReceiptFn != nil {
		return f.putVerticesWithReceiptFn(ctx, inputs, receiptContext)
	}
	return nil, nil
}
func (f *fakeNode) PutVerticesIfAbsentWithReceipt(
	ctx context.Context,
	inputs []VertexInput,
	receiptContext ReceiptContext,
) ([]VertexPutReceiptResult, error) {
	if f.putVerticesIfAbsentWithReceiptFn != nil {
		return f.putVerticesIfAbsentWithReceiptFn(ctx, inputs, receiptContext)
	}
	return nil, nil
}
func (f *fakeNode) DeleteVerticesWithReceipt(
	ctx context.Context,
	keys []string,
	receiptContext ReceiptContext,
) ([]VertexDeleteReceiptResult, error) {
	if f.deleteVerticesWithReceiptFn != nil {
		return f.deleteVerticesWithReceiptFn(ctx, keys, receiptContext)
	}
	return nil, nil
}
func (f *fakeNode) DeleteEdgesWithReceipt(ctx context.Context, refs []EdgeRef, receiptContext ReceiptContext) ([]EdgeDeleteReceiptResult, error) {
	if f.deleteEdgesWithReceiptFn != nil {
		return f.deleteEdgesWithReceiptFn(ctx, refs, receiptContext)
	}
	return nil, nil
}
func (f *fakeNode) DeleteEdgeContributionsWithReceipt(ctx context.Context, refs []EdgeContributionRef, receiptContext ReceiptContext) ([]EdgeContributionDeleteReceiptResult, error) {
	if f.deleteEdgeContributionsWithReceiptFn != nil {
		return f.deleteEdgeContributionsWithReceiptFn(ctx, refs, receiptContext)
	}
	return nil, nil
}
func (f *fakeNode) AddEdgesWithReceipt(ctx context.Context, inputs []EdgeAddReceiptInput, receiptContext ReceiptContext) ([]EdgeAddReceiptResult, error) {
	if f.addEdgesWithReceiptFn != nil {
		return f.addEdgesWithReceiptFn(ctx, inputs, receiptContext)
	}
	return nil, nil
}
func (f *fakeNode) Illuminate(context.Context, string, ...IlluminateOption) (*Graph, error) {
	return nil, nil
}
func (f *fakeNode) Ping(context.Context) error { return f.pingErr }
func (f *fakeNode) Close() error               { f.closed++; return nil }

func unavailableErr() error {
	return wrapConnectErr(connect.NewError(connect.CodeUnavailable, errors.New("node down")))
}

// testRetryPolicy is a normalised policy whose backoff sleeps are instant so
// the failover retry tests never wait in backoff.
func testRetryPolicy(maxAttempts int) *replay.Policy {
	p := RetryPolicy{MaxAttempts: maxAttempts, sleepFn: noSleep}.runtimePolicy()
	return &p
}
