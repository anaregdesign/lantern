package graphcache

import (
	"sync"
	"sync/atomic"
	"time"
)

// edgeCache stores directed weighted edges using compact vertexID keys
// instead of the user-facing S type. Translation happens at the public API
// boundary via the shared *dictionary[S]: writes intern (and conditionally
// release on a no-op), reads look up, and the snapshot helpers resolve ids
// back to S so consumers (Neighbor, GraphCache.flush) can stay key-typed.
//
// Refcount discipline: every (tail, head) pair held in tf owns exactly one
// dict reference per endpoint. Adding a new edge interns both; deleting an
// edge releases both. Bumping the weight of an existing edge is refcount-
// neutral.
type edgeCache[S comparable] struct {
	// The first compound reader drains fast Adds under mu. Other readers can
	// share that cut until the last reader releases it.
	pinMu         sync.Mutex
	weightReaders atomic.Int32
	onPruned      func(vertexID, vertexID)
	readerBinding atomic.Pointer[edgeReaderBinding[S]]

	mu         sync.RWMutex
	defaultTTL time.Duration
	dict       *dictionary[S]
	tf         map[vertexID]edgeHeadSet
	df         map[vertexID]int // RAM only. Durable DF uses endpoint references.
	// edgeCount tracks the number of (tail, head) buckets held in tf,
	// incremented at every bucket creation and decremented in deleteLocked
	// (#838). It makes count() and corpusStats O(1) instead of an O(#tails)
	// walk — count() is sampled by Prometheus on every scrape and
	// corpusStats runs once per BM25-weighted traversal. Bucket create and
	// delete both happen under c.mu.Lock, so the counter shares tf's
	// locking contract (including the lock-free corpusStats read, which the
	// caller serializes via GraphCache.mu exactly as for len(c.tf)).
	edgeCount int
}

func newEdgeCache[S comparable](defaultTTL time.Duration, dict *dictionary[S]) *edgeCache[S] {
	return &edgeCache[S]{
		defaultTTL: defaultTTL,
		dict:       dict,
		tf:         make(map[vertexID]edgeHeadSet),
		df:         make(map[vertexID]int),
	}
}

// pinWeights runs after taking the aggregate graph lock. Weight-only Adds
// normally share the edge map RLock without the aggregate lock. While pinned,
// they take the ordinary slow path and wait for the aggregate lock instead.
func (c *edgeCache[S]) pinWeights() {
	c.pinMu.Lock()
	if c.weightReaders.Add(1) == 1 {
		c.mu.Lock()
		c.mu.Unlock() //nolint:staticcheck // Drain in-flight fast Adds that observed zero readers.
	}
	c.pinMu.Unlock()
}

func (c *edgeCache[S]) unpinWeights() { c.weightReaders.Add(-1) }

// lookupIDs resolves both endpoints under the dict's lock without bumping
// refcounts. Returns ok=false when either endpoint is unknown to the dict.
func (c *edgeCache[S]) lookupIDs(tail, head S) (vertexID, vertexID, bool) {
	if c.dict == nil {
		return 0, 0, false
	}
	tailID, ok := c.dict.lookup(tail)
	if !ok {
		return 0, 0, false
	}
	headID, ok := c.dict.lookup(head)
	if !ok {
		return 0, 0, false
	}
	return tailID, headID, true
}

// liveSumAt returns the current live weight sum for (tail, head) at now, or 0
// when the edge is absent. Unlike getDetailAt it does not gate on endpoint
// liveness or the nonZero flag — it reports exactly what the weight bucket
// holds, matching the sum the ContribID-dedup no-op path returns. Intended for
// callers already holding GraphCache.mu (the locked write path): it resolves
// ids without pinning (safe under the aggregate lock, where tf/dict are
// stable) and reads the weight under its own mutex, the same nesting the
// locked add path uses (#918).
func (c *edgeCache[S]) liveSumAt(tail, head S, now time.Time) float32 {
	tailID, headID, ok := c.lookupIDs(tail, head)
	if !ok {
		return 0
	}
	c.mu.RLock()
	w := c.tf[tailID].get(headID)
	c.mu.RUnlock()
	if w == nil {
		return 0
	}
	sum, _, _ := w.snapshotAt(now, c.edgeReader(tail, head).load)
	return sum
}

// bucketByKeysLocked resolves the requested keys before reading tf. Holding
// the Edge map lock excludes removal of the references owned by its buckets.
// The returned weight pointer remains valid after the caller unlocks.
func (c *edgeCache[S]) bucketByKeysLocked(tail, head S) *weight {
	tailID, headID, tailFound, headFound := c.dict.lookupBoth(tail, head)
	if !tailFound || !headFound {
		return nil
	}
	return c.tf[tailID].get(headID)
}

// getDetailAt returns a consistent pre- or post-delete weight. RAM point
// reads pin IDs across lookup; durable point reads resolve both keys under
// the Edge map lock so dictionary references remain structural counts.
func (c *edgeCache[S]) getDetailAt(tail, head S, now time.Time) (float32, time.Time, bool) {
	if c.dict == nil {
		return 0, time.Time{}, false
	}
	var bucket *weight
	if c.dict.edgeOnly {
		c.mu.RLock()
		bucket = c.bucketByKeysLocked(tail, head)
		c.mu.RUnlock()
	} else {
		tailID, headID, release, ok := c.dict.pinBoth(tail, head)
		if !ok {
			return 0, time.Time{}, false
		}
		defer release()
		c.mu.RLock()
		bucket = c.tf[tailID].get(headID)
		c.mu.RUnlock()
	}
	if bucket == nil {
		return 0, time.Time{}, false
	}
	sum, latest, nonZero := bucket.snapshotAt(now, c.edgeReader(tail, head).load)
	if !nonZero {
		// Physical reclamation belongs to the next GC tick.
		return 0, time.Time{}, false
	}
	return sum, latest, true
}

// headsOf returns the raw vertexID->*weight head map for `tail` without
// acquiring the edgeCache lock. The caller must hold the surrounding
// GraphCache.mu (R or W); under that lock, all edgeCache mutators are
// serialized so c.tf is stable for the duration of the read. Intended for
// the Neighbor read path, which only visits a small subset of tails and
// would otherwise pay the O(V+E) cost of snapshotTF on every call.
func (c *edgeCache[S]) headsOf(tail S) (edgeHeadSet, bool) {
	if c.dict == nil {
		return edgeHeadSet{}, false
	}
	tailID, ok := c.dict.lookup(tail)
	if !ok {
		return edgeHeadSet{}, false
	}
	heads, ok := c.tf[tailID]
	return heads, ok
}

// docFreq returns the number of structurally retained incoming Edges. The
// graph read lock stabilizes both outgoing adjacency and endpoint ownership.
func (c *edgeCache[S]) docFreq(head vertexID) int {
	if c.df != nil {
		return c.df[head]
	}
	refs := uint64(c.dict.endpointReferences(head))
	outgoing := uint64(c.tf[head].count())
	if refs < outgoing {
		panic("graphcache: Edge endpoint references below outgoing degree")
	}
	return int(refs - outgoing)
}

func (c *edgeCache[S]) noteIncomingEdgeLocked(head vertexID) {
	if c.df != nil {
		c.df[head]++
	}
}

// corpusStats returns the number of tails (documents) and the total number
// of (tail, head) edges held in tf, WITHOUT locking the edgeCache. Same lock
// contract as headsOf: the caller must hold the surrounding GraphCache.mu.
// The BM25 edge weighting derives its corpus terms from these once per
// traversal: N = tails and AvgLen = edges / tails (mean out-degree). Unlike
// count() it takes no edgeCache lock, so it composes inside the Neighbor read
// path which already holds GraphCache.mu read-locked.
func (c *edgeCache[S]) corpusStats() (tails, edges int) {
	return len(c.tf), c.edgeCount
}

// resolveID resolves a vertexID back to S without locking the edgeCache.
// Same lock contract as headsOf.
func (c *edgeCache[S]) resolveID(id vertexID) (S, bool) {
	if c.dict == nil {
		var zero S
		return zero, false
	}
	return c.dict.resolve(id)
}

// snapshotTF returns a shallow copy of the tail->heads map keyed by S so
// callers can iterate without holding the edgeCache lock. The inner *weight
// values are shared and remain individually thread-safe.
//
// Resolution from vertexID back to S happens under the edgeCache RLock so
// the returned S keys are guaranteed to match the ids that were live at
// snapshot time, even if a concurrent dict release later reuses an id.
func (c *edgeCache[S]) snapshotTF() map[S]map[S]*weight {
	c.mu.RLock()
	defer c.mu.RUnlock()

	out := make(map[S]map[S]*weight, len(c.tf))
	for tailID, heads := range c.tf {
		tail, ok := c.resolve(tailID)
		if !ok {
			continue
		}
		row := make(map[S]*weight, heads.count())
		for headID, w := range heads.all {
			head, ok := c.resolve(headID)
			if !ok {
				continue
			}
			row[head] = w
		}
		out[tail] = row
	}
	return out
}

// rangeBuckets invokes fn for every (tail, head, *weight) live in the
// cache, resolving both endpoints back to S under the edgeCache RLock.
// fn returns false to stop iteration early. Used by the replication
// snapshot path (#184); the per-bucket *weight pointer is safe to read
// after the iteration returns because GraphCache.SnapshotEdges holds
// c.GraphCache.mu for the whole snapshot pass and no concurrent mutator
// can drop the bucket out from under it.
func (c *edgeCache[S]) rangeBuckets(fn func(tail, head S, w *weight) bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for tailID, heads := range c.tf {
		tail, ok := c.resolve(tailID)
		if !ok {
			continue
		}
		for headID, w := range heads.all {
			head, ok := c.resolve(headID)
			if !ok {
				continue
			}
			if !fn(tail, head, w) {
				return
			}
		}
	}
}

// resolve is a tiny wrapper so the lookupless tests (no dict) degrade
// gracefully rather than nil-panicking. Production paths always have a
// dict configured by NewGraphCache.
func (c *edgeCache[S]) resolve(id vertexID) (S, bool) {
	if c.dict == nil {
		var zero S
		return zero, false
	}
	return c.dict.resolve(id)
}

// count returns the current number of (tail, head) edges held in tf.
// It acquires only an RLock so it is safe to call from metric collectors.
func (c *edgeCache[S]) count() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.edgeCount
}
