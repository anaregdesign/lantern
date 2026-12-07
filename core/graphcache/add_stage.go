package graphcache

import (
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/hlc"
)

type stagedEdgeAdd[S comparable, T any] struct {
	cache               *GraphCache[S, T]
	vertex              *stagedVertexMutation[S, T]
	plans               []*stagedEdgeAddPlan[S]
	results             EdgeAddOutcomes
	edgeCount           int
	dfBefore            map[vertexID]stagedValue[int]
	omittedEndpoints    omittedEdgeEndpoints[S]
	promotedEndpoints   []S
	applied             bool
	storedAppend        *storedEdgeAppend[S]
	storedOwner         *StoredEdgeAddOwner[S, T]
	retainedIncidence   bool
	overlapsStoredOwner bool
	promotedUnprojected int
	floorReads          AppliedEdgeRemovals[S]

	canWriteDormantEndpoints   bool
	canComposeDormantEndpoints bool
	disjointDetachedNewBuckets bool
}

type stagedEdgeAddPlan[S comparable] struct {
	key          EdgeKey[S]
	before       *weight
	after        *weight
	causalBefore edgeCausalPreimage
	tailID       vertexID
	headID       vertexID
	created      bool
	accepted     bool
}

func (c *GraphCache[S, T]) planStagedEdgeAddLocked(
	items []EdgeItem[S],
	ts hlc.Timestamp,
	now time.Time,
	owner *AppliedEdgeRemovals[S],
) ([]*stagedEdgeAddPlan[S], EdgeAddOutcomes, error) {
	plans := make([]*stagedEdgeAddPlan[S], 0, len(items))
	byKey := make(map[EdgeKey[S]]*stagedEdgeAddPlan[S], len(items))
	var rejectedEffective map[EdgeKey[S]]float32
	results := make(EdgeAddOutcomes, len(items))

	for i, item := range items {
		key := EdgeKey[S]{Tail: item.Tail, Head: item.Head}
		floors, ownsFloors, err := c.edgeWritePreimageLocked(key, owner)
		if err != nil {
			return nil, nil, err
		}
		var state causalState
		if ownsFloors {
			state = floors.state()
		} else {
			state = c.edgeCausalStateLocked(key.Tail, key.Head)
		}
		if c.edgeAddEffectFromStateLocked(key, item.ContribID, ts, now, state) != appendSource {
			if plan := byKey[key]; plan != nil {
				results[i].Effective = plan.after.fold.Weight
				continue
			}
			if cached, ok := rejectedEffective[key]; ok {
				results[i].Effective = cached
				continue
			}
			if before := c.edges.bucket(item.Tail, item.Head); before != nil {
				results[i].Effective, _, _ = before.snapshotAt(now, c.edges.edgeReader(key.Tail, key.Head).load)
				if err := c.StorageError(); err != nil {
					return nil, nil, err
				}
			}
			if rejectedEffective == nil {
				rejectedEffective = make(map[EdgeKey[S]]float32)
			}
			rejectedEffective[key] = results[i].Effective
			continue
		}
		plan := byKey[key]
		if plan == nil {
			before := c.edges.bucket(item.Tail, item.Head)
			after, err := c.cloneWeightForStaging(before, key, now)
			if err != nil {
				return nil, nil, err
			}
			if after == nil {
				after = newWeight()
			}
			plan = &stagedEdgeAddPlan[S]{
				key: key, before: before, after: after, causalBefore: floors,
			}
			if before != nil {
				var ok bool
				plan.tailID, plan.headID, ok = c.edges.lookupIDs(item.Tail, item.Head)
				if !ok {
					return nil, nil, errors.New("graphcache: staged Add dictionary drift")
				}
			}
			byKey[key] = plan
			plans = append(plans, plan)
		}
		results[i].Accepted, results[i].Effective = plan.after.addWithExpirationContribHLCAt(
			item.Weight,
			item.Expiration,
			item.ContribID,
			ts,
			now,
			nil,
		)
		plan.accepted = plan.accepted || results[i].Accepted
	}
	return plans, results, nil
}

func (c *GraphCache[S, T]) stagedEdgeAddEndpointItemsLocked(
	items []EdgeItem[S],
	results EdgeAddOutcomes,
	endpoints []VertexItem[S, T],
	indexByKey map[S]int,
	committed map[S]bool,
	omitted omittedEdgeEndpoints[S],
	now time.Time,
) []int {
	live := make(map[S]bool, len(endpoints))
	initialized := make(map[S]bool, len(endpoints))
	touched := make(map[int]struct{}, len(endpoints))
	for i, item := range items {
		if !results[i].Accepted || item.NoEndpointCreation {
			continue
		}
		for _, endpoint := range [...]S{item.Tail, item.Head} {
			if !initialized[endpoint] {
				if committed == nil {
					live[endpoint] = c.edgeEndpointLiveLocked(endpoint, omitted, now)
				} else {
					live[endpoint] = committed[endpoint]
				}
				initialized[endpoint] = true
			}
			if live[endpoint] {
				continue
			}
			index := indexByKey[endpoint]
			endpoints[index].Expiration = item.Expiration
			touched[index] = struct{}{}
			live[endpoint] = cache.IsLiveAt(item.Expiration, now)
		}
	}
	indexes := make([]int, 0, len(touched))
	for i := range endpoints {
		if _, ok := touched[i]; ok {
			indexes = append(indexes, i)
		}
	}
	return indexes
}

// A revived omitted endpoint already owns a physical Vertex row. Transfer
// that exact preimage to the existing undo journal before taking the slot.
func (s *stagedEdgeAdd[S, T]) omittedVertexPreimages(keys []S) map[S]storedVertexBefore {
	omitted := s.omittedEndpoints
	if s.storedAppend != nil {
		omitted = s.storedAppend.endpointPromotions
	}
	var preimages map[S]storedVertexBefore
	for _, key := range keys {
		row := omitted[key]
		if !row.present && s.storedAppend != nil {
			if dormant := s.storedAppend.endpointPreimages[key]; dormant.omittedBefore != nil {
				row = dormant
			} else if ordinary, found := s.storedAppend.ordinaryRepairEndpoints[key]; found &&
				ordinary.preimage.present && s.cache.appliedVertexSlotLocked(key).kind == appliedVertexMissing {
				row = storedEdgeEndpointBefore{present: true, meta: ordinary.preimage.meta}
			}
		}
		if row.present {
			if preimages == nil {
				preimages = make(map[S]storedVertexBefore)
			}
			if row.omittedBefore == nil {
				preimages[key] = storedVertexBefore{omitted: true, meta: row.meta, present: true}
			} else {
				preimages[key] = *row.omittedBefore
			}
		}
	}
	return preimages
}

func (s *stagedEdgeAdd[S, T]) applyLocked(
	endpoints []VertexItem[S, T],
	endpointIndexes []int,
	clocks map[S]hlc.Timestamp,
) {
	if s.applied {
		panic("graphcache: staged Add applied twice")
	}
	s.applied = true
	s.vertex.applyLocked(func() {
		s.cache.retainColdVertexClocksLocked(clocks)
		for _, index := range endpointIndexes {
			item := endpoints[index]
			s.vertex.upsertVertexLocked(item.Key, item.Value, item.Expiration)
		}
		s.applyEdgesLocked()
	})
}

func (s *stagedEdgeAdd[S, T]) applyEdgesLocked() {
	complete := false
	defer func() {
		if !complete {
			s.rollbackEdgesLocked()
		}
	}()
	c := s.cache
	s.edgeCount = c.edges.edgeCount
	if s.storedAppend != nil {
		for key, before := range s.storedAppend.endpointPromotions {
			if !before.retainOmission {
				s.promoteEndpointLocked(key, before.meta.Expiration)
			}
		}
	}
	if c.edges.df != nil {
		s.dfBefore = make(map[vertexID]stagedValue[int])
	}
	for _, plan := range s.plans {
		if plan.before != nil {
			c.edges.mu.Lock()
			c.edges.replaceBucketLocked(plan.tailID, plan.headID, plan.after)
			c.edges.mu.Unlock()
			continue
		}
		if s.storedAppend != nil {
			if _, unprojected := s.storedAppend.unprojected[plan.key]; unprojected {
				continue // The staged Source write does not change structural occupancy.
			}
		}
		s.installNewEdgePlanLocked(plan)
	}
	if s.floorReads.causal != nil {
		for _, plan := range s.plans {
			if plan.accepted {
				c.recordAppliedEdgeCausalEditLocked(plan.key, &s.floorReads, plan.causalBefore.withBucket(plan.after))
			}
		}
	}
	complete = true
}

func (s *stagedEdgeAdd[S, T]) installNewEdgePlanLocked(plan *stagedEdgeAddPlan[S]) {
	c := s.cache
	plan.tailID = c.dict.intern(plan.key.Tail)
	plan.headID = c.dict.intern(plan.key.Head)
	if len(s.omittedEndpoints) != 0 {
		for _, key := range [...]S{plan.key.Tail, plan.key.Head} {
			if before := s.omittedEndpoints[key]; before.present && !before.retainOmission {
				s.promoteEndpointLocked(key, before.meta.Expiration)
				delete(s.omittedEndpoints, key)
			}
		}
	}
	s.captureIncomingBefore(plan.headID)
	c.edges.mu.Lock()
	if c.edges.tf[plan.tailID].get(plan.headID) != nil {
		c.edges.mu.Unlock()
		panic("graphcache: staged Add edge bucket drift")
	}
	c.edges.insertBucketLocked(plan.tailID, plan.headID, plan.after)
	c.edges.noteIncomingEdgeLocked(plan.headID)
	c.edges.edgeCount++
	c.edges.mu.Unlock()
	plan.created = true
	c.onEdgeAddedLocked(true, plan.tailID, plan.headID, plan.key.Head)
}

func (s *stagedEdgeAdd[S, T]) captureIncomingBefore(head vertexID) {
	if s.dfBefore == nil {
		return
	}
	if _, captured := s.dfBefore[head]; !captured {
		count, present := s.cache.edges.df[head]
		s.dfBefore[head] = stagedValue[int]{value: count, set: present}
	}
}

// applyOnlyEdgesLocked is used after the composite has applied its one union
// Vertex stage. Arm Edge undo before touching any bucket or dictionary cell.
func (s *stagedEdgeAdd[S, T]) applyOnlyEdgesLocked() {
	if s.applied {
		panic("graphcache: staged Add applied twice")
	}
	s.applied = true
	s.applyEdgesLocked()
}

func (s *stagedEdgeAdd[S, T]) promoteEndpointLocked(key S, expiration time.Time) {
	if _, _, present, _ := s.cache.vertices.PeekResident(key); present {
		return // The Vertex stage already installed the slot.
	}
	s.promotedEndpoints = append(s.promotedEndpoints, key)
	s.cache.materializeOmittedEndpointLocked(key, expiration)
}

func (s *stagedEdgeAdd[S, T]) rollbackEdgesLocked() {
	if !s.applied {
		return
	}
	c := s.cache
	c.edges.mu.Lock()
	for _, plan := range s.plans {
		if plan.before != nil {
			if c.edges.tf[plan.tailID].count() != 0 {
				c.edges.replaceBucketLocked(plan.tailID, plan.headID, plan.before)
			}
			continue
		}
		if !plan.created {
			continue
		}
		c.edges.removeBucketLocked(plan.tailID, plan.headID)
	}
	for headID, before := range s.dfBefore {
		if before.set {
			c.edges.df[headID] = before.value
		} else {
			delete(c.edges.df, headID)
		}
	}
	c.edges.edgeCount = s.edgeCount
	c.edges.mu.Unlock()
	if s.promotedUnprojected != 0 {
		c.storage.unprojectedEdgeCount += s.promotedUnprojected
		s.promotedUnprojected = 0
	}
	for _, key := range s.promotedEndpoints {
		c.vertices.Detach(key)
	}
	s.promotedEndpoints = nil

	if c.headByTail != nil {
		for _, plan := range s.plans {
			if !plan.created {
				continue
			}
			if index := c.headByTail[plan.tailID]; index != nil &&
				index.delete(plan.headID, c.prefixKeys.encode(plan.key.Head)) {
				delete(c.headByTail, plan.tailID)
			}
			plan.created = false
		}
	}
	s.applied = false
}
