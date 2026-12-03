package graphcache

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphcache/internal/radix"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
)

// neighborParallelThreshold is the minimum frontier size that triggers
// goroutine fan-out in neighborContext. Smaller frontiers are processed
// sequentially since goroutine startup + mu.Lock round-trips dominate
// the actual sort work for typical degrees.
const neighborParallelThreshold = 8

type GraphCache[S comparable, T any] struct {
	mu      sync.RWMutex
	storage *storageResidency[S, T]
	// systemMetadata is an opt-in reserved, nonexpiring image owned by this
	// cache. It has independent admission and locking; ordinary graph paths,
	// indexes, snapshots and GC never visit it.
	systemMetadata *SystemMetadata
	// publicationGate is opt-in for staged mutations. The aggregate lock
	// already covers scans, GC, snapshots, and ordinary writes; point reads
	// and the existing-edge Add fast path bypass it and use this gate instead.
	// It is assigned only during construction and never changes afterward.
	publicationGate *sync.RWMutex
	defaultTTL      time.Duration
	vertices        *cache.Cache[S, T]
	edges           *edgeCache[S]
	// applicationClock is sampled only while the final aggregate write lock is
	// held by outcome-bearing Put batches. Nil selects time.Now. Tests replace
	// it to pin expiry-boundary behavior without sleeping.
	applicationClock func() time.Time
	// Edge buckets use uint32 IDs and own one dictionary reference per
	// endpoint. Standalone graph state also retains a reference per Vertex
	// slot. Storage-bound restoration starts with edge-owned IDs only.
	dict *dictionary[S]

	// GC observability hooks. Both are optional; the cache stays metrics-free
	// by default. The server wires Prometheus collectors via SetGCHooks so
	// reporting lives outside core.
	//
	// onExpire is invoked once per Watch tick per kind ("vertex" | "edge" |
	// "dangling_edge") with the number of entries the tick removed.
	// onGCDuration is invoked once per Watch tick with the wall-clock time
	// spent inside the tick.
	hookMu       sync.RWMutex
	onExpire     func(kind string, n int)
	onGCDuration func(d time.Duration)
	gcLastSweep  GCSweepStats

	// prefixIndex is an optional secondary index keyed by the string
	// projection of S (see EnablePrefixIndex). When non-nil it is kept in
	// sync with the vertex cache under c.mu so prefix scans return a
	// view consistent with point reads. When nil the put / evict paths
	// pay no extra cost beyond a single nil check.
	prefixIndex        *radix.Tree
	storagePrefixOrder bool
	prefixKeys         *stringKeys[S]

	// headByTail is the per-tail head-side prefix index that backs the
	// head dimension of ScanEdgesByPrefix (Issue #167). It is allocated
	// alongside prefixIndex by EnablePrefixIndex and maintained in
	// lockstep with edge mutations under c.mu.Lock — every AddEdge /
	// PutEdge / DeleteEdge code path (single and batch) that touches the
	// edge map also touches the matching headIndex entry, so the two
	// structures never disagree from a reader's perspective.
	//
	// Set to nil by disableHeadIndexForTesting to force ScanEdgesByPrefix
	// onto the v1 materialise-and-sort fallback for regression tests and
	// before/after benchmarks. Production code never disables it.
	headByTail map[vertexID]*headIndex

	// searchIndex is an optional secondary inverted index (see
	// EnableSearchIndex) that ranks live vertices by how well their projected
	// key and value fields match a query (BM25). Like prefixIndex it is opt-in
	// and maintained under c.mu, but it differs in one way: it is refreshed
	// on EVERY put, not just the first insert, because a vertex's value —
	// and therefore its postings — changes on overwrite. Graph mutations
	// remove postings with their vertex slots. The index also enforces TTL
	// at query time, independently of physical collection.
	// The pointer currently stays fixed after EnableSearchIndex. Batch/HLC
	// document preparation captures its identity under mu and revalidates it
	// at commit, so a future pointer-swap writer cannot publish stale analysis.
	searchIndex   *search.InvertedIndex[S, search.Document]
	searchExtract func(S, T) search.Document
	// searchCommitMu makes a prepared vertex batch visible to Search as one
	// transition across both the vertex store and inverted index. Searches
	// overlap mu.RLock with this RLock when capturing searchIndex, then keep
	// this RLock through the query. Writers acquire mu before this barrier.
	// Batch analysis is complete before the writer takes Lock.
	searchCommitMu sync.RWMutex

	// vertexHLC tracks the last HLC accepted by PutVertexWithExpirationHLC
	// (the LWW replication apply path; #182). It is only populated when
	// a replicated write touches a vertex; the local non-replicated path
	// never reads or writes this map, so the steady-state cost is one
	// nil check per Put. The map is bounded by the set of currently live
	// replicated vertices — stale entries are swept inside flush() under
	// c.mu via sweepStaleVertexHLCLocked, which reconciles the map
	// against the vertex cache after every GC tick (issue #700).
	vertexHLC map[S]hlc.Timestamp

	// vertexHLCHighWater records the largest len(vertexHLC) ever observed at
	// the start of a sweep (sweepStaleVertexHLCLocked) — i.e. the per-GC-cycle
	// peak before stale watermarks are drained. It is monotonic non-decreasing
	// for the life of the cache and is the authoritative churn-peak signal for
	// the born-expired LWW load behind the ttl_churn release-bench leak gate
	// (#700/#719/#727). It used to also size the map's retained heap (Go never
	// shrinks a map after delete), but the sweep now reallocates vertexHLC after
	// a large drain (see vertexHLCShrinkFloor), so this is a historical peak for
	// observability, not a live heap-size proxy. Guarded by c.mu like vertexHLC.
	vertexHLCHighWater int

	// Tombstones are the per-key deletion records
	// produced by Delete*HLC (#183). They live outside the live cache so
	// reads never accidentally surface a deleted key, and they fence
	// late replication Add*/Put* with strictly-older HLC from
	// resurrecting freshly-deleted data. Tombstones are reaped on the
	// regular GC tick (sweepExpiredTombstonesLocked); steady-state cost
	// for non-replicated workloads is one nil check per write.
	vertexTombstones             map[S]tombstoneEntry // RAM and materialized images.
	vertexDeadlinesOwnMembership bool                 // Durable D4 membership comes from the deadline index.
	vertexTombstoneEdits         map[S]tombstoneEntry // Missing is settled; the zero entry clears D4.
	edgeContributionTombstones   indexedCausalDeadlineHeap[EdgeContributionKey[S], hlc.Timestamp]
	// Serving owners opt in before restore and resolve each publication witness.
	restoreDurableContributionTombstones bool
	durableContributionTombstones        durableContributionTombstones
	// Once a contribution floor exists, the non-HLC Add fast path must use
	// the aggregate lock to consult it before appending to a live bucket.
	contributionTombstonesPresent  atomic.Bool
	vertexTombstoneDeadlines       indexedCausalDeadlineHeap[S, struct{}]
	durableVertexTombstones        durableVertexTombstoneStats
	edgeTombstoneDeadlines         indexedCausalDeadlineHeap[EdgeKey[S], hlc.Timestamp]
	vertexTombstoneDeadlineBytes   uint64
	edgeTombstoneDeadlineBytes     uint64
	edgeContributionTombstoneBytes uint64

	// vertexCausalBarriers / edgeCausalBarriers retain the HLC of an
	// accepted Put whose absolute expiration was already dead at the final
	// application sample. Such a Put is a delete-like LWW overwrite: it must
	// remove the previous value and continue to fence strictly-older replicas
	// even though there is deliberately no live cache entry to carry the HLC.
	//
	// Unlike delete tombstones these barriers have no wall-clock retention
	// deadline. Reaping one merely because GC removed an expired bucket would
	// let a delayed older Put resurrect data after clock rollback or snapshot
	// bootstrap. They are allocated only on the replicated/HLC path, so the
	// non-replicated hot path still pays a single nil check in its write helper.
	// Replication snapshots export them separately from the live graph.
	// Bound serving state reads settled Vertex barriers from its committed
	// cut. This full map belongs to RAM and materialized replay.
	vertexCausalBarriers  map[S]hlc.Timestamp
	vertexBarrierEdits    map[S]hlc.Timestamp // Missing is settled, zero stages a floor removal.
	vertexBarrierCount    int
	applyingVertexBarrier appliedVertexBarrier[S]
	edgeCausalBarriers    map[EdgeKey[S]]hlc.Timestamp

	// causalLimits and the usage counters implement the separate HA metadata
	// budget (#1204). One slot represents one causal identity regardless
	// of whether its current floor is carried by a live HLC watermark, an
	// accepted-expired Put barrier, or a Delete tombstone. Keeping transitions
	// in one slot prevents TTL GC and barrier→tombstone replacement from
	// bypassing the configured limit. Replication apply deliberately bypasses
	// admission but still updates these counters so operators can observe an
	// over-limit converged replica.
	causalLimits               CausalMetadataLimits
	vertexCausalIdentityCount  int
	edgeCausalIdentityCount    int
	vertexCausalUsageBytes     uint64
	edgeCausalUsageBytes       uint64
	vertexCausalHighWater      int
	edgeCausalHighWater        int
	vertexCausalBytesHighWater uint64
	edgeCausalBytesHighWater   uint64
	vertexCausalRejected       uint64
	edgeCausalRejected         uint64

	// gcEdgeBudget bounds the incremental GC edge sweep (#744). When it is
	// <= 0 (the default) flush() performs a full O(E) sweep every tick — the
	// historical behavior and the safety net. When set to a positive N via
	// SetGCEdgeBudget, flush() walks at most N tail buckets per tick, carrying
	// gcSweepPlan / gcSweepPos across ticks so every tail present when a cycle
	// began is visited exactly once before the plan is rebuilt. All three are
	// guarded by c.mu: flush mutates them under Lock; GCSweepBacklog reads them
	// under RLock.
	//
	// Deferring physical edge reclamation never surfaces dead data through
	// point reads: fully-decayed (zero-weight) edges are already hidden by the
	// edge read path regardless of sweep timing, and dangling-edge logical
	// visibility is tracked separately (see #744). The plan holds vertexIDs,
	// not edges, so a delayed sweep re-resolves liveness at sweep time — an ID
	// reused between plan build and visit is evaluated against current state.
	gcEdgeBudget int
	gcSweepPlan  []vertexID
	gcSweepPos   int
	// Generic retained-source mode for asynchronous endpoint delivery.
	retainDanglingEdgeHistory bool
}

func (c *GraphCache[S, T]) applicationTime() time.Time {
	if c.applicationClock != nil {
		return c.applicationClock()
	}
	return time.Now()
}

func NewGraphCache[S comparable, T any](defaultTTL time.Duration) *GraphCache[S, T] {
	dict := newDictionary[S]()
	return &GraphCache[S, T]{
		defaultTTL: defaultTTL,
		vertices:   cache.NewCache[S, T](defaultTTL),
		edges:      newEdgeCache[S](defaultTTL, dict),
		dict:       dict,
	}
}

// NewGraphCacheWithStaging enables the visibility gate needed by prepared
// mutations. The gate must be selected at construction, before concurrent
// access; an ordinary GraphCache cannot begin a staged transaction. A staged
// mutation holds both the aggregate lock and this gate until Commit or Abort,
// so point readers and the existing-edge Add fast path cannot see partial work.
func NewGraphCacheWithStaging[S comparable, T any](defaultTTL time.Duration) *GraphCache[S, T] {
	c := NewGraphCache[S, T](defaultTTL)
	c.publicationGate = new(sync.RWMutex)
	return c
}

// SupportsMutationStaging reports whether the cache was constructed with the
// shared visibility gate for staged transactions.
func (c *GraphCache[S, T]) SupportsMutationStaging() bool { return c.publicationGate != nil }

func newGraphCacheWithStaging[S comparable, T any](defaultTTL time.Duration) *GraphCache[S, T] {
	return NewGraphCacheWithStaging[S, T](defaultTTL)
}

// stringKeys converts between a string-like key type and its original bytes.
// EnablePrefixIndex installs both conversions together.
type stringKeys[S comparable] struct {
	encode func(S) string
	decode func(string) S
}

// EnablePrefixIndex enables bytewise prefix operations on a string or named
// string key. Each indexed key and page cursor uses its original bytes, so
// distinct identities remain distinct through scan, count and delete.
// Call before storing the first vertex.
func EnablePrefixIndex[S ~string, T any](c *GraphCache[S, T]) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.prefixKeys != nil {
		return // idempotent: re-enabling with the same intent is fine
	}
	if c.vertices.Count() != 0 {
		panic("graph: EnablePrefixIndex must be called before any vertex is stored")
	}
	c.prefixKeys = &stringKeys[S]{
		encode: func(key S) string { return string(key) },
		decode: func(key string) S { return S(key) },
	}
	c.prefixIndex = radix.New()
	c.headByTail = make(map[vertexID]*headIndex)
}

// putVertexLocked inserts (or refreshes) a vertex entry with its search
// document analyzed inline (under c.mu). It backs the replicated apply path
// (PutVertexWithExpirationHLC) and the inline-analysis fallback for single
// local writes. Prepared batch writers bypass it after applying their compact
// mutations once through IndexManyPrepared. Caller must hold c.mu.
func (c *GraphCache[S, T]) putVertexLocked(key S, value T, expiration time.Time) {
	c.upsertVertexLocked(key, value, expiration)
}

// upsertVertexLocked stores/refreshes the vertex and updates its secondary
// indexes in a single inner-cache lock cycle. physicallyExisted (true when a
// slot for key was present even if already expired) drives the once-per-slot
// prefix insertion and any standalone Vertex dictionary reference. The
// singular path analyzes the document inline;
// prepared batch paths call upsertVertexStorageLocked directly after their one
// IndexManyPrepared mutation. Caller must hold c.mu (#739, #1051).
func (c *GraphCache[S, T]) upsertVertexLocked(key S, value T, expiration time.Time) {
	c.upsertVertexStorageLocked(key, value, expiration)
	if c.searchIndex != nil {
		if err := c.searchIndex.IndexWithExpiration(key, c.searchExtract(key, value), expiration); err != nil {
			c.searchIndex.MarkIncomplete()
		}
	}
}

func (c *GraphCache[S, T]) upsertVertexStorageLocked(key S, value T, expiration time.Time) {
	physicallyExisted := c.vertices.UpsertWithExpiration(key, value, expiration)
	if !physicallyExisted {
		if c.storage != nil {
			c.storage.vertexCount++
		}
		if c.hasVertexDictionaryRefs() {
			c.dict.intern(key)
		}
		c.insertVertexPrefixLocked(key)
	}
}

func (c *GraphCache[S, T]) hasVertexDictionaryRefs() bool {
	return c.dict != nil && !c.dict.edgeOnly
}

// putLocalVertexLocked is the client-write entry that backs
// PutVertexWithExpiration and the PutVerticesWithExpiration batch. It treats a
// dead-on-arrival write — one whose expiration is already in the past — as an
// expiry of the key rather than an insert. Storing an already-expired vertex
// has no observable effect (GetVertex hides expired entries via
// cache.IsLiveAt) and would only occupy a cache slot plus prefix- and
// search-index postings until the next GC sweep, inflating the map high-water
// under a churn of short-lived writes (#698). A born-expired write therefore
// deletes any existing entry for the key and stores nothing.
//
// The replicated singular path (PutVertexWithExpirationHLC) has its own
// causality wrapper. The plural HLC outcome path uses
// putLocalVertexLockedAtMode with its final application sample, then records
// the accepted HLC watermark even for a delete-like expired overwrite. Caller
// must hold c.mu.
func (c *GraphCache[S, T]) putLocalVertexLocked(key S, value T, expiration time.Time) bool {
	return c.putLocalVertexLockedAt(key, value, expiration, time.Now())
}

// putLocalVertexLockedAt is putLocalVertexLocked with the liveness clock
// supplied by the caller. Caller must hold c.mu.
//
// It returns stored=false when the write was discarded because its expiration
// was already past (dead on arrival), and true when the value was upserted.
// The if-absent write paths use this to count only writes that actually landed
// so a born-expired item is reported as neither written nor skipped (#918);
// unconditional callers may ignore the return.
func (c *GraphCache[S, T]) putLocalVertexLockedAt(key S, value T, expiration, now time.Time) (stored bool) {
	return c.putLocalVertexLockedAtMode(key, value, expiration, now, true)
}

func (c *GraphCache[S, T]) putLocalVertexLockedAtMode(key S, value T, expiration, now time.Time, updateSearch bool) (stored bool) {
	if !cache.IsLiveAt(expiration, now) {
		if updateSearch {
			c.deleteVertexLocked(key)
		} else {
			c.deleteVertexStoragePreindexedLocked(key)
		}
		return false
	}
	if updateSearch {
		c.upsertVertexLocked(key, value, expiration)
	} else {
		c.upsertVertexStorageLocked(key, value, expiration)
	}
	return true
}

// ensureVertexLocked auto-creates an endpoint vertex (used by edge writes)
// without overwriting an existing value.
func (c *GraphCache[S, T]) ensureVertexLocked(key S, expiration, now time.Time, coldClock hlc.Timestamp) bool {
	if c.vertices.HasAt(key, now) {
		return false
	}
	// New readers need mu to pin Search. Wait for earlier captures before
	// publishing the first implicit vertex of this edge mutation.
	if c.searchIndex != nil {
		c.searchCommitMu.Lock()
		defer c.searchCommitMu.Unlock()
	}
	c.retainColdVertexClockLocked(key, coldClock)
	var value T
	c.upsertVertexLocked(key, value, expiration)
	return true
}

// GetVertex returns the live value stored for key. The inner cache protects
// resident point reads with its own RWMutex and hides expired entries.
// This keeps hot reads from serializing behind unrelated writes, long scans, and GC
// (#740). A read may race a concurrent Put/Delete on the same key and observe
// either the pre- or post-write state, which is the existing point-read
// contract.
func (c *GraphCache[S, T]) GetVertex(key S) (T, bool) {
	value, found, _ := c.getVertex(key)
	return value, found
}

func (c *GraphCache[S, T]) getVertex(key S) (T, bool, error) {
	if c.publicationGate == nil {
		return c.vertices.GetAtChecked(key, time.Now())
	}
	c.publicationGate.RLock()
	if c.storage == nil || !c.storage.omitsPermanentIsolatedVertices {
		defer c.publicationGate.RUnlock()
		return c.vertices.GetAtChecked(key, time.Now())
	}
	// The sparse reader takes mu before a durable pin, like the batch
	// reader. A staged publisher may already hold mu in this interval.
	c.publicationGate.RUnlock()
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.storage == nil {
		return c.vertices.GetAtChecked(key, time.Now())
	}
	var value T
	var found bool
	err := c.visitStoredVerticesLocked(context.Background(), []S{key}, time.Now(), func(_ S, v T, ok bool) {
		value, found = v, ok
	})
	return value, found, err
}

// GetWeight returns the same live weight and visibility as GetEdgeDetail.
func (c *GraphCache[S, T]) GetWeight(tail, head S) (float32, bool) {
	weight, _, found := c.GetEdgeDetail(tail, head)
	return weight, found
}

// GetEdgeDetail returns the sum of live sources and the deadline at which all
// will have expired. A live permanent source gives a zero deadline. Individual
// contributions can expire and change the weight before the reported deadline.
//
// The endpoint membership and the contribution fold use one TTL instant.
// The resident point path does not take GraphCache.mu. An omitted endpoint
// uses the same checked cut as GetEdgeDetails.
func (c *GraphCache[S, T]) GetEdgeDetail(tail, head S) (float32, time.Time, bool) {
	if c.publicationGate != nil {
		c.publicationGate.RLock()
	}
	if c.edges.readerBinding.Load() != nil && (c.usesSettledUnprojectedEdgeHeadersLocked() || c.hasMissingEdgeEndpoint(tail, head)) {
		if c.publicationGate != nil {
			// A staged writer may already hold mu while waiting for the gate.
			c.publicationGate.RUnlock()
		}
		detail := c.GetEdgeDetails([]EdgeKey[S]{{Tail: tail, Head: head}})[0]
		return detail.Weight, detail.Expiration, detail.Found
	}
	if c.publicationGate != nil {
		defer c.publicationGate.RUnlock()
	}
	now := time.Now()
	w, exp, ok := c.edges.getDetailAt(tail, head, now)
	if !ok || !c.vertices.HasAt(tail, now) || !c.vertices.HasAt(head, now) {
		return 0, time.Time{}, false
	}
	return w, exp, true
}

func (c *GraphCache[S, T]) hasMissingEdgeEndpoint(tail, head S) bool {
	_, _, tailPresent, _ := c.vertices.PeekResident(tail)
	_, _, headPresent, _ := c.vertices.PeekResident(head)
	return !tailPresent || !headPresent
}

func (c *GraphCache[S, T]) PutVertexWithExpiration(key S, value T, expiration time.Time) error {
	return c.PutVerticesWithExpirationChecked([]VertexItem[S, T]{{Key: key, Value: value, Expiration: expiration}})
}

// PutVertexWithExpirationIfAbsent writes the vertex only when no live vertex
// exists at key (SET NX, #896). It returns true when the write was applied and
// false when it was skipped — either because an existing live vertex blocked it
// (the stored value and expiration are left untouched) or because the vertex was
// born expired and discarded (#918). Liveness follows the live-visibility rule
// (#750): an expired-but-uncollected vertex does not block the write. The
// existence check and the store happen under the same write lock, so two racing
// if-absent writers cannot both observe "absent" and both write.
func (c *GraphCache[S, T]) PutVertexWithExpirationIfAbsent(key S, value T, expiration time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.searchIndex != nil {
		c.searchCommitMu.Lock()
		defer c.searchCommitMu.Unlock()
	}

	if c.vertices.Has(key) {
		return false
	}
	clocks, err := c.coldVertexClocksLocked([]S{key}, nil)
	if err != nil {
		return false
	}
	c.retainColdVertexClocksLocked(clocks)
	return c.putLocalVertexLocked(key, value, expiration)
}

func (c *GraphCache[S, T]) PutVertexWithTTL(key S, value T, ttl time.Duration) error {
	return c.PutVertexWithExpiration(key, value, time.Now().Add(ttl))
}

func (c *GraphCache[S, T]) PutVertex(key S, value T) error {
	return c.PutVertexWithTTL(key, value, c.defaultTTL)
}

func (c *GraphCache[S, T]) AddEdgeWithExpiration(tail, head S, w float32, expiration time.Time) {
	c.AddEdgeWithExpirationContrib(tail, head, w, expiration, ContribID{})
}

func (c *GraphCache[S, T]) AddEdgeWithTTL(tail, head S, w float32, ttl time.Duration) {
	c.AddEdgeWithExpiration(tail, head, w, time.Now().Add(ttl))
}

func (c *GraphCache[S, T]) AddEdge(tail, head S, w float32) {
	c.AddEdgeWithTTL(tail, head, w, c.defaultTTL)
}

// PutEdgeWithExpiration atomically replaces the (tail, head) edge weight.
// AddEdgeWithExpiration is additive (Add semantics) so a naive
// "DeleteEdge + AddEdgeWithExpiration" sequence performed by callers
// exposes a window in which concurrent GetEdge readers observe a spurious
// NotFound. PutEdgeWithExpiration takes the write lock once and performs
// the delete + add under the same lock, restoring atomicity for the
// idempotent Put semantics.
func (c *GraphCache[S, T]) PutEdgeWithExpiration(tail, head S, w float32, expiration time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.putEdgeLockedAt(tail, head, w, expiration, c.applicationTime())
}

// AddEdgeWithExpirationContrib is the dedup-aware additive write used by
// the replication apply path (#182). A non-zero contribID makes the call
// idempotent: re-applying the same mutation (e.g. on peer reconnect or
// duplicate stream delivery) leaves the stored weight unchanged. A zero
// contribID falls through to ordinary additive semantics, which is the
// local non-replicated path. Returns applied=true when the contribution
// was recorded; false means dedup suppressed an already-stored
// contribution with the same ID.
func (c *GraphCache[S, T]) AddEdgeWithExpirationContrib(tail, head S, w float32, expiration time.Time, contribID ContribID) bool {
	now := time.Now()
	if applied, _, ok := c.tryAddExistingEdgeContrib(tail, head, w, expiration, contribID, now); ok {
		return applied
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	applied, _ := c.addEdgeContribLocked(tail, head, w, expiration, contribID, now)
	return applied
}

// DeleteVertex removes the vertex (by key) and returns whether it was present.
func (c *GraphCache[S, T]) DeleteVertex(key S) bool {
	return c.DeleteVertices([]S{key}) != 0
}

// DeleteEdge removes the (tail, head) edge and returns whether it was present.
func (c *GraphCache[S, T]) DeleteEdge(tail, head S) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	deleted := c.deleteEdgeLocked(tail, head)
	c.clearEdgeCausalBarrierLocked(tail, head)
	return deleted
}

// lockGraphRead pins topology, endpoints and weights for a compound RAM read.
func (c *GraphCache[S, T]) lockGraphRead() {
	c.mu.RLock()
	c.edges.pinWeights()
}

func (c *GraphCache[S, T]) unlockGraphRead() {
	c.edges.unpinWeights()
	c.mu.RUnlock()
}
