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
	_, err := c.putVerticesWithExpirationHLC(items, ts, checkedVertexPutHLC, outcomes, readBefore, admission)
	return outcomes, err
}

// ApplyVertexPutsFromCommittedCut applies already sequenced peer effects
// using the active Tarp projection and the existing replica admission and
// search behavior. It requires the same clean write cut as a local Put.
func (c *GraphCache[S, T]) ApplyVertexPutsFromCommittedCut(ctx context.Context, items []VertexItem[S, T], ts hlc.Timestamp) ([]PutOutcome, error) {
	outcomes := make([]PutOutcome, len(items))
	_, err := c.putVerticesWithExpirationHLC(items, ts, replicatedVertexPutHLC, outcomes, c.vertexPreimageReader(ctx, vertexItemKeys(items)), nil)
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
}

func (b storedVertexBefore) causalState() causalState {
	return causalState{watermark: b.meta.HLC, barrier: b.barrier.HLC, tombstone: tombstoneEntry{ts: b.tombstone.HLC, expiration: b.tombstone.Expiration}}
}

func (b storedVertexBefore) lifetime(now time.Time) lifetimeBefore {
	return lifetimeBefore{expiration: b.meta.Expiration, live: b.present && cache.IsLiveAt(b.meta.Expiration, now)}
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
			meta, present, err := c.storage.rows.GetVertexMetadata(snap, gen, key)
			if err != nil {
				return err
			}
			withoutFloors := storedVertexBefore{meta: meta, present: present}
			entry, err := c.storage.readVertexFloors(snap, gen, key, withoutFloors)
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

// CertifyStoredLiveVertexPut binds a graph-applied singleton Put to a
// committed floor-free lineage after a definite rejection. The expiration
// is the exact accepted deadline, which may already have elapsed. The serving
// owner excludes other graph publications across the check. False leaves the
// caller on its existing repair path.
func (c *GraphCache[S, T]) CertifyStoredLiveVertexPut(ctx context.Context, key S, stamp hlc.Timestamp, expiration time.Time, matches func(T) bool) (uint64, bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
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
	meta, found, readErr := c.storage.rows.GetVertexMetadata(view.Snapshot, view.Generation, key)
	var before storedVertexBefore
	if readErr == nil {
		before, readErr = c.storage.readVertexFloors(view.Snapshot, view.Generation, key, storedVertexBefore{meta: meta, present: found})
	}
	if err := errors.Join(readErr, view.Close()); err != nil {
		return 0, false, c.storage.fence(err)
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if before.barrier.HLC != (hlc.Timestamp{}) || before.tombstone.HLC != (hlc.Timestamp{}) ||
		before.present && !before.meta.HLC.Less(stamp) {
		return 0, false, nil
	}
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
