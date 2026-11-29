package graphcache

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/anaregdesign/lantern/core/collection/pq"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/search"
)

// EdgeWeighting selects the transform applied to a raw edge weight BEFORE the
// directional per-hop top/bottom-k prune (#410, #800). It replaces the
// historical tfidf bool threaded through the Neighbor* surface so a third
// strategy — and any future one — is a single enum arm rather than another
// boolean parameter.
type EdgeWeighting uint8

const (
	// WeightingRaw uses the live additive edge weight verbatim.
	WeightingRaw EdgeWeighting = iota
	// WeightingTFIDF applies the crude hub-suppressor w / log2(1 + df(head)).
	// It is cheap and O(1) per edge but corpus-size-blind; kept alongside
	// BM25 for its distinct, faster semantics.
	WeightingTFIDF
	// WeightingBM25 re-scores with Okapi BM25 over the per-vertex out-edge
	// distribution: TF = the live edge weight, DF = df(head) (distinct tails
	// into head), N = number of tails, DocLen = the tail's out-degree, and
	// AvgLen = mean out-degree. It runs through the shared search.BM25Score
	// kernel so graph edge weighting stays numerically identical to full-text
	// SearchVertices ranking, adding TF saturation, document-length
	// normalization, and a real N-aware IDF that TFIDF lacks.
	WeightingBM25
)

// scoreEdge applies the EdgeWeighting transform to one raw edge weight `sum`
// for a tail→head edge. headID and docLen (the tail's raw out-degree) feed the
// df- and length-dependent transforms; bm25N/bm25AvgLen are the corpus stats
// consulted only for WeightingBM25. It is the single scoring kernel shared by
// the per-hop Neighbor prune (neighborContext) and the PPR forward-push
// (PersonalizedPageRankContext) so both paths weight edges identically. The
// caller must hold GraphCache.mu — docFreq reads c.edges without taking its own
// lock, under the same contract as headsOf.
func (c *GraphCache[S, T]) scoreEdge(weighting EdgeWeighting, sum float32, headID vertexID, docLen, bm25N int, bm25AvgLen float64) float32 {
	var df int
	if weighting != WeightingRaw {
		df = c.edges.docFreq(headID)
	}
	return scoreGraphEdge(weighting, sum, df, docLen, bm25N, bm25AvgLen)
}

func scoreGraphEdge(weighting EdgeWeighting, sum float32, df, docLen, bm25N int, bm25AvgLen float64) float32 {
	switch weighting {
	case WeightingTFIDF:
		return sum / float32(math.Log2(1+float64(df)))
	case WeightingBM25:
		return float32(search.BM25Score(
			float64(sum), bm25AvgLen,
			df, bm25N, docLen,
			search.DefaultBM25K1, search.DefaultBM25B,
		))
	default: // WeightingRaw
		return sum
	}
}

// Neighbor walks the graph from seed and returns the visited subgraph. The
// per-hop top-k pruning keeps the k largest-weight edges when selectSmallest
// is false and the k smallest-weight edges when it is true (#560) — the
// caller picks the direction that matches its Objective so a cost-minimiser
// is not handed the costliest edges. weighting re-scores edge weights BEFORE
// the directional top/bottom-k selection (#800).
//
// keep is an optional frontier predicate (nil = accept all): a candidate head
// is expanded into the result only when keep(head) is true. It is applied at
// frontier materialisation, BEFORE scoring and the directional top/bottom-k
// prune, so top-k selects the k best *accepted* neighbours per hop. The seed
// is the anchor exemption — it is always retained and never passed through
// keep. Because the next-hop frontier is derived from the surviving edges, a
// matching vertex reachable only through a rejected "bridge" is not reached
// (induced-subgraph semantics). core stays generic: keep is just a predicate
// over S; the concrete prefix/string logic lives in the caller.
func (c *GraphCache[S, T]) Neighbor(seed S, step int, k int, weighting EdgeWeighting, selectSmallest bool, keep func(S) bool) *graph.Graph[S, T] {
	g, _ := c.NeighborContext(context.Background(), seed, step, k, weighting, selectSmallest, keep)
	return g
}

// NeighborContext is the context-aware variant of Neighbor. It returns
// ctx.Err() as soon as the context is cancelled or its deadline has expired
// — checked between BFS expansion steps — so handlers can short-circuit
// large traversals when the caller has given up. keep is the optional frontier
// predicate documented on Neighbor (nil = accept all).
func (c *GraphCache[S, T]) NeighborContext(ctx context.Context, seed S, step int, k int, weighting EdgeWeighting, selectSmallest bool, keep func(S) bool) (*graph.Graph[S, T], error) {
	g, _, err := c.neighborContext(ctx, seed, step, k, weighting, selectSmallest, keep, false)
	return g, err
}

// NeighborWithExpirationsContext returns the same subgraph as
// NeighborContext together with a parallel expirations map keyed by
// (tail, head). Both are computed under a single RLock so handlers can
// compose responses without re-acquiring the cache lock per edge.
//
// The expirations map only contains entries for edges that ended up in
// the returned graph; a missing or zero value means the edge has no
// known expiration. keep is the optional frontier predicate documented on
// Neighbor (nil = accept all).
func (c *GraphCache[S, T]) NeighborWithExpirationsContext(ctx context.Context, seed S, step int, k int, weighting EdgeWeighting, selectSmallest bool, keep func(S) bool) (*graph.Graph[S, T], map[S]map[S]time.Time, error) {
	return c.neighborContext(ctx, seed, step, k, weighting, selectSmallest, keep, true)
}

// ramTraversal couples the admitted scope and TTL instant to the cache held
// under its aggregate read lock. Keep the lock from selection through hydration.
// Existing-edge Adds still synchronize independently through their buckets.
type ramTraversal[S comparable, T any] struct {
	cache *GraphCache[S, T]
	now   time.Time
	scope *QueryView
}

func (c *GraphCache[S, T]) beginTraversalLocked(ctx context.Context) ramTraversal[S, T] {
	return ramTraversal[S, T]{cache: c, now: time.Now(), scope: queryViewFromContext(ctx)}
}

func (c *GraphCache[S, T]) neighborContext(ctx context.Context, seed S, step int, k int, weighting EdgeWeighting, selectSmallest bool, keep func(S) bool, collectExpirations bool) (*graph.Graph[S, T], map[S]map[S]time.Time, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	read := c.beginTraversalLocked(ctx)
	g, expires, err := read.neighbor(ctx, seed, step, k, weighting, selectSmallest, keep, collectExpirations)
	if fault := c.StorageError(); fault != nil {
		return nil, nil, fault
	}
	return g, expires, err
}

func (r ramTraversal[S, T]) neighbor(ctx context.Context, seed S, step int, k int, weighting EdgeWeighting, selectSmallest bool, keep func(S) bool, collectExpirations bool) (*graph.Graph[S, T], map[S]map[S]time.Time, error) {
	c := r.cache
	g := graph.NewGraph[S, T]()

	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	if r.scope != nil && !r.scope.Vertex(c.queryProjection(seed)) {
		return g, nil, nil
	}
	if v, ok := c.vertices.GetAt(seed, r.now); !ok {
		return g, nil, nil
	} else {
		g.Vertices[seed] = v
	}

	var mu sync.Mutex
	// seen marks every vertex ever queued into a frontier so each vertex is
	// expanded at most once; the frontier slices below replace the historical
	// grow-only targets map, whose full rescan each step cost
	// O(steps x discovered) (#838). Both are accessed only from the main
	// goroutine (between wg.Wait barriers), so plain structures suffice.
	// mu protects concurrent writes to g.Edges and (when requested)
	// expirations.
	seen := map[S]struct{}{seed: {}}
	frontier := []S{seed}
	// expirations is allocated up front so per-tail goroutines can publish
	// their surviving heads without an extra coordination pass.
	var expirations map[S]map[S]time.Time
	if collectExpirations {
		expirations = make(map[S]map[S]time.Time)
	}
	// We deliberately do NOT clone the entire edge table here: with c.mu
	// held read-locked, no writer can mutate c.edges.tf, so the per-tail
	// edgeCache.headsOf / docFreq accessors are safe to call directly.
	// This turns the per-call cost from O(V+E) (snapshotTF + snapshotDF)
	// into O(sum of degrees of visited tails).

	// BM25 corpus statistics are read once here (O(1), and only for the
	// BM25 weighting) under the same RLock the per-edge accessors rely on.
	// N = number of tails (documents); avgLen = mean out-degree. Each tail's
	// own out-degree is the per-document length, computed inside processTail.
	var bm25N int
	var bm25AvgLen float64
	if weighting == WeightingBM25 {
		tails, totalEdges := c.edges.corpusStats()
		bm25N = tails
		if tails > 0 {
			bm25AvgLen = float64(totalEdges) / float64(tails)
		}
	}

	// processTail computes one tail's top-k neighbor edges and publishes
	// them to g.Edges (and expirations, if requested) under mu. It is the
	// shared body used by both the sequential and worker-pool paths.
	processTail := func(t S) {
		// Referential closure (#750): a tail whose vertex is no longer live
		// contributes no edges, even if its buckets survive until the next
		// dangling-edge sweep.
		if !c.vertices.HasAt(t, r.now) {
			return
		}
		heads, ok := c.edges.headsOf(t)
		if !ok || len(heads) == 0 {
			return
		}
		// docLen is this tail's out-degree — the BM25 document length. Read
		// once here so BM25 length-normalises every edge of the tail against
		// the corpus mean (bm25AvgLen).
		docLen := len(heads)
		capacity := len(heads)
		if r.scope != nil {
			capacity = min(capacity, max(k, 0))
		}
		edges := make(pq.SortableMap[S, float32], capacity)
		var expRow map[S]time.Time
		if collectExpirations {
			expRow = make(map[S]time.Time, capacity)
		}
		for headID, w := range heads {
			head, ok := c.edges.resolveID(headID)
			if !ok {
				continue
			}
			// Frontier predicate: reject non-matching heads here, BEFORE
			// scoring and the Top(k)/Bottom(k) prune below, so top-k selects
			// the k best *accepted* neighbours. The seed is set on g.Vertices
			// before the walk and never reaches this loop, so it is exempt.
			if !c.queryEdgeVisible(r.scope, t, head) || !c.vertices.HasAt(head, r.now) || keep != nil && !keep(head) {
				continue
			}
			sum, latest, nonZero := w.snapshotAt(r.now)
			if !nonZero {
				continue
			}
			edges[head] = c.scoreEdge(weighting, sum, headID, docLen, bm25N, bm25AvgLen)
			if expRow != nil {
				expRow[head] = latest
			}
		}

		// Prune to the k edges at the Objective-selected extreme — the k
		// smallest weights when selectSmallest (MINIMIZE), the k largest
		// otherwise (#560) — then trim expirations to the survivors.
		if selectSmallest {
			edges = edges.BottomStable(k, stableKeyLess[S])
		} else {
			edges = edges.TopStable(k, stableKeyLess[S])
		}
		if expRow != nil {
			filtered := make(map[S]time.Time, len(edges))
			for head := range edges {
				if exp, has := expRow[head]; has {
					filtered[head] = exp
				}
			}
			expRow = filtered
		}

		mu.Lock()
		g.Edges[t] = edges
		if expRow != nil {
			expirations[t] = expRow
		}
		mu.Unlock()
	}

	for range step {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if len(frontier) == 0 {
			break
		}

		// Small frontiers run sequentially: goroutine startup and the
		// shared mu.Lock round-trip dominate per-tail sort work below the
		// threshold. Larger frontiers fan out across a bounded worker pool
		// (capped at GOMAXPROCS) so we keep parallelism without unbounded
		// goroutine spawning.
		if len(frontier) < neighborParallelThreshold {
			for _, tail := range frontier {
				processTail(tail)
			}
		} else {
			workers := runtime.GOMAXPROCS(0)
			if workers > len(frontier) {
				workers = len(frontier)
			}
			tailCh := make(chan S, len(frontier))
			for _, tail := range frontier {
				tailCh <- tail
			}
			close(tailCh)
			var wg sync.WaitGroup
			wg.Add(workers)
			for i := 0; i < workers; i++ {
				go func() {
					defer wg.Done()
					for t := range tailCh {
						processTail(t)
					}
				}()
			}
			wg.Wait()
		}

		// The next frontier is exactly the surviving heads of the tails just
		// processed that have never been queued before — no rescan of the
		// whole discovered graph per step (#838).
		var next []S
		for _, tail := range frontier {
			for head := range g.Edges[tail] {
				if _, ok := seen[head]; !ok {
					seen[head] = struct{}{}
					next = append(next, head)
				}
			}
		}
		frontier = next
	}

	// Each surviving endpoint was checked at this same instant. Hydrate it
	// once even when several retained edges reference it.
	for key := range seen {
		if key != seed {
			if value, ok := c.vertices.GetAt(key, r.now); ok {
				g.Vertices[key] = value
			}
		}
	}

	return g, expirations, nil
}

// PPR (Personalized PageRank) defaults and guards (#801).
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
	// pprQueueCompactThreshold avoids retaining a grow-only queue backing
	// array after most of its entries have been consumed.
	pprQueueCompactThreshold = 1024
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

func defaultPPRWorkBudget() PPRWorkBudget {
	return PPRWorkBudget{MaxPushes: 1_000_000, MaxTouchedEdges: 10_000_000}
}

func (b PPRWorkBudget) normalized() PPRWorkBudget {
	d := defaultPPRWorkBudget()
	if b.MaxPushes <= 0 {
		b.MaxPushes = d.MaxPushes
	}
	if b.MaxTouchedEdges <= 0 {
		b.MaxTouchedEdges = d.MaxTouchedEdges
	}
	return b
}

// PersonalizedPageRank is the context-free convenience wrapper over
// PersonalizedPageRankContext using context.Background(). See that method for
// the full contract.
func (c *GraphCache[S, T]) PersonalizedPageRank(seed S, topN int, alpha, epsilon float64, weighting EdgeWeighting, keep func(S) bool) *graph.Graph[S, T] {
	g, _ := c.PersonalizedPageRankContext(context.Background(), seed, topN, alpha, epsilon, weighting, keep)
	return g
}

// PersonalizedPageRankContext ranks vertices by their Personalized PageRank
// (a.k.a. Random-Walk-with-Restart) relevance to seed and returns a relevance
// star: a graph whose seed→v edge weight is π[v], the stationary mass a
// seed-anchored random surfer accumulates on v. It replaces the greedy,
// per-hop Top(k) walk of Neighbor* with a single global, seed-relative score
// (#801), so a vertex reached via many paths outranks one reached via a single
// weak path, and a globally popular hub is discounted relative to this seed.
//
// It is computed by local forward-push (Andersen–Chung–Lang): residual mass is
// pushed only through vertices whose residual exceeds eps·deg, touching
// O(1/(alpha·eps)) vertices independent of |V|/|E|. alpha is the restart
// probability (locality knob: higher = tighter, seed-proximate); epsilon the
// residual threshold (smaller = more accurate, more work). Non-positive or
// out-of-range alpha/epsilon fall back to DefaultPPRAlpha / DefaultPPREpsilon.
//
// weighting transforms each transition affinity BEFORE row-normalization
// (raw / tfidf / bm25, via the shared scoreEdge kernel) so BM25-weighted PPR
// composes for free. keep is the optional frontier predicate (#601): a head is
// only walked into (and ranked) when keep(head) is true; the seed is the
// anchor exemption. It uses the finite default PPRWorkBudget. Call
// PersonalizedPageRankWithWorkBudgetContext when the caller owns stricter
// operational limits.
func (c *GraphCache[S, T]) PersonalizedPageRankContext(ctx context.Context, seed S, topN int, alpha, epsilon float64, weighting EdgeWeighting, keep func(S) bool) (*graph.Graph[S, T], error) {
	return c.PersonalizedPageRankWithWorkBudgetContext(ctx, seed, topN, alpha, epsilon, weighting, keep, defaultPPRWorkBudget())
}

// PersonalizedPageRankWithWorkBudgetContext is PersonalizedPageRankContext
// with an explicit bound on forward pushes and scanned adjacency entries. A
// budget exhaustion returns ErrPPRWorkBudgetExceeded instead of a partial,
// falsely-converged relevance star.
func (c *GraphCache[S, T]) PersonalizedPageRankWithWorkBudgetContext(ctx context.Context, seed S, topN int, alpha, epsilon float64, weighting EdgeWeighting, keep func(S) bool, budget PPRWorkBudget) (*graph.Graph[S, T], error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	read := c.beginTraversalLocked(ctx)
	g, err := read.pageRank(ctx, seed, topN, alpha, epsilon, weighting, keep, budget)
	if fault := c.StorageError(); fault != nil {
		return nil, fault
	}
	return g, err
}

func (r ramTraversal[S, T]) pageRank(ctx context.Context, seed S, topN int, alpha, epsilon float64, weighting EdgeWeighting, keep func(S) bool, budget PPRWorkBudget) (*graph.Graph[S, T], error) {
	c := r.cache
	if alpha <= 0 || alpha >= 1 || math.IsNaN(alpha) || math.IsInf(alpha, 0) {
		alpha = DefaultPPRAlpha
	}
	if epsilon <= 0 || math.IsNaN(epsilon) || math.IsInf(epsilon, 0) {
		epsilon = DefaultPPREpsilon
	}

	g := graph.NewGraph[S, T]()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if r.scope != nil && !r.scope.Vertex(c.queryProjection(seed)) {
		return g, nil
	}
	sv, ok := c.vertices.GetAt(seed, r.now)
	if !ok {
		return g, nil
	}
	g.Vertices[seed] = sv

	p, err := r.pageRankMass(ctx, seed, alpha, epsilon, weighting, keep, budget)
	if err != nil {
		return nil, err
	}

	// Rank by PPR mass, excluding the seed, and keep the top-N. Reusing the
	// stable selector mirrors the per-hop prune in neighborContext so both
	// traversal paths resolve equal scores by ascending vertex key.
	scores := make(pq.SortableMap[S, float32], len(p))
	for key, mass := range p {
		if key == seed || mass <= 0 {
			continue
		}
		scores[key] = float32(mass)
	}
	if topN > 0 {
		scores = scores.TopStable(topN, stableKeyLess[S])
	}
	if len(scores) > 0 {
		row := make(map[S]float32, len(scores))
		for key, mass := range scores {
			if v, ok := c.vertices.GetAt(key, r.now); ok {
				g.Vertices[key] = v
				row[key] = mass
			}
		}
		if len(row) > 0 {
			g.Edges[seed] = row
		}
	}

	return g, nil
}

// stableKeyLess gives all string-keyed Lantern graphs a cheap, documented
// ascending-key tie-break. GraphCache remains generic for embedded callers;
// its fallback keeps the same deterministic textual identity for other
// comparable key types. Public RPC and SDK keys are strings.
func stableKeyLess[S comparable](a, b S) bool {
	if aString, ok := any(a).(string); ok {
		if bString, ok := any(b).(string); ok {
			return aString < bString
		}
	}
	return fmt.Sprint(a) < fmt.Sprint(b)
}

// pageRankMass computes the approximate PPR vector over this traversal's
// admitted scope and feeds both ranking and community sweeps.
func (r ramTraversal[S, T]) pageRankMass(ctx context.Context, seed S, alpha, epsilon float64, weighting EdgeWeighting, keep func(S) bool, budget PPRWorkBudget) (map[S]float64, error) {
	c := r.cache
	budget = budget.normalized()
	// BM25 corpus statistics are read once, only for the BM25 weighting, under
	// the same RLock the per-edge accessors rely on — identical to
	// neighborContext so PPR transitions and the BFS prune weight edges alike.
	var bm25N int
	var bm25AvgLen float64
	if weighting == WeightingBM25 {
		tails, totalEdges := c.edges.corpusStats()
		bm25N = tails
		if tails > 0 {
			bm25AvgLen = float64(totalEdges) / float64(tails)
		}
	}

	return pushPageRank(ctx, seed, alpha, epsilon, budget, 0, func(tail S, visit func(uint64) error) (pprRow[S], error) {
		var row pprRow[S]
		if !c.vertices.HasAt(tail, r.now) {
			return row, nil
		}
		heads, ok := c.edges.headsOf(tail)
		if !ok {
			return row, nil
		}
		capacity := len(heads)
		if r.scope != nil {
			capacity = min(capacity, 64)
		}
		edges := make([]pprEdge[S], 0, capacity)
		for headID, w := range heads {
			if err := visit(1); err != nil {
				return pprRow[S]{}, err
			}
			head, ok := c.edges.resolveID(headID)
			if !ok || !c.queryEdgeVisible(r.scope, tail, head) || !c.vertices.HasAt(head, r.now) || keep != nil && !keep(head) {
				continue
			}
			sum, _, nonZero := w.snapshotAt(r.now)
			if !nonZero {
				continue
			}
			weight := float64(c.scoreEdge(weighting, sum, headID, len(heads), bm25N, bm25AvgLen))
			if weight <= 0 {
				continue
			}
			edges = append(edges, pprEdge[S]{head: head, weight: weight})
		}
		// Enqueue heads in the same ascending order as the stored graph.
		// The order affects which residuals reach the push threshold.
		sort.Slice(edges, func(i, j int) bool { return stableKeyLess(edges[i].head, edges[j].head) })
		for _, edge := range edges {
			row.weight += edge.weight
		}
		row.degree = len(edges)
		row.edges = pprEdgesFromSlice(edges)
		return row, nil
	})
}

type pprEdge[S comparable] struct {
	head   S
	weight float64
}

type pprRow[S comparable] struct {
	degree int
	weight float64
	edges  iter.Seq2[pprEdge[S], error]
}

func pprEdgesFromSlice[S comparable](edges []pprEdge[S]) iter.Seq2[pprEdge[S], error] {
	return func(yield func(pprEdge[S], error) bool) {
		for _, edge := range edges {
			if !yield(edge, nil) {
				return
			}
		}
	}
}

// pushPageRank shares the forward-push algorithm across RAM and stored graph
// views. A row supplies its normalizing sum and degree before distributing
// residual; storage can compute both and stream the edges on a second pass.
func pushPageRank[S comparable](ctx context.Context, seed S, alpha, epsilon float64, budget PPRWorkBudget, maxStates int, read func(S, func(uint64) error) (pprRow[S], error)) (map[S]float64, error) {
	p := make(map[S]float64)
	residual := map[S]float64{seed: 1}
	queue := []S{seed}
	inQueue := map[S]bool{seed: true}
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
	compactQueue := func(qi int) ([]S, int) {
		if qi < pprQueueCompactThreshold || qi*2 < len(queue) {
			return queue, qi
		}
		active := append([]S(nil), queue[qi:]...)
		return active, 0
	}

	for qi := 0; qi < len(queue); {
		tail := queue[qi]
		var zero S
		queue[qi] = zero
		qi++
		inQueue[tail] = false
		mass := residual[tail]

		row, err := read(tail, visit)
		if err != nil {
			return nil, err
		}
		// Use a degree floor of 1 for sinks. Drain their alpha share into
		// the result, so a nontrivial residual is not stranded forever.
		if mass < epsilon*float64(max(row.degree, 1)) {
			queue, qi = compactQueue(qi)
			continue
		}
		if pushes >= budget.MaxPushes {
			return nil, budgetError()
		}
		residual[tail] = 0
		p[tail] += alpha * mass
		if row.weight > 0 {
			spread := (1 - alpha) * mass
			for edge, err := range row.edges {
				if err != nil {
					return nil, err
				}
				if maxStates > 0 && len(residual) >= maxStates {
					if _, exists := residual[edge.head]; !exists {
						return nil, ErrStoredTraversalBudgetExceeded
					}
				}
				residual[edge.head] += spread * (edge.weight / row.weight)
				if !inQueue[edge.head] {
					queue = append(queue, edge.head)
					inQueue[edge.head] = true
				}
			}
		}

		pushes++
		if pushes%pprCtxCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		queue, qi = compactQueue(qi)
	}
	return p, nil
}

// LocalCommunity is the context-free convenience wrapper over
// LocalCommunityContext using context.Background(). See that method for the
// full contract.
func (c *GraphCache[S, T]) LocalCommunity(seed S, maxSize int, alpha, epsilon float64, weighting EdgeWeighting, keep func(S) bool) (*graph.Graph[S, T], map[S]map[S]time.Time) {
	g, exp, _ := c.LocalCommunityContext(context.Background(), seed, maxSize, alpha, epsilon, weighting, keep)
	return g, exp
}

// LocalCommunityContext extracts the conductance-optimal local community
// around seed (#845): PageRank-Nibble — the shared ACL forward-push followed
// by a sweep cut. Vertices touched by the push are ordered by p(v)/d_w(v)
// descending (d_w = weighted out-degree after the weighting transform; sinks
// use a degree floor of 1; ties broken by ascending key order for
// determinism, with the seed always first) and the prefix minimising the
// directed weighted out-volume conductance is selected:
//
//	phi(S) = cut(S) / min(vol(S), volTouched − vol(S))
//
// maintained incrementally from out-adjacency alone. The volume universe is
// the touched set — the subgraph the push localised — which keeps the sweep
// O(touched·log touched + edges(touched)) instead of scanning the whole
// graph; edges leaving the touched set still count toward cut(S).
//
// maxSize caps the prefix length (the wire max_size — an UPPER BOUND, not an
// exact count: the sweep stops at the conductance minimum, which may come
// earlier). Degenerate sweeps (fewer than 3 touched vertices, or a monotone
// conductance profile with no interior minimum) fall back to top-maxSize by
// PPR mass, so selection degrades to the PPR arm's behaviour.
//
// Output contract — unlike the PPR relevance star, structure is preserved:
// the result is the INDUCED SUBGRAPH on the selected set: every member's
// live value plus every live edge among members with its weight and
// expiration, in the same (graph, expirations) shape as
// NeighborWithExpirationsContext. Edge weights carry the SAME weighting
// transform the sweep used, consistent with the BFS family: WeightingRaw
// (the default) returns the verbatim stored weight, so the structure-
// preserving view is unchanged; WeightingTFIDF/WeightingBM25 return the
// re-scored weight — which is also what a subsequent Reduction reduces
// over, so the tree honours the weighting. An unknown seed yields an empty
// graph.
func (c *GraphCache[S, T]) LocalCommunityContext(ctx context.Context, seed S, maxSize int, alpha, epsilon float64, weighting EdgeWeighting, keep func(S) bool) (*graph.Graph[S, T], map[S]map[S]time.Time, error) {
	return c.LocalCommunityWithWorkBudgetContext(ctx, seed, maxSize, alpha, epsilon, weighting, keep, defaultPPRWorkBudget())
}

// LocalCommunityWithWorkBudgetContext is LocalCommunityContext with an
// explicit budget for the shared PageRank-Nibble forward push. Exhaustion
// returns ErrPPRWorkBudgetExceeded; it never emits a partial community.
func (c *GraphCache[S, T]) LocalCommunityWithWorkBudgetContext(ctx context.Context, seed S, maxSize int, alpha, epsilon float64, weighting EdgeWeighting, keep func(S) bool, budget PPRWorkBudget) (*graph.Graph[S, T], map[S]map[S]time.Time, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	read := c.beginTraversalLocked(ctx)
	g, expires, err := read.community(ctx, seed, maxSize, alpha, epsilon, weighting, keep, budget)
	if fault := c.StorageError(); fault != nil {
		return nil, nil, fault
	}
	return g, expires, err
}

func (r ramTraversal[S, T]) community(ctx context.Context, seed S, maxSize int, alpha, epsilon float64, weighting EdgeWeighting, keep func(S) bool, budget PPRWorkBudget) (*graph.Graph[S, T], map[S]map[S]time.Time, error) {
	c := r.cache
	if alpha <= 0 || alpha >= 1 || math.IsNaN(alpha) || math.IsInf(alpha, 0) {
		alpha = DefaultPPRAlpha
	}
	if epsilon <= 0 || math.IsNaN(epsilon) || math.IsInf(epsilon, 0) {
		epsilon = DefaultPPREpsilon
	}

	g := graph.NewGraph[S, T]()

	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if r.scope != nil && !r.scope.Vertex(c.queryProjection(seed)) {
		return g, nil, nil
	}
	sv, ok := c.vertices.GetAt(seed, r.now)
	if !ok {
		return g, nil, nil
	}

	p, err := r.pageRankMass(ctx, seed, alpha, epsilon, weighting, keep, budget)
	if err != nil {
		return nil, nil, err
	}

	// The same BM25 stats the push used, re-read for the sweep's d_w — cheap
	// (corpusStats is O(1) since #838) and keeps pageRankMass's signature
	// narrow.
	var bm25N int
	var bm25AvgLen float64
	if weighting == WeightingBM25 {
		tails, totalEdges := c.edges.corpusStats()
		bm25N = tails
		if tails > 0 {
			bm25AvgLen = float64(totalEdges) / float64(tails)
		}
	}

	// Collect the touched vertices with positive mass, their transformed
	// out-adjacency (live + kept, same rules as the push), and weighted
	// out-degrees. Only edges into other TOUCHED vertices matter for the
	// incremental cut bookkeeping keyed by member sets, but edges to
	// untouched vertices still contribute to d_w — and therefore to cut —
	// so the boundary they form is not invisible to the sweep.
	touched := make([]S, 0, len(p))
	for v, mass := range p {
		if mass <= 0 {
			continue
		}
		touched = append(touched, v)
	}
	sort.Slice(touched, func(i, j int) bool { return stableKeyLess(touched[i], touched[j]) })
	adj := make(map[S][]pprEdge[S], len(touched))
	dw := make(map[S]float64, len(touched))
	var volTouched float64
	for _, u := range touched {
		var outs []pprEdge[S]
		if heads, ok := c.edges.headsOf(u); ok {
			docLen := len(heads)
			for headID, w := range heads {
				head, ok := c.edges.resolveID(headID)
				if !ok {
					continue
				}
				if !c.queryEdgeVisible(r.scope, u, head) || !c.vertices.HasAt(head, r.now) || keep != nil && !keep(head) && head != seed {
					continue
				}
				sum, _, nonZero := w.snapshotAt(r.now)
				if !nonZero {
					continue
				}
				a := float64(c.scoreEdge(weighting, sum, headID, docLen, bm25N, bm25AvgLen))
				if a <= 0 {
					continue
				}
				outs = append(outs, pprEdge[S]{head: head, weight: a})
			}
		}
		sort.Slice(outs, func(i, j int) bool { return stableKeyLess(outs[i].head, outs[j].head) })
		var du float64
		for _, edge := range outs {
			du += edge.weight
		}
		adj[u] = outs
		dw[u] = du
		volTouched += du
	}

	selected, err := sweepCommunity(seed, maxSize, touched, p, dw, volTouched, func(tail S) iter.Seq2[pprEdge[S], error] {
		return pprEdgesFromSlice(adj[tail])
	})
	if err != nil {
		return nil, nil, err
	}

	// Materialize the induced subgraph on the selected set: live member
	// values, and every live edge among members with its expiration and its
	// weighting-transformed weight (WeightingRaw = the verbatim stored
	// weight) — the same response shape, and the same scoreEdge transform,
	// the BFS family uses. Applying the transform here keeps the returned
	// weights consistent with the sweep's own d_w and makes any subsequent
	// Reduction reduce over the weighted graph.
	g.Vertices[seed] = sv
	for _, key := range selected {
		if key != seed {
			if value, ok := c.vertices.GetAt(key, r.now); ok {
				g.Vertices[key] = value
			}
		}
	}
	expirations := make(map[S]map[S]time.Time, len(selected))
	for _, v := range selected {
		if _, hydrated := g.Vertices[v]; !hydrated {
			continue
		}
		heads, ok := c.edges.headsOf(v)
		if !ok {
			continue
		}
		// docLen is v's full out-degree — the BM25 document length, read the
		// same way the sweep's adjacency pass and the BFS walk read it.
		docLen := len(heads)
		row := make(map[S]float32)
		expRow := make(map[S]time.Time)
		for headID, w := range heads {
			head, ok := c.edges.resolveID(headID)
			if _, hydrated := g.Vertices[head]; !ok || !hydrated || !c.queryEdgeVisible(r.scope, v, head) {
				continue
			}
			sum, latest, nonZero := w.snapshotAt(r.now)
			if !nonZero {
				continue
			}
			a := c.scoreEdge(weighting, sum, headID, docLen, bm25N, bm25AvgLen)
			if a <= 0 {
				continue
			}
			row[head] = a
			expRow[head] = latest
		}
		if len(row) > 0 {
			g.Edges[v] = row
			expirations[v] = expRow
		}
	}
	return g, expirations, nil
}

// sweepCommunity shares the conductance selection across RAM and stored
// graph views. Only heads that can join this sweep need a retained boundary
// weight; all other edges still contribute to the cut.
func sweepCommunity[S comparable](seed S, maxSize int, touched []S, p, dw map[S]float64, volTouched float64, outgoing func(S) iter.Seq2[pprEdge[S], error]) ([]S, error) {
	// Sweep order: p(v)/max(d_w(v),1) descending, ties by ascending key; the
	// seed is forced to position 0 so it is a member of every prefix.
	order := make([]S, 0, len(touched))
	for _, v := range touched {
		if v != seed {
			order = append(order, v)
		}
	}
	rate := func(v S) float64 { return p[v] / math.Max(dw[v], 1) }
	sort.Slice(order, func(i, j int) bool {
		ri, rj := rate(order[i]), rate(order[j])
		if ri != rj {
			return ri > rj
		}
		return lessKey(order[i], order[j])
	})
	order = append([]S{seed}, order...)

	// Incremental sweep. members is the growing prefix S; frontierWeight[x]
	// aggregates Σ_{u∈S} w(u→x) for x∉S so admitting x later removes its
	// incoming boundary weight from cut in O(1).
	limit := len(order)
	if maxSize > 0 && maxSize < limit {
		limit = maxSize
	}
	prefixCandidates := make(map[S]bool, limit)
	for _, key := range order[:limit] {
		prefixCandidates[key] = true
	}
	members := make(map[S]bool, limit)
	frontierWeight := make(map[S]float64, limit)
	var cut, vol float64
	bestPhi := math.Inf(1)
	bestLen := 0
	phis := make([]float64, 0, limit)
	for i := 0; i < limit; i++ {
		v := order[i]
		members[v] = true
		cut -= frontierWeight[v]
		delete(frontierWeight, v)
		for edge, err := range outgoing(v) {
			if err != nil {
				return nil, err
			}
			if members[edge.head] {
				continue
			}
			cut += edge.weight
			if prefixCandidates[edge.head] {
				frontierWeight[edge.head] += edge.weight
			}
		}
		vol += dw[v]

		denom := math.Min(vol, volTouched-vol)
		var phi float64
		switch {
		case denom <= 0:
			// The prefix swallowed (at least) the whole touched volume — the
			// trivial "everything" cut. Score it +Inf so the sweep can never
			// select the full universe just because its boundary vanished.
			phi = math.Inf(1)
		case cut == 0:
			// A closed prefix (no boundary at all) is a perfect community.
			phi = 0
		default:
			phi = cut / denom
		}
		phis = append(phis, phi)
		if phi < bestPhi {
			bestPhi = phi
			bestLen = i + 1
		}
	}

	// Degenerate sweep → fall back to top-maxSize by mass so behaviour
	// degrades to the PPR arm's selection. Degenerate means: too few touched
	// vertices to define a boundary, or a monotone conductance profile (no
	// interior minimum to call the community edge).
	selected := order[:max(bestLen, 1)]
	if len(touched) < 3 || isMonotone(phis) {
		// Deterministic mass ranking: (p desc, key asc). The pq.Top helper
		// breaks score ties arbitrarily, which would make tied memberships
		// flap across runs — the sweep's determinism contract covers the
		// fallback too.
		byMass := make([]S, 0, len(touched))
		for _, v := range touched {
			if v != seed {
				byMass = append(byMass, v)
			}
		}
		sort.Slice(byMass, func(i, j int) bool {
			if p[byMass[i]] != p[byMass[j]] {
				return p[byMass[i]] > p[byMass[j]]
			}
			return lessKey(byMass[i], byMass[j])
		})
		if maxSize > 0 && maxSize-1 < len(byMass) {
			byMass = byMass[:maxSize-1] // -1: the seed occupies one slot
		}
		selected = append([]S{seed}, byMass...)
	}

	return selected, nil
}

// isMonotone reports whether the conductance profile has no interior
// minimum: non-increasing throughout or non-decreasing throughout. A
// monotone profile means the sweep never found a boundary — the caller
// falls back to mass-ranked selection.
func isMonotone(phis []float64) bool {
	if len(phis) < 3 {
		return true
	}
	nonInc, nonDec := true, true
	for i := 1; i < len(phis); i++ {
		if phis[i] > phis[i-1] {
			nonInc = false
		}
		if phis[i] < phis[i-1] {
			nonDec = false
		}
	}
	return nonInc || nonDec
}

// lessKey is the deterministic tie-breaker for the sweep ordering: a total
// order over arbitrary comparable keys via their fmt representation. Only
// evaluated on exact p/d_w ties, so the formatting cost is negligible.
func lessKey[S comparable](a, b S) bool {
	return fmt.Sprint(a) < fmt.Sprint(b)
}
