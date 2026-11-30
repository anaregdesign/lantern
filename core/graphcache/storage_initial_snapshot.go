package graphcache

import (
	"context"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// InitialGraphSnapshot writes the normalized live GraphOnly replay into a
// hidden generation. The caller supplies ordered Vertex and Edge barriers and
// verified live rows with unique Vertex, Edge and Source identities, then
// rechecks the original authority and active revision before publication.
type InitialGraphSnapshot[S ~string, T any] struct {
	ctx    context.Context
	rows   *graphstore.Rows[S, T]
	target *graphstore.Generation
	batch  *graphstore.GenerationBatch
	now    time.Time

	lastVertexBarrier S
	lastEdgeBarrier   EdgeKey[S]
	lastVertex        S
	edges             bool
	finished          bool
	failure           error
	endpoints         map[S]struct{}
	endpointBytes     int
}

// BeginInitialGraphSnapshot checks both cuts before creating a writer. When
// eligible is false the caller may continue with normal merge replay.
// Neither cut has been changed. Finish never selects the hidden generation.
func BeginInitialGraphSnapshot[S ~string, T any](ctx context.Context, rows *graphstore.Rows[S, T], target *graphstore.Generation, now time.Time) (stage *InitialGraphSnapshot[S, T], eligible bool, err error) {
	if rows == nil || target == nil || now.IsZero() {
		return nil, false, fmt.Errorf("%w: missing initial graph snapshot inputs", graphstore.ErrInvalidRow)
	}
	err = target.Inspect(ctx, func(active, staged graphstore.GenerationRows) error {
		empty, err := active.EmptyGraph(ctx)
		if err != nil || !empty {
			return err
		}
		eligible, err = staged.EmptyGraph(ctx)
		return err
	})
	if err != nil || !eligible {
		return nil, false, err
	}
	return &InitialGraphSnapshot[S, T]{
		ctx: ctx, rows: rows, target: target, batch: target.NewBatch(ctx, 512, 4<<20),
		now: now, endpoints: make(map[S]struct{}),
	}, true, nil
}

func (s *InitialGraphSnapshot[S, T]) check() error {
	if s.finished {
		return graphstore.ErrGenerationClosed
	}
	if s.failure != nil {
		return s.failure
	}
	return s.ctx.Err()
}

func (s *InitialGraphSnapshot[S, T]) latch(err error) error {
	if err != nil && s.failure == nil {
		s.failure = err
	}
	return err
}

// VertexCausalBarrier stages a unique retained floor before Edge barriers
// and live rows.
func (s *InitialGraphSnapshot[S, T]) VertexCausalBarrier(barrier SnapshotVertexCausalBarrier[S]) error {
	if err := s.check(); err != nil {
		return err
	}
	if s.lastEdgeBarrier != (EdgeKey[S]{}) || s.lastVertex != "" || s.edges || barrier.Key <= s.lastVertexBarrier {
		return s.latch(fmt.Errorf("%w: unordered initial graph Vertex barrier", graphstore.ErrInvalidRow))
	}
	s.lastVertexBarrier = barrier.Key
	key := graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: barrier.Key}
	s.batch.Check(s.rows.PutFloor(s.batch, s.batch.ID(), key, graphstore.Floor{HLC: barrier.HLC}))
	return s.latch(s.batch.Err())
}

// EdgeCausalBarrier stages a unique retained floor before any live row.
func (s *InitialGraphSnapshot[S, T]) EdgeCausalBarrier(barrier SnapshotEdgeCausalBarrier[S]) error {
	if err := s.check(); err != nil {
		return err
	}
	last := s.lastEdgeBarrier
	if s.lastVertex != "" || s.edges || barrier.Tail == "" || barrier.Head == "" ||
		barrier.Tail < last.Tail || barrier.Tail == last.Tail && barrier.Head <= last.Head {
		return s.latch(fmt.Errorf("%w: unordered initial graph Edge barrier", graphstore.ErrInvalidRow))
	}
	s.lastEdgeBarrier = EdgeKey[S]{Tail: barrier.Tail, Head: barrier.Head}
	key := graphstore.FloorKey[S]{Kind: graphstore.EdgeBarrier, Tail: barrier.Tail, Head: barrier.Head}
	s.batch.Check(s.rows.PutFloor(s.batch, s.batch.ID(), key, graphstore.Floor{HLC: barrier.HLC}))
	return s.latch(s.batch.Err())
}

func (s *InitialGraphSnapshot[S, T]) stagedFloor(key graphstore.FloorKey[S]) (graphstore.Floor, error) {
	var floor graphstore.Floor
	err := s.target.Inspect(s.ctx, func(_, staged graphstore.GenerationRows) error {
		var readErr error
		floor, _, readErr = s.rows.Recovery(staged).GetFloor(key)
		return readErr
	})
	return floor, err
}

// Vertex stages a unique live Vertex. Vertices precede Edges and follow
// increasing key order, as certified on the sealed source pass.
func (s *InitialGraphSnapshot[S, T]) Vertex(vertex SnapshotVertex[S, T]) error {
	if err := s.check(); err != nil {
		return err
	}
	if s.edges || vertex.Key <= s.lastVertex || !cache.IsLiveAt(vertex.Expiration, s.now) {
		return s.latch(fmt.Errorf("%w: unordered or expired initial graph Vertex", graphstore.ErrInvalidRow))
	}
	first := s.lastVertex == ""
	s.lastVertex = vertex.Key
	if vertex.Key <= s.lastVertexBarrier {
		if first {
			// All barriers precede Vertices, so one flush exposes every floor.
			if err := s.batch.Flush(); err != nil {
				return s.latch(err)
			}
		}
		key := graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: vertex.Key}
		floor, err := s.stagedFloor(key)
		if err != nil {
			return s.latch(err)
		}
		state := causalState{barrier: floor.HLC}
		if state.transition(resetWrite, vertex.HLC, s.now) != installPayload {
			return nil
		}
		if floor.HLC != (hlc.Timestamp{}) {
			s.batch.Check(s.rows.DeleteFloor(s.batch, s.batch.ID(), key))
		}
	}
	s.batch.Check(s.rows.PutVertex(s.batch, s.batch.ID(), vertex.Key, graphstore.Vertex[T]{
		Value: vertex.Value, Expiration: vertex.Expiration, HLC: vertex.HLC,
	}))
	return s.latch(s.batch.Err())
}

// Edge consumes one verified Edge frame's Sources in wire order. The caller
// certifies that Adds follow the frame's reset HLC, including Adds that appear
// before its reset Source. A single Edge can exceed the physical chunk budget.
func (s *InitialGraphSnapshot[S, T]) Edge(key EdgeKey[S], noEndpointCreation bool, sources func(func(SnapshotContribution) error) error) error {
	if err := s.check(); err != nil {
		return err
	}
	if key.Tail == "" || key.Head == "" || sources == nil {
		return s.latch(fmt.Errorf("%w: incomplete initial graph Edge", graphstore.ErrInvalidRow))
	}
	if !s.edges {
		// Make explicit Vertices and retained barriers visible to point reads.
		s.edges = true
		if err := s.batch.Flush(); err != nil {
			return s.latch(err)
		}
	}
	state := causalState{}
	floorKey := graphstore.FloorKey[S]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
	if s.lastEdgeBarrier != (EdgeKey[S]{}) {
		floor, err := s.stagedFloor(floorKey)
		if err != nil {
			return s.latch(err)
		}
		state.barrier = floor.HLC
	}
	retainedBarrier := state.barrier
	var header graphstore.Edge
	var seen, accepted, hasReset bool
	err := sources(func(source SnapshotContribution) error {
		if err := s.check(); err != nil {
			return err
		}
		if !cache.IsLiveAt(source.Expiration, s.now) {
			return s.latch(fmt.Errorf("%w: expired initial graph Source", graphstore.ErrInvalidRow))
		}
		seen = true
		if source.ContribID.IsZero() {
			if hasReset {
				return s.latch(fmt.Errorf("%w: duplicate initial graph reset", graphstore.ErrInvalidRow))
			}
			hasReset = true
			if state.transition(resetWrite, source.HLC, s.now) != installPayload {
				return nil
			}
			header.HLC = source.HLC
			state.barrier, state.watermark = hlc.Timestamp{}, source.HLC
		} else {
			if source.HLC == (hlc.Timestamp{}) || source.DerivedAggregate {
				return s.latch(fmt.Errorf("%w: invalid initial graph Add", graphstore.ErrInvalidRow))
			}
			if state.transition(addWrite, source.HLC, s.now) != appendSource {
				return nil
			}
		}
		if !accepted && !noEndpointCreation {
			if err := s.ensureEndpoints(key, source.Expiration); err != nil {
				return s.latch(err)
			}
		}
		accepted = true
		row := graphstore.Source{
			HLC: source.HLC, Weight: source.Weight, Expiration: source.Expiration, DerivedAggregate: source.DerivedAggregate,
		}
		s.batch.Check(s.rows.ReplaceSource(s.batch, s.batch.ID(), graphstore.EdgeKey[S](key), graphstore.SourceID{ContribID: source.ContribID}, nil, &row))
		return s.latch(s.batch.Err())
	})
	if err != nil {
		return s.latch(err)
	}
	if err := s.check(); err != nil {
		return err
	}
	if !seen {
		return s.latch(fmt.Errorf("%w: initial graph Edge has no Sources", graphstore.ErrInvalidRow))
	}
	if !accepted {
		return nil
	}
	if retainedBarrier != (hlc.Timestamp{}) && state.barrier == (hlc.Timestamp{}) {
		s.batch.Check(s.rows.DeleteFloor(s.batch, s.batch.ID(), floorKey))
	}
	s.batch.Check(s.rows.PutEdge(s.batch, s.batch.ID(), graphstore.EdgeKey[S](key), header))
	return s.latch(s.batch.Err())
}

func (s *InitialGraphSnapshot[S, T]) ensureEndpoints(key EdgeKey[S], deadline time.Time) error {
	// Entries cover already-staged implicit Vertices and known-live rows.
	// Clearing the window is safe only after those writes are visible.
	const maxKeys, maxBytes = 128, 4 << 20
	if len(s.endpoints) >= maxKeys || len(s.endpoints) > 0 && len(key.Tail)+len(key.Head) > maxBytes-s.endpointBytes {
		if err := s.batch.Flush(); err != nil {
			return err
		}
		clear(s.endpoints)
		s.endpointBytes = 0
	}
	_, hasTail := s.endpoints[key.Tail]
	_, hasHead := s.endpoints[key.Head]
	if hasTail && hasHead {
		return nil
	}
	return s.target.Inspect(s.ctx, func(_, cut graphstore.GenerationRows) error {
		for _, endpoint := range [...]S{key.Tail, key.Head} {
			if _, seen := s.endpoints[endpoint]; seen {
				continue
			}
			live, err := s.rows.HasVertexAt(cut, endpoint, s.now)
			if err != nil {
				return err
			}
			if !live {
				s.batch.Check(s.rows.PutVertex(s.batch, s.batch.ID(), endpoint, graphstore.Vertex[T]{Expiration: deadline}))
				if err := s.batch.Err(); err != nil {
					return err
				}
			}
			s.endpoints[endpoint] = struct{}{}
			s.endpointBytes += len(endpoint)
		}
		return nil
	})
}

// Finish seals the graph metadata after the caller verifies the source
// footer, EOF and staging ownership. The caller still owns target.Abort.
func (s *InitialGraphSnapshot[S, T]) Finish() error {
	if err := s.check(); err != nil {
		return err
	}
	s.finished = true
	s.batch.Check(s.rows.MarkIncomingEdgeIndex(s.batch, s.batch.ID()))
	s.batch.Check(s.rows.MarkSourceOrder(s.batch, s.batch.ID()))
	if err := s.batch.Flush(); err != nil {
		return err
	}
	return s.target.BuildTopologyStats(s.ctx)
}
