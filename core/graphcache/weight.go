package graphcache

import (
	"bytes"
	"slices"
	"sort"
	"sync"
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
