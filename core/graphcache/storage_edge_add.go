package graphcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// ErrProtectedEdgeAddEndpointChanged identifies a definite first-write
// refusal of a checked endpoint preimage. There is no accepted Add to repair.
var ErrProtectedEdgeAddEndpointChanged = errors.New("graphcache: stored Edge Add endpoint preimage changed")

type storedEdgeAppend[S comparable] struct {
	generation uint64
	lineage    uint64
	revision   uint64
	appliedAt  time.Time
	buckets    []*storedEdgeAppendBucket[S]
	endpoints  map[S]bool
	// Only non-live endpoints can be changed by an implicit Add.
	endpointPreimages map[S]storedEdgeEndpointBefore
	// These committed Vertices acquire a descriptor with their first
	// retained bucket. The Vertex stage owns any implicit revival.
	endpointPromotions   map[S]storedEdgeEndpointBefore
	protectedEndpoints   map[S]storedLogicalEndpoint
	unprojected          map[EdgeKey[S]]edgeCausalPreimage
	unprojectedEndpoints map[S]storedEdgeEndpointBefore

	writeDormantEndpoints bool
	// Only the first scoped implicit write checks the omitted endpoints.
	// After acceptance its original Source-only owner needs no Vertex edit.
	pendingEndpointPreimages map[S]storedLogicalEndpoint
	// An ordinary Append carries exact selected Vertex preimages for its
	// implicit writes through both the first writer and WAL repair.
	ordinaryRepairEndpoints map[S]storedVertexPhysicalRow
}

// ErrStoredEdgeAddNeedsStagedEndpoints means a Source-only append plan
// cannot revive an endpoint on an existing unprojected Edge.
var ErrStoredEdgeAddNeedsStagedEndpoints = errors.New("graphcache: stored Edge Add requires a staged endpoint writer")

type storedEdgeEndpointBefore struct {
	meta            graphstore.VertexMetadata
	present         bool
	retainOmission  bool // The checked endpoint needs no promotion.
	promotionDegree *graphstore.TopologyDegree
	receiptHeader   *graphstore.VertexHeader
	omittedBefore   *storedVertexBefore
}

func (b storedEdgeEndpointBefore) matches(meta graphstore.VertexMetadata, found bool) bool {
	return found == b.present && (!found || meta.HLC == b.meta.HLC && meta.Expiration.Equal(b.meta.Expiration))
}

type storedEdgeAppendBucket[S comparable] struct {
	plan          *stagedEdgeAddPlan[S]
	header        graphstore.Edge
	present       bool
	create        bool
	sharedHeader  bool
	edgeOnly      bool
	floorCut      edgeCausalPreimage
	summary       graph.EdgeSummary
	initialWeight float32
	sources       []storedEdgeAppendSource
	identities    map[graphstore.SourceID]struct{}
	mayExpire     bool
	pruneExpired  bool
	pruneDigest   *graphstore.ExpiredSourceDigest
}

type storedEdgeAppendSource struct {
	graphstore.SourceEntry
	requestIndex int
	prefixIndex  int
	before       *graphstore.Source
	owner        *storedEdgeAddOwnership
}

type storedEdgeAddResult[S comparable] struct {
	index, previous int
	bucket          *storedEdgeAppendBucket[S]
}

func compareStoredAppendSources(a, b storedEdgeAppendSource) int {
	return bytes.Compare(a.ID.ContribID[:], b.ID.ContribID[:])
}

func (c *GraphCache[S, T]) supportsStoredProtectedAddEndpointsLocked(items []EdgeItem[S]) bool {
	return len(items) != 0 && c.readsCertifiedServingEdgeFloorsLocked() && c.storage.readsSettledVertexBarriers() &&
		c.readsSettledVertexTombstones() && c.AppliedVertexTombstoneWitness().Certified() &&
		!slices.ContainsFunc(items, func(item EdgeItem[S]) bool { return !item.NoEndpointCreation })
}

// Clean cold buckets have certified retained sums. When their Sources are
// all live, requests that append strictly in canonical order can update each
// sum with one float32 addition per item. For an inversion or an insert
// before the committed tail, every request prefix gets its own exact fold.
// Pending Sources stay in memory; committed Sources stream from the cut.
func (s *stagedEdgeAdd[S, T]) planStoredEdgeAppend(ctx context.Context, items []EdgeItem[S], ts hlc.Timestamp, now time.Time,
	admission *WriteAdmission, view *graphstore.ReadView, vertexPreimages map[S]storedVertexBefore, logicalProtected bool,
) (err error) {
	c := s.cache
	if c.storage == nil {
		return errors.New("graphcache: committed Edge Add requires bound storage")
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	if c.storage.hasDetachedReset.Load() && !s.disjointDetachedNewBuckets {
		return nil
	}
	if ts == (hlc.Timestamp{}) || c.storage.recoveryExpired || !c.storage.sourceOrderVerified.Load() {
		return nil
	}
	ownsCut := view == nil
	if ownsCut {
		view, err = c.storage.read()
		if err != nil {
			return c.storage.fence(err)
		}
		defer func() {
			if closeErr := view.Close(); closeErr != nil {
				err = errors.Join(err, c.storage.fence(closeErr))
			}
		}()
	} else if err := c.storage.checkReadView(view); err != nil {
		return c.storage.fence(err)
	}
	defer func() {
		if err != nil && !errors.Is(err, ctx.Err()) && !errors.Is(err, ErrEdgeEndpointNotLive) &&
			!errors.Is(err, ErrStoredVertexPutPreimage) && !errors.Is(err, ErrStoredVertexAbsencePending) &&
			!errors.Is(err, errStoredEdgeAddNeedsOwner) {
			err = c.storage.fence(err)
		}
	}()
	if c.durableContributionTombstones.active {
		if err := c.checkContributionTombstoneWitness(ctx, view); err != nil {
			return err
		}
	}
	if err := c.storage.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
		return err
	}
	var protectedEndpoints map[S]storedLogicalEndpoint
	if logicalProtected {
		if err := c.checkAppliedVertexTombstoneWitness(ctx, view); err != nil {
			return err
		}
		protectedEndpoints = make(map[S]storedLogicalEndpoint)
	}
	rows := c.storage.rows
	var endpoints map[S]bool
	var endpointPreimages map[S]storedEdgeEndpointBefore
	readEndpoint := func(key S) (bool, error) {
		if live, seen := endpoints[key]; seen {
			return live, nil
		}
		if logicalProtected {
			proof, err := c.readStoredLogicalEndpointLocked(ctx, view, key, now, true, endpointIncidenceCommitted)
			if err != nil {
				return false, err
			}
			if proof.ownedAbsence {
				return false, ErrStoredVertexAbsencePending
			}
			if endpoints == nil {
				endpoints = make(map[S]bool)
			}
			live := proof.liveAt(now)
			endpoints[key], protectedEndpoints[key] = live, proof
			return live, nil
		}
		prior, checked := vertexPreimages[key]
		metadata, found := prior.meta, prior.present
		receiptHeader := prior.receiptHeader
		if !checked {
			if c.storage.receiptVertexHeaders && c.appliedVertexSlotLocked(key).kind == appliedVertexMissing {
				header, present, err := rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, key)
				if err != nil {
					return false, err
				}
				metadata, found, receiptHeader = header.Metadata, present, &header
			} else {
				var err error
				metadata, found, err = rows.GetVertexMetadata(view.Snapshot, view.Generation, key)
				if err != nil {
					return false, err
				}
			}
		}
		live := found && cache.IsLiveAt(metadata.Expiration, now)
		if endpoints == nil {
			endpoints = make(map[S]bool)
		}
		endpoints[key] = live
		if !live || c.storage.omitsPermanentIsolatedVertices && c.appliedVertexSlotLocked(key).kind == appliedVertexMissing {
			if endpointPreimages == nil {
				endpointPreimages = make(map[S]storedEdgeEndpointBefore)
			}
			endpointPreimages[key] = storedEdgeEndpointBefore{meta: metadata, present: found, receiptHeader: receiptHeader}
		}
		return live, nil
	}
	readEndpoints := func(item EdgeItem[S], requireLive bool) error {
		for _, key := range [...]S{item.Tail, item.Head} {
			live, err := readEndpoint(key)
			if err != nil {
				return err
			}
			if requireLive && !live {
				return ErrEdgeEndpointNotLive
			}
		}
		return nil
	}
	if admission != nil && admission.RequireLiveEndpoints {
		for _, item := range items {
			if err := readEndpoints(item, true); err != nil {
				return err
			}
		}
	}
	byKey := make(map[EdgeKey[S]]*storedEdgeAppendBucket[S], len(items))
	buckets := make([]*storedEdgeAppendBucket[S], 0, len(items))
	results := make(EdgeAddOutcomes, len(items))
	var unchanged []storedEdgeAddResult[S]
	var unprojected map[EdgeKey[S]]edgeCausalPreimage
	for index, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if item.ContribID.IsZero() {
			return nil
		}
		key := EdgeKey[S]{Tail: item.Tail, Head: item.Head}
		physical := graphstore.EdgeKey[S](key)
		bucket := byKey[key]
		if bucket == nil {
			var err error
			bucket, err = s.prepareStoredAppendBucket(ctx, view, key, now)
			if err != nil || bucket == nil {
				return err
			}
			preimage := bucket.floorCut
			if bucket.present && bucket.plan.before == nil {
				if unprojected == nil {
					unprojected = make(map[EdgeKey[S]]edgeCausalPreimage)
				}
				unprojected[key] = preimage
			}
			bucket.edgeOnly = true
			bucket.sharedHeader = !preimage.present && preimage.header == (graphstore.Edge{}) && edgeAddFloorFree(preimage.state()) &&
				(c.appliedEdgeTombstoneWitness().Certified() || !c.edgeHasFloorsLocked(key))
			if bucket.mayExpire {
				observed, err := rows.SummarizeEdgeSources(ctx, view.Snapshot, view.Generation, physical, preimage.header, now, nil)
				if err != nil {
					return err
				}
				bucket.summary, bucket.mayExpire = observed.EdgeSummary, observed.Expired
			}
			byKey[key] = bucket
			buckets = append(buckets, bucket)
		}

		floor, floorFound, err := c.readCommittedContributionFloorOnCut(ctx, view, EdgeContributionKey[S]{
			Tail: key.Tail, Head: key.Head, ContribID: item.ContribID,
		})
		if err != nil {
			return err
		}
		_, retainedContribution := c.edgeContributionTombstones.lookup(EdgeContributionKey[S]{
			Tail: key.Tail, Head: key.Head, ContribID: item.ContribID,
		})
		bucket.sharedHeader = bucket.sharedHeader && !floorFound && !retainedContribution
		state := bucket.floorCut.state()
		state.contribution = tombstoneEntry{ts: floor.HLC, expiration: floor.Expiration}
		id := graphstore.SourceID{ContribID: item.ContribID}
		effect := state.transition(addWrite, ts, now)
		var before *graphstore.Source
		if effect == appendSource {
			bucket.pruneExpired = bucket.mayExpire
			if bucket.hasPendingSource(id) {
				effect = duplicateSource
			} else {
				old, found, err := rows.GetSource(view.Snapshot, view.Generation, physical, id)
				if err != nil {
					return err
				}
				if found {
					if !bucket.present {
						return fmt.Errorf("%w: committed Add Source has no Edge header", graphstore.ErrInvalidRow)
					}
					if cache.IsLiveAt(old.Expiration, now) {
						effect = duplicateSource
					} else {
						before = &old
					}
				}
			}
		}
		results[index].Accepted = effect == appendSource
		if results[index].Accepted && (logicalProtected || !item.NoEndpointCreation) {
			bucket.edgeOnly = item.NoEndpointCreation
			if err := readEndpoints(item, false); err != nil {
				return err
			}
		}
		bucket.create = bucket.create || !bucket.present && results[index].Accepted
		if !results[index].Accepted || !cache.IsLiveAt(item.Expiration, now) {
			previous := -1
			if len(bucket.sources) != 0 {
				previous = bucket.sources[len(bucket.sources)-1].requestIndex
			}
			unchanged = append(unchanged, storedEdgeAddResult[S]{index: index, previous: previous, bucket: bucket})
			continue
		}
		bucket.sources = append(bucket.sources, storedEdgeAppendSource{
			SourceEntry: graphstore.SourceEntry{ID: id, Source: graphstore.Source{
				HLC: ts, Weight: item.Weight, Expiration: item.Expiration,
			}},
			requestIndex: index,
			prefixIndex:  len(bucket.sources),
			before:       before,
		})
		if bucket.identities != nil {
			bucket.identities[id] = struct{}{}
		}
	}
	captureEndpointOnly := ownsCut && s.canWriteDormantEndpoints && c.releasesFiniteConnectedVerticesLocked() &&
		(!c.storage.receiptVertexHeaders || s.canComposeDormantEndpoints)
	var sharedEndpoints map[S]struct{}
	if captureEndpointOnly && len(buckets) > 1 {
		captureEndpointOnly = s.canComposeDormantEndpoints
		if captureEndpointOnly {
			sharedEndpoints, captureEndpointOnly = storedAppendSharedEndpoints(buckets, endpoints, endpointPreimages)
		}
	}
	writeDormantEndpoints := false
	if captureEndpointOnly {
		// Prove the elapsed rows before planning any new incidence that
		// shares them. Request order still decides their final expiration.
		for _, bucket := range buckets {
			if bucket.writesRows() || !bucket.present || bucket.plan.before != nil || bucket.edgeOnly {
				continue
			}
			checked, err := c.captureBornExpiredAppendEndpoints(ctx, view, bucket.plan.key, endpoints, endpointPreimages)
			if errors.Is(err, ErrStoredVertexPutPreimage) {
				return nil
			}
			if err != nil {
				return err
			}
			writeDormantEndpoints = writeDormantEndpoints || checked
		}
	}
	writeBuckets := buckets[:0]
	var endpointPromotions map[S]storedEdgeEndpointBefore
	var unprojectedEndpoints map[S]storedEdgeEndpointBefore
	for _, bucket := range buckets {
		bucket.initialWeight = bucket.summary.Weight
		if !bucket.writesRows() {
			continue
		}
		if key := bucket.plan.key; bucket.present && bucket.plan.before == nil && !bucket.edgeOnly {
			// An implicit Vertex change on an unprojected Edge needs the
			// staged endpoint writer. A Source-only plan cannot own it.
			for _, endpoint := range [...]S{key.Tail, key.Head} {
				if _, checked := unprojectedEndpoints[endpoint]; checked {
					continue
				}
				meta, present, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, endpoint)
				if err != nil {
					return err
				}
				before := storedEdgeEndpointBefore{meta: meta, present: present}
				if !present || !cache.IsLiveAt(meta.Expiration, now) {
					if !s.canWriteDormantEndpoints {
						return errors.Join(errStoredEdgeAddNeedsOwner, ErrStoredEdgeAddNeedsStagedEndpoints)
					}
					if c.pendingVertexAbsenceLocked(endpoint) != nil {
						return ErrStoredVertexAbsencePending
					}
					header, err := readVertexHeaderMatching(ctx, rows, view.Snapshot, view.Generation, endpoint, before)
					if err != nil {
						return err
					}
					before.receiptHeader = &header
					if before.present && c.storage.receiptVertexHeaders && c.releasesFiniteConnectedVerticesLocked() &&
						!before.meta.Expiration.IsZero() && c.appliedVertexSlotLocked(endpoint).kind == appliedVertexMissing {
						degree, err := c.selectedVertexReleaseDegreeLocked(ctx, view, endpoint)
						if err != nil {
							return err
						}
						if degree != (graphstore.TopologyDegree{}) {
							if err := c.checkConnectedVertexFloorsOnCutLocked(ctx, view, endpoint); err != nil {
								return err
							}
							if err := c.captureStoredReceiptAppendEndpoint(view, endpoint, &before, degree); err != nil {
								return err
							}
						}
					}
					if endpointPreimages == nil {
						endpointPreimages = make(map[S]storedEdgeEndpointBefore)
					}
					// The endpoint-only pass may already own the exact physical row.
					preimage := before
					if checked := endpointPreimages[endpoint].omittedBefore; checked != nil {
						preimage.omittedBefore = checked
					}
					endpointPreimages[endpoint] = preimage
					writeDormantEndpoints = true
				}
				if unprojectedEndpoints == nil {
					unprojectedEndpoints = make(map[S]storedEdgeEndpointBefore)
				}
				unprojectedEndpoints[endpoint] = before
			}
		}
		if bucket.create {
			if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, graphstore.EdgeKey[S](bucket.plan.key)); err != nil {
				return err
			}
			// Protected replay may retain a Source with a truly absent
			// endpoint. A committed omitted endpoint needs its descriptor
			// before the first retained bucket becomes visible.
			key := bucket.plan.key
			for _, endpoint := range [...]S{key.Tail, key.Head} {
				if _, planned := endpointPromotions[endpoint]; planned {
					continue
				}
				if logicalProtected {
					if proof := protectedEndpoints[endpoint]; proof.promote {
						if endpointPromotions == nil {
							endpointPromotions = make(map[S]storedEdgeEndpointBefore)
						}
						endpointPromotions[endpoint] = proof.before
					}
					continue
				}
				prior := vertexPreimages[endpoint]
				if prior.connected != nil || prior.physicalDegree != nil && prior.meta.Expiration.IsZero() {
					// The mixed writer rechecks the omitted endpoint on
					// the same lineage. It can also keep a permanent
					// descriptor omitted through first incidence.
					continue
				}
				kind := c.appliedVertexSlotLocked(endpoint).kind
				switch kind {
				case appliedVertexWarm, appliedVertexCold:
					continue
				}
				live, err := readEndpoint(endpoint)
				if err != nil {
					return err
				}
				before := endpointPreimages[endpoint]
				if !live && !before.present {
					continue
				}
				settledTopology := c.usesSettledUnprojectedEdgeHeadersLocked()
				if _, shared := sharedEndpoints[endpoint]; shared {
					if !live {
						if prior := before.omittedBefore; prior == nil || prior.connected == nil {
							return nil
						}
						// The Vertex writer already owns the row and selected
						// degree. The new header needs no second promotion.
						continue
					}
					prior, _, err := c.readStoredAppendVertexPreimageLocked(ctx, view, endpoint, before.meta, before.present)
					if errors.Is(err, ErrStoredVertexPutPreimage) {
						return nil
					}
					if err != nil {
						return err
					}
					if prior.connected == nil {
						return nil
					}
					before = storedEdgeEndpointBefore{meta: prior.meta, present: true, retainOmission: true, omittedBefore: &prior}
				} else if c.storage.topologyRequired && kind == appliedVertexMissing &&
					before.present && before.meta.Expiration.IsZero() &&
					(settledTopology || c.retainDanglingEdgeHistory && !c.isolatedVertexLocked(endpoint)) {
					// Certified durable headers can own a permanent endpoint's
					// incidence independently of the dangling-history policy.
					prior := storedVertexBefore{meta: before.meta, present: true}
					if _, err := c.readOmittedEndpointPreimageLocked(ctx, view, endpoint, &prior, true, nil, false); err != nil {
						return err
					}
					degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, endpoint)
					if err != nil {
						return err
					}
					before.promotionDegree = &degree
					before.retainOmission = settledTopology
				} else if err := c.checkStoredAppendFirstBucketEndpointLocked(ctx, view, endpoint, kind, &before, prior,
					ownsCut && (live || c.releasesFiniteConnectedVerticesLocked())); err != nil {
					return err
				}
				if endpointPromotions == nil {
					endpointPromotions = make(map[S]storedEdgeEndpointBefore)
				}
				endpointPromotions[endpoint] = before
			}
		}
		if bucket.create && bucket.sharedHeader && len(bucket.sources) != 0 {
			key := bucket.plan.key
			if err := readEndpoints(EdgeItem[S]{Tail: key.Tail, Head: key.Head}, false); err != nil {
				return err
			}
		}
		if len(bucket.sources) != 0 {
			if err := foldStoredEdgeAppend(ctx, rows, view, now, bucket, results); err != nil {
				return err
			}
		}
		plan := bucket.plan
		plan.after = newStoredWeight(bucket.header, bucket.summary)
		plan.after.makeCold()
		s.plans = append(s.plans, plan)
		writeBuckets = append(writeBuckets, bucket)
	}
	for _, result := range unchanged {
		weight := result.bucket.initialWeight
		if result.previous >= 0 {
			weight = results[result.previous].Effective
		}
		results[result.index].Effective = weight
	}
	s.storedAppend = &storedEdgeAppend[S]{
		generation: view.Generation, lineage: view.Lineage(), revision: view.Revision,
		appliedAt: now, buckets: writeBuckets, endpoints: endpoints, endpointPreimages: endpointPreimages, endpointPromotions: endpointPromotions,
		writeDormantEndpoints: writeDormantEndpoints,
		protectedEndpoints:    protectedEndpoints, unprojected: unprojected, unprojectedEndpoints: unprojectedEndpoints,
	}
	s.results = results
	return nil
}

func (b *storedEdgeAppendBucket[S]) writesRows() bool {
	return len(b.sources) != 0 || b.pruneExpired || b.create
}

// A new header can share a live endpoint without changing it, or use an
// elapsed row that the endpoint-only stage proves and replaces.
func storedAppendSharedEndpoints[S comparable](buckets []*storedEdgeAppendBucket[S], live map[S]bool,
	preimages map[S]storedEdgeEndpointBefore,
) (map[S]struct{}, bool) {
	var endpointOnly map[S]bool
	for _, b := range buckets {
		if b.writesRows() || !b.present || b.plan.before != nil || b.edgeOnly {
			continue
		}
		if endpointOnly == nil {
			endpointOnly = make(map[S]bool)
		}
		key := b.plan.key
		dormant := preimages[key.Tail].present && !live[key.Tail] || preimages[key.Head].present && !live[key.Head]
		endpointOnly[key.Tail] = endpointOnly[key.Tail] || dormant
		endpointOnly[key.Head] = endpointOnly[key.Head] || dormant
	}
	if len(endpointOnly) == 0 {
		return nil, true
	}
	var shared map[S]struct{}
	for _, b := range buckets {
		if !b.create {
			continue
		}
		for _, endpoint := range [...]S{b.plan.key.Tail, b.plan.key.Head} {
			dormant, overlaps := endpointOnly[endpoint]
			if !overlaps {
				continue
			}
			before := preimages[endpoint]
			if !dormant || b.edgeOnly || len(b.sources) == 0 || !before.present {
				return nil, false
			}
			if expiry := before.meta.Expiration; live[endpoint] && !expiry.IsZero() {
				for _, row := range b.sources {
					if until := row.Source.Expiration; until.IsZero() || until.After(expiry) {
						return nil, false
					}
				}
			}
			if shared == nil {
				shared = make(map[S]struct{})
			}
			shared[endpoint] = struct{}{}
		}
	}
	return shared, true
}

// A born-expired Source may still replace an elapsed endpoint's physical
// row. The Vertex stage owns that preimage even when no Source is written.
func (c *GraphCache[S, T]) captureBornExpiredAppendEndpoints(ctx context.Context, view *graphstore.ReadView, edge EdgeKey[S],
	live map[S]bool, preimages map[S]storedEdgeEndpointBefore,
) (bool, error) {
	endpoints := [...]S{edge.Tail, edge.Head}
	for _, key := range endpoints {
		if !live[key] && (!preimages[key].present || c.appliedVertexSlotLocked(key).kind != appliedVertexMissing) {
			return false, nil
		}
	}
	checked := false
	for _, key := range endpoints {
		before := preimages[key]
		if live[key] || before.omittedBefore != nil {
			continue
		}
		prior, _, err := c.readStoredAppendVertexPreimageLocked(ctx, view, key, before.meta, true)
		if err != nil {
			return false, err
		}
		if prior.connected == nil {
			return false, ErrStoredVertexPutPreimage
		}
		if c.storage.receiptVertexHeaders {
			if before.receiptHeader == nil {
				return false, ErrStoredVertexPutPreimage
			}
			prior.receiptHeader = before.receiptHeader
		}
		before.omittedBefore = &prior
		preimages[key] = before
		checked = true
	}
	return checked, nil
}

func (b *storedEdgeAppendBucket[S]) hasPendingSource(id graphstore.SourceID) bool {
	if b.identities != nil {
		_, found := b.identities[id]
		return found
	}
	if len(b.sources) == 0 {
		return false
	}
	last := b.sources[len(b.sources)-1].ID
	switch bytes.Compare(last.ContribID[:], id.ContribID[:]) {
	case -1:
		return false
	case 0:
		return true
	}
	b.identities = make(map[graphstore.SourceID]struct{}, len(b.sources)+1)
	for _, source := range b.sources {
		b.identities[source.ID] = struct{}{}
	}
	_, found := b.identities[id]
	return found
}

func foldStoredEdgeAppend[S comparable, T any](ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, now time.Time, b *storedEdgeAppendBucket[S], results EdgeAddOutcomes) error {
	sources := b.sources
	ordered := slices.IsSortedFunc(sources, compareStoredAppendSources)
	if !ordered {
		slices.SortFunc(sources, compareStoredAppendSources)
	}
	key := graphstore.EdgeKey[S](b.plan.key)
	first := sources[0]
	tail := true
	var err error
	if b.present {
		tail, err = rows.SourceFollowsBucket(ctx, view, key, first.ID, first.Source.HLC)
		if err != nil {
			return err
		}
	}
	if tail && ordered {
		for _, row := range sources {
			b.summary.AddSource(row.Source.Weight, row.Source.Expiration, true)
			results[row.requestIndex] = EdgeAddOutcome{Effective: b.summary.Weight, Accepted: true}
		}
		return nil
	}
	if len(sources) == 1 && !b.pruneExpired {
		b.summary, err = rows.SummarizeEdgeWithAdd(ctx, view, key, b.header, first.SourceEntry, now)
		if err != nil {
			return err
		}
		results[first.requestIndex] = EdgeAddOutcome{Effective: b.summary.Weight, Accepted: true}
		return nil
	}

	// Earlier prefixes need only their rounded sum. The final prefix also
	// supplies the retained bucket's TTL and Source identity accounting.
	weights := make([]float32, len(sources)-1)
	var committedPrefix float32
	if tail {
		committedPrefix = b.summary.Weight
	} else {
		b.summary = graph.EdgeSummary{}
	}
	// Prefixes untouched by any new Source still share the committed sum.
	// Initialize each prefix only when it first diverges from that sum.
	started := len(weights)
	addPending := func(row storedEdgeAppendSource) {
		for i := row.prefixIndex; i < started; i++ {
			weights[i] = committedPrefix
		}
		started = min(started, row.prefixIndex)
		for i := row.prefixIndex; i < len(weights); i++ {
			weights[i] += row.Source.Weight
		}
		b.summary.AddSource(row.Source.Weight, row.Source.Expiration, true)
	}
	if tail {
		for _, row := range sources {
			addPending(row)
		}
	} else {
		err := mergeStoredEdgeAppendSources(ctx, rows, view, key, b.header, sources, now, func(id graphstore.SourceID, old graphstore.Source) error {
			if started != 0 {
				committedPrefix += old.Weight
			}
			for i := started; i < len(weights); i++ {
				weights[i] += old.Weight
			}
			b.summary.AddSource(old.Weight, old.Expiration, id.ContribID != (ContribID{}))
			return nil
		}, func(row storedEdgeAppendSource) error {
			addPending(row)
			return nil
		})
		if err != nil {
			return err
		}
	}
	for _, row := range sources {
		weight := b.summary.Weight
		if row.prefixIndex < len(weights) {
			weight = weights[row.prefixIndex]
		}
		results[row.requestIndex] = EdgeAddOutcome{Effective: weight, Accepted: true}
	}
	return nil
}

// mergeStoredEdgeAppendSources merges ordered, explicit Adds with the pinned
// rows. An identical publication already visible in storage is emitted once.
func mergeStoredEdgeAppendSources[S comparable, T any](ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key graphstore.EdgeKey[S], header graphstore.Edge, sources []storedEdgeAppendSource, cutoff time.Time, stored func(graphstore.SourceID, graphstore.Source) error, pending func(storedEdgeAppendSource) error) error {
	return mergeStoredEdgeSources(ctx, sources, func(visit func(graphstore.SourceID, graphstore.Source) error) error {
		return rows.VisitOrderedEdgeSources(ctx, view, key, header, func(id graphstore.SourceID, source graphstore.Source) error {
			if !cutoff.IsZero() && !cache.IsLiveAt(source.Expiration, cutoff) {
				return nil
			}
			return visit(id, source)
		})
	}, stored, pending)
}

func mergeStoredEdgeSources(ctx context.Context, sources []storedEdgeAppendSource, scan func(func(graphstore.SourceID, graphstore.Source) error) error, stored func(graphstore.SourceID, graphstore.Source) error, pending func(storedEdgeAppendSource) error) error {
	next := 0
	err := scan(func(id graphstore.SourceID, source graphstore.Source) error {
		for next < len(sources) {
			row := sources[next]
			if source.HLC.Less(row.Source.HLC) {
				break
			}
			if row.Source.HLC == source.HLC {
				order := bytes.Compare(row.ID.ContribID[:], id.ContribID[:])
				if order > 0 {
					break
				}
				if order == 0 {
					if !row.Source.Equal(source) {
						return fmt.Errorf("%w: pending Source differs from its published row", graphstore.ErrInvalidRow)
					}
					next++
					return pending(row)
				}
			}
			if err := pending(row); err != nil {
				return err
			}
			next++
		}
		return stored(id, source)
	})
	if err != nil {
		return err
	}
	for _, row := range sources[next:] {
		if err := pending(row); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s *stagedEdgeAdd[S, T]) prepareStoredAppendBucket(ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], now time.Time) (*storedEdgeAppendBucket[S], error) {
	c := s.cache
	before := c.edges.bucket(key.Tail, key.Head)
	projection := c.appliedEdgeHeaderLocked(key, before)
	if projection.kind == appliedEdgeDirty || projection.kind == appliedEdgeOwnedAbsence {
		return nil, nil
	}
	committed, err := c.readSettledEdgeWritePreimageLocked(ctx, view, key)
	if errors.Is(err, errStoredEdgeAddNeedsOwner) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if committed.present && projection.kind == appliedEdgeUnprojected && c.usesSettledUnprojectedEdgeHeadersLocked() {
		header, present, err := c.readSettledUnprojectedEdgeHeaderLocked(ctx, view, key)
		if err != nil {
			return nil, err
		}
		if !present || header != committed.header {
			return nil, fmt.Errorf("%w: stored Add differs from its settled Edge header", graphstore.ErrInvalidRow)
		}
		return &storedEdgeAppendBucket[S]{
			plan: &stagedEdgeAddPlan[S]{key: key}, header: header, present: true, floorCut: committed,
			mayExpire: true, // Read the exact live fold from this pin.
		}, nil
	}
	if err := committed.requireCompleteProjection(projection); err != nil {
		return nil, err
	}
	if !committed.present {
		return &storedEdgeAppendBucket[S]{plan: &stagedEdgeAddPlan[S]{key: key}, floorCut: committed}, nil
	}
	tailID, headID, found := c.edges.lookupIDs(key.Tail, key.Head)
	if !found {
		return nil, fmt.Errorf("%w: committed Edge Add dictionary drift", graphstore.ErrInvalidRow)
	}
	plan := &stagedEdgeAddPlan[S]{key: key, tailID: tailID, headID: headID, before: before}
	mayExpire := projection.summaryInvalid || !cache.IsLiveAt(projection.summary.Earliest, now)
	return &storedEdgeAppendBucket[S]{
		plan: plan, header: committed.header, present: true, floorCut: committed,
		summary: projection.summary, mayExpire: mayExpire,
	}, nil
}

// storedAppendEndpointClocks takes revival stamps from the same committed
// cut that decided liveness. The existing undo slots must agree before
// applying an endpoint postimage. An incompatible applied slot can only
// be planned by the ordinary applied-view route.
func (s *stagedEdgeAdd[S, T]) storedAppendEndpointClocks(vertex *stagedVertexMutation[S, T]) (map[S]hlc.Timestamp, error) {
	var clocks map[S]hlc.Timestamp
	for _, key := range vertex.keys {
		before, observed := s.storedAppend.endpointPreimages[key]
		slot := vertex.slots[key]
		if !observed || slot.cold && (!before.present || !slot.expiration.Equal(before.meta.Expiration)) {
			return nil, s.cache.storage.fence(fmt.Errorf("%w: Edge Add endpoint differs from its selected preimage", graphstore.ErrInvalidRow))
		}
		if (slot.present || slot.omitted) != before.present || slot.present && !slot.cold {
			return nil, graphstore.ErrGenerationChanged
		}
		if before.meta.HLC != (hlc.Timestamp{}) {
			if clocks == nil {
				clocks = make(map[S]hlc.Timestamp)
			}
			clocks[key] = before.meta.HLC
		}
	}
	return clocks, nil
}

// The writer borrows a later physical revision if unrelated service rows
// advanced the store. A changed endpoint cannot authorize replaying the
// old implicit Vertex postimage onto that cut.
func (s *stagedEdgeAdd[S, T]) checkStoredAppendEndpointPreimages(
	ctx context.Context, rows *graphstore.Rows[S, T], snap *tarp.Snapshot, gen uint64,
) error {
	for _, key := range s.vertex.keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		before := s.storedAppend.endpointPreimages[key]
		if before.receiptHeader != nil {
			if prior := before.omittedBefore; prior != nil && prior.receiptHeader != nil {
				// The Vertex stage already matched this exact header, floors and
				// degree on the same writer cut. Check the actual attachment, too.
				_, found, err := rows.GetVertexBytesWithReadCharge(ctx, snap, gen, key, nil)
				if err != nil {
					return errors.Join(ErrStoredVertexWriterPreimage, err)
				}
				if !found {
					return errors.Join(ErrStoredVertexWriterPreimage, graphstore.ErrInvalidRow)
				}
				continue
			}
			if _, err := readVertexHeaderMatching(ctx, rows, snap, gen, key, before); err != nil {
				return s.cache.storage.fence(err)
			}
			continue
		}
		meta, found, err := rows.GetVertexMetadata(snap, gen, key)
		if err != nil {
			return s.cache.storage.fence(err)
		}
		if !before.matches(meta, found) {
			return s.cache.storage.fence(fmt.Errorf("%w: Edge Add endpoint changed before publication", graphstore.ErrInvalidRow))
		}
	}
	return nil
}

// The service publication gate keeps graph rows stable while Search may
// advance a service-only revision. Recheck the affected header and identities.
func (s *stagedEdgeAdd[S, T]) stageSourceAppend(ctx context.Context, rows *graphstore.Rows[S, T], snap *tarp.Snapshot, b graphstore.Writer, gen uint64) error {
	return s.cache.storage.withBorrowedEdgeFloorCut(ctx, snap, gen, func(view *graphstore.ReadView) error {
		return s.stageSourceAppendOnCut(ctx, rows, view, b)
	})
}

func (s *stagedEdgeAdd[S, T]) stageSourceAppendOnCut(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, b graphstore.Writer) error {
	snap, gen := view.Snapshot, view.Generation
	e := s.storedAppend
	if gen != e.generation || view.Lineage() != e.lineage {
		return fmt.Errorf("%w: Edge Add crossed a graph generation", graphstore.ErrInvalidRow)
	}
	if err := s.checkStoredAppendEndpointRows(ctx, rows, view); err != nil {
		return err
	}
	if len(e.ordinaryRepairEndpoints) != 0 {
		keys := make(map[EdgeKey[S]]struct{}, len(e.buckets))
		for _, bucket := range e.buckets {
			keys[bucket.plan.key] = struct{}{}
		}
		if err := s.cache.checkStoredDisjointEdgeEndpoints(ctx, view, keys, e.ordinaryRepairEndpoints); err != nil {
			return err
		}
	}
	for key, before := range e.unprojected {
		header, present, err := s.cache.readSettledUnprojectedEdgeHeaderLocked(ctx, view, key)
		if err != nil {
			return err
		}
		if !present || header != before.header {
			return fmt.Errorf("%w: settled Edge Add header changed before publication", graphstore.ErrInvalidRow)
		}
		current, err := readStoredEdgeCausalFloors(ctx, rows, view, graphstore.EdgeKey[S](key), header, true)
		if err != nil {
			return err
		}
		if !current.equal(before) {
			return fmt.Errorf("%w: settled Edge Add floors changed before publication", graphstore.ErrInvalidRow)
		}
	}
	for _, bucket := range e.buckets {
		key := graphstore.EdgeKey[S](bucket.plan.key)
		if _, unprojected := e.unprojected[bucket.plan.key]; !unprojected {
			current, err := readStoredEdgeCausalPreimage(ctx, rows, view, key)
			if err != nil {
				return err
			}
			if !current.equal(bucket.floorCut) {
				return fmt.Errorf("%w: Edge Add predecessor changed before publication", graphstore.ErrInvalidRow)
			}
		}
		_, tailOmitted := e.pendingEndpointPreimages[key.Tail]
		_, headOmitted := e.pendingEndpointPreimages[key.Head]
		if !bucket.edgeOnly && (tailOmitted || headOmitted) {
			if err := rows.CheckIncomingEdge(snap, gen, key); err != nil {
				return s.cache.storage.fence(err)
			}
		}
		if bucket.create {
			if err := rows.VerifyNoEdgeRows(ctx, snap, gen, key); err != nil {
				return err
			}
		}
		var changed bool
		var err error
		if bucket.pruneDigest != nil {
			changed, err = stageOwnedExpiredEdgeSources(ctx, rows, snap, b, gen, key, e.appliedAt, *bucket.pruneDigest, bucket.sources)
		} else if bucket.pruneExpired {
			replacements := make(map[graphstore.SourceID]struct{}, len(bucket.sources))
			for _, source := range bucket.sources {
				replacements[source.ID] = struct{}{}
			}
			changed, err = retireStoredEdgeSources(ctx, rows, snap, b, gen, key, e.appliedAt, func(id graphstore.SourceID) bool {
				_, replacing := replacements[id]
				return replacing
			})
		}
		if err != nil {
			return err
		}
		for _, source := range bucket.sources {
			actual, found, err := rows.GetSource(snap, gen, key, source.ID)
			if err != nil {
				return err
			}
			if found != (source.before != nil) || found && !actual.Equal(*source.before) {
				return fmt.Errorf("%w: Edge Add source changed before publication", graphstore.ErrInvalidRow)
			}
			if found && actual.Equal(source.Source) {
				continue
			}
			if err := rows.ReplaceSource(b, gen, key, source.ID, source.before, &source.Source); err != nil {
				return err
			}
			changed = true
		}
		if bucket.create {
			if err := rows.PutEdge(b, gen, key, bucket.header); err != nil {
				return err
			}
		} else if changed {
			if err := rows.TouchEdgeSourceRevision(ctx, b, gen, key, bucket.header); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *stagedEdgeAdd[S, T]) checkStoredAppendEndpointRows(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView) error {
	store := s.cache.storage
	snap, gen := view.Snapshot, view.Generation
	for key, before := range s.storedAppend.unprojectedEndpoints {
		if err := ctx.Err(); err != nil {
			return err
		}
		if before.receiptHeader != nil {
			if _, err := readVertexHeaderMatching(ctx, rows, snap, gen, key, before); err != nil {
				return store.fence(err)
			}
			if before.omittedBefore != nil {
				if err := s.checkStoredReceiptAppendEndpoint(ctx, view, key, before.omittedBefore); err != nil {
					return err
				}
				if err := checkStoredEndpointDegree(rows, snap, gen, key, *before.promotionDegree); err != nil {
					return store.fence(err)
				}
			}
			continue
		}
		meta, found, err := rows.GetVertexMetadata(snap, gen, key)
		if err != nil {
			return store.fence(err)
		}
		if !before.matches(meta, found) {
			return refusedStoredEdgeAddEndpoint("metadata")
		}
	}
	proofs := s.storedAppend.protectedEndpoints
	if len(s.storedAppend.pendingEndpointPreimages) != 0 {
		proofs = s.storedAppend.pendingEndpointPreimages
	}
	if proofs != nil {
		if err := s.cache.checkAppliedVertexTombstoneWitness(ctx, view); err != nil {
			return err
		}
		return s.checkStoredLogicalAppendEndpoints(ctx, rows, view, proofs)
	}
	for key, before := range s.storedAppend.endpointPromotions {
		if err := ctx.Err(); err != nil {
			return err
		}
		if prior := before.omittedBefore; prior != nil {
			if prior.connected != nil {
				if err := s.cache.checkAppliedVertexTombstoneWitness(ctx, view); err != nil {
					return err
				}
				got, _, err := store.physicalVertexRow(view, key)
				if err != nil {
					return errors.Join(ErrStoredVertexWriterPreimage, err)
				}
				want := storedVertexPhysicalRow{preimage: prior.physicalOnly(), payload: prior.connected.payload}
				if got != want {
					return errors.Join(ErrStoredVertexWriterPreimage, graphstore.ErrInvalidRow)
				}
				// The new incidence is staged in memory, not on the selected cut.
				if err := checkStoredEndpointDegree(rows, snap, gen, key, prior.connected.degree); err != nil {
					return errors.Join(ErrStoredVertexWriterPreimage, err)
				}
				continue
			}
			if err := s.checkStoredReceiptAppendEndpoint(ctx, view, key, prior); err != nil {
				return err
			}
		}
		meta, found, err := rows.GetVertexMetadata(snap, gen, key)
		if err != nil {
			return store.fence(err)
		}
		if !before.matches(meta, found) {
			return store.fence(fmt.Errorf("%w: promoted Edge endpoint changed before publication", graphstore.ErrInvalidRow))
		}
		if err := checkStoredPromotedEndpoint(ctx, rows, snap, gen, key, before); err != nil {
			return store.fence(err)
		}
	}
	return nil
}

func (s *stagedEdgeAdd[S, T]) checkStoredReceiptAppendEndpoint(ctx context.Context, view *graphstore.ReadView, key S, prior *storedVertexBefore) error {
	if err := s.cache.checkAppliedVertexTombstoneWitness(ctx, view); err != nil {
		return err
	}
	store := s.cache.storage
	current, err := store.readVertexFloors(view.Snapshot, view.Generation, key, *prior)
	if err != nil {
		return store.fence(err)
	}
	if current != *prior {
		return store.fence(fmt.Errorf("%w: staged Edge Add endpoint floors changed", graphstore.ErrInvalidRow))
	}
	return nil
}

func refusedStoredEdgeAddEndpoint(field string) error {
	return &tarp.OpError{Operation: "stage checked Edge Add", Phase: "prepare", Outcome: tarp.NotApplied,
		Err: fmt.Errorf("%w: %w (%s)", ErrProtectedEdgeAddEndpointChanged, graphstore.ErrGenerationChanged, field)}
}

// Compare the original physical preimage. The stage may already have
// increased applied incidence, so its after-image cannot certify this cut.
func (s *stagedEdgeAdd[S, T]) checkStoredLogicalAppendEndpoints(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, proofs map[S]storedLogicalEndpoint) error {
	store := s.cache.storage
	snap, gen := view.Snapshot, view.Generation
	for key, proof := range proofs {
		if err := ctx.Err(); err != nil {
			return err
		}
		meta, present, err := rows.GetVertexMetadata(snap, gen, key)
		if err != nil {
			return store.fence(err)
		}
		if !proof.before.matches(meta, present) {
			return refusedStoredEdgeAddEndpoint("metadata")
		}
		if proof.degree == nil {
			continue
		}
		if proof.before.receiptHeader != nil {
			if _, err := readVertexHeaderMatching(ctx, rows, snap, gen, key, proof.before); err != nil {
				return store.fence(err)
			}
		} else if _, err := readVertexPrimaryMatching(rows, snap, gen, key, meta, present); err != nil {
			return store.fence(err)
		}
		ready, err := rows.HasTopologyStats(snap, gen)
		if err != nil {
			return store.fence(err)
		}
		if !ready {
			return store.fence(fmt.Errorf("%w: protected Edge Add lost its certified incidence", graphstore.ErrInvalidRow))
		}
		degree, err := rows.GetTopologyDegree(snap, gen, key)
		if err != nil {
			return store.fence(err)
		}
		if degree != *proof.degree {
			return refusedStoredEdgeAddEndpoint("incidence")
		}
	}
	return nil
}

// RetainStoredEdgeAppend keeps pending Sources in a cold applied-view journal
// when their WAL write definitely did not publish. scoped enables independent
// owners when the caller can route exact WAL retries to those owners. The
// caller must still own the stage and the service publication gate.
func (tx *EdgeAddTransaction[S, T]) RetainStoredEdgeAppend(scoped bool) error {
	_, err := tx.retainStoredEdgeAppend(scoped, false)
	return err
}

// TryRetainScopedStoredEdgeAppend transfers a definitely rejected stage
// only when its original rows can be repaired independently. A false result
// leaves the stage open for Abort.
func (tx *EdgeAddTransaction[S, T]) TryRetainScopedStoredEdgeAppend() (bool, error) {
	return tx.retainStoredEdgeAppend(true, true)
}

// RetainGraphOnlyStoredEdgeAppend uses exact custody for a rejected selected
// Source-only expiry edit, and the existing retained path for other shapes.
// A false result leaves the transaction open for Abort.
func (tx *EdgeAddTransaction[S, T]) RetainGraphOnlyStoredEdgeAppend() (bool, error) {
	if tx == nil || tx.closed || tx.stage.storedAppend == nil {
		return false, errStorageStageClosed
	}
	return tx.retainStoredEdgeAppend(true, tx.stage.ownsSelectedAppendExpiryScope())
}

func (tx *EdgeAddTransaction[S, T]) retainStoredEdgeAppend(scoped, requireOwner bool) (bool, error) {
	if tx == nil || tx.closed || tx.stage.storedAppend == nil {
		return false, errStorageStageClosed
	}
	stage := tx.stage
	if count := len(stage.storedAppend.unprojected); count != 0 && count > stage.cache.storage.unprojectedEdgeCount {
		return false, stage.cache.storage.fence(fmt.Errorf("%w: retained Edge Adds exceed unprojected occupancy", graphstore.ErrInvalidRow))
	}
	if stage.overlapsStoredOwner {
		if !scoped {
			return false, errStoredEdgeAddNeedsOwner
		}
		// Every affected row group remains applied. All owners sharing a
		// group, including owners of other groups, must repair independently.
		for _, bucket := range stage.storedAppend.buckets {
			reader := bucket.plan.after.reader.(*pendingStoredEdgeReader[S, T])
			for _, row := range reader.sources {
				row.owner.isolated.Store(true)
			}
		}
		stage.retainedIncidence = true
		stage.storedAppend = nil
		return true, nil
	}
	if scoped && stage.storedOwner == nil {
		stage.captureStoredEdgeAddOwner()
	}
	if requireOwner {
		if stage.storedOwner == nil {
			return false, stage.cache.StorageError()
		}
		stage.storedOwner.token.isolated.Store(true)
	}
	for _, retained := range stage.storedAppend.buckets {
		plan := retained.plan
		_, unprojected := stage.storedAppend.unprojected[plan.key]
		bucket := plan.after
		bucket.mu.Lock()
		bucket.changes = make(sourceChanges, len(retained.sources))
		for _, row := range retained.sources {
			bucket.changes[row.ID] = sourceChange{source: row.Source}
		}
		var expiryOwner *storedEdgeAddOwnership
		if stage.storedOwner != nil && retained.pruneDigest != nil {
			expiryOwner = stage.storedOwner.token
		}
		bucket.reader = &pendingStoredEdgeReader[S, T]{
			base:            &storedEdgeReader[S, T]{store: stage.cache.storage, key: graphstore.EdgeKey[S](plan.key)},
			generation:      stage.storedAppend.generation,
			lineage:         stage.storedAppend.lineage,
			revision:        stage.storedAppend.revision,
			header:          retained.header,
			appliedAt:       stage.storedAppend.appliedAt,
			sources:         retained.sources,
			pruneExpired:    retained.pruneExpired,
			expiryOwner:     expiryOwner,
			created:         retained.create,
			sharedHeader:    retained.sharedHeader && stage.storedOwner != nil,
			reelideAfterAck: unprojected || retained.create && stage.cache.usesSettledUnprojectedEdgeHeadersLocked(),
		}
		bucket.mu.Unlock()
		if unprojected {
			stage.installNewEdgePlanLocked(plan)
			stage.cache.storage.unprojectedEdgeCount--
			stage.promotedUnprojected++
		}
	}
	stage.retainedIncidence = scoped
	stage.storedAppend = nil
	return true, nil
}

// StorageNewEdgesSettled transfers newly published headers to the selected
// topology after the caller has acknowledged the WAL on the stage's locks.
func (tx *EdgeAddTransaction[S, T]) StorageNewEdgesSettled(ctx context.Context) error {
	if tx == nil || tx.closed {
		return errStorageStageClosed
	}
	stage := tx.stage
	if err := stage.storageNewEdgesSettled(ctx); err != nil {
		return err
	}
	if stage.cache.releasesFiniteConnectedVerticesLocked() && len(stage.promotedEndpoints) != 0 {
		// A checked, unchanged endpoint can acquire a temporary descriptor
		// without adding a Vertex postimage to the stage.
		keys := slices.Concat(stage.vertex.keys, stage.promotedEndpoints)
		return stage.cache.storageVerticesSettledLocked(ctx, keys, nil)
	}
	if stage.cache.usesSettledUnprojectedEdgeHeadersLocked() {
		return stage.vertex.storageVerticesSettled(ctx, stage.vertex.keys, true)
	}
	return nil
}

// StorageNewEdgesSettled settles the accepted Add part of an acknowledged
// mixed mutation while the composite stage still holds the graph locks.
func (tx *GraphMutationTransaction[S, T]) StorageNewEdgesSettled(ctx context.Context) error {
	if tx == nil || tx.closed || tx.vertex.closed {
		return errStorageStageClosed
	}
	return tx.edge.storageNewEdgesSettled(ctx)
}

func (stage *stagedEdgeAdd[S, T]) storageNewEdgesSettled(ctx context.Context) error {
	c := stage.cache
	created := func(plan *stagedEdgeAddPlan[S]) bool { return plan.created }
	if stage.storedAppend == nil || stage.overlapsStoredOwner || !c.usesSettledUnprojectedEdgeHeadersLocked() ||
		!slices.ContainsFunc(stage.plans, created) {
		return nil
	}
	store := c.storage
	err := store.db.WithReadView(func(view *graphstore.ReadView) error {
		if view.Lineage() != stage.storedAppend.lineage || view.Lineage() != store.settledEdgeHeaderLineage {
			return graphstore.ErrGenerationChanged
		}
		if err := store.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
			return err
		}
		for _, plan := range stage.plans {
			if !created(plan) {
				continue
			}
			key := graphstore.EdgeKey[S](plan.key)
			header, found, err := store.rows.GetEdge(view.Snapshot, view.Generation, key)
			if err != nil {
				return err
			}
			if !found || header != edgeBucketHeader(plan.after) {
				return fmt.Errorf("%w: published Add does not own the new Edge header", graphstore.ErrInvalidRow)
			}
			if err := store.rows.CheckIncomingEdge(view.Snapshot, view.Generation, key); err != nil {
				return err
			}
		}
		for _, plan := range stage.plans {
			if created(plan) {
				if err := c.reelideSettledEdgeLocked(plan.key, plan.after, view.Lineage()); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return store.fence(err)
	}
	return nil
}

// StoredEdgeAddDuplicate is an exact rejection and its WAL-only row writer.
type StoredEdgeAddDuplicate[S comparable, T any] struct {
	Outcome EdgeAddOutcome
	Rows    *StoredEdgeAddOwner[S, T]
}

// TryPendingStoredEdgeAddDuplicate proves an applied-view rejection without
// loading the committed Source bucket. The caller holds the serving cut from
// admission through the WAL-only publication. Nil leaves the usual path.
func (c *GraphCache[S, T]) TryPendingStoredEdgeAddDuplicate(ctx context.Context, item EdgeItem[S], ts hlc.Timestamp) (result *StoredEdgeAddDuplicate[S, T], err error) {
	if item.ContribID.IsZero() || ts == (hlc.Timestamp{}) || c.publicationGate == nil {
		return nil, nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	c.publicationGate.Lock()
	defer c.publicationGate.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	store := c.storage
	if store == nil || store.recoveryExpired || !store.sourceOrderVerified.Load() {
		return nil, nil
	}
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	bucket := c.edges.bucket(item.Tail, item.Head)
	if bucket == nil {
		return nil, nil
	}
	now := c.applicationTime()
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	if !bucket.cold || bucket.storedSummaryInvalid || !cache.IsLiveAt(bucket.fold.Earliest, now) {
		return nil, nil
	}
	pending, ok := bucket.reader.(*pendingStoredEdgeReader[S, T])
	if !ok || pending.created || pending.pruneExpired || len(pending.sources) != 1 || len(bucket.changes) != 1 {
		return nil, nil
	}
	key := graphstore.EdgeKey[S]{Tail: item.Tail, Head: item.Head}
	header := graphstore.Edge{HLC: bucket.lastHLC, LastOrdinal: bucket.lastOrdinal}
	id := graphstore.SourceID{ContribID: item.ContribID}
	row := pending.sources[0]
	change, changed := bucket.changes[id]
	if pending.base.store != store || pending.base.key != key || pending.header != header ||
		row.ID != id || row.before != nil || !cache.IsLiveAt(row.Source.Expiration, now) ||
		!changed || change.deleted || !change.source.Equal(row.Source) {
		return nil, nil
	}

	view, err := store.read()
	if err != nil {
		return nil, store.fence(err)
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			result, err = nil, store.fence(errors.Join(err, closeErr))
		}
	}()
	// The cached exact fold is certified at the original revision. A later
	// revision could have changed a different Source without changing the
	// Edge header or the requested identity.
	if view.Generation != pending.generation || view.Lineage() != pending.lineage || view.Revision != pending.revision {
		return nil, nil
	}
	committed, present, err := store.rows.GetEdge(view.Snapshot, view.Generation, key)
	if err != nil {
		return nil, store.fence(err)
	}
	if !present || committed != header {
		return nil, nil
	}
	if _, present, err := store.rows.GetSource(view.Snapshot, view.Generation, key, id); err != nil {
		return nil, store.fence(err)
	} else if present {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &StoredEdgeAddDuplicate[S, T]{
		Outcome: EdgeAddOutcome{Effective: bucket.fold.Weight},
		Rows:    newNoRowStoredEdgeAddOwner[S, T](),
	}, nil
}
