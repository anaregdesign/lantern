package graphcache

import (
	"bytes"
	"context"
	"fmt"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

type seededEdgeCut struct {
	header  graphstore.Edge
	present bool
	state   causalState
}

func readSeededEdgeCut[S comparable, T any](ctx context.Context, recovery graphstore.RecoveryRows[S, T], edge graphstore.EdgeKey[S]) (seededEdgeCut, error) {
	header, present, err := recovery.GetEdge(edge)
	if err != nil {
		return seededEdgeCut{}, err
	}
	floors, err := recovery.EdgeCausalFloors(ctx, edge)
	if err != nil {
		return seededEdgeCut{}, err
	}
	return seededEdgeCut{
		header: header, present: present,
		state: causalState{watermark: header.HLC, hasWatermark: present, barrier: floors.Barrier,
			tombstone: tombstoneEntry{ts: floors.Tombstone.HLC, expiration: floors.Tombstone.Expiration}},
	}, nil
}

func (s *VertexGraphSnapshot[S, T]) retireEdgeSources(
	recovery graphstore.RecoveryRows[S, T], edge graphstore.EdgeKey[S], header graphstore.Edge, cutoff hlc.Timestamp,
) (retained bool, err error) {
	for row, err := range recovery.Sources(s.ctx, edge) {
		if err != nil {
			return false, err
		}
		if row.ID.Ordinal > header.LastOrdinal {
			return false, graphstore.ErrInvalidRow
		}
		if keepsStoredResetSource(row.ID, row.Source, cutoff, s.now) {
			retained = true
			continue
		}
		s.batch.Check(s.rows.ReplaceSource(s.batch, s.batch.ID(), edge, row.ID, &row.Source, nil))
		if err := s.batch.Err(); err != nil {
			return false, err
		}
	}
	return retained, s.ctx.Err()
}

func (s *VertexGraphSnapshot[S, T]) keepEdgeSuffix(
	recovery graphstore.RecoveryRows[S, T], edge graphstore.EdgeKey[S], cut seededEdgeCut, cutoff, watermark hlc.Timestamp,
) error {
	if !cut.present {
		return s.batch.Err()
	}
	retained, err := s.retireEdgeSources(recovery, edge, cut.header, cutoff)
	if err != nil {
		return err
	}
	gen := s.batch.ID()
	if retained {
		cut.header.HLC = watermark
		s.batch.Check(s.rows.UpdateEdge(s.batch, gen, edge, cut.header))
	} else {
		s.batch.Check(s.rows.DeleteEdge(s.batch, gen, edge))
	}
	return s.batch.Err()
}

// EdgeCausalBarrier merges an ordered permanent Edge floor before live rows.
func (s *VertexGraphSnapshot[S, T]) EdgeCausalBarrier(barrier SnapshotEdgeCausalBarrier[S]) error {
	if s.failure != nil {
		return s.failure
	}
	last := s.lastEdgeBarrier
	if !s.seeded || s.finished || s.edges || s.lastTombstone != "" || s.lastEdgeD4 != (EdgeKey[S]{}) ||
		!s.lastSourceD4.ContribID.IsZero() || s.lastVertex != "" ||
		barrier.Tail == "" || barrier.Head == "" || barrier.HLC == (hlc.Timestamp{}) ||
		!s.wireOrder && (barrier.Tail < last.Tail || barrier.Tail == last.Tail && barrier.Head <= last.Head) {
		return s.latch(fmt.Errorf("%w: unordered seeded Edge Snapshot barrier", graphstore.ErrInvalidRow))
	}
	if err := s.flushWirePreimage(); err != nil {
		return s.latch(err)
	}
	edge := graphstore.EdgeKey[S]{Tail: barrier.Tail, Head: barrier.Head}
	s.lastEdgeBarrier = edge
	err := s.target.Inspect(s.ctx, func(_, staged graphstore.GenerationRows) error {
		recovery := s.rows.Recovery(staged)
		cut, err := readSeededEdgeCut(s.ctx, recovery, edge)
		if err != nil || cut.state.transition(barrierWrite, barrier.HLC, s.now) != installBarrier {
			return err
		}
		gen := s.batch.ID()
		key := graphstore.FloorKey[S]{Kind: graphstore.EdgeBarrier, Tail: edge.Tail, Head: edge.Head}
		s.batch.Check(s.rows.PutFloor(s.batch, gen, key, graphstore.Floor{HLC: barrier.HLC}))
		if cut.state.tombstone.ts != (hlc.Timestamp{}) {
			key.Kind = graphstore.EdgeTombstone
			s.batch.Check(s.rows.DeleteFloor(s.batch, gen, key))
		}
		return s.keepEdgeSuffix(recovery, edge, cut, barrier.HLC, barrier.HLC)
	})
	return s.latch(err)
}

// EdgeTombstone replays an ordered Delete with its original retention deadline.
func (s *VertexGraphSnapshot[S, T]) EdgeTombstone(marker SnapshotEdgeTombstone[S]) error {
	if s.failure != nil {
		return s.failure
	}
	last := s.lastEdgeD4
	if !s.seeded || s.finished || s.edges || s.lastVertex != "" || !s.lastSourceD4.ContribID.IsZero() || marker.Tail == "" || marker.Head == "" ||
		!s.wireOrder && (marker.Tail < last.Tail || marker.Tail == last.Tail && marker.Head <= last.Head) ||
		marker.HLC == (hlc.Timestamp{}) || marker.Expiration.IsZero() {
		return s.latch(fmt.Errorf("%w: unordered seeded Edge Snapshot tombstone", graphstore.ErrInvalidRow))
	}
	if last == (EdgeKey[S]{}) && s.lastEdgeBarrier != (EdgeKey[S]{}) {
		if err := s.batch.Flush(); err != nil {
			return s.latch(err)
		}
	}
	edge := graphstore.EdgeKey[S]{Tail: marker.Tail, Head: marker.Head}
	s.lastEdgeD4 = EdgeKey[S](edge)
	if !s.now.Before(marker.Expiration) {
		return s.retireD4(graphstore.FloorKey[S]{Kind: graphstore.EdgeTombstone, Tail: edge.Tail, Head: edge.Head}, marker.HLC)
	}
	if err := s.flushWirePreimage(); err != nil {
		return s.latch(err)
	}
	err := s.target.Inspect(s.ctx, func(_, staged graphstore.GenerationRows) error {
		recovery := s.rows.Recovery(staged)
		cut, err := readSeededEdgeCut(s.ctx, recovery, edge)
		if err != nil || cut.state.transition(deleteWrite, marker.HLC, s.now) != installDelete {
			return err
		}
		gen := s.batch.ID()
		key := graphstore.FloorKey[S]{Tail: edge.Tail, Head: edge.Head}
		if next, changed := cut.state.tombstone.replace(marker.HLC, marker.Expiration); changed {
			key.Kind = graphstore.EdgeTombstone
			s.batch.Check(storeFloor(s.rows, s.batch, gen, key, next))
		}
		if cut.state.barrier != (hlc.Timestamp{}) {
			key.Kind = graphstore.EdgeBarrier
			s.batch.Check(s.rows.DeleteFloor(s.batch, gen, key))
		}
		return s.keepEdgeSuffix(recovery, edge, cut, marker.HLC, hlc.Timestamp{})
	})
	return s.latch(err)
}

type snapshotContributionGroup struct {
	cut       seededEdgeCut
	remaining uint64
	started   bool
}

// EdgeContributionTombstone replays ordered exact-identity Deletes. Their
// causal decisions depend only on that identity, so a contiguous Edge group
// can settle its header after all Source removals.
func (s *VertexGraphSnapshot[S, T]) EdgeContributionTombstone(marker SnapshotEdgeContributionTombstone[S]) error {
	if s.failure != nil {
		return s.failure
	}
	last := s.lastSourceD4
	if !s.seeded || s.finished || s.edges || s.lastVertex != "" ||
		marker.Tail == "" || marker.Head == "" || marker.ContribID.IsZero() || marker.HLC == (hlc.Timestamp{}) || marker.Expiration.IsZero() ||
		!s.wireOrder && (marker.Tail < last.Tail || marker.Tail == last.Tail && (marker.Head < last.Head ||
			marker.Head == last.Head && bytes.Compare(marker.ContribID[:], last.ContribID[:]) <= 0)) {
		return s.latch(fmt.Errorf("%w: unordered seeded Snapshot contribution tombstone", graphstore.ErrInvalidRow))
	}
	if last.ContribID.IsZero() && (s.lastEdgeBarrier != (EdgeKey[S]{}) || s.lastEdgeD4 != (EdgeKey[S]{})) {
		if err := s.batch.Flush(); err != nil {
			return s.latch(err)
		}
	}
	if marker.Tail != last.Tail || marker.Head != last.Head {
		if err := s.finishContributionDeleteGroup(); err != nil {
			return s.latch(err)
		}
		if err := s.flushWirePreimage(); err != nil {
			return s.latch(err)
		}
	}
	s.lastSourceD4 = marker.EdgeContributionKey
	if !s.now.Before(marker.Expiration) {
		return s.retireD4(graphstore.FloorKey[S]{
			Kind: graphstore.ContributionTombstone, Tail: marker.Tail, Head: marker.Head, ContribID: marker.ContribID,
		}, marker.HLC)
	}
	err := s.target.Inspect(s.ctx, func(_, staged graphstore.GenerationRows) error {
		recovery := s.rows.Recovery(staged)
		edge := graphstore.EdgeKey[S]{Tail: marker.Tail, Head: marker.Head}
		key := graphstore.FloorKey[S]{Kind: graphstore.ContributionTombstone, Tail: edge.Tail, Head: edge.Head, ContribID: marker.ContribID}
		floor, _, err := recovery.GetFloor(key)
		if err != nil {
			return err
		}
		old := tombstoneEntry{ts: floor.HLC, expiration: floor.Expiration}
		state := causalState{contribution: old}
		if state.transition(contributionDeleteWrite, marker.HLC, s.now) != removeSource {
			return nil
		}
		if !s.contributionGroup.started {
			if err := s.beginContributionDeleteGroup(recovery, edge); err != nil {
				return err
			}
		}
		gen := s.batch.ID()
		if s.contributionGroup.remaining != 0 {
			id := graphstore.SourceID{ContribID: marker.ContribID}
			row, found, err := recovery.GetSource(edge, id)
			if err != nil {
				return err
			}
			if found {
				s.batch.Check(s.rows.ReplaceSource(s.batch, gen, edge, id, &row, nil))
				s.contributionGroup.remaining--
			}
		}
		if next, changed := old.replace(marker.HLC, marker.Expiration); changed {
			s.batch.Check(storeFloor(s.rows, s.batch, gen, key, next))
		}
		return s.batch.Err()
	})
	return s.latch(err)
}

func (s *VertexGraphSnapshot[S, T]) beginContributionDeleteGroup(recovery graphstore.RecoveryRows[S, T], edge graphstore.EdgeKey[S]) error {
	cut, err := readSeededEdgeCut(s.ctx, recovery, edge)
	if err != nil {
		return err
	}
	group := snapshotContributionGroup{cut: cut, started: true}
	if cut.present {
		for row, err := range recovery.Sources(s.ctx, edge) {
			if err != nil {
				return err
			}
			if row.ID.Ordinal > cut.header.LastOrdinal {
				return graphstore.ErrInvalidRow
			}
			group.remaining++
		}
	}
	s.contributionGroup = group
	return s.ctx.Err()
}

func (s *VertexGraphSnapshot[S, T]) finishContributionDeleteGroup() error {
	group := s.contributionGroup
	s.contributionGroup = snapshotContributionGroup{}
	if !group.cut.present || group.remaining != 0 {
		return nil
	}
	gen := s.batch.ID()
	edge := graphstore.EdgeKey[S]{Tail: s.lastSourceD4.Tail, Head: s.lastSourceD4.Head}
	s.batch.Check(s.rows.DeleteEdge(s.batch, gen, edge))
	if group.cut.state.barrier.Less(group.cut.header.HLC) {
		key := graphstore.FloorKey[S]{Kind: graphstore.EdgeBarrier, Tail: edge.Tail, Head: edge.Head}
		s.batch.Check(s.rows.PutFloor(s.batch, gen, key, graphstore.Floor{HLC: group.cut.header.HLC}))
	}
	return s.batch.Err()
}

// Edge merges a frame of Sources in wire order. An ordinary live accepted
// effect may create missing endpoints before later frames inspect them.
// The sealed stream proves unique identities and Add HLCs above any Reset.
func (s *VertexGraphSnapshot[S, T]) Edge(
	key EdgeKey[S], noEndpointCreation bool, sources func(func(SnapshotContribution) error) error,
) error {
	if s.failure != nil {
		return s.failure
	}
	if !s.seeded || s.finished || key.Tail == "" || key.Head == "" || sources == nil || s.wireOrder && !noEndpointCreation {
		return s.latch(fmt.Errorf("%w: unsupported seeded Edge Snapshot frame", graphstore.ErrInvalidRow))
	}
	if !s.edges {
		if err := s.finishContributionDeleteGroup(); err != nil {
			return s.latch(err)
		}
		s.edges = true
		if err := s.batch.Flush(); err != nil {
			return s.latch(err)
		}
	}
	if !noEndpointCreation {
		if err := s.endpoints.prepare(key); err != nil {
			return s.latch(err)
		}
	}
	edge := graphstore.EdgeKey[S](key)
	err := s.target.Inspect(s.ctx, func(_, staged graphstore.GenerationRows) error {
		recovery := s.rows.Recovery(staged)
		cut, err := readSeededEdgeCut(s.ctx, recovery, edge)
		if err != nil {
			return err
		}
		gen := s.batch.ID()
		floorKey := graphstore.FloorKey[S]{Kind: graphstore.ContributionTombstone, Tail: key.Tail, Head: key.Head}
		original := cut
		var seen, acceptedLive, seenReset, resetApplied bool
		var earliestAdd, resetStamp hlc.Timestamp
		err = sources(func(source SnapshotContribution) error {
			seen = true
			if err := s.ctx.Err(); err != nil {
				return err
			}
			if source.DerivedAggregate && !validSnapshotAggregate(source) {
				return fmt.Errorf("%w: invalid seeded Edge derived aggregate", graphstore.ErrInvalidRow)
			}
			row := graphstore.Source{
				HLC: source.HLC, Weight: source.Weight, Expiration: source.Expiration, DerivedAggregate: source.DerivedAggregate,
			}
			id := graphstore.SourceID{ContribID: source.ContribID}
			live := cache.IsLiveAt(source.Expiration, s.now)
			if id.IsReset() {
				if seenReset || earliestAdd != (hlc.Timestamp{}) && !source.HLC.Less(earliestAdd) {
					return fmt.Errorf("%w: invalid seeded Edge reset order", graphstore.ErrInvalidRow)
				}
				seenReset, resetStamp = true, source.HLC
				effect := cut.state.transition(putWriteAt(row.Expiration, false, s.now), row.HLC, s.now)
				if effect == supersededWrite {
					return nil
				}
				var retained bool
				if original.present {
					// Retire only the preframe rows. Every earlier accepted
					// Add is strictly newer than this reset and survives.
					var err error
					retained, err = s.retireEdgeSources(recovery, edge, original.header, row.HLC)
					if err != nil {
						return err
					}
				}
				barrierKey := graphstore.FloorKey[S]{Kind: graphstore.EdgeBarrier, Tail: edge.Tail, Head: edge.Head}
				var barrier hlc.Timestamp
				if effect == installBarrier {
					barrier = row.HLC
					if barrier != (hlc.Timestamp{}) {
						s.batch.Check(s.rows.PutFloor(s.batch, gen, barrierKey, graphstore.Floor{HLC: barrier}))
					}
				} else if cut.state.barrier != (hlc.Timestamp{}) {
					s.batch.Check(s.rows.DeleteFloor(s.batch, gen, barrierKey))
				}
				if cut.state.tombstone.ts != (hlc.Timestamp{}) {
					key := graphstore.FloorKey[S]{Kind: graphstore.EdgeTombstone, Tail: edge.Tail, Head: edge.Head}
					s.batch.Check(s.rows.DeleteFloor(s.batch, gen, key))
				}
				cut.present = live || retained || acceptedLive
				if cut.present {
					cut.header.HLC = row.HLC
				} else {
					cut.header = graphstore.Edge{}
				}
				cut.state = causalState{watermark: cut.header.HLC, hasWatermark: cut.present, barrier: barrier}
				resetApplied = true
			} else {
				if source.HLC == (hlc.Timestamp{}) || seenReset && !resetStamp.Less(source.HLC) {
					return fmt.Errorf("%w: invalid seeded Edge Add HLC", graphstore.ErrInvalidRow)
				}
				if !seenReset && (earliestAdd == (hlc.Timestamp{}) || source.HLC.Less(earliestAdd)) {
					earliestAdd = source.HLC
				}
				floorKey.ContribID = source.ContribID
				d4, _, err := recovery.GetFloor(floorKey)
				if err != nil {
					return err
				}
				before, found, err := recovery.GetSource(edge, id)
				if err != nil {
					return err
				}
				cut.state.contribution = tombstoneEntry{ts: d4.HLC, expiration: d4.Expiration}
				cut.state.sourcePresent = found && (!resetApplied || keepsStoredResetSource(id, before, resetStamp, s.now))
				if cut.state.transition(addWrite, source.HLC, s.now) != appendSource {
					return nil
				}
				// Replay can create a physical bucket even when this Add is
				// already elapsed. Only live Sources can supply endpoint TTL.
				cut.present = true
			}
			if !live {
				return s.batch.Err()
			}
			if !acceptedLive && !noEndpointCreation {
				if err := s.endpoints.ensure(recovery, key, row.Expiration); err != nil {
					return err
				}
			}
			acceptedLive = true
			s.batch.Check(s.rows.ReplaceSource(s.batch, gen, edge, id, nil, &row))
			if s.batch.Err() == nil {
				if id.IsReset() {
					// A wire barrier may already have retired this bucket in
					// the hidden generation. The reset proof checks the original
					// bucket against the reserved active cut instead.
					s.recordProtectedReset(edge, row, noEndpointCreation)
				}
				s.recordAddedSource(edge, graphstore.SourceEntry{ID: id, Source: row}, noEndpointCreation, original.present)
			}
			return s.batch.Err()
		})
		if err != nil {
			return err
		}
		if !seen {
			return fmt.Errorf("%w: seeded Edge frame has no Sources", graphstore.ErrInvalidRow)
		}
		switch {
		case cut.present && !original.present:
			s.batch.Check(s.rows.PutEdge(s.batch, gen, edge, cut.header))
		case cut.present && cut.header != original.header:
			s.batch.Check(s.rows.UpdateEdge(s.batch, gen, edge, cut.header))
		case !cut.present && original.present:
			s.batch.Check(s.rows.DeleteEdge(s.batch, gen, edge))
		}
		return s.batch.Err()
	})
	return s.latch(err)
}
