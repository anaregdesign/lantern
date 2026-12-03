package graphcache

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
)

// VertexItem is a single (key, value, expiration) tuple supplied to
// PutVerticesWithExpiration.
type VertexItem[S comparable, T any] struct {
	Key        S
	Value      T
	Expiration time.Time
	// CausalBarrier marks an authoritative accepted-expired replication
	// entry. Only HLC batch paths interpret it. It prevents a receiver whose
	// wall clock is behind the origin from reclassifying the entry as live,
	// while preserving duplicate-key request order inside one atomic batch.
	CausalBarrier bool
}

// EdgeItem is a single (tail, head, weight, expiration) tuple supplied to
// AddEdgesWithExpiration / PutEdgesWithExpiration.
type EdgeItem[S comparable] struct {
	Tail       S
	Head       S
	Weight     float32
	Expiration time.Time
	// DerivedAggregate marks a folded graph-only backup value whose source
	// contributions are no longer available. Only trusted restore and
	// graph-only Snapshot replay may set it; ordinary Put/Add sources may not.
	DerivedAggregate bool
	// ContribID is an optional dedup key for additive AddEdges* writes.
	// A non-zero id makes the contribution idempotent: re-applying an item
	// with the same id leaves the stored weight unchanged (see
	// AddEdgesWithExpirationContrib). The zero value disables dedup and keeps
	// the legacy additive semantics. PutEdgesWithExpiration ignores this
	// field — Put is already idempotent.
	ContribID ContribID
	// CausalBarrier is the edge sibling of VertexItem.CausalBarrier. It is
	// consumed only by the HLC Put batch path and never creates a bucket or
	// endpoint vertices.
	CausalBarrier bool
	// NoEndpointCreation freezes an Edge-only effect, including on replay.
	// It never inserts, revives or extends an endpoint.
	NoEndpointCreation bool
}

func vertexItemLiveAt[S comparable, T any](item VertexItem[S, T], now time.Time) bool {
	return !item.CausalBarrier && cache.IsLiveAt(item.Expiration, now)
}

func edgeItemLiveAt[S comparable](item EdgeItem[S], now time.Time) bool {
	return !item.CausalBarrier && cache.IsLiveAt(item.Expiration, now)
}

// EdgeKey identifies a directed edge for batch deletion via DeleteEdges.
type EdgeKey[S comparable] = graph.EdgeKey[S]

// EdgeContributionKey names one Add row rather than the entire edge. ContribID
// must be nonzero; it is the Add identity, not a deletion operation ID.
type EdgeContributionKey[S comparable] struct {
	Tail      S
	Head      S
	ContribID ContribID
}

// PutOutcome is the storage-authoritative result for one Put item. It is
// deliberately independent of protobuf so core remains a leaf module.
type PutOutcome uint8

const (
	// PutOutcomeAppliedAndLive means the item was accepted and live at the cache's
	// sampled application time.
	PutOutcomeAppliedAndLive PutOutcome = iota + 1
	// PutOutcomeExpired means the item was accepted as a delete-like overwrite
	// but its absolute expiration was not live at application time.
	PutOutcomeExpired
	// PutOutcomeConditionNotMet means if-absent observed an existing live item.
	PutOutcomeConditionNotMet
	// PutOutcomeSuperseded means a newer causal write or tombstone rejected the
	// item and the previous state was preserved.
	PutOutcomeSuperseded
)

// PutVerticesWithExpiration writes every supplied vertex under a single
// write lock. Concurrent readers observe either the pre-batch or the
// post-batch state — never an intermediate snapshot where some keys are
// present and others are not.
//
// Search-document projection, tokenization, sorting, and term aggregation run
// BEFORE the lock is taken (see prepareSearchDocsBounded), so expensive
// per-vertex work never serializes other writers behind the aggregate graph
// lock. The accepted compact mutations are applied through one index write-lock
// acquisition. SearchVertices holds the shared side of searchCommitMu, so it
// observes the complete pre-batch or post-batch state, never a midpoint. A
// search-analysis limit error rejects the complete batch before either
// structure changes (#739, #1051).
func (c *GraphCache[S, T]) PutVerticesWithExpiration(items []VertexItem[S, T]) error {
	return c.PutVerticesWithExpirationChecked(items)
}

// PutVerticesWithExpirationIfAbsent writes each vertex only when no live vertex
// exists at its key (SET NX semantics, #896). It returns the number of vertices
// actually stored live and, in request order, the keys skipped because a live
// vertex already existed. A vertex expired at application time is accepted as
// a delete-like outcome but counted as neither stored nor skipped. Liveness
// follows the live-visibility rule (#750): an expired-but-uncollected vertex
// does not block its write. The whole batch commits under a single write lock,
// so the existence check and store are atomic per key; within one batch a key's
// first live accepted write makes it live, so a later duplicate is skipped.
func (c *GraphCache[S, T]) PutVerticesWithExpirationIfAbsent(items []VertexItem[S, T]) (written int, skipped []S) {
	written, skipped, _ = c.PutVerticesWithExpirationIfAbsentChecked(items)
	return written, skipped
}

// searchPreparation holds index-aligned compact documents across optimistic
// planning retries. A ready entry has actually been analyzed (successfully or
// with an error). An item observed expired remains not-ready: a final
// application clock may move backwards and make it live, in which case the
// retry must prepare its real document before storage can commit.
type searchPreparation[S comparable, T any] struct {
	index     *search.InvertedIndex[S, search.Document]
	extract   func(S, T) search.Document
	documents []search.PreparedDocument
	errs      []error
	ready     []bool
}

func (c *GraphCache[S, T]) newSearchPreparation(n int) *searchPreparation[S, T] {
	c.mu.RLock()
	index, extract := c.searchIndex, c.searchExtract
	c.mu.RUnlock()
	if index == nil {
		return nil
	}
	return &searchPreparation[S, T]{
		index:     index,
		extract:   extract,
		documents: make([]search.PreparedDocument, n),
		errs:      make([]error, n),
		ready:     make([]bool, n),
	}
}

// The caller holds c.mu. A future search-index pointer replacement may happen
// while analysis runs outside that lock; prepared documents belong to the
// captured index and cannot be applied to its replacement.
func (c *GraphCache[S, T]) searchPreparationCurrentLocked(preparation *searchPreparation[S, T]) bool {
	if preparation == nil {
		return c.searchIndex == nil
	}
	return preparation.index == c.searchIndex
}

// prepareSearchDocsBounded performs the expensive projection, tokenization,
// sorting, and aggregation for selected live items outside c.mu. An item that
// is expired at this optimistic sample is deliberately left not-ready. The
// final-lock revalidation can then detect a clock rollback and analyze it
// before allowing a live storage mutation (#1178).
func (c *GraphCache[S, T]) prepareSearchDocsBounded(items []VertexItem[S, T], indexes []int, now time.Time, preparation *searchPreparation[S, T]) {
	if preparation == nil {
		return
	}
	for _, i := range indexes {
		if preparation.ready[i] {
			continue
		}
		if !vertexItemLiveAt(items[i], now) {
			continue
		}
		preparation.ready[i] = true
		preparation.documents[i], _, preparation.errs[i] = preparation.index.Prepare(preparation.extract(items[i].Key, items[i].Value))
	}
}

// finalVertexIndexes returns the last accepted item for each key, in request
// order of those final occurrences. Only these values can affect the final
// secondary-index state; preparing earlier duplicates is wasted work.
func finalVertexIndexes[S comparable, T any](items []VertexItem[S, T], accepted []int) []int {
	last := make(map[S]int, len(accepted))
	for _, i := range accepted {
		last[items[i].Key] = i
	}
	final := make([]int, 0, len(last))
	for _, i := range accepted {
		if last[items[i].Key] == i {
			final = append(final, i)
		}
	}
	return final
}

func allVertexIndexes[S comparable, T any](items []VertexItem[S, T]) []int {
	indexes := make([]int, len(items))
	for i := range items {
		indexes[i] = i
	}
	return indexes
}

func missingPreparedIndexesAt[S comparable, T any](preparation *searchPreparation[S, T], items []VertexItem[S, T], indexes []int, now time.Time) []int {
	if preparation == nil {
		return nil
	}
	var missing []int
	for _, i := range indexes {
		if vertexItemLiveAt(items[i], now) && !preparation.ready[i] {
			missing = append(missing, i)
		}
	}
	return missing
}

// preparedItemsForIndexesAt converts any document that crossed its expiration
// while analysis or lock acquisition was in flight into the index's zero-value
// deletion marker. The caller supplies the same final application sample used
// for storage and outcomes, so postings cannot outlive a result of Expired. A
// preparation error is relevant only while its item is live at that sample: a
// crossed-expiry item is a valid delete-like overwrite and must not poison the
// batch with an analysis error for content that will never be indexed.
func preparedItemsForIndexesAt[S comparable, T any](items []VertexItem[S, T], indexes []int, preparation *searchPreparation[S, T], now time.Time) ([]search.PreparedItem[S], error) {
	if preparation == nil {
		return nil, nil
	}
	out := make([]search.PreparedItem[S], 0, len(indexes))
	for _, i := range indexes {
		prepared := search.PreparedDocument{}
		if vertexItemLiveAt(items[i], now) {
			if preparation.errs[i] != nil {
				return nil, preparation.errs[i]
			}
			prepared = preparation.documents[i]
		}
		out = append(out, search.PreparedItem[S]{
			ID:         items[i].Key,
			Prepared:   prepared,
			Expiration: items[i].Expiration,
		})
	}
	return out, nil
}

// PutVerticesWithExpirationChecked is the bounded, all-or-nothing local write
// path. Analysis and aggregate-limit validation complete before either the
// vertex cache or secondary index is mutated.
func (c *GraphCache[S, T]) PutVerticesWithExpirationChecked(items []VertexItem[S, T]) error {
	return c.putVerticesWithExpirationChecked(items, nil)
}

// PutVerticesWithExpirationOutcomesChecked is PutVerticesWithExpirationChecked
// plus an index-aligned result for every input item.
func (c *GraphCache[S, T]) PutVerticesWithExpirationOutcomesChecked(items []VertexItem[S, T], admission *WriteAdmission) ([]PutOutcome, error) {
	return c.putVerticesWithExpirationOutcomesChecked(items, nil, admission)
}

func (c *GraphCache[S, T]) putVerticesWithExpirationChecked(items []VertexItem[S, T], observeLock func(time.Duration)) error {
	return c.putVerticesWithExpiration(items, observeLock, nil, nil)
}

func (c *GraphCache[S, T]) putVerticesWithExpirationOutcomesChecked(items []VertexItem[S, T], observeLock func(time.Duration), admission *WriteAdmission) ([]PutOutcome, error) {
	outcomes := make([]PutOutcome, len(items))
	err := c.putVerticesWithExpiration(items, observeLock, outcomes, admission)
	return outcomes, err
}

func (c *GraphCache[S, T]) putVerticesWithExpiration(items []VertexItem[S, T], observeLock func(time.Duration), outcomes []PutOutcome, admission *WriteAdmission) error {
	if len(items) == 0 {
		return nil
	}
	preparationTime := time.Now()
	preparation := c.newSearchPreparation(len(items))
	var final []int
	if preparation != nil {
		final = finalVertexIndexes(items, allVertexIndexes(items))
		c.prepareSearchDocsBounded(items, final, preparationTime, preparation)
	}
	for {
		c.mu.Lock()
		lockedAt := time.Time{}
		if observeLock != nil {
			lockedAt = time.Now()
		}
		unlock := func() {
			if observeLock != nil {
				observeLock(time.Since(lockedAt))
			}
			c.mu.Unlock()
		}
		if !c.searchPreparationCurrentLocked(preparation) {
			unlock()
			preparation = c.newSearchPreparation(len(items))
			if preparation != nil {
				final = finalVertexIndexes(items, allVertexIndexes(items))
				c.prepareSearchDocsBounded(items, final, time.Now(), preparation)
			}
			continue
		}
		if c.searchIndex != nil && c.searchIndex.Health() != search.IndexHealthy {
			unlock()
			return search.ErrIndexIncomplete
		}
		if c.searchIndex != nil {
			c.searchCommitMu.Lock()
		}
		// This is the authoritative application instant. It is sampled only
		// after every final commit lock is held, then shared by validation,
		// index/storage mutation, and returned outcomes.
		applicationTime := c.applicationTime()
		if err := c.validateVertexLifecycleLocked(items, nil, applicationTime, true, admission); err != nil {
			if c.searchIndex != nil {
				c.searchCommitMu.Unlock()
			}
			unlock()
			return err
		}
		missing := missingPreparedIndexesAt(preparation, items, final, applicationTime)
		if len(missing) > 0 {
			if c.searchIndex != nil {
				c.searchCommitMu.Unlock()
			}
			unlock()
			c.prepareSearchDocsBounded(items, missing, applicationTime, preparation)
			continue
		}
		indexItems, err := preparedItemsForIndexesAt(items, final, preparation, applicationTime)
		if err != nil {
			if c.searchIndex != nil {
				c.searchCommitMu.Unlock()
			}
			unlock()
			return err
		}
		if c.searchIndex != nil {
			if err := c.searchIndex.ValidateManyPreparedAt(indexItems, applicationTime); err != nil {
				c.searchCommitMu.Unlock()
				unlock()
				return err
			}
		}
		if c.storage != nil {
			clocks, err := c.coldVertexClocksLocked(vertexItemKeys(items), nil)
			if err != nil {
				if c.searchIndex != nil {
					c.searchCommitMu.Unlock()
				}
				unlock()
				return err
			}
			c.retainColdVertexClocksLocked(clocks)
		}
		if c.searchIndex != nil {
			c.searchIndex.IndexManyPreparedValidatedAt(indexItems, applicationTime)
		}
		for i := range items {
			stored := c.putLocalVertexLockedAtMode(items[i].Key, items[i].Value, items[i].Expiration, applicationTime, false)
			if outcomes != nil {
				if stored {
					outcomes[i] = PutOutcomeAppliedAndLive
				} else {
					outcomes[i] = PutOutcomeExpired
				}
			}
		}
		if c.searchIndex != nil && c.searchIndex.Health() != search.IndexHealthy {
			if err := c.rebuildSearchIndexLocked(); err != nil {
				c.searchCommitMu.Unlock()
				unlock()
				return err
			}
		}
		if c.searchIndex != nil {
			c.searchCommitMu.Unlock()
		}
		unlock()
		return nil
	}
}

// PutVerticesWithExpirationIfAbsentChecked is the conditional sibling of the
// bounded local path. Limits are evaluated only for items that would actually
// be accepted; an oversized skipped item cannot poison an otherwise valid
// batch.
func (c *GraphCache[S, T]) PutVerticesWithExpirationIfAbsentChecked(items []VertexItem[S, T]) (written int, skipped []S, err error) {
	accepted, skipped, err := c.putVerticesIfAbsentChecked(items, hlc.Timestamp{}, false, nil, nil, nil, nil)
	return len(accepted), skipped, err
}

// PutVerticesWithExpirationIfAbsentOutcomesChecked is the conditional Put
// path with one exact, index-aligned outcome per input.
func (c *GraphCache[S, T]) PutVerticesWithExpirationIfAbsentOutcomesChecked(items []VertexItem[S, T], admission *WriteAdmission) ([]PutOutcome, error) {
	outcomes := make([]PutOutcome, len(items))
	_, _, err := c.putVerticesIfAbsentChecked(items, hlc.Timestamp{}, false, nil, outcomes, nil, admission)
	return outcomes, err
}

// PutVerticesWithExpirationIfAbsentHLCChecked is the local replicated-origin
// path: accepted writes are bounded before graph or HLC mutation.
func (c *GraphCache[S, T]) PutVerticesWithExpirationIfAbsentHLCChecked(items []VertexItem[S, T], ts hlc.Timestamp) (writtenIdx []int, skipped []S, err error) {
	return c.putVerticesIfAbsentChecked(items, ts, true, nil, nil, nil, nil)
}

// PutVerticesWithExpirationIfAbsentHLCOutcomesChecked is the replicated local
// conditional Put path with one exact outcome per input.
func (c *GraphCache[S, T]) PutVerticesWithExpirationIfAbsentHLCOutcomesChecked(items []VertexItem[S, T], ts hlc.Timestamp, admission *WriteAdmission) ([]PutOutcome, error) {
	outcomes := make([]PutOutcome, len(items))
	_, _, err := c.putVerticesIfAbsentChecked(items, ts, true, nil, outcomes, nil, admission)
	return outcomes, err
}

func (c *GraphCache[S, T]) putVerticesIfAbsentChecked(items []VertexItem[S, T], ts hlc.Timestamp, useHLC bool, observeLock func(time.Duration), outcomes []PutOutcome, readBefore vertexPreimageReader[S], admission *WriteAdmission) ([]int, []S, error) {
	if len(items) == 0 {
		return nil, nil, nil
	}
	preparation := c.newSearchPreparation(len(items))
	for {
		c.mu.Lock()
		lockedAt := time.Time{}
		if observeLock != nil {
			lockedAt = time.Now()
		}
		unlock := func() {
			if observeLock != nil {
				observeLock(time.Since(lockedAt))
			}
			c.mu.Unlock()
		}
		if !c.searchPreparationCurrentLocked(preparation) {
			unlock()
			preparation = c.newSearchPreparation(len(items))
			continue
		}
		if c.searchIndex != nil && c.searchIndex.Health() != search.IndexHealthy {
			unlock()
			return nil, nil, search.ErrIndexIncomplete
		}
		before, err := readBefore.read()
		if readBefore == nil && c.storage != nil {
			before, err = c.appliedVertexPreimagesLocked(context.Background(), vertexItemKeys(items))
		}
		if err != nil {
			unlock()
			return nil, nil, err
		}
		// This preliminary sample is only a cheap plan used to avoid analyzing
		// stable skips. It is deliberately not the injectable application clock:
		// the single authoritative sample for a successful commit is taken below
		// after every final lock is held.
		planningTime := time.Now()
		accepted, _, _ := c.planVerticesIfAbsentLocked(items, ts, useHLC, planningTime, nil, before)
		missing := missingPreparedIndexesAt(preparation, items, accepted, planningTime)
		if len(missing) > 0 {
			unlock()
			c.prepareSearchDocsBounded(items, missing, planningTime, preparation)
			continue
		}
		if c.searchIndex != nil {
			c.searchCommitMu.Lock()
		}
		// Re-plan against the final application sample after waiting for every
		// commit lock. A live existing value may have expired while preparation
		// ran, and an accepted input may itself have crossed its expiration.
		applicationTime := time.Now()
		if outcomes != nil {
			applicationTime = c.applicationTime()
		}
		finalAccepted, finalApplied, finalSkipped := c.planVerticesIfAbsentLocked(items, ts, useHLC, applicationTime, outcomes, before)
		if err := validateVertexLifecycle(items, finalApplied, applicationTime, false, c.vertexLifetimeReaderLocked(before, applicationTime), admission); err != nil {
			if c.searchIndex != nil {
				c.searchCommitMu.Unlock()
			}
			unlock()
			return nil, nil, err
		}
		if useHLC && ts != (hlc.Timestamp{}) && c.causalLimits.MaxVertexEntries > 0 {
			keys := make([]S, 0, len(finalApplied))
			for _, index := range finalApplied {
				keys = append(keys, items[index].Key)
			}
			if err := c.checkVertexCausalCapacityLocked(keys, before); err != nil {
				if c.searchIndex != nil {
					c.searchCommitMu.Unlock()
				}
				unlock()
				return nil, nil, err
			}
		}
		missing = missingPreparedIndexesAt(preparation, items, finalAccepted, applicationTime)
		if len(missing) > 0 {
			if c.searchIndex != nil {
				c.searchCommitMu.Unlock()
			}
			unlock()
			c.prepareSearchDocsBounded(items, missing, applicationTime, preparation)
			continue
		}
		indexItems, err := preparedItemsForIndexesAt(items, finalApplied, preparation, applicationTime)
		if err != nil {
			if c.searchIndex != nil {
				c.searchCommitMu.Unlock()
			}
			unlock()
			return nil, nil, err
		}
		if c.searchIndex != nil {
			if err := c.searchIndex.ValidateManyPreparedAt(indexItems, applicationTime); err != nil {
				c.searchCommitMu.Unlock()
				unlock()
				return nil, nil, err
			}
		}
		if !useHLC && c.storage != nil {
			clocks, err := c.coldVertexClocksLocked(vertexKeysAt(items, finalApplied), nil)
			if err != nil {
				if c.searchIndex != nil {
					c.searchCommitMu.Unlock()
				}
				unlock()
				return nil, nil, err
			}
			c.retainColdVertexClocksLocked(clocks)
		}
		if c.searchIndex != nil {
			c.searchIndex.IndexManyPreparedValidatedAt(indexItems, applicationTime)
		}
		for _, i := range finalApplied {
			item := items[i]
			stored := c.putLocalVertexLockedAtMode(item.Key, item.Value, item.Expiration, applicationTime, false)
			if useHLC {
				c.applyVertexBarrierPreimageLocked(item.Key, before[item.Key].barrier.HLC)
				coldClock := takeStoredVertexClock(before, item.Key)
				if stored {
					c.recordVertexHLCWithKnownClockLocked(item.Key, ts, coldClock)
					c.clearVertexCausalBarrierLocked(item.Key)
				} else {
					c.recordVertexCausalBarrierWithIdentityLocked(item.Key, ts, coldClock)
					c.recordVertexHLCWithKnownClockLocked(item.Key, hlc.Timestamp{}, coldClock)
				}
				c.clearVertexTombstoneLocked(item.Key)
				c.releaseVertexBarrierPreimageLocked()
			}
		}
		if c.searchIndex != nil && c.searchIndex.Health() != search.IndexHealthy {
			if err := c.rebuildSearchIndexLocked(); err != nil {
				c.searchCommitMu.Unlock()
				unlock()
				return nil, nil, err
			}
		}
		if c.searchIndex != nil {
			c.searchCommitMu.Unlock()
		}
		unlock()
		return finalAccepted, finalSkipped, nil
	}
}

// planVerticesIfAbsentLocked performs only cheap liveness/causality checks.
// Callers release c.mu before preparing the returned documents, then retry the
// plan before commit; a stable skipped item is therefore never analyzed.
func (c *GraphCache[S, T]) planVerticesIfAbsentLocked(items []VertexItem[S, T], ts hlc.Timestamp, useHLC bool, now time.Time, outcomes []PutOutcome, before map[S]storedVertexBefore) (accepted, applied []int, skipped []S) {
	live := func(key S) bool { return c.vertices.HasAt(key, now) }
	if before != nil {
		live = func(key S) bool { return before[key].lifetime(now).live }
	}
	state := func(S) causalState { return causalState{} }
	if useHLC {
		state = func(key S) causalState { return c.vertexStateAtCut(key, before) }
	}
	return planVerticesIfAbsent(items, ts, now, outcomes, live, state)
}

func planVerticesIfAbsent[S comparable, T any](items []VertexItem[S, T], ts hlc.Timestamp, now time.Time, outcomes []PutOutcome, live func(S) bool, state func(S) causalState) (accepted, applied []int, skipped []S) {
	reserved := make(map[S]struct{})
	for i, item := range items {
		_, duplicate := reserved[item.Key]
		if live(item.Key) || duplicate {
			skipped = append(skipped, item.Key)
			if outcomes != nil {
				outcomes[i] = PutOutcomeConditionNotMet
			}
			continue
		}
		effect := state(item.Key).transition(putWriteAt(item.Expiration, item.CausalBarrier, now), ts, now)
		if outcomes != nil {
			outcomes[i] = effect.putOutcome()
		}
		if effect == supersededWrite {
			skipped = append(skipped, item.Key)
			continue
		}
		applied = append(applied, i)
		if effect == installBarrier {
			continue
		}
		accepted = append(accepted, i)
		reserved[item.Key] = struct{}{}
	}
	return accepted, applied, skipped
}

// AddEdgesWithExpiration additively writes every supplied edge under a
// single write lock, auto-creating endpoint vertices on demand (matching
// the per-edge AddEdgeWithExpiration invariant). Concurrent readers see
// either the pre-batch or the post-batch state.
//
// Each item's ContribID is honored: a non-zero id deduplicates the
// contribution (see AddEdgesWithExpirationContrib). Leaving ContribID at its
// zero value — the default — keeps the legacy non-idempotent additive path.
func (c *GraphCache[S, T]) AddEdgesWithExpiration(items []EdgeItem[S]) {
	c.addEdges(items, nil)
}

// AddEdgesWithExpirationContrib returns one decision and effective weight per
// input. The batch samples source liveness once. Duplicate IDs report the
// current live sum and leave their endpoints unchanged.
func (c *GraphCache[S, T]) AddEdgesWithExpirationContrib(items []EdgeItem[S]) EdgeAddOutcomes {
	if len(items) == 0 {
		return nil
	}
	results := make(EdgeAddOutcomes, len(items))
	c.addEdges(items, results)
	return results
}

func (c *GraphCache[S, T]) addEdges(items []EdgeItem[S], outcomes EdgeAddOutcomes) {
	for _, item := range items {
		if item.NoEndpointCreation {
			_ = c.addEdgesHLC(context.Background(), items, hlc.Timestamp{}, nil, outcomes, nil, false, nil)
			return
		}
	}
	now := time.Now()

	// Fast path: additive appends to edges that already exist between live
	// endpoints take only the per-edge weight lock (see
	// tryAddExistingEdgeContrib), so a batch of hot existing edges never
	// serializes on c.mu. Items that miss the fast path — new edges, or
	// endpoints needing revival — are collected by index and applied together
	// under a single c.mu.Lock, which preserves bucket-creation atomicity for
	// the edge SET a concurrent reader observes (the fast path only mutates
	// already-present edge weights, never the bucket structure). Tracking miss
	// INDICES (not a copy of the items) keeps outcomes index-aligned across
	// the fast/slow split. Additive writes are commutative and ContribID dedup
	// is per-edge, so applying the fast-path items before the collected misses
	// changes no per-edge result (issue #743 item 5).
	var missIdx []int
	for i, it := range items {
		applied, eff, ok := c.tryAddExistingEdgeContrib(it.Tail, it.Head, it.Weight, it.Expiration, it.ContribID, now)
		if !ok {
			missIdx = append(missIdx, i)
			continue
		}
		if outcomes != nil {
			outcomes[i] = EdgeAddOutcome{Effective: eff, Accepted: applied}
		}
	}
	if len(missIdx) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, i := range missIdx {
		it := items[i]
		applied, eff := c.addEdgeContribLocked(it.Tail, it.Head, it.Weight, it.Expiration, it.ContribID, now)
		if outcomes != nil {
			outcomes[i] = EdgeAddOutcome{Effective: eff, Accepted: applied}
		}
	}
}

// PutEdgesWithExpiration replaces every supplied edge atomically under a
// single write lock. Each (tail, head) pair is deleted and re-added so the
// resulting weight is exactly the supplied weight — matching
// PutEdgeWithExpiration semantics for each item in the batch.
func (c *GraphCache[S, T]) PutEdgesWithExpiration(items []EdgeItem[S]) {
	_ = c.putEdgesWithExpiration(items, nil, nil)
}

// PutEdgesWithExpirationOutcomes is PutEdgesWithExpiration plus one result per
// input. Liveness is sampled once for the batch under the final write lock.
func (c *GraphCache[S, T]) PutEdgesWithExpirationOutcomes(items []EdgeItem[S]) []PutOutcome {
	outcomes := make([]PutOutcome, len(items))
	_ = c.putEdgesWithExpiration(items, outcomes, nil)
	return outcomes
}

func (c *GraphCache[S, T]) PutEdgesWithExpirationOutcomesChecked(items []EdgeItem[S], admission *WriteAdmission) ([]PutOutcome, error) {
	outcomes := make([]PutOutcome, len(items))
	err := c.putEdgesWithExpiration(items, outcomes, admission)
	return outcomes, err
}

func (c *GraphCache[S, T]) putEdgesWithExpiration(items []EdgeItem[S], outcomes []PutOutcome, admission *WriteAdmission) error {
	if len(items) == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.edgeBarrierProjectionOmittedLocked() {
		return errStoredEdgeAddNeedsOwner
	}
	now := c.applicationTime()
	if err := c.validateEdgeEndpointsLocked(items, now, admission); err != nil {
		return err
	}
	if err := c.validateEdgeLifecycleLocked(items, nil, now, true, admission); err != nil {
		return err
	}
	for i, it := range items {
		stored := c.putEdgeModeLockedAt(it.Tail, it.Head, it.Weight, it.Expiration, now, it.NoEndpointCreation)
		if outcomes != nil {
			if stored {
				outcomes[i] = PutOutcomeAppliedAndLive
			} else {
				outcomes[i] = PutOutcomeExpired
			}
		}
	}
	return nil
}

// DeleteVertices removes every supplied vertex under a single write lock
// and returns the count of keys that were actually present (and therefore
// deleted). Concurrent SearchVertices readers observe either the pre-batch or
// the post-batch state through searchCommitMu. Vertex-owned side indexes (dict refs, prefix radix,
// search postings) are removed in one pass so a
// large delete pays one acquisition per index instead of one per key (#738).
func (c *GraphCache[S, T]) DeleteVertices(keys []S) int {
	n, _, _ := c.deleteVertices(context.Background(), keys, false)
	return n
}

// DeleteVerticesOutcomes preserves request order and reports the exact
// per-item observation made under the same batch lock as DeleteVertices.
func (c *GraphCache[S, T]) DeleteVerticesOutcomes(keys []S) DeleteOutcomes {
	outcomes, _ := c.DeleteVerticesOutcomesContext(context.Background(), keys)
	return outcomes
}

// DeleteVerticesOutcomesContext propagates a failed durable preimage read
// before removing any slots.
func (c *GraphCache[S, T]) DeleteVerticesOutcomesContext(ctx context.Context, keys []S) (DeleteOutcomes, error) {
	_, outcomes, err := c.deleteVertices(ctx, keys, true)
	return outcomes, err
}

func (c *GraphCache[S, T]) deleteVertices(ctx context.Context, keys []S, withOutcomes bool) (int, DeleteOutcomes, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	if len(keys) == 0 {
		if withOutcomes {
			return 0, DeleteOutcomes{}, nil
		}
		return 0, nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.searchIndex != nil {
		c.searchCommitMu.Lock()
		defer c.searchCommitMu.Unlock()
	}
	before, err := c.appliedVertexPreimagesLocked(ctx, keys)
	if err != nil {
		return 0, nil, err
	}
	n, outcomes := c.deleteVerticesLocked(keys, withOutcomes)
	for _, key := range keys {
		c.applyVertexBarrierPreimageLocked(key, before[key].barrier.HLC)
		c.recordVertexHLCWithKnownClockLocked(key, hlc.Timestamp{}, takeStoredVertexClock(before, key))
		c.clearVertexCausalBarrierLocked(key)
		c.releaseVertexBarrierPreimageLocked()
	}
	c.rebuildIncompleteSearchLocked()
	return n, outcomes, nil
}

// DeleteEdges removes every supplied edge under a single write lock and
// returns the count of edges that were actually present. Concurrent
// readers observe either the pre-batch or the post-batch state.
func (c *GraphCache[S, T]) DeleteEdges(keys []EdgeKey[S]) int {
	n, _, _ := c.deleteEdges(context.Background(), keys, false, nil)
	return n
}

// DeleteEdgesOutcomes reports whether each request item found a bucket at
// its turn in the batch. Duplicate identities retain their input positions.
func (c *GraphCache[S, T]) DeleteEdgesOutcomes(keys []EdgeKey[S]) DeleteOutcomes {
	_, outcomes, _ := c.deleteEdges(context.Background(), keys, true, nil)
	return outcomes
}

func (c *GraphCache[S, T]) deleteEdges(ctx context.Context, keys []EdgeKey[S], withOutcomes bool, removals *AppliedEdgeRemovals[S]) (int, DeleteOutcomes, error) {
	if len(keys) == 0 {
		if withOutcomes {
			return 0, DeleteOutcomes{}, nil
		}
		return 0, nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deleteEdgesLocked(ctx, keys, withOutcomes, removals)
}

func (c *GraphCache[S, T]) deleteEdgesLocked(ctx context.Context, keys []EdgeKey[S], withOutcomes bool, removals *AppliedEdgeRemovals[S]) (int, DeleteOutcomes, error) {
	if len(keys) != 0 {
		if err := c.checkEdgeFloorProducerLocked(removals != nil); err != nil {
			return 0, nil, err
		}
	}
	if removals != nil && c.storage != nil {
		if err := c.prepareAppliedEdgeCausalEditsLocked(ctx, keys, removals); err != nil {
			return 0, nil, err
		}
	}
	var n int
	var outcomes DeleteOutcomes
	if withOutcomes {
		outcomes = make(DeleteOutcomes, len(keys))
	}
	for i, k := range keys {
		before, ownsFloors, err := c.edgeWritePreimageLocked(k, removals)
		if err != nil {
			return n, outcomes, err
		}
		var deleted bool
		if ownsFloors {
			deleted = c.removeEdgeBucketLocked(k.Tail, k.Head) != nil
			after := before.afterFloorFreeDelete()
			c.applyEdgeCausalOverlayLocked(k, edgeCausalOverlay{before: before, after: after})
			c.recordAppliedEdgeCausalEditLocked(k, removals, after)
		} else {
			deleted = c.deleteEdgeLocked(k.Tail, k.Head)
			c.clearEdgeCausalBarrierLocked(k.Tail, k.Head)
		}
		if deleted {
			n++
			if removals != nil {
				removals.record(k)
			}
		}
		if withOutcomes {
			outcomes[i] = DeleteOutcome{Accepted: true, Existed: deleted}
		}
	}
	return n, outcomes, nil
}

// PutVerticesWithExpirationHLC is the LWW-aware, single-lock batch sibling of
// PutVerticesWithExpiration used by the LOCAL write path when replication is
// enabled. Every item is stamped with the SAME ts — the HLC the originating
// mutation is logged under — so the origin's own writes participate in
// last-writer-wins on equal footing with the values its peers apply from its
// mutation log.
//
// This closes a convergence hole: when the local path used the non-HLC
// PutVerticesWithExpiration it stored a value WITHOUT recording a vertexHLC
// watermark, so a concurrently-written OLDER value replayed from a peer would
// clobber the origin's newer value on the origin (the incoming write saw no
// watermark to lose to) while every other replica kept the newer value —
// permanent divergence for the same key. Stamping the watermark here makes
// PutVertex an LWW-Register on every replica, exactly as docs/replication.md
// specifies ("Higher HLC wins; same HLC ⇒ higher origin ID wins").
//
// Per item the usual guards apply: a write whose ts is strictly older than the
// key's tombstone, or strictly older than the key's stored vertexHLC, is
// skipped. Born-expired items follow the same dead-on-arrival handling as
// PutVerticesWithExpiration (the entry is removed, not stored) so the #698
// high-water optimisation is preserved; the watermark is still recorded so a
// later strictly-older write cannot resurrect the key.
//
// Returns the number of items REJECTED by those guards — tombstone fence or
// LWW watermark — exactly the set the singular PutVertexWithExpirationHLC
// reports as applied=false. Born-expired items are applied (dead on arrival,
// watermark recorded) and are NOT counted, and nothing else contributes, so
// the replication apply path (#840) can fire its clamp-reject metric once per
// rejected item with the same meaning the per-item loop had.
func (c *GraphCache[S, T]) PutVerticesWithExpirationHLC(items []VertexItem[S, T], ts hlc.Timestamp) (rejected int) {
	rejected, _ = c.putVerticesWithExpirationHLC(items, ts, replicatedVertexPutHLC, nil, nil, nil, nil)
	return rejected
}

// PutVerticesWithExpirationHLCOutcomes is the non-strict replicated apply
// path with one exact outcome per input.
func (c *GraphCache[S, T]) PutVerticesWithExpirationHLCOutcomes(items []VertexItem[S, T], ts hlc.Timestamp) []PutOutcome {
	outcomes := make([]PutOutcome, len(items))
	_, _ = c.putVerticesWithExpirationHLC(items, ts, replicatedVertexPutHLC, outcomes, nil, nil, nil)
	return outcomes
}

// PutVerticesWithExpirationHLCChecked is used for locally-originated writes:
// unlike replication apply it rejects a budget overflow atomically.
func (c *GraphCache[S, T]) PutVerticesWithExpirationHLCChecked(items []VertexItem[S, T], ts hlc.Timestamp) (rejected int, err error) {
	return c.putVerticesWithExpirationHLC(items, ts, checkedVertexPutHLC, nil, nil, nil, nil)
}

// PutVerticesWithExpirationHLCOutcomesChecked is the strict local HLC path
// with an exact, index-aligned result for every item.
func (c *GraphCache[S, T]) PutVerticesWithExpirationHLCOutcomesChecked(items []VertexItem[S, T], ts hlc.Timestamp, admission *WriteAdmission) ([]PutOutcome, error) {
	outcomes := make([]PutOutcome, len(items))
	_, err := c.putVerticesWithExpirationHLC(items, ts, checkedVertexPutHLC, outcomes, nil, admission, nil)
	return outcomes, err
}

type vertexPutHLCMode uint8

const (
	replicatedVertexPutHLC vertexPutHLCMode = iota
	checkedVertexPutHLC
	replicatedLiveVertexPutHLC
)

// ErrReplicatedVertexPutExpired reports that an applied-view live-only Put
// would install a barrier at the authoritative sample. No effect was applied.
var ErrReplicatedVertexPutExpired = errors.New("graphcache: live-only Vertex Put expired at application")

// ApplyReplicatedLiveVertexPut applies a singleton peer Put using its final
// application sample and the already-applied graph. It leaves an expired
// intent unapplied so its caller can retry the barrier on the ordinary path
// after the intersecting WAL owner has finished. A superseded Put is a no-op.
func (c *GraphCache[S, T]) ApplyReplicatedLiveVertexPut(item VertexItem[S, T], ts hlc.Timestamp) (PutOutcome, error) {
	var outcomes [1]PutOutcome
	_, err := c.putVerticesWithExpirationHLC([]VertexItem[S, T]{item}, ts, replicatedLiveVertexPutHLC, outcomes[:], nil, nil, nil)
	return outcomes[0], err
}

func (c *GraphCache[S, T]) putVerticesWithExpirationHLC(items []VertexItem[S, T], ts hlc.Timestamp, mode vertexPutHLCMode, outcomes []PutOutcome, readBefore vertexPreimageReader[S], admission *WriteAdmission, authorizeFinal func([]int, map[S]storedVertexBefore) error) (rejected int, err error) {
	if len(items) == 0 {
		return 0, nil
	}
	strict := mode == checkedVertexPutHLC
	preparation := c.newSearchPreparation(len(items))
	for {
		c.mu.Lock()
		if !c.searchPreparationCurrentLocked(preparation) {
			c.mu.Unlock()
			preparation = c.newSearchPreparation(len(items))
			continue
		}
		before, err := readBefore.read()
		if readBefore == nil && c.storage != nil {
			before, err = c.appliedVertexPreimagesLocked(context.Background(), vertexItemKeys(items))
		}
		if err != nil {
			c.mu.Unlock()
			return 0, err
		}
		var indexErr error
		if c.searchIndex != nil && c.searchIndex.Health() != search.IndexHealthy {
			indexErr = search.ErrIndexIncomplete
		} else if preparation != nil {
			planningTime := time.Now()
			candidates, _ := c.planVertexPutsLocked(items, ts, before, planningTime, nil)
			missing := missingPreparedIndexesAt(preparation, items, finalVertexIndexes(items, candidates), planningTime)
			if len(missing) > 0 {
				c.mu.Unlock()
				c.prepareSearchDocsBounded(items, missing, planningTime, preparation)
				continue
			}
		}
		if c.searchIndex != nil {
			c.searchCommitMu.Lock()
		}
		applicationTime := c.applicationTime()
		accepted, rejected := c.planVertexPutsLocked(items, ts, before, applicationTime, outcomes)
		if mode == replicatedLiveVertexPutHLC && slices.Contains(outcomes, PutOutcomeExpired) {
			if c.searchIndex != nil {
				c.searchCommitMu.Unlock()
			}
			c.mu.Unlock()
			return rejected, ErrReplicatedVertexPutExpired
		}
		if strict && ts != (hlc.Timestamp{}) && c.causalLimits.MaxVertexEntries > 0 {
			if err := c.checkVertexCausalCapacityLocked(vertexKeysAt(items, accepted), before); err != nil {
				if c.searchIndex != nil {
					c.searchCommitMu.Unlock()
				}
				c.mu.Unlock()
				return rejected, err
			}
		}
		var final []int
		if authorizeFinal != nil || preparation != nil && indexErr == nil {
			final = finalVertexIndexes(items, accepted)
		}
		if err := validateVertexLifecycle(items, accepted, applicationTime, false, c.vertexLifetimeReaderLocked(before, applicationTime), admission); err != nil {
			if c.searchIndex != nil {
				c.searchCommitMu.Unlock()
			}
			c.mu.Unlock()
			return rejected, err
		}
		if indexErr == nil {
			missing := missingPreparedIndexesAt(preparation, items, final, applicationTime)
			if len(missing) > 0 {
				if c.searchIndex != nil {
					c.searchCommitMu.Unlock()
				}
				c.mu.Unlock()
				c.prepareSearchDocsBounded(items, missing, applicationTime, preparation)
				continue
			}
		}
		if authorizeFinal != nil && len(final) != 0 {
			if err := authorizeFinal(final, before); err != nil {
				if c.searchIndex != nil {
					c.searchCommitMu.Unlock()
				}
				c.mu.Unlock()
				return rejected, err
			}
		}
		indexItems, preparationErr := preparedItemsForIndexesAt(items, final, preparation, applicationTime)
		if indexErr == nil {
			indexErr = preparationErr
		}
		if indexErr == nil && c.searchIndex != nil {
			indexErr = c.searchIndex.ValidateManyPreparedAt(indexItems, applicationTime)
		}
		if strict && indexErr != nil {
			if c.searchIndex != nil {
				c.searchCommitMu.Unlock()
			}
			c.mu.Unlock()
			return rejected, indexErr
		}
		if c.searchIndex != nil && indexErr == nil {
			c.searchIndex.IndexManyPreparedValidatedAt(indexItems, applicationTime)
		}
		if indexErr != nil && c.searchIndex != nil {
			c.searchIndex.MarkIncomplete()
		}
		for _, i := range accepted {
			item := items[i]
			coldClocked := takeStoredVertexClock(before, item.Key)
			c.applyVertexBarrierPreimageLocked(item.Key, before[item.Key].barrier.HLC)
			if vertexItemLiveAt(item, applicationTime) {
				c.upsertVertexStorageLocked(item.Key, item.Value, item.Expiration)
				c.recordVertexHLCWithKnownClockLocked(item.Key, ts, coldClocked)
				c.clearVertexCausalBarrierLocked(item.Key)
			} else {
				c.deleteVertexStoragePreindexedLocked(item.Key)
				c.recordVertexCausalBarrierWithIdentityLocked(item.Key, ts, coldClocked)
				c.recordVertexHLCWithKnownClockLocked(item.Key, hlc.Timestamp{}, coldClocked)
			}
			c.clearVertexTombstoneLocked(item.Key)
			c.releaseVertexBarrierPreimageLocked()
		}
		if c.searchIndex != nil {
			c.searchCommitMu.Unlock()
		}
		c.mu.Unlock()
		return rejected, nil
	}
}

func (c *GraphCache[S, T]) planVertexPutsLocked(items []VertexItem[S, T], ts hlc.Timestamp, before map[S]storedVertexBefore, now time.Time, outcomes []PutOutcome) (accepted []int, rejected int) {
	accepted = make([]int, 0, len(items))
	for i, item := range items {
		effect := c.vertexStateAtCut(item.Key, before).transition(putWriteAt(item.Expiration, item.CausalBarrier, now), ts, now)
		if outcomes != nil {
			outcomes[i] = effect.putOutcome()
		}
		if effect == supersededWrite {
			rejected++
		} else {
			accepted = append(accepted, i)
		}
	}
	return accepted, rejected
}

// PutVerticesWithExpirationIfAbsentHLC is the replication-aware sibling of
// PutVerticesWithExpirationIfAbsent used by the LOCAL write path when
// replication is enabled (#896). Like the non-HLC variant it writes each key
// only when no live vertex exists there, but it additionally stamps every
// accepted write with the originating mutation's ts (and clears any tombstone)
// so the origin participates in last-writer-wins on equal footing with peers —
// the same discipline PutVerticesWithExpirationHLC uses. A key whose write is
// forbidden by the causal fence (a strictly newer delete/put watermark) is
// reported as skipped rather than resurrected.
//
// It returns the indices of items that passed the absence check AND were
// actually stored live (in request order) so legacy callers can count them,
// and the keys skipped because a live vertex already existed. Exact-outcome
// callers additionally receive EXPIRED for accepted delete-like overwrites;
// those must be replicated even though they are absent from writtenIdx. Two
// concurrent if-absent writers on different nodes can both report their write as accepted locally;
// the replicated unconditional puts then converge via higher-HLC-wins
// (documented best-effort, like Redis SETNX with async replicas).
func (c *GraphCache[S, T]) PutVerticesWithExpirationIfAbsentHLC(items []VertexItem[S, T], ts hlc.Timestamp) (writtenIdx []int, skipped []S) {
	writtenIdx, skipped, _ = c.PutVerticesWithExpirationIfAbsentHLCChecked(items, ts)
	return writtenIdx, skipped
}

// PutEdgesWithExpirationHLC is used by the LOCAL write path when replication
// is enabled. Like PutVerticesWithExpirationHLC it stamps every edge with the
// originating mutation's ts so PutEdge resolves as an LWW-Register on
// (tail, head) across replicas rather than diverging when two origins write
// the same edge concurrently. Accepted live Puts auto-create endpoint
// vertices; causally rejected Puts leave them untouched.
//
// Returns the number of items REJECTED by the tombstone fence or by the
// per-edge LWW watermark inside the storage layer — exactly the set the
// singular PutEdgeWithExpirationHLC reports as applied=false — so the
// replication apply path (#840) can fire its clamp-reject metric once per
// rejected item with unchanged meaning. ContribID dedup never contributes
// here (that is AddEdgesWithExpirationContribHLC's separate count).
func (c *GraphCache[S, T]) PutEdgesWithExpirationHLC(items []EdgeItem[S], ts hlc.Timestamp) (rejected int) {
	rejected, _ = c.putEdgesWithExpirationHLC(context.Background(), items, ts, false, nil, nil, nil, nil, edgePutAppliedCut, nil)
	return rejected
}

// PutEdgesWithExpirationHLCOutcomes is the local/replicated LWW path with one
// exact result per item. All accepted items share one final-lock liveness sample.
func (c *GraphCache[S, T]) PutEdgesWithExpirationHLCOutcomes(items []EdgeItem[S], ts hlc.Timestamp) []PutOutcome {
	outcomes := make([]PutOutcome, len(items))
	_, _ = c.putEdgesWithExpirationHLC(context.Background(), items, ts, false, outcomes, nil, nil, nil, edgePutAppliedCut, nil)
	return outcomes
}

// PutEdgesWithExpirationHLCOutcomesChecked is the locally-originated sibling
// of PutEdgesWithExpirationHLCOutcomes. It rejects a causal-metadata budget
// overflow before changing either graph or retained causal state.
func (c *GraphCache[S, T]) PutEdgesWithExpirationHLCOutcomesChecked(items []EdgeItem[S], ts hlc.Timestamp, admission *WriteAdmission) ([]PutOutcome, error) {
	outcomes := make([]PutOutcome, len(items))
	_, err := c.putEdgesWithExpirationHLC(context.Background(), items, ts, true, outcomes, admission, nil, nil, edgePutAppliedCut, nil)
	return outcomes, err
}

// EdgePutStorageEffects binds the applied endpoint revivals and terminal
// bucket removals of one graph-first Put to its original WAL publication.
type EdgePutStorageEffects[S comparable] struct {
	EndpointRevivals EdgeEndpointRevivals[S]
	Removals         AppliedEdgeRemovals[S]
}

type edgePutCut uint8

const (
	edgePutAppliedCut edgePutCut = iota
	edgePutCleanCut
	edgePutPendingCut
)

// PutEdgesCapturingStorageEffects also returns the physical effects of the
// accepted Put batch, sampled under the same lock as its outcomes.
func (c *GraphCache[S, T]) PutEdgesCapturingStorageEffects(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, admission *WriteAdmission, strict bool) ([]PutOutcome, EdgePutStorageEffects[S], error) {
	return c.captureEdgePutStorageEffects(ctx, items, ts, admission, strict, edgePutAppliedCut, nil)
}

// PutEdgesCapturingStorageEffectsOnCleanCut also qualifies protected
// endpoints on the committed Edge preimage. It can temporarily project
// touched settled headers for the ordinary ordered reducer. The serving caller
// excludes other publications and proves no graph-first effect awaits repair.
func (c *GraphCache[S, T]) PutEdgesCapturingStorageEffectsOnCleanCut(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, admission *WriteAdmission, strict bool) ([]PutOutcome, EdgePutStorageEffects[S], error) {
	return c.captureEdgePutStorageEffects(ctx, items, ts, admission, strict, edgePutCleanCut, nil)
}

// PutEdgesCapturingStorageEffectsWithPendingOwners keeps the ordered Put and
// its original WAL owner. The caller excludes competing publication and
// proves all pending Graph WAL owners are disjoint from the target Edges.
// Shared owners must preserve Vertex rows. An implicit Put also checks any
// supplied protected Add incidence on the same cut as the physical preimage.
func (c *GraphCache[S, T]) PutEdgesCapturingStorageEffectsWithPendingOwners(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, admission *WriteAdmission, strict bool, owners []*StoredEdgeAddOwner[S, T]) ([]PutOutcome, EdgePutStorageEffects[S], error) {
	return c.captureEdgePutStorageEffects(ctx, items, ts, admission, strict, edgePutPendingCut, owners)
}

func (c *GraphCache[S, T]) captureEdgePutStorageEffects(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, admission *WriteAdmission, strict bool, cut edgePutCut, owners []*StoredEdgeAddOwner[S, T]) ([]PutOutcome, EdgePutStorageEffects[S], error) {
	outcomes := make([]PutOutcome, len(items))
	effects := EdgePutStorageEffects[S]{Removals: EdgeWritesWithoutRemovals[S]()}
	effects.Removals.floorOwner = &edgeFloorPublication{}
	_, err := c.putEdgesWithExpirationHLC(ctx, items, ts, strict, outcomes, admission, &effects.EndpointRevivals, &effects.Removals, cut, owners)
	return outcomes, effects, err
}

func (c *GraphCache[S, T]) putEdgesWithExpirationHLC(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, strict bool, outcomes []PutOutcome, admission *WriteAdmission, revivals *EdgeEndpointRevivals[S], removals *AppliedEdgeRemovals[S], cut edgePutCut, owners []*StoredEdgeAddOwner[S, T]) (rejected int, err error) {
	if len(items) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkEdgeFloorProducerLocked(removals != nil); err != nil {
		return len(items), err
	}
	clean := cut == edgePutCleanCut
	settledTopology := removals != nil && c.usesSettledUnprojectedEdgeHeadersLocked() &&
		c.storage.expectedGeneration == 0 && !c.storage.graphSnapshotReplay
	promotesStoredEdges := clean && settledTopology
	checkedPending := cut == edgePutPendingCut && settledTopology && !c.storage.receiptVertexHeaders
	if c.publicationGate != nil && c.storage != nil && (c.storage.omitsPermanentIsolatedVertices || promotesStoredEdges) {
		c.publicationGate.Lock()
		defer c.publicationGate.Unlock()
	}
	now := c.applicationTime()
	var omitted omittedEdgeEndpoints[S]
	var prepare func(*graphstore.ReadView) error
	if (clean || checkedPending) && c.qualifiesStoredProtectedEdgePutLocked(items) {
		prepare = func(view *graphstore.ReadView) error {
			var err error
			removals.protectedEndpoints, omitted, err = c.prepareStoredProtectedEdgePutEndpointsLocked(ctx, view, items, now, admission)
			return err
		}
	} else if checkedPending || promotesStoredEdges && !c.storage.receiptVertexHeaders {
		prepare = func(view *graphstore.ReadView) error {
			var err error
			var endpointPreimages *map[S]storedVertexPhysicalRow
			if checkedPending {
				endpointPreimages = &removals.disjointEndpointPreimages
			}
			omitted, err = c.prepareOmittedEdgeEndpointsOnCutLocked(ctx, view, items, true, endpointPreimages, owners)
			if err != nil {
				return err
			}
			return c.validateEdgeEndpointsFromPlanLocked(items, now, admission, omitted)
		}
	} else {
		omitted, err = c.prepareOmittedEdgeEndpointsLocked(items)
		if err != nil {
			return 0, err
		}
		if err := c.validateEdgeEndpointsFromPlanLocked(items, now, admission, omitted); err != nil {
			return 0, err
		}
	}
	if removals != nil && c.storage != nil {
		keys := make([]EdgeKey[S], 0, len(items))
		for _, item := range items {
			keys = append(keys, EdgeKey[S]{Tail: item.Tail, Head: item.Head})
		}
		var putPromotionAt *time.Time
		if promotesStoredEdges {
			putPromotionAt = &now
		}
		if err := c.prepareAppliedEdgeCausalEditsOnCutLocked(ctx, keys, removals, prepare, putPromotionAt); err != nil {
			return 0, err
		}
		if promotesStoredEdges {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if err := c.installEdgeWritePromotionsLocked(removals); err != nil {
				return 0, err
			}
			defer func() {
				if finishErr := c.finishEdgeWriteProjectionLocked(removals); finishErr != nil {
					err = errors.Join(err, finishErr)
				}
			}()
		}
	}
	if err := c.validateEdgeHLCLifecycleLocked(items, ts, now, admission, removals); err != nil {
		return 0, err
	}
	if strict && ts != (hlc.Timestamp{}) && c.causalLimits.MaxEdgeEntries > 0 {
		keys := make([]EdgeKey[S], 0, len(items))
		for _, item := range items {
			key := EdgeKey[S]{Tail: item.Tail, Head: item.Head}
			if c.edgeAdmissionStateLocked(key, removals).transition(resetWrite, ts, now) != supersededWrite {
				keys = append(keys, key)
			}
		}
		if err := c.checkEdgeCausalCapacityOnCutLocked(keys, removals); err != nil {
			return 0, err
		}
	}
	for i, it := range items {
		outcome := c.applyEdgePutLocked(it, ts, now, revivals, omitted, removals)
		if outcome == PutOutcomeSuperseded {
			rejected++
		}
		if outcomes != nil {
			outcomes[i] = outcome
		}
	}
	return rejected, nil
}

// AddEdgesWithExpirationContribHLC applies already-sequenced contributions.
// All decisions, including effective weights for fenced or duplicate items,
// use the same graph cut and application time.
func (c *GraphCache[S, T]) AddEdgesWithExpirationContribHLC(items []EdgeItem[S], ts hlc.Timestamp) EdgeAddOutcomes {
	if len(items) == 0 {
		return nil
	}
	results := make(EdgeAddOutcomes, len(items))
	_ = c.addEdgesHLC(context.Background(), items, ts, nil, results, nil, false, nil)
	return results
}

// AddEdgesWithAdmission checks local endpoint requirements before applying
// any item. Unsequenced unconstrained Adds use the existing-edge fast path.
func (c *GraphCache[S, T]) AddEdgesWithAdmission(items []EdgeItem[S], ts hlc.Timestamp, admission *WriteAdmission) (EdgeAddOutcomes, error) {
	if admission == nil && ts == (hlc.Timestamp{}) {
		return c.AddEdgesWithExpirationContrib(items), nil
	}
	if len(items) == 0 {
		return nil, nil
	}
	results := make(EdgeAddOutcomes, len(items))
	if err := c.addEdgesHLC(context.Background(), items, ts, admission, results, nil, false, nil); err != nil {
		return nil, err
	}
	return results, nil
}

// EdgeAddStorageEffects is the process-local proof used by an ordinary Add's
// writer. The selected floors are read-only and endpoint revivals are owned.
type EdgeAddStorageEffects[S comparable] struct {
	EndpointRevivals EdgeEndpointRevivals[S]
	Floors           AppliedEdgeRemovals[S]
}

// AddEdgesCapturingStorageEffects applies an ordinary graph-first Add and
// gives its WAL writer the original Edge floor and endpoint evidence.
// After selecting a certified write, the publisher acknowledges that scope
// with StorageEdgeWritePublished using the writer's before and after witnesses.
func (c *GraphCache[S, T]) AddEdgesCapturingStorageEffects(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, admission *WriteAdmission) (EdgeAddOutcomes, EdgeAddStorageEffects[S], error) {
	return c.captureEdgeAddStorageEffects(ctx, items, ts, admission, false, nil)
}

// AddEdgesCapturingStorageEffectsOnCheckedCut checks existing and newly
// created Edge headers for the ordinary WAL owner. The serving caller
// excludes other publications. Pending Graph WAL owners must be disjoint
// from target Edges. The ordinary Add checks any supplied protected endpoint
// incidence on the same cut as the physical preimage.
func (c *GraphCache[S, T]) AddEdgesCapturingStorageEffectsOnCheckedCut(
	ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, admission *WriteAdmission, owners []*StoredEdgeAddOwner[S, T],
) (EdgeAddOutcomes, EdgeAddStorageEffects[S], error) {
	return c.captureEdgeAddStorageEffects(ctx, items, ts, admission, true, owners)
}

func (c *GraphCache[S, T]) captureEdgeAddStorageEffects(
	ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, admission *WriteAdmission, checked bool, owners []*StoredEdgeAddOwner[S, T],
) (EdgeAddOutcomes, EdgeAddStorageEffects[S], error) {
	effects := EdgeAddStorageEffects[S]{Floors: EdgeAppendsPreservingCausalFloors[S]()}
	effects.Floors.floorOwner = &edgeFloorPublication{}
	if len(items) == 0 {
		return nil, effects, nil
	}
	results := make(EdgeAddOutcomes, len(items))
	if err := c.addEdgesHLC(ctx, items, ts, admission, results, &effects, checked, owners); err != nil {
		return nil, EdgeAddStorageEffects[S]{}, err
	}
	return results, effects, nil
}

func (c *GraphCache[S, T]) prepareAddCausalReadsLocked(ctx context.Context, items []EdgeItem[S], owner *AppliedEdgeRemovals[S]) error {
	if c.storage == nil {
		return nil
	}
	keys := make([]EdgeKey[S], 0, len(items))
	for _, item := range items {
		keys = append(keys, EdgeKey[S]{Tail: item.Tail, Head: item.Head})
	}
	return c.prepareAppliedEdgeCausalEditsLocked(ctx, keys, owner)
}

func (c *GraphCache[S, T]) addEdgesHLC(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, admission *WriteAdmission, outcomes EdgeAddOutcomes, effects *EdgeAddStorageEffects[S], checked bool, owners []*StoredEdgeAddOwner[S, T]) (err error) {
	if len(items) == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	projectsStoredEdges := checked && effects != nil && c.usesSettledUnprojectedEdgeHeadersLocked()
	if c.publicationGate != nil && c.storage != nil && (c.storage.omitsPermanentIsolatedVertices || projectsStoredEdges) {
		c.publicationGate.Lock()
		defer c.publicationGate.Unlock()
	}
	now := c.applicationTime()
	var omitted omittedEdgeEndpoints[S]
	var prepareEndpoints func(*graphstore.ReadView) error
	if projectsStoredEdges && !c.storage.receiptVertexHeaders &&
		!slices.ContainsFunc(items, func(item EdgeItem[S]) bool { return item.NoEndpointCreation }) {
		prepareEndpoints = func(view *graphstore.ReadView) error {
			var err error
			omitted, err = c.prepareOmittedEdgeEndpointsOnCutLocked(ctx, view, items, true, &effects.Floors.disjointEndpointPreimages, owners)
			if err != nil {
				return err
			}
			return c.validateEdgeEndpointsFromPlanLocked(items, now, admission, omitted)
		}
	} else {
		omitted, err = c.prepareOmittedEdgeEndpointsLocked(items)
		if err != nil {
			return err
		}
		if err := c.validateEdgeEndpointsFromPlanLocked(items, now, admission, omitted); err != nil {
			return err
		}
	}
	var owner *AppliedEdgeRemovals[S]
	var revivals *EdgeEndpointRevivals[S]
	var storedSlots []bool
	if effects != nil {
		owner, revivals = &effects.Floors, &effects.EndpointRevivals
		if projectsStoredEdges {
			storedSlots, err = c.prepareOrdinaryStoredEdgeAppendLocked(ctx, items, ts, now, owner, outcomes, prepareEndpoints)
			if err != nil {
				return err
			}
			if err := c.installEdgeWritePromotionsLocked(owner); err != nil {
				return err
			}
			defer func() {
				if finishErr := c.finishEdgeWriteProjectionLocked(owner); finishErr != nil {
					err = errors.Join(err, finishErr)
				}
			}()
		} else if err := c.prepareAddCausalReadsLocked(ctx, items, owner); err != nil {
			return err
		}
	}
	for i, it := range items {
		key := EdgeKey[S]{Tail: it.Tail, Head: it.Head}
		if storedSlots != nil && storedSlots[i] {
			if outcomes[i].Accepted {
				c.recordAppliedEdgeCausalEditLocked(key, owner, owner.causal[key].before)
			}
			continue
		}
		before, ownsFloors, err := c.edgeWritePreimageLocked(key, owner)
		if err != nil {
			return err
		}
		var state causalState
		if ownsFloors {
			state = before.state()
		} else {
			state = c.edgeCausalStateLocked(key.Tail, key.Head)
		}
		if c.edgeAddEffectFromStateLocked(key, it.ContribID, ts, now, state) != appendSource {
			// Fenced by a newer tombstone: this item applies nothing, but the
			// edge may still hold live weight from another contribution. Report
			// that real live sum, the same value the dedup no-op path returns.
			if outcomes != nil {
				outcomes[i].Effective = c.edges.liveSumAt(it.Tail, it.Head, now)
			}
			continue
		}
		applied, eff := c.addEdgeContribHLCModeLocked(it.Tail, it.Head, it.Weight, it.Expiration, it.ContribID, ts, now, it.NoEndpointCreation, revivals, omitted)
		if applied && ownsFloors {
			after := before.withBucket(c.edges.bucket(key.Tail, key.Head))
			c.recordAppliedEdgeCausalEditLocked(key, owner, after)
		}
		if outcomes != nil {
			outcomes[i] = EdgeAddOutcome{Effective: eff, Accepted: applied}
		}
	}
	return nil
}
