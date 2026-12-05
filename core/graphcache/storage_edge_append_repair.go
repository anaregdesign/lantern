package graphcache

import (
	"context"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
)

// An ordinary Add to an existing header can outlive the point Delete of
// that header's last committed Source. Keep its exact original observation
// until its own WAL acknowledges, even if its initial degree delta is zero.
type pendingExistingEdgeAppend struct {
	original pendingEdgeTopologyEdit
	retired  *edgeCausalPreimage
	terminal *terminalAppendDelete
}

// The original append and the exact point writer share this custody object.
// Its cut is immutable. Only the C2 acknowledgment can release the append
// for a WAL-only publication.
type terminalAppendDelete struct {
	cut             edgeCausalOverlay
	acknowledged    bool
	retainedAt      time.Time
	retainedSources graphstore.ExpiredSourceDigest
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

func (c *GraphCache[S, T]) verifyTerminalAppendCutLocked(
	ctx context.Context, view *graphstore.ReadView, key EdgeKey[S], pending pendingExistingEdgeAppend,
) error {
	if pending.original.lineage != view.Lineage() {
		return graphstore.ErrGenerationChanged
	}
	if _, present := c.appliedEdgeBucketHeaderLocked(key); present {
		return fmt.Errorf("%w: terminal C2 still has an applied Edge", graphstore.ErrInvalidRow)
	}
	rows, physical := c.storage.rows, graphstore.EdgeKey[S](key)
	terminal := pending.terminal
	if !terminal.cut.after.present {
		return checkTerminalAppendAbsence(ctx, rows, view, physical, terminal.cut.after)
	}
	selected, err := readStoredEdgeCausalPreimage(ctx, rows, view, physical)
	if err != nil {
		return err
	}
	retirement, owned := c.storage.contributionEdgeRetirements[key]
	if !owned || !selected.equal(terminal.cut.after) || !retirement.before.equal(selected) ||
		!retirement.after.equal(selected.retireBucket().after) || !retirement.appliedAt.Equal(terminal.retainedAt) {
		return fmt.Errorf("%w: retained terminal C2 differs from its selected Edge or logical retirement", graphstore.ErrInvalidRow)
	}
	return verifyRetainedTerminalAppendSources(ctx, rows, view, physical, terminal, nil)
}

func verifyRetainedTerminalAppendSources[S comparable, T any](
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, edge graphstore.EdgeKey[S],
	terminal *terminalAppendDelete, targets map[graphstore.SourceID]appliedContributionSource,
) error {
	entry := graphstore.EdgeEntry[S]{Key: edge, Edge: terminal.cut.after.header}
	digest, retained, err := rows.RetainedExpiredEdgeSourceDigest(ctx, view, entry, terminal.retainedAt, excludeTerminalContributionTargets(targets))
	if err != nil {
		return err
	}
	if !retained || digest != terminal.retainedSources {
		return fmt.Errorf("%w: retained terminal C2 Sources changed", graphstore.ErrInvalidRow)
	}
	return nil
}

func checkTerminalAppendAbsence[S comparable, T any](
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key graphstore.EdgeKey[S], expected edgeCausalPreimage,
) error {
	selected, err := readStoredEdgeCausalPreimage(ctx, rows, view, key)
	if err != nil {
		return err
	}
	if expected.present || !selected.equal(expected) {
		return fmt.Errorf("%w: selected terminal C2 differs from the accepted Edge cut", graphstore.ErrInvalidRow)
	}
	return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key)
}

func (c *GraphCache[S, T]) verifyTerminalAppendDeletesLocked(
	view *graphstore.ReadView, owner *AppliedContributionDeletes[S, T],
) error {
	ctx := context.Background()
	for key, terminal := range owner.terminalAppends {
		pending := c.storage.pendingExistingEdgeAppends[key]
		if pending.terminal != terminal || terminal.acknowledged || c.storage.pendingContributionDeletes[key] != 1 {
			return fmt.Errorf("%w: terminal C2 does not own this pending Edge append", graphstore.ErrInvalidRow)
		}
		if err := c.verifyTerminalAppendCutLocked(ctx, view, key, pending); err != nil {
			return err
		}
		if !owner.applicationTime.Before(owner.expiration) {
			continue
		}
		for id := range owner.buckets[graphstore.EdgeKey[S](key)] {
			floor := contributionDeleteFloor(EdgeContributionKey[S]{Tail: key.Tail, Head: key.Head, ContribID: id.ContribID})
			selected, _, err := c.storage.rows.GetFloor(view.Snapshot, view.Generation, floor)
			if err != nil {
				return err
			}
			want, _ := (tombstoneEntry{ts: selected.HLC, expiration: selected.Expiration}).replace(owner.stamp, owner.expiration)
			if !want.matchesFloor(selected) {
				return fmt.Errorf("%w: selected terminal C2 lacks a contribution floor", graphstore.ErrInvalidRow)
			}
		}
	}
	return nil
}

func (c *GraphCache[S, T]) preparePendingEdgeAppendRetirementsLocked(
	view *graphstore.ReadView, retirements map[EdgeKey[S]]edgeCausalOverlay, rebases map[EdgeKey[S]]pendingExistingEdgeAppend,
) error {
	store := c.storage
	for key, retirement := range retirements {
		pending, found := store.pendingExistingEdgeAppends[key]
		if !found || pending.retired != nil || pending.terminal != nil || !pending.original.before.equal(retirement.before) {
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
