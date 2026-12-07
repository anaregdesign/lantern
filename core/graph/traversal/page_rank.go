// Package traversal evaluates graph algorithms on caller-supplied adjacency.
package traversal

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
)

const (
	// DefaultPPRAlpha is the restart/teleport-to-seed probability used when a
	// caller passes a non-positive (or out-of-range) alpha. 0.15 is the
	// canonical PageRank damping complement — a broad, well-behaved locality.
	DefaultPPRAlpha = 0.15
	// DefaultPPREpsilon is the forward-push residual threshold used when a
	// caller passes a non-positive epsilon. 1e-4 keeps the push budget small
	// (O(1/(alpha*eps))) while staying accurate enough for ranking.
	DefaultPPREpsilon = 1e-4
	// pprCtxCheckInterval bounds cancellation latency both between pushes and
	// while scanning a high-degree adjacency row.
	pprCtxCheckInterval = 256
)

// PPRWorkBudget bounds actual forward-push work, independently of response
// size. Both fields must be positive; zero and negative values are normalised
// to the safe defaults so no caller accidentally opts into unbounded work.
// The server supplies its operator-owned budget for RPCs; direct core callers
// receive the same finite defaults.
type PPRWorkBudget struct {
	MaxPushes       int
	MaxTouchedEdges int
}

// ErrPPRWorkBudgetExceeded identifies exhausted forward-push work.
var ErrPPRWorkBudgetExceeded = errors.New("personalized pagerank work budget exhausted")

// PPRWorkBudgetExceededError reports a rejected, non-converged traversal. It
// deliberately contains counters rather than a partial graph: returning a
// truncated result as though it converged would give callers false confidence.
type PPRWorkBudgetExceededError struct {
	Budget       PPRWorkBudget
	Pushes       int
	TouchedEdges int
}

func (e *PPRWorkBudgetExceededError) Error() string {
	return fmt.Sprintf("%v: pushes=%d/%d touched_edges=%d/%d", ErrPPRWorkBudgetExceeded,
		e.Pushes, e.Budget.MaxPushes, e.TouchedEdges, e.Budget.MaxTouchedEdges)
}

func (e *PPRWorkBudgetExceededError) Unwrap() error { return ErrPPRWorkBudgetExceeded }

// DefaultBudget returns the work budget for direct callers.
func DefaultBudget() PPRWorkBudget {
	return PPRWorkBudget{MaxPushes: 1_000_000, MaxTouchedEdges: 10_000_000}
}

// NormalizeBudget supplies finite defaults for nonpositive limits.
func NormalizeBudget(b PPRWorkBudget) PPRWorkBudget {
	d := DefaultBudget()
	if b.MaxPushes <= 0 {
		b.MaxPushes = d.MaxPushes
	}
	if b.MaxTouchedEdges <= 0 {
		b.MaxTouchedEdges = d.MaxTouchedEdges
	}
	return b
}

// NormalizeParameters supplies stable defaults for invalid PPR parameters.
func NormalizeParameters(alpha, epsilon float64) (float64, float64) {
	if alpha <= 0 || alpha >= 1 || math.IsNaN(alpha) || math.IsInf(alpha, 0) {
		alpha = DefaultPPRAlpha
	}
	if epsilon <= 0 || math.IsNaN(epsilon) || math.IsInf(epsilon, 0) {
		epsilon = DefaultPPREpsilon
	}
	return alpha, epsilon
}

// ErrRetainedStateLimit identifies exhausted capacity for distinct states.
var ErrRetainedStateLimit = errors.New("personalized pagerank retained state limit reached")

// Edge is one weighted, directed transition from the current row.
type Edge[S comparable] struct {
	Head   S
	Weight float64
}

// Row supplies the degree, total weight, and ordered edges from one key.
type Row[S comparable] struct {
	Degree int
	Weight float64
	Edges  iter.Seq2[Edge[S], error]
}

// EdgesFromSlice streams the already ordered edges in the slice.
func EdgesFromSlice[S comparable](edges []Edge[S]) iter.Seq2[Edge[S], error] {
	return func(yield func(Edge[S], error) bool) {
		for _, edge := range edges {
			if !yield(edge, nil) {
				return
			}
		}
	}
}

// PageRankWorkspace lets callers admit retained keys and FIFO backing before
// they allocate. ReserveState is called once for each retained key.
// ResizeQueue is called while both the old and new backing can coexist.
type PageRankWorkspace[S comparable] struct {
	ReserveState func(S) error
	ResizeQueue  func(oldSlots, newSlots int) error
}

// PushPageRank estimates PageRank from seed using ordered adjacency rows.
// Callers supply normalized parameters and work limits. The reader receives
// a charge callback to account for edge work before returning its row.
func PushPageRank[S comparable](ctx context.Context, seed S, alpha, epsilon float64, budget PPRWorkBudget, maxStates int, read func(S, func(uint64) error) (Row[S], error)) (map[S]float64, error) {
	return PushPageRankWithWorkspace(ctx, seed, alpha, epsilon, budget, maxStates, read, PageRankWorkspace[S]{})
}

// PushPageRankWithWorkspace also admits the solver's growing retained state.
func PushPageRankWithWorkspace[S comparable](ctx context.Context, seed S, alpha, epsilon float64, budget PPRWorkBudget, maxStates int, read func(S, func(uint64) error) (Row[S], error), workspace PageRankWorkspace[S]) (map[S]float64, error) {
	if workspace.ReserveState != nil {
		if err := workspace.ReserveState(seed); err != nil {
			return nil, err
		}
	}
	var queue pageRankQueue[S]
	if err := queue.push(seed, workspace.ResizeQueue); err != nil {
		return nil, err
	}
	p := make(map[S]float64)
	type state struct {
		key      S // Canonical backing shared by the queue, residual state and mass.
		residual float64
		queued   bool
	}
	states := map[S]state{seed: {key: seed, residual: 1, queued: true}}
	pushes, touchedEdges := 0, 0
	budgetError := func() *PPRWorkBudgetExceededError {
		return &PPRWorkBudgetExceededError{Budget: budget, Pushes: pushes, TouchedEdges: touchedEdges}
	}
	visit := func(edges uint64) error {
		if edges > uint64(budget.MaxTouchedEdges-touchedEdges) {
			touchedEdges = budget.MaxTouchedEdges
			if touchedEdges < math.MaxInt {
				touchedEdges++ // Report the first rejected touch, even for a bulk charge.
			}
			return budgetError()
		}
		checkpoint := touchedEdges / pprCtxCheckInterval
		touchedEdges += int(edges)
		if checkpoint != touchedEdges/pprCtxCheckInterval {
			return ctx.Err()
		}
		return nil
	}
	for queue.count != 0 {
		tail := queue.pop()
		current := states[tail]
		current.queued = false
		mass := current.residual

		row, err := read(tail, visit)
		if err != nil {
			return nil, err
		}
		// Use a degree floor of 1 for sinks. Drain their alpha share into
		// the result, so a nontrivial residual is not stranded forever.
		if mass < epsilon*float64(max(row.Degree, 1)) {
			states[tail] = current
			continue
		}
		if pushes >= budget.MaxPushes {
			return nil, budgetError()
		}
		states[tail] = state{key: tail}
		p[tail] += alpha * mass
		if row.Weight > 0 {
			spread := (1 - alpha) * mass
			for edge, err := range row.Edges {
				if err != nil {
					return nil, err
				}
				head := edge.Head
				next, exists := states[head]
				if !exists {
					if maxStates > 0 && len(states) >= maxStates {
						return nil, ErrRetainedStateLimit
					}
					if workspace.ReserveState != nil {
						if err := workspace.ReserveState(head); err != nil {
							return nil, err
						}
					}
					next.key = head
				}
				head = next.key
				next.residual += spread * (edge.Weight / row.Weight)
				if !next.queued {
					if err := queue.push(head, workspace.ResizeQueue); err != nil {
						return nil, err
					}
					next.queued = true
				}
				states[head] = next
			}
		}

		pushes++
		if pushes%pprCtxCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
	}
	return p, nil
}

// A FIFO needs backing only for simultaneously pending keys. Repeated pushes
// reuse the vacated slots without copying or retaining consumed keys.
type pageRankQueue[S comparable] struct {
	keys         []S
	first, count int
}

func (q *pageRankQueue[S]) push(key S, reserve func(oldSlots, newSlots int) error) error {
	if q.count == len(q.keys) {
		if len(q.keys) > math.MaxInt/2 {
			return ErrRetainedStateLimit
		}
		capacity := max(1, len(q.keys)*2)
		if reserve != nil {
			if err := reserve(len(q.keys), capacity); err != nil {
				return err
			}
		}
		keys := make([]S, capacity)
		copied := copy(keys, q.keys[q.first:])
		copy(keys[copied:], q.keys[:q.first])
		q.keys, q.first = keys, 0
	}
	q.keys[(q.first+q.count)%len(q.keys)] = key
	q.count++
	return nil
}

func (q *pageRankQueue[S]) pop() S {
	key := q.keys[q.first]
	var zero S
	q.keys[q.first] = zero
	q.first = (q.first + 1) % len(q.keys)
	q.count--
	return key
}
