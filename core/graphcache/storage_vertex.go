package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

type vertexPreimageReader[S comparable] func() (map[S]storedVertexBefore, error)

func (r vertexPreimageReader[S]) read() (map[S]storedVertexBefore, error) {
	if r == nil {
		return nil, nil
	}
	return r()
}

// PutVerticesFromCommittedCut admits local Put items using the active Tarp
// projection. The serving publisher must hold its write gate and have no
// graph effects awaiting WAL repair. This changes only preimage authority.
func (c *GraphCache[S, T]) PutVerticesFromCommittedCut(ctx context.Context, items []VertexItem[S, T], ts hlc.Timestamp, ifAbsent bool, admission *WriteAdmission) ([]PutOutcome, error) {
	outcomes := make([]PutOutcome, len(items))
	readBefore := c.vertexPreimageReader(ctx, vertexItemKeys(items))
	if ifAbsent {
		_, _, err := c.putVerticesIfAbsentChecked(items, ts, true, nil, outcomes, readBefore, admission)
		return outcomes, err
	}
	_, err := c.putVerticesWithExpirationHLC(items, ts, checkedVertexPutHLC, outcomes, readBefore, admission, nil)
	return outcomes, err
}

// ApplyVertexPutsFromCommittedCut applies already sequenced peer effects
// using the active Tarp projection and the existing replica admission and
// search behavior. It requires the same clean write cut as a local Put.
func (c *GraphCache[S, T]) ApplyVertexPutsFromCommittedCut(ctx context.Context, items []VertexItem[S, T], ts hlc.Timestamp) ([]PutOutcome, error) {
	outcomes := make([]PutOutcome, len(items))
	_, err := c.putVerticesWithExpirationHLC(items, ts, replicatedVertexPutHLC, outcomes, c.vertexPreimageReader(ctx, vertexItemKeys(items)), nil, nil)
	return outcomes, err
}

// DeleteVerticesFromCommittedCut plans exact HLC deletes on a clean Tarp
// cut. Replicated effects bypass local admission limits as on the RAM path.
func (c *GraphCache[S, T]) DeleteVerticesFromCommittedCut(ctx context.Context, keys []S, ts hlc.Timestamp, expiration time.Time, local bool) (DeleteOutcomes, error) {
	_, outcomes, err := c.deleteVerticesHLC(keys, ts, expiration, local, false, true, c.vertexPreimageReader(ctx, keys))
	return outcomes, err
}

func (c *GraphCache[S, T]) vertexPreimageReader(ctx context.Context, keys []S) vertexPreimageReader[S] {
	return func() (map[S]storedVertexBefore, error) {
		if c.storage == nil {
			return nil, errors.New("graphcache: committed Vertex planning requires bound storage")
		}
		return c.storedVertexPreimagesLocked(ctx, keys)
	}
}

type storedVertexBefore struct {
	meta      graphstore.VertexMetadata
	present   bool
	barrier   graphstore.Floor
	tombstone graphstore.Floor

	// A clock on a cold Vertex certified by the owned Delete planner is
	// already counted, even when it has no resident watermark entry.
	coldDeleteClock bool
}

func (b storedVertexBefore) causalState() causalState {
	return causalState{watermark: b.meta.HLC, barrier: b.barrier.HLC, tombstone: tombstoneEntry{ts: b.tombstone.HLC, expiration: b.tombstone.Expiration}}
}

func (b storedVertexBefore) lifetime(now time.Time) lifetimeBefore {
	return lifetimeBefore{expiration: b.meta.Expiration, live: b.present && cache.IsLiveAt(b.meta.Expiration, now)}
}

func (b storedVertexBefore) hasFloors() bool {
	return b.barrier.HLC != (hlc.Timestamp{}) || b.tombstone.HLC != (hlc.Timestamp{})
}

// An elapsed Vertex or tombstone still owns its causal slot until its
// physical record is reclaimed.
func (b storedVertexBefore) hasRetainedCausalState() bool {
	return b.present && b.meta.HLC != (hlc.Timestamp{}) || b.hasFloors()
}

// Read only the touched Vertex metadata and floors from one committed cut.
// The caller holds the graph lock and the serving publisher serializes
// durable graph changes. Search preparation may release the graph lock and
// then retry against a new cut.
func (c *GraphCache[S, T]) storedVertexPreimagesLocked(ctx context.Context, keys []S) (map[S]storedVertexBefore, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.storage == nil || len(keys) == 0 {
		return nil, nil
	}
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	before := make(map[S]storedVertexBefore, len(keys))
	err := c.storage.db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		for _, key := range keys {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, ok := before[key]; ok {
				continue
			}
			entry, err := c.storage.readStoredVertexBefore(snap, gen, key)
			if err != nil {
				return err
			}
			before[key] = entry
		}
		return nil
	})
	if err != nil && err != ctx.Err() {
		return nil, c.storage.fence(err)
	}
	return before, ctx.Err()
}

func (s *storageResidency[S, T]) readStoredVertexBefore(snap *tarp.Snapshot, gen uint64, key S) (storedVertexBefore, error) {
	meta, present, err := s.rows.GetVertexMetadata(snap, gen, key)
	if err != nil {
		return storedVertexBefore{}, err
	}
	return s.readVertexFloors(snap, gen, key, storedVertexBefore{meta: meta, present: present})
}

func (s *storageResidency[S, T]) readVertexFloors(snap *tarp.Snapshot, gen uint64, key S, before storedVertexBefore) (storedVertexBefore, error) {
	barrier, _, err := s.rows.GetFloor(snap, gen, graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: key})
	if err != nil {
		return storedVertexBefore{}, err
	}
	tombstone, _, err := s.rows.GetFloor(snap, gen, graphstore.FloorKey[S]{Kind: graphstore.VertexTombstone, Key: key})
	if err != nil {
		return storedVertexBefore{}, err
	}
	before.barrier, before.tombstone = barrier, tombstone
	return before, nil
}

func (c *GraphCache[S, T]) vertexLifetimeReaderLocked(before map[S]storedVertexBefore, now time.Time) func(S) lifetimeBefore {
	if before != nil {
		return func(key S) lifetimeBefore { return before[key].lifetime(now) }
	}
	return func(key S) lifetimeBefore {
		_, expiration, present, _ := c.vertices.PeekResident(key)
		return lifetimeBefore{expiration: expiration, live: present && cache.IsLiveAt(expiration, now)}
	}
}

func (c *GraphCache[S, T]) vertexStateAtCut(key S, before map[S]storedVertexBefore) causalState {
	if before != nil {
		return before[key].causalState()
	}
	return c.vertexCausalStateLocked(key)
}

// StoredVertexPutWitness identifies the exact applied payload of a pending
// WAL owner. A missing witness permits only a clean durable preimage.
type StoredVertexPutWitness[T any] struct {
	Stamp      hlc.Timestamp
	Expiration time.Time
	Matches    func(T) bool
}

// ErrStoredVertexPutPreimage reports that a live peer batch needs WAL owner
// repair before its applied preimages can be proved. No item was applied.
var ErrStoredVertexPutPreimage = errors.New("graphcache: unproved stored Vertex Put preimage")

// ApplyStoredReplicatedVertexPuts certifies a live peer batch or an explicit
// singleton permanent barrier against one committed lineage and its applied
// WAL owners. The serving publisher serializes graph writes while the effects
// await WAL append. The final indexes contain one accepted effect per key.
func (c *GraphCache[S, T]) ApplyStoredReplicatedVertexPuts(ctx context.Context, items []VertexItem[S, T], stamp hlc.Timestamp, lineage uint64, owners map[S]StoredVertexPutWitness[T]) ([]PutOutcome, []int, error) {
	outcomes := make([]PutOutcome, len(items))
	mode := replicatedLiveVertexPutHLC
	if len(items) == 1 && items[0].CausalBarrier {
		mode = replicatedVertexPutHLC
	}
	var final []int
	_, err := c.putVerticesWithExpirationHLC(items, stamp, mode, outcomes, nil, nil, func(indexes []int) error {
		if err := c.certifyStoredVertexPutPreimagesLocked(ctx, items, indexes, stamp, lineage, owners); err != nil {
			return err
		}
		final = indexes
		return nil
	})
	return outcomes, final, err
}

func (c *GraphCache[S, T]) certifyStoredVertexPutPreimagesLocked(ctx context.Context, items []VertexItem[S, T], final []int, stamp hlc.Timestamp, lineage uint64, owners map[S]StoredVertexPutWitness[T]) error {
	return c.withStoredVertexPreimageCut(ctx, lineage, func(view *graphstore.ReadView) error {
		for _, i := range final {
			key := items[i].Key
			if _, err := c.appliedStoredVertexBeforeLocked(ctx, view, key, stamp, owners[key], false); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
}

// VertexPutSupersededByAppliedFloor reports a stable no-op while the
// serving publisher excludes competing graph writes. A tombstone is not a
// stable floor because its deadline may pass before the application sample.
func (c *GraphCache[S, T]) VertexPutSupersededByAppliedFloor(key S, stamp hlc.Timestamp) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return stamp.Less(c.vertexHLC[key]) || stamp.Less(c.vertexCausalBarriers[key])
}

// ApplyStoredReplicatedVertexDeletes plans an exact peer Delete on a durable
// cut overlaid with the witnessed postimages of older pending Put owners.
// The serving publisher serializes this call with owner repair and excludes
// other graph-changing effects on the request keys.
func (c *GraphCache[S, T]) ApplyStoredReplicatedVertexDeletes(ctx context.Context, keys []S, stamp hlc.Timestamp, expiration time.Time, lineage uint64, owners map[S]StoredVertexPutWitness[T]) (DeleteOutcomes, error) {
	return c.applyStoredVertexDeletes(ctx, keys, stamp, expiration, lineage, owners, false)
}

// ApplyStoredLocalVertexDeletes admits exact local Delete effects when the
// serving owner has proved that other pending effects cannot edit their
// Vertex rows. Local causal capacity limits still apply.
func (c *GraphCache[S, T]) ApplyStoredLocalVertexDeletes(ctx context.Context, keys []S, stamp hlc.Timestamp, expiration time.Time, lineage uint64) (DeleteOutcomes, error) {
	return c.applyStoredVertexDeletes(ctx, keys, stamp, expiration, lineage, nil, true)
}

func (c *GraphCache[S, T]) applyStoredVertexDeletes(ctx context.Context, keys []S, stamp hlc.Timestamp, expiration time.Time, lineage uint64, owners map[S]StoredVertexPutWitness[T], strict bool) (DeleteOutcomes, error) {
	readBefore := func() (map[S]storedVertexBefore, error) {
		preimages := make(map[S]storedVertexBefore, len(keys))
		err := c.withStoredVertexPreimageCut(ctx, lineage, func(view *graphstore.ReadView) error {
			for _, key := range keys {
				if _, seen := preimages[key]; seen {
					continue
				}
				before, err := c.appliedStoredVertexBeforeLocked(ctx, view, key, stamp, owners[key], true)
				if err != nil {
					return err
				}
				preimages[key] = before
			}
			return ctx.Err()
		})
		return preimages, err
	}
	_, outcomes, err := c.deleteVerticesHLC(keys, stamp, expiration, strict, false, true, readBefore)
	return outcomes, err
}

func (c *GraphCache[S, T]) withStoredVertexPreimageCut(ctx context.Context, lineage uint64, read func(*graphstore.ReadView) error) (err error) {
	if c.storage == nil || lineage == 0 {
		return ErrStoredVertexPutPreimage
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	view, err := c.storage.read()
	if err != nil {
		return c.storage.fence(err)
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			err = errors.Join(err, c.storage.fence(closeErr))
		}
	}()
	if view.Lineage() != lineage {
		return ErrStoredVertexPutPreimage
	}
	return read(view)
}

func (c *GraphCache[S, T]) appliedStoredVertexBeforeLocked(ctx context.Context, view *graphstore.ReadView, key S, stamp hlc.Timestamp, owner StoredVertexPutWitness[T], forDelete bool) (storedVertexBefore, error) {
	if err := ctx.Err(); err != nil {
		return storedVertexBefore{}, err
	}
	before, err := c.storage.readStoredVertexBefore(view.Snapshot, view.Generation, key)
	if err != nil {
		return storedVertexBefore{}, c.storage.fence(err)
	}
	if before.hasFloors() || before.present && !before.meta.HLC.Less(stamp) || c.vertexHasFloorsLocked(key) {
		return storedVertexBefore{}, ErrStoredVertexPutPreimage
	}
	_, expiry, resident, cold := c.vertices.PeekResident(key)
	if resident == before.present && (!resident || cold) && expiry.Equal(before.meta.Expiration) {
		if forDelete && cold {
			// Acknowledged payloads belong to this committed lineage. The
			// Delete planner consumes this exact preimage before application.
			before.coldDeleteClock = before.meta.HLC != (hlc.Timestamp{})
			return before, nil
		}
		if c.vertexHLC[key] == before.meta.HLC {
			return before, nil
		}
	}
	if owner.Matches == nil || !owner.Stamp.Less(stamp) || owner.Stamp.Less(before.meta.HLC) ||
		!c.matchesStoredLiveVertexPutLocked(key, owner.Stamp, owner.Expiration, owner.Matches) {
		return storedVertexBefore{}, ErrStoredVertexPutPreimage
	}
	before.present = true
	before.meta.HLC, before.meta.Expiration = owner.Stamp, owner.Expiration
	return before, nil
}

// OwnStoredLiveVertexPut binds a graph-applied singleton Put to a
// committed floor-free lineage after a definite rejection. It replaces the
// caller's applied value with its byte-identical immutable WAL value. The
// exact accepted deadline may already have elapsed. The serving publisher
// excludes other graph writes across this check.
func (c *GraphCache[S, T]) OwnStoredLiveVertexPut(ctx context.Context, key S, stamp hlc.Timestamp, expiration time.Time, owned T, matches func(T) bool) (uint64, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.matchesStoredLiveVertexPutLocked(key, stamp, expiration, matches) {
		return 0, false, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	view, err := c.storage.read()
	if err != nil {
		return 0, false, c.storage.fence(err)
	}
	before, readErr := c.storage.readStoredVertexBefore(view.Snapshot, view.Generation, key)
	if err := errors.Join(readErr, view.Close()); err != nil {
		return 0, false, c.storage.fence(err)
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if before.hasFloors() || before.present && !before.meta.HLC.Less(stamp) {
		return 0, false, nil
	}
	c.vertices.PutWithExpiration(key, owned, expiration)
	return view.Lineage(), true, nil
}

// StorageLiveVertexPutPublished releases the value only if the caller's
// exact committed postimage still owns the applied Vertex. The service keeps
// its publication cut until this acknowledgement returns.
func (c *GraphCache[S, T]) StorageLiveVertexPutPublished(key S, stamp hlc.Timestamp, expiration time.Time, matches func(T) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.matchesStoredLiveVertexPutLocked(key, stamp, expiration, matches) {
		c.vertices.ReleaseValue(key)
	}
}

func (c *GraphCache[S, T]) matchesStoredLiveVertexPutLocked(key S, stamp hlc.Timestamp, expiration time.Time, matches func(T) bool) bool {
	if c.storage == nil || stamp == (hlc.Timestamp{}) || c.vertexHLC[key] != stamp || c.vertexHasFloorsLocked(key) {
		return false
	}
	value, expiry, present, cold := c.vertices.PeekResident(key)
	return present && !cold && expiry.Equal(expiration) && matches(value)
}
