package graphcache

import (
	"bytes"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/hlc"
)

type weightValue struct {
	value      float32
	expiration time.Time
	// True only for a reset source restored from a folded graph-only backup (or
	// replayed from its explicit graph-only Snapshot variant).
	derivedAggregate bool
	// hlc is the original causal position of a replicated Add. A reset may
	// arrive after a newer Add, so the bucket must retain this position to
	// decide which contributions survive independently of delivery order.
	hlc hlc.Timestamp
	// contribID identifies the originating contribution for replicated
	// (idempotent) writes. The zero value means "no identity" and disables
	// dedup; local non-replicated writes always use the zero value so two
	// distinct local Add calls remain distinct.
	contribID ContribID
	// ordinal preserves physical identity and order for distinct local Adds.
	// The reset source and replicated Adds have ordinal zero.
	ordinal uint64
}

// weight aggregates additive contributions to an edge, each with its own
// expiration. It is safe for concurrent use; the cached sum lets readers avoid
// re-scanning the slice on every call.
type weight struct {
	// A pending Source journal keeps its own read and repair provenance.
	reader weightReader
	// A cold fold describes retained Sources. Count remains exact even
	// when reclamation invalidates the rest of the summary.
	//
	// A resident fold caches Weight and the earliest finite deadline.
	// Count is the length at the last compaction. Add uses
	// max(weightCompactMin, 2*Count) to keep write-only buckets bounded.
	// Publication recomputes the other fields from the resident Sources.
	fold        graph.EdgeSummary
	changes     sourceChanges
	lastOrdinal uint64
	mu          sync.Mutex
	values      []weightValue
	// Keep the byte-sized tags together in the per-Edge descriptor.
	storedSummaryInvalid bool
	cold                 bool
	// A read/compaction sums replicated rows in canonical causal order so
	// every replica rounds a float32 sum in the same order. Local rows carry
	// zero HLC and retain insertion order.
	needsSort bool
	// lastHLC is the most recent HLC timestamp accepted by a Put-style
	// (LWW) write. Zero value means "no LWW write has happened yet" — in
	// that case the next Put-with-HLC always wins. Used only by the
	// replication apply path; local writers do not touch it.
	lastHLC hlc.Timestamp
}

// expires mirrors cache.IsLiveAt: only Go zero time is permanent. Even
// epoch-range deadlines must trigger weight reconciliation.
func expires(expiration time.Time) bool {
	return !expiration.IsZero()
}

// weightCompactMin is the floor under the 2× growth trigger. Below this we
// never compact — the slice header is already cheap and the linear walk would
// dominate the add. Picked to roughly match an L1-resident weightValue slice.
const weightCompactMin = 64

func newWeight() *weight {
	return &weight{}
}

// noteExpirationLocked folds a newly-appended contribution's expiration into
// minExp. Caller must hold w.mu. Permanent contributions are ignored so they
// never trip the reconcile-at-read trigger.
func (w *weight) noteExpirationLocked(expiration time.Time) {
	if !expires(expiration) {
		return
	}
	if w.fold.Earliest.IsZero() || expiration.Before(w.fold.Earliest) {
		w.fold.Earliest = expiration
	}
}

func (w *weight) value() float32 {
	sum, _, _ := w.snapshot()
	return sum
}

func (w *weight) addWithExpiration(value float32, expiration time.Time) {
	w.addWithExpirationContrib(value, expiration, ContribID{})
}

// addWithExpirationContrib is the dedup-aware sibling of addWithExpiration.
// When contribID is non-zero and a live (unexpired) entry with the same
// contribID is already present, the call is a no-op and returns false —
// this is the idempotency guarantee the replication apply path (#182)
// needs when a peer re-delivers a mutation. A zero contribID disables
// dedup and behaves exactly like addWithExpiration; this is the local
// (non-replicated) write path.
//
// It is a thin facade over addWithExpirationContribAt with now = time.Now();
// the two must not drift, so the whole body lives in the *At form (#917).
func (w *weight) addWithExpirationContrib(value float32, expiration time.Time, contribID ContribID) bool {
	applied, _ := w.addWithExpirationContribAt(value, expiration, contribID, time.Now())
	return applied
}

// addWithExpirationContribAt is addWithExpirationContrib with a caller-supplied
// liveness clock, additionally returning the post-apply weight sum (#897) so an
// additive write reads back its own effect atomically — the building block for a
// race-free increment-then-check counter. It uses the SAME amortized-compaction
// trigger as addWithExpirationContrib so the hot add path stays O(1) amortized:
// force-flushing on every call would make a write-only hot edge O(N) per add and
// O(N²) overall (regressing #743's fast path).
//
// The returned `effective` is always the exact live sum (#917). Before reading
// sum back, the method reconciles expired-but-unflushed contributions, but only
// when the earliest deadline has arrived, so the live-dominated hot
// path (nothing expired) still returns in O(1) with no flush, while the
// short-TTL rolling-window counter no longer reports a sum inflated by expired
// contributions lingering below the compaction floor. Both return paths are
// exact: the applied path and the ContribID-dedup no-op path.
func (w *weight) addWithExpirationContribAt(value float32, expiration time.Time, contribID ContribID, now time.Time) (applied bool, effective float32) {
	return w.addWithExpirationContribHLCAt(value, expiration, contribID, hlc.Timestamp{}, now, nil)
}

func (w *weight) addWithExpirationContribHLCAt(value float32, expiration time.Time, contribID ContribID, ts hlc.Timestamp, now time.Time, load weightReaderLoader) (applied bool, effective float32) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.editLocked(now, load) {
		return false, 0
	}
	// Reconcile before we read sum back: once now reaches the earliest
	// expiration, at least one contribution has decayed and sum is stale.
	// This is a single compare when nothing has expired (deadline in the
	// future or absent), and a bounded flush exactly when staleness exists.
	if !w.fold.Earliest.IsZero() && !now.Before(w.fold.Earliest) {
		w.flushLockedAt(now)
	}
	if !contribID.IsZero() || ts != (hlc.Timestamp{}) {
		var state causalState
		if ts != (hlc.Timestamp{}) {
			state.watermark = w.lastHLC
		}
		if !contribID.IsZero() {
			for _, source := range w.values {
				if source.contribID == contribID && cache.IsLiveAt(source.expiration, now) {
					state.sourcePresent = true
					break
				}
			}
		}
		if state.transition(addWrite, ts, now) != appendSource {
			return false, w.fold.Weight
		}
	}
	var ordinal uint64
	if contribID.IsZero() {
		// A uint64 cannot be exhausted by practical workloads. Refuse a
		// saturated restored bucket without reusing an existing identity.
		if w.lastOrdinal == ^uint64(0) {
			return false, w.fold.Weight
		}
		w.lastOrdinal++
		ordinal = w.lastOrdinal
	}
	added := weightValue{
		ordinal:    ordinal,
		value:      value,
		expiration: expiration,
		contribID:  contribID,
		hlc:        ts,
	}
	w.values = append(w.values, added)
	w.changes.note(added, false)
	if ts != (hlc.Timestamp{}) && len(w.values) > 1 {
		prev := w.values[len(w.values)-2]
		if ts.Less(prev.hlc) || (ts == prev.hlc && bytes.Compare(contribID[:], prev.contribID[:]) < 0) {
			w.needsSort = true
		}
	}
	w.fold.Weight += value
	w.noteExpirationLocked(expiration)
	if n := len(w.values); !cache.IsLiveAt(expiration, now) ||
		w.needsSort || (n > weightCompactMin && n > 2*w.fold.Count) {
		w.flushLockedAt(now)
	}
	return true, w.fold.Weight
}

func (w *weight) addWithTTL(value float32, ttl time.Duration) {
	w.addWithExpiration(value, time.Now().Add(ttl))
}

// putWithExpirationHLCMode installs the reset source at ts and retains Add rows
// causally newer than it, even if those Adds arrived first. Returns
// applied=true when ts is at least the previous Put floor. The cached sum
// and lastHLC move together so subsequent comparisons are consistent.
func (w *weight) putWithExpirationHLCMode(value float32, expiration time.Time, ts hlc.Timestamp, derivedAggregate bool, now time.Time, load weightReaderLoader) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !resetWrite.admits(ts, w.lastHLC) {
		return false
	}
	reset := weightValue{value: value, expiration: expiration, hlc: ts, derivedAggregate: derivedAggregate}
	if handled, applied := w.applyStoredResetLocked(storedReset{dropThrough: ts, watermark: ts, replacement: reset, hasReplacement: true}, now, load); handled {
		return applied
	}
	if !w.editForResetLocked(ts, now, load) {
		return false
	}
	w.retainAddsNewerThanLocked(ts)
	w.values = append(w.values, reset)
	w.changes.note(reset, false)
	w.flushLockedAt(now)
	w.lastHLC = ts
	return true
}

// resetWithoutPutHLC applies a born-expired Put: newer Adds survive, while
// the Put floor remains in lastHLC and is also retained outside the bucket.
func (w *weight) resetWithoutPutHLC(ts hlc.Timestamp, now time.Time, load weightReaderLoader) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !resetWrite.admits(ts, w.lastHLC) {
		if !w.editLocked(now, load) {
			return true
		}
		return len(w.values) > 0
	}
	if handled, retained := w.applyStoredResetLocked(storedReset{dropThrough: ts, watermark: ts}, now, load); handled {
		return retained
	}
	if !w.editForResetLocked(ts, now, load) {
		return true
	}
	w.retainAddsNewerThanLocked(ts)
	w.lastHLC = ts
	w.flushLockedAt(now)
	return len(w.values) > 0
}

// resetDeleteHLC leaves only Adds causally newer than an explicit Delete.
// The D4 tombstone retains the Delete floor.
func (w *weight) resetDeleteHLC(ts hlc.Timestamp, now time.Time, load weightReaderLoader) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if handled, retained := w.applyStoredResetLocked(storedReset{dropThrough: ts}, now, load); handled {
		return retained
	}
	if !w.editForResetLocked(ts, now, load) {
		return true
	}
	w.retainAddsNewerThanLocked(ts)
	w.lastHLC = hlc.Timestamp{}
	w.flushLockedAt(now)
	return len(w.values) > 0
}

func (w *weight) retainAddsNewerThanLocked(ts hlc.Timestamp) {
	kept := w.values[:0]
	for _, v := range w.values {
		if !v.contribID.IsZero() && addWrite.admits(v.hlc, ts) {
			kept = append(kept, v)
		} else {
			w.changes.note(v, true)
		}
	}
	w.values = kept
	w.needsSort = true
}

// removeContributionAt removes only the live Add row with the requested
// identity. Re-folding from source rows preserves canonical float32 rounding.
func (w *weight) removeContributionAt(id ContribID, now time.Time, load weightReaderLoader) (existed, empty bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.editLocked(now, load) {
		return false, false
	}
	w.flushLockedAt(now)
	for i := 0; i < len(w.values); {
		if w.values[i].contribID != id {
			i++
			continue
		}
		existed = true
		w.changes.note(w.values[i], true)
		copy(w.values[i:], w.values[i+1:])
		w.values[len(w.values)-1] = weightValue{}
		w.values = w.values[:len(w.values)-1]
	}
	if existed {
		w.needsSort = true
		w.flushLockedAt(now)
	}
	return existed, len(w.values) == 0
}

// lastPutTimestamp returns the causal floor carried by this bucket without
// reconciling its TTL contributions. Accepted-expired Put uses it before
// physically deleting a bucket, so a strictly older overwrite cannot erase a
// newer live register merely because the candidate itself has no live value.
func (w *weight) lastPutTimestamp() hlc.Timestamp {
	if w == nil {
		return hlc.Timestamp{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastHLC
}

func (w *weight) isZero() bool {
	zero, _ := w.isZeroAndPruned()
	return zero
}

// isZeroAndPruned reports the contributions physically compacted by this
// inspection. GC uses the count to distinguish contribution expiry inside a
// live bucket from removal of the entire edge bucket.
func (w *weight) isZeroAndPruned() (bool, int) {
	return w.isZeroAndPrunedAt(time.Now(), nil)
}

// Snapshot migration inspects retained evidence without materializing a cold
// bucket or pruning source payloads before a later snapshot pass.
func (w *weight) reclamationStateAt(now time.Time, load weightReaderLoader) (hlc.Timestamp, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	summary, err := w.liveSummaryLocked(now, load)
	return w.lastHLC, summary.Reclaimable(), err
}

func (w *weight) isZeroAndPrunedAt(now time.Time, load weightReaderLoader) (bool, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cold {
		summary, err := w.coldSummaryLocked(now, load)
		if err != nil {
			return false, 0
		}
		return summary.Reclaimable(), w.fold.Count - summary.Count
	}
	before := len(w.values)
	summary := w.flushLockedAt(now)
	return summary.Reclaimable(), before - summary.Count
}

// replace atomically swaps all contributions for a single (value, expiration)
// contribution under the weight's own lock. A concurrent lock-free reader
// (snapshot) therefore observes either the pre-replace or the post-replace
// value and never an empty bucket. This is what lets the local PutEdge path
// replace an existing edge in place instead of delete+add, preserving the
// atomic-replace contract (no transient NotFound) for point reads that no
// longer hold GraphCache.mu (#740).
//
// lastHLC is reset to the zero value so the resulting state is identical to
// the fresh newWeight()+single-add the old delete+add path produced; the
// replicated LWW path uses putWithExpirationHLC, not this helper.
func (w *weight) replace(value float32, expiration time.Time) hlc.Timestamp {
	w.mu.Lock()
	defer w.mu.Unlock()
	before := w.lastHLC
	w.cold = false
	w.changes = nil // full replacement may remove a cold source set
	w.values = w.values[:0]
	w.values = append(w.values, weightValue{value: value, expiration: expiration})
	w.fold = graph.EdgeSummary{Weight: value, Count: 1}
	w.noteExpirationLocked(expiration)
	w.lastHLC = hlc.Timestamp{}
	w.needsSort = false
	return before
}

// snapshot returns the sum, expiration and visibility of one live source set.
func (w *weight) snapshot() (sum float32, latest time.Time, nonZero bool) {
	return w.snapshotAt(time.Now(), nil)
}

// snapshotAt is snapshot with the liveness clock supplied by the caller
// (#838). A traversal samples time.Now() ONCE and passes the same instant to
// every visited edge, so (a) a walk over E' edges performs one clock read
// instead of E', and (b) every edge in one walk decides liveness against the
// same reference time instead of instants that drift as the walk progresses.
func (w *weight) snapshotAt(now time.Time, load weightReaderLoader) (sum float32, latest time.Time, nonZero bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.snapshotLockedAt(now, load)
}

// snapshotLockedAt is the shared body for a point read and a multi-edge read
// that has locked all of its buckets before sampling one observation time.
// Caller must hold w.mu.
func (w *weight) snapshotLockedAt(now time.Time, load weightReaderLoader) (sum float32, latest time.Time, nonZero bool) {
	summary, err := w.liveSummaryLocked(now, load)
	if err != nil {
		return 0, time.Time{}, false
	}
	return summary.Weight, summary.Expiration(), summary.Weight != 0
}

// snapshotEntry returns a copy of the bucket's live contributions, the
// recorded lastHLC, and whether any live contributions remain — all under
// a single lock. Used by the replication snapshot path (#184) to preserve
// per-contribution decomposition (so the receiver's ContribID dedup stays
// effective when the live tail re-delivers the same writes).
//
// `now` is passed in so an entire snapshot pass observes a single
// reference time and edges decide expiration consistently.
func (w *weight) snapshotEntry(now time.Time, load weightReaderLoader) ([]SnapshotContribution, hlc.Timestamp, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	values := w.values
	if w.cold {
		reader := w.sourceReader(load)
		if reader == nil {
			return nil, w.lastHLC, false
		}
		loaded, err := reader.values()
		if err != nil {
			return nil, w.lastHLC, false
		}
		loaded = slices.DeleteFunc(loaded, func(v weightValue) bool { return !cache.IsLiveAt(v.expiration, now) })
		sortWeightValues(loaded)
		values = loaded
	}
	out := make([]SnapshotContribution, 0, len(values))
	for _, v := range values {
		if !cache.IsLiveAt(v.expiration, now) {
			continue
		}
		out = append(out, SnapshotContribution{
			Weight:           v.value,
			Expiration:       v.expiration,
			ContribID:        v.contribID,
			HLC:              v.hlc,
			DerivedAggregate: v.derivedAggregate,
		})
	}
	if len(out) == 0 {
		return nil, w.lastHLC, false
	}
	return out, w.lastHLC, true
}

// Multiple readers can hold different observation times under the graph
// read lock. Reading at a later time must leave earlier readers' sources
// available. Expiration is physically applied by edits and GC.
func (w *weight) liveSummaryLocked(now time.Time, load weightReaderLoader) (graph.EdgeSummary, error) {
	if w.cold {
		return w.coldSummaryLocked(now, load)
	}
	return w.foldLockedAt(now, false), nil
}

func (w *weight) flushLockedAt(now time.Time) graph.EdgeSummary {
	summary := w.foldLockedAt(now, true)
	w.values = w.values[:summary.Count]
	w.fold = summary
	return summary
}

// foldLockedAt visits resident sources in canonical addition order. When
// compacting, it moves survivors into the front of the existing slice.
func (w *weight) foldLockedAt(now time.Time, compact bool) graph.EdgeSummary {
	if w.needsSort {
		sortWeightValues(w.values)
		w.needsSort = false
	}
	var summary graph.EdgeSummary
	for _, v := range w.values {
		if cache.IsLiveAt(v.expiration, now) {
			if compact {
				w.values[summary.Count] = v
			}
			summary.AddSource(v.value, v.expiration, !v.contribID.IsZero())
		} else if compact {
			w.changes.note(v, true)
		}
	}
	return summary
}

func sortWeightValues(values []weightValue) {
	sort.SliceStable(values, func(i, j int) bool {
		a, b := values[i], values[j]
		if a.hlc != b.hlc {
			return a.hlc.Less(b.hlc)
		}
		return bytes.Compare(a.contribID[:], b.contribID[:]) < 0
	})
}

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
	tf         map[vertexID]map[vertexID]*weight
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
		tf:         make(map[vertexID]map[vertexID]*weight),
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
	var w *weight
	if heads, ok := c.tf[tailID]; ok {
		w = heads[headID]
	}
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
	return c.tf[tailID][headID]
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
		bucket = c.tf[tailID][headID]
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
func (c *edgeCache[S]) headsOf(tail S) (map[vertexID]*weight, bool) {
	if c.dict == nil {
		return nil, false
	}
	tailID, ok := c.dict.lookup(tail)
	if !ok {
		return nil, false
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
	outgoing := uint64(len(c.tf[head]))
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
		row := make(map[S]*weight, len(heads))
		for headID, w := range heads {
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
		for headID, w := range heads {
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

// addWithExpiration appends a (value, expiration) contribution to the
// (tail, head) edge. It returns:
//
//   - created: true if this call created a new (tail, head) bucket (i.e.
//     this is the first contribution for the edge), false when the bucket
//     already existed and this call merely appended to its weight.
//   - tailID, headID: the dict-resolved endpoint IDs, valid whenever a
//     dict is configured. Callers use these IDs to maintain side indexes
//     (e.g. the per-tail head radix) without re-entering the dict.
//
// Fast path: existing edge. A hot counter-style edge gets updated every
// few ms; the slow path below would acquire the dict write lock twice
// (intern tail, intern head) and the dict release lock twice (revert
// the bumps) plus the edgeCache write lock — five global serialization
// points to append a float to a slice. If both endpoints are already
// interned AND the (tail, head) bucket already exists, we can skip
// every dict mutation and the edgeCache write lock entirely.
//
// Race note: a concurrent delete between RUnlock and the weight append
// can leave us appending to a *weight that has just been detached from
// the map. That is harmless — the weight pointer stays valid, but the
// orphan is no longer reachable through tf, so the write effectively
// vanishes. The user-visible semantics of "concurrent add+delete on the
// same edge" are already racy under the slow path; the fast path
// preserves that contract without introducing new visibility issues.
func (c *edgeCache[S]) addWithExpiration(tail, head S, w float32, expiration time.Time) (created bool, tailID, headID vertexID) {
	created, tailID, headID, _, _ = c.addWithExpirationContribAt(tail, head, w, expiration, ContribID{}, time.Now())
	return
}

// addWithExpirationContrib is the dedup-aware sibling used by the
// replication apply path. When contribID is non-zero and the same
// contribution has already been recorded on the (tail, head) edge, the
// call is an exact no-op (no intern, no append, no bucket creation) and
// returns applied=false. A zero contribID falls through to the legacy
// additive semantics.
//
// The dict-refcount and bucket-creation accounting mirror addWithExpiration
// so callers can drive both helpers through onEdgeAddedLocked without
// branching on the dedup outcome — applied=false simply means "skip
// downstream side indexes too".
//
// `now` supplies the liveness clock and `effective` returns the post-apply
// live weight sum for the edge (#897); see weight.addWithExpirationContribAt.
func (c *edgeCache[S]) addWithExpirationContribAt(tail, head S, w float32, expiration time.Time, contribID ContribID, now time.Time) (created bool, tailID, headID vertexID, applied bool, effective float32) {
	return c.addWithExpirationContribHLCAt(tail, head, w, expiration, contribID, hlc.Timestamp{}, now)
}

func (c *edgeCache[S]) addWithExpirationContribHLCAt(tail, head S, w float32, expiration time.Time, contribID ContribID, ts hlc.Timestamp, now time.Time) (created bool, tailID, headID vertexID, applied bool, effective float32) {
	if c.dict != nil {
		if tID, hID, okT, okH := c.dict.lookupBoth(tail, head); okT && okH {
			c.mu.RLock()
			if heads, ok := c.tf[tID]; ok {
				if edge, ok := heads[hID]; ok {
					c.mu.RUnlock()
					applied, effective = edge.addWithExpirationContribHLCAt(w, expiration, contribID, ts, now, c.edgeReader(tail, head).load)
					return false, tID, hID, applied, effective
				}
			}
			c.mu.RUnlock()
		}
	}

	// Slow path: new edge (or first writer when dict is nil in tests).
	// Intern both endpoints OUTSIDE the edgeCache lock so the dict can serve
	// readers in parallel. The intern call is the +1 we either keep (new
	// edge) or undo (existing edge) under the edgeCache lock below.
	tailID, headID = c.internEndpoints(tail, head)

	c.mu.Lock()
	defer c.mu.Unlock()

	heads, ok := c.tf[tailID]
	if !ok {
		heads = make(map[vertexID]*weight)
		c.tf[tailID] = heads
	}

	edge, existed := heads[headID]
	if !existed {
		edge = newWeight()
		heads[headID] = edge
		c.noteIncomingEdgeLocked(headID)
		c.edgeCount++
		created = true
	} else if c.dict != nil {
		// Edge already present: revert the intern bumps to keep the
		// "one ref per endpoint per edge" invariant. This branch is
		// now rare — the fast path above handles the common case —
		// but it remains correct for the lookupBoth-missed window
		// (e.g. tail interned between lookupBoth and intern).
		c.dict.release(tailID)
		c.dict.release(headID)
	}

	applied, effective = edge.addWithExpirationContribHLCAt(w, expiration, contribID, ts, now, c.edgeReader(tail, head).load)
	return created, tailID, headID, applied, effective
}

func (c *edgeCache[S]) resetWithoutPutHLC(tail, head S, ts hlc.Timestamp, now time.Time) bool {
	w := c.bucket(tail, head)
	return w != nil && w.resetWithoutPutHLC(ts, now, c.edgeReader(tail, head).load)
}

func (c *edgeCache[S]) bucket(tail, head S) *weight {
	tailID, headID, ok := c.lookupIDs(tail, head)
	if !ok {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.tf[tailID][headID]
}

func (c *edgeCache[S]) internEndpoints(tail, head S) (vertexID, vertexID) {
	if c.dict == nil {
		return 0, 0
	}
	return c.dict.intern(tail), c.dict.intern(head)
}

// putWithExpiration atomically replaces the (tail, head) edge weight with a
// single contribution. When the bucket already exists the replacement happens
// in place under the weight's own lock (edge.replace), so a lock-free reader
// never observes a transient missing edge — this is the local PutEdge
// atomic-replace contract, previously enforced by holding GraphCache.mu across
// a delete+add. When the bucket is absent it is created exactly like
// addWithExpiration. Returns created and the endpoint IDs for side indexes,
// plus the previous Put watermark for causal accounting.
func (c *edgeCache[S]) putWithExpiration(tail, head S, w float32, expiration time.Time) (created bool, tailID, headID vertexID, before hlc.Timestamp) {
	if c.dict != nil {
		if tID, hID, okT, okH := c.dict.lookupBoth(tail, head); okT && okH {
			c.mu.RLock()
			if heads, ok := c.tf[tID]; ok {
				if edge, ok := heads[hID]; ok {
					c.mu.RUnlock()
					return false, tID, hID, edge.replace(w, expiration)
				}
			}
			c.mu.RUnlock()
		}
	}

	tailID, headID = c.internEndpoints(tail, head)

	c.mu.Lock()
	defer c.mu.Unlock()

	heads, ok := c.tf[tailID]
	if !ok {
		heads = make(map[vertexID]*weight)
		c.tf[tailID] = heads
	}
	edge, existed := heads[headID]
	if !existed {
		edge = newWeight()
		heads[headID] = edge
		c.noteIncomingEdgeLocked(headID)
		c.edgeCount++
		created = true
	} else if c.dict != nil {
		c.dict.release(tailID)
		c.dict.release(headID)
	}
	return created, tailID, headID, edge.replace(w, expiration)
}

// addExistingContribByIDAt appends to the weight of an already-present
// (tailID, headID) edge identified by pre-resolved ids, without interning,
// creating buckets, or touching the dict. It returns ok=false when the
// bucket is absent (the caller must then fall back to the slow path),
// applied to report whether the contribution changed the weight (mirrors
// addWithExpirationContribAt's dedup result), and effective as the post-apply
// live weight sum (#897; see weight.addWithExpirationContribAt).
//
// The caller MUST have pinned both ids (see dictionary.pinBoth) for the
// duration of this call: addExistingContribByID does NOT hold GraphCache.mu,
// so the pin is what prevents a concurrent DeleteEdge + vertex flush from
// freeing and recycling an endpoint id mid-append. The edgeCache read lock
// covers both bucket lookup and append, so deleting a targeted contribution
// cannot discard an unrelated concurrent Add.
func (c *edgeCache[S]) addExistingContribByIDAt(tailID, headID vertexID, w float32, expiration time.Time, contribID ContribID, now time.Time) (applied bool, effective float32, ok bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.weightReaders.Load() != 0 {
		return false, 0, false
	}
	heads, hok := c.tf[tailID]
	if !hok {
		return false, 0, false
	}
	edge, eok := heads[headID]
	if !eok {
		return false, 0, false
	}
	applied, effective = edge.addWithExpirationContribAt(w, expiration, contribID, now)
	return applied, effective, true
}

// addExistingContribByKeysAt keeps durable dictionary references structural
// while excluding concurrent bucket removal and respecting weight readers.
func (c *edgeCache[S]) addExistingContribByKeysAt(tail, head S, w float32, expiration time.Time, contribID ContribID, now time.Time) (applied bool, effective float32, ok bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.weightReaders.Load() != 0 {
		return false, 0, false
	}
	edge := c.bucketByKeysLocked(tail, head)
	if edge == nil {
		return false, 0, false
	}
	applied, effective = edge.addWithExpirationContribHLCAt(w, expiration, contribID, hlc.Timestamp{}, now, c.edgeReader(tail, head).load)
	return applied, effective, true
}

// putWithExpirationHLC is the LWW-aware sibling of addWithExpiration used
// by the replication apply path (#182) for replicated Put-style writes.
// A fresh bucket becomes visible after its reset is accepted. A rejected
// reset leaves both the bucket and its endpoint references untouched.
func (c *edgeCache[S]) putWithExpirationHLC(tail, head S, w float32, expiration time.Time, ts hlc.Timestamp) (created bool, tailID, headID vertexID, applied bool) {
	return c.putWithExpirationHLCMode(tail, head, w, expiration, ts, false, time.Now())
}

func (c *edgeCache[S]) putWithExpirationHLCMode(tail, head S, w float32, expiration time.Time, ts hlc.Timestamp, derivedAggregate bool, now time.Time) (created bool, tailID, headID vertexID, applied bool) {
	if c.dict != nil {
		if tID, hID, okT, okH := c.dict.lookupBoth(tail, head); okT && okH {
			c.mu.RLock()
			if heads, ok := c.tf[tID]; ok {
				if edge, ok := heads[hID]; ok {
					c.mu.RUnlock()
					applied = edge.putWithExpirationHLCMode(w, expiration, ts, derivedAggregate, now, c.edgeReader(tail, head).load)
					return false, tID, hID, applied
				}
			}
			c.mu.RUnlock()
		}
	}

	tailID, headID = c.internEndpoints(tail, head)

	c.mu.Lock()
	defer c.mu.Unlock()

	heads := c.tf[tailID]
	if edge := heads[headID]; edge != nil {
		if c.dict != nil {
			c.dict.release(tailID)
			c.dict.release(headID)
		}
		return false, tailID, headID, edge.putWithExpirationHLCMode(w, expiration, ts, derivedAggregate, now, c.edgeReader(tail, head).load)
	}
	edge := newWeight()
	if !edge.putWithExpirationHLCMode(w, expiration, ts, derivedAggregate, now, nil) {
		if c.dict != nil {
			c.dict.release(tailID)
			c.dict.release(headID)
		}
		return false, tailID, headID, false
	}
	if heads == nil {
		heads = make(map[vertexID]*weight)
		c.tf[tailID] = heads
	}
	heads[headID] = edge
	c.noteIncomingEdgeLocked(headID)
	c.edgeCount++
	return true, tailID, headID, true
}

// lastPutHLC returns the LWW floor for an existing edge bucket. A present
// bucket whose floor is the zero timestamp still returns ok=true; callers must
// distinguish physical presence from whether any replicated Put has occurred.
func (c *edgeCache[S]) lastPutHLC(tail, head S) (hlc.Timestamp, bool) {
	tailID, headID, ok := c.lookupIDs(tail, head)
	if !ok {
		return hlc.Timestamp{}, false
	}
	c.mu.RLock()
	heads, ok := c.tf[tailID]
	if !ok {
		c.mu.RUnlock()
		return hlc.Timestamp{}, false
	}
	edge, ok := heads[headID]
	c.mu.RUnlock()
	if !ok {
		return hlc.Timestamp{}, false
	}
	return edge.lastPutTimestamp(), true
}

func (c *edgeCache[S]) addWithTTL(tail, head S, w float32, ttl time.Duration) {
	c.addWithExpiration(tail, head, w, time.Now().Add(ttl))
}

func (c *edgeCache[S]) add(tail, head S, w float32) {
	c.addWithTTL(tail, head, w, c.defaultTTL)
}

// delete removes the Edge and returns its bucket and resolved IDs for
// secondary indexes and causal accounting. Removal releases the endpoint references.
func (c *edgeCache[S]) delete(tail, head S) (removed *weight, tailID, headID vertexID) {
	tID, hID, ok := c.lookupIDs(tail, head)
	if !ok {
		return nil, 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deleteLocked(tID, hID), tID, hID
}

// deleteLocked performs the same work as delete but assumes the caller already
// holds c.mu in write mode AND has already resolved the endpoints to ids.
// On a successful removal it releases one dict reference per endpoint.
func (c *edgeCache[S]) deleteLocked(tailID, headID vertexID) *weight {
	heads := c.tf[tailID]
	removed := heads[headID]
	if removed == nil {
		return nil
	}

	delete(heads, headID)
	if c.df != nil {
		c.df[headID]--
		if c.df[headID] <= 0 {
			delete(c.df, headID)
		}
	}
	c.edgeCount--
	if len(heads) == 0 {
		delete(c.tf, tailID)
	}
	if c.dict != nil {
		c.dict.release(tailID)
		c.dict.release(headID)
	}
	return removed
}

func (c *edgeCache[S]) flush() int {
	zero, _, _ := c.flushFunc(nil, nil)
	return zero
}

// flushFunc is the fused single-walk sweep used by GraphCache GC. In one
// pass it removes zero-weight edges (counted in `zero`) and edges for which
// the supplied keep predicate returns false (counted in `dangling`). A nil
// keep skips the second check and behaves like flush.
//
// onDelete, if non-nil, fires once per successful removal with the
// (tailID, headID) of the edge just deleted. It runs while c.mu is held
// write-locked alongside the keep predicate, so it must not take c.mu
// itself. It exists so callers can maintain side indexes (e.g. the
// per-tail head radix) under the same critical section as the underlying
// delete, preserving the atomicity contract observed by ScanEdgesByPrefix.
//
// Caller is responsible for any cross-structure consistency: the predicate
// runs while c.mu is held write-locked, so it must not take c.mu itself.
// The typical caller (GraphCache.Watch) wraps the call in the surrounding
// GraphCache.mu.Lock() so the predicate can read sibling state (e.g. the
// vertex cache) without further locking.
func (c *edgeCache[S]) flushFunc(keep func(tail, head vertexID) bool, onDelete func(tail, head vertexID, w *weight)) (zero, dangling int, stats GCSweepStats) {
	return c.flushFuncAt(keep, onDelete, time.Now())
}

func (c *edgeCache[S]) flushFuncAt(keep func(tail, head vertexID) bool, onDelete func(tail, head vertexID, w *weight), now time.Time) (zero, dangling int, stats GCSweepStats) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for tailID, heads := range c.tf {
		stats.ScannedTails++
		z, d := c.sweepHeadsLocked(tailID, heads, keep, onDelete, &stats, now)
		zero += z
		dangling += d
	}
	return
}

// tailIDs snapshots the current set of tail vertexIDs present in tf. It is the
// plan source for the incremental GC sweep (#744): GraphCache walks the
// returned IDs in bounded batches across ticks. Stale IDs (tails deleted before
// they are visited) are tolerated by flushTails, and tails created after the
// snapshot are swept in the next cycle.
func (c *edgeCache[S]) tailIDs() []vertexID {
	c.mu.RLock()
	defer c.mu.RUnlock()
	ids := make([]vertexID, 0, len(c.tf))
	for tailID := range c.tf {
		ids = append(ids, tailID)
	}
	return ids
}

// flushTails is the bounded counterpart to flushFunc (#744): it applies the
// same zero-weight + keep-predicate sweep, but only to the supplied tail
// buckets. Tails absent from tf (deleted since the plan was built) are skipped.
// Counts and onDelete semantics match flushFunc exactly.
func (c *edgeCache[S]) flushTails(tailIDs []vertexID, keep func(tail, head vertexID) bool, onDelete func(tail, head vertexID, w *weight), now time.Time) (zero, dangling int, stats GCSweepStats) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, tailID := range tailIDs {
		heads, ok := c.tf[tailID]
		if !ok {
			continue
		}
		stats.ScannedTails++
		z, d := c.sweepHeadsLocked(tailID, heads, keep, onDelete, &stats, now)
		zero += z
		dangling += d
	}
	return
}

// sweepHeadsLocked removes zero-weight edges (counted in `zero`) and edges for
// which keep returns false (counted in `dangling`) from one tail's head bucket.
// onDelete, if non-nil, fires once per removal before the underlying delete.
// Caller must hold c.mu write-locked. Shared by flushFunc (full walk) and
// flushTails (bounded incremental walk).
func (c *edgeCache[S]) sweepHeadsLocked(tailID vertexID, heads map[vertexID]*weight, keep func(tail, head vertexID) bool, onDelete func(tail, head vertexID, w *weight), stats *GCSweepStats, now time.Time) (zero, dangling int) {
	stats.ScannedEdges += len(heads)
	var tail S
	var boundTail bool
	if c.readerBinding.Load() != nil {
		tail, boundTail = c.resolveID(tailID)
	}
	for headID, w := range heads {
		var load weightReaderLoader
		if boundTail {
			// The Edge map lock keeps these IDs live. Capture the key before
			// the weight acquires its lock or opens a durable read view.
			if head, found := c.resolveID(headID); found {
				load = c.edgeReader(tail, head).load
			}
		}
		isZero, pruned := w.isZeroAndPrunedAt(now, load)
		stats.ExpiredContributions += pruned
		switch {
		case isZero:
			if onDelete != nil {
				onDelete(tailID, headID, w)
			}
			if c.deleteLocked(tailID, headID) != nil {
				zero++
			}
		case keep != nil && !keep(tailID, headID):
			if onDelete != nil {
				onDelete(tailID, headID, w)
			}
			if c.deleteLocked(tailID, headID) != nil {
				dangling++
			}
		default:
			stats.CompactedContributionsInLiveBuckets += pruned
			if pruned > 0 && c.onPruned != nil {
				c.onPruned(tailID, headID)
			}
		}
	}
	return
}

// count returns the current number of (tail, head) edges held in tf.
// It acquires only an RLock so it is safe to call from metric collectors.
func (c *edgeCache[S]) count() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.edgeCount
}
