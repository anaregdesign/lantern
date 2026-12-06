package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
)

// VertexPutStageResult records one disposition per input. Protected origins
// may also request lifecycle reduction evidence at the same application cut.
type VertexPutStageResult struct {
	Outcomes            []PutOutcome
	LifecycleReductions []bool
}

// VertexPutTransaction owns GraphCache visibility locks until Commit or Abort.
// It is single-owner and must not be used concurrently. While open, the caller
// must not invoke another GraphCache method on the same cache. Callers should
// defer Abort immediately after Begin succeeds; Abort is safe after Commit.
type VertexPutTransaction[S comparable, T any] struct {
	stage    *stagedVertexMutation[S, T]
	result   VertexPutStageResult
	terminal *storedVertexTerminalPreimage
	peer     *peerVertexPutStage[S, T]
	stagedMutationLifecycle
}

// BeginVertexPut validates and stages a locally-originated Vertex Put batch.
// When ifAbsent is true, request-order SET NX semantics are evaluated at one
// authoritative application-time sample. Local causal-capacity limits are
// enforced before the staged state is applied.
func (c *GraphCache[S, T]) BeginVertexPut(
	items []VertexItem[S, T], ts hlc.Timestamp, ifAbsent bool,
	admission *WriteAdmission,
) (*VertexPutTransaction[S, T], error) {
	return c.BeginVertexPutContext(context.Background(), items, ts, ifAbsent, admission)
}

// BeginVertexPutContext is BeginVertexPut with cancellation during planning.
func (c *GraphCache[S, T]) BeginVertexPutContext(
	ctx context.Context, items []VertexItem[S, T], ts hlc.Timestamp, ifAbsent bool,
	admission *WriteAdmission,
) (*VertexPutTransaction[S, T], error) {
	return c.beginVertexPut(ctx, items, ts, ifAbsent, true, vertexPreimageExactCommitted, nil, admission)
}

// BeginStoredVertexPutContext stages a local Receipt-profile Put whose
// clean storage cut may have connected Vertex rows without descriptors.
// The publisher excludes unapplied WALs through staging and publication.
func (c *GraphCache[S, T]) BeginStoredVertexPutContext(
	ctx context.Context, items []VertexItem[S, T], ts hlc.Timestamp, ifAbsent bool, admission *WriteAdmission,
) (*VertexPutTransaction[S, T], error) {
	return c.beginVertexPut(ctx, items, ts, ifAbsent, true, vertexPreimageExactConnected, nil, admission)
}

// BeginGraphOnlyVertexPut stages a local Put with checked permanent connected
// preimages. The publisher excludes pending writes that can change those
// Vertex preimages or their incidence.
func (c *GraphCache[S, T]) BeginGraphOnlyVertexPut(
	ctx context.Context, items []VertexItem[S, T], ts hlc.Timestamp, ifAbsent bool, admission *WriteAdmission,
) (*VertexPutTransaction[S, T], error) {
	return c.beginVertexPut(ctx, items, ts, ifAbsent, true, vertexPreimageExactPermanentConnected, nil, admission)
}

// BeginVertexPutInAppliedViewContext stages a local Put against the applied
// graph. The serving publisher uses this view while already-applied peer
// effects wait for their original WAL publication.
func (c *GraphCache[S, T]) BeginVertexPutInAppliedViewContext(ctx context.Context, items []VertexItem[S, T], ts hlc.Timestamp, ifAbsent bool, admission *WriteAdmission) (*VertexPutTransaction[S, T], error) {
	return c.beginVertexPut(ctx, items, ts, ifAbsent, true, vertexPreimageApplied, nil, admission)
}

// BeginReplicatedVertexPut stages an already-committed receiver projection.
// It skips the origin's if-absent and lifecycle policy checks, and does not apply
// local causal-capacity admission limits. Search health, document analysis,
// and aggregate index limits remain fail-closed: receipt staging never returns
// a transaction whose accepted graph effect cannot be represented locally.
// Pass only the origin's accepted live/barrier effects, preserving their order.
func (c *GraphCache[S, T]) BeginReplicatedVertexPut(
	items []VertexItem[S, T], ts hlc.Timestamp,
) (*VertexPutTransaction[S, T], error) {
	return c.BeginReplicatedVertexPutContext(context.Background(), items, ts)
}

// BeginReplicatedVertexPutContext is BeginReplicatedVertexPut with cancellation during planning.
func (c *GraphCache[S, T]) BeginReplicatedVertexPutContext(
	ctx context.Context, items []VertexItem[S, T], ts hlc.Timestamp,
) (*VertexPutTransaction[S, T], error) {
	return c.beginVertexPut(ctx, items, ts, false, false, vertexPreimageCommitted, nil, nil)
}

// BeginStoredReplicatedVertexPutContext checks omitted Vertex preimages in
// the committed storage cut. The receiver must own that cut through staged
// publication. Replica admission and origin decisions are unchanged.
func (c *GraphCache[S, T]) BeginStoredReplicatedVertexPutContext(
	ctx context.Context, items []VertexItem[S, T], ts hlc.Timestamp,
) (*VertexPutTransaction[S, T], error) {
	return c.beginVertexPut(ctx, items, ts, false, false, vertexPreimageExactReceipt, nil, nil)
}

func (c *GraphCache[S, T]) beginVertexPut(
	ctx context.Context, items []VertexItem[S, T], ts hlc.Timestamp, ifAbsent, local bool, view stagedVertexPreimageView,
	mixed *stagedGraphMutation[S, T],
	admission *WriteAdmission,
) (_ *VertexPutTransaction[S, T], err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.publicationGate == nil {
		return nil, errors.New("graphcache: staged Vertex Put requires a publication gate")
	}
	if local {
		for _, item := range items {
			if item.CausalBarrier {
				return nil, errors.New("graphcache: local Vertex Put cannot contain a causal barrier")
			}
		}
	}
	if len(items) == 0 && mixed == nil {
		c.mu.Lock()
		c.publicationGate.Lock()
		c.searchCommitMu.Lock()
		return &VertexPutTransaction[S, T]{
			stage: &stagedVertexMutation[S, T]{cache: c},
			result: VertexPutStageResult{
				Outcomes: []PutOutcome{},
			},
		}, nil
	}

	vertexKeys := vertexItemKeys(items)
	preparation := c.newSearchPreparation(len(items))
	var oldSearch map[S]stagedVertexSearchBefore[T]
	if preparation != nil {
		oldSearch = make(map[S]stagedVertexSearchBefore[T])
	}
	lockState := 0
	var pendingStage *stagedVertexMutation[S, T]
	defer func() {
		if lockState == 0 {
			return
		}
		defer c.mu.Unlock()
		if lockState >= 2 {
			defer c.publicationGate.Unlock()
		}
		if lockState >= 3 {
			defer c.searchCommitMu.Unlock()
		}
		if pendingStage != nil {
			if mixed != nil && mixed.edgeStage != nil {
				mixed.edgeStage.rollbackEdgesLocked()
			}
			pendingStage.rollbackLocked()
		}
	}()
	var mixedCut *graphstore.ReadView
	var mixedStorage *storageResidency[S, T]
	closeMixedCut := func() error {
		if mixedCut == nil {
			return nil
		}
		closeErr := mixedCut.Close()
		mixedCut = nil
		if closeErr != nil {
			return mixedStorage.fence(closeErr)
		}
		return nil
	}
	if mixed != nil && mixed.stored {
		defer func() {
			if closeErr := closeMixedCut(); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}()
	}
	unlockMu := func() {
		lockState = 0
		c.mu.Unlock()
	}
	unlockAll := func() {
		lockState = 0
		c.unlockStagedVertexBegin()
	}

	for {
		if mixed != nil {
			if err := mixed.checkPreparation(); err != nil {
				return nil, err
			}
		}
		c.mu.Lock()
		lockState = 1
		if mixed != nil {
			mixed.lockedAt = time.Now()
			if err := mixed.checkBudget(); err != nil {
				unlockMu()
				return nil, err
			}
		}
		if !c.searchPreparationCurrentLocked(preparation) {
			unlockMu()
			preparation = c.newSearchPreparation(len(items))
			if preparation == nil {
				oldSearch = nil
			} else {
				oldSearch = make(map[S]stagedVertexSearchBefore[T])
			}
			continue
		}
		if c.searchIndex != nil && c.searchIndex.Health() != search.IndexHealthy {
			unlockMu()
			return nil, search.ErrIndexIncomplete
		}

		var cut storedVertexCut
		var capture *storedVertexCut
		if view.exactCommitted() && mixed == nil && c.supportsStagedVertexTerminalLocked() &&
			(local || c.storage.receiptVertexHeaders || view.receiptTopology() && c.usesSettledUnprojectedEdgeHeadersLocked()) {
			capture = &cut
		}
		var before map[S]storedVertexBefore
		if mixed != nil && mixed.stored {
			mixedStorage = c.storage
			mixedCut, before, err = mixed.readStoredPreimagesLocked(c, items)
		} else {
			before, err = c.vertexStagePreimagesLocked(ctx, vertexKeys, view, capture)
		}
		if err != nil {
			unlockMu()
			return nil, err
		}
		applied := c.planStagedVertexPutLocked(items, ts, ifAbsent, time.Now(), nil, before)
		final := finalVertexIndexes(items, applied)
		missing := missingPreparedIndexesAt(preparation, items, final, time.Now())
		oldMissing := c.missingStagedVertexSearchBeforeLocked(vertexKeysAt(items, final), oldSearch)
		if len(missing) > 0 || len(oldMissing) > 0 {
			if err := closeMixedCut(); err != nil {
				return nil, err
			}
			unlockMu()
			if mixed != nil {
				if err := mixed.prepareSearch(items, missing, time.Now(), preparation, oldMissing, oldSearch); err != nil {
					return nil, err
				}
			} else {
				c.prepareSearchDocsBounded(items, missing, time.Now(), preparation)
				prepareStagedVertexSearchBefore(preparation, oldMissing, oldSearch)
			}
			continue
		}

		c.publicationGate.Lock()
		lockState = 2
		c.searchCommitMu.Lock()
		lockState = 3
		if err := ctx.Err(); err != nil {
			unlockAll()
			return nil, err
		}
		applicationTime := c.applicationTime()
		outcomes := make([]PutOutcome, len(items))
		applied = c.planStagedVertexPutLocked(items, ts, ifAbsent, applicationTime, outcomes, before)
		readLifetime := c.vertexLifetimeReaderLocked(before, applicationTime)
		if local {
			if err := validateVertexLifecycle(items, applied, applicationTime, false, readLifetime, admission); err != nil {
				unlockAll()
				return nil, err
			}
		}
		if local && ts != (hlc.Timestamp{}) {
			keys := vertexKeysAt(items, applied)
			if err := c.checkVertexCausalCapacityLocked(keys, before); err != nil {
				unlockAll()
				return nil, err
			}
		}
		if len(applied) == 0 && mixed == nil {
			stage := &stagedVertexMutation[S, T]{cache: c}
			lockState = 0
			return &VertexPutTransaction[S, T]{
				stage: stage,
				result: VertexPutStageResult{
					Outcomes: outcomes,
				},
			}, nil
		}

		final = finalVertexIndexes(items, applied)
		missing = missingPreparedIndexesAt(preparation, items, final, applicationTime)
		oldMissing = c.missingStagedVertexSearchBeforeLocked(vertexKeysAt(items, final), oldSearch)
		if len(missing) > 0 || len(oldMissing) > 0 {
			if err := closeMixedCut(); err != nil {
				return nil, err
			}
			unlockAll()
			if mixed != nil {
				if err := mixed.prepareSearch(items, missing, applicationTime, preparation, oldMissing, oldSearch); err != nil {
					return nil, err
				}
			} else {
				c.prepareSearchDocsBounded(items, missing, applicationTime, preparation)
				prepareStagedVertexSearchBefore(preparation, oldMissing, oldSearch)
			}
			continue
		}

		searchAfter, err := preparedItemsForIndexesAt(items, final, preparation, applicationTime)
		if err != nil {
			unlockAll()
			return nil, err
		}
		searchBefore, err := stagedVertexSearchBeforeItems(
			vertexKeysAt(items, final), oldSearch, applicationTime,
		)
		if err != nil {
			unlockAll()
			return nil, err
		}
		if c.searchIndex != nil {
			if err := c.searchIndex.ValidateManyPreparedAt(searchAfter, applicationTime); err != nil {
				unlockAll()
				return nil, err
			}
		}

		var reductions []bool
		if local {
			reductions = vertexLifecycleReductions(items, applied, applicationTime, readLifetime, admission)
		}
		stage, err := c.prepareStagedVertexMutationLocked(
			vertexKeysAt(items, applied), searchBefore, searchAfter, applicationTime, before,
		)
		if err != nil {
			unlockAll()
			return nil, err
		}
		if mixed != nil {
			if err := mixed.prepareLocked(c, items, applied, outcomes, stage, ts, local, mixedCut, before); err != nil {
				unlockAll()
				return nil, err
			}
		}
		if err := closeMixedCut(); err != nil {
			return nil, err
		}
		pendingStage = stage
		var terminal *storedVertexTerminalPreimage
		if capture != nil && (c.storage.omitsPermanentIsolatedVertices || hasTerminalVertexPut(applied, outcomes)) {
			stage.bindCheckedVertexPreimages(stage.keys, before, cut.lineage)
			if local {
				terminal = stage.storedTerminalPreimage(cut, before, graphstore.Floor{HLC: ts})
			}
		}
		stage.applyPutLocked(items, applied, outcomes, ts, before)
		if mixed != nil {
			mixed.edgeStage.applyOnlyEdgesLocked()
			if err := mixed.checkBudget(); err != nil {
				return nil, err
			}
		}
		lockState = 0
		return &VertexPutTransaction[S, T]{
			stage:    stage,
			terminal: terminal,
			result: VertexPutStageResult{
				Outcomes:            outcomes,
				LifecycleReductions: reductions,
			},
		}, nil
	}
}

func hasTerminalVertexPut(applied []int, outcomes []PutOutcome) bool {
	for _, index := range applied {
		if outcomes[index] == PutOutcomeExpired {
			return true
		}
	}
	return false
}

func (c *GraphCache[S, T]) planStagedVertexPutLocked(
	items []VertexItem[S, T], ts hlc.Timestamp, ifAbsent bool, now time.Time, outcomes []PutOutcome, before map[S]storedVertexBefore,
) []int {
	if ifAbsent {
		_, applied, _ := c.planVerticesIfAbsentLocked(items, ts, true, now, outcomes, before)
		return applied
	}
	applied, _ := c.planVertexPutsLocked(items, ts, before, now, outcomes)
	return applied
}

// Result returns detached request-aligned Put dispositions and any captured lifecycle evidence.
func (tx *VertexPutTransaction[S, T]) Result() VertexPutStageResult {
	return VertexPutStageResult{
		Outcomes:            append([]PutOutcome{}, tx.result.Outcomes...),
		LifecycleReductions: append([]bool(nil), tx.result.LifecycleReductions...),
	}
}

// Commit publishes the staged Put by releasing its visibility locks.
func (tx *VertexPutTransaction[S, T]) Commit() {
	if tx.closed {
		panic("graphcache: staged Vertex Put committed after close")
	}
	tx.stagedMutationLifecycle.commit(tx.stage.release)
}

// Abort restores the exact pre-Begin logical state and releases the visibility
// locks. It is idempotent so it can be deferred by the caller.
func (tx *VertexPutTransaction[S, T]) Abort() {
	if tx == nil || tx.closed {
		return
	}
	tx.abort(tx.stage.rollbackLocked, tx.stage.release)
}

// IndexedVertexDelete identifies one causally admitted Delete request item.
// Accepted absent keys and duplicate positions remain distinct and ordered.
type IndexedVertexDelete[S comparable] = IndexedDelete[S]

// VertexDeleteTransaction owns GraphCache visibility locks until Commit or
// Abort. Its ownership and close behavior match EdgeDeleteTransaction.
type VertexDeleteTransaction[S comparable, T any] struct {
	stage    *stagedVertexMutation[S, T]
	result   DeleteOutcomes
	terminal *storedVertexTerminalPreimage
	stagedMutationLifecycle
}

// BeginVertexDelete validates and stages a locally-originated exact Vertex
// Delete batch, enforcing local causal-capacity limits before publication.
func (c *GraphCache[S, T]) BeginVertexDelete(
	keys []S, ts hlc.Timestamp, expiration time.Time,
) (*VertexDeleteTransaction[S, T], error) {
	return c.BeginVertexDeleteContext(context.Background(), keys, ts, expiration)
}

// BeginVertexDeleteContext is BeginVertexDelete with cancellation during planning.
func (c *GraphCache[S, T]) BeginVertexDeleteContext(
	ctx context.Context, keys []S, ts hlc.Timestamp, expiration time.Time,
) (*VertexDeleteTransaction[S, T], error) {
	return c.beginVertexDelete(ctx, keys, ts, expiration, true, false, vertexPreimageExactCommitted)
}

// BeginStoredVertexDeleteContext stages a local Receipt Delete using the
// exact selected topology. The publisher owns the clean cut through WAL.
func (c *GraphCache[S, T]) BeginStoredVertexDeleteContext(
	ctx context.Context, keys []S, ts hlc.Timestamp, expiration time.Time,
) (*VertexDeleteTransaction[S, T], error) {
	return c.beginVertexDelete(ctx, keys, ts, expiration, true, false, vertexPreimageExactReceipt)
}

// BeginStoredVertexDeleteWithoutTombstones stages an unconditional local
// Delete. The caller owns a clean serving cut and preserves the original WAL
// owner if a definite write rejection leaves its graph change applied.
func (c *GraphCache[S, T]) BeginStoredVertexDeleteWithoutTombstones(
	ctx context.Context, keys []S,
) (*VertexDeleteTransaction[S, T], error) {
	return c.beginVertexDelete(ctx, keys, hlc.Timestamp{}, time.Time{}, false, true, vertexPreimageExactCommitted)
}

// BeginStoredReceiptVertexDeleteWithoutTombstones stages an unconditional
// Receipt-profile Delete from its exact selected topology. The caller owns
// the clean serving cut through WAL publication.
func (c *GraphCache[S, T]) BeginStoredReceiptVertexDeleteWithoutTombstones(
	ctx context.Context, keys []S,
) (*VertexDeleteTransaction[S, T], error) {
	return c.beginVertexDelete(ctx, keys, hlc.Timestamp{}, time.Time{}, false, true, vertexPreimageExactReceipt)
}

// BeginGraphOnlyVertexDelete stages an exact local Delete with checked
// permanent connected preimages. The publisher excludes pending Vertex writes
// and incident Edge effects.
// With zero expiration it stages the ordinary floor-free Delete.
func (c *GraphCache[S, T]) BeginGraphOnlyVertexDelete(
	ctx context.Context, keys []S, ts hlc.Timestamp, expiration time.Time,
) (*VertexDeleteTransaction[S, T], error) {
	withoutTombstones := expiration.IsZero()
	if withoutTombstones {
		ts = hlc.Timestamp{}
	}
	return c.beginVertexDelete(ctx, keys, ts, expiration, !withoutTombstones, withoutTombstones, vertexPreimageExactPermanentConnected)
}

// BeginVertexDeleteInAppliedViewContext stages an exact local Delete against
// the graph-applied state while the publication owner has pending WAL work.
// The owner must serialize the stage and WAL attempt with that pending work.
func (c *GraphCache[S, T]) BeginVertexDeleteInAppliedViewContext(
	ctx context.Context, keys []S, ts hlc.Timestamp, expiration time.Time,
) (*VertexDeleteTransaction[S, T], error) {
	return c.beginVertexDelete(ctx, keys, ts, expiration, true, false, vertexPreimageApplied)
}

// BeginReplicatedVertexDelete stages a certified remote exact Delete without
// applying local causal-capacity limits. Unlike legacy graph-first convergence,
// receipt staging remains fail-closed when the search index is incomplete or
// the prior document cannot be analyzed for exact rollback.
func (c *GraphCache[S, T]) BeginReplicatedVertexDelete(
	keys []S, ts hlc.Timestamp, expiration time.Time,
) (*VertexDeleteTransaction[S, T], error) {
	return c.BeginReplicatedVertexDeleteContext(context.Background(), keys, ts, expiration)
}

// BeginReplicatedVertexDeleteContext is BeginReplicatedVertexDelete with cancellation during planning.
func (c *GraphCache[S, T]) BeginReplicatedVertexDeleteContext(
	ctx context.Context, keys []S, ts hlc.Timestamp, expiration time.Time,
) (*VertexDeleteTransaction[S, T], error) {
	return c.beginVertexDelete(ctx, keys, ts, expiration, false, false, vertexPreimageCommitted)
}

// BeginStoredReplicatedVertexDeleteContext checks omitted Vertex preimages in
// the committed storage cut. The receiver must own that cut through staged
// publication. Replica admission and origin decisions are unchanged.
func (c *GraphCache[S, T]) BeginStoredReplicatedVertexDeleteContext(
	ctx context.Context, keys []S, ts hlc.Timestamp, expiration time.Time,
) (*VertexDeleteTransaction[S, T], error) {
	return c.beginVertexDelete(ctx, keys, ts, expiration, false, false, vertexPreimageExactReceipt)
}

func (c *GraphCache[S, T]) beginVertexDelete(
	ctx context.Context, keys []S, ts hlc.Timestamp, expiration time.Time, strict, withoutTombstones bool, view stagedVertexPreimageView,
) (*VertexDeleteTransaction[S, T], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.publicationGate == nil {
		return nil, errors.New("graphcache: staged Vertex Delete requires a publication gate")
	}
	if len(keys) == 0 {
		c.mu.Lock()
		c.publicationGate.Lock()
		c.searchCommitMu.Lock()
		return &VertexDeleteTransaction[S, T]{
			stage:  &stagedVertexMutation[S, T]{cache: c},
			result: DeleteOutcomes{},
		}, nil
	}

	preparation := c.newSearchPreparation(0)
	var oldSearch map[S]stagedVertexSearchBefore[T]
	if preparation != nil {
		oldSearch = make(map[S]stagedVertexSearchBefore[T])
	}
	lockState := 0
	var pendingStage *stagedVertexMutation[S, T]
	defer func() {
		if lockState == 0 {
			return
		}
		defer c.mu.Unlock()
		if lockState >= 2 {
			defer c.publicationGate.Unlock()
		}
		if lockState >= 3 {
			defer c.searchCommitMu.Unlock()
		}
		if pendingStage != nil {
			pendingStage.rollbackLocked()
		}
	}()
	unlockMu := func() {
		lockState = 0
		c.mu.Unlock()
	}
	unlockAll := func() {
		lockState = 0
		c.unlockStagedVertexBegin()
	}
	for {
		c.mu.Lock()
		lockState = 1
		if !c.searchPreparationCurrentLocked(preparation) {
			unlockMu()
			preparation = c.newSearchPreparation(0)
			if preparation == nil {
				oldSearch = nil
			} else {
				oldSearch = make(map[S]stagedVertexSearchBefore[T])
			}
			continue
		}
		if c.searchIndex != nil && c.searchIndex.Health() != search.IndexHealthy {
			unlockMu()
			return nil, search.ErrIndexIncomplete
		}

		var cut storedVertexCut
		var capture *storedVertexCut
		exactTerminal := view.exactCommitted() && c.supportsStagedVertexTerminalLocked()
		captureTerminal := exactTerminal && strict && !expiration.IsZero() ||
			withoutTombstones && c.storage != nil && c.storage.omitsPermanentIsolatedVertices
		if captureTerminal || exactTerminal &&
			(c.storage.receiptVertexHeaders || view.receiptTopology() && c.usesSettledUnprojectedEdgeHeadersLocked()) {
			capture = &cut
		}
		before, err := c.vertexStagePreimagesLocked(ctx, keys, view, capture)
		if err != nil {
			unlockMu()
			return nil, err
		}
		_, acceptedIndexes := c.planExactVertexDeleteLocked(keys, ts, before, withoutTombstones, c.applicationTime())
		acceptedKeys := vertexKeysAtIndexes(keys, acceptedIndexes)
		oldMissing := c.missingStagedVertexSearchBeforeLocked(acceptedKeys, oldSearch)
		if len(oldMissing) > 0 {
			unlockMu()
			prepareStagedVertexSearchBefore(preparation, oldMissing, oldSearch)
			continue
		}

		c.publicationGate.Lock()
		lockState = 2
		c.searchCommitMu.Lock()
		lockState = 3
		if err := ctx.Err(); err != nil {
			unlockAll()
			return nil, err
		}
		applicationTime := c.applicationTime()
		outcomes, acceptedIndexes := c.planExactVertexDeleteLocked(keys, ts, before, withoutTombstones, applicationTime)
		acceptedKeys = vertexKeysAtIndexes(keys, acceptedIndexes)
		if strict && ts != (hlc.Timestamp{}) {
			if err := c.checkVertexCausalCapacityLocked(acceptedKeys, before); err != nil {
				unlockAll()
				return nil, err
			}
		}
		if len(acceptedIndexes) == 0 {
			lockState = 0
			return &VertexDeleteTransaction[S, T]{
				stage:  &stagedVertexMutation[S, T]{cache: c},
				result: outcomes,
			}, nil
		}

		oldMissing = c.missingStagedVertexSearchBeforeLocked(acceptedKeys, oldSearch)
		if len(oldMissing) > 0 {
			unlockAll()
			prepareStagedVertexSearchBefore(preparation, oldMissing, oldSearch)
			continue
		}
		searchBefore, err := stagedVertexSearchBeforeItems(
			acceptedKeys, oldSearch, applicationTime,
		)
		if err != nil {
			unlockAll()
			return nil, err
		}
		searchAfter := stagedVertexSearchDeletes(acceptedKeys, c.searchIndex != nil)
		if c.searchIndex != nil {
			if err := c.searchIndex.ValidateManyPreparedAt(searchAfter, applicationTime); err != nil {
				unlockAll()
				return nil, err
			}
		}

		stage, err := c.prepareStagedVertexMutationLocked(
			acceptedKeys, searchBefore, searchAfter, applicationTime, before,
		)
		if err != nil {
			unlockAll()
			return nil, err
		}
		pendingStage = stage
		var terminal *storedVertexTerminalPreimage
		if capture != nil {
			stage.bindCheckedVertexPreimages(stage.keys, before, cut.lineage)
			if captureTerminal {
				terminal = stage.storedTerminalPreimage(cut, before, graphstore.Floor{HLC: ts, Expiration: expiration})
			}
		}
		if withoutTombstones {
			owner, err := c.prepareStoredVertexAbsenceLocked(ctx, acceptedKeys, before, capture)
			if err != nil {
				unlockAll()
				return nil, err
			}
			if err := stage.applyStoredAbsenceLocked(owner); err != nil {
				unlockAll()
				return nil, err
			}
		} else {
			stage.applyDeleteLocked(keys, acceptedIndexes, ts, expiration, before)
		}
		lockState = 0
		return &VertexDeleteTransaction[S, T]{
			stage:    stage,
			result:   outcomes,
			terminal: terminal,
		}, nil
	}
}

func (c *GraphCache[S, T]) planExactVertexDeleteLocked(
	keys []S, ts hlc.Timestamp, before map[S]storedVertexBefore, withoutTombstones bool, now time.Time,
) (outcomes DeleteOutcomes, accepted []int) {
	outcomes = make(DeleteOutcomes, len(keys))
	accepted = make([]int, 0, len(keys))
	present := make(map[S]bool, len(keys))
	for _, key := range keys {
		if _, seen := present[key]; seen {
			continue
		}
		if before != nil {
			present[key] = before[key].present
		} else {
			_, _, present[key], _ = c.vertices.PeekResident(key)
		}
	}
	for i, key := range keys {
		if !withoutTombstones && c.vertexStateAtCut(key, before).transition(deleteWrite, ts, now) != installDelete {
			continue
		}
		accepted = append(accepted, i)
		outcomes[i] = DeleteOutcome{Accepted: true, Existed: present[key]}
		present[key] = false
	}
	return outcomes, accepted
}

// StoredAbsence returns the row owner for an accepted floor-free staged Delete.
func (tx *VertexDeleteTransaction[S, T]) StoredAbsence() *StoredVertexAbsence[S, T] {
	return tx.stage.absence
}

// Result returns detached request-aligned acceptance and existence observations.
func (tx *VertexDeleteTransaction[S, T]) Result() DeleteOutcomes {
	return append(DeleteOutcomes{}, tx.result...)
}

// Commit publishes the staged Delete by releasing its visibility locks.
func (tx *VertexDeleteTransaction[S, T]) Commit() {
	if tx.closed {
		panic("graphcache: staged Vertex Delete committed after close")
	}
	tx.stagedMutationLifecycle.commit(tx.stage.release)
}

// Abort restores the exact pre-Begin logical state and releases the visibility
// locks. It is idempotent so it can be deferred by the caller.
func (tx *VertexDeleteTransaction[S, T]) Abort() {
	if tx == nil || tx.closed {
		return
	}
	tx.abort(tx.stage.rollbackLocked, tx.stage.release)
}
