package graphcache

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// prepareVertexReplayBaseLocked checks the committed Vertex preimages. Only
// replay that may edit Vertices needs descriptors for its in-place mutations.
func (c *GraphCache[S, T]) prepareVertexReplayBaseLocked(ctx context.Context, materialize bool) (_ *cache.Cache[S, T], err error) {
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	if c.storage.expectedGeneration != 0 || c.storage.hasDetachedReset.Load() || c.hasPendingVertexAbsencesLocked() {
		return nil, graphstore.ErrGenerationChanged
	}
	view, err := c.storage.read()
	if err != nil {
		return nil, c.onlineStorageError(ctx, err)
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			err = errors.Join(err, c.storage.fence(closeErr))
		}
	}()
	var dense *cache.Cache[S, T]
	if materialize {
		dense = cache.NewCache[S, T](c.defaultTTL)
		dense.SetValueLoader(c.storage.vertex)
	}
	var seen, resident, clocks int
	for row, err := range c.storage.rows.VerifiedVertexBytes(ctx, view.Snapshot, view.Generation) {
		if err != nil {
			return nil, c.onlineStorageError(ctx, err)
		}
		key := row.Key
		value, expiration, present, cold := c.vertices.PeekResident(key)
		stamp, clocked := c.vertexHLC[key]
		if clocked {
			clocks++
		}
		if present {
			resident++
			if !expiration.Equal(row.Vertex.Expiration) || (clocked || !cold) && stamp != row.Vertex.HLC {
				return nil, graphstore.ErrGenerationChanged
			}
			if !cold {
				equal, err := c.storage.rows.ValueMatches(value, row.Vertex.Value)
				if err != nil {
					return nil, c.onlineStorageError(ctx, err)
				}
				if !equal {
					return nil, graphstore.ErrGenerationChanged
				}
			}
			key = c.dict.canonicalKey(key)
		} else {
			if clocked || !c.storage.omitsFiniteIsolatedVertices && !row.Vertex.Expiration.IsZero() {
				return nil, c.storage.fence(fmt.Errorf("%w: ineligible omitted Vertex before GraphOnly replay", graphstore.ErrInvalidRow))
			}
			// The paired row walk proves the payload and expiration. For
			// a connected slot miss, also prove that its incidence and
			// applied floors still belong to this committed cut before
			// borrowing or reconstructing the omitted descriptor.
			if !c.isolatedVertexLocked(key) {
				if err := c.checkConnectedVertexReadLocked(ctx, view, key); err != nil {
					return nil, err
				}
				key = c.dict.canonicalKey(key)
			}
			if _, err := c.storage.rows.DecodeVertexBytes(key, row.Vertex); err != nil {
				return nil, c.onlineStorageError(ctx, err)
			}
			cold = true
		}
		if dense != nil {
			dense.UpsertWithExpiration(key, value, row.Vertex.Expiration)
			if cold {
				dense.ReleaseValue(key)
			}
		}
		seen++
	}
	if seen != c.vertexCountLocked() || resident != c.vertices.Count() || clocks != len(c.vertexHLC) {
		return nil, graphstore.ErrGenerationChanged
	}
	return dense, ctx.Err()
}

// GraphOnlyReplayVertexProjection binds the replay's Vertex and Edge accounting
// to its sealed export. The replay keeps its Edge buckets and history. The
// caller excludes other Graph publication from export through selection.
type GraphOnlyReplayVertexProjection[S comparable, T any] struct {
	graph             *GraphCache[S, T]
	store             *storageResidency[S, T]
	target            *graphstore.Generation
	before            *cache.Cache[S, T]
	at                time.Time
	vertexCount       int
	causal            *replayVertexCausalAccounting
	contributions     *replayContributionAccounting
	edgeFloors        *graphstore.EdgeFloorReplayOverlay[S, T]
	edgeFloorRevision uint64
	durableEdgeBase   bool
	edgeCausal        *selectedEdgeCausalAccounting
}

type replayVertexCausalAccounting struct {
	at            time.Time
	barriers      int
	identities    int
	identityBytes uint64
	durableD4     durableVertexTombstoneStats
	d4Bytes       uint64
}

type replayContributionAccounting struct {
	stats   durableContributionTombstones
	witness graphstore.ContributionTombstoneWitness
	bytes   uint64
}

// PrepareGraphOnlyReplayVertexProjection verifies the normalized hidden cut at
// the export sample without building a second set of Vertex descriptors.
// Certified Edge floors require the staged deadline projections.
func (c *GraphCache[S, T]) PrepareGraphOnlyReplayVertexProjection(ctx context.Context, target *graphstore.Generation, at time.Time) (*GraphOnlyReplayVertexProjection[S, T], error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	store := c.storage
	if target == nil || at.IsZero() || store == nil || store.db != target.Database() ||
		!store.graphSnapshotReplay || c.hasPendingVertexAbsencesLocked() {
		return nil, graphstore.ErrGenerationChanged
	}
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	dense, finite := !store.omitsPermanentIsolatedVertices, store.omitsFiniteIsolatedVertices
	if finite && (!store.trackVertexBarrierEdits || !c.vertexDeadlinesOwnMembership) {
		return nil, graphstore.ErrGenerationChanged
	}
	projection := &GraphOnlyReplayVertexProjection[S, T]{
		graph: c, store: store, target: target, before: c.vertices, at: at, edgeFloors: store.edgeFloorReplay,
		edgeFloorRevision: store.edgeFloorReplayStats.revision, durableEdgeBase: store.edgeFloorReplayStats.durableBase,
	}
	if dense {
		projection.vertexCount = c.vertexCountLocked()
	}
	countVertex := func(row graphstore.VertexEntry[S, T]) error {
		if !cache.IsLiveAt(row.Vertex.Expiration, at) {
			return fmt.Errorf("%w: elapsed Vertex after GraphOnly replay export", graphstore.ErrInvalidRow)
		}
		if !dense {
			projection.vertexCount++
		}
		return nil
	}
	if err := target.InspectBase(ctx, func(_ *graphstore.ReadView, staged graphstore.GenerationRows) error {
		recovery := store.rows.Recovery(staged)
		if dense || finite || store.vertexFloorReplay != nil {
			accounting, err := c.prepareReplayVertexCausalAccounting(ctx, recovery, at, countVertex)
			projection.causal = accounting
			return err
		}
		for row, err := range recovery.Vertices(ctx) {
			if err != nil {
				return err
			}
			if err := countVertex(row); err != nil {
				return err
			}
		}
		return ctx.Err()
	}); err != nil {
		return nil, err
	}
	if err := store.rows.SealStagedGraph(ctx, target, at); err != nil {
		return nil, err
	}
	if projection.edgeFloors != nil {
		if err := target.InspectBase(ctx, func(active *graphstore.ReadView, staged graphstore.GenerationRows) error {
			if projection.durableEdgeBase && c.durableContributionTombstones.active {
				accounting, err := c.prepareReplayContributionAccounting(ctx, active, store.rows.Recovery(staged), at)
				if err != nil {
					return err
				}
				projection.contributions = accounting
			}
			accounting, err := c.prepareReplayEdgeCausalAccounting(ctx, staged, at)
			projection.edgeCausal = accounting
			return err
		}); err != nil {
			return nil, err
		}
	}
	return projection, nil
}

// Edge-only effects leave Contribution floors unchanged except for expiry at
// export. Check the two ordered streams and carry only the selected census.
func (c *GraphCache[S, T]) prepareReplayContributionAccounting(ctx context.Context, active *graphstore.ReadView, staged graphstore.RecoveryRows[S, T], at time.Time,
) (*replayContributionAccounting, error) {
	accounting := &replayContributionAccounting{
		stats:   durableContributionTombstones{active: true},
		witness: c.AppliedContributionTombstoneWitness(),
	}
	next, stop := iter.Pull2(staged.FloorsOfKind(ctx, graphstore.ContributionTombstone))
	defer stop()
	var originals int
	if err := c.visitContributionTombstonesLocked(ctx, active, func(key EdgeContributionKey[S], floor tombstoneEntry) error {
		originals++
		if !floor.expiration.After(at) {
			return nil
		}
		actual, err, found := next()
		if err != nil {
			return err
		}
		if !found || actual.Key != contributionDeleteFloor(key) || !floor.matchesFloor(actual.Floor) {
			return fmt.Errorf("%w: selected Contribution D4 differs from the Edge floor replay base", graphstore.ErrInvalidRow)
		}
		accounting.stats.count++
		accounting.stats.oldest = earlierContributionDeadline(accounting.stats.oldest, floor.expiration)
		accounting.bytes += edgeContributionEstimatedBytes(key)
		return nil
	}); err != nil {
		return nil, err
	}
	if _, err, more := next(); err != nil {
		return nil, err
	} else if more || originals != c.durableContributionTombstones.count {
		return nil, fmt.Errorf("%w: selected Contribution D4 census differs from the Edge floor replay base", graphstore.ErrInvalidRow)
	}
	return accounting, ctx.Err()
}

// The deadline index and materialized stamps already belong to the replay.
// Prove that their live subset matches selected D4, then use that membership
// to count the Vertex/HLC/D3/D4 union in one ordered Vertex and D3 walk.
func (c *GraphCache[S, T]) prepareReplayVertexCausalAccounting(
	ctx context.Context, recovery graphstore.RecoveryRows[S, T], at time.Time, restoreVertex func(graphstore.VertexEntry[S, T]) error,
) (*replayVertexCausalAccounting, error) {
	accounting := &replayVertexCausalAccounting{at: at}
	countIdentity := func(key S) {
		accounting.identities++
		accounting.identityBytes += causalVertexIdentityBaseBytes + causalKeyPayloadBytes(key)
	}
	expectedD4 := 0
	overlay := c.storage.vertexFloorReplay
	if overlay != nil {
		if err := c.visitVertexTombstonesLocked(ctx, nil, func(_ S, entry tombstoneEntry) error {
			if entry.expiration.After(at) {
				expectedD4++
			}
			return nil
		}); err != nil {
			return nil, err
		}
	} else {
		for _, entry := range c.vertexTombstoneDeadlines.entries {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if entry.deadline.IsZero() {
				return nil, fmt.Errorf("%w: GraphOnly replay has an untimed Vertex D4", graphstore.ErrInvalidRow)
			}
			if entry.deadline.After(at) {
				expectedD4++
			}
		}
	}
	accounting.durableD4.active = overlay != nil
	for row, err := range recovery.FloorsOfKind(ctx, graphstore.VertexTombstone) {
		if err != nil {
			return nil, err
		}
		key := row.Key.Key
		want := c.vertexTombstones[key].floor()
		if overlay != nil {
			want, err = overlay.GetTombstone(ctx, key)
			if err != nil {
				return nil, err
			}
		} else if deadline, found := c.vertexTombstoneDeadlines.deadline(key); !found || !deadline.Equal(row.Floor.Expiration) {
			return nil, fmt.Errorf("%w: selected Vertex D4 differs from GraphOnly replay", graphstore.ErrInvalidRow)
		}
		if !want.Expiration.After(at) || !equalStoredVertexFloor(want, row.Floor) {
			return nil, fmt.Errorf("%w: selected Vertex D4 differs from GraphOnly replay", graphstore.ErrInvalidRow)
		}
		expectedD4--
		accounting.durableD4.count++
		oldest := accounting.durableD4.oldest
		if oldest.IsZero() || row.Floor.Expiration.Before(oldest) {
			accounting.durableD4.oldest = row.Floor.Expiration
		}
		accounting.d4Bytes += causalVertexDeadlineEntryBaseBytes + causalKeyPayloadBytes(key)
		countIdentity(key)
	}
	if expectedD4 != 0 {
		return nil, fmt.Errorf("%w: missing selected Vertex D4 from GraphOnly replay", graphstore.ErrInvalidRow)
	}
	liveD4 := func(key S) (bool, error) {
		if accounting.durableD4.count == 0 {
			return false, nil
		}
		_, found, err := recovery.GetFloor(graphstore.FloorKey[S]{Kind: graphstore.VertexTombstone, Key: key})
		return found, err
	}
	err := recovery.VisitVerticesWithBarriers(ctx, func(row graphstore.VertexEntry[S, T], hasD3 bool) error {
		if row.Vertex.HLC != (hlc.Timestamp{}) && !hasD3 {
			found, err := liveD4(row.Key)
			if err != nil {
				return err
			}
			if !found {
				countIdentity(row.Key)
			}
		}
		return restoreVertex(row)
	}, func(row graphstore.FloorEntry[S]) error {
		accounting.barriers++
		found, err := liveD4(row.Key.Key)
		if err != nil {
			return err
		}
		if !found {
			countIdentity(row.Key.Key)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return accounting, nil
}

// The marker now owns the selected D4 subset. The older heap is untouched
// before selection and can be pruned in place with no extra membership map.
func (c *GraphCache[S, T]) installReplayVertexCausalAccountingLocked(p *replayVertexCausalAccounting) {
	if p.durableD4.active {
		c.durableVertexTombstones = p.durableD4
		c.vertexTombstoneDeadlineBytes = p.d4Bytes
	}
	for c.vertexTombstoneDeadlines.Len() != 0 {
		oldest := c.vertexTombstoneDeadlines.entries[0]
		if oldest.deadline.After(p.at) {
			break
		}
		delete(c.vertexTombstones, oldest.key)
		c.updateVertexTombstoneDeadlineLocked(oldest.key, time.Time{}, false)
	}
	c.vertexBarrierCount = p.barriers
	c.vertexCausalIdentityCount = p.identities
	c.vertexCausalUsageBytes = p.identityBytes
	c.vertexCausalHighWater = max(c.vertexCausalHighWater, p.identities)
	c.updateVertexCausalBytesHighWaterLocked()
}

// Begin reserves the replay projection. A refused selector releases the
// reservation without changing it. Completion needs the exact selected cut.
func (p *GraphOnlyReplayVertexProjection[S, T]) Begin(graph *GraphCache[S, T], target *graphstore.Generation) (*SelectedStorageRebuild[S, T], error) {
	if p == nil || p.graph != graph || p.target != target || graph.publicationGate == nil {
		return nil, graphstore.ErrGenerationChanged
	}
	graph.mu.Lock()
	graph.publicationGate.Lock()
	graph.searchCommitMu.Lock()
	ownsCausalAccounting := !p.store.omitsPermanentIsolatedVertices || p.store.omitsFiniteIsolatedVertices || p.store.vertexFloorReplay != nil
	if graph.storage != p.store || graph.vertices != p.before || !p.store.graphSnapshotReplay || graph.hasPendingVertexAbsencesLocked() ||
		ownsCausalAccounting != (p.causal != nil) || p.store.edgeFloorReplay != p.edgeFloors ||
		p.contributions != nil && p.contributions.witness != graph.AppliedContributionTombstoneWitness() ||
		p.store.edgeFloorReplayStats.revision != p.edgeFloorRevision || graph.StorageError() != nil {
		graph.searchCommitMu.Unlock()
		graph.publicationGate.Unlock()
		graph.mu.Unlock()
		return nil, graphstore.ErrGenerationChanged
	}
	stage := &WholeStateInstall[S, T]{cache: graph, reuseStorageProjection: true}
	return &SelectedStorageRebuild[S, T]{stage: stage, target: target, replayVertices: p}, nil
}

func (p *GraphOnlyReplayVertexProjection[S, T]) complete(ctx context.Context, view *graphstore.ReadView, omitConnected bool) error {
	c := p.graph
	if p.durableEdgeBase {
		if !omitConnected || p.causal == nil || p.edgeCausal == nil || p.store.recoveryExpired {
			return graphstore.ErrGenerationChanged
		}
		topology, err := view.Rows().VerifyTopology(ctx)
		if err != nil {
			return err
		}
		if topology.Edges != uint64(c.edges.count())+uint64(p.store.unprojectedEdgeCount) {
			return fmt.Errorf("%w: selected replay Edge partition differs from the certified cut", graphstore.ErrInvalidRow)
		}
	} else if omitConnected && p.causal != nil && p.edgeCausal != nil && !p.store.recoveryExpired &&
		!p.store.hasDetachedReset.Load() && len(p.store.contributionEdgeRetirements) == 0 {
		var err error
		omitConnected, err = c.qualifiesRestoredConnectedTopology(view)
		if err != nil {
			return err
		}
	} else {
		omitConnected = false
	}
	// The exact selected pin outlives the applied replay descriptors. Release
	// both references before building the compact map so their backing storage
	// can be collected independently of the size of the selected projection.
	p.before = nil
	if p.store.omitsPermanentIsolatedVertices {
		c.vertices = cache.NewCache[S, T](c.defaultTTL)
		count := 0
		for row, err := range p.store.rows.LiveVertexRange(ctx, view.Rows(), "", "", nil, false, true, p.at) {
			if err != nil {
				return err
			}
			count++
			if p.durableEdgeBase {
				if row.Vertex.Expiration.IsZero() || p.store.requestsFiniteConnectedOmission {
					continue
				}
				degree, err := p.store.rows.GetTopologyDegree(view.Snapshot, view.Generation, row.Key)
				if err != nil {
					return err
				}
				if degree != (graphstore.TopologyDegree{}) {
					var zero T
					c.vertices.UpsertWithExpiration(row.Key, zero, row.Vertex.Expiration)
					c.vertices.ReleaseValue(row.Key)
				}
				continue
			}
			connected := !c.isolatedVertexLocked(row.Key)
			if connected && omitConnected && row.Vertex.Expiration.IsZero() {
				meta := graphstore.VertexMetadata{Expiration: row.Vertex.Expiration, HLC: row.Vertex.HLC}
				if _, err := readVertexPrimaryMatching(p.store.rows, view.Snapshot, view.Generation, row.Key, meta, true); err != nil {
					return err
				}
				if err := c.checkRestoredConnectedIncidence(ctx, view, row.Key); err != nil {
					return err
				}
				continue
			}
			if connected || !p.store.omitsFiniteIsolatedVertices && !row.Vertex.Expiration.IsZero() {
				key := c.dict.canonicalKey(row.Key)
				var zero T
				c.vertices.UpsertWithExpiration(key, zero, row.Vertex.Expiration)
				c.vertices.ReleaseValue(key)
			}
		}
		if count != p.vertexCount {
			return fmt.Errorf("%w: selected GraphOnly replay Vertex census changed", graphstore.ErrInvalidRow)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.storage.vertexCount = p.vertexCount
	if p.causal != nil {
		c.installReplayVertexCausalAccountingLocked(p.causal)
	}
	if p.edgeCausal != nil {
		c.installSelectedEdgeCausalAccountingLocked(p.edgeCausal)
	}
	if p.contributions != nil {
		c.durableContributionTombstones = p.contributions.stats
		c.edgeContributionTombstoneBytes = p.contributions.bytes
		c.contributionTombstonesPresent.Store(p.contributions.stats.count != 0)
	}
	c.gcSweepPlan = nil
	c.gcSweepPos = 0
	return c.StorageError()
}

// StoredSnapshotVertexReplay shares one committed base across live Snapshot
// frames. It is single-owner. The caller excludes competing graph publication
// until Close, and only this replay changes the applied graph in that interval.
// Replayed effects remain in the applied graph until generation publication.
type StoredSnapshotVertexReplay[S comparable, T any] struct {
	ctx   context.Context
	cache *GraphCache[S, T]
	store *storageResidency[S, T]
	view  *graphstore.ReadView
}

// BeginStoredSnapshotVertexReplay pins the cold portion of the applied graph
// after the serving owner has entered its checked Snapshot install boundary.
// An unbound cache returns nil and continues using its RAM replay methods.
func (c *GraphCache[S, T]) BeginStoredSnapshotVertexReplay(ctx context.Context) (*StoredSnapshotVertexReplay[S, T], error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := ctx.Err(); err != nil || c.storage == nil {
		return nil, err
	}
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	view, err := c.storage.read()
	if err != nil {
		return nil, c.storage.fence(err)
	}
	return &StoredSnapshotVertexReplay[S, T]{ctx: ctx, cache: c, store: c.storage, view: view}, nil
}

// Close releases the replay's pin before the publisher selects a generation.
func (r *StoredSnapshotVertexReplay[S, T]) Close() error {
	if r.view == nil {
		return nil
	}
	view := r.view
	r.view = nil
	if err := view.Close(); err != nil {
		return r.store.fence(err)
	}
	return nil
}

// PutTombstone applies the Snapshot Vertex using the same HLC and Search rules as RAM.
func (r *StoredSnapshotVertexReplay[S, T]) Put(key S, value T, expiration time.Time, stamp hlc.Timestamp) error {
	_, err := r.cache.putVertexWithExpirationHLC(key, value, expiration, stamp, func() (storedVertexBefore, error) { return r.beforeLocked(key) })
	return errors.Join(err, r.cache.StorageError())
}

// ApplyBarrier applies the Snapshot's permanent causal floor.
func (r *StoredSnapshotVertexReplay[S, T]) ApplyBarrier(key S, stamp hlc.Timestamp) error {
	_, err := r.cache.applyVertexCausalBarrierHLC(key, stamp, func() (storedVertexBefore, error) { return r.beforeLocked(key) })
	return errors.Join(err, r.cache.StorageError())
}

// ApplyTombstone applies the Snapshot's exact retained Delete deadline.
func (r *StoredSnapshotVertexReplay[S, T]) ApplyTombstone(key S, stamp hlc.Timestamp, expiration time.Time) error {
	err := r.cache.applySnapshotVertexTombstoneHLC(key, stamp, expiration, func() (storedVertexBefore, error) { return r.beforeLocked(key) })
	return errors.Join(err, r.cache.StorageError())
}

func (r *StoredSnapshotVertexReplay[S, T]) beforeLocked(key S) (storedVertexBefore, error) {
	if err := r.ctx.Err(); err != nil {
		return storedVertexBefore{}, err
	}
	if r.view == nil || r.cache.storage != r.store {
		return storedVertexBefore{}, graphstore.ErrGenerationChanged
	}
	if err := r.cache.StorageError(); err != nil {
		return storedVertexBefore{}, err
	}
	return r.cache.appliedVertexBeforeLocked(r.view, key, r.cache.appliedVertexSlotLocked(key), nil)
}

func (c *GraphCache[S, T]) vertexReplayStateLocked(key S, readBefore func() (storedVertexBefore, error)) (causalState, bool, error) {
	if c.hasEdgeFloorReplayLocked() && c.storage.edgeFloorReplayStats.durableBase {
		return causalState{}, false, graphstore.ErrGenerationChanged
	}
	if readBefore != nil {
		item, err := readBefore()
		return item.causalState(), item.coldClocked, err
	}
	before, err := c.appliedVertexPreimagesLocked(context.Background(), []S{key})
	return c.vertexStateAtCut(key, before), before[key].coldClocked, err
}
