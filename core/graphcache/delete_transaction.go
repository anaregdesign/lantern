package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
)

// DeleteOutcome describes exactly one original position. An absent row may
// still accept a causal tombstone. A superseded delete has neither bit.
type DeleteOutcome struct{ Accepted, Existed bool }
type DeleteOutcomes []DeleteOutcome

func (rows DeleteOutcomes) Existed() []bool {
	if rows == nil {
		return nil
	}
	existed := make([]bool, len(rows))
	for i, row := range rows {
		existed[i] = row.Existed
	}
	return existed
}

func (rows DeleteOutcomes) acceptedCount() int {
	n := 0
	for _, row := range rows {
		if row.Accepted {
			n++
		}
	}
	return n
}

func (rows DeleteOutcomes) AcceptedIndexes() []int {
	if rows == nil {
		return nil
	}
	indexes := make([]int, 0, rows.acceptedCount())
	for i, row := range rows {
		if row.Accepted {
			indexes = append(indexes, i)
		}
	}
	return indexes
}

// IndexedDelete binds accepted positions to the original keys when building
// durable effects. Repeated keys retain their separate request positions.
type IndexedDelete[K comparable] struct {
	Index int
	Key   K
}
type IndexedEdgeDelete[S comparable] = IndexedDelete[EdgeKey[S]]

func AcceptedDeletes[K comparable](keys []K, rows DeleteOutcomes) []IndexedDelete[K] {
	accepted := make([]IndexedDelete[K], 0, rows.acceptedCount())
	for i, row := range rows {
		if row.Accepted {
			accepted = append(accepted, IndexedDelete[K]{Index: i, Key: keys[i]})
		}
	}
	return accepted
}

// EdgeDeleteTransaction owns both GraphCache visibility locks until Commit or
// Abort. It is single-owner and must not be used concurrently. While open, the
// caller must not invoke another GraphCache method on the same cache. Callers
// should defer Abort immediately after Begin or Prepare succeeds; Abort is safe
// after Commit.
//
// This is only an in-memory graph primitive. The enclosing server must hold
// its receipt/log/Snapshot publication cut across the WAL transaction, and
// must fail closed on an ambiguous WAL result rather than treating Abort as
// evidence that the durable envelope did not commit.
type EdgeDeleteTransaction[S comparable, T any] struct {
	stage *stagedEdgeDelete[S, T]
	stagedMutationLifecycle
}

// BeginEdgeDelete validates, stages, and hides an Edge Delete batch while the
// caller commits the matching envelope elsewhere. Every fallible graph/index
// change occurs before it returns. A definite external abort calls Abort; a
// successful external commit calls Commit. An ordinary NewGraphCache has no
// staging gate and returns an error here.
func (c *GraphCache[S, T]) BeginEdgeDelete(
	keys []EdgeKey[S], ts hlc.Timestamp, expiration time.Time,
) (*EdgeDeleteTransaction[S, T], error) {
	tx, err := c.PrepareEdgeDelete(keys, ts, expiration)
	if err != nil {
		return nil, err
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			tx.Abort()
			panic(recovered)
		}
	}()
	tx.Apply()
	return tx, nil
}

// BeginReplicatedEdgeDelete stages a certified remote Delete without applying
// local causal-metadata admission limits. A follower must converge on an
// already-committed effect even when its own configured budget is full. The
// caller still owns the same external WAL/publication obligations as
// BeginEdgeDelete.
func (c *GraphCache[S, T]) BeginReplicatedEdgeDelete(
	keys []EdgeKey[S], ts hlc.Timestamp, expiration time.Time,
) (*EdgeDeleteTransaction[S, T], error) {
	tx, err := c.PrepareReplicatedEdgeDelete(keys, ts, expiration)
	if err != nil {
		return nil, err
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			tx.Abort()
			panic(recovered)
		}
	}()
	tx.Apply()
	return tx, nil
}

// PrepareEdgeDelete computes the exact accepted projection and captures all
// rollback state without applying a graph, index, dictionary, tombstone, or
// causal mutation. The returned transaction keeps both visibility locks until
// Apply followed by Commit, or Abort. This lets an enclosing durable
// coordinator finish capacity and WAL-representability admission first.
func (c *GraphCache[S, T]) PrepareEdgeDelete(
	keys []EdgeKey[S], ts hlc.Timestamp, expiration time.Time,
) (*EdgeDeleteTransaction[S, T], error) {
	return c.prepareEdgeDelete(context.Background(), keys, ts, expiration, true, false)
}

// PrepareReplicatedEdgeDelete is the non-applying counterpart to
// BeginReplicatedEdgeDelete.
func (c *GraphCache[S, T]) PrepareReplicatedEdgeDelete(
	keys []EdgeKey[S], ts hlc.Timestamp, expiration time.Time,
) (*EdgeDeleteTransaction[S, T], error) {
	return c.prepareEdgeDelete(context.Background(), keys, ts, expiration, false, false)
}

// PrepareStoredEdgeDelete plans an exact Delete from a clean, committed graph
// cut. Local mutations enforce the caller's admission quota. Replica effects
// retain their previously granted admission.
func (c *GraphCache[S, T]) PrepareStoredEdgeDelete(ctx context.Context, keys []EdgeKey[S], ts hlc.Timestamp, expiration time.Time, local bool) (*EdgeDeleteTransaction[S, T], error) {
	return c.prepareEdgeDelete(ctx, keys, ts, expiration, local, true)
}

func (c *GraphCache[S, T]) prepareEdgeDelete(
	ctx context.Context, keys []EdgeKey[S], ts hlc.Timestamp, expiration time.Time, strict, stored bool,
) (*EdgeDeleteTransaction[S, T], error) {
	if c.publicationGate == nil {
		return nil, errors.New("graphcache: staged Delete requires a publication gate")
	}
	// A user-supplied projection may call a point reader. Capture the stable
	// init-time extractor, then execute it before taking either exclusive lock.
	c.mu.RLock()
	extract := c.prefixExtract
	c.mu.RUnlock()
	var projected map[EdgeKey[S]]string
	if extract != nil {
		projected = make(map[EdgeKey[S]]string, len(keys))
		for _, key := range keys {
			projected[key] = extract(key.Head)
		}
	}

	c.mu.Lock()
	c.publicationGate.Lock()
	owned := true
	var stage *stagedEdgeDelete[S, T]
	defer func() {
		if !owned {
			return
		}
		defer c.mu.Unlock()
		defer c.publicationGate.Unlock()
		if stage != nil {
			stage.rollbackLocked()
		}
	}()
	var err error
	stage, err = c.prepareStagedEdgeDeleteLockedWithCapacity(ctx, keys, ts, expiration, c.applicationTime(), projected, strict, stored)
	if err != nil {
		return nil, err
	}
	tx := &EdgeDeleteTransaction[S, T]{stage: stage}
	owned = false
	return tx, nil
}

// Result returns detached request-aligned acceptance and existence observations. Call it before the external WAL commit when
// building the envelope; changing its slices cannot change the staged graph.
func (tx *EdgeDeleteTransaction[S, T]) Result() DeleteOutcomes {
	return append(DeleteOutcomes{}, tx.stage.outcomes...)
}

// Apply performs the prepared in-memory transition while both visibility locks
// remain held. Preparation performed every fallible admission check; Apply is
// called only after the enclosing receipt and WAL envelope have been admitted.
func (tx *EdgeDeleteTransaction[S, T]) Apply() {
	if tx == nil || tx.closed || tx.stage.applied {
		panic("graphcache: staged Delete applied in invalid state")
	}
	tx.stage.applyLocked()
}

// Commit publishes an already staged Delete by releasing its visibility
// locks. It performs no graph mutation or allocation after the WAL commit.
func (tx *EdgeDeleteTransaction[S, T]) Commit() {
	if tx.closed || !tx.stage.applied {
		panic("graphcache: staged Delete committed after close")
	}
	defer tx.stage.releaseEdit()
	tx.stagedMutationLifecycle.commit(tx.stage.cache.releaseStagedEdges)
}

// Abort restores the exact pre-Begin graph/index/causal state, then releases
// both visibility locks. It is idempotent so it can be deferred by the caller.
func (tx *EdgeDeleteTransaction[S, T]) Abort() {
	if tx == nil || tx.closed {
		return
	}
	defer tx.stage.releaseEdit()
	tx.stagedMutationLifecycle.abort(tx.stage.rollbackLocked, tx.stage.cache.releaseStagedEdges)
}

// Only the immutable request outcomes remain observable after close.
func (s *stagedEdgeDelete[S, T]) releaseEdit() {
	s.stored = nil
	s.plans = nil
	s.accepted = nil
	s.undo = stagedEdgeDeleteUndo[S]{}
	s.cache = nil
}
