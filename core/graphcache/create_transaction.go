package graphcache

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// CreateOutcome describes an existing-endpoints-only conditional Edge create.
// It never contains an existing Edge's value, expiration or contribution IDs.
type CreateOutcome uint8

const (
	CreateOutcomeCreatedAndLive CreateOutcome = iota + 1
	CreateOutcomeEdgeExists
	CreateOutcomeEndpointNotLive
	CreateOutcomeExpired
)

// ErrEdgeCreateSourceWork refuses an unbounded Source absence proof before selection.
var ErrEdgeCreateSourceWork = errors.New("graphcache: Edge Create Source work limit exceeded")

const defaultEdgeCreateSourceWork = 1_000_000

// EdgeCreateTransaction owns aggregate and point-read visibility until the
// enclosing publication commits or definitely aborts. This local primitive
// provides no distributed absence proof. While open, its owner must not call
// any other GraphCache method on this cache.
type EdgeCreateTransaction[S comparable, T any] struct {
	cache       *GraphCache[S, T]
	stage       *stagedEdgeAdd[S, T]
	dict        stagedVertexDictionaryUndo[S]
	result      []CreateOutcome
	cut         *storedEdgeCreateCut
	retirements map[EdgeKey[S]]*graphstore.MaskedEdgeSourceRetirement[S]

	usageCount int
	usageBytes uint64
	highWater  int
	bytesHigh  uint64
	release    func()
	stagedMutationLifecycle
}

type storedEdgeCreateCut struct {
	generation        uint64
	revision          uint64
	topologyLineage   uint64
	unprojectedBefore int
	sources           []graphstore.SourceEntry
}

// BeginEdgeCreate checks input TTL, both endpoint liveness and absence at one
// application-time sample under the final graph lock. Any unexpired existing
// contribution collides, including a zero aggregate. Only Edge buckets and
// their indexes change; endpoint values, lifetimes and search docs are untouched.
// A zero Source work limit uses the finite default for the complete batch.
func (c *GraphCache[S, T]) BeginEdgeCreate(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, sourceWorkLimit uint64) (*EdgeCreateTransaction[S, T], error) {
	return c.beginEdgeCreate(ctx, items, ts, sourceWorkLimit, false)
}

// BeginEdgeCreateReplay restores only previously accepted local effects. TTL
// expiration, missing endpoints or newer causal floors may suppress visibility;
// no endpoint is fabricated and a live collision still fails closed.
func (c *GraphCache[S, T]) BeginEdgeCreateReplay(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp) (*EdgeCreateTransaction[S, T], error) {
	return c.beginEdgeCreate(ctx, items, ts, defaultEdgeCreateSourceWork, true)
}

func (c *GraphCache[S, T]) beginEdgeCreate(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, sourceWorkLimit uint64, replay bool) (*EdgeCreateTransaction[S, T], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.publicationGate == nil {
		return nil, errors.New("graphcache: staged Create requires a publication gate")
	}
	for _, item := range items {
		if item.Weight == 0 || math.IsNaN(float64(item.Weight)) || math.IsInf(float64(item.Weight), 0) || !item.ContribID.IsZero() {
			return nil, errors.New("graphcache: Create requires finite nonzero weights and no contribution identity")
		}
	}
	c.mu.Lock()
	c.publicationGate.Lock()
	owned := true
	release := c.releaseStagedEdges
	var tx *EdgeCreateTransaction[S, T]
	defer func() {
		if owned {
			defer release()
			if tx != nil {
				tx.rollbackLocked()
			}
		}
	}()
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stored := c.readsCertifiedServingEdgeFloorsLocked()
	if stored {
		resumeReclaim := c.storage.db.DeferSourceReclaim()
		release = func() {
			defer c.releaseStagedEdges()
			resumeReclaim()
		}
	}
	now := c.applicationTime()
	candidate := &EdgeCreateTransaction[S, T]{
		cache: c, stage: &stagedEdgeAdd[S, T]{cache: c}, result: make([]CreateOutcome, len(items)),
		usageCount: c.edgeCausalIdentityCount, usageBytes: c.edgeCausalUsageBytes,
		highWater: c.edgeCausalHighWater, bytesHigh: c.edgeCausalBytesHighWater, release: release,
	}
	if sourceWorkLimit == 0 {
		sourceWorkLimit = defaultEdgeCreateSourceWork
	}
	admitSource := func(int) error {
		if sourceWorkLimit == 0 {
			return ErrEdgeCreateSourceWork
		}
		sourceWorkLimit--
		return nil
	}
	if stored {
		err := c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
			if err := c.storage.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
				return c.onlineStorageError(ctx, err)
			}
			if err := c.checkAppliedVertexTombstoneWitness(ctx, view); err != nil {
				return err
			}
			candidate.cut = &storedEdgeCreateCut{generation: view.Generation, revision: view.Revision}
			if c.usesSettledUnprojectedEdgeHeadersLocked() {
				if view.Lineage() != c.storage.settledEdgeHeaderLineage {
					return graphstore.ErrGenerationChanged
				}
				candidate.cut.topologyLineage = view.Lineage()
				candidate.cut.unprojectedBefore = c.storage.unprojectedEdgeCount
			}
			return candidate.planLocked(ctx, view, items, ts, now, replay, admitSource)
		})
		if err != nil {
			return nil, err
		}
	} else {
		if c.edgeBarrierProjectionOmittedLocked() {
			return nil, errStoredEdgeAddNeedsOwner
		}
		if err := candidate.planLocked(ctx, nil, items, ts, now, replay, admitSource); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	keys := make([]S, 0, 2*len(candidate.stage.plans))
	var promoting int
	for _, plan := range candidate.stage.plans {
		keys = append(keys, plan.key.Tail, plan.key.Head)
		if candidate.ownsSettledTopology() {
			candidate.cut.sources = append(candidate.cut.sources, plan.after.values[0].sourceEntry())
			if plan.before == nil && plan.causalBefore.present {
				promoting++
			}
		}
	}
	if err := c.checkUnprojectedEdgeRetirementsLocked(promoting); err != nil {
		return nil, c.storage.fence(err)
	}
	candidate.dict.capture(c.dict, uniqueVertexKeys(keys), len(keys))
	tx = candidate
	tx.stage.applyOnlyEdgesLocked()
	if promoting != 0 {
		c.storage.unprojectedEdgeCount -= promoting
	}
	for _, plan := range tx.stage.plans {
		if tx.cut == nil {
			c.updateEdgeWatermarkUsageLocked(plan.key, plan.before.lastPutTimestamp(), ts)
			continue
		}
		before := plan.causalBefore
		c.updateEdgeCausalIdentityLocked(plan.key, before.state().hasEdgeCausalIdentity(), before.withBucket(plan.after).state().hasEdgeCausalIdentity())
	}
	owned = false
	return tx, nil
}

func (tx *EdgeCreateTransaction[S, T]) planLocked(ctx context.Context, view *graphstore.ReadView, items []EdgeItem[S], ts hlc.Timestamp, now time.Time, replay bool, admitSource func(int) error) error {
	c := tx.cache
	if view == nil && c.storage != nil && c.storage.omitsPermanentIsolatedVertices {
		live := make([]EdgeItem[S], 0, len(items))
		for _, item := range items {
			if cache.IsLiveAt(item.Expiration, now) {
				live = append(live, item)
			}
		}
		var err error
		tx.stage.omittedEndpoints, err = c.prepareOmittedEdgeEndpointsLocked(live)
		if err != nil {
			return err
		}
	}
	endpointLive := func(key S) (bool, error) {
		return c.edgeEndpointLiveLocked(key, tx.stage.omittedEndpoints, now), nil
	}
	if view != nil {
		checked := make(map[S]bool)
		endpointLive = func(key S) (bool, error) {
			if live, known := checked[key]; known {
				return live, nil
			}
			proof, err := c.readStoredLogicalEndpointLocked(ctx, view, key, now, false, endpointIncidenceApplied)
			if err != nil {
				return false, err
			}
			live := proof.liveAt(now)
			checked[key] = live
			if proof.promote {
				if tx.stage.omittedEndpoints == nil {
					tx.stage.omittedEndpoints = make(omittedEdgeEndpoints[S])
				}
				tx.stage.omittedEndpoints[key] = proof.before
			}
			return live, nil
		}
	}
	plans := make([]*stagedEdgeAddPlan[S], 0, len(items))
	created := make(map[EdgeKey[S]]bool, len(items))
	var growth int
	for i, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !cache.IsLiveAt(item.Expiration, now) {
			tx.result[i] = CreateOutcomeExpired
			continue
		}
		live, err := createEndpointsLive(item, endpointLive)
		if err != nil {
			return err
		}
		if !live {
			tx.result[i] = CreateOutcomeEndpointNotLive
			continue
		}
		key := EdgeKey[S]{Tail: item.Tail, Head: item.Head}
		before := c.edges.bucket(item.Tail, item.Head)
		collision := created[key]
		var causalBefore edgeCausalPreimage
		var retirement *graphstore.MaskedEdgeSourceRetirement[S]
		if !collision {
			if view != nil {
				var err error
				causalBefore, collision, retirement, err = c.readStoredEdgeCreate(ctx, view, key, before, now, ts, admitSource)
				if err != nil {
					return err
				}
			} else {
				collision = before != nil && before.hasLiveContributionAt(now, c.edges.edgeReader(key.Tail, key.Head).load)
				if err := c.StorageError(); err != nil {
					return err
				}
			}
		}
		if collision {
			if replay {
				return errors.New("graphcache: accepted Create replay collided with a live Edge")
			}
			tx.result[i] = CreateOutcomeEdgeExists
			continue
		}
		var causal causalState
		if view != nil {
			causal = causalBefore.state()
		} else {
			causal = c.edgeCausalStateLocked(key.Tail, key.Head)
			if err := c.StorageError(); err != nil {
				return err
			}
		}
		if ts != (hlc.Timestamp{}) && causal.transition(addWrite, ts, now) == supersededWrite {
			if replay {
				tx.result[i] = CreateOutcomeEdgeExists
				continue
			}
			return errors.New("graphcache: Create timestamp does not advance the causal floor")
		}
		after := newWeight()
		after.values = []weightValue{{value: item.Weight, expiration: item.Expiration, hlc: ts}}
		after.fold.Weight, after.fold.Count, after.lastHLC = item.Weight, 1, ts
		after.noteExpirationLocked(item.Expiration)
		plan := &stagedEdgeAddPlan[S]{key: key, before: before, after: after, causalBefore: causalBefore}
		if before != nil {
			var ok bool
			plan.tailID, plan.headID, ok = c.edges.lookupIDs(item.Tail, item.Head)
			if !ok {
				return errors.New("graphcache: staged Create dictionary drift")
			}
		}
		plans = append(plans, plan)
		if retirement != nil {
			if tx.retirements == nil {
				tx.retirements = make(map[EdgeKey[S]]*graphstore.MaskedEdgeSourceRetirement[S])
			}
			tx.retirements[key] = retirement
		}
		created[key] = true
		tx.result[i] = CreateOutcomeCreatedAndLive
		if view != nil && !causalBefore.state().hasEdgeCausalIdentity() {
			growth++
		}
	}
	tx.stage.plans = plans
	if len(tx.retirements) != 0 {
		if err := view.CheckSourceRetirementCapacity(ctx, len(tx.retirements)); err != nil {
			return err
		}
	}
	if ts != (hlc.Timestamp{}) {
		if view != nil {
			return c.checkEdgeCausalGrowthLocked(growth)
		}
		causalKeys := make([]EdgeKey[S], len(plans))
		for i, plan := range plans {
			causalKeys[i] = plan.key
		}
		return c.checkEdgeCausalCapacityLocked(causalKeys)
	}
	return nil
}

func createEndpointsLive[S comparable](item EdgeItem[S], check func(S) (bool, error)) (bool, error) {
	live, err := check(item.Tail)
	if err != nil || !live || item.Tail == item.Head {
		return live, err
	}
	return check(item.Head)
}

func (c *GraphCache[S, T]) readStoredEdgeCreate(ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], before *weight,
	now time.Time, stamp hlc.Timestamp, admitSource func(int) error,
) (edgeCausalPreimage, bool, *graphstore.MaskedEdgeSourceRetirement[S], error) {
	if c.storage.hasPendingEdgeFloor(key) || c.storage.pendingEdgeTopology.edits[key].owner != nil ||
		c.storage.pendingExistingEdgeAppends[key].original.owner != nil || c.storage.hasContributionEdgeDependencyLocked(key) {
		return edgeCausalPreimage{}, false, nil, errStoredEdgeAddNeedsOwner
	}
	applied := c.appliedEdgeHeaderLocked(key, before)
	if applied.kind == appliedEdgeDirty || applied.kind == appliedEdgeOwnedAbsence {
		return edgeCausalPreimage{}, false, nil, errStoredEdgeAddNeedsOwner
	}
	rows, physical := c.storage.rows, graphstore.EdgeKey[S](key)
	cut, err := readStoredEdgeCausalPreimage(ctx, rows, view, physical)
	if err != nil {
		return edgeCausalPreimage{}, false, nil, c.onlineStorageError(ctx, err)
	}
	unprojected := applied.kind == appliedEdgeUnprojected && c.usesSettledUnprojectedEdgeHeadersLocked()
	if unprojected {
		header, present, err := c.readSettledUnprojectedEdgeHeaderLocked(ctx, view, key)
		if err != nil {
			if errors.Is(err, errStoredEdgeAddNeedsOwner) || errors.Is(err, graphstore.ErrGenerationChanged) {
				return edgeCausalPreimage{}, false, nil, err
			}
			return edgeCausalPreimage{}, false, nil, c.onlineStorageError(ctx, err)
		}
		if !matchesEdgeTopology(cut, header, present) {
			return edgeCausalPreimage{}, false, nil, c.storage.fence(fmt.Errorf("%w: Create differs from its selected Edge header", graphstore.ErrInvalidRow))
		}
		if !present {
			return cut, false, nil, nil
		}
		collision, plan, err := rows.PlanEdgeCreateSourceReplacement(ctx, view, graphstore.EdgeEntry[S]{Key: physical, Edge: header}, now, stamp, admitSource)
		if errors.Is(err, ErrEdgeCreateSourceWork) || errors.Is(err, graphstore.ErrSourceRetirementPending) || errors.Is(err, graphstore.ErrGenerationChanged) {
			return edgeCausalPreimage{}, false, nil, err
		}
		if err != nil {
			return edgeCausalPreimage{}, false, nil, c.onlineStorageError(ctx, err)
		}
		return cut, collision, plan, nil
	}
	if !applied.agreesWithCommitted(cut.header, cut.present) {
		return edgeCausalPreimage{}, false, nil, c.storage.fence(fmt.Errorf("%w: Create Edge header differs from the applied topology", graphstore.ErrInvalidRow))
	}
	for source, err := range rows.Sources(ctx, view.Snapshot, view.Generation, physical) {
		if err != nil {
			return edgeCausalPreimage{}, false, nil, c.onlineStorageError(ctx, err)
		}
		if err := admitSource(0); err != nil {
			return edgeCausalPreimage{}, false, nil, err
		}
		if !cut.present || source.ID.Ordinal > cut.header.LastOrdinal {
			return edgeCausalPreimage{}, false, nil, c.storage.fence(fmt.Errorf("%w: Create Source disagrees with its Edge header", graphstore.ErrInvalidRow))
		}
		if cache.IsLiveAt(source.Source.Expiration, now) {
			return cut, true, nil, nil
		}
	}
	return cut, false, nil, nil
}

func (tx *EdgeCreateTransaction[S, T]) ownsSettledTopology() bool {
	return tx.cut != nil && tx.cut.topologyLineage != 0
}

// StoreRows writes accepted Create buckets on the same logical Tarp cut that
// established absence. Source-only writes can leave the Edge header and floors
// unchanged, so those rows alone cannot authorize refreshing this preimage.
func (tx *EdgeCreateTransaction[S, T]) StoreRows(ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64, keys StorageKeys[S]) error {
	if tx == nil || tx.closed {
		return errStorageStageClosed
	}
	removals := storageRemovals[S]{edge: EdgeAppendsPreservingCausalFloors[S]()}
	if tx.cut == nil {
		return tx.cache.storeRowsWithRemovalsLocked(ctx, rows, snapshot, batch, generation, keys, removals)
	}
	if snapshot == nil {
		return graphstore.ErrGenerationChanged
	}
	if len(keys.Vertices) != 0 || len(keys.Contributions) != 0 {
		return fmt.Errorf("%w: Create does not own endpoint or contribution rows", graphstore.ErrInvalidRow)
	}
	scope := make(map[EdgeKey[S]]struct{}, len(keys.Edges))
	for _, key := range keys.Edges {
		scope[key] = struct{}{}
	}
	accepted := StorageKeys[S]{Edges: make([]EdgeKey[S], 0, len(tx.stage.plans)), SkipImplicitVertices: true}
	for _, plan := range tx.stage.plans {
		if _, included := scope[plan.key]; !included {
			return fmt.Errorf("%w: accepted Create Edge is absent from the writer scope", graphstore.ErrInvalidRow)
		}
		if tx.retirements[plan.key] == nil {
			accepted.Edges = append(accepted.Edges, plan.key)
		}
	}
	return tx.cache.storage.withBorrowedEdgeFloorCut(ctx, snapshot, generation, func(view *graphstore.ReadView) error {
		if view.Generation != tx.cut.generation || view.Revision != tx.cut.revision ||
			tx.ownsSettledTopology() && view.Lineage() != tx.cut.topologyLineage {
			return &tarp.OpError{Operation: "stage Edge Create", Phase: "prepare", Outcome: tarp.NotApplied, Err: graphstore.ErrGenerationChanged}
		}
		if err := tx.cache.checkAppliedVertexTombstoneWitness(ctx, view); err != nil {
			return err
		}
		for _, plan := range tx.stage.plans {
			if retirement := tx.retirements[plan.key]; retirement != nil {
				before := graphstore.EdgeEntry[S]{Key: plan.key, Edge: plan.causalBefore.header}
				after := edgeBucketHeader(plan.after)
				replacement := plan.after.values[0].sourceEntry().Source
				if err := rows.StageMaskedEdgeSourceRetirement(ctx, batch, before, retirement, &after, &replacement); err != nil {
					return err
				}
			}
		}
		return tx.cache.storeRowsWithRemovalsLocked(ctx, rows, snapshot, batch, generation, accepted, removals)
	})
}

// StorageCreateEdgesSettled retires the stage's temporary buckets after the
// WAL and floor witnesses acknowledge the exact created headers and Sources.
// The caller still owns both graph locks.
func (tx *EdgeCreateTransaction[S, T]) StorageCreateEdgesSettled(ctx context.Context) error {
	if tx == nil || tx.closed {
		return errStorageStageClosed
	}
	if !tx.ownsSettledTopology() || len(tx.stage.plans) == 0 {
		return nil
	}
	c := tx.cache
	store := c.storage
	err := store.db.WithReadView(func(view *graphstore.ReadView) error {
		if view.Generation != tx.cut.generation || view.Lineage() != tx.cut.topologyLineage ||
			view.Revision != tx.cut.revision+1 || !c.usesSettledUnprojectedEdgeHeadersLocked() {
			return graphstore.ErrGenerationChanged
		}
		if err := store.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
			return err
		}
		if _, err := checkSettledEdgeHeaderIndexes(ctx, store.rows, view); err != nil {
			return err
		}
		var created int
		for i, plan := range tx.stage.plans {
			if !plan.created {
				continue
			}
			if err := tx.verifySelectedCreateEdge(ctx, view, plan, tx.cut.sources[i]); err != nil {
				return err
			}
			created++
		}
		if created > math.MaxInt-store.unprojectedEdgeCount {
			return fmt.Errorf("%w: Create exceeds selected Edge occupancy", graphstore.ErrInvalidRow)
		}
		for _, plan := range tx.stage.plans {
			if plan.created {
				if err := c.reelideSettledEdgeLocked(plan.key, plan.after, view.Lineage()); err != nil {
					return err
				}
			}
		}
		if !c.storage.receiptVertexHeaders && c.releasesFiniteConnectedVerticesLocked() {
			return c.storageVerticesSettledOnCutLocked(ctx, tx.stage.promotedEndpoints, nil, view, false)
		}
		return nil
	})
	if err != nil {
		return store.fence(err)
	}
	return nil
}

func (tx *EdgeCreateTransaction[S, T]) verifySelectedCreateEdge(ctx context.Context, view *graphstore.ReadView,
	plan *stagedEdgeAddPlan[S], want graphstore.SourceEntry,
) error {
	c := tx.cache
	rows := c.storage.rows
	key := graphstore.EdgeKey[S](plan.key)
	header, found, err := rows.GetEdge(view.Snapshot, view.Generation, key)
	if err != nil {
		return err
	}
	if !found || header != edgeBucketHeader(plan.after) || c.edges.bucket(plan.key.Tail, plan.key.Head) != plan.after {
		return fmt.Errorf("%w: selected Edge differs from the Create postimage", graphstore.ErrInvalidRow)
	}
	if err := checkStoredEdgeTopology(ctx, rows, view, key, true); err != nil {
		return err
	}
	var primary bool
	for row, err := range rows.Sources(ctx, view.Snapshot, view.Generation, key) {
		if err != nil {
			return err
		}
		if primary || row.ID != want.ID || !row.Source.Equal(want.Source) {
			return fmt.Errorf("%w: selected Source differs from the Create postimage", graphstore.ErrInvalidRow)
		}
		primary = true
	}
	var ordered bool
	if err := rows.VisitOrderedEdgeSources(ctx, view, key, header, func(id graphstore.SourceID, row graphstore.Source) error {
		if ordered || id != want.ID || !row.Equal(want.Source) {
			return fmt.Errorf("%w: selected Source order differs from the Create postimage", graphstore.ErrInvalidRow)
		}
		ordered = true
		return nil
	}); err != nil {
		return err
	}
	if !primary || !ordered {
		return fmt.Errorf("%w: selected Edge has no Create Source", graphstore.ErrInvalidRow)
	}
	return nil
}

func (w *weight) hasLiveContributionAt(now time.Time, load weightReaderLoader) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cold {
		summary, err := w.coldSummaryLocked(now, load)
		return err == nil && summary.Count > 0
	}
	for _, value := range w.values {
		if cache.IsLiveAt(value.expiration, now) {
			return true
		}
	}
	return false
}

func (tx *EdgeCreateTransaction[S, T]) Result() []CreateOutcome {
	return append([]CreateOutcome(nil), tx.result...)
}
func (tx *EdgeCreateTransaction[S, T]) Commit() {
	if tx == nil || tx.closed {
		panic("graphcache: staged Create committed in invalid state")
	}
	tx.commit(tx.release)
}
func (tx *EdgeCreateTransaction[S, T]) rollbackLocked() {
	tx.stage.rollbackEdgesLocked()
	tx.dict.restore(tx.cache.dict)
	c := tx.cache
	if tx.ownsSettledTopology() {
		c.storage.unprojectedEdgeCount = tx.cut.unprojectedBefore
	}
	c.edgeCausalIdentityCount, c.edgeCausalUsageBytes = tx.usageCount, tx.usageBytes
	c.edgeCausalHighWater, c.edgeCausalBytesHighWater = tx.highWater, tx.bytesHigh
}
func (tx *EdgeCreateTransaction[S, T]) Abort() {
	if tx == nil || tx.closed {
		return
	}
	tx.abort(tx.rollbackLocked, tx.release)
}
