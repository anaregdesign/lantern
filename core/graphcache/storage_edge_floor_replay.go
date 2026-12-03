package graphcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

type replayEdgeFloorStats struct {
	barriers int
	oldest   time.Time
	revision uint64 // Invalidates a sealed export if its scratch changes.
}

func (c *GraphCache[S, T]) residentEdgeFloorsLocked(key EdgeKey[S]) graphstore.EdgeCausalFloors {
	tombstone, _ := c.edgeTombstoneLocked(key)
	return graphstore.EdgeCausalFloors{Barrier: c.edgeCausalBarriers[key], Tombstone: tombstone.floor()}
}

func (c *GraphCache[S, T]) hasEdgeFloorReplayLocked() bool {
	return c.storage != nil && c.storage.edgeFloorReplay != nil
}

// The replay owns the current bucket and the scratch owns its D3/D4.
// Keep this preimage local to the affected key and use it for both the
// causal decision and the corresponding scratch replacement.
func (c *GraphCache[S, T]) replayedEdgePreimageLocked(key EdgeKey[S]) (edgeCausalPreimage, error) {
	if err := c.StorageError(); err != nil {
		return edgeCausalPreimage{}, err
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
			if !found || removed != row.Edge {
				return c.onlineStorageError(ctx, fmt.Errorf("%w: replay lost a committed Edge without its retirement", graphstore.ErrInvalidRow))
			}
			continue
		}
		if !c.stageStorageGenerationEdge(ctx, rows, chunk, source, row.Key, at, bucket, true) {
			return chunk.Err()
		}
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
	return c.collectSelectedEdgeCausalAccounting(ctx, staged, census, at, c.edges.count(), func(record graphstore.EdgeCausalRecord[S]) bool {
		header, present := c.appliedEdgeBucketHeaderLocked(EdgeKey[S](record.Key))
		return record.HeaderPresent == present && record.Header == header
	})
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
