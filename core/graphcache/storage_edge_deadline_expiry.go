package graphcache

import (
	"context"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
)

type storedEdgeDeadlineExpiry[S comparable] struct {
	key            EdgeKey[S]
	physicalBefore edgeCausalPreimage
	causal         edgeCausalOverlay
	projection     *weight
	retiredAt      time.Time
	retired        bool
}

// The owning writer has already revalidated each exact deadline companion.
// Only its accepted entries and sparse C2 adjustments cross selection.
func (c *GraphCache[S, T]) planStoredEdgeDeadlineExpiryLocked(
	effects []graphstore.FloorExpiry[S], lookup settledEdgeHeaderLookup[S],
) ([]storedEdgeDeadlineExpiry[S], error) {
	certified := c.readsCertifiedServingEdgeFloorsLocked()
	omitsDeadlines := c.storage.omitsSettledEdgeTombstoneDeadlines
	var checked []storedEdgeDeadlineExpiry[S]
	var deadlineBytes, identityBytes uint64
	var identities int
	for _, effect := range effects {
		if effect.Key.Kind != graphstore.EdgeTombstone {
			continue
		}
		if !certified {
			if omitsDeadlines {
				return nil, graphstore.ErrGenerationChanged
			}
			continue
		}
		edit, err := c.planEdgeDeadlineExpiryLocked(effect, lookup)
		if err != nil {
			return nil, err
		}
		checked = append(checked, edit)
		if omitsDeadlines {
			deadlineBytes += edgeTombstoneEstimatedBytes(edit.key)
			if edit.causal.before.state().hasEdgeCausalIdentity() && !edit.causal.after.state().hasEdgeCausalIdentity() {
				identities++
				identityBytes += causalEdgeEstimatedBytes(edit.key)
			}
		}
	}
	if omitsDeadlines && len(checked) != 0 &&
		(uint64(len(checked)) > c.storage.edgeFloors.Load().census.Tombstones || deadlineBytes > c.edgeTombstoneDeadlineBytes ||
			identities > c.edgeCausalIdentityCount || identityBytes > c.edgeCausalUsageBytes) {
		return nil, fmt.Errorf("%w: expired Edge deadlines exceed their applied census", graphstore.ErrInvalidRow)
	}
	return checked, nil
}

func (c *GraphCache[S, T]) planEdgeDeadlineExpiryLocked(
	effect graphstore.FloorExpiry[S], lookup settledEdgeHeaderLookup[S],
) (storedEdgeDeadlineExpiry[S], error) {
	key := EdgeKey[S]{Tail: effect.Key.Tail, Head: effect.Key.Head}
	if c.storage.hasPendingEdgeFloor(key) || c.storage.pendingContributionDeletes[key] != 0 {
		return storedEdgeDeadlineExpiry[S]{}, errStoredEdgeAddNeedsOwner
	}
	bucket := c.edges.bucket(key.Tail, key.Head)
	applied := c.appliedEdgeHeaderLocked(key, bucket)
	before := edgeDeadlineExpiryPreimage(effect)
	edit := storedEdgeDeadlineExpiry[S]{key: key, physicalBefore: before, projection: bucket}
	if retirement, retained := c.storage.contributionEdgeRetirements[key]; retained {
		if applied.kind != appliedEdgeUnprojected || !retirement.before.equal(before) ||
			!retirement.after.tombstone.matchesFloor(effect.Floor) {
			return storedEdgeDeadlineExpiry[S]{}, fmt.Errorf("%w: reclaimed Edge deadline differs from its pending contribution retirement", graphstore.ErrInvalidRow)
		}
		before = retirement.after
		edit.retired, edit.retiredAt = true, retirement.appliedAt
	} else if applied.kind == appliedEdgeUnprojected && lookup != nil {
		header, present, err := lookup(key)
		if err != nil {
			return storedEdgeDeadlineExpiry[S]{}, err
		}
		if present != before.present || header != before.header {
			return storedEdgeDeadlineExpiry[S]{}, fmt.Errorf("%w: reclaimed Edge deadline differs from its settled Edge header", graphstore.ErrInvalidRow)
		}
	} else if !applied.agreesWithCommitted(before.header, before.present) {
		return storedEdgeDeadlineExpiry[S]{}, fmt.Errorf("%w: reclaimed Edge deadline differs from the applied topology", graphstore.ErrInvalidRow)
	}
	after := before
	after.tombstone = tombstoneEntry{}
	edit.causal = edgeCausalOverlay{before: before, after: after}
	return edit, nil
}

func edgeDeadlineExpiryPreimage[S comparable](effect graphstore.FloorExpiry[S]) edgeCausalPreimage {
	return edgeCausalPreimage{
		present: effect.RetainedEdgePresent, header: effect.RetainedEdge, barrier: effect.RetainedEdgeBarrier,
		tombstone: tombstoneEntry{ts: effect.Floor.HLC, expiration: effect.Floor.Expiration},
	}
}

func (c *GraphCache[S, T]) installOnlineExpiryFloorsLocked(
	effects []graphstore.FloorExpiry[S], checked []storedEdgeDeadlineExpiry[S],
) error {
	certified := c.readsCertifiedServingEdgeFloorsLocked()
	for _, floor := range effects {
		if floor.Key.Kind == graphstore.EdgeTombstone && certified {
			key := EdgeKey[S]{Tail: floor.Key.Tail, Head: floor.Key.Head}
			if len(checked) == 0 || checked[0].key != key || !checked[0].physicalBefore.equal(edgeDeadlineExpiryPreimage(floor)) {
				return fmt.Errorf("%w: selected Edge deadline lost its writer proof", graphstore.ErrInvalidRow)
			}
			if err := c.installStoredEdgeDeadlineExpiryLocked(checked[0]); err != nil {
				return err
			}
			checked = checked[1:]
		} else {
			c.installExpiryFloorLocked(floor, true)
		}
		if err := c.StorageError(); err != nil {
			return err
		}
	}
	if len(checked) != 0 {
		return fmt.Errorf("%w: selected expiry chunk left unused Edge deadline proofs", graphstore.ErrInvalidRow)
	}
	return nil
}

func (c *GraphCache[S, T]) installStoredEdgeDeadlineExpiryLocked(edit storedEdgeDeadlineExpiry[S]) error {
	key := edit.key
	if c.edges.bucket(key.Tail, key.Head) != edit.projection {
		return fmt.Errorf("%w: Edge projection changed after deadline proof", graphstore.ErrInvalidRow)
	}
	retirement, retained := c.storage.contributionEdgeRetirements[key]
	if edit.retired != retained || retained && (!retirement.before.equal(edit.physicalBefore) ||
		!retirement.after.equal(edit.causal.before) || !retirement.appliedAt.Equal(edit.retiredAt)) {
		return fmt.Errorf("%w: Contribution retirement changed after Edge deadline proof", graphstore.ErrInvalidRow)
	}
	c.applyEdgeCausalOverlayLocked(key, edit.causal)
	if retained {
		physical := edit.physicalBefore
		physical.tombstone = tombstoneEntry{}
		c.storage.installContributionEdgeRetirementLocked(key, physical, edit.causal.after, edit.retiredAt)
	}
	return nil
}

func (c *GraphCache[S, T]) acknowledgeOnlineEdgeDeadlineExpiry(
	previous, published graphstore.EdgeTombstoneWitness, checked []storedEdgeDeadlineExpiry[S],
) error {
	if len(checked) == 0 || !c.storage.omitsSettledEdgeTombstoneDeadlines {
		return c.StorageEdgeTombstonesPublished(previous, published)
	}
	expired := uint64(len(checked))
	return c.acknowledgeEdgeFloorCut(previous, published, func(view *graphstore.ReadView, before, after graphstore.EdgeFloorCensus) error {
		if before.Tombstones < expired || after.Tombstones != before.Tombstones-expired || after.Barriers != before.Barriers ||
			after.Tombstones != 0 && after.OldestDeadline.Before(before.OldestDeadline) {
			return fmt.Errorf("%w: selected Edge deadline expiry differs from its checked census", graphstore.ErrInvalidRow)
		}
		ctx := context.Background()
		for _, edit := range checked {
			selected, err := readStoredEdgeCausalPreimage(ctx, c.storage.rows, view, graphstore.EdgeKey[S](edit.key))
			if err != nil {
				return err
			}
			// An acknowledged C2 retirement may still have a physical
			// header. D4 expiry preserves that header and any D3.
			want := edit.physicalBefore
			want.tombstone = tombstoneEntry{}
			if !selected.equal(want) {
				return fmt.Errorf("%w: selected Edge deadline expiry differs from its checked physical rows", graphstore.ErrInvalidRow)
			}
		}
		return nil
	})
}
