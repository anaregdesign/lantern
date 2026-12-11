package dataruntime

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/application/graphread"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/tarp"
)

var diskRows = sync.OnceValues(graphstorage.Rows)

// graphReadBackend supplies ordinary RAM batch reads and cursor pages. The
// executor owns the publication cut while the callback receives values.
type graphReadBackend interface {
	graphQueryBackend
	VisitVertices(context.Context, []string, func(string, *pb.Vertex, bool)) error
	GetEdgeDetails([]graphcache.EdgeKey[string]) []graphcache.EdgeDetail
	ScanByPrefixPage(ctx context.Context, prefix, after string, limit int, desc bool, fn func(projected string, key string, value *pb.Vertex) bool) (graphcache.PrefixScanResult, error)
	CountByPrefixContext(ctx context.Context, prefix string) int
	ScanEdgesByPrefixPage(ctx context.Context, tailPrefix, headPrefix, afterTail, afterHead string, limit int, fn func(tailProjected string, tail string, headProjected string, head string, weight float32, expiration time.Time) bool) (more, ok bool)
}

type graphRead struct {
	backend               graphReadBackend
	cut                   *graphstore.ReadView
	rows                  *graphstore.Rows[string, *pb.Vertex]
	now                   time.Time
	scope                 *graphcache.QueryView
	vertexMaterialization *vertexMaterialization
	projectedPage         *projectedPageMaterialization
	graphReadWork         *graphReadWork
}

// Ordinary graph queries annotate the borrow at their common application
// boundary. Both optimistic and certified-prior attempts carry the same mark.
type ordinaryGraphQueryKey struct{}

func openGraphRowsCut(ctx context.Context, db *graphstore.DB) (*graphstore.ReadView, error) {
	if _, ordinary := ctx.Value(ordinaryGraphQueryKey{}).(struct{}); ordinary {
		return db.ReadForQuery()
	}
	return db.Read()
}

func graphReadError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return rpcwire.ContextError(err)
	case errors.Is(err, graphstore.ErrInvalidRow), errors.Is(err, graphstore.ErrInvalidManifest), errors.Is(err, tarp.ErrCorrupt):
		return connect.NewError(connect.CodeDataLoss, errors.New("invalid stored graph"))
	default:
		return connect.NewError(connect.CodeUnavailable, errors.New("graph storage unavailable"))
	}
}

func projectedReadError(err error) error {
	var admission *connect.Error
	if errors.As(err, &admission) {
		return err
	}
	return graphReadError(err)
}

func storedTraversalError(err error, redactWork bool) error {
	if errors.Is(err, graphcache.ErrStoredTraversalBudgetExceeded) {
		return connect.NewError(connect.CodeResourceExhausted, graphcache.ErrStoredTraversalBudgetExceeded)
	}
	if errors.Is(err, graphcache.ErrPPRWorkBudgetExceeded) {
		return traversalToConnect(err, redactWork)
	}
	var admission *connect.Error
	if errors.As(err, &admission) {
		return admission
	}
	return graphReadError(err)
}

func (r graphRead) traversal(budget graphcache.PPRWorkBudget) *graphcache.StoredTraversal[*pb.Vertex] {
	return graphcache.NewStoredTraversal(r.rows, r.cut, r.now, r.scope, budget)
}

// Each attempt pins one generation behind the existing publication and
// Snapshot-install checks. All liveness decisions share its operation time.
func (s *Executor) withGraphRows(ctx context.Context, capture func(graphRead) error) error {
	return s.withPublicGraphReadRetry(ctx, func() error { return s.captureGraphRows(ctx, capture) })
}

const defaultGraphReadWorkLimit = 1_000_000

// WithGraphReadWorkLimit sets the local ceiling for inspected ordered Graph read work.
// It is independent of managed page sizes. Zero selects the finite default.
func (s *Executor) WithGraphReadWorkLimit(limit uint64) *Executor {
	s.graphReadWorkLimit = limit
	return s
}

func (s *Executor) withBoundedRangeRead(ctx context.Context, capture func(graphRead) error) error {
	return s.withGraphReadWork(ctx, s.withGraphRows, capture)
}

func (s *Executor) withBoundedEdgeRead(ctx context.Context, capture func(graphRead) error) error {
	return s.withGraphReadWork(ctx, s.withPriorGraphRows, capture)
}

// Reusing workspace for the next row does not refund the request's work.
func (s *Executor) withGraphReadWork(ctx context.Context, borrow func(context.Context, func(graphRead) error) error, capture func(graphRead) error) error {
	if s.runtime.GraphStore() == nil {
		return borrow(ctx, capture)
	}
	budget := s.newGraphReadWork()
	return borrow(ctx, func(read graphRead) error {
		read.graphReadWork = budget
		return capture(read)
	})
}

func (s *Executor) newGraphReadWork() *graphReadWork {
	limit := s.graphReadWorkLimit
	if limit == 0 {
		limit = defaultGraphReadWorkLimit
	}
	return &graphReadWork{remaining: limit}
}

type graphReadWork struct {
	remaining uint64
}

func (b *graphReadWork) visit() error {
	if b == nil {
		return nil
	}
	if b.remaining == 0 {
		return connect.NewError(connect.CodeResourceExhausted, errors.New("graph read work limit exceeded"))
	}
	b.remaining--
	return nil
}

func (b *graphReadWork) charge(reserve func(int) error) func(int) error {
	if b == nil {
		return reserve
	}
	return func(width int) error {
		if err := b.visit(); err != nil {
			return err
		}
		if reserve != nil {
			return reserve(width)
		}
		return nil
	}
}

// Point reads and durable Illuminate can use a previously certified Tarp cut
// during a fresh local Apply. Their RAM fallback and the other graph readers
// keep the ordinary publication boundary.
func (s *Executor) withPriorGraphRows(ctx context.Context, capture func(graphRead) error) error {
	return s.withGraphReadRetry(ctx, func() error { return s.captureGraphRows(ctx, capture) }, capture)
}

// The caller holds the Snapshot read latch across this capture.
func (s *Executor) capturePriorGraphRowsLocked(ctx context.Context, window *priorGraphReadWindow, attempt int, capture func(graphRead) error) (bool, error) {
	if s.replicationCutMu.priorGraphRead.Load() != window {
		return false, nil
	}
	rows, err := diskRows()
	if err != nil {
		return false, nil
	}
	cut, err := openGraphRowsCut(ctx, window.db)
	if err != nil {
		return false, nil
	}
	defer cut.Close()
	if cut.Generation != window.generation || cut.Revision != window.revision || s.replicationCutMu.priorGraphRead.Load() != window {
		return false, nil
	}
	started := s.publicationCaptureStart()
	err = s.captureGraphStorage(func() error {
		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
		return capture(graphRead{cut: cut, rows: rows, now: time.Now(), scope: graphcache.AdmittedQueryView(ctx)})
	})
	_ = cut.Close()
	finished := s.publicationCaptureStart()
	if s.replicationCutMu.priorGraphRead.Load() == window && window.db.CommittedRevision() == window.revision && s.storageFault() == nil {
		outcome := "prior_cut"
		if err != nil {
			outcome = "capture_error"
		}
		s.observePublicationRead(attempt, outcome, started, finished)
		return true, err
	}
	if err != nil {
		// Preserve fault priority without replaying a failed capture.
		return true, s.withCommittedView(func() error { return err })
	}
	return false, nil
}

// The caller owns either a certified public read attempt or the publication
// write gate. One capture borrows one immutable graph generation.
func (s *Executor) captureGraphRows(ctx context.Context, capture func(graphRead) error) error {
	db := s.runtime.GraphStore()
	if db == nil {
		return capture(graphRead{backend: s.cache})
	}
	rows, err := diskRows()
	if err != nil {
		return graphReadError(err)
	}
	cut, err := openGraphRowsCut(ctx, db)
	if err != nil {
		return graphReadError(err)
	}
	defer func() { _ = cut.Close() }()
	return capture(graphRead{cut: cut, rows: rows, now: time.Now(), scope: graphcache.AdmittedQueryView(ctx)})
}

// borrowVertexRead narrows an executor-owned cut to the Vertex read contract.
// Each caller selects its current or certified-prior publication policy.
func borrowVertexRead(capture func(context.Context, func(graphRead) error) error) graphread.BorrowVertices[*pb.Vertex] {
	return func(ctx context.Context, visit func(graphread.VertexView[*pb.Vertex]) error) error {
		ctx = context.WithValue(ctx, ordinaryGraphQueryKey{}, struct{}{})
		return capture(ctx, func(read graphRead) error { return visit(read) })
	}
}

func borrowEdgeRead(capture func(context.Context, func(graphRead) error) error) graphread.BorrowEdges {
	return func(ctx context.Context, visit func(graphread.EdgeView) error) error {
		ctx = context.WithValue(ctx, ordinaryGraphQueryKey{}, struct{}{})
		return capture(ctx, func(read graphRead) error { return visit(read) })
	}
}

func vertexReadResult(key string, value *pb.Vertex) *pb.Vertex {
	if value == nil {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_Nil{Nil: true}}
	}
	return value
}

// VisitVertices transfers a separate Vertex for each visited position.
func (r graphRead) VisitVertices(ctx context.Context, keys []string, visit func(string, *pb.Vertex, bool)) error {
	if r.cut == nil {
		if r.vertexMaterialization != nil {
			return graphReadError(graphstore.ErrGenerationChanged)
		}
		return graphReadError(r.backend.VisitVertices(ctx, keys, func(key string, v *pb.Vertex, found bool) {
			if found {
				v = detachedGraphVertex(v)
			}
			visit(key, v, found)
		}))
	}
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
		if r.vertexMaterialization != nil {
			v, found, err := r.vertexMaterialization.fetch(ctx, r, key)
			if err != nil {
				return err
			}
			visit(key, v, found)
			continue
		}
		v, found, err := r.rows.VertexAt(r.cut.Rows(), key, r.now)
		if err != nil {
			return graphReadError(err)
		}
		visit(key, v, found)
	}
	return nil
}

func (r graphRead) VisitVertexKeys(ctx context.Context, page graphread.KeyPage, visit func(string)) (bool, error) {
	return r.vertexPage(ctx, page.Prefix, page.After, page.Limit, page.Reverse, true, func(key string, _ *pb.Vertex) {
		visit(key)
	})
}

func (r graphRead) VisitVertexPage(ctx context.Context, page graphread.KeyPage, visit func(string, *pb.Vertex)) (bool, error) {
	return r.vertexPage(ctx, page.Prefix, page.After, page.Limit, page.Reverse, false, visit)
}

func (r graphRead) CountVertices(ctx context.Context, prefix string, limit uint64) (uint64, error) {
	if r.cut == nil {
		count := uint64(r.backend.CountByPrefixContext(ctx, prefix))
		if limit != 0 {
			count = min(count, limit)
		}
		return count, rpcwire.ContextError(ctx.Err())
	}
	var admitKey func(int) error
	if work := r.projectedPage; work != nil {
		admitKey = work.reserveVertexKeyWork
	}
	admitKey = r.graphReadWork.charge(admitKey)
	var count uint64
	for interval := range r.scope.Ranges(prefix, false, false) {
		if err := r.graphReadWork.visit(); err != nil {
			return 0, err
		}
		for _, err := range r.rows.LiveVertexKeyRangeWithReadAdmission(ctx, r.cut.Rows(), interval.Lower, interval.Upper, nil, false, r.now, admitKey) {
			if err != nil {
				return 0, projectedReadError(err)
			}
			count++
			if count == limit {
				return count, rpcwire.ContextError(ctx.Err())
			}
		}
	}
	return count, rpcwire.ContextError(ctx.Err())
}

func (r graphRead) VisitEdges(ctx context.Context, keys []graphcache.EdgeKey[string], visit func(graphcache.EdgeKey[string], graphcache.EdgeDetail)) error {
	count, err := r.visitEdgePositions(ctx, keys, visit)
	if err != nil {
		return err
	}
	if count != len(keys) {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("edge batch read returned %d results for %d keys", count, len(keys)))
	}
	return nil
}

// visitEdgePositions sends each successful result in request order. The
// returned count lets callers handle an incomplete cache-backed batch.
func (r graphRead) visitEdgePositions(ctx context.Context, keys []graphcache.EdgeKey[string], visit func(graphcache.EdgeKey[string], graphcache.EdgeDetail)) (int, error) {
	if r.cut == nil {
		details := r.backend.GetEdgeDetails(keys)
		if len(details) != len(keys) {
			return len(details), nil
		}
		for i, detail := range details {
			visit(keys[i], detail)
		}
		return len(details), nil
	}
	seen := make(map[graphcache.EdgeKey[string]]graphcache.EdgeDetail, len(keys))
	charge := r.graphReadWork.charge(nil)
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return 0, rpcwire.ContextError(err)
		}
		detail, exists := seen[key]
		if !exists {
			value, err := r.rows.OrderedEdgeAtWithReadCharge(ctx, r.cut.Rows(), key, r.now, charge)
			if err != nil {
				return 0, projectedReadError(err)
			}
			detail = value
			seen[key] = detail
		}
		visit(key, detail)
	}
	return len(keys), nil
}

// vertexPage gives emit ownership of each decoded or copied Vertex.
func (r graphRead) vertexPage(ctx context.Context, prefix, after string, limit int, reverse, keysOnly bool, emit func(string, *pb.Vertex)) (bool, error) {
	if r.cut == nil {
		if !keysOnly && r.vertexMaterialization != nil {
			return false, graphReadError(graphstore.ErrGenerationChanged)
		}
		result, err := r.backend.ScanByPrefixPage(ctx, prefix, after, limit, reverse, func(_ string, key string, v *pb.Vertex) bool {
			if keysOnly {
				emit(key, nil)
			} else {
				emit(key, detachedGraphVertex(v))
			}
			return true
		})
		if errors.Is(err, graphcache.ErrPrefixIndexDisabled) {
			return false, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		if err != nil {
			return false, graphReadError(err)
		}
		if result != graphcache.PrefixScanComplete && result != graphcache.PrefixScanMore {
			// This visitor always requests the full page.
			return false, connect.NewError(connect.CodeInternal, errors.New("incomplete vertex scan"))
		}
		return result == graphcache.PrefixScanMore, rpcwire.ContextError(ctx.Err())
	}
	n := 0
	var refused error
	var admitKey func(int) error
	var admitAttachment func(string, graphstore.VertexHeader, int) error
	if keysOnly && r.projectedPage != nil {
		admitKey = func(encodedBytes int) error {
			refused = r.projectedPage.reserveVertexKeyWork(encodedBytes)
			return refused
		}
	} else if !keysOnly && r.vertexMaterialization != nil {
		admitKey = func(encodedBytes int) error {
			refused = r.vertexMaterialization.reserveRangeKeyWork(encodedBytes)
			return refused
		}
		admitAttachment = func(key string, header graphstore.VertexHeader, encodedBytes int) error {
			keep := n < limit && cache.IsLiveAt(header.Metadata.Expiration, r.now)
			// An implicit Vertex uses the ordered key directly in the response.
			shell := vertexPositionBytes + uint64(len(key))
			refused = r.vertexMaterialization.reserveAttachment(key, header, keep, shell, vertexRangeKeyWork(encodedBytes))
			return refused
		}
	}
	admitKey = r.graphReadWork.charge(admitKey)
	if !keysOnly && r.graphReadWork != nil {
		reserve := admitAttachment
		admitAttachment = func(key string, header graphstore.VertexHeader, encodedBytes int) error {
			if err := r.graphReadWork.visit(); err != nil {
				return err
			}
			if reserve != nil {
				return reserve(key, header, encodedBytes)
			}
			return nil
		}
	}
	for interval := range r.scope.RangesFrom(prefix, graphcache.RangeCursor{Key: after}, false, reverse) {
		if err := r.graphReadWork.visit(); err != nil {
			return false, err
		}
		var rows iter.Seq2[graphstore.VertexEntry[string, *pb.Vertex], error]
		if keysOnly {
			rows = r.rows.LiveVertexKeyRangeWithReadAdmission(ctx, r.cut.Rows(),
				interval.Lower, interval.Upper, nil, reverse, r.now, admitKey)
		} else {
			rows = r.rows.LiveVertexRangeWithReadCharge(ctx, r.cut.Rows(),
				interval.Lower, interval.Upper, nil, reverse, r.now, admitKey, admitAttachment)
		}
		for row, err := range rows {
			if err != nil {
				if refused != nil {
					return false, refused
				}
				return false, projectedReadError(err)
			}
			if n == limit {
				return true, nil
			}
			if keysOnly {
				if err := r.projectedPage.retain(len(row.Key), 0); err != nil {
					return false, err
				}
			}
			emit(row.Key, row.Vertex.Value)
			n++
		}
	}
	return false, rpcwire.ContextError(ctx.Err())
}

func (r graphRead) VisitEdgePage(ctx context.Context, page graphread.EdgePage, visit func(graphcache.EdgeKey[string], graphcache.EdgeDetail)) (bool, error) {
	if r.cut == nil {
		more, _ := r.backend.ScanEdgesByPrefixPage(ctx, page.TailPrefix, page.HeadPrefix, page.After.Tail, page.After.Head, page.Limit,
			func(_ string, tail string, _ string, head string, weight float32, expiration time.Time) bool {
				visit(graphcache.EdgeKey[string]{Tail: tail, Head: head}, graphcache.EdgeDetail{Found: true, Weight: weight, Expiration: expiration})
				return true
			})
		return more, rpcwire.ContextError(ctx.Err())
	}
	n := 0
	for e, err := range r.scopedEdges(ctx, page.TailPrefix, page.HeadPrefix, page.After.Tail, page.After.Head) {
		if err != nil {
			return false, projectedReadError(err)
		}
		if n == page.Limit {
			return true, nil
		}
		if err := r.projectedPage.retainEdge(len(e.Key.Tail) + len(e.Key.Head)); err != nil {
			return false, err
		}
		visit(e.Key, e.Detail)
		n++
	}
	return false, rpcwire.ContextError(ctx.Err())
}

func (r graphRead) CountEdges(ctx context.Context, tailPrefix, headPrefix string, limit int) (int, error) {
	count := 0
	if r.cut == nil {
		r.backend.ScanEdgesByPrefixPage(ctx, tailPrefix, headPrefix, "", "", limit,
			func(string, string, string, string, float32, time.Time) bool {
				count++
				return true
			})
		return count, rpcwire.ContextError(ctx.Err())
	}
	for _, err := range r.scopedEdges(ctx, tailPrefix, headPrefix, "", "") {
		if err != nil {
			return 0, projectedReadError(err)
		}
		count++
		if count == limit {
			break
		}
	}
	return count, rpcwire.ContextError(ctx.Err())
}

func (r graphRead) scopedEdges(ctx context.Context, tailPrefix, headPrefix, afterTail, afterHead string) iter.Seq2[graphstore.FoldedEdge[string], error] {
	return r.scopedEdgesWithEndpointMask(ctx, tailPrefix, headPrefix, afterTail, afterHead, nil)
}

func (r graphRead) scopedEdgesWithEndpointMask(ctx context.Context, tailPrefix, headPrefix, afterTail, afterHead string, mask func(string) (bool, error)) iter.Seq2[graphstore.FoldedEdge[string], error] {
	return func(yield func(graphstore.FoldedEdge[string], error) bool) {
		var admitTail, admitHead, chargeFold func(int) error
		if work := r.projectedPage; work != nil {
			chargeFold = work.reserveEdgeFoldWork
			if r.scope == nil && mask == nil {
				admitTail = work.reserveEdgeTailWork
				admitHead = work.reserveEdgeHeadWork
			} else if err := work.reserveScopedEdgeKeys(); err != nil {
				yield(graphstore.FoldedEdge[string]{}, err)
				return
			}
		}
		admitTail = r.graphReadWork.charge(admitTail)
		admitHead = r.graphReadWork.charge(admitHead)
		chargeFold = r.graphReadWork.charge(chargeFold)
		for tails := range r.scope.RangesFrom(tailPrefix, graphcache.RangeCursor{Key: afterTail, Inclusive: true}, true, false) {
			if err := r.graphReadWork.visit(); err != nil {
				yield(graphstore.FoldedEdge[string]{}, err)
				return
			}
			for tail, err := range r.rows.EdgeTailsRangeWithReadAdmission(ctx, r.cut.Rows(), tails.Lower, tails.Upper, admitTail) {
				if err != nil {
					yield(graphstore.FoldedEdge[string]{}, err)
					return
				}
				if !r.scope.Vertex(tail) {
					continue
				}
				if mask != nil {
					masked, err := mask(tail)
					if err != nil {
						yield(graphstore.FoldedEdge[string]{}, err)
						return
					}
					if masked {
						continue
					}
				}
				var cursor graphcache.RangeCursor
				if tail == afterTail {
					cursor.Key = afterHead
				}
				for heads := range r.scope.RangesFrom(headPrefix, cursor, true, false) {
					if err := r.graphReadWork.visit(); err != nil {
						yield(graphstore.FoldedEdge[string]{}, err)
						return
					}
					for head, err := range r.rows.EdgeHeadsRangeWithReadAdmission(ctx, r.cut.Rows(), tail, heads.Lower, heads.Upper, nil, admitHead) {
						if err != nil {
							yield(graphstore.FoldedEdge[string]{}, err)
							return
						}
						if !r.scope.Edge(tail, head) {
							continue
						}
						if mask != nil && head != tail {
							masked, err := mask(head)
							if err != nil {
								yield(graphstore.FoldedEdge[string]{}, err)
								return
							}
							if masked {
								continue
							}
						}
						d, err := r.rows.OrderedEdgeAtWithReadCharge(ctx, r.cut.Rows(), graphstore.EdgeKey[string]{Tail: tail, Head: head}, r.now, chargeFold)
						if err != nil {
							yield(graphstore.FoldedEdge[string]{}, err)
							return
						}
						if !d.Found {
							continue
						}
						if !yield(graphstore.FoldedEdge[string]{Key: graphstore.EdgeKey[string]{Tail: tail, Head: head}, Detail: d}, nil) {
							return
						}
					}
				}
			}
		}

	}
}

func (s *Executor) storageFault() error {
	if s.runtime != nil && s.runtime.tarp != nil {
		if err := s.runtime.tarp.replayReadFault.Load(); err != nil {
			return *err
		}
	}
	if s.runtime != nil && s.runtime.graph != nil {
		return s.runtime.graph.StorageError()
	}
	return nil
}

func (s *Executor) captureGraphStorage(capture func() error) error {
	if err := s.storageFault(); err != nil {
		return graphReadError(err)
	}
	err := capture()
	if fault := s.storageFault(); fault != nil {
		return graphReadError(fault)
	}
	return err
}
