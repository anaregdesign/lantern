package graphcache

import (
	"context"
	"fmt"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// Startup keeps only the normalized inventory and the writer cut through
// validation and expiry. The compatibility projection is built at handoff.
type startupEdgeFloorRecovery struct {
	witness        graphstore.EdgeTombstoneWitness
	normalized     graphstore.EdgeFloorCensus
	omittedHeaders int
	omitDeadlines  bool
	handoff        *startupEdgeFloorHandoff
}

// The completed private pass already checked the normalized floor rows. It
// owns no snapshot after handoff, so certification must select this same cut.
type startupEdgeFloorHandoff struct {
	generation, sequence uint64
}

func (c *GraphCache[S, T]) beginStartupEdgeFloorRecovery(ctx context.Context, view *graphstore.ReadView, rows graphstore.RecoveryRows[S, T], omitDeadlines bool) error {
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
			c.storage.startupEdgeFloors = &startupEdgeFloorRecovery{witness: witness, omitDeadlines: omitDeadlines}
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
	var physical, normalized graphstore.EdgeFloorCensus
	var headers, omittedHeaders, identities int
	var identityBytes, deadlineBytes uint64
	for record, err := range c.storage.rows.EdgeCausalRecords(ctx, view.Rows()) {
		if err != nil {
			return err
		}
		key := EdgeKey[S](record.Key)
		header, present := c.appliedEdgeBucketHeaderLocked(key)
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
	if headers != c.edges.count() || omittedHeaders != c.storage.startupEdgeFloors.omittedHeaders || !sameEdgeFloorCensus(physical, census) {
		return fmt.Errorf("%w: private Edge rows differ from their recovery census", graphstore.ErrInvalidRow)
	}
	c.storage.startupEdgeFloors.normalized = normalized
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
		next, effects, selected, err := store.rows.ReclaimExpiredChunkChecked(ctx, store.db, store.recoveryAt, plan,
			graphstore.TombstoneWitnesses{Edge: startup.witness}, func(_ uint64, _ *tarp.Snapshot, effects graphstore.ExpiryEffects[S]) error {
				return c.checkExpiryEffectsLocked(effects)
			})
		if err != nil {
			return err
		}
		startup.witness = selected.Edge
		c.installStartupExpiryLocked(effects)
		if err := c.StorageError(); err != nil {
			return err
		}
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
		for record, err := range rows.Recovery(cut).FloorsOfKind(ctx, graphstore.EdgeBarrier) {
			if err != nil {
				return err
			}
			if barriers == nil {
				barriers = make(map[EdgeKey[S]]hlc.Timestamp)
			}
			key := EdgeKey[S]{Tail: record.Key.Tail, Head: record.Key.Head}
			barriers[key] = record.Floor.HLC
		}
		streamed := graphstore.EdgeFloorCensus{Barriers: uint64(len(barriers))}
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
		if !sameEdgeFloorCensus(streamed, census) || !startup.omitDeadlines && uint64(deadlines.Len()) != census.Tombstones {
			return fmt.Errorf("%w: Edge rows differ from their normalized recovery census", graphstore.ErrInvalidRow)
		}
		if startup.omitDeadlines {
			handoff = &startupEdgeFloorHandoff{generation: view.Generation, sequence: view.Snapshot.Sequence()}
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
