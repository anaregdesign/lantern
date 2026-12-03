package graphcache

import (
	"context"
	"fmt"

	"github.com/anaregdesign/lantern/core/graphstore"
)

// An ordinary Add to an existing header can outlive the point Delete of
// that header's last committed Source. Keep its exact original observation
// until its own WAL acknowledges, even if its initial degree delta is zero.
type pendingExistingEdgeAppend struct {
	original pendingEdgeTopologyEdit
	retired  *edgeCausalPreimage
}

func (p pendingExistingEdgeAppend) rebasedTopology() pendingEdgeTopologyEdit {
	edit := p.original
	edit.before = *p.retired
	edit.after.barrier, edit.after.tombstone = p.retired.barrier, p.retired.tombstone
	return edit
}

func (r AppliedEdgeRemovals[S]) tracksExistingAppend(edit appliedEdgeCausalEdit) bool {
	return r.preservesFloors && r.floorOwner != nil && edit.settled && edit.applied &&
		edit.before.present && edit.after.present
}

func (r AppliedEdgeRemovals[S]) pendingTopologyEdit(edit appliedEdgeCausalEdit) pendingEdgeTopologyEdit {
	return pendingEdgeTopologyEdit{
		pendingEdgeFloorEdit: pendingEdgeFloorEdit{owner: r.floorOwner, edgeCausalOverlay: edit.edgeCausalOverlay},
		lineage:              r.lineage,
	}
}

func (c *GraphCache[S, T]) preparePendingEdgeAppendRetirementsLocked(
	view *graphstore.ReadView, retirements map[EdgeKey[S]]edgeCausalOverlay, rebases map[EdgeKey[S]]pendingExistingEdgeAppend,
) error {
	store := c.storage
	for key, retirement := range retirements {
		pending, found := store.pendingExistingEdgeAppends[key]
		if !found || pending.retired != nil || !pending.original.before.equal(retirement.before) {
			continue
		}
		if pending.original.lineage != view.Lineage() || !retirement.before.retireBucket().after.equal(retirement.after) {
			return fmt.Errorf("%w: selected C2 does not match the pending Add's original Edge", graphstore.ErrInvalidRow)
		}
		header, present := c.appliedEdgeBucketHeaderLocked(key)
		if !matchesEdgeTopology(pending.original.after, header, present) {
			continue
		}
		if err := store.rows.VerifyNoEdgeRows(context.Background(), view.Snapshot, view.Generation, graphstore.EdgeKey[S](key)); err != nil {
			return err
		}
		retired := retirement.after
		pending.retired = &retired
		rebases[key] = pending
	}
	return nil
}

func (c *GraphCache[S, T]) installPendingEdgeAppendRetirementsLocked(rebases map[EdgeKey[S]]pendingExistingEdgeAppend) {
	for key, pending := range rebases {
		c.storage.pendingExistingEdgeAppends[key] = pending
		c.storage.pendingEdgeTopology.retain(key, pending.rebasedTopology())
		bucket := c.edges.bucket(key.Tail, key.Head)
		if bucket != nil {
			bucket.mu.Lock()
			if reader, ok := bucket.reader.(*pendingStoredEdgeReader[S, T]); ok && reader.ordinaryEdit != nil {
				reader.ordinaryEdit.retiredBase = pending.retired
			}
			bucket.mu.Unlock()
		}
		// The applied header still owns the same LWW watermark and causal
		// identity. C2's selected barrier must survive the Add publication.
		if pending.original.before.barrier != pending.retired.barrier {
			c.setEdgeBarrierProjectionLocked(key, pending.retired.barrier)
		}
	}
}

// A raw reader can borrow the new rows before the point writer acknowledges
// them. That window can defer the read without certifying an Add rebase.
func (c *GraphCache[S, T]) hasUnacknowledgedAppendRetirementLocked(ctx context.Context, view *graphstore.ReadView, endpoint S) (bool, error) {
	store := c.storage
	for edge := range store.pendingContributionDeletes {
		if edge.Tail != endpoint && edge.Head != endpoint {
			continue
		}
		pending, tracked := store.pendingExistingEdgeAppends[edge]
		if !tracked || pending.retired != nil || pending.original.lineage != view.Lineage() {
			continue
		}
		key := graphstore.EdgeKey[S](edge)
		_, found, err := store.rows.GetEdge(view.Snapshot, view.Generation, key)
		if err != nil {
			return false, err
		}
		if !found {
			return true, store.rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key)
		}
	}
	return false, nil
}
