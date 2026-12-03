package graphcache

import (
	"context"
	"fmt"
	"iter"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// Startup keeps only the normalized inventory and the writer cut through
// validation and expiry. Handoff installs the required compatibility rows
// or certifies the exact cut that owns the omitted family.
type startupEdgeFloorRecovery struct {
	witness        graphstore.EdgeTombstoneWitness
	normalized     graphstore.EdgeFloorCensus
	omittedHeaders int
	omitDeadlines  bool
	omitBarriers   bool
	writerCut      startupEdgeFloorHandoff
	handoff        *startupEdgeFloorHandoff
	topology       *startupEdgeTopology
}

// The completed private pass already checked the normalized floor rows. It
// owns no snapshot after handoff, so certification must select this same cut.
type startupEdgeFloorHandoff struct {
	generation, revision uint64
}

func (c *GraphCache[S, T]) beginStartupEdgeFloorRecovery(ctx context.Context, view *graphstore.ReadView,
	rows graphstore.RecoveryRows[S, T], omitDeadlines, omitBarriers bool,
) error {
	witness, err := view.EdgeTombstoneWitness(ctx)
	if err != nil {
		return err
	}
	if witness.Certified() {
		ordered, err := rows.HasSourceOrder()
		if err != nil {
			return err
		}
		if ordered {
			c.storage.startupEdgeFloors = &startupEdgeFloorRecovery{
				witness: witness, omitDeadlines: omitDeadlines, omitBarriers: omitBarriers,
				writerCut: startupEdgeFloorHandoff{generation: view.Generation, revision: view.Revision},
			}
			return nil
		}
	}
	if omitDeadlines {
		return fmt.Errorf("%w: omitting the startup Edge deadline heap requires certified Edge floors and Source order", graphstore.ErrInvalidRow)
	}
	return nil
}

func (c *GraphCache[S, T]) prepareStartupEdgeFloorCensusLocked(ctx context.Context, view *graphstore.ReadView) error {
	census, err := view.EdgeFloorCensus(ctx)
	if err != nil {
		return err
	}
	at := c.storage.recoveryAt
	startup := c.storage.startupEdgeFloors
	var nextEdge func() (graphstore.EdgeRecoverySummary[S], error, bool)
	if startup.topology != nil {
		var stop func()
		nextEdge, stop = iter.Pull2(c.storage.rows.Recovery(view.Rows()).Edges(ctx, at))
		defer stop()
	}
	var physical, normalized graphstore.EdgeFloorCensus
	var headers, omittedHeaders, identities int
	var identityBytes, deadlineBytes uint64
	for record, err := range c.storage.rows.EdgeCausalRecords(ctx, view.Rows()) {
		if err != nil {
			return err
		}
		key := EdgeKey[S](record.Key)
		header, present := c.appliedEdgeBucketHeaderLocked(key)
		if nextEdge != nil {
			if present {
				return fmt.Errorf("%w: qualified startup retained an Edge descriptor", graphstore.ErrInvalidRow)
			}
			if record.HeaderPresent {
				recovered, err, more := nextEdge()
				if err != nil {
					return err
				}
				if !more || recovered.Key != record.Key || recovered.Edge != record.Header {
					return fmt.Errorf("%w: startup Source order and causal headers differ", graphstore.ErrInvalidRow)
				}
				if recovered.Count != 0 {
					header, present = record.Header, true
				}
				c.storage.recoveryExpired = c.storage.recoveryExpired || recovered.Expired || !present
			}
		}
		if present {
			if !record.HeaderPresent || header != record.Header {
				return fmt.Errorf("%w: private Edge topology differs from its recovery row", graphstore.ErrInvalidRow)
			}
			headers++
		}
		floors := record.Floors
		noteRecoveredEdgeFloors(&physical, floors)
		// A missing retained header was omitted by the ordered Source
		// recovery at the same sample. Expiry will transfer its HLC to D3.
		if record.HeaderPresent && !present {
			omittedHeaders++
			if floors.Barrier.Less(record.Header.HLC) {
				floors.Barrier = record.Header.HLC
			}
		}
		if !floors.Tombstone.Expiration.IsZero() && !floors.Tombstone.Expiration.After(at) {
			c.storage.recoveryExpired = true
			floors.Tombstone = graphstore.Floor{}
		}
		noteRecoveredEdgeFloors(&normalized, floors)
		if floors.Tombstone.HLC != (hlc.Timestamp{}) {
			deadlineBytes += edgeTombstoneEstimatedBytes(key)
		}
		if header.HLC != (hlc.Timestamp{}) || floors.Barrier != (hlc.Timestamp{}) || floors.Tombstone.HLC != (hlc.Timestamp{}) {
			identities++
			identityBytes += causalEdgeEstimatedBytes(key)
		}
	}
	if !sameEdgeFloorCensus(physical, census) {
		return fmt.Errorf("%w: private Edge floors differ from their recovery census", graphstore.ErrInvalidRow)
	}
	if nextEdge != nil {
		if _, err, more := nextEdge(); err != nil {
			return err
		} else if more || uint64(headers)+uint64(omittedHeaders) != startup.topology.stats.Edges {
			return fmt.Errorf("%w: startup Source stream differs from verified topology totals", graphstore.ErrInvalidRow)
		}
		c.storage.unprojectedEdgeCount = headers
		startup.omittedHeaders = omittedHeaders
		c.storage.sourceOrderVerified.Store(true)
	} else if headers != c.edges.count() || omittedHeaders != startup.omittedHeaders {
		return fmt.Errorf("%w: private Edge rows differ from their recovery census", graphstore.ErrInvalidRow)
	}
	startup.normalized = normalized
	c.edgeCausalIdentityCount = identities
	c.edgeCausalUsageBytes = identityBytes
	c.edgeTombstoneDeadlineBytes = deadlineBytes
	c.updateEdgeCausalHighWaterLocked()
	c.updateEdgeCausalBytesHighWaterLocked()
	return nil
}

func noteRecoveredEdgeFloors(census *graphstore.EdgeFloorCensus, floors graphstore.EdgeCausalFloors) {
	if floors.Barrier != (hlc.Timestamp{}) {
		census.Barriers++
	}
	if floors.Tombstone.HLC != (hlc.Timestamp{}) {
		census.Tombstones++
		deadline := floors.Tombstone.Expiration
		if census.OldestDeadline.IsZero() || deadline.Before(census.OldestDeadline) {
			census.OldestDeadline = deadline
		}
	}
}

func sameEdgeFloorCensus(a, b graphstore.EdgeFloorCensus) bool {
	return a.Barriers == b.Barriers && a.Tombstones == b.Tombstones && a.OldestDeadline.Equal(b.OldestDeadline)
}

func (c *GraphCache[S, T]) reclaimStartupExpiryLocked(ctx context.Context) error {
	store := c.storage
	startup := store.startupEdgeFloors
	if startup == nil {
		return store.rows.ReclaimExpiredWithCheckedEffects(ctx, store.db, store.recoveryAt, c.checkExpiryEffectsLocked, c.installStartupExpiryLocked)
	}
	var cursor graphstore.ExpiryCursor
	for !cursor.Done() {
		plan, err := store.rows.DiscoverExpiryChunk(ctx, store.db, store.recoveryAt, cursor)
		if err != nil {
			return err
		}
		expected := graphstore.TombstoneWitnesses{Edge: startup.witness}
		if topology := startup.topology; topology != nil {
			expected.Vertex, expected.Contribution = topology.vertex, topology.contribution
		}
		var release []S
		next, effects, selected, err := store.rows.ReclaimExpiredChunkChecked(ctx, store.db, store.recoveryAt, plan,
			expected, func(gen uint64, snap *tarp.Snapshot, effects graphstore.ExpiryEffects[S]) error {
				if startup.omitBarriers && (gen != startup.writerCut.generation || store.db.CommittedRevision() != startup.writerCut.revision) {
					return fmt.Errorf("%w: private Edge barrier recovery cut drifted before expiry", graphstore.ErrInvalidRow)
				}
				if err := c.checkExpiryEffectsLocked(effects); err != nil {
					return err
				}
				release = nil
				if topology := startup.topology; topology != nil {
					if snap.Sequence() != topology.sequence {
						return fmt.Errorf("%w: startup topology writer lost its predecessor cut", graphstore.ErrInvalidRow)
					}
					var err error
					release, err = c.planStartupEndpointReleaseLocked(ctx, snap, gen, effects.Edges)
					return err
				}
				return nil
			})
		if err != nil {
			return err
		}
		if startup.omitBarriers && len(effects.Vertices)+len(effects.Sources)+len(effects.Edges)+len(effects.Floors) != 0 {
			if err := c.advanceStartupExpiryCutLocked(ctx, startup, selected, len(effects.Edges)); err != nil {
				return err
			}
		}
		startup.witness = selected.Edge
		c.installStartupExpiryLocked(effects)
		if err := c.StorageError(); err != nil {
			return err
		}
		c.releaseMaintenanceEndpointsLocked(release)
		cursor = next
	}
	return nil
}

func (c *GraphCache[S, T]) finishStartupEdgeFloorRecoveryLocked(ctx context.Context) error {
	startup := c.storage.startupEdgeFloors
	if startup == nil || startup.handoff != nil {
		return nil
	}
	if startup.omittedHeaders != 0 {
		return fmt.Errorf("%w: elapsed Edge headers remain in the private startup cut", graphstore.ErrInvalidRow)
	}
	var barriers map[EdgeKey[S]]hlc.Timestamp
	var deadlines indexedCausalDeadlineHeap[EdgeKey[S], hlc.Timestamp]
	var handoff *startupEdgeFloorHandoff
	err := c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		if startup.omitBarriers && (view.Generation != startup.writerCut.generation || view.Revision != startup.writerCut.revision) {
			return fmt.Errorf("%w: private Edge barrier recovery cut drifted", graphstore.ErrInvalidRow)
		}
		if topology := startup.topology; topology != nil &&
			(!topology.matches(view) || topology.stats.Edges != uint64(c.storage.unprojectedEdgeCount)) {
			return fmt.Errorf("%w: normalized startup topology differs from its selected cut", graphstore.ErrInvalidRow)
		}
		witness, err := view.EdgeTombstoneWitness(ctx)
		if err != nil {
			return err
		}
		if witness != startup.witness {
			return fmt.Errorf("%w: private Edge floor cut drifted during recovery", graphstore.ErrInvalidRow)
		}
		census, err := view.EdgeFloorCensus(ctx)
		if err != nil {
			return err
		}
		if !sameEdgeFloorCensus(census, startup.normalized) {
			return fmt.Errorf("%w: selected Edge floors do not match normalized recovery", graphstore.ErrInvalidRow)
		}
		rows, cut := c.storage.rows, view.Rows()
		var streamed graphstore.EdgeFloorCensus
		for record, err := range rows.VerifiedEdgeBarriers(ctx, cut, nil) {
			if err != nil {
				return err
			}
			streamed.Barriers++
			if startup.omitBarriers {
				continue
			}
			if barriers == nil {
				barriers = make(map[EdgeKey[S]]hlc.Timestamp)
			}
			key := EdgeKey[S]{Tail: record.Key.Tail, Head: record.Key.Head}
			barriers[key] = record.Floor.HLC
		}
		for record, err := range rows.VerifiedEdgeTombstones(ctx, cut) {
			if err != nil {
				return err
			}
			noteRecoveredEdgeFloors(&streamed, graphstore.EdgeCausalFloors{Tombstone: record.Floor})
			if !startup.omitDeadlines {
				key := EdgeKey[S]{Tail: record.Key.Tail, Head: record.Key.Head}
				deadlines.upsert(key, record.Floor.Expiration, record.Floor.HLC)
			}
		}
		if !sameEdgeFloorCensus(streamed, census) || !startup.omitBarriers && uint64(len(barriers)) != census.Barriers ||
			!startup.omitDeadlines && uint64(deadlines.Len()) != census.Tombstones {
			return fmt.Errorf("%w: Edge rows differ from their normalized recovery census", graphstore.ErrInvalidRow)
		}
		if startup.omitDeadlines || startup.omitBarriers {
			handoff = &startupEdgeFloorHandoff{generation: view.Generation, revision: view.Revision}
		}
		return ctx.Err()
	})
	if err != nil {
		return err
	}
	c.edgeCausalBarriers = barriers
	c.edgeTombstoneDeadlines = deadlines
	if handoff != nil {
		startup.handoff = handoff
	} else {
		c.storage.startupEdgeFloors = nil
	}
	return nil
}

// materializeStartupEdgeBarriers hands an already certified private cut to a
// producer that still needs the compatibility map. The graph must remain
// private until every serving D3 producer can supply an exact preimage.
func (c *GraphCache[S, T]) materializeStartupEdgeBarriers(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	store := c.storage
	if store == nil || !store.omitsSettledEdgeBarriers {
		return nil
	}
	if len(store.pendingEdgeFloors) != 0 || len(store.pendingContributionDeletes) != 0 || len(store.contributionEdgeRetirements) != 0 {
		return graphstore.ErrGenerationChanged
	}
	var barriers map[EdgeKey[S]]hlc.Timestamp
	err := store.db.WithReadView(func(view *graphstore.ReadView) error {
		return c.streamStorageGenerationEdgeBarriers(ctx, view, func(key graphstore.EdgeKey[S], stamp hlc.Timestamp) error {
			if barriers == nil {
				barriers = make(map[EdgeKey[S]]hlc.Timestamp)
			}
			barriers[EdgeKey[S](key)] = stamp
			return nil
		})
	})
	if err != nil {
		return err
	}
	c.edgeCausalBarriers = barriers
	store.requestsSettledEdgeBarrierOmission = false
	store.omitsSettledEdgeBarriers = false
	store.readsSettledEdgeBarrierPoints = false
	return nil
}
