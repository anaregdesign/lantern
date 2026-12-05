// Package storedquery evaluates graph queries on a pinned durable read cut.
package storedquery

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graph/traversal"
	"github.com/anaregdesign/lantern/core/graphcache/internal/queryscope"
	"github.com/anaregdesign/lantern/core/graphcache/internal/ranking"
	"github.com/anaregdesign/lantern/core/graphstore"
)

// ErrStoredTraversalBudgetExceeded identifies a read or retained-state limit.
var ErrStoredTraversalBudgetExceeded = errors.New("stored graph read budget exhausted")

type storedTraversalLimit string

const (
	storedTraversalRows      storedTraversalLimit = "storage rows"
	storedTraversalBytes     storedTraversalLimit = "storage bytes"
	storedTraversalEdgeBytes storedTraversalLimit = "single Edge storage bytes"
	storedTraversalVertices  storedTraversalLimit = "retained Vertex states"
)

type storedTraversalBudgetError struct {
	resource storedTraversalLimit
	limit    int
}

func (e *storedTraversalBudgetError) Error() string {
	return fmt.Sprintf("%v: %s limit %d", ErrStoredTraversalBudgetExceeded, e.resource, e.limit)
}

func (e *storedTraversalBudgetError) Unwrap() error { return ErrStoredTraversalBudgetExceeded }

const (
	// Includes graph headers, source payloads and returned Vertex payloads.
	maxStoredTraversalReadBytes = 64 << 20
	// Folding groups one Edge at a time. Bound source scratch independently
	// of the total request read budget so a hub cannot occupy the whole budget.
	maxStoredTraversalEdgeBytes = 8 << 20

	// One forward-push can revisit a tail many times. Bound its retained
	// metadata separately from its positive adjacency and key bytes.
	maxStoredPPRRows      = 256
	maxStoredPPRNeighbors = 128
	maxStoredPPRRowBytes  = 16 << 10
	maxStoredPPRBytes     = 256 << 10
)

const (
	traversalKeySlotBytes = 16 // native string header on 64-bit builds
	// Allow map entry/table overhead and growth. Decoded Vertex bodies are
	// accounted for independently by the pinned Vertex reader.
	traversalGraphBytes  = 256
	traversalVertexBytes = 128
	traversalRowBytes    = 256
	traversalEdgeBytes   = 128 // weight and expiry entries share the head key
)

// Traversal reads one admitted immutable cut. Its caller owns the view
// and uses one reader per attempt. Traversals retain no rows across calls.
type Traversal[V any] struct {
	rows           *graphstore.Rows[string, V]
	cut            *graphstore.ReadView
	now            time.Time
	scope          *queryscope.View
	maxStorageRows int
	storageRows    int
	storageBytes   int
	budget         traversal.PPRWorkBudget
	weight         ranking.EdgeWeighting
	topology       graphstore.TopologyStats
	avgLen         float64
	statsReady     bool

	reserveVertexRead func(uint64) error
	retainVertexRead  func(uint64)
	reserveWork       func(peak, retained uint64) error
	retainWorkResult  func(uint64)
}

// NewTraversal binds traversal to the caller-owned cut and admitted scope.
func NewTraversal[V any](rows *graphstore.Rows[string, V], cut *graphstore.ReadView, now time.Time, scope *queryscope.View, budget traversal.PPRWorkBudget) *Traversal[V] {
	budget = traversal.NormalizeBudget(budget)
	return &Traversal[V]{
		rows: rows, cut: cut, now: now, scope: scope,
		// Keep the existing row ceiling derived from the configured work
		// limit. Storage charges are independent of forward-push touches.
		maxStorageRows: budget.MaxTouchedEdges, budget: budget,
	}
}

func (r *Traversal[V]) chargeStorageRow(bytes int) error {
	if err := r.checkStorageRow(bytes); err != nil {
		return err
	}
	r.storageRows++
	r.storageBytes += bytes
	return nil
}

func (r *Traversal[V]) checkStorageRow(bytes int) error {
	if r.storageRows == r.maxStorageRows {
		return &storedTraversalBudgetError{storedTraversalRows, r.maxStorageRows}
	}
	if bytes > maxStoredTraversalReadBytes-r.storageBytes {
		return &storedTraversalBudgetError{storedTraversalBytes, maxStoredTraversalReadBytes}
	}
	return nil
}

func (r *Traversal[V]) admitStorageEdgeKey(width int) error {
	bytes, err := graphstore.MinEdgeKeyLogicalBytes(width)
	if err != nil {
		return err
	}
	// Raw width bounds the decoded cost but does not reveal which bytes
	// are escaped. Charge the exact logical cost once after decoding.
	return r.checkStorageRow(bytes)
}

// PrepareWeighting selects the transform for Neighbor, PageRank and
// Community. Derived counts must be certified on this reader's cut.
func (r *Traversal[V]) PrepareWeighting(weighting ranking.EdgeWeighting) error {
	if weighting != ranking.WeightingRaw {
		if err := r.loadTopology(); err != nil {
			return err
		}
	}
	r.weight = weighting
	return nil
}

func (r *Traversal[V]) loadTopology() error {
	if r.statsReady {
		return nil
	}
	// The corpus record is a family header and two 64-bit counters.
	if err := r.chargeStorageRow(26); err != nil {
		return err
	}
	stats, ready, err := r.rows.GetTopologyStats(r.cut.Snapshot, r.cut.Generation)
	if err != nil {
		return err
	}
	if !ready {
		return fmt.Errorf("%w: missing topology statistics", graphstore.ErrInvalidRow)
	}
	if stats.NonemptyTails > math.MaxInt {
		return fmt.Errorf("%w: topology corpus size exceeds the scoring range", graphstore.ErrInvalidRow)
	}
	r.topology = stats
	if stats.NonemptyTails > 0 {
		r.avgLen = float64(stats.Edges) / float64(stats.NonemptyTails)
	}
	r.statsReady = true
	return nil
}

// WithVertexMaterialization lends the caller's reservation to this one
// traversal attempt. Reserve receives cumulative encoded bytes after each
// admitted storage charge for a Vertex. Its attachment charge uses the
// pinned header before fetching the body.
// Retain receives the final amount only when a live, owned value is returned.
// Reads still use the same row budget, attachment verification and liveness.
func (r *Traversal[V]) WithVertexMaterialization(reserve func(uint64) error, retain func(uint64)) {
	r.reserveVertexRead, r.retainVertexRead = reserve, retain
}

// WithWorkspace lends the caller's aggregate admission to this walk. A
// growth can temporarily hold both backings. Retain receives the workspace
// still held by the result after the temporary traversal state is released.
func (r *Traversal[V]) WithWorkspace(reserve func(peak, retained uint64) error, retain func(uint64)) {
	r.reserveWork, r.retainWorkResult = reserve, retain
}

func chargeWorkspace(ctx context.Context, reserve func(peak, retained uint64) error, peak, retained uint64) error {
	if reserve == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return reserve(peak, retained)
}

func (r *Traversal[V]) vertex(key string) (V, bool, error) {
	if r.reserveVertexRead == nil {
		return r.rows.VertexAtWithReadCharge(r.cut.Rows(), key, r.now, r.chargeStorageRow)
	}
	var encodedBytes uint64
	value, found, err := r.rows.VertexAtWithReadCharge(r.cut.Rows(), key, r.now, func(cost int) error {
		if err := r.chargeStorageRow(cost); err != nil {
			return err
		}
		encodedBytes += uint64(cost)
		return r.reserveVertexRead(encodedBytes)
	})
	if err == nil && found && r.retainVertexRead != nil {
		r.retainVertexRead(encodedBytes)
	}
	return value, found, err
}

// Traversal starts at a live seed and reaches each neighbor through a checked
// Edge. Degree checks the candidate Vertex before scanning either direction.
func (r *Traversal[V]) edgeFromLiveEndpoint(ctx context.Context, key graphstore.EdgeKey[string], live string) (graphstore.FoldedEdge[string], error) {
	left := maxStoredTraversalEdgeBytes
	detail, err := r.rows.OrderedEdgeAtFromLiveEndpoint(ctx, r.cut.Rows(), key, live, r.now, func(bytes int) error {
		if bytes > left {
			return &storedTraversalBudgetError{storedTraversalEdgeBytes, maxStoredTraversalEdgeBytes}
		}
		left -= bytes
		return r.chargeStorageRow(bytes)
	})
	return graphstore.FoldedEdge[string]{Key: key, Detail: detail}, err
}

func (r *Traversal[V]) outgoing(ctx context.Context, tail, headPrefix string) iter.Seq2[graphstore.FoldedEdge[string], error] {
	return r.outgoingRanges(ctx, tail, r.scope.Ranges(headPrefix, true, false), nil)
}

func (r *Traversal[V]) topologyDegree(key string) (graphstore.TopologyDegree, error) {
	// The ordered string field can take up to two bytes per input byte
	// plus its terminator. Include the family header and both counters.
	if err := r.chargeStorageRow(28 + 2*len(key)); err != nil {
		return graphstore.TopologyDegree{}, err
	}
	return r.rows.GetTopologyDegree(r.cut.Snapshot, r.cut.Generation, key)
}

func (r *Traversal[V]) scoredOutgoing(tail string, retainedOut int, edges iter.Seq2[graphstore.FoldedEdge[string], error]) iter.Seq2[graphstore.FoldedEdge[string], error] {
	if r.weight == ranking.WeightingRaw {
		return edges
	}
	return func(yield func(graphstore.FoldedEdge[string], error) bool) {
		var zero graphstore.FoldedEdge[string]
		docLen := retainedOut
		for edge, err := range edges {
			if err != nil {
				yield(zero, err)
				return
			}
			if r.weight == ranking.WeightingBM25 && docLen == 0 {
				degree, err := r.topologyDegree(tail)
				if err == nil && (degree.Out == 0 || degree.Out > r.topology.Edges || degree.Out > math.MaxInt) {
					err = fmt.Errorf("%w: invalid topology out-degree", graphstore.ErrInvalidRow)
				}
				if err != nil {
					yield(zero, err)
					return
				}
				docLen = int(degree.Out)
			}
			degree, err := r.topologyDegree(edge.Key.Head)
			if err == nil && (degree.In == 0 || degree.In > r.topology.NonemptyTails) {
				err = fmt.Errorf("%w: invalid topology in-degree", graphstore.ErrInvalidRow)
			}
			if err != nil {
				yield(zero, err)
				return
			}
			edge.Detail.Weight = ranking.ScoreEdge(r.weight, edge.Detail.Weight, int(degree.In), docLen, int(r.topology.NonemptyTails), r.avgLen)
			if !yield(edge, nil) {
				return
			}
		}
	}
}

func (r *Traversal[V]) outgoingRanges(ctx context.Context, tail string, ranges iter.Seq[queryscope.KeyRange], keep func(string) bool) iter.Seq2[graphstore.FoldedEdge[string], error] {
	return func(yield func(graphstore.FoldedEdge[string], error) bool) {
		var zero graphstore.FoldedEdge[string]
		for interval := range ranges {
			for head, err := range r.rows.EdgeHeadsRangeWithReadAdmission(ctx, r.cut.Rows(), tail, interval.Lower, interval.Upper, nil, r.admitStorageEdgeKey) {
				if err == nil {
					err = r.chargeStorageRow(len(tail) + len(head))
				}
				if err != nil {
					yield(zero, err)
					return
				}
				if !r.scope.Edge(tail, head) || keep != nil && !keep(head) {
					continue
				}
				edge, err := r.edgeFromLiveEndpoint(ctx, graphstore.EdgeKey[string]{Tail: tail, Head: head}, tail)
				if err != nil {
					yield(zero, err)
					return
				}
				if edge.Detail.Found && !yield(edge, nil) {
					return
				}
			}
		}
	}
}

func (r *Traversal[V]) incoming(ctx context.Context, head string) iter.Seq2[graphstore.FoldedEdge[string], error] {
	return func(yield func(graphstore.FoldedEdge[string], error) bool) {
		for key, err := range r.rows.IncomingEdgesWithReadAdmission(ctx, r.cut.Snapshot, r.cut.Generation, head, r.admitStorageEdgeKey) {
			if err == nil {
				err = r.chargeStorageRow(len(key.Tail) + len(key.Head))
			}
			if err != nil {
				yield(graphstore.FoldedEdge[string]{}, err)
				return
			}
			if !r.scope.Edge(key.Tail, key.Head) {
				continue
			}
			edge, err := r.edgeFromLiveEndpoint(ctx, key, head)
			if err != nil {
				yield(graphstore.FoldedEdge[string]{}, err)
				return
			}
			if edge.Detail.Found && !yield(edge, nil) {
				return
			}
		}
	}
}
