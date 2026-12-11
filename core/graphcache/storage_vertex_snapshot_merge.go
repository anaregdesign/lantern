package graphcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// ColdVertexSnapshotBase proves one pinned active revision uses the clean,
// ordered storage projection. The serving owner keeps its revision and
// publication fences through staging.
type ColdVertexSnapshotBase struct {
	db                                *graphstore.DB
	generation, revision, lineage     uint64
	reuseDescriptors                  bool
	reuseVertexReplacementDescriptors bool
	reuseVertexMembershipDescriptors  bool
	reuseSparseColdProjection         bool
	edgePartition                     *snapshotEdgePartition
	coveredAddReuse                   *CoveredSnapshotAddReuse
	coveredAddReplacement             func(any) bool
	seedAdds                          func(graphstore.Writer, uint64, time.Time) error
}

// Matches reports whether view is the exact active cut that was certified.
func (b *ColdVertexSnapshotBase) Matches(view *graphstore.ReadView) bool {
	return b != nil && view != nil && b.db == view.Database() &&
		b.generation == view.Generation && b.revision == view.Revision && b.lineage == view.Lineage()
}

// CanReuseDescriptors reports whether the certified cut can keep its resident
// descriptors and requires no in-memory Search rebuild. The installer must
// separately prove the entire staged Graph equals this cut.
func (b *ColdVertexSnapshotBase) CanReuseDescriptors(view *graphstore.ReadView) bool {
	return b.Matches(view) && b.reuseDescriptors
}

// CanRebuildSelectedProjection admits the old cut for a sealed replacement.
// A partitioned Edge base requires a new selected topology proof and lineage.
func (b *ColdVertexSnapshotBase) CanRebuildSelectedProjection(view *graphstore.ReadView) bool {
	return b.Matches(view) && (b.reuseDescriptors || b.edgePartition != nil)
}

// CanRebuildCoveredAddProjection admits a sealed replacement over exactly
// the protected Source owners proved on this cut. It grants no descriptor reuse.
func (b *ColdVertexSnapshotBase) CanRebuildCoveredAddProjection(view *graphstore.ReadView) bool {
	return b.Matches(view) && b.coveredAddReplacement != nil
}

// CanReuseVertexReplacementDescriptors reports whether this active revision
// owns every Vertex payload and clock in storage. A same-cut shape comparison
// must separately prove that the staged rows preserve resident graph metadata.
func (b *ColdVertexSnapshotBase) CanReuseVertexReplacementDescriptors(view *graphstore.ReadView) bool {
	return b.Matches(view) && b.reuseVertexReplacementDescriptors
}

// CanReuseSparseColdProjection certifies committed resident and omitted
// payloads on this cut. Each publication still needs a supported change proof.
func (b *ColdVertexSnapshotBase) CanReuseSparseColdProjection(view *graphstore.ReadView) bool {
	return b.Matches(view) && b.reuseSparseColdProjection
}

// The caller has already verified the committed primary/projection pair on
// this cut. A permanent incident Vertex can borrow the same settled proof as
// a point read. An unsupported or pending projection cannot certify reuse.
func (c *GraphCache[S, T]) checkOmittedConnectedSnapshotVertexLocked(
	ctx context.Context, view *graphstore.ReadView, key S, vertex graphstore.Vertex[[]byte],
) error {
	s := c.storage
	if !s.readsOmittedVertexSlots() || s.expectedGeneration != 0 || s.recoveryExpired || !s.topologyRequired ||
		view == nil || view.Database() != s.db || view.Revision != s.db.CommittedRevision() ||
		!vertex.Expiration.IsZero() || c.isolatedVertexLocked(key) ||
		!c.appliedEdgeTombstoneWitness().Certified() || c.hasPendingVertexAbsencesLocked() ||
		len(s.pendingEdgeFloors) != 0 || len(s.pendingContributionDeletes) != 0 || len(s.contributionEdgeRetirements) != 0 {
		return graphstore.ErrGenerationChanged
	}
	if err := c.checkConnectedVertexCutLocked(ctx, view, key); errors.Is(err, ErrStoredVertexPutPreimage) {
		return graphstore.ErrGenerationChanged
	} else if err != nil {
		return err
	}
	return ctx.Err()
}

// CanReuseVertexMembershipDescriptors reports whether the cold projection can
// change isolated Vertex slots without standalone dictionary ownership.
func (b *ColdVertexSnapshotBase) CanReuseVertexMembershipDescriptors(view *graphstore.ReadView) bool {
	return b.CanReuseVertexReplacementDescriptors(view) && b.reuseVertexMembershipDescriptors
}

// CoveredAddReuse returns a checked publication stage for the certified
// pending Source owners. The caller must prove the exact staged Graph delta
// and recheck the owning WAL envelopes before beginning this stage. The
// application sample is shared with staging and final Source verification.
func (b *ColdVertexSnapshotBase) CoveredAddReuse(view *graphstore.ReadView, at time.Time) *CoveredSnapshotAddReuse {
	if !b.Matches(view) || !b.coveredAddReuse.liveAt(at) {
		return nil
	}
	return b.coveredAddReuse
}

// CoveredAddOwnerCount reports the number of fully proved pending Graph
// owners. A zero count does not authorize descriptor reuse across a fault.
func (b *ColdVertexSnapshotBase) CoveredAddOwnerCount() int {
	if b == nil {
		return 0
	}
	return b.coveredAddReuse.OwnerCount()
}

// CertifyColdVertexSnapshotBase verifies a general untouched Edge seed before
// the receiver starts its Snapshot fence. A nil base leaves merge replay
// available without changing graph or serving state.
func (c *GraphCache[S, T]) CertifyColdVertexSnapshotBase(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView) (*ColdVertexSnapshotBase, error) {
	return c.certifyColdVertexSnapshotBase(ctx, rows, view, nil)
}

// CertifyColdVertexSnapshotBaseOverAdds preserves the cold proof apart from
// supplied original Source owners and their certified bucket preimages.
func (c *GraphCache[S, T]) CertifyColdVertexSnapshotBaseOverAdds(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, adds map[EdgeContributionKey[S]]StoredEdgeAddSnapshotSource[S, T]) (*ColdVertexSnapshotBase, error) {
	if len(adds) == 0 {
		return nil, nil
	}
	return c.certifyColdVertexSnapshotBase(ctx, rows, view, adds)
}

func (c *GraphCache[S, T]) certifyColdVertexSnapshotBase(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, adds map[EdgeContributionKey[S]]StoredEdgeAddSnapshotSource[S, T]) (*ColdVertexSnapshotBase, error) {
	if rows == nil || view == nil {
		return nil, fmt.Errorf("%w: missing cold Snapshot base", graphstore.ErrInvalidRow)
	}
	if err := view.Rows().VerifyGraphMetadata(ctx); err != nil {
		return nil, err
	}
	reuse := snapshotAddReuseCandidate(adds)
	var coldProjection coldSnapshotProjection
	matches, err := c.matchesStorageGeneration(ctx, rows, view, true, adds, reuse, &coldProjection)
	if err != nil || !matches {
		return nil, err
	}
	if reuse != nil && !reuse.earliest.IsZero() {
		permanent, err := reuse.permanentEndpoints(ctx, rows, view)
		if err != nil {
			return nil, err
		}
		if !permanent {
			reuse = nil
		}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	reusable := c.searchIndex == nil && c.storage != nil && c.storage.expectedGeneration == 0 &&
		(!c.storage.omitsPermanentIsolatedVertices || !c.storage.graphSnapshotReplay)
	coldPayloads := reusable && len(adds) == 0 && coldProjection.vertices && c.hasReusableVertexStorageLocked()
	sparse := c.storage.readsOmittedVertexSlots()
	base := &ColdVertexSnapshotBase{
		db: view.Database(), generation: view.Generation, revision: view.Revision, lineage: view.Lineage(),
		reuseDescriptors:                  reusable && len(adds) == 0,
		reuseVertexReplacementDescriptors: coldPayloads && !sparse,
		reuseVertexMembershipDescriptors:  !c.hasVertexDictionaryRefs(),
		reuseSparseColdProjection:         coldPayloads && sparse,
	}
	if coldProjection.topology != nil {
		base.edgePartition = coldProjection.topology
		base.reuseDescriptors = false
		base.reuseVertexReplacementDescriptors = false
		base.reuseVertexMembershipDescriptors = false
		base.reuseSparseColdProjection = false
	}
	if reusable && coldProjection.topology == nil && c.publicationGate != nil &&
		c.storage.sourceOrderVerified.Load() && reuse != nil && reuse.ready(c) {
		base.coveredAddReuse = &CoveredSnapshotAddReuse{
			begin: reuse.begin, owners: reuse.ownerCount, earliest: reuse.earliest,
			insertions: func(gen uint64) (*graphstore.GraphSourceInsertions, error) {
				keys := make([]graphstore.EdgeKey[S], 0, len(reuse.buckets))
				for _, proof := range reuse.buckets {
					keys = append(keys, proof.owner.buckets[proof.ownerIndex].key)
				}
				return rows.SourceInsertionsForEdges(gen, keys, len(adds), func(key graphstore.EdgeKey[S], id [24]byte) (graphstore.Source, bool) {
					identity := EdgeContributionKey[S]{Tail: key.Tail, Head: key.Head, ContribID: id}
					add, found := adds[identity]
					if !found {
						return graphstore.Source{}, false
					}
					_, row, _ := add.Source()
					return row.Source, true
				})
			},
		}
	}
	if len(adds) != 0 {
		if reusable && base.edgePartition != nil && c.storage.omitsPermanentConnectedVertices &&
			c.matchesCoveredAddProjectionLocked(base, adds) {
			base.coveredAddReplacement = func(receiver any) bool {
				return receiver == c && c.matchesCoveredAddProjectionLocked(base, adds)
			}
		}
		base.seedAdds = func(w graphstore.Writer, gen uint64, now time.Time) error {
			for _, add := range adds {
				key, row, _ := add.Source()
				if add.CreatesBucket() {
					if err := rows.PutEdge(w, gen, key, graphstore.Edge{}); err != nil {
						return err
					}
				}
				// An explicit Add has no causal floor of its own. Normalize
				// its Source at the same cut as the committed rows and replay.
				if cache.IsLiveAt(row.Source.Expiration, now) {
					if err := rows.ReplaceSource(w, gen, key, row.ID, nil, &row.Source); err != nil {
						return err
					}
				}
			}
			return nil
		}
	}
	return base, nil
}

// VertexGraphSnapshot stages ordered Vertex and protected Edge effects
// over a checked active cut. The active revision stays selected until the
// serving owner validates and publishes the complete hidden generation.
type VertexGraphSnapshot[S ~string, T any] struct {
	ctx    context.Context
	rows   *graphstore.Rows[S, T]
	target *graphstore.Generation
	base   *graphstore.ReadView
	batch  *graphstore.GenerationBatch
	now    time.Time
	// The sealed wire-order fallback can revisit a key within the same
	// family. Flush its previous hidden write before probing that key.
	wireOrder bool

	coldBase          *ColdVertexSnapshotBase
	addedSources      *snapshotAddedSources[S]
	protectedReset    snapshotProtectedReset[S]
	elapsedVertices   bool
	elapsedVertexD4   bool
	elapsedEdgeD4     bool
	elapsedSourceD4   bool
	lastBarrier       S
	lastEdgeBarrier   EdgeKey[S]
	lastTombstone     S
	lastEdgeD4        EdgeKey[S]
	lastSourceD4      EdgeContributionKey[S]
	contributionGroup snapshotContributionGroup
	endpoints         snapshotEndpointWindow[S, T]
	lastVertex        S
	edges             bool
	seeded            bool
	finished          bool
	failure           error
}

// BeginVertexGraphSnapshot binds one read to the exact generation base. A
// mixed base requires a matching cold proof. The caller closes the stage.
func BeginVertexGraphSnapshot[S ~string, T any](
	ctx context.Context, rows *graphstore.Rows[S, T], target *graphstore.Generation, now time.Time, cold *ColdVertexSnapshotBase,
) (*VertexGraphSnapshot[S, T], bool, error) {
	return beginVertexGraphSnapshot(ctx, rows, target, now, cold, false)
}

// BeginVertexGraphSnapshotInWireOrder admits a validated stream with
// unordered keys within each family and protected Edge effects. It requires
// an exact cold base that can rebuild from the sealed selected image.
func BeginVertexGraphSnapshotInWireOrder[S ~string, T any](
	ctx context.Context, rows *graphstore.Rows[S, T], target *graphstore.Generation, now time.Time, cold *ColdVertexSnapshotBase,
) (*VertexGraphSnapshot[S, T], bool, error) {
	return beginVertexGraphSnapshot(ctx, rows, target, now, cold, true)
}

func beginVertexGraphSnapshot[S ~string, T any](
	ctx context.Context, rows *graphstore.Rows[S, T], target *graphstore.Generation, now time.Time, cold *ColdVertexSnapshotBase, wireOrder bool,
) (*VertexGraphSnapshot[S, T], bool, error) {
	if rows == nil || target == nil || now.IsZero() {
		return nil, false, fmt.Errorf("%w: missing Vertex Snapshot inputs", graphstore.ErrInvalidRow)
	}
	base, err := target.PinBase(ctx)
	if err != nil {
		return nil, false, err
	}
	eligible := cold.Matches(base)
	if wireOrder {
		eligible = cold.CanRebuildSelectedProjection(base)
	} else if cold == nil {
		eligible, err = base.Rows().VertexOnlyGraph(ctx)
	}
	if err != nil || !eligible {
		return nil, false, errors.Join(err, base.Close())
	}
	err = target.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
		empty, err := staged.EmptyGraph(ctx)
		eligible = empty
		return err
	})
	if err != nil || !eligible {
		return nil, false, errors.Join(err, base.Close())
	}
	batch := target.NewBatch(ctx, 512, 4<<20)
	var addedSources *snapshotAddedSources[S]
	if !wireOrder && cold.CanReuseDescriptors(base) {
		addedSources = &snapshotAddedSources[S]{}
	}
	return &VertexGraphSnapshot[S, T]{
		ctx: ctx, rows: rows, target: target, base: base, batch: batch, now: now, wireOrder: wireOrder, coldBase: cold, addedSources: addedSources,
		endpoints: snapshotEndpointWindow[S, T]{rows: rows, batch: batch, now: now},
	}, true, nil
}

// Close releases the pinned active cut on completion or abort.
func (s *VertexGraphSnapshot[S, T]) Close() error {
	if s.base == nil {
		return nil
	}
	base := s.base
	s.base = nil
	return base.Close()
}

func (s *VertexGraphSnapshot[S, T]) latch(err error) error {
	if err != nil && s.failure == nil {
		s.failure = err
	}
	return err
}

func (s *VertexGraphSnapshot[S, T]) flushWirePreimage() error {
	if s.wireOrder {
		return s.batch.Flush()
	}
	return nil
}

// Seed copies the certified active cut in bounded batches. Elapsed
// Vertex metadata remains visible to ordered replay until Finish. The caller holds
// the serving Snapshot fence during this pass.
func (s *VertexGraphSnapshot[S, T]) Seed(live *GraphCache[S, T]) (err error) {
	if s.base == nil || s.seeded || s.finished || live == nil {
		return s.latch(fmt.Errorf("%w: invalid Vertex Snapshot seed", graphstore.ErrInvalidRow))
	}
	defer func() { err = s.latch(errors.Join(err, s.Close())) }()
	if s.coldBase == nil {
		matches, err := live.MatchesStorageGeneration(s.ctx, s.rows, s.base)
		if err != nil {
			return err
		}
		if !matches {
			return fmt.Errorf("%w: applied Vertex state differs from the committed Snapshot base", graphstore.ErrInvalidRow)
		}
	}
	recovery := s.rows.Recovery(s.base.Rows())
	gen := s.batch.ID()
	for entry, err := range recovery.Floors(s.ctx) {
		if err != nil {
			return err
		}
		live := cache.IsLiveAt(entry.Floor.Expiration, s.now)
		vertexD4 := entry.Key.Kind == graphstore.VertexTombstone
		edgeD4 := entry.Key.Kind == graphstore.EdgeTombstone
		sourceD4 := entry.Key.Kind == graphstore.ContributionTombstone
		if !live {
			// An elapsed high stamp still affects tombstone replacement.
			// Preserve that witness until replay has finished.
			if vertexD4 || edgeD4 || sourceD4 {
				if err := s.retireD4(entry.Key, entry.Floor.HLC); err != nil {
					return err
				}
			}
			s.elapsedVertexD4 = s.elapsedVertexD4 || vertexD4
			s.elapsedEdgeD4 = s.elapsedEdgeD4 || edgeD4
			s.elapsedSourceD4 = s.elapsedSourceD4 || sourceD4
		}
		if live || vertexD4 || edgeD4 || sourceD4 {
			s.batch.Check(s.rows.PutFloor(s.batch, gen, entry.Key, entry.Floor))
			if err := s.batch.Err(); err != nil {
				return err
			}
		}
	}
	if err := s.batch.Flush(); err != nil {
		return err
	}
	for entry, err := range recovery.Vertices(s.ctx) {
		if err != nil {
			return err
		}
		v := entry.Vertex
		if !cache.IsLiveAt(v.Expiration, s.now) {
			// Replay may retain this stamp, but it can never read the old value.
			var zero T
			v.Value = zero
			s.elapsedVertices = true
		}
		s.batch.Check(s.rows.PutVertex(s.batch, gen, entry.Key, v))
		if err := s.batch.Err(); err != nil {
			return err
		}
	}
	if s.coldBase != nil {
		if err := s.seedEdges(recovery); err != nil {
			return err
		}
		if seed := s.coldBase.seedAdds; seed != nil {
			s.batch.Check(seed(s.batch, gen, s.now))
		}
	}
	if err := s.batch.Flush(); err != nil {
		return err
	}
	s.seeded = true
	return nil
}

// seedEdges uses the same normalization as an untouched cold bucket in
// WriteStorageGeneration. Its preimage and journal state are certified by
// the caller before this pass.
func (s *VertexGraphSnapshot[S, T]) seedEdges(recovery graphstore.RecoveryRows[S, T]) error {
	gen := s.batch.ID()
	for edge, err := range recovery.EdgeHeaders(s.ctx) {
		if err != nil {
			return err
		}
		s.batch.Check(s.rows.PutEdge(s.batch, gen, edge.Key, edge.Edge))
		if err := s.batch.Err(); err != nil {
			return err
		}
		for source, err := range recovery.Sources(s.ctx, edge.Key) {
			if err != nil {
				return err
			}
			if source.ID.Ordinal > edge.Edge.LastOrdinal {
				return graphstore.ErrInvalidRow
			}
			if cache.IsLiveAt(source.Source.Expiration, s.now) {
				s.batch.Check(s.rows.ReplaceSource(s.batch, gen, edge.Key, source.ID, nil, &source.Source))
				if err := s.batch.Err(); err != nil {
					return err
				}
			}
		}
		if err := s.batch.Err(); err != nil {
			return err
		}
	}
	return s.ctx.Err()
}

// VertexCausalBarrier merges an ordered incoming floor before Vertex payloads.
func (s *VertexGraphSnapshot[S, T]) VertexCausalBarrier(barrier SnapshotVertexCausalBarrier[S]) error {
	if s.failure != nil {
		return s.failure
	}
	if !s.seeded || s.finished || s.edges || s.lastEdgeBarrier != (EdgeKey[S]{}) || s.lastTombstone != "" ||
		s.lastEdgeD4 != (EdgeKey[S]{}) || !s.lastSourceD4.ContribID.IsZero() || s.lastVertex != "" ||
		barrier.Key == "" || !s.wireOrder && barrier.Key <= s.lastBarrier || barrier.HLC == (hlc.Timestamp{}) {
		return s.latch(fmt.Errorf("%w: unordered Vertex Snapshot barrier", graphstore.ErrInvalidRow))
	}
	s.lastBarrier = barrier.Key
	return s.apply(SnapshotVertex[S, T]{Key: barrier.Key, HLC: barrier.HLC}, barrierWrite)
}

// VertexTombstone merges an ordered incoming Delete with its absolute D4
// deadline. An elapsed input still participates in wire ordering.
func (s *VertexGraphSnapshot[S, T]) VertexTombstone(marker SnapshotVertexTombstone[S]) error {
	if s.failure != nil {
		return s.failure
	}
	if !s.seeded || s.finished || s.edges || s.lastVertex != "" || s.lastEdgeD4 != (EdgeKey[S]{}) ||
		!s.lastSourceD4.ContribID.IsZero() || marker.Key == "" || !s.wireOrder && marker.Key <= s.lastTombstone ||
		marker.HLC == (hlc.Timestamp{}) || marker.Expiration.IsZero() {
		return s.latch(fmt.Errorf("%w: unordered Vertex Snapshot tombstone", graphstore.ErrInvalidRow))
	}
	if s.lastTombstone == "" && s.lastBarrier != "" {
		if err := s.batch.Flush(); err != nil {
			return s.latch(err)
		}
	}
	s.lastTombstone = marker.Key
	if !s.now.Before(marker.Expiration) {
		return s.retireD4(graphstore.FloorKey[S]{Kind: graphstore.VertexTombstone, Key: marker.Key}, marker.HLC)
	}
	return s.apply(SnapshotVertex[S, T]{
		Key: marker.Key, HLC: marker.HLC, Expiration: marker.Expiration,
	}, deleteWrite)
}

// Vertex merges an explicit incoming Vertex by its original HLC and TTL.
func (s *VertexGraphSnapshot[S, T]) Vertex(vertex SnapshotVertex[S, T]) error {
	if s.failure != nil {
		return s.failure
	}
	if !s.seeded || s.finished || s.edges || vertex.Key == "" || !s.wireOrder && vertex.Key <= s.lastVertex {
		return s.latch(fmt.Errorf("%w: unordered Vertex Snapshot merge", graphstore.ErrInvalidRow))
	}
	if s.lastVertex == "" {
		if err := s.finishContributionDeleteGroup(); err != nil {
			return s.latch(err)
		}
	}
	if s.lastVertex == "" && (s.lastBarrier != "" || s.lastTombstone != "") {
		// Incoming floors must be visible before the live phase.
		if err := s.batch.Flush(); err != nil {
			return s.latch(err)
		}
	}
	s.lastVertex = vertex.Key
	return s.apply(vertex, putWriteAt(vertex.Expiration, false, s.now))
}

func (s *VertexGraphSnapshot[S, T]) apply(vertex SnapshotVertex[S, T], write causalWrite) error {
	if err := s.flushWirePreimage(); err != nil {
		return s.latch(err)
	}
	key := graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: vertex.Key}
	d4 := graphstore.FloorKey[S]{Kind: graphstore.VertexTombstone, Key: vertex.Key}
	var state causalState
	var present bool
	err := s.target.Inspect(s.ctx, func(_, staged graphstore.GenerationRows) error {
		recovery := s.rows.Recovery(staged)
		meta, found, err := recovery.GetVertexMetadata(vertex.Key)
		if err != nil {
			return err
		}
		barrier, _, err := recovery.GetFloor(key)
		if err != nil {
			return err
		}
		tombstone, _, err := recovery.GetFloor(d4)
		present = found
		state = causalState{watermark: meta.HLC, barrier: barrier.HLC,
			tombstone: tombstoneEntry{ts: tombstone.HLC, expiration: tombstone.Expiration}}
		return err
	})
	if err != nil {
		return s.latch(err)
	}
	gen := s.batch.ID()
	switch state.transition(write, vertex.HLC, s.now) {
	case supersededWrite:
		return nil
	case installPayload:
		s.batch.Check(s.rows.PutVertex(s.batch, gen, vertex.Key, graphstore.Vertex[T]{
			Value: vertex.Value, Expiration: vertex.Expiration, HLC: vertex.HLC,
		}))
		if state.barrier != (hlc.Timestamp{}) {
			s.batch.Check(s.rows.DeleteFloor(s.batch, gen, key))
		}
	case installBarrier:
		if present {
			s.batch.Check(s.rows.DeleteVertex(s.batch, gen, vertex.Key))
		}
		if vertex.HLC != (hlc.Timestamp{}) {
			s.batch.Check(s.rows.PutFloor(s.batch, gen, key, graphstore.Floor{HLC: vertex.HLC}))
		}
	case installDelete:
		if present {
			s.batch.Check(s.rows.DeleteVertex(s.batch, gen, vertex.Key))
		}
		if state.barrier != (hlc.Timestamp{}) {
			s.batch.Check(s.rows.DeleteFloor(s.batch, gen, key))
		}
		if next, changed := state.tombstone.replace(vertex.HLC, vertex.Expiration); changed {
			s.batch.Check(storeFloor(s.rows, s.batch, gen, d4, next))
		}
		return s.latch(s.batch.Err())
	}
	if state.tombstone.ts != (hlc.Timestamp{}) {
		s.batch.Check(s.rows.DeleteFloor(s.batch, gen, d4))
	}
	return s.latch(s.batch.Err())
}

// Finish flushes the Vertex merge and certifies the Edge projections.
func (s *VertexGraphSnapshot[S, T]) Finish() error {
	if s.failure != nil {
		return s.failure
	}
	if !s.seeded || s.finished {
		return s.latch(graphstore.ErrGenerationClosed)
	}
	if err := s.finishContributionDeleteGroup(); err != nil {
		return s.latch(err)
	}
	s.finished = true
	s.batch.Check(s.rows.MarkIncomingEdgeIndex(s.batch, s.batch.ID()))
	s.batch.Check(s.rows.MarkSourceOrder(s.batch, s.batch.ID()))
	if err := s.batch.Flush(); err != nil {
		return err
	}
	if s.elapsedVertices {
		if err := s.sweepElapsedVertices(); err != nil {
			return err
		}
	}
	if s.elapsedVertexD4 {
		if err := s.sweepElapsedTombstones(graphstore.VertexTombstone); err != nil {
			return err
		}
	}
	if s.elapsedEdgeD4 {
		if err := s.sweepElapsedTombstones(graphstore.EdgeTombstone); err != nil {
			return err
		}
	}
	if s.elapsedSourceD4 {
		if err := s.sweepElapsedTombstones(graphstore.ContributionTombstone); err != nil {
			return err
		}
	}
	if err := s.batch.Flush(); err != nil {
		return err
	}
	return s.target.BuildTopologyStats(s.ctx)
}

func (s *VertexGraphSnapshot[S, T]) sweepElapsedVertices() error {
	return s.target.InspectBase(s.ctx, func(active *graphstore.ReadView, staged graphstore.GenerationRows) error {
		recovery := s.rows.Recovery(staged)
		gen := s.batch.ID()
		var reclaimed time.Time
		for entry, err := range recovery.ExpiredVertices(s.ctx, s.now) {
			if err != nil {
				return err
			}
			if stamp := entry.Metadata.HLC; stamp != (hlc.Timestamp{}) {
				key := graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: entry.Key}
				floor, _, err := recovery.GetFloor(key)
				if err != nil {
					return err
				}
				if floor.HLC.Less(stamp) {
					s.batch.Check(s.rows.PutFloor(s.batch, gen, key, graphstore.Floor{HLC: stamp}))
				}
			}
			s.batch.Check(s.rows.DeleteVertex(s.batch, gen, entry.Key))
			if entry.Metadata.Expiration.After(reclaimed) {
				reclaimed = entry.Metadata.Expiration
			}
			if err := s.batch.Err(); err != nil {
				return err
			}
		}
		if reclaimed.IsZero() {
			return nil
		}
		// Incoming expired Puts are floors and implicit endpoints have
		// live Source deadlines. Only physical rows left from Seed enter
		// this sweep and advance the receiver's Search time floor.
		s.batch.Check(graphstore.StageVertexExpiryWatermark(s.ctx, active.Snapshot, s.batch, gen, reclaimed))
		return s.batch.Err()
	})
}

func (s *VertexGraphSnapshot[S, T]) sweepElapsedTombstones(kind graphstore.FloorKind) error {
	return s.target.Inspect(s.ctx, func(_, staged graphstore.GenerationRows) error {
		for entry, err := range s.rows.Recovery(staged).FloorsOfKind(s.ctx, kind) {
			if err != nil {
				return err
			}
			if !s.now.Before(entry.Floor.Expiration) {
				if err := s.retireD4(entry.Key, entry.Floor.HLC); err != nil {
					return err
				}
				s.batch.Check(s.rows.DeleteFloor(s.batch, s.batch.ID(), entry.Key))
				if err := s.batch.Err(); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *VertexGraphSnapshot[S, T]) retireD4(key graphstore.FloorKey[S], stamp hlc.Timestamp) error {
	cell, err := s.rows.D4RetirementCell(key, stamp)
	if err != nil {
		return s.latch(err)
	}
	return s.latch(s.batch.MergeRetiredD4(cell))
}
