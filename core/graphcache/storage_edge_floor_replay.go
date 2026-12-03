package graphcache

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

type replayEdgeFloorStats struct {
	barriers    int
	oldest      time.Time
	revision    uint64 // Invalidates a sealed export if its scratch changes.
	durableBase bool   // Only checked D3/D4 effects may edit this topology.
}

func (c *GraphCache[S, T]) residentEdgeFloorsLocked(key EdgeKey[S]) graphstore.EdgeCausalFloors {
	tombstone, _ := c.edgeTombstoneLocked(key)
	return graphstore.EdgeCausalFloors{Barrier: c.edgeCausalBarriers[key], Tombstone: tombstone.floor()}
}

func (c *GraphCache[S, T]) hasEdgeFloorReplayLocked() bool {
	return c.storage != nil && c.storage.edgeFloorReplay != nil
}

// editDurableReplayEdgeFloorLocked applies an admitted D3 or D4 frame to
// the exact original Source suffix. No Source slice is hydrated, including
// on repeated floors over an already projected suffix.
func (c *GraphCache[S, T]) editDurableReplayEdgeFloorLocked(
	key EdgeKey[S], stamp hlc.Timestamp, deadline, now time.Time, op causalWrite,
) (accepted, existed bool) {
	if c.StorageError() != nil {
		return false, false
	}
	store := c.storage
	replay := store.edgeFloorReplay
	physical := graphstore.EdgeKey[S](key)
	projected := c.edges.bucket(key.Tail, key.Head)
	var before, after edgeCausalPreimage
	var next *weight
	err := replay.ReadEdgeBase(context.Background(), physical, func(view *graphstore.ReadView, header graphstore.Edge, present bool, floors graphstore.EdgeCausalFloors) error {
		before = edgeCausalPreimage{header: header, present: present, barrier: floors.Barrier,
			tombstone: tombstoneEntry{ts: floors.Tombstone.HLC, expiration: floors.Tombstone.Expiration}}
		var previous *pendingStoredResetReader[S, T]
		if projected != nil {
			projected.mu.Lock()
			previous, _ = projected.reader.(*pendingStoredResetReader[S, T])
			current := graphstore.Edge{HLC: projected.lastHLC, LastOrdinal: projected.lastOrdinal}
			projected.mu.Unlock()
			if !present || previous == nil || previous.before != header || previous.after != current ||
				previous.base.key != physical || previous.lineage != view.Lineage() {
				return fmt.Errorf("%w: replay floor lost its original Edge suffix", graphstore.ErrInvalidRow)
			}
			before.header = current
		}
		effect := before.state().transition(op, stamp, now)
		if effect != installBarrier && effect != installDelete {
			return nil
		}
		accepted = true
		after = before.withHeader(graphstore.Edge{}, false)
		reset := storedReset{dropThrough: stamp}
		if effect == installBarrier {
			reset.watermark = stamp
			if stamp != (hlc.Timestamp{}) && !stamp.Less(after.barrier) {
				after.barrier = stamp
			}
			after.tombstone = tombstoneEntry{}
		} else {
			after = after.afterDeleteFloors(stamp, deadline)
		}
		if !present {
			return nil
		}
		if projected == nil && store.unprojectedEdgeCount <= 0 {
			return fmt.Errorf("%w: replay lost the durable Edge census", graphstore.ErrInvalidRow)
		}
		cutoff := now
		if previous != nil {
			if reset.dropThrough.Less(previous.dropThrough) {
				reset.dropThrough = previous.dropThrough
			}
			if cutoff.Before(previous.pruneThrough) {
				cutoff = previous.pruneThrough
			}
		}
		base := &storedEdgeReader[S, T]{store: store, key: physical}
		reader, summary, err := base.planResetOn(view, header, reset, now, cutoff)
		if err != nil || summary.Count == 0 {
			return err
		}
		after = after.withHeader(graphstore.Edge{HLC: reset.watermark, LastOrdinal: header.LastOrdinal}, true)
		next = newStoredWeight(after.header, summary)
		next.makeCold()
		next.reader = reader
		return nil
	})
	if err != nil {
		_ = store.fence(err)
		return false, false
	}
	if !accepted {
		return false, false
	}
	revision := store.edgeFloorReplayStats.revision
	c.applyEdgeCausalOverlayLocked(key, edgeCausalOverlay{before: before, after: after})
	if c.StorageError() != nil {
		return false, false
	}
	if projected != nil {
		c.removeEdgeBucketLocked(key.Tail, key.Head)
	} else if before.present {
		store.unprojectedEdgeCount--
	}
	if next != nil {
		c.installEdgeBucketProjection(physical, next)
	}
	if revision == store.edgeFloorReplayStats.revision {
		store.edgeFloorReplayStats.revision++
	}
	return true, before.present
}

// The replay owns the current bucket and the scratch owns its D3/D4.
// Keep this preimage local to the affected key and use it for both the
// causal decision and the corresponding scratch replacement.
func (c *GraphCache[S, T]) replayedEdgePreimageLocked(key EdgeKey[S]) (edgeCausalPreimage, error) {
	if err := c.StorageError(); err != nil {
		return edgeCausalPreimage{}, err
	}
	if c.storage.edgeFloorReplayStats.durableBase {
		return edgeCausalPreimage{}, graphstore.ErrGenerationChanged
	}
	floors, err := c.storage.edgeFloorReplay.Floors(context.Background(), graphstore.EdgeKey[S](key))
	if err != nil {
		return edgeCausalPreimage{}, c.storage.fence(err)
	}
	header, present := c.appliedEdgeBucketHeaderLocked(key)
	return edgeCausalPreimage{
		header: header, present: present, barrier: floors.Barrier,
		tombstone: tombstoneEntry{ts: floors.Tombstone.HLC, expiration: floors.Tombstone.Expiration},
	}, nil
}

func (c *GraphCache[S, T]) storeReplayedEdgeFloorsLocked(key EdgeKey[S], before, after graphstore.EdgeCausalFloors) bool {
	return c.storeReplayedEdgeTransitionLocked(key, before, after, false)
}

func (c *GraphCache[S, T]) storeReplayedEdgeTransitionLocked(key EdgeKey[S], before, after graphstore.EdgeCausalFloors, retire bool) bool {
	if c.storage == nil || c.storage.edgeFloorReplay == nil {
		return true
	}
	if c.StorageError() != nil {
		return false
	}
	replay := c.storage.edgeFloorReplay
	replace := replay.Replace
	if retire {
		replace = replay.Retire
	}
	if err := replace(context.Background(), graphstore.EdgeKey[S](key), before, after); err != nil {
		_ = c.storage.fence(err)
		return false
	}
	stats := &c.storage.edgeFloorReplayStats
	if before != after || retire {
		stats.revision++
	}
	stats.barriers += floorCountChange(before.Barrier, after.Barrier)
	deadline := after.Tombstone.Expiration
	if !deadline.IsZero() && (stats.oldest.IsZero() || deadline.Before(stats.oldest)) {
		stats.oldest = deadline
	} else if !stats.oldest.IsZero() && stats.oldest.Equal(before.Tombstone.Expiration) && !stats.oldest.Equal(deadline) {
		oldest, err := c.storage.edgeFloorReplay.OldestTombstone(context.Background())
		if err != nil {
			_ = c.storage.fence(err)
			return false
		}
		stats.oldest = oldest
	}
	return true
}

// Visit the admitted Graph's complete Edge and Source membership. Resident
// replay postimages replace their committed rows. Absence requires the exact
// retirement stored by the accepted replay effect.
func (c *GraphCache[S, T]) writeGraphOnlyReplayEdgeBase(ctx context.Context, rows *graphstore.Rows[S, T],
	chunk *graphstore.GenerationBatch, source *graphstore.ReadView, at time.Time,
) error {
	store := c.storage
	replay := store.edgeFloorReplay
	if err := replay.ValidateExportBase(ctx, source); err != nil {
		if errors.Is(err, graphstore.ErrGenerationChanged) {
			return err
		}
		return c.onlineStorageError(ctx, err)
	}
	recovery := store.rows.Recovery(source.Rows())
	var durableOnly int
	for row, err := range recovery.Edges(ctx, time.Time{}) {
		if err != nil {
			return c.onlineStorageError(ctx, err)
		}
		if err := store.rows.CheckIncomingEdge(source.Snapshot, source.Generation, row.Key); err != nil {
			return c.onlineStorageError(ctx, err)
		}
		bucket := c.edges.bucket(row.Key.Tail, row.Key.Head)
		if bucket == nil {
			removed, found, err := replay.RemovedHeader(source, row.Key)
			if err != nil {
				return c.onlineStorageError(ctx, err)
			}
			if found && removed == row.Edge {
				continue
			}
			if found || !store.edgeFloorReplayStats.durableBase || source.Lineage() != store.settledEdgeHeaderLineage {
				return c.onlineStorageError(ctx, fmt.Errorf("%w: replay lost a committed Edge without its retirement", graphstore.ErrInvalidRow))
			}
			durableOnly++
			if err := store.streamColdEdge(ctx, chunk, rows, source, row.Key, row.Edge, at, nil, true); err != nil {
				return c.onlineStorageError(ctx, err)
			}
			if err := chunk.Err(); err != nil {
				return err
			}
			continue
		}
		if !c.stageStorageGenerationEdge(ctx, rows, chunk, source, row.Key, at, bucket, true) {
			return chunk.Err()
		}
	}
	if store.edgeFloorReplayStats.durableBase && durableOnly != store.unprojectedEdgeCount {
		return c.onlineStorageError(ctx, fmt.Errorf("%w: replay export differs from its durable Edge census", graphstore.ErrInvalidRow))
	}
	return ctx.Err()
}

func (c *GraphCache[S, T]) writeStorageGenerationEdgeBarriers(
	ctx context.Context, rows *graphstore.Rows[S, T], chunk *graphstore.GenerationBatch, source *graphstore.ReadView,
) error {
	emit := func(key graphstore.EdgeKey[S], stamp hlc.Timestamp) error {
		chunk.Check(rows.PutFloor(chunk, chunk.ID(),
			graphstore.FloorKey[S]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}, graphstore.Floor{HLC: stamp}))
		return chunk.Err()
	}
	if c.hasEdgeFloorReplayLocked() {
		return c.storage.edgeFloorReplay.VisitBarriers(ctx, emit)
	}
	if c.storage != nil && c.storage.readsSettledEdgeBarrierPoints {
		return c.streamStorageGenerationEdgeBarriers(ctx, source, emit)
	}
	for key, stamp := range c.edgeCausalBarriers {
		if err := emit(graphstore.EdgeKey[S](key), stamp); err != nil {
			return err
		}
	}
	return chunk.Err()
}

func (c *GraphCache[S, T]) writeStorageGenerationEdgeTombstones(
	ctx context.Context, rows *graphstore.Rows[S, T], chunk *graphstore.GenerationBatch, source *graphstore.ReadView, now time.Time,
) error {
	emit := func(key graphstore.EdgeKey[S], floor graphstore.Floor) error {
		if floor.Expiration.After(now) {
			chunk.Check(rows.PutFloor(chunk, chunk.ID(),
				graphstore.FloorKey[S]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}, floor))
		}
		return chunk.Err()
	}
	if c.hasEdgeFloorReplayLocked() {
		return c.storage.edgeFloorReplay.VisitTombstones(ctx, emit)
	}
	if c.storage != nil && c.storage.omitsSettledEdgeTombstoneDeadlines {
		return c.streamStorageGenerationEdgeTombstones(ctx, source, emit)
	}
	for _, entry := range c.edgeTombstoneDeadlines.entries {
		floor := graphstore.Floor{HLC: entry.value, Expiration: entry.deadline}
		if err := emit(graphstore.EdgeKey[S](entry.key), floor); err != nil {
			return err
		}
	}
	return chunk.Err()
}

type selectedEdgeCausalAccounting struct {
	at            time.Time
	census        graphstore.EdgeFloorCensus
	identities    int
	identityBytes uint64
	deadlineBytes uint64
}

// The hidden graph is sealed. Verify that its retained floors equal the
// scratch export and count the union with bucket watermarks in key order.
func (c *GraphCache[S, T]) prepareReplayEdgeCausalAccounting(ctx context.Context, staged graphstore.GenerationRows, at time.Time) (*selectedEdgeCausalAccounting, error) {
	rows, replay := c.storage.rows, c.storage.edgeFloorReplay
	census, err := staged.EdgeFloorCensus(ctx)
	if err != nil {
		return nil, err
	}
	matches, err := matchReplayEdgeFloors(ctx, rows.Recovery(staged), replay, census, at)
	if err != nil {
		return nil, err
	}
	if !matches {
		return nil, fmt.Errorf("%w: staged Edge floors differ from GraphOnly replay", graphstore.ErrInvalidRow)
	}
	durableBase := c.storage.edgeFloorReplayStats.durableBase
	expected := c.edges.count()
	if durableBase {
		if err := c.verifyDurableReplayEdges(ctx, rows.Recovery(staged), at); err != nil {
			return nil, err
		}
		expected += c.storage.unprojectedEdgeCount
	}
	return c.collectSelectedEdgeCausalAccounting(ctx, staged, census, at, expected, func(record graphstore.EdgeCausalRecord[S]) bool {
		header, present := c.appliedEdgeBucketHeaderLocked(EdgeKey[S](record.Key))
		if durableBase && !present {
			return true // The ordered Source proof checked this durable partition.
		}
		return record.HeaderPresent == present && record.Header == header
	})
}

func (c *GraphCache[S, T]) verifyDurableReplayEdges(ctx context.Context, staged graphstore.RecoveryRows[S, T], at time.Time) error {
	store := c.storage
	var unprojected, projected int
	for row, err := range staged.EdgeHeaders(ctx) {
		if err != nil {
			return err
		}
		bucket := c.edges.bucket(row.Key.Tail, row.Key.Head)
		err = store.edgeFloorReplay.ReadEdgeBase(ctx, row.Key, func(view *graphstore.ReadView, header graphstore.Edge, present bool, _ graphstore.EdgeCausalFloors) error {
			if !present {
				return fmt.Errorf("%w: exported replay Edge has no original header", graphstore.ErrInvalidRow)
			}
			next, stop := iter.Pull2(staged.OrderedSources(ctx, row.Key, row.Edge))
			defer stop()
			match := func(id graphstore.SourceID, source graphstore.Source) error {
				actual, err, found := next()
				if err != nil {
					return err
				}
				if !found || actual.ID != id || !actual.Source.Equal(source) {
					return fmt.Errorf("%w: exported replay Source differs from its postimage", graphstore.ErrInvalidRow)
				}
				return nil
			}
			if bucket == nil {
				unprojected++
				if row.Edge != header {
					return fmt.Errorf("%w: unchanged replay header differs from its original", graphstore.ErrInvalidRow)
				}
				err := store.rows.VisitOrderedEdgeSources(ctx, view, row.Key, header, func(id graphstore.SourceID, source graphstore.Source) error {
					if cache.IsLiveAt(source.Expiration, at) {
						return match(id, source)
					}
					return nil
				})
				if err != nil {
					return err
				}
			} else {
				projected++
				bucket.mu.Lock()
				reader, owned := bucket.reader.(*pendingStoredResetReader[S, T])
				bucket.mu.Unlock()
				if !owned || reader.after != row.Edge || reader.before != header {
					return fmt.Errorf("%w: exported replay Edge differs from its owned suffix", graphstore.ErrInvalidRow)
				}
				if err := reader.visitPinned(ctx, view, header, true, match); err != nil {
					return err
				}
			}
			if _, err, found := next(); err != nil {
				return err
			} else if found {
				return fmt.Errorf("%w: exported replay acquired an extra Source", graphstore.ErrInvalidRow)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if unprojected != store.unprojectedEdgeCount || projected != c.edges.count() {
		return fmt.Errorf("%w: exported replay changed the Edge partition", graphstore.ErrInvalidRow)
	}
	return ctx.Err()
}

// The selected image owns Edge floor membership. The ordered merge counts
// the union with bucket watermarks without retaining any floor keys.
func (c *GraphCache[S, T]) collectSelectedEdgeCausalAccounting(ctx context.Context, cut graphstore.GenerationRows,
	census graphstore.EdgeFloorCensus, at time.Time, headersExpected int, checkHeader func(graphstore.EdgeCausalRecord[S]) bool,
) (*selectedEdgeCausalAccounting, error) {
	accounting := &selectedEdgeCausalAccounting{at: at, census: census}
	var headers int
	var derived graphstore.EdgeFloorCensus
	for record, err := range c.storage.rows.EdgeCausalRecords(ctx, cut) {
		if err != nil {
			return nil, err
		}
		key := EdgeKey[S](record.Key)
		if !checkHeader(record) {
			return nil, fmt.Errorf("%w: selected Edge header differs from the applied projection", graphstore.ErrInvalidRow)
		}
		if record.HeaderPresent {
			headers++
		}
		if record.Floors.Barrier != (hlc.Timestamp{}) {
			derived.Barriers++
		}
		floor := record.Floors.Tombstone
		if floor.HLC != (hlc.Timestamp{}) {
			derived.Tombstones++
			accounting.deadlineBytes += edgeTombstoneEstimatedBytes(key)
			if derived.OldestDeadline.IsZero() || floor.Expiration.Before(derived.OldestDeadline) {
				derived.OldestDeadline = floor.Expiration
			}
		}
		if record.Header.HLC != (hlc.Timestamp{}) || record.Floors.Barrier != (hlc.Timestamp{}) || floor.HLC != (hlc.Timestamp{}) {
			accounting.identities++
			accounting.identityBytes += causalEdgeEstimatedBytes(key)
		}
	}
	if headers != headersExpected || derived.Barriers != census.Barriers || derived.Tombstones != census.Tombstones ||
		!derived.OldestDeadline.Equal(census.OldestDeadline) {
		return nil, fmt.Errorf("%w: selected Edge differs from the certified causal census", graphstore.ErrInvalidRow)
	}
	return accounting, nil
}

var errReplayEdgeFloorMismatch = errors.New("graphcache: Edge floor differs from replay scratch")

// matchReplayEdgeFloors compares effective scratch membership with the
// supplied cut. Only a staged export applies an expiration filter.
func matchReplayEdgeFloors[S comparable, T any](ctx context.Context, recovery graphstore.RecoveryRows[S, T],
	replay *graphstore.EdgeFloorReplayOverlay[S, T], census graphstore.EdgeFloorCensus, at time.Time,
) (bool, error) {
	var barriers, tombstones uint64
	verify := func(kind graphstore.FloorKind, key graphstore.EdgeKey[S], want graphstore.Floor) error {
		got, found, err := recovery.GetFloor(graphstore.FloorKey[S]{Kind: kind, Tail: key.Tail, Head: key.Head})
		if err != nil {
			return err
		}
		if !found || want.HLC != got.HLC || !want.Expiration.Equal(got.Expiration) {
			return errReplayEdgeFloorMismatch
		}
		return nil
	}
	if err := replay.VisitBarriers(ctx, func(key graphstore.EdgeKey[S], stamp hlc.Timestamp) error {
		barriers++
		return verify(graphstore.EdgeBarrier, key, graphstore.Floor{HLC: stamp})
	}); err != nil {
		if errors.Is(err, errReplayEdgeFloorMismatch) {
			return false, nil
		}
		return false, err
	}
	if err := replay.VisitTombstones(ctx, func(key graphstore.EdgeKey[S], floor graphstore.Floor) error {
		if !at.IsZero() && !floor.Expiration.After(at) {
			return nil
		}
		tombstones++
		return verify(graphstore.EdgeTombstone, key, floor)
	}); err != nil {
		if errors.Is(err, errReplayEdgeFloorMismatch) {
			return false, nil
		}
		return false, err
	}
	return barriers == census.Barriers && tombstones == census.Tombstones, nil
}

// The selected image omitted elapsed D4 at the original export sample.
// Prune the compatibility heap only after selection, then install accounting
// proved from the durable rows rather than the remaining heap membership.
func (c *GraphCache[S, T]) installSelectedEdgeCausalAccountingLocked(accounting *selectedEdgeCausalAccounting) {
	for c.edgeTombstoneDeadlines.Len() != 0 {
		first := c.edgeTombstoneDeadlines.entries[0]
		if first.deadline.After(accounting.at) {
			break
		}
		c.edgeTombstoneDeadlines.remove(first.key)
	}
	c.edgeCausalIdentityCount = accounting.identities
	c.edgeCausalUsageBytes = accounting.identityBytes
	c.edgeTombstoneDeadlineBytes = accounting.deadlineBytes
	c.updateEdgeCausalHighWaterLocked()
	c.updateEdgeCausalBytesHighWaterLocked()
}
