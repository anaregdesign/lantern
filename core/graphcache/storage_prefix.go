package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// DeleteByPrefixFromCommittedCut selects the exact bounded victims on the
// committed Tarp cut. The caller must hold the serving publication gate with
// no graph effects awaiting WAL repair. Only the declared storage key
// projection is eligible. Preflight and application share the graph lock.
func (c *GraphCache[S, T]) DeleteByPrefixFromCommittedCut(ctx context.Context, prefix string, limit uint32, ts hlc.Timestamp, expiration time.Time, preflight func([]S) error) ([]S, error) {
	if preflight == nil || limit == 0 {
		return nil, errors.New("graphcache: stored prefix delete requires preflight and a positive limit")
	}
	if expiration.IsZero() {
		return c.deleteByPrefixKeys(ctx, prefix, uint64(limit), preflight, true)
	}
	return c.deleteByPrefixHLC(ctx, prefix, limit, ts, expiration, true, preflight, true)
}

func (c *GraphCache[S, T]) storedPrefixDeleteEnabledLocked(requested bool) bool {
	return requested && c.storage != nil && c.storagePrefixOrder
}

type storedPrefixDeletePlan[S comparable] struct {
	keys          []S
	coldClocked   []bool // Aligned with keys, in the disjoint range scan order.
	barriers      map[S]hlc.Timestamp
	tombstones    map[S]graphstore.Floor
	newIdentities int
	hadCandidates bool
}

// Scan only admitted metadata ranges, with one wall sample for TTL and
// tombstones. Count live candidates before HLC filtering, preserving the
// original prefix victim cap even when some are causally superseded.
func (c *GraphCache[S, T]) storedPrefixDeleteVictimsLocked(ctx context.Context, prefix string, limit uint64, ts *hlc.Timestamp) (storedPrefixDeletePlan[S], error) {
	if err := c.StorageError(); err != nil {
		return storedPrefixDeletePlan[S]{}, err
	}
	scope := queryViewFromContext(ctx)
	now := time.Now()
	var plan storedPrefixDeletePlan[S]
	var candidates uint64
	err := c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		for interval := range scope.Ranges(prefix, false, false) {
			for row, err := range c.storage.rows.LiveVertexRange(ctx, view.Rows(), interval.Lower, interval.Upper, nil, false, true, now) {
				if err != nil {
					return err
				}
				candidates++
				before := storedVertexBefore{
					meta:    graphstore.VertexMetadata{Expiration: row.Vertex.Expiration, HLC: row.Vertex.HLC},
					present: true,
				}
				accepted := true
				if ts != nil {
					before, err = c.storage.readVertexFloors(view.Snapshot, view.Generation, row.Key, before)
					if err != nil {
						return err
					}
					if c.readsSettledVertexTombstones() && !c.matchesSettledVertexTombstoneLocked(row.Key, before.tombstone) {
						return graphstore.ErrInvalidRow
					}
					accepted = before.causalState().transition(deleteWrite, *ts, now) == installDelete
				} else if c.storage.readsSettledVertexBarriers() && c.vertexBarrierCount != 0 {
					before.barrier, err = c.appliedVertexBarrierFromCutLocked(view, row.Key)
					if err != nil {
						return err
					}
				}
				if accepted {
					coldClock := c.hasStoredVertexClockLocked(row.Key, before)
					plan.keys = append(plan.keys, row.Key)
					plan.coldClocked = append(plan.coldClocked, coldClock)
					if before.barrier.HLC != (hlc.Timestamp{}) && c.storage.readsSettledVertexBarriers() {
						if plan.barriers == nil {
							plan.barriers = make(map[S]hlc.Timestamp)
						}
						plan.barriers[row.Key] = before.barrier.HLC
					}
					if ts != nil {
						if c.readsSettledVertexTombstones() && before.tombstone.HLC != (hlc.Timestamp{}) {
							if plan.tombstones == nil {
								plan.tombstones = make(map[S]graphstore.Floor)
							}
							plan.tombstones[row.Key] = before.tombstone
						}
						hasIdentity := before.hasRetainedCausalState()
						if c.storage.recoveryExpired {
							// Physically elapsed D4 may have been normalized out
							// of the applied count during startup.
							hasIdentity = coldClock || before.barrier.HLC != (hlc.Timestamp{}) || c.vertexHasCausalStateLocked(row.Key)
						}
						if !hasIdentity {
							plan.newIdentities++
						}
					}
				}
				if candidates == limit {
					return nil
				}
			}
		}
		return nil
	})
	if err != nil && err != ctx.Err() {
		return storedPrefixDeletePlan[S]{}, c.storage.fence(err)
	}
	plan.hadCandidates = candidates != 0
	return plan, ctx.Err()
}

// EnableStorageKeyPrefixIndex enables prefix operations when the graphstore
// Rows encode the exact string key bytes in lexicographic order. A detached
// staging graph uses a radix until its generation is published.
func EnableStorageKeyPrefixIndex[S ~string, T any](c *GraphCache[S, T]) {
	EnablePrefixIndex(c)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.storagePrefixOrder = true
}

// UsesStorageKeyPrefixIndex reports whether prefix operations use the ordered
// keys of a bound graphstore. RAM-only prefix indexes use their radix instead.
func (c *GraphCache[S, T]) UsesStorageKeyPrefixIndex() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.storage != nil && c.storagePrefixOrder
}

// Caller owns the fresh cache or its exclusive publication cut.
func (c *GraphCache[S, T]) releaseStorageIndexes() {
	// Public edge scans use the stored (tail, head) order. Internal scans
	// that operate on a staged bucket support sorting its current heads.
	c.headByTail = nil
	if c.storagePrefixOrder {
		c.prefixIndex = nil
	}
}

// walkVertexPrefix walks the configured projection, respecting each admitted
// interval before accessing a current row. Inclusive bounds are needed when
// resuming the tail of an edge cursor.
func (c *GraphCache[S, T]) walkVertexPrefix(ctx context.Context, prefix, after string, inclusive, reverse, edges bool, visit func(string) bool) {
	if c.prefixIndex != nil {
		walkVisiblePrefix(ctx, c.prefixIndex, prefix, after, inclusive, reverse, edges, visit)
		return
	}
	c.walkStoredVertexKeys(ctx, prefix, after, inclusive, reverse, edges, func(key S) bool {
		return visit(c.prefixKeys.encode(key))
	})
}

func (c *GraphCache[S, T]) walkStoredVertexKeys(ctx context.Context, prefix, after string, inclusive, reverse, edges bool, visit func(S) bool) {
	scope := queryViewFromContext(ctx)
	err := c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		for interval := range scope.RangesFrom(prefix, RangeCursor{Key: after, Inclusive: inclusive}, edges, reverse) {
			for key, err := range c.storage.rows.VertexKeysRange(ctx, view.Rows(), interval.Lower, interval.Upper, nil, reverse) {
				if err != nil {
					return err
				}
				projected := c.prefixKeys.encode(key)
				if edges && !scope.Vertex(projected) {
					continue
				}
				if !visit(key) {
					return nil
				}
			}
		}
		return nil
	})
	if err != nil && ctx.Err() == nil {
		c.storage.fence(err)
	}
}

func (c *GraphCache[S, T]) walkStoredTailHeads(ctx context.Context, tail S, tailProj, prefix, after string, now time.Time, visit func(string, S, string, S, float32, time.Time) bool) bool {
	scope := queryViewFromContext(ctx)
	remaining := true
	err := c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		for bounds := range scope.RangesFrom(prefix, RangeCursor{Key: after}, true, false) {
			for head, err := range c.storage.rows.EdgeHeadsRange(ctx, view.Rows(), tail, bounds.Lower, bounds.Upper, nil) {
				if err != nil {
					return err
				}
				projected := c.prefixKeys.encode(head)
				// During WAL repair a Vertex Delete is already applied, even
				// while the committed cut still contains its metadata.
				if !scope.Edge(tailProj, projected) || !c.vertices.HasAt(head, now) {
					continue
				}
				d, err := c.storage.rows.EdgeAt(ctx, view.Rows(), graphstore.EdgeKey[S]{Tail: tail, Head: head}, now)
				if err != nil {
					return err
				}
				if d.Found && !visit(tailProj, tail, projected, head, d.Weight, d.Expiration) {
					remaining = false
					return nil
				}
			}
		}
		return nil
	})
	if err != nil {
		if ctx.Err() == nil {
			c.storage.fence(err)
		}
		return false
	}
	return remaining
}
