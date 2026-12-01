package graphcache

import (
	"fmt"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// ProtectedEdgeAdds merges one Edge frame without creating or extending
// endpoints. The sealed source proves unique Edge and Source identities
// and supplies the original wire order.
func (s *VertexGraphSnapshot[S, T]) ProtectedEdgeAdds(
	key EdgeKey[S], noEndpointCreation bool, sources func(func(SnapshotContribution) error) error,
) error {
	if s.failure != nil {
		return s.failure
	}
	if !s.seeded || s.finished || !noEndpointCreation || key.Tail == "" || key.Head == "" || sources == nil {
		return s.latch(fmt.Errorf("%w: unsupported seeded Edge Snapshot frame", graphstore.ErrInvalidRow))
	}
	if !s.edges {
		s.edges = true
		if err := s.batch.Flush(); err != nil {
			return s.latch(err)
		}
	}
	edge := graphstore.EdgeKey[S](key)
	err := s.target.Inspect(s.ctx, func(_, staged graphstore.GenerationRows) error {
		recovery := s.rows.Recovery(staged)
		header, present, err := recovery.GetEdge(edge)
		if err != nil {
			return err
		}
		floorKey := graphstore.FloorKey[S]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
		barrier, _, err := recovery.GetFloor(floorKey)
		if err != nil {
			return err
		}
		floorKey.Kind = graphstore.EdgeTombstone
		tombstone, _, err := recovery.GetFloor(floorKey)
		if err != nil {
			return err
		}
		state := causalState{watermark: header.HLC, hasWatermark: present, barrier: barrier.HLC,
			tombstone: tombstoneEntry{ts: tombstone.HLC, expiration: tombstone.Expiration}}
		floorKey.Kind = graphstore.ContributionTombstone
		var seen, accepted bool
		err = sources(func(source SnapshotContribution) error {
			seen = true
			if err := s.ctx.Err(); err != nil {
				return err
			}
			if source.ContribID.IsZero() || source.HLC == (hlc.Timestamp{}) || source.DerivedAggregate ||
				!cache.IsLiveAt(source.Expiration, s.now) {
				return fmt.Errorf("%w: unsupported seeded Edge Source", graphstore.ErrInvalidRow)
			}
			floorKey.ContribID = source.ContribID
			d4, _, err := recovery.GetFloor(floorKey)
			if err != nil {
				return err
			}
			id := graphstore.SourceID{ContribID: source.ContribID}
			_, found, err := recovery.GetSource(edge, id)
			if err != nil {
				return err
			}
			state.contribution = tombstoneEntry{ts: d4.HLC, expiration: d4.Expiration}
			state.sourcePresent = found
			if state.transition(addWrite, source.HLC, s.now) != appendSource {
				return nil
			}
			accepted = true
			row := graphstore.Source{HLC: source.HLC, Weight: source.Weight, Expiration: source.Expiration}
			s.batch.Check(s.rows.ReplaceSource(s.batch, s.batch.ID(), edge, id, nil, &row))
			return s.batch.Err()
		})
		if err != nil {
			return err
		}
		if !seen {
			return fmt.Errorf("%w: seeded Edge frame has no Sources", graphstore.ErrInvalidRow)
		}
		if accepted && !present {
			s.batch.Check(s.rows.PutEdge(s.batch, s.batch.ID(), edge, graphstore.Edge{}))
		}
		return s.batch.Err()
	})
	return s.latch(err)
}
