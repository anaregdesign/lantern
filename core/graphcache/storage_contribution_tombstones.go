package graphcache

import (
	"context"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

type durableContributionTombstones struct {
	active bool
	count  int
	oldest time.Time
}

type contributionTombstoneChange[S comparable] struct {
	key    EdgeContributionKey[S]
	before tombstoneEntry
	after  tombstoneEntry
}

type contributionTombstonePlan[S comparable] struct {
	changes []contributionTombstoneChange[S]
	oldest  time.Time
}

func (c *GraphCache[S, T]) contributionTombstoneCountLocked() int {
	if c.durableContributionTombstones.active {
		return c.durableContributionTombstones.count
	}
	return c.edgeContributionTombstones.Len()
}

func (c *GraphCache[S, T]) contributionTombstoneMinimumLocked() time.Time {
	if c.durableContributionTombstones.active {
		return c.durableContributionTombstones.oldest
	}
	if c.edgeContributionTombstones.Len() > 0 {
		return c.edgeContributionTombstones.entries[0].deadline
	}
	return time.Time{}
}

// AppliedContributionTombstoneWitness returns the latest exact publication
// acknowledged by the applied contribution floor owner.
func (c *GraphCache[S, T]) AppliedContributionTombstoneWitness() graphstore.ContributionTombstoneWitness {
	if c.storage != nil {
		if witness := c.storage.contributionD4.Load(); witness != nil {
			return *witness
		}
	}
	return graphstore.ContributionTombstoneWitness{}
}

func (c *GraphCache[S, T]) checkContributionTombstoneWitness(ctx context.Context, view *graphstore.ReadView) error {
	found, err := view.ContributionTombstoneWitness(ctx)
	if err != nil {
		return err
	}
	if want := c.AppliedContributionTombstoneWitness(); !want.Certified() || found != want {
		return fmt.Errorf("%w: selected Contribution tombstone cut differs from the applied witness", graphstore.ErrInvalidRow)
	}
	return nil
}

func (c *GraphCache[S, T]) readCommittedContributionFloorOnCut(ctx context.Context, view *graphstore.ReadView, key EdgeContributionKey[S]) (graphstore.Floor, bool, error) {
	floorKey := contributionDeleteFloor(key)
	if c.durableContributionTombstones.active {
		floor, err := c.storage.rows.CertifiedContributionTombstone(ctx, view.Rows(), floorKey)
		return floor, floor.HLC != (hlc.Timestamp{}), err
	}
	return c.storage.rows.GetFloor(view.Snapshot, view.Generation, floorKey)
}

func (c *GraphCache[S, T]) contributionFloorOnCutLocked(ctx context.Context, view *graphstore.ReadView, key EdgeContributionKey[S]) (tombstoneEntry, bool, error) {
	floor, present := c.residentContributionFloorLocked(key)
	if present || !c.durableContributionTombstones.active {
		return floor, present, nil
	}
	row, found, err := c.readCommittedContributionFloorOnCut(ctx, view, key)
	return tombstoneEntry{ts: row.HLC, expiration: row.Expiration}, found, err
}

func (c *GraphCache[S, T]) appliedContributionTombstoneLocked(key EdgeContributionKey[S]) (floor tombstoneEntry, present bool, err error) {
	if key.ContribID.IsZero() {
		return tombstoneEntry{}, false, nil
	}
	if floor, present = c.residentContributionFloorLocked(key); present || !c.durableContributionTombstones.active {
		return floor, present, nil
	}
	ctx := context.Background()
	err = c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		if err := c.checkContributionTombstoneWitness(ctx, view); err != nil {
			return err
		}
		floor, present, err = c.contributionFloorOnCutLocked(ctx, view, key)
		return err
	})
	if err != nil {
		return floor, present, c.storage.fence(err)
	}
	return floor, present, nil
}

func (c *GraphCache[S, T]) planDurableContributionTombstonesLocked(ctx context.Context, accepted []EdgeContributionKey[S], stamp hlc.Timestamp, expiration, now time.Time) (plan contributionTombstonePlan[S], err error) {
	if !c.durableContributionTombstones.active || stamp == (hlc.Timestamp{}) || !now.Before(expiration) || len(accepted) == 0 {
		return plan, nil
	}
	plan.oldest = c.durableContributionTombstones.oldest
	err = c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		if err := c.checkContributionTombstoneWitness(ctx, view); err != nil {
			return err
		}
		seen := make(map[EdgeContributionKey[S]]struct{}, len(accepted))
		refresh := false
		for _, key := range accepted {
			if _, duplicate := seen[key]; duplicate {
				continue
			}
			seen[key] = struct{}{}
			before, _, err := c.contributionFloorOnCutLocked(ctx, view, key)
			if err != nil {
				return err
			}
			after, changed := before.replace(stamp, expiration)
			if !changed || after.matchesFloor(before.floor()) {
				continue
			}
			plan.changes = append(plan.changes, contributionTombstoneChange[S]{key: key, before: before, after: after})
			refresh = refresh || !before.expiration.IsZero() && before.expiration.Equal(plan.oldest) &&
				after.expiration.After(before.expiration)
			plan.oldest = earlierContributionDeadline(plan.oldest, after.expiration)
		}
		if refresh {
			plan.oldest, err = c.minimumContributionFloorOnCutLocked(ctx, view, plan.changes)
		}
		return err
	})
	if err != nil {
		return plan, c.onlineStorageError(ctx, err)
	}
	return plan, nil
}

func earlierContributionDeadline(a, b time.Time) time.Time {
	if !b.IsZero() && (a.IsZero() || b.Before(a)) {
		return b
	}
	return a
}

func (c *GraphCache[S, T]) minimumContributionFloorOnCutLocked(ctx context.Context, view *graphstore.ReadView, changes []contributionTombstoneChange[S]) (time.Time, error) {
	var pending time.Time
	var replaced map[EdgeContributionKey[S]]struct{}
	if len(changes) != 0 {
		replaced = make(map[EdgeContributionKey[S]]struct{}, len(changes))
		for _, change := range changes {
			replaced[change.key] = struct{}{}
			pending = earlierContributionDeadline(pending, change.after.expiration)
		}
		for _, edit := range c.edgeContributionTombstones.entries {
			if _, changed := replaced[edit.key]; !changed {
				pending = earlierContributionDeadline(pending, edit.deadline)
			}
		}
	} else if c.edgeContributionTombstones.Len() != 0 {
		pending = c.edgeContributionTombstones.entries[0].deadline
	}
	var excluded func(graphstore.FloorKey[S]) bool
	if len(replaced) != 0 || c.edgeContributionTombstones.Len() != 0 {
		excluded = func(floor graphstore.FloorKey[S]) bool {
			key := EdgeContributionKey[S]{Tail: floor.Tail, Head: floor.Head, ContribID: floor.ContribID}
			_, changed := replaced[key]
			_, editing := c.edgeContributionTombstones.lookup(key)
			return changed || editing
		}
	}
	minimum, certified, err := c.storage.rows.OldestContributionTombstoneDeadlineExcluding(ctx, view.Rows(), excluded)
	if err != nil {
		return time.Time{}, err
	}
	if !certified {
		return time.Time{}, graphstore.ErrInvalidRow
	}
	return earlierContributionDeadline(pending, minimum), nil
}

func (c *GraphCache[S, T]) accountNewContributionFloorLocked(key EdgeContributionKey[S]) {
	if c.durableContributionTombstones.active {
		c.durableContributionTombstones.count++
	}
	c.recordNewEdgeContributionTombstoneLocked(key)
}

func (c *GraphCache[S, T]) visitContributionTombstonesLocked(ctx context.Context, view *graphstore.ReadView, visit func(EdgeContributionKey[S], tombstoneEntry) error) error {
	if c.durableContributionTombstones.active {
		if view == nil {
			return c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
				return c.visitContributionTombstonesLocked(ctx, view, visit)
			})
		}
		if err := c.checkContributionTombstoneWitness(ctx, view); err != nil {
			return c.onlineStorageError(ctx, err)
		}
		for row, err := range c.storage.rows.FloorsOfKind(ctx, view.Snapshot, view.Generation, graphstore.ContributionTombstone) {
			if err != nil {
				return c.onlineStorageError(ctx, err)
			}
			key := EdgeContributionKey[S]{row.Key.Tail, row.Key.Head, row.Key.ContribID}
			if _, pending := c.residentContributionFloorLocked(key); !pending {
				if err := visit(key, tombstoneEntry{ts: row.Floor.HLC, expiration: row.Floor.Expiration}); err != nil {
					return err
				}
			}
		}
	}
	for _, entry := range c.edgeContributionTombstones.entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := visit(entry.key, tombstoneEntry{ts: entry.value, expiration: entry.deadline}); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// EnableDurableContributionTombstoneRecovery lets a serving publication
// owner stream the startup census before it certifies the applied cut.
func (c *GraphCache[S, T]) EnableDurableContributionTombstoneRecovery() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.storage != nil {
		return graphstore.ErrGenerationChanged
	}
	c.restoreDurableContributionTombstones = true
	return nil
}

// CertifyStorageContributionTombstones transfers settled membership to the
// verified storage cut after private startup normalization.
func (c *GraphCache[S, T]) CertifyStorageContributionTombstones(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.storage == nil || c.storage.recoveryExpired || c.storage.graphSnapshotReplay ||
		c.storage.contributionD4.Load() != nil {
		return graphstore.ErrGenerationChanged
	}
	return c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		witness, err := view.ContributionTombstoneWitness(ctx)
		if err != nil {
			return err
		}
		if !witness.Certified() {
			return graphstore.ErrInvalidRow
		}
		if err := c.releaseSettledContributionTombstonesLocked(ctx, view, true); err != nil {
			return err
		}
		c.storage.contributionD4.Store(&witness)
		c.restoreDurableContributionTombstones = true
		return nil
	})
}

// StorageContributionTombstoneGenerationPublished transfers the witness
// after adopting the selected graph and its applied floor census.
func (c *GraphCache[S, T]) StorageContributionTombstoneGenerationPublished(previous, published graphstore.ContributionTombstoneWitness) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.acknowledgeContributionWitness(previous, published); err != nil {
		return err
	}
	if !previous.Certified() || c.storage.recoveryExpired || c.durableContributionTombstones.active {
		return nil
	}
	ctx := context.Background()
	return c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		if err := c.checkContributionTombstoneWitness(ctx, view); err != nil {
			return c.storage.fence(err)
		}
		return c.releaseSettledContributionTombstonesLocked(ctx, view, false)
	})
}

func (c *GraphCache[S, T]) releaseSettledContributionTombstonesLocked(ctx context.Context, view *graphstore.ReadView, requireExact bool) error {
	if c.durableContributionTombstones.active {
		return nil
	}
	oldest, certified, err := c.storage.rows.OldestContributionTombstoneDeadlineExcluding(ctx, view.Rows(), nil)
	if err != nil {
		return err
	}
	if !certified || !oldest.Equal(c.contributionTombstoneMinimumLocked()) {
		if !requireExact {
			// A detached fallback can normalize visible floors at its
			// application sample while selecting an older physical image.
			return nil
		}
		return fmt.Errorf("%w: Contribution applied deadline census disagrees with the selected cut", graphstore.ErrInvalidRow)
	}
	c.durableContributionTombstones = durableContributionTombstones{
		active: true, count: c.edgeContributionTombstones.Len(), oldest: oldest,
	}
	c.edgeContributionTombstones = indexedCausalDeadlineHeap[EdgeContributionKey[S], hlc.Timestamp]{}
	return nil
}

func (c *GraphCache[S, T]) acknowledgeContributionWitness(previous, published graphstore.ContributionTombstoneWitness) error {
	if !previous.Certified() {
		return nil
	}
	current := c.storage.contributionD4.Load()
	if current == nil || *current != previous || !published.Certified() ||
		previous != published && !c.storage.contributionD4.CompareAndSwap(current, &published) {
		return c.storage.fence(fmt.Errorf("%w: Contribution tombstone publication does not acknowledge the applied cut", graphstore.ErrInvalidRow))
	}
	return nil
}

// StorageContributionTombstonesPublished acknowledges a writer without the
// aggregate lock. Pending later effects remain applied over this committed cut.
func (c *GraphCache[S, T]) StorageContributionTombstonesPublished(previous, published graphstore.ContributionTombstoneWitness, keys []EdgeContributionKey[S]) error {
	if previous == published && len(keys) == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.storageContributionTombstonesPublishedLocked(previous, published, keys)
}

// StorageContributionTombstonesPublished acknowledges the selected cut while
// the staged Contribution transaction still owns graph visibility. A clean
// terminal edit can then release its certified isolated endpoint descriptors.
func (tx *EdgeContributionDeleteTransaction[S, T]) StorageContributionTombstonesPublished(previous, published graphstore.ContributionTombstoneWitness, keys []EdgeContributionKey[S]) error {
	stage := tx.stage
	if err := stage.base.cache.storageContributionTombstonesPublishedLocked(previous, published, keys); err != nil {
		return err
	}
	if stage.base.topology != nil {
		stage.base.storageTerminalEdgesPublished()
	}
	return nil
}

func (c *GraphCache[S, T]) storageContributionTombstonesPublishedLocked(previous, published graphstore.ContributionTombstoneWitness, keys []EdgeContributionKey[S]) error {
	var settled []EdgeContributionKey[S]
	if c.durableContributionTombstones.active && len(keys) > 0 && c.edgeContributionTombstones.Len() > 0 {
		ctx := context.Background()
		err := c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
			got, err := view.ContributionTombstoneWitness(ctx)
			if err != nil {
				return err
			}
			if !published.Certified() || got != published {
				return graphstore.ErrGenerationChanged
			}
			for _, key := range keys {
				edit, pending := c.residentContributionFloorLocked(key)
				if !pending {
					continue
				}
				floor, err := c.storage.rows.CertifiedContributionTombstone(ctx, view.Rows(), contributionDeleteFloor(key))
				if err != nil {
					return err
				}
				if edit.matchesFloor(floor) {
					settled = append(settled, key)
				}
			}
			return nil
		})
		if err != nil {
			return c.storage.fence(err)
		}
	}
	if err := c.acknowledgeContributionWitness(previous, published); err != nil {
		return err
	}
	for _, key := range settled {
		c.edgeContributionTombstones.remove(key)
	}
	return nil
}

func (c *GraphCache[S, T]) refreshContributionMinimumAfterExpiryLocked(expired []graphstore.FloorExpiry[S]) error {
	if !c.durableContributionTombstones.active {
		return nil
	}
	for _, effect := range expired {
		if effect.Key.Kind == graphstore.ContributionTombstone &&
			effect.Floor.Expiration.Equal(c.durableContributionTombstones.oldest) {
			ctx := context.Background()
			err := c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
				if err := c.checkContributionTombstoneWitness(ctx, view); err != nil {
					return err
				}
				oldest, err := c.minimumContributionFloorOnCutLocked(ctx, view, nil)
				if err == nil {
					c.durableContributionTombstones.oldest = oldest
				}
				return err
			})
			if err != nil {
				return c.storage.fence(err)
			}
			break
		}
	}
	return nil
}

// The legacy materialized replay path temporarily owns its complete applied
// overlay. The normal signed row merger keeps its floor state in Tarp.
func (c *GraphCache[S, T]) materializeContributionTombstonesForReplayLocked(ctx context.Context) error {
	if !c.durableContributionTombstones.active {
		return nil
	}
	var materialized indexedCausalDeadlineHeap[EdgeContributionKey[S], hlc.Timestamp]
	if err := c.visitContributionTombstonesLocked(ctx, nil, func(key EdgeContributionKey[S], floor tombstoneEntry) error {
		materialized.upsert(key, floor.expiration, floor.ts)
		return nil
	}); err != nil {
		return err
	}
	if materialized.Len() != c.durableContributionTombstones.count {
		return c.storage.fence(fmt.Errorf("%w: Contribution replay census differs from the applied owner", graphstore.ErrInvalidRow))
	}
	c.edgeContributionTombstones = materialized
	c.durableContributionTombstones = durableContributionTombstones{}
	return nil
}
