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
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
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
	workspace         traversalWorkspace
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
// growth can hold both backings, as well as the suspended ordered reads.
// Retain receives the result's workspace after the temporary state is released.
func (r *Traversal[V]) WithWorkspace(reserve func(peak, retained uint64) error, retain func(uint64)) {
	r.workspace.reserve, r.retainWorkResult = reserve, retain
	r.reserveWork = nil
	if reserve != nil {
		r.reserveWork = r.workspace.admit
	}
}

// scratch holds suspended seek and row backing. keyBytes is the part of the
// innermost decoded key that a rank, graph or solver can take without copying.
// Neither is detached output. The caller owns the high-water until teardown.
type traversalWorkspace struct {
	reserve                     func(peak, retained uint64) error
	retained, scratch, keyBytes uint64
}

func (w *traversalWorkspace) read(ctx context.Context, bytes uint64) error {
	return chargeWorkspace(ctx, w.reserve, w.retained+w.scratch+w.keyBytes+bytes, w.retained)
}

func (w *traversalWorkspace) admit(peak, retained uint64) error {
	if err := w.reserve(peak+w.scratch+w.keyBytes, retained); err != nil {
		return err
	}
	w.retained = retained
	return nil
}

func (w *traversalWorkspace) admitKey(peak, retained uint64) error {
	if w.reserve == nil {
		return nil
	}
	if err := w.reserve(peak+w.scratch, retained); err != nil {
		return err
	}
	w.retained, w.keyBytes = retained, 0
	return nil
}

const storageReadShellBytes = 1 << 10

func orderedStringBound(key string) uint64 { return 2 * uint64(len(key)) }

func projectedSeekWork(pivot, lower, upper string) uint64 {
	// The encoded pivot/prefix and escaped bounds can grow while assembling
	// each bound. The ordered scan owns string copies of both finished bounds.
	return storageReadShellBytes + 8*(12+orderedStringBound(pivot)) + 3*(orderedStringBound(lower)+orderedStringBound(upper))
}

func pointKeyWork(key string) uint64 {
	// Ordered key construction (including growth) and a separate lookup string.
	return storageReadShellBytes + 3*(12+orderedStringBound(key))
}

// readTraversalKeys keeps only one encoded key and its decoded fields while
// the caller probes, folds or updates its state. Before decode, a third copy
// covers unescaping. The native identity codec does not copy decoded strings.
func readTraversalKeys[K any](ctx context.Context, w *traversalWorkspace, seek uint64, scoped bool,
	check func(int) error, scan func(func(int) error) iter.Seq2[K, error], sizes func(K) (decoded, transferable uint64),
) iter.Seq2[K, error] {
	if w.reserve == nil {
		return scan(check)
	}
	return func(yield func(K, error) bool) {
		var zero K
		var fixed uint64
		if scoped {
			// Before the pair predicate, width may belong to an unreadable
			// endpoint. Use the same allowance even for an empty interval.
			fixed = 3 * tarpstorage.GraphMaxRecordBytes
		}
		if err := w.read(ctx, seek+fixed); err != nil {
			yield(zero, err)
			return
		}
		coveredRetained := w.retained
		scratch, keyBytes := w.scratch, w.keyBytes
		defer func() { w.scratch, w.keyBytes = scratch, keyBytes }()
		base := scratch + keyBytes + seek
		w.scratch, w.keyBytes = base, 0
		var raw uint64
		keys := scan(func(width int) error {
			if check != nil {
				if err := check(width); err != nil {
					return err
				}
			}
			raw = uint64(width)
			if !scoped {
				return w.read(ctx, 3*raw)
			}
			return nil
		})
		for key, err := range keys {
			if err == nil {
				decoded, transferable := sizes(key)
				w.scratch, w.keyBytes = base+raw+decoded-transferable, transferable
			}
			if !yield(key, err) || err != nil {
				return
			}
			w.scratch, w.keyBytes = base, 0
			if scoped && w.retained > coveredRetained {
				// Renew after releasing the previous row, before the iterator
				// can tell a denied next key from the end of the range.
				if err := w.read(ctx, fixed); err != nil {
					yield(zero, err)
					return
				}
				coveredRetained = w.retained
			}
		}
	}
}

func (r *Traversal[V]) ranges(ctx context.Context, prefix string, edges bool) iter.Seq2[queryscope.KeyRange, error] {
	return func(yield func(queryscope.KeyRange, error) bool) {
		bytes := uint64(len(prefix))
		// Ranges can hold a temporary copy and its string successor. Only
		// the successor survives into the borrowed interval's storage scan.
		if err := r.workspace.read(ctx, 2*bytes); err != nil {
			yield(queryscope.KeyRange{}, err)
			return
		}
		previous := r.workspace.scratch
		r.workspace.scratch += bytes
		defer func() { r.workspace.scratch = previous }()
		for interval := range r.scope.Ranges(prefix, edges, false) {
			if !yield(interval, nil) {
				return
			}
		}
	}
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
	var keys uint64
	if r.reserveWork != nil {
		// Six pair-width buffers cover the ordered Source seek and keys.
		// The envelope includes framing, incarnation, HLC and Source ID.
		// Include the lookup string before its value admission callback.
		keys = storageReadShellBytes + 7*(128+orderedStringBound(key.Tail)+orderedStringBound(key.Head))
		if err := r.workspace.read(ctx, keys); err != nil {
			return graphstore.FoldedEdge[string]{}, err
		}
	}
	left := maxStoredTraversalEdgeBytes
	detail, err := r.rows.OrderedEdgeAtFromLiveEndpoint(ctx, r.cut.Rows(), key, live, r.now, func(bytes int) error {
		if bytes > left {
			return &storedTraversalBudgetError{storedTraversalEdgeBytes, maxStoredTraversalEdgeBytes}
		}
		left -= bytes
		if err := r.chargeStorageRow(bytes); err != nil {
			return err
		}
		// One verified DATA key/value or cached value at a time. The
		// generated probe and Source keys are already in the pre-quote.
		return r.workspace.read(ctx, keys+uint64(bytes))
	})
	return graphstore.FoldedEdge[string]{Key: key, Detail: detail}, err
}

func (r *Traversal[V]) outgoing(ctx context.Context, tail, headPrefix string) iter.Seq2[graphstore.FoldedEdge[string], error] {
	return r.outgoingRanges(ctx, tail, r.ranges(ctx, headPrefix, true), nil)
}

func (r *Traversal[V]) topologyDegree(ctx context.Context, key string) (graphstore.TopologyDegree, error) {
	// The ordered string field can take up to two bytes per input byte
	// plus its terminator. Include the family header and both counters.
	if err := r.chargeStorageRow(28 + 2*len(key)); err != nil {
		return graphstore.TopologyDegree{}, err
	}
	if err := r.workspace.read(ctx, pointKeyWork(key)+28+orderedStringBound(key)); err != nil {
		return graphstore.TopologyDegree{}, err
	}
	return r.rows.GetTopologyDegree(r.cut.Snapshot, r.cut.Generation, key)
}

func (r *Traversal[V]) scoredOutgoing(ctx context.Context, tail string, retainedOut int, edges iter.Seq2[graphstore.FoldedEdge[string], error]) iter.Seq2[graphstore.FoldedEdge[string], error] {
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
				degree, err := r.topologyDegree(ctx, tail)
				if err == nil && (degree.Out == 0 || degree.Out > r.topology.Edges || degree.Out > math.MaxInt) {
					err = fmt.Errorf("%w: invalid topology out-degree", graphstore.ErrInvalidRow)
				}
				if err != nil {
					yield(zero, err)
					return
				}
				docLen = int(degree.Out)
			}
			degree, err := r.topologyDegree(ctx, edge.Key.Head)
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

func (r *Traversal[V]) outgoingRanges(ctx context.Context, tail string, ranges iter.Seq2[queryscope.KeyRange, error], keep func(string) bool) iter.Seq2[graphstore.FoldedEdge[string], error] {
	return func(yield func(graphstore.FoldedEdge[string], error) bool) {
		var zero graphstore.FoldedEdge[string]
		for interval, err := range ranges {
			if err != nil {
				yield(zero, err)
				return
			}
			seek := projectedSeekWork(tail, interval.Lower, interval.Upper)
			keys := readTraversalKeys(ctx, &r.workspace, seek, r.scope != nil, r.admitStorageEdgeKey, func(admit func(int) error) iter.Seq2[string, error] {
				return r.rows.EdgeHeadsRangeWithReadAdmission(ctx, r.cut.Rows(), tail, interval.Lower, interval.Upper, nil, admit)
			}, func(head string) (uint64, uint64) {
				return uint64(len(tail) + len(head)), uint64(len(head))
			})
			for head, err := range keys {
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
		keys := readTraversalKeys(ctx, &r.workspace, projectedSeekWork(head, "", ""), r.scope != nil, r.admitStorageEdgeKey,
			func(admit func(int) error) iter.Seq2[graphstore.EdgeKey[string], error] {
				return r.rows.IncomingEdgesWithReadAdmission(ctx, r.cut.Snapshot, r.cut.Generation, head, admit)
			}, func(key graphstore.EdgeKey[string]) (uint64, uint64) { return uint64(len(key.Tail) + len(key.Head)), 0 })
		for key, err := range keys {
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
