package graphcache

import (
	"context"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// A nonzero-sized token is unique for the lifetime of one applied WAL effect.
type edgeFloorPublication struct{ _ byte }

type pendingEdgeFloorEdit struct {
	owner *edgeFloorPublication
	edgeCausalOverlay
}

func (p pendingEdgeFloorEdit) matches(owner *edgeFloorPublication, edit edgeCausalOverlay) bool {
	return p.owner == owner && p.before.equal(edit.before) && p.after.equal(edit.after)
}

func (s *storageResidency[S, T]) hasPendingEdgeFloor(key EdgeKey[S]) bool {
	return s.pendingEdgeFloors[key].owner != nil
}

func (s *storageResidency[S, T]) retainEdgeFloorEditLocked(key EdgeKey[S], owner *edgeFloorPublication, change edgeCausalOverlay, selected bool) {
	old := s.pendingEdgeFloors[key]
	if old.owner != nil && old.owner != owner {
		panic("graphcache: accepted Edge floor overlaps a pending WAL owner")
	}
	if change.before.sameFloors(change.after) {
		if old.owner != nil {
			s.releaseEdgeFloorEditLocked(key, false)
		}
		return
	}
	if s.pendingEdgeFloors == nil {
		s.pendingEdgeFloors = make(map[EdgeKey[S]]pendingEdgeFloorEdit)
	}
	s.pendingEdgeFloors[key] = pendingEdgeFloorEdit{owner: owner, edgeCausalOverlay: change}
	if !selected {
		s.trackPendingEdgeDeadline(key, change, false)
	}
}

func (s *storageResidency[S, T]) releaseEdgeFloorEditLocked(key EdgeKey[S], committed bool) {
	delete(s.pendingEdgeFloors, key)
	if len(s.pendingEdgeFloors) == 0 {
		s.pendingEdgeFloors = nil
	}
	s.trackPendingEdgeDeadline(key, edgeCausalOverlay{}, committed)
}

func (s *storageResidency[S, T]) trackPendingEdgeDeadline(key EdgeKey[S], edit edgeCausalOverlay, committed bool) {
	s.edgeDeadlineMu.Lock()
	defer s.edgeDeadlineMu.Unlock()
	if edit.before.tombstone.expiration.Equal(edit.after.tombstone.expiration) {
		if _, exists := s.pendingEdgeDeadlines[key]; !exists {
			return
		}
		delete(s.pendingEdgeDeadlines, key)
		if len(s.pendingEdgeDeadlines) == 0 {
			s.pendingEdgeDeadlines = nil
		}
		// Acknowledgement has already sampled the new cut. Removing this
		// mask leaves the same applied deadline as its selected postimage.
		if committed {
			return
		}
	} else {
		if s.pendingEdgeDeadlines == nil {
			s.pendingEdgeDeadlines = make(map[EdgeKey[S]]edgeCausalOverlay)
		}
		s.pendingEdgeDeadlines[key] = edit
	}
	cut := s.edgeFloors.Load()
	if cut == nil {
		_ = s.fence(graphstore.ErrGenerationChanged)
		return
	}
	oldest, err := s.edgeMinimumOnCutLocked(context.Background(), nil, cut.census)
	if err != nil {
		_ = s.fence(err)
		return
	}
	s.edgeFloors.Store(&appliedEdgeFloorCut{witness: cut.witness, census: cut.census, oldest: oldest})
}

// Use the scalar committed minimum unless an accepted edit masks it. A
// replacement then visits at most one ordered row per mask plus one survivor.
func (s *storageResidency[S, T]) edgeMinimumOnCutLocked(ctx context.Context, view *graphstore.ReadView, census graphstore.EdgeFloorCensus) (time.Time, error) {
	var pending time.Time
	masked := false
	for _, edit := range s.pendingEdgeDeadlines {
		before, after := edit.before.tombstone.expiration, edit.after.tombstone.expiration
		masked = masked || !before.IsZero() && before.Equal(census.OldestDeadline) &&
			(after.IsZero() || after.After(before))
		pending = earlierContributionDeadline(pending, after)
	}
	if !masked || !pending.IsZero() && !pending.After(census.OldestDeadline) {
		return earlierContributionDeadline(pending, census.OldestDeadline), nil
	}
	excluded := make(map[graphstore.EdgeKey[S]]struct{}, len(s.pendingEdgeDeadlines))
	for key := range s.pendingEdgeDeadlines {
		excluded[graphstore.EdgeKey[S](key)] = struct{}{}
	}
	lookup := func(cut *graphstore.ReadView) error {
		oldest, certified, err := s.rows.OldestEdgeTombstoneDeadlineExcluding(ctx, cut.Rows(), excluded)
		if err != nil {
			return err
		}
		if !certified {
			return graphstore.ErrInvalidRow
		}
		pending = earlierContributionDeadline(pending, oldest)
		return nil
	}
	if view != nil {
		err := lookup(view)
		return pending, err
	}
	err := s.db.WithReadView(func(cut *graphstore.ReadView) error {
		if err := s.checkAppliedEdgeTombstoneCut(ctx, cut); err != nil {
			return err
		}
		return lookup(cut)
	})
	return pending, err
}

// StorageEdgeWritePublished acknowledges only this graph-first WAL effect.
// Staged writers have no graph-first token and already own their graph lock.
func (c *GraphCache[S, T]) StorageEdgeWritePublished(previous, published graphstore.EdgeTombstoneWitness, keys StorageKeys[S]) error {
	owner := keys.EdgeRemovals
	if owner.floorOwner == nil || owner.causal == nil {
		return c.StorageEdgeTombstonesPublished(previous, published)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.storage == nil {
		return graphstore.ErrGenerationChanged
	}
	changed := make(map[EdgeKey[S]]pendingEdgeFloorEdit)
	topology := make(map[EdgeKey[S]]pendingEdgeTopologyEdit)
	var terminal map[EdgeKey[S]]pendingExistingEdgeAppend
	var existingAppends []EdgeKey[S]
	bucketsToSettle := 0
	accepted := make(map[EdgeKey[S]]struct{}, len(keys.Edges))
	for _, key := range keys.Edges {
		accepted[key] = struct{}{}
	}
	for key, edit := range owner.causal {
		if !edit.settled || !edit.applied {
			continue
		}
		floorChanged := !edit.before.sameFloors(edit.after)
		topologyChanged := c.recordsPendingEdgeTopologyLocked() && edit.changesTopology()
		trackedAppend := c.recordsPendingEdgeTopologyLocked() && owner.tracksExistingAppend(edit)
		if !floorChanged && !topologyChanged && !trackedAppend && !edit.settleProjection {
			continue
		}
		if _, selected := accepted[key]; !selected {
			return c.storage.fence(fmt.Errorf("%w: pending Edge edit is absent from its writer scope", graphstore.ErrInvalidRow))
		}
		pending := pendingEdgeFloorEdit{owner: owner.floorOwner, edgeCausalOverlay: edit.edgeCausalOverlay}
		if floorChanged {
			changed[key] = pending
		}
		if topologyChanged {
			topology[key] = owner.pendingTopologyEdit(edit)
		}
		if trackedAppend {
			existing := c.storage.pendingExistingEdgeAppends[key]
			if !existing.original.matchesTopology(owner.pendingTopologyEdit(edit)) {
				return c.storage.fence(fmt.Errorf("%w: published Add differs from the pending Edge append owner", graphstore.ErrInvalidRow))
			}
			existingAppends = append(existingAppends, key)
			if existing.terminal != nil {
				if terminal == nil {
					terminal = make(map[EdgeKey[S]]pendingExistingEdgeAppend)
				}
				terminal[key] = existing
				continue
			}
			if existing.retired != nil {
				topology[key] = existing.rebasedTopology()
			}
		}
		if edit.settleProjection && edit.after.present {
			bucketsToSettle++
		}
	}
	if err := c.acknowledgePendingEdgeEditsLocked(previous, published, changed, topology, terminal); err != nil {
		return err
	}
	for _, key := range existingAppends {
		delete(c.storage.pendingExistingEdgeAppends, key)
	}
	if len(c.storage.pendingExistingEdgeAppends) == 0 {
		c.storage.pendingExistingEdgeAppends = nil
	}
	return c.settlePublishedEdgeWritesLocked(owner, terminal, bucketsToSettle)
}

func (c *GraphCache[S, T]) acknowledgePendingEdgeEditsLocked(previous, published graphstore.EdgeTombstoneWitness,
	changed map[EdgeKey[S]]pendingEdgeFloorEdit, topology map[EdgeKey[S]]pendingEdgeTopologyEdit, terminal map[EdgeKey[S]]pendingExistingEdgeAppend,
) error {
	if len(changed) == 0 && len(topology) == 0 && len(terminal) == 0 {
		return c.StorageEdgeTombstonesPublished(previous, published)
	}
	edits := make(map[EdgeKey[S]]edgeCausalOverlay, len(changed))
	for key, edit := range changed {
		if !c.storage.pendingEdgeFloors[key].matches(edit.owner, edit.edgeCausalOverlay) {
			return c.storage.fence(fmt.Errorf("%w: published Edge effect differs from the pending floor owner", graphstore.ErrInvalidRow))
		}
		edits[key] = edit.edgeCausalOverlay
	}
	for key, edit := range topology {
		if !c.storage.pendingEdgeTopology.edits[key].matchesTopology(edit) {
			return c.storage.fence(fmt.Errorf("%w: published Edge effect differs from the pending topology owner", graphstore.ErrInvalidRow))
		}
	}
	if !previous.Certified() || !published.Certified() || len(edits) != 0 && previous == published {
		return c.storage.fence(fmt.Errorf("%w: Edge edits disagree with their writer witness", graphstore.ErrInvalidRow))
	}
	err := c.acknowledgeEdgeFloorCut(previous, published, func(view *graphstore.ReadView, before, after graphstore.EdgeFloorCensus) error {
		if len(edits) != 0 {
			if err := c.verifyPublishedEdgeFloorEdits(view, edits, before, after); err != nil {
				return err
			}
		}
		for key, pending := range terminal {
			if !pending.terminal.acknowledged || c.storage.pendingContributionDeletes[key] != 0 {
				return fmt.Errorf("%w: published Add precedes its terminal C2", graphstore.ErrInvalidRow)
			}
			if err := c.verifyTerminalAppendCutLocked(context.Background(), view, key, pending); err != nil {
				return err
			}
		}
		return c.verifyPublishedEdgeTopologyLocked(view, topology)
	})
	if err != nil {
		return err
	}
	for key := range changed {
		c.storage.releaseEdgeFloorEditLocked(key, true)
	}
	for key := range topology {
		c.storage.pendingEdgeTopology.release(key)
	}
	return nil
}

func (c *GraphCache[S, T]) verifyPublishedEdgeFloorEdits(
	view *graphstore.ReadView, edits map[EdgeKey[S]]edgeCausalOverlay, before, after graphstore.EdgeFloorCensus,
) error {
	var barriers, tombstones int
	ctx := context.Background()
	for key, edit := range edits {
		current, err := readStoredEdgeCausalPreimage(ctx, c.storage.rows, view, graphstore.EdgeKey[S](key))
		if err != nil {
			return err
		}
		if !current.equal(edit.after) {
			return fmt.Errorf("%w: selected Edge floors differ from the accepted WAL effect", graphstore.ErrInvalidRow)
		}
		barriers += floorCountChange(edit.before.barrier, edit.after.barrier)
		tombstones += floorCountChange(edit.before.tombstone.ts, edit.after.tombstone.ts)
	}
	if !matchesFloorCountChange(before.Barriers, after.Barriers, barriers) ||
		!matchesFloorCountChange(before.Tombstones, after.Tombstones, tombstones) {
		return fmt.Errorf("%w: Edge census did not advance by its accepted WAL effects", graphstore.ErrInvalidRow)
	}
	return nil
}

func floorCountChange(before, after hlc.Timestamp) int {
	if before == (hlc.Timestamp{}) && after != (hlc.Timestamp{}) {
		return 1
	}
	if before != (hlc.Timestamp{}) && after == (hlc.Timestamp{}) {
		return -1
	}
	return 0
}

func matchesFloorCountChange(before, after uint64, change int) bool {
	if change < 0 {
		return before >= after && before-after == uint64(-change)
	}
	return after >= before && after-before == uint64(change)
}
