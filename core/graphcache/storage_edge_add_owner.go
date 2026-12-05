package graphcache

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

var errStoredEdgeAddNeedsOwner = errors.New("graphcache: pending Edge Add requires its original row owner")

type storedEdgeAddOwnership struct {
	isolated atomic.Bool
}

// StoredEdgeAddOwner is private-to-runtime evidence of accepted Sources
// whose graph-first Add can be repaired independently of other relay owners.
// It belongs to the original immutable WAL operation and is never encoded.
type StoredEdgeAddOwner[S comparable, T any] struct {
	cache     *GraphCache[S, T]
	storage   *storageResidency[S, T]
	lineage   uint64
	appliedAt time.Time
	token     *storedEdgeAddOwnership
	buckets   []ownedStoredEdgeAppend[S]
	endpoints map[S]time.Time
}

type ownedStoredEdgeAppend[S comparable] struct {
	key          graphstore.EdgeKey[S]
	header       graphstore.Edge
	floorCut     edgeCausalPreimage
	rows         []storedEdgeAppendSource
	pruneDigest  *graphstore.ExpiredSourceDigest
	sharedHeader bool
	edgeOnly     bool
}

// StoredEdgeAddOwner returns the exact runtime row owner, when available.
// A clean Add supplies one after definite rejection. An overlapping stage
// supplies it before publication.
func (tx *EdgeAddTransaction[S, T]) StoredEdgeAddOwner() *StoredEdgeAddOwner[S, T] {
	if tx == nil {
		return nil
	}
	return tx.stage.storedOwner
}

// OverlapsStoredEdgeAddOwner identifies a fresh, independently scoped stage.
// Its successful publication must acknowledge only this operation's Sources.
func (tx *EdgeAddTransaction[S, T]) OverlapsStoredEdgeAddOwner() bool {
	return tx != nil && tx.stage.overlapsStoredOwner
}

// RequiresIsolatedStorage reports whether ordinary whole-bucket repair may
// publish another owner's pending row.
func (o *StoredEdgeAddOwner[S, T]) RequiresIsolatedStorage() bool {
	return o != nil && o.token.isolated.Load()
}

// PreservesEndpoints reports whether this owner can publish without changing
// or rechecking Vertex rows. Its accepted Sources may remain dangling.
func (o *StoredEdgeAddOwner[S, T]) PreservesEndpoints() bool {
	return o != nil && len(o.endpoints) == 0 && !slices.ContainsFunc(o.buckets, func(bucket ownedStoredEdgeAppend[S]) bool {
		return !bucket.edgeOnly
	})
}

// TouchesEdges includes any retained Source retirement, even if its request
// slot did not insert a Source.
func (o *StoredEdgeAddOwner[S, T]) TouchesEdges(match func(EdgeKey[S]) bool) bool {
	return o != nil && slices.ContainsFunc(o.buckets, func(bucket ownedStoredEdgeAppend[S]) bool {
		return match(EdgeKey[S](bucket.key))
	})
}

// PreservesEndpointIncidence certifies a protected Source-only owner over
// already selected Edge headers. It cannot create a shared pending header.
func (o *StoredEdgeAddOwner[S, T]) PreservesEndpointIncidence() bool {
	return o.PreservesEndpoints() && o.RequiresIsolatedStorage() && !slices.ContainsFunc(o.buckets, func(bucket ownedStoredEdgeAppend[S]) bool {
		return bucket.sharedHeader || !bucket.floorCut.present
	})
}

// WALOnly reports whether the original accepted outcomes need no graph rows.
func (o *StoredEdgeAddOwner[S, T]) WALOnly() bool {
	return o != nil && len(o.buckets) == 0 && len(o.endpoints) == 0
}

// StoredEdgeAddSnapshotSource witnesses one immutable Source and the original
// bucket header of a covered peer Add. Its owner and row position are part of
// the identity rechecked under the Snapshot publication cut.
type StoredEdgeAddSnapshotSource[S comparable, T any] struct {
	owner                 *StoredEdgeAddOwner[S, T]
	bucketIndex, rowIndex int
}

// WalkSnapshotSources visits exact Source inserts. A new bucket is
// eligible only as the owner's single permanent Source with a zero header.
// The caller discards all witnesses on false, which can follow a visit.
// It must still prove complete original request coverage and compare the
// pending overlay with the pinned committed base.
func (o *StoredEdgeAddOwner[S, T]) WalkSnapshotSources(visit func(StoredEdgeAddSnapshotSource[S, T]) bool) bool {
	if o == nil || o.token == nil || len(o.buckets) == 0 || len(o.endpoints) != 0 {
		return false
	}
	for bucketIndex, bucket := range o.buckets {
		if bucket.pruneDigest != nil || len(bucket.rows) == 0 {
			return false
		}
		if bucket.sharedHeader && (len(o.buckets) != 1 || len(bucket.rows) != 1 ||
			bucket.header != (graphstore.Edge{}) || !bucket.rows[0].Source.Expiration.IsZero()) {
			return false
		}
		for rowIndex, row := range bucket.rows {
			if row.before != nil || row.ID.Ordinal != 0 || row.ID.ContribID == (ContribID{}) ||
				row.Source.DerivedAggregate || !o.matches(row) {
				return false
			}
			if !visit(StoredEdgeAddSnapshotSource[S, T]{owner: o, bucketIndex: bucketIndex, rowIndex: rowIndex}) {
				return false
			}
		}
	}
	return true
}

// CreatesBucket reports that the Source needs its original zero Edge header.
// Certifying the active base must separately prove the bucket is absent.
func (s StoredEdgeAddSnapshotSource[S, T]) CreatesBucket() bool {
	return s.owner.buckets[s.bucketIndex].sharedHeader
}

// Source returns the original graph identity, exact row and request position.
func (s StoredEdgeAddSnapshotSource[S, T]) Source() (graphstore.EdgeKey[S], graphstore.SourceEntry, int) {
	bucket := s.owner.buckets[s.bucketIndex]
	row := bucket.rows[s.rowIndex]
	return bucket.key, row.SourceEntry, row.requestIndex
}

// MatchesHeader checks the original committed Edge header. A covered elapsed
// Source cannot vouch for removing or replacing that header.
func (s StoredEdgeAddSnapshotSource[S, T]) MatchesHeader(header graphstore.Edge) bool {
	return s.owner.buckets[s.bucketIndex].header == header
}

func (s StoredEdgeAddSnapshotSource[S, T]) matchesPendingEdit(bucket *weight, edit storedEdgeAppendSource) bool {
	_, source, index := s.Source()
	change, found := bucket.changes[source.ID]
	return s.owner.matches(edit) && edit.requestIndex == index && edit.ID == source.ID &&
		edit.Source.Equal(source.Source) && edit.before == nil && found && !change.deleted &&
		change.source.Equal(source.Source)
}

func (r *pendingStoredEdgeReader[S, T]) requiresOwnedStorage() bool {
	if r.resetPending || r.expiryOwner != nil {
		return true
	}
	for _, row := range r.sources {
		if row.owner != nil && row.owner.isolated.Load() {
			return true
		}
	}
	return false
}

// ownsSelectedAppendExpiryScope qualifies the entire clean request. Adding
// expiry custody must not make an unrelated endpoint or header edit repairable.
func (s *stagedEdgeAdd[S, T]) ownsSelectedAppendExpiryScope() bool {
	appendPlan := s.storedAppend
	if appendPlan == nil || s.overlapsStoredOwner || s.cache.storage.receiptVertexHeaders ||
		!s.cache.usesSettledUnprojectedEdgeHeadersLocked() || appendPlan.writeDormantEndpoints || len(s.vertex.keys) != 0 {
		return false
	}
	hasExpiry := false
	for _, bucket := range appendPlan.buckets {
		if !bucket.present || bucket.create || len(bucket.sources) == 0 {
			return false
		}
		for _, key := range [...]S{bucket.plan.key.Tail, bucket.plan.key.Head} {
			if bucket.edgeOnly {
				proof, checked := appendPlan.protectedEndpoints[key]
				if !checked || proof.ownedAbsence {
					return false
				}
			} else if !appendPlan.endpoints[key] {
				return false
			}
		}
		hasExpiry = hasExpiry || bucket.pruneExpired
	}
	return hasExpiry
}

func (s *stagedEdgeAdd[S, T]) captureSelectedAppendExpiry() (captured bool) {
	store, appendPlan := s.cache.storage, s.storedAppend
	view, err := store.read()
	if err != nil {
		_ = store.fence(err)
		return false
	}
	defer func() {
		if err := view.Close(); err != nil {
			_ = store.fence(err)
			captured = false
		}
	}()
	if view.Generation != appendPlan.generation || view.Revision != appendPlan.revision || view.Lineage() != appendPlan.lineage {
		return false // The definitely refused stage can still be rolled back.
	}
	for _, bucket := range appendPlan.buckets {
		if !bucket.pruneExpired {
			continue
		}
		key := graphstore.EdgeKey[S](bucket.plan.key)
		digest, err := store.rows.WalkExpiredEdgeSources(context.Background(), view.Snapshot, view.Generation, key, appendPlan.appliedAt, nil)
		if err != nil {
			_ = store.fence(err)
			return false
		}
		bucket.pruneDigest = &digest
	}
	return true
}

// captureStoredEdgeAddOwner tags explicit Source appends and exact expiry
// edits on selected Source-only buckets. A newly created implicit Vertex can be owned independently
// when its physical preimage is absent and its original deadline is retained.
func (s *stagedEdgeAdd[S, T]) captureStoredEdgeAddOwner() {
	protected := s.storedAppend.protectedEndpoints
	if protected != nil && len(s.vertex.keys) != 0 {
		return
	}
	var endpoints map[S]time.Time
	if len(s.vertex.keys) != 0 {
		var view *graphstore.ReadView
		if s.cache.storage.readsSettledVertexBarriers() && s.cache.vertexBarrierCount != 0 {
			var err error
			view, err = s.cache.storage.read()
			if err != nil {
				_ = s.cache.storage.fence(err)
				return
			}
			defer func() {
				if err := view.Close(); err != nil {
					s.storedOwner = nil
					_ = s.cache.storage.fence(err)
				}
			}()
		}
		endpoints = make(map[S]time.Time, len(s.vertex.keys))
		for _, key := range s.vertex.keys {
			_, expiry, present, cold := s.cache.vertices.PeekResident(key)
			floor, err := s.cache.appliedVertexBarrierFromCutLocked(view, key)
			before, observed := s.storedAppend.endpointPreimages[key]
			_, tombstone := s.cache.vertexTombstoneDeadlineLocked(key)
			if !observed || before.present || s.vertex.slots[key].present || !present || cold ||
				!cache.IsLiveAt(expiry, s.storedAppend.appliedAt) || s.cache.vertexHLC[key] != (hlc.Timestamp{}) ||
				err != nil || floor.HLC != (hlc.Timestamp{}) || tombstone {
				return
			}
			endpoints[key] = expiry
		}
	}
	if len(s.storedAppend.buckets) == 0 {
		if len(endpoints) != 0 {
			return
		}
		s.storedOwner = newNoRowStoredEdgeAddOwner[S, T]()
		return
	}
	ownsExpiry := s.ownsSelectedAppendExpiryScope()
	createsSharedHeader := false
	for _, bucket := range s.storedAppend.buckets {
		if !bucket.present && !bucket.sharedHeader || len(bucket.sources) == 0 ||
			!ownsExpiry && bucket.pruneExpired ||
			!bucket.pruneExpired && slices.ContainsFunc(bucket.sources, func(row storedEdgeAppendSource) bool { return row.before != nil }) {
			return
		}
		if protected != nil {
			// The same-cut proof qualified this Edge-only effect before
			// Apply changed the topology. Its typed retry writes no endpoint
			// and does not require the historical liveness to remain true.
			if !bucket.edgeOnly {
				return
			}
			for _, key := range [...]S{bucket.plan.key.Tail, bucket.plan.key.Head} {
				proof, checked := protected[key]
				if !checked || proof.ownedAbsence {
					return
				}
			}
		} else if bucket.create {
			for _, key := range [...]S{bucket.plan.key.Tail, bucket.plan.key.Head} {
				if _, owned := endpoints[key]; owned {
					continue
				}
				proof := s.storedAppend.endpointPromotions[key]
				liveOmitted := proof.present && proof.retainOmission && proof.meta.Expiration.IsZero()
				if !s.storedAppend.endpoints[key] || !liveOmitted && !s.cache.vertices.HasAt(key, s.storedAppend.appliedAt) {
					return
				}
			}
		}
		createsSharedHeader = createsSharedHeader || bucket.create
	}
	if ownsExpiry && !s.captureSelectedAppendExpiry() {
		return
	}
	token := &storedEdgeAddOwnership{}
	// A mixed owner must keep every bucket repairable from its first
	// rejection. A later peer may touch only one member of its row group.
	token.isolated.Store(ownsExpiry || protected != nil || createsSharedHeader || len(s.storedAppend.buckets) > 1 ||
		len(endpoints) != 0 || len(s.storedAppend.unprojected) != 0)
	s.storedOwner = s.newStoredEdgeAddOwner(token)
	s.storedOwner.endpoints = endpoints
}

func (s *stagedEdgeAdd[S, T]) newStoredEdgeAddOwner(token *storedEdgeAddOwnership) *StoredEdgeAddOwner[S, T] {
	owner := &StoredEdgeAddOwner[S, T]{
		cache: s.cache, storage: s.cache.storage, lineage: s.storedAppend.lineage, appliedAt: s.storedAppend.appliedAt, token: token,
		buckets: make([]ownedStoredEdgeAppend[S], 0, len(s.storedAppend.buckets)),
	}
	for _, bucket := range s.storedAppend.buckets {
		for i := range bucket.sources {
			bucket.sources[i].owner = token
		}
		owner.buckets = append(owner.buckets, ownedStoredEdgeAppend[S]{
			key: graphstore.EdgeKey[S](bucket.plan.key), header: bucket.header, rows: bucket.sources,
			floorCut: bucket.floorCut, pruneDigest: bucket.pruneDigest, sharedHeader: bucket.sharedHeader, edgeOnly: bucket.edgeOnly,
		})
	}
	return owner
}

// A definite rejection of a no-row operation can retry after any change to
// its original bucket. An immutable WAL result is the entire write.
func newNoRowStoredEdgeAddOwner[S comparable, T any]() *StoredEdgeAddOwner[S, T] {
	token := &storedEdgeAddOwnership{}
	token.isolated.Store(true)
	return &StoredEdgeAddOwner[S, T]{token: token}
}

func (s *stagedEdgeAdd[S, T]) planStoredEdgeAppendOverPending(ctx context.Context, items []EdgeItem[S], stamp hlc.Timestamp, now time.Time, committedEndpoints bool) (err error) {
	c := s.cache
	store := c.storage
	if store == nil || store.recoveryExpired || !store.sourceOrderVerified.Load() || stamp == (hlc.Timestamp{}) {
		return nil
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	view, err := store.read()
	if err != nil {
		return store.fence(err)
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			err = store.fence(errors.Join(err, closeErr))
		}
		if err != nil && !errors.Is(err, ctx.Err()) {
			err = store.fence(err)
		}
	}()

	grouped := make(map[graphstore.EdgeKey[S]][]int)
	var order []graphstore.EdgeKey[S]
	certified := c.appliedEdgeTombstoneWitness().Certified()
	for i, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if item.ContribID.IsZero() || !certified &&
			c.edgeAddEffectLocked(item.Tail, item.Head, item.ContribID, stamp, now) != appendSource {
			return nil
		}
		key := graphstore.EdgeKey[S]{Tail: item.Tail, Head: item.Head}
		if len(grouped[key]) == 0 {
			order = append(order, key)
		}
		grouped[key] = append(grouped[key], i)
	}
	appendPlan := &storedEdgeAppend[S]{
		generation: view.Generation, lineage: view.Lineage(), revision: view.Revision, appliedAt: now, endpoints: make(map[S]bool),
	}
	qualifyOmitted := committedEndpoints && c.readsCertifiedServingEdgeFloorsLocked() && store.readsOmittedVertexSlots() &&
		store.topologyRequired && c.retainDanglingEdgeHistory &&
		store.readsSettledVertexBarriers() && c.readsSettledVertexTombstones() && c.AppliedVertexTombstoneWitness().Certified()
	var plans []*stagedEdgeAddPlan[S]
	token := &storedEdgeAddOwnership{}
	results := make(EdgeAddOutcomes, len(items))
	for _, key := range order {
		slots := grouped[key]
		edgeOnly := !slices.ContainsFunc(slots, func(index int) bool { return !items[index].NoEndpointCreation })
		if !edgeOnly {
			for _, endpoint := range [...]S{key.Tail, key.Head} {
				if appendPlan.endpoints[endpoint] {
					continue
				}
				if !c.vertices.HasAt(endpoint, now) {
					if !qualifyOmitted {
						return nil
					}
					proof, admitted, err := c.readOmittedPendingAppendEndpoint(ctx, view, endpoint)
					if err != nil || !admitted {
						return err
					}
					if appendPlan.pendingEndpointPreimages == nil {
						appendPlan.pendingEndpointPreimages = make(map[S]storedLogicalEndpoint)
					}
					appendPlan.pendingEndpointPreimages[endpoint] = proof
				} else {
					live, err := store.rows.HasVertexAt(view.Rows(), endpoint, now)
					if err != nil || !live {
						return err
					}
				}
				appendPlan.endpoints[endpoint] = true
			}
		}
		bucketResults := make(EdgeAddOutcomes, len(slots))
		bucket, err := c.planScopedEdgeAppendBucket(ctx, view, key, items, slots, bucketResults, token, stamp, now, edgeOnly)
		if err != nil || bucket == nil {
			return err
		}
		tail, tailOmitted := appendPlan.pendingEndpointPreimages[key.Tail]
		head, headOmitted := appendPlan.pendingEndpointPreimages[key.Head]
		if !edgeOnly && (tailOmitted || headOmitted) {
			if !bucket.present {
				return nil // A shared unpublished header needs its original owner.
			}
			if tailOmitted && tail.degree.Out == 0 || headOmitted && head.degree.In == 0 {
				return fmt.Errorf("%w: selected Edge is missing endpoint incidence", graphstore.ErrInvalidRow)
			}
			if err := store.rows.CheckIncomingEdge(view.Snapshot, view.Generation, key); err != nil {
				return err
			}
		}
		for i, index := range slots {
			results[index] = bucketResults[i]
		}
		if len(bucket.sources) != 0 {
			appendPlan.buckets = append(appendPlan.buckets, bucket)
			plans = append(plans, bucket.plan)
		}
	}
	s.storedAppend, s.plans, s.results = appendPlan, plans, results
	s.overlapsStoredOwner = true
	if len(appendPlan.buckets) == 0 {
		s.storedOwner = newNoRowStoredEdgeAddOwner[S, T]()
	} else {
		s.storedOwner = s.newStoredEdgeAddOwner(token)
	}
	return nil
}

func (c *GraphCache[S, T]) readOmittedPendingAppendEndpoint(ctx context.Context, view *graphstore.ReadView, key S) (storedLogicalEndpoint, bool, error) {
	var empty storedLogicalEndpoint
	_, barrierPending := c.vertexBarrierEdits[key]
	_, tombstonePending := c.vertexTombstoneEdits[key]
	if c.appliedVertexSlotLocked(key).kind != appliedVertexMissing || c.isolatedVertexLocked(key) ||
		barrierPending || tombstonePending || c.vertexHLC[key] != (hlc.Timestamp{}) {
		return empty, false, nil
	}
	if err := c.checkAppliedVertexTombstoneWitness(ctx, view); err != nil {
		return empty, false, err
	}
	rows := c.storage.rows
	meta, present, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, key)
	if err != nil {
		return empty, false, err
	}
	before := storedEdgeEndpointBefore{meta: meta, present: present}
	if c.storage.receiptVertexHeaders {
		var header graphstore.VertexHeader
		header, err = readVertexHeaderMatching(ctx, rows, view.Snapshot, view.Generation, key, before)
		before.receiptHeader = &header
	} else {
		_, err = readVertexPrimaryMatching(rows, view.Snapshot, view.Generation, key, meta, present)
	}
	if err != nil || !present || !meta.Expiration.IsZero() {
		return empty, false, err
	}
	ready, err := rows.HasTopologyStats(view.Snapshot, view.Generation)
	if err != nil {
		return empty, false, err
	}
	if !ready {
		return empty, false, fmt.Errorf("%w: pending Edge Add lost its certified incidence", graphstore.ErrInvalidRow)
	}
	degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, key)
	if err != nil || degree == (graphstore.TopologyDegree{}) {
		return empty, false, err
	}
	return storedLogicalEndpoint{before: before, degree: &degree}, true, nil
}

// A nonnil bucket with no Sources conveys a proven result without any graph
// edits. Nil declines this group and therefore the entire original request.
func (c *GraphCache[S, T]) planScopedEdgeAppendBucket(ctx context.Context, view *graphstore.ReadView, key graphstore.EdgeKey[S], items []EdgeItem[S], slots []int, results EdgeAddOutcomes, token *storedEdgeAddOwnership, stamp hlc.Timestamp, now time.Time, edgeOnly bool) (*storedEdgeAppendBucket[S], error) {
	before := c.edges.bucket(key.Tail, key.Head)
	store := c.storage
	var storedSummary graph.EdgeSummary
	var changes sourceChanges
	var header graphstore.Edge
	var pending *pendingStoredEdgeReader[S, T]
	var dirty bool
	plan := &stagedEdgeAddPlan[S]{key: EdgeKey[S](key), before: before}
	if store.detachedReset(key) != nil || store.hasPendingEdgeFloor(key) || store.pendingEdgeTopology.edits[key].owner != nil ||
		store.hasContributionEdgeDependencyLocked(key) {
		return nil, nil // The original Add/terminal Delete still owns this key.
	}
	if before == nil {
		// An already accepted protected peer Add owns no Vertex rows,
		// even when another pending Add created one of its endpoints.
		if !edgeOnly {
			return nil, nil
		}
		pending = &pendingStoredEdgeReader[S, T]{
			base:            &storedEdgeReader[S, T]{store: store, key: key},
			lineage:         view.Lineage(),
			created:         true,
			sharedHeader:    true,
			reelideAfterAck: c.usesSettledUnprojectedEdgeHeadersLocked(),
		}
	} else {
		before.mu.Lock()
		defer before.mu.Unlock()
		if !before.cold || before.storedSummaryInvalid {
			return nil, nil
		}
		storedSummary, changes = before.fold, before.changes
		header = graphstore.Edge{HLC: before.lastHLC, LastOrdinal: before.lastOrdinal}
		pending, dirty = before.reader.(*pendingStoredEdgeReader[S, T])
		if dirty {
			if pending.pruneExpired || pending.reset != nil || pending.header != header ||
				len(pending.sources) == 0 || len(pending.sources) != len(changes) {
				return nil, nil
			}
			if view.Lineage() != pending.lineage {
				return nil, graphstore.ErrGenerationChanged
			}
		} else {
			if before.reader != nil || len(changes) != 0 || !store.ownsEdgeReaders(c.edges) {
				return nil, nil
			}
			pending = &pendingStoredEdgeReader[S, T]{
				base: &storedEdgeReader[S, T]{store: store, key: key}, lineage: view.Lineage(), header: header,
			}
		}
		tailID, headID, found := c.edges.lookupIDs(key.Tail, key.Head)
		if !found {
			return nil, fmt.Errorf("%w: owned Edge Add dictionary drift", graphstore.ErrInvalidRow)
		}
		plan.tailID, plan.headID = tailID, headID
	}
	if pending.base.store != store || pending.base.key != key {
		return nil, nil
	}
	if c.durableContributionTombstones.active {
		if err := c.checkContributionTombstoneWitness(ctx, view); err != nil {
			return nil, err
		}
	}
	if err := store.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
		return nil, err
	}
	rows := store.rows
	committed, present, err := rows.GetEdge(view.Snapshot, view.Generation, key)
	if err == nil && present && before == nil {
		if c.usesSettledUnprojectedEdgeHeadersLocked() {
			return nil, nil // This path owns a new bucket or an existing applied journal.
		}
		return nil, fmt.Errorf("%w: committed Edge Add has no projection", graphstore.ErrInvalidRow)
	}
	if err != nil || present && committed != header || !present && !pending.created {
		return nil, err
	}
	if pending.created && (!pending.sharedHeader || header != (graphstore.Edge{})) {
		return nil, nil
	}
	if !present {
		if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key); err != nil {
			return nil, err
		}
	}
	preimage, err := readStoredEdgeCausalFloors(ctx, rows, view, key, header, present)
	if err != nil {
		return nil, err
	}
	state := preimage.state()
	if pending.created && (!edgeAddFloorFree(state) ||
		!c.appliedEdgeTombstoneWitness().Certified() && c.edgeHasFloorsLocked(EdgeKey[S](key))) {
		return nil, nil
	}
	for _, row := range pending.sources {
		change, exists := changes[row.ID]
		if row.owner == nil || row.before != nil || !exists || change.deleted || !row.Source.Equal(change.source) ||
			!cache.IsLiveAt(row.Source.Expiration, now) {
			return nil, nil
		}
		if _, found, err := rows.GetSource(view.Snapshot, view.Generation, key, row.ID); err != nil || found {
			return nil, err
		}
	}
	added := make([]storedEdgeAppendSource, 0, len(slots))
	selected := make(map[graphstore.SourceID]struct{}, len(slots))
	for i, index := range slots {
		item := items[index]
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id := graphstore.SourceID{ContribID: item.ContribID}
		contribution := EdgeContributionKey[S]{
			Tail: key.Tail, Head: key.Head, ContribID: item.ContribID,
		}
		floor, floorFound, err := c.readCommittedContributionFloorOnCut(ctx, view, contribution)
		if err != nil {
			return nil, err
		}
		retained, retainedContribution := c.residentContributionFloorLocked(contribution)
		if pending.created && (floorFound || retainedContribution) {
			return nil, nil
		}
		// A pending exact Source retirement remains part of admission until
		// its own writer publishes it alongside the committed Edge cut.
		if retainedContribution && !retained.expiration.IsZero() && now.Before(retained.expiration) {
			return nil, nil
		}
		if _, pendingDuplicate := changes[id]; pendingDuplicate {
			// The checked live Source already rejects this Add, even when
			// the incoming stamp is also below the selected Edge floor.
			continue
		}
		state.contribution = tombstoneEntry{ts: floor.HLC, expiration: floor.Expiration}
		effect := state.transition(addWrite, stamp, now)
		if effect != appendSource {
			return nil, nil
		}
		if _, requestDuplicate := selected[id]; requestDuplicate {
			continue
		}
		old, found, err := rows.GetSource(view.Snapshot, view.Generation, key, id)
		if err != nil {
			return nil, err
		}
		var replaced *graphstore.Source
		if found {
			if cache.IsLiveAt(old.Expiration, now) {
				continue
			}
			replaced = &old
		}
		results[i].Accepted = true
		if !cache.IsLiveAt(item.Expiration, now) {
			continue
		}
		selected[id] = struct{}{}
		added = append(added, storedEdgeAppendSource{
			SourceEntry: graphstore.SourceEntry{
				ID: id, Source: graphstore.Source{HLC: stamp, Weight: item.Weight, Expiration: item.Expiration},
			},
			requestIndex: i, owner: token, before: replaced,
		})
	}
	owned := pending.sources
	if len(added) != 0 {
		owned = make([]storedEdgeAppendSource, len(pending.sources)+len(added))
		copy(owned, pending.sources)
		copy(owned[len(pending.sources):], added)
		slices.SortFunc(owned, func(a, b storedEdgeAppendSource) int {
			if a.Source.HLC.Less(b.Source.HLC) {
				return -1
			}
			if b.Source.HLC.Less(a.Source.HLC) {
				return 1
			}
			return compareStoredAppendSources(a, b)
		})
	}
	summary := storedSummary
	var expired bool
	if dirty && len(added) == 0 && cache.IsLiveAt(summary.Earliest, now) &&
		view.Generation == pending.generation && view.Revision == pending.revision {
		for i := range results {
			results[i].Effective = summary.Weight
		}
	} else {
		summary, expired, err = foldOwnedEdgeAppend(ctx, rows, view, key, header, present, owned, token, results, now)
		if err != nil {
			return nil, err
		}
	}

	if len(added) == 0 {
		if before == nil || expired {
			// The Server scopes graph effects by accepted Add slots.
			// An empty header or an independent prune needs its own owner.
			return nil, nil
		}
		return &storedEdgeAppendBucket[S]{present: present}, nil
	}
	var prune *graphstore.ExpiredSourceDigest
	if expired {
		digest, err := rows.WalkExpiredEdgeSources(ctx, view.Snapshot, view.Generation, key, now, nil)
		if err != nil {
			return nil, err
		}
		prune = &digest
	}
	after := newStoredWeight(header, summary)
	next := *pending
	next.generation, next.revision, next.appliedAt, next.sources = view.Generation, view.Revision, now, owned
	next.created = !present
	if prune != nil {
		next.pruneExpired, next.expiryOwner = true, token
	}
	after.reader = &next
	after.cold = true
	after.changes = make(sourceChanges, len(owned))
	for _, row := range owned {
		after.changes[row.ID] = sourceChange{source: row.Source}
	}
	plan.after = after
	return &storedEdgeAppendBucket[S]{
		plan: plan, header: header, present: present, create: !present, sharedHeader: !present,
		edgeOnly: edgeOnly, sources: added, pruneDigest: prune, floorCut: preimage,
	}, nil
}

func edgeAddFloorFree(state causalState) bool {
	return state.barrier == (hlc.Timestamp{}) && state.tombstone.ts == (hlc.Timestamp{})
}

// foldOwnedEdgeAppend gives each input its request-prefix weight in the
// canonical Source order. Previous owners and committed Sources are visible in
// every prefix. Future inputs in this request are excluded.
func foldOwnedEdgeAppend[S comparable, T any](ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key graphstore.EdgeKey[S], header graphstore.Edge, present bool, sources []storedEdgeAppendSource, owner *storedEdgeAddOwnership, results EdgeAddOutcomes, now time.Time) (graph.EdgeSummary, bool, error) {
	var summary graph.EdgeSummary
	expired := false
	accumulate := func(id graphstore.SourceID, row graphstore.Source, firstResult int) error {
		for i := firstResult; i < len(results)-1; i++ {
			results[i].Effective += row.Weight
		}
		summary.AddSource(row.Weight, row.Expiration, id.ContribID != (ContribID{}))
		return nil
	}
	accumulatePending := func(row storedEdgeAppendSource) error {
		firstResult := 0
		if row.owner == owner {
			firstResult = row.requestIndex
		}
		return accumulate(row.ID, row.Source, firstResult)
	}
	var err error
	if present {
		err = mergeStoredEdgeSources(ctx, sources, func(visit func(graphstore.SourceID, graphstore.Source) error) error {
			return rows.VisitOrderedEdgeSources(ctx, view, key, header, func(id graphstore.SourceID, row graphstore.Source) error {
				if !cache.IsLiveAt(row.Expiration, now) {
					expired = true
					return nil
				}
				return visit(id, row)
			})
		}, func(id graphstore.SourceID, row graphstore.Source) error { return accumulate(id, row, 0) }, accumulatePending)
	} else {
		for _, row := range sources {
			if err = accumulatePending(row); err != nil {
				break
			}
		}
	}

	results[len(results)-1].Effective = summary.Weight
	return summary, expired, err
}

// StoreRows repairs this accepted operation against its current applied
// identity and the corresponding pinned physical preimage. It writes only
// the owned Sources and any certified new implicit Vertex rows.
func (o *StoredEdgeAddOwner[S, T]) StoreRows(ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64, _ StorageKeys[S]) error {
	if !o.RequiresIsolatedStorage() {
		return errStoredEdgeAddNeedsOwner
	}
	if o.WALOnly() {
		return ctx.Err()
	}
	c := o.cache
	c.mu.RLock()
	defer c.mu.RUnlock()
	c.publicationGate.Lock()
	defer c.publicationGate.Unlock()
	if c.storage != o.storage {
		return graphstore.ErrGenerationChanged
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	return o.storage.withBorrowedEdgeFloorCut(ctx, snapshot, generation, func(view *graphstore.ReadView) error {
		if view.Lineage() != o.lineage {
			return graphstore.ErrGenerationChanged
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, bucket := range o.buckets {
			if err := o.storeBucketRows(ctx, rows, view, batch, bucket); err != nil {
				return err
			}
		}
		return o.storeImplicitEndpoints(ctx, rows, view, batch)
	})
}

func (o *StoredEdgeAddOwner[S, T]) storeImplicitEndpoints(
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, batch graphstore.Writer,
) error {
	for key, deadline := range o.endpoints {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, expiry, applied, cold := o.cache.vertices.PeekResident(key)
		if !applied || cold || !expiry.Equal(deadline) || o.cache.vertexHLC[key] != (hlc.Timestamp{}) {
			return errStoredEdgeAddNeedsOwner
		}
		tombstone, err := o.cache.hasAppliedVertexTombstoneOnCutLocked(ctx, view, key)
		if err != nil {
			return err
		}
		if tombstone {
			return errStoredEdgeAddNeedsOwner
		}
		floor, err := o.cache.appliedVertexBarrierFromCutLocked(view, key)
		if err != nil {
			return err
		}
		if floor.HLC != (hlc.Timestamp{}) {
			return errStoredEdgeAddNeedsOwner
		}
		if _, found, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, key); err != nil {
			return err
		} else if found {
			return errStoredEdgeAddNeedsOwner
		}
		if _, found, err := rows.GetVertex(view.Snapshot, view.Generation, key); err != nil {
			return err
		} else if found {
			return errStoredEdgeAddNeedsOwner
		}
		if err := rows.PutVertex(batch, view.Generation, key, graphstore.Vertex[T]{Expiration: deadline}); err != nil {
			return err
		}
	}
	return nil
}

func (o *StoredEdgeAddOwner[S, T]) storeBucketRows(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, batch graphstore.Writer, ownedBucket ownedStoredEdgeAppend[S]) error {
	c := o.cache
	snapshot, generation := view.Snapshot, view.Generation
	bucket := c.edges.bucket(ownedBucket.key.Tail, ownedBucket.key.Head)
	if bucket == nil {
		bucket = o.storage.detachedReset(ownedBucket.key)
	}
	if bucket == nil {
		return errStoredEdgeAddNeedsOwner
	}
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	pending, ok := bucket.reader.(*pendingStoredEdgeReader[S, T])
	if !ok {
		return errStoredEdgeAddNeedsOwner
	}
	owned := 0
	for _, row := range pending.sources {
		if o.matches(row) {
			owned++
		}
	}
	if owned != len(ownedBucket.rows) || ownedBucket.pruneDigest != nil && pending.expiryOwner != o.token {
		return errStoredEdgeAddNeedsOwner
	}
	resetCommitted, createHeader := false, false
	expectedHeader := ownedBucket.header
	var floorCut edgeCausalPreimage
	if pending.reset == nil {
		header, found, err := rows.GetEdge(snapshot, generation, ownedBucket.key)
		if err != nil {
			return err
		}
		if found {
			if header != ownedBucket.header {
				return errStoredEdgeAddNeedsOwner
			}
		} else {
			if !ownedBucket.sharedHeader || !pending.created || !pending.sharedHeader || ownedBucket.header != (graphstore.Edge{}) {
				return errStoredEdgeAddNeedsOwner
			}
			if err := rows.VerifyNoEdgeRows(ctx, snapshot, generation, ownedBucket.key); err != nil {
				return err
			}

			createHeader = true
		}
		floorCut, err = readStoredEdgeCausalFloors(ctx, rows, view, ownedBucket.key, ownedBucket.header, found)
		if err != nil {
			return err
		}
		if !floorCut.sameFloors(ownedBucket.floorCut) {
			return errStoredEdgeAddNeedsOwner
		}
	} else {
		var err error
		resetCommitted, err = pending.reset.verifyAddCut(ctx, view, ownedBucket.header)
		if err != nil {
			return err
		}
		if !pending.resetPending && !resetCommitted {
			return errStoredEdgeAddNeedsOwner
		}
		if resetCommitted {
			expectedHeader = pending.reset.after.header
		}
	}
	checkSharedHeader := ownedBucket.sharedHeader && pending.reset == nil
	if checkSharedHeader {
		if !edgeAddFloorFree(floorCut.state()) {
			return errStoredEdgeAddNeedsOwner
		}
		if !ownedBucket.edgeOnly {
			for _, endpoint := range [...]S{ownedBucket.key.Tail, ownedBucket.key.Head} {
				if _, owned := o.endpoints[endpoint]; owned {
					continue
				}
				live, err := rows.HasVertexAt(view.Rows(), endpoint, o.appliedAt)
				if err != nil {
					return err
				}
				if !live {
					return errStoredEdgeAddNeedsOwner
				}
			}
		}
	}
	changed := false
	if ownedBucket.pruneDigest != nil {
		var err error
		changed, err = stageOwnedExpiredEdgeSources(ctx, rows, snapshot, batch, generation, ownedBucket.key, o.appliedAt, *ownedBucket.pruneDigest, ownedBucket.rows)
		if err != nil {
			return err
		}
	}
	for _, row := range ownedBucket.rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		change, exists := bucket.changes[row.ID]
		if !exists {
			return errStoredEdgeAddNeedsOwner
		}
		if change.deleted {
			if createHeader {
				return errStoredEdgeAddNeedsOwner
			}
			continue
		}
		if checkSharedHeader {
			_, found, err := rows.GetFloor(snapshot, generation, graphstore.FloorKey[S]{
				Kind: graphstore.ContributionTombstone, Tail: ownedBucket.key.Tail, Head: ownedBucket.key.Head, ContribID: row.ID.ContribID,
			})
			if err != nil {
				return err
			}
			if found {
				return errStoredEdgeAddNeedsOwner
			}
		}
		if !change.source.Equal(row.Source) {
			return errStoredEdgeAddNeedsOwner
		}
		actual, found, err := rows.GetSource(snapshot, generation, ownedBucket.key, row.ID)
		if err != nil {
			return err
		}
		// Before the reset is durable, the Add publishes its original
		// Source even when the applied reset hides it. Afterward only the
		// original WAL outcome advances for a masked Source.
		if resetCommitted && !pending.reset.effect.keeps(row.ID, row.Source) {
			if found {
				return errStoredEdgeAddNeedsOwner
			}
			continue
		}
		if found && actual.Equal(row.Source) {
			continue
		}
		if found != (row.before != nil) || found && !actual.Equal(*row.before) {
			return errStoredEdgeAddNeedsOwner
		}
		if err := rows.ReplaceSource(batch, generation, ownedBucket.key, row.ID, row.before, &row.Source); err != nil {
			return err
		}
		changed = true
	}
	if createHeader {
		return rows.PutEdge(batch, generation, ownedBucket.key, ownedBucket.header)
	}
	if changed {
		return rows.TouchEdgeSourceRevision(ctx, batch, generation, ownedBucket.key, expectedHeader)
	}
	return nil
}

func (o *StoredEdgeAddOwner[S, T]) matches(row storedEdgeAppendSource) bool {
	return row.owner == o.token
}

// StoragePublished removes this owner's overlay entries. The durable
// Sources are now part of each base, so the applied folds remain unchanged.
// The caller must hold its serving publication cut.
func (o *StoredEdgeAddOwner[S, T]) StoragePublished() {
	_ = o.publishRows(false)
}

// StorageRepairPublished releases a repaired Source owner when its stage
// no longer holds the graph locks. A temporary bucket can then be omitted.
func (o *StoredEdgeAddOwner[S, T]) StorageRepairPublished() error {
	if o == nil || o.WALOnly() {
		return nil
	}
	o.cache.mu.Lock()
	defer o.cache.mu.Unlock()
	if o.cache.publicationGate != nil {
		o.cache.publicationGate.Lock()
		defer o.cache.publicationGate.Unlock()
	}
	return o.publishRows(true)
}

// StorageFiniteEndpointsSettled rechecks the endpoints of this original's
// accepted buckets after the publisher acknowledges all floor witnesses.
func (o *StoredEdgeAddOwner[S, T]) StorageFiniteEndpointsSettled(ctx context.Context) error {
	if o == nil || o.WALOnly() || len(o.buckets) == 0 || !o.storage.requestsFiniteConnectedOmission {
		return nil
	}
	c := o.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.storage != o.storage || (o.storage.receiptVertexHeaders && o.lineage != o.storage.settledEdgeHeaderLineage) ||
		!c.releasesFiniteConnectedVerticesLocked() {
		return nil
	}
	// A different original may have promoted the endpoint while both
	// owners were pending. The last acknowledgement can settle it using
	// the bucket it already owns.
	var keys []S
	for _, bucket := range o.buckets {
		for _, key := range [...]S{bucket.key.Tail, bucket.key.Head} {
			_, expiry, present, cold := c.vertices.PeekResident(key)
			if present && cold && !expiry.IsZero() {
				keys = append(keys, key)
			}
		}
	}
	return c.storageVerticesSettledLocked(ctx, uniqueVertexKeys(keys), nil)
}

// StorageScopedAppendPublished releases a successfully published overlapping
// append while its stage still owns both graph locks.
func (tx *EdgeAddTransaction[S, T]) StorageScopedAppendPublished() error {
	if tx == nil || tx.closed || !tx.OverlapsStoredEdgeAddOwner() {
		return errStorageStageClosed
	}
	return tx.stage.storedOwner.publishRows(true)
}

func (o *StoredEdgeAddOwner[S, T]) publishRows(settle bool) error {
	if o == nil || o.WALOnly() {
		return nil
	}
	var settleErr error
	incidence := &o.storage.pendingProtectedIncidence
	incidence.mu.Lock()
	for _, ownedBucket := range o.buckets {
		bucket, lineage := o.releaseBucket(ownedBucket.key)
		key := EdgeKey[S](ownedBucket.key)
		incidence.release(key, o.token)
		if settle && bucket != nil && settleErr == nil {
			if err := o.cache.reelideSettledEdgeLocked(key, bucket, lineage); err != nil {
				settleErr = o.storage.fence(err)
			}
		}
	}
	incidence.mu.Unlock()
	var permanent []S
	settleEndpoints := settle && settleErr == nil && o.cache.usesSettledUnprojectedEdgeHeadersLocked()
	for key, expiry := range o.endpoints {
		o.cache.vertices.ReleaseValue(key)
		if settleEndpoints && expiry.IsZero() {
			permanent = append(permanent, key)
		}
	}
	if len(permanent) != 0 {
		return o.cache.storageVerticesSettledLocked(context.Background(), permanent, nil)
	}
	return settleErr
}

func (o *StoredEdgeAddOwner[S, T]) releaseBucket(key graphstore.EdgeKey[S]) (*weight, uint64) {
	bucket := o.cache.edges.bucket(key.Tail, key.Head)
	if bucket == nil {
		bucket = o.storage.detachedReset(key)
	}
	if bucket == nil {
		return nil, 0
	}
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	pending, ok := bucket.reader.(*pendingStoredEdgeReader[S, T])
	if !ok {
		return nil, 0
	}
	next := *pending
	// Any acknowledged Source has a committed header. Remaining owners
	// must now compare that header instead of allowing its absence.
	next.created = false
	if next.expiryOwner == o.token {
		next.pruneExpired, next.expiryOwner = false, nil
	}
	next.sources = slices.DeleteFunc(slices.Clone(pending.sources), func(row storedEdgeAppendSource) bool {
		if !o.matches(row) {
			return false
		}
		delete(bucket.changes, row.ID)
		return true
	})
	if len(next.sources) == len(pending.sources) {
		return nil, 0
	}
	if len(next.sources) != 0 || next.resetPending {
		bucket.reader = &next
		return nil, 0
	}
	if pending.reset != nil && pending.reset.effect.removeHeader {
		o.storage.releaseDetachedReset(key, bucket)
		return nil, 0
	}
	bucket.reader = pending.base
	if len(bucket.changes) == 0 {
		bucket.releaseWeightLocked()
		if next.reelideAfterAck {
			return bucket, next.lineage
		}
	}
	return nil, 0
}
