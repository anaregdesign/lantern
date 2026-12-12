package graphcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
)

// EdgeAddOutcome is one input's result at this graph cut. A rejected
// contribution still reports its edge's effective weight at that cut.
type EdgeAddOutcome struct {
	Effective float32
	Accepted  bool
}

// EdgeAddOutcomes records one graph decision per input, in request order.
type EdgeAddOutcomes []EdgeAddOutcome

func (results EdgeAddOutcomes) RejectedCount() int {
	n := 0
	for _, result := range results {
		if !result.Accepted {
			n++
		}
	}
	return n
}

// EdgeAddTransaction keeps Add effects hidden until the matching receipt/WAL
// publication commits. Abort restores the exact touched graph and indexes.
type EdgeAddTransaction[S comparable, T any] struct {
	stage            *stagedEdgeAdd[S, T]
	graphFirst       bool
	ordinaryRecovery bool
	stagedMutationLifecycle
}

type edgeAddPlan uint8

const (
	edgeAddAppliedView edgeAddPlan = iota
	edgeAddCommittedView
	edgeAddStoredAppend
	edgeAddStoredAppendBesidePending
	edgeAddStoredAppendOverPending
	edgeAddStoredAppendWithCommittedEndpoints
	edgeAddStoredAppendOnNewBuckets
	edgeAddStoredAppendWithOrdinaryRepair
)

// BeginEdgeAdd stages a locally originated Add batch.
func (c *GraphCache[S, T]) BeginEdgeAdd(
	items []EdgeItem[S],
	ts hlc.Timestamp,
	admission *WriteAdmission,
) (*EdgeAddTransaction[S, T], error) {
	return c.beginEdgeAdd(context.Background(), items, ts, admission, edgeAddAppliedView)
}

// BeginReplicatedEdgeAdd stages an already committed Add batch on a receiver.
func (c *GraphCache[S, T]) BeginReplicatedEdgeAdd(
	items []EdgeItem[S],
	ts hlc.Timestamp,
) (*EdgeAddTransaction[S, T], error) {
	return c.beginEdgeAdd(context.Background(), items, ts, nil, edgeAddAppliedView)
}

// BeginStoredEdgeAdd stages an Add against a clean committed graph. The caller
// holds the publication gate and commits the transaction as the storage row
// writer. Replication supplies nil admission for an already accepted effect.
func (c *GraphCache[S, T]) BeginStoredEdgeAdd(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, admission *WriteAdmission) (*EdgeAddTransaction[S, T], error) {
	return c.beginEdgeAdd(ctx, items, ts, admission, edgeAddCommittedView)
}

// TryStoredEdgeAppend stages new Sources and eligible implicit endpoints
// against a clean committed graph. A nil transaction leaves
// the caller on its normal Add path. The caller holds the publication gate.
func (c *GraphCache[S, T]) TryStoredEdgeAppend(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, admission *WriteAdmission) (*EdgeAddTransaction[S, T], error) {
	if len(items) == 0 {
		return nil, nil
	}
	return c.beginEdgeAdd(ctx, items, ts, admission, edgeAddStoredAppend)
}

// TryStoredEdgeAppendBesidePending stages on a scope proved independent of
// pending Originals by the caller. Only a clean cut can compose a batch of
// endpoint-only effects with other bucket edits.
func (c *GraphCache[S, T]) TryStoredEdgeAppendBesidePending(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, admission *WriteAdmission) (*EdgeAddTransaction[S, T], error) {
	if len(items) == 0 {
		return nil, nil
	}
	return c.beginEdgeAdd(ctx, items, ts, admission, edgeAddStoredAppendBesidePending)
}

// TryStoredEdgeAppendWithScopedRepair stages an independent Append whose
// exact accepted rows can survive a definite WAL refusal. The caller proves
// independence from pending publication owners on the serving cut.
func (c *GraphCache[S, T]) TryStoredEdgeAppendWithScopedRepair(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, admission *WriteAdmission) (*EdgeAddTransaction[S, T], error) {
	tx, err := c.TryStoredEdgeAppendBesidePending(ctx, items, ts, admission)
	if errors.Is(err, ErrStoredVertexPutPreimage) || errors.Is(err, ErrStoredVertexAbsencePending) || errors.Is(err, errStoredEdgeAddNeedsOwner) {
		return nil, nil
	}
	if err != nil || tx == nil {
		return nil, err
	}
	owned := false
	defer func() {
		if !owned {
			tx.Abort()
		}
	}()
	tx.stage.captureStoredEdgeAddOwner()
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	if tx.stage.storedOwner == nil {
		return nil, nil
	}
	owned = true
	return tx, nil
}

// TryStoredEdgeAppendOnNewBuckets stages an implicit Append to new buckets
// when their endpoints are live or absent on the same selected cut. The
// caller proves the scope is independent of pending publication owners.
// A Receipt cut with a detached Reset also requires cold slots for live rows
// and refuses existing buckets before staging.
func (c *GraphCache[S, T]) TryStoredEdgeAppendOnNewBuckets(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp) (*EdgeAddTransaction[S, T], error) {
	if len(items) == 0 {
		return nil, nil
	}
	return c.beginEdgeAdd(ctx, items, ts, nil, edgeAddStoredAppendOnNewBuckets)
}

// TryStoredEdgeAppendWithOrdinaryRepair stages an implicit Append that
// includes settled unprojected headers. The caller excludes pending writes
// to those Edges, their endpoint rows, and their unpublished incidence.
// When allowed by the caller, a definite refusal can retain the Original.
func (c *GraphCache[S, T]) TryStoredEdgeAppendWithOrdinaryRepair(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp) (*EdgeAddTransaction[S, T], error) {
	if len(items) == 0 {
		return nil, nil
	}
	return c.beginEdgeAdd(ctx, items, ts, nil, edgeAddStoredAppendWithOrdinaryRepair)
}

// TryStoredEdgeAppendOverProtectedIncidence stages new buckets whose implicit
// endpoints can borrow incidence from the supplied protected Add Originals.
// The caller holds the serving cut and proves these are all touching owners.
func (c *GraphCache[S, T]) TryStoredEdgeAppendOverProtectedIncidence(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, owners []*StoredEdgeAddOwner[S, T]) (*EdgeAddTransaction[S, T], error) {
	if len(items) == 0 || len(owners) == 0 {
		return nil, nil
	}
	return c.beginEdgeAdd(ctx, items, ts, nil, edgeAddStoredAppendWithOrdinaryRepair, owners...)
}

// TryStoredEdgeBatchAppendOverPending stages a request on clean or owned
// dirty buckets with exact outcomes for live, duplicate and born-expired
// inputs. Protected peer requests can also create a header without endpoint
// edits. Unsupported effects decline the entire request before applying it.
func (c *GraphCache[S, T]) TryStoredEdgeBatchAppendOverPending(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp) (*EdgeAddTransaction[S, T], error) {
	if len(items) == 0 {
		return nil, nil
	}
	return c.beginEdgeAdd(ctx, items, ts, nil, edgeAddStoredAppendOverPending)
}

// TryStoredEdgeBatchAppendOverPendingFromCommittedEndpoints also accepts
// omitted permanent endpoints of existing buckets. The caller holds the
// serving publication cut and has proved that no pending effect changes
// these implicit Add endpoints.
func (c *GraphCache[S, T]) TryStoredEdgeBatchAppendOverPendingFromCommittedEndpoints(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp) (*EdgeAddTransaction[S, T], error) {
	if len(items) == 0 {
		return nil, nil
	}
	return c.beginEdgeAdd(ctx, items, ts, nil, edgeAddStoredAppendWithCommittedEndpoints)
}

func (c *GraphCache[S, T]) beginEdgeAdd(
	ctx context.Context,
	items []EdgeItem[S],
	ts hlc.Timestamp,
	admission *WriteAdmission,
	plan edgeAddPlan,
	owners ...*StoredEdgeAddOwner[S, T],
) (*EdgeAddTransaction[S, T], error) {
	if c.publicationGate == nil {
		return nil, errors.New("graphcache: staged Add requires a publication gate")
	}
	endpointKeys := make([]S, 0, 2*len(items))
	for _, item := range items {
		endpointKeys = append(endpointKeys, item.Tail, item.Head)
	}
	endpointKeys = uniqueVertexKeys(endpointKeys)
	endpoints := make([]VertexItem[S, T], len(endpointKeys))
	indexByKey := make(map[S]int, len(endpointKeys))
	for i, key := range endpointKeys {
		endpoints[i].Key = key
		indexByKey[key] = i
	}

	preparation := c.newSearchPreparation(len(endpoints))
	if preparation != nil {
		c.prepareSearchDocsBounded(endpoints, allVertexIndexes(endpoints), time.Now(), preparation)
	}
	var oldSearch map[S]stagedVertexSearchBefore[T]
	if preparation != nil {
		oldSearch = make(map[S]stagedVertexSearchBefore[T])
	}

	lockState := 0
	var pending *stagedEdgeAdd[S, T]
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
		if pending != nil {
			pending.rollbackEdgesLocked()
			pending.vertex.rollbackLocked()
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
			preparation = c.newSearchPreparation(len(endpoints))
			if preparation == nil {
				oldSearch = nil
			} else {
				oldSearch = make(map[S]stagedVertexSearchBefore[T])
				c.prepareSearchDocsBounded(endpoints, allVertexIndexes(endpoints), time.Now(), preparation)
			}
			continue
		}
		ordinaryRecovery := plan == edgeAddStoredAppendWithOrdinaryRepair
		selectedAppend := plan == edgeAddStoredAppend || plan == edgeAddStoredAppendBesidePending
		storedAppend := selectedAppend || plan == edgeAddStoredAppendOnNewBuckets || ordinaryRecovery
		if c.searchIndex != nil && c.searchIndex.Health() != search.IndexHealthy {
			unlockMu()
			if storedAppend {
				return nil, nil
			}
			return nil, search.ErrIndexIncomplete
		}

		c.publicationGate.Lock()
		lockState = 2
		c.searchCommitMu.Lock()
		lockState = 3
		applicationTime := c.applicationTime()
		stage := &stagedEdgeAdd[S, T]{
			cache:                      c,
			canWriteDormantEndpoints:   storedAppend && c.usesSettledUnprojectedEdgeHeadersLocked(),
			canComposeDormantEndpoints: plan == edgeAddStoredAppend,
		}
		overPending := plan == edgeAddStoredAppendOverPending || plan == edgeAddStoredAppendWithCommittedEndpoints
		graphFirst := storedAppend || overPending
		// An acknowledged Contribution Delete can still own a physical
		// header outside the applied degree until its expired Sources drain.
		settledGraphFirst := selectedAppend && c.storage.readsOmittedVertexSlots() &&
			c.storage.topologyRequired && len(c.storage.contributionEdgeRetirements) == 0
		logicalProtected := (plan == edgeAddCommittedView || settledGraphFirst) && c.supportsStoredProtectedAddEndpointsLocked(items)
		if plan != edgeAddAppliedView && len(items) != 0 {
			var err error
			switch {
			case overPending:
				err = stage.planStoredEdgeAppendOverPending(ctx, items, ts, applicationTime, plan == edgeAddStoredAppendWithCommittedEndpoints)
			case plan == edgeAddStoredAppendOnNewBuckets:
				err = stage.planNewStoredEdgeAppend(ctx, items, endpointKeys, ts, applicationTime)
			case ordinaryRecovery:
				err = stage.planOrdinaryAppendRepair(ctx, items, endpointKeys, ts, applicationTime, owners)
			default:
				err = stage.planStoredEdgeAppend(ctx, items, ts, applicationTime, admission, nil, nil, logicalProtected)
			}
			if err != nil {
				unlockAll()
				return nil, err
			}
		}
		var committed map[S]bool
		if stage.storedAppend != nil {
			committed = stage.storedAppend.endpoints
		} else {
			if overPending || plan == edgeAddStoredAppendOnNewBuckets || ordinaryRecovery {
				// A declined scoped planner owns no endpoint preimage. The
				// caller's remaining route must qualify its own publication.
				unlockAll()
				return nil, nil
			}
			if logicalProtected {
				unlockAll()
				return nil, ErrStoredVertexPutPreimage
			}
			omitted, err := c.prepareOmittedEdgeEndpointsLocked(items)
			if err != nil {
				unlockAll()
				return nil, err
			}
			if err := c.validateEdgeEndpointsFromPlanLocked(items, applicationTime, admission, omitted); err != nil {
				unlockAll()
				return nil, err
			}
			stage.omittedEndpoints = omitted
			if graphFirst {
				unlockAll()
				return nil, nil
			}
		}
		if stage.results == nil {
			stage.floorReads = EdgeAppendsPreservingCausalFloors[S]()
			err := c.prepareAddCausalReadsLocked(ctx, items, &stage.floorReads)
			if err == nil {
				stage.plans, stage.results, err = c.planStagedEdgeAddLocked(items, ts, applicationTime, &stage.floorReads)
			}
			if err != nil {
				unlockAll()
				return nil, err
			}
		}
		finalEndpoints := append([]VertexItem[S, T](nil), endpoints...)
		endpointIndexes := c.stagedEdgeAddEndpointItemsLocked(
			items, stage.results, finalEndpoints, indexByKey, committed, stage.omittedEndpoints, applicationTime,
		)
		if graphFirst && c.searchIndex != nil && len(endpointIndexes) != 0 {
			unlockAll()
			return nil, nil
		}
		touchedVertices := vertexKeysAt(finalEndpoints, endpointIndexes)
		oldMissing := c.missingStagedVertexSearchBeforeLocked(touchedVertices, oldSearch)
		if len(oldMissing) > 0 {
			unlockAll()
			prepareStagedVertexSearchBefore(preparation, oldMissing, oldSearch)
			continue
		}
		searchAfter, err := preparedItemsForIndexesAt(
			finalEndpoints, endpointIndexes, preparation, applicationTime,
		)
		if err != nil {
			unlockAll()
			return nil, err
		}
		searchBefore, err := stagedVertexSearchBeforeItems(
			touchedVertices,
			oldSearch,
			applicationTime,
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

		omittedPreimages := stage.omittedVertexPreimages(touchedVertices)
		vertexStage, err := c.prepareStagedVertexMutationLocked(
			touchedVertices,
			searchBefore,
			searchAfter,
			applicationTime,
			omittedPreimages,
		)
		if err != nil {
			unlockAll()
			return nil, err
		}
		// New edge buckets own dictionary references even when both endpoint
		// vertices were already live, so the rollback journal covers every
		// endpoint rather than only vertices that need revival.
		vertexStage.dict.capture(c.dict, endpointKeys, len(endpointKeys))
		var clocks map[S]hlc.Timestamp
		if stage.storedAppend == nil {
			clocks, err = c.coldVertexClocksLocked(touchedVertices, nil)
			for key, row := range omittedPreimages {
				clocks = retainOmittedEndpointClock(clocks, key, row.meta.HLC)
			}
		} else {
			clocks, err = stage.storedAppendEndpointClocks(vertexStage)
			if graphFirst && errors.Is(err, graphstore.ErrGenerationChanged) {
				unlockAll()
				return nil, nil
			}
		}
		if err != nil {
			unlockAll()
			return nil, err
		}
		if stage.storedAppend != nil {
			vertexStage.bindCheckedVertexPreimages(touchedVertices, omittedPreimages, stage.storedAppend.lineage)
		}
		stage.vertex = vertexStage
		pending = stage
		stage.applyLocked(finalEndpoints, endpointIndexes, clocks)
		lockState = 0
		return &EdgeAddTransaction[S, T]{stage: stage, graphFirst: graphFirst, ordinaryRecovery: ordinaryRecovery}, nil
	}
}

func (s *stagedEdgeAdd[S, T]) planNewStoredEdgeAppend(ctx context.Context, items []EdgeItem[S], endpoints []S, ts hlc.Timestamp, at time.Time) (err error) {
	store := s.cache.storage
	if store == nil || !s.cache.usesSettledUnprojectedEdgeHeadersLocked() {
		return nil
	}
	detached := store.hasDetachedReset.Load()
	if store.receiptVertexHeaders && !detached {
		return nil
	}
	view, err := store.read()
	if err != nil {
		return store.fence(err)
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			err = errors.Join(err, store.fence(closeErr))
		}
	}()
	var detachedEndpoints map[S]storedVertexPhysicalRow
	var vertexPreimages map[S]storedVertexBefore
	if detached {
		detachedEndpoints = make(map[S]storedVertexPhysicalRow, len(endpoints))
		for _, endpoint := range endpoints {
			detachedEndpoints[endpoint] = storedVertexPhysicalRow{}
		}
		if store.detachedResetTouches(func(key S) bool {
			_, found := detachedEndpoints[key]
			return found
		}) {
			return nil
		}
		vertexPreimages = make(map[S]storedVertexBefore, len(endpoints))
	}
	checked := make(map[graphstore.EdgeKey[S]]struct{}, len(items))
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if item.NoEndpointCreation {
			return nil
		}
		key := graphstore.EdgeKey[S]{Tail: item.Tail, Head: item.Head}
		if _, duplicate := checked[key]; duplicate {
			continue
		}
		_, present, err := store.rows.GetEdge(view.Snapshot, view.Generation, key)
		if err != nil {
			return store.fence(err)
		}
		if present {
			if detached && store.receiptVertexHeaders {
				return s.cache.checkExistingAppendWhileResetDetachedLocked(ctx, view, EdgeKey[S](key))
			}
			return nil
		}
		checked[key] = struct{}{}
	}
	for _, endpoint := range endpoints {
		if err := ctx.Err(); err != nil {
			return err
		}
		meta, present, err := store.rows.GetVertexMetadata(view.Snapshot, view.Generation, endpoint)
		if err != nil {
			return store.fence(err)
		}
		kind := s.cache.appliedVertexSlotLocked(endpoint).kind
		if present && (!cache.IsLiveAt(meta.Expiration, at) || store.receiptVertexHeaders && kind != appliedVertexCold) ||
			!present && kind != appliedVertexMissing {
			return nil
		}
		if detached {
			prior, before, err := s.cache.readStoredAppendVertexPreimageLocked(ctx, view, endpoint, meta, present)
			if errors.Is(err, ErrStoredVertexPutPreimage) {
				return nil
			}
			if err != nil {
				return s.cache.onlineStorageError(ctx, err)
			}
			detachedEndpoints[endpoint], vertexPreimages[endpoint] = before, prior
		}
	}
	s.disjointDetachedNewBuckets = detached
	err = s.planStoredEdgeAppend(ctx, items, ts, at, nil, view, vertexPreimages, false)
	if errors.Is(err, ErrStoredVertexPutPreimage) || errors.Is(err, ErrStoredVertexAbsencePending) || errors.Is(err, errStoredEdgeAddNeedsOwner) {
		return nil
	}
	if err == nil && detached && s.storedAppend != nil {
		s.storedAppend.ordinaryRepairEndpoints = detachedEndpoints
	}
	return err
}

const detachedResetAddSourceProbeLimit = 256

// Diagnose corruption in a bounded Source prefix before returning the Reset wait.
func (c *GraphCache[S, T]) checkExistingAppendWhileResetDetachedLocked(ctx context.Context, view *graphstore.ReadView, key EdgeKey[S]) error {
	if err := c.StorageError(); err != nil {
		return err
	}
	if err := c.storage.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
		return c.onlineStorageError(ctx, err)
	}
	header, present, err := c.readSettledUnprojectedEdgeHeaderLocked(ctx, view, key)
	if errors.Is(err, errStoredEdgeAddNeedsOwner) {
		return ErrStoredEdgeAddAwaitingReset
	}
	if err != nil {
		return c.onlineStorageError(ctx, err)
	}
	if !present {
		return c.storage.fence(fmt.Errorf("%w: selected Edge disappeared on its pinned cut", graphstore.ErrInvalidRow))
	}
	remaining := detachedResetAddSourceProbeLimit
	err = c.storage.rows.VisitOrderedEdgeSources(ctx, view, graphstore.EdgeKey[S](key), header, func(graphstore.SourceID, graphstore.Source) error {
		remaining--
		if remaining == 0 {
			return ErrStoredEdgeAddAwaitingReset
		}
		return nil
	})
	if err != nil && err != ErrStoredEdgeAddAwaitingReset {
		return c.onlineStorageError(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return ErrStoredEdgeAddAwaitingReset
}

// Prove the selected Vertex before borrowing its liveness or replacing its
// elapsed row. An omitted endpoint also needs proof of settled incidence.
func (c *GraphCache[S, T]) readStoredAppendVertexPreimageLocked(ctx context.Context, view *graphstore.ReadView,
	key S, meta graphstore.VertexMetadata, present bool,
) (storedVertexBefore, storedVertexPhysicalRow, error) {
	store := c.storage
	slot := c.appliedVertexSlotLocked(key)
	if c.pendingVertexAbsenceLocked(key) != nil || slot.kind == appliedVertexWarm ||
		slot.kind == appliedVertexCold && (!present || !slot.expiration.Equal(meta.Expiration)) {
		return storedVertexBefore{}, storedVertexPhysicalRow{}, ErrStoredVertexPutPreimage
	}
	if !present {
		before, err := store.checkedAbsentEdgeEndpoint(ctx, view, key)
		return before.preimage, before, err
	}
	prior := storedVertexBefore{meta: meta, present: true, omitted: slot.kind == appliedVertexMissing}
	var degree graphstore.TopologyDegree
	if prior.omitted {
		if !store.readsOmittedVertexSlots() || !meta.Expiration.IsZero() && !store.omitsFiniteIsolatedVertices {
			return storedVertexBefore{}, storedVertexPhysicalRow{}, ErrStoredVertexPutPreimage
		}
		incidence := &store.pendingProtectedIncidence
		var err error
		incidence.mu.RLock()
		degree, err = c.settledFiniteVertexWriterDegreeLocked(ctx, view, key, true)
		incidence.mu.RUnlock()
		if err != nil {
			return storedVertexBefore{}, storedVertexPhysicalRow{}, err
		}
		if degree != (graphstore.TopologyDegree{}) {
			if err := c.checkConnectedVertexFloorsOnCutLocked(ctx, view, key); err != nil {
				return storedVertexBefore{}, storedVertexPhysicalRow{}, err
			}
		}
	}
	prior, err := store.readVertexFloors(view.Snapshot, view.Generation, key, prior)
	if err != nil {
		return storedVertexBefore{}, storedVertexPhysicalRow{}, err
	}
	physical, err := store.checkedVertexRowFromMetadata(ctx, view, key, prior)
	if err != nil {
		return storedVertexBefore{}, storedVertexPhysicalRow{}, err
	}
	if prior.omitted {
		if degree != (graphstore.TopologyDegree{}) {
			prior.connected = &storedConnectedVertexPreimage{degree: degree, payload: physical.payload}
		} else if meta.Expiration.IsZero() {
			prior.physicalDegree = &degree
		}
	}
	return prior, physical, nil
}

// Result returns a detached outcome for every input, in request order.
func (tx *EdgeAddTransaction[S, T]) Result() []EdgeAddOutcome {
	return tx.stage.outcomes()
}

// RequiresSearchAdmission distinguishes receipt-backed staging from the
// graph-first contract, which records implicit Vertex changes even when
// Search cannot admit the new documents.
func (tx *EdgeAddTransaction[S, T]) RequiresSearchAdmission() bool { return !tx.graphFirst }

func (s *stagedEdgeAdd[S, T]) outcomes() []EdgeAddOutcome {
	return append([]EdgeAddOutcome{}, s.results...)
}

// Commit publishes the staged state by releasing its visibility locks.
func (tx *EdgeAddTransaction[S, T]) Commit() {
	if tx == nil || tx.closed || !tx.stage.applied {
		panic("graphcache: staged Add committed in invalid state")
	}
	tx.stage.floorReads = AppliedEdgeRemovals[S]{}
	tx.stage.commitProtectedIncidenceLocked()
	tx.stagedMutationLifecycle.commit(tx.stage.vertex.release)
}

// Abort restores the exact pre-Add state and releases the visibility locks.
func (tx *EdgeAddTransaction[S, T]) Abort() {
	if tx == nil || tx.closed {
		return
	}
	// Preserve Edge rollback before entering the Vertex cleanup boundary.
	tx.closed = true
	tx.stage.floorReads = AppliedEdgeRemovals[S]{}
	tx.stage.rollbackEdgesLocked()
	tx.abort(tx.stage.vertex.rollbackLocked, tx.stage.vertex.release)
}
