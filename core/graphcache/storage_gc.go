package graphcache

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/tarp"
)

// During serving, only identities changed by the in-memory sweep need a
// durable transition. Startup uses the bounded physical scan.
type storageSweep[S comparable] struct {
	vertices []S
	edges    []EdgeKey[S]
	floors   []graphstore.FloorKey[S]
}

type storageStructuralCursor[S comparable] struct {
	generation uint64
	after      graphstore.EdgeKey[S]
	hasAfter   bool
	remaining  int
	probe      structuralSourceRetirementProbe[S]
	rotation   structuralSourceRetirementRotation[S]
}

type structuralSourceRetirementRotation[S comparable] struct {
	generation uint64
	after      graphstore.EdgeKey[S]
	nominated  bool
}

type structuralSourceRetirementProbe[S comparable] struct {
	active   bool
	ready    bool
	dangling bool
	entry    graphstore.EdgeEntry[S]
	cursor   graphstore.EdgeSourceRetirementCursor[S]
}

const (
	onlineExpiryTurnPages     = 4
	onlineExpiryTurnTime      = 5 * time.Millisecond
	onlineExpiryYield         = time.Millisecond
	structuralExpiryTurnEdges = 128
	structuralExpiryTurnBytes = 1 << 20
)

var errStructuralTurnFull = errors.New("graphcache: structural expiry discovery turn full")

type onlineStorageExpiry struct {
	at                time.Time
	cursor            graphstore.ExpiryCursor
	duration          time.Duration
	vertices, edges   int
	vertexHLCBefore   int
	structuralStarted bool
	stats             GCSweepStats
}

func (s *onlineStorageExpiry) advance(next graphstore.ExpiryCursor) {
	if s.cursor.Generation() != next.Generation() {
		s.structuralStarted = false
		s.stats.ScannedTails = 0
	}
	s.cursor = next
}

type onlineStorageGCResult struct {
	vertices, edges, dangling int
	duration                  time.Duration
	more                      bool
}

type storageMaintenance struct {
	run              func(func() error) error
	ownsSettledGraph bool
}

type storedEdgeRetirement[S comparable] struct {
	key                EdgeKey[S]
	causal             edgeCausalOverlay
	projection         *weight
	settledUnprojected bool
}

type onlineExpiryProjection[S comparable] struct {
	omittedVertices int
	sources         storedSourceExpiryPlan[S]
	edgeRetirements []storedEdgeRetirement[S]
	topology        terminalEdgeTopology[S]
	endpointRelease maintenanceEndpointRelease[S]
	edgeDeadlines   []storedEdgeDeadlineExpiry[S]
}

func (c *GraphCache[S, T]) hasPendingOnlineExpiry() bool {
	if c.storage == nil {
		return false
	}
	c.storage.onlineExpiryMu.Lock()
	defer c.storage.onlineExpiryMu.Unlock()
	return c.storage.onlineExpiry != nil
}

type structuralEdgeExpiry uint8

const (
	structuralEdgeLive structuralEdgeExpiry = iota
	structuralEdgeZero
	structuralEdgeDangling
	structuralEdgeDeferred
	structuralEdgeNeedsProbe
	structuralEdgeNeedsDanglingProbe
)

// CompleteStorageRecovery makes observed expiry durable in bounded chunks
// and prepares the incoming Edge projection before serving.
func (c *GraphCache[S, T]) CompleteStorageRecovery(ctx context.Context) error {
	if c.storage == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.StorageError(); err != nil {
		return err
	}
	if c.hasPendingVertexAbsencesLocked() {
		return ErrStoredVertexAbsencePending
	}
	if c.storage.recoveryExpired {
		if err := c.reclaimStartupExpiryLocked(ctx); err != nil {
			return c.onlineStorageError(ctx, err)
		}
		if err := c.StorageError(); err != nil {
			return err
		}
		c.storage.recoveryExpired = false
		c.storage.recoveryVertexFloorsPending = false
	}
	if err := c.storage.rows.EnsureIncomingEdgeIndex(ctx, c.storage.db); err != nil {
		return err
	}
	if !c.storage.sourceOrderVerified.Load() {
		if err := c.storage.rows.EnsureSourceOrder(ctx, c.storage.db); err != nil {
			return err
		}
		c.storage.sourceOrderVerified.Store(true)
	}
	if err := c.storage.db.EnsureTopologyStats(ctx); err != nil {
		return err
	}
	if err := c.finishStartupEdgeFloorRecoveryLocked(ctx); err != nil {
		return c.onlineStorageError(ctx, err)
	}
	c.storage.topologyRequired = true
	return nil
}

func (c *GraphCache[S, T]) installStartupExpiryLocked(effects graphstore.ExpiryEffects[S]) {
	retirements, err := c.planEdgeRetirementsLocked(effects.Edges, nil)
	if err != nil {
		_ = c.storage.fence(err)
		return
	}
	if err := c.installEdgeExpiryEffectsLocked(retirements, nil, nil); err != nil {
		_ = c.storage.fence(err)
		return
	}
	if !c.storage.recoveryVertexFloorsPending {
		return
	}
	for _, v := range effects.Vertices {
		// Startup already excluded the elapsed payload and any elapsed D4.
		// A previously retained D3 or live D4 may already own the identity.
		if v.BarrierBefore != v.BarrierAfter {
			c.installSettledVertexBarrierLocked(c.dict.canonicalKey(v.Key), v.BarrierBefore, v.BarrierAfter, false)
		}
	}
}

// SetStorageMaintenance installs the serving owner's publication gate before
// Watch. Serialize every graph publication through this gate and admit a GC
// writer only when all applied graph edits are acknowledged. Standalone users
// serialize their mutations themselves.
func (c *GraphCache[S, T]) SetStorageMaintenance(gate func(func() error) error) {
	if c.storage != nil {
		c.hookMu.Lock()
		defer c.hookMu.Unlock()
		c.storage.maintenance = gate
	}
}

func (c *GraphCache[S, T]) bindStorageGCHooks() {
	c.edges.onPruned = func(tailID, headID vertexID) {
		tail, tok := c.edges.resolveID(tailID)
		head, hok := c.edges.resolveID(headID)
		if tok && hok {
			c.storage.pending.edges = append(c.storage.pending.edges, EdgeKey[S]{Tail: tail, Head: head})
		}
	}
}

func (c *GraphCache[S, T]) flushStorage(ctx context.Context, now time.Time) error {
	if err := c.StorageError(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	work := c.storage.pending
	apply := func(keys StorageKeys[S], floors []graphstore.FloorKey[S]) error {
		for _, key := range keys.Edges {
			// Materialize just the affected bucket so expired sources are
			// dropped from its postimage by the same fold as the live cache.
			if bucket := c.edges.bucket(key.Tail, key.Head); bucket != nil {
				bucket.mu.Lock()
				loaded := bucket.editLocked(now, c.edges.edgeReader(key.Tail, key.Head).load)
				if loaded {
					bucket.flushLockedAt(now)
				}
				bucket.mu.Unlock()
				if !loaded {
					return c.StorageError()
				}
			}
		}
		var expiredFloors []graphstore.FloorExpiry[S]
		prepare := func(gen uint64, snap *tarp.Snapshot, b graphstore.Writer) error {
			expiredFloors = expiredFloors[:0]
			if err := c.storeRowsLocked(ctx, c.storage.rows, snap, b, gen, keys); err != nil {
				return err
			}
			var reclaimedDeadline time.Time
			for _, key := range keys.Vertices {
				vertex, found, err := c.storage.rows.GetVertexMetadata(snap, gen, key)
				if err != nil {
					return err
				}
				if found && !vertex.Expiration.After(now) && vertex.Expiration.After(reclaimedDeadline) {
					reclaimedDeadline = vertex.Expiration
				}
			}
			if !reclaimedDeadline.IsZero() {
				if err := graphstore.StageVertexExpiryWatermark(ctx, snap, b, gen, reclaimedDeadline); err != nil {
					return err
				}
			}
			for _, k := range floors {
				effect, deleted, err := c.storage.rows.StageExpiredFloor(snap, b, gen, k, now)
				if err != nil {
					return err
				}
				if deleted {
					expiredFloors = append(expiredFloors, effect)
				}
			}
			return c.storage.rows.StageRetiredD4(ctx, snap, b, gen, expiredFloors)
		}
		expected := c.AppliedTombstoneWitnesses()
		var published graphstore.TombstoneWitnesses
		var err error
		if expected.Certified() {
			published, err = c.storage.db.UpdateRowsWithTombstoneWitnesses(ctx, prepare, nil, expected)
		} else {
			err = c.storage.db.UpdateRows(ctx, prepare)
		}
		if err != nil {
			return c.storage.fence(err)
		}
		c.releasePublishedVerticesLocked(keys.Vertices)
		c.acknowledgeVertexFloorEditsLocked(keys.Vertices, nil)
		keys.Vertices = nil
		c.StoragePublished(keys)
		for _, effect := range expiredFloors {
			if effect.Key.Kind != graphstore.VertexTombstone {
				continue
			}
			c.installExpiryFloorLocked(effect, false)
		}
		if err := c.StorageVertexTombstonesPublished(expected.Vertex, published.Vertex); err != nil {
			return err
		}
		if err := c.StorageEdgeTombstonesPublished(expected.Edge, published.Edge); err != nil {
			return err
		}
		if err := c.acknowledgeContributionWitness(expected.Contribution, published.Contribution); err != nil {
			return err
		}
		return c.refreshDurableVertexTombstoneAfterExpiryLocked(expiredFloors)
	}
	for group := range slices.Chunk(work.vertices, 128) {
		if err := apply(StorageKeys[S]{Vertices: group}, nil); err != nil {
			return err
		}
	}
	for group := range slices.Chunk(work.edges, 128) {
		if err := apply(StorageKeys[S]{Edges: group}, nil); err != nil {
			return err
		}
	}
	for group := range slices.Chunk(work.floors, 128) {
		if err := apply(StorageKeys[S]{}, group); err != nil {
			return err
		}
	}
	const floorChunkRows = 128
	var vertexFloors []graphstore.FloorKey[S]
	if err := c.rangeVertexTombstoneDeadlinesLocked(ctx, nil, func(key S, deadline time.Time) error {
		if cache.IsLiveAt(deadline, now) {
			return ctx.Err()
		}
		vertexFloors = append(vertexFloors, graphstore.FloorKey[S]{Kind: graphstore.VertexTombstone, Key: key})
		if len(vertexFloors) == floorChunkRows {
			err := apply(StorageKeys[S]{}, vertexFloors)
			vertexFloors = vertexFloors[:0]
			return err
		}
		return ctx.Err()
	}); err != nil {
		return err
	}
	if len(vertexFloors) != 0 {
		if err := apply(StorageKeys[S]{}, vertexFloors); err != nil {
			return err
		}
	}
	c.storage.pending = storageSweep[S]{}
	return nil
}

// reclaimOnlineStorageTurn scans a bounded number of physical pages and keeps
// only the next safe cursor between turns. A foreground mutation may run
// between any two commits. Every descriptor acknowledges the completed writer
// cut before the next writer can enter.
func (c *GraphCache[S, T]) reclaimOnlineStorageTurn(ctx context.Context, maintenance storageMaintenance, now time.Time, pages int) (result onlineStorageGCResult, err error) {
	storage := c.storage
	storage.onlineExpiryMu.Lock()
	defer storage.onlineExpiryMu.Unlock()
	if err := ctx.Err(); err != nil {
		return result, err
	}
	sweep := storage.onlineExpiry
	// Persisted deadlines use wall time. Drop the monotonic reading so a
	// later turn can detect wall-clock rollback before expiring any more rows.
	now = now.Round(0)
	if sweep == nil {
		c.mu.Lock()
		vertexHLCBefore := len(c.vertexHLC)
		c.vertexHLCHighWater = max(c.vertexHLCHighWater, vertexHLCBefore)
		c.mu.Unlock()
		sweep = &onlineStorageExpiry{at: now, cursor: graphstore.NewOnlineExpiryCursor(), vertexHLCBefore: vertexHLCBefore}
		storage.onlineExpiry = sweep
	} else if now.Before(sweep.at) {
		sweep.at = now
		sweep.advance(graphstore.NewOnlineExpiryCursor())
		c.mu.Lock()
		storage.structuralCursor = storageStructuralCursor[S]{}
		c.mu.Unlock()
	}
	start := time.Now()
	deadline := start.Add(onlineExpiryTurnTime)
	defer func() {
		sweep.duration += time.Since(start)
		result.duration = sweep.duration
	}()
	for page := 0; page < pages && (page == 0 || time.Now().Before(deadline)); page++ {
		plan, err := storage.rows.DiscoverExpiryChunkUntil(ctx, storage.db, sweep.at, sweep.cursor, deadline)
		if err != nil {
			return result, c.onlineStorageError(ctx, err)
		}
		if !plan.Pending() {
			next := plan.Next()
			if sweep.cursor.Done() && next.Done() {
				// Discovery checked the primary completion against the
				// active generation. Continue structural work at this cut.
				result, err := c.finishOnlineStorageSweep(ctx, maintenance, sweep)
				if !result.more {
					storage.onlineExpiry = nil
				}
				return result, err
			}
			sweep.advance(next)
			if next.Done() {
				break
			}
			continue
		}
		err = maintenance.run(func() error {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.publicationGate != nil {
				c.publicationGate.Lock()
				defer c.publicationGate.Unlock()
			}
			if c.searchIndex != nil {
				c.searchCommitMu.Lock()
				defer c.searchCommitMu.Unlock()
			}
			if fault := c.StorageError(); fault != nil {
				return fault
			}
			expected := c.AppliedTombstoneWitnesses()
			var projection onlineExpiryProjection[S]
			check := func(gen uint64, snap *tarp.Snapshot, effects graphstore.ExpiryEffects[S]) (err error) {
				projection, err = c.checkOnlineExpiryEffectsLocked(ctx, snap, gen, effects, maintenance.ownsSettledGraph)
				return err
			}
			next, effects, published, err := storage.rows.ReclaimExpiredChunkChecked(ctx, storage.db, sweep.at, plan, expected, check)
			if err != nil {
				return c.onlineStorageError(ctx, err)
			}
			removedEdges, err := c.installExpiryEffectsLocked(effects, projection)
			if err != nil {
				return c.storage.fence(err)
			}
			if err := c.StorageVertexTombstonesPublished(expected.Vertex, published.Vertex); err != nil {
				return err
			}
			if err := c.acknowledgeContributionWitness(expected.Contribution, published.Contribution); err != nil {
				return err
			}
			if err := c.acknowledgeOnlineEdgeDeadlineExpiry(expected.Edge, published.Edge, projection.edgeDeadlines); err != nil {
				return err
			}
			if err := c.refreshDurableVertexTombstoneAfterExpiryLocked(effects.Floors); err != nil {
				return err
			}
			if err := c.refreshContributionMinimumAfterExpiryLocked(effects.Floors); err != nil {
				return err
			}
			sweep.vertices += len(effects.Vertices)
			sweep.edges += removedEdges
			sweep.stats.ExpiredContributions += len(effects.Sources)
			sweep.advance(next)
			return nil
		})
		if err != nil {
			return result, err
		}
		if sweep.cursor.Done() {
			break
		}
	}
	result.more = true
	return result, nil
}

func (c *GraphCache[S, T]) finishOnlineStorageSweep(ctx context.Context, maintenance storageMaintenance, sweep *onlineStorageExpiry) (onlineStorageGCResult, error) {
	if !sweep.structuralStarted && sweep.vertices > 0 {
		c.mu.RLock()
		index := c.searchIndex
		c.mu.RUnlock()
		if index != nil && index.Health() != search.IndexHealthy {
			_ = c.RebuildSearchIndex()
		}
	}
	sweep.structuralStarted = true
	zero, dangling, more, err := c.reclaimStoredStructuralEdges(ctx, maintenance, sweep.at, &sweep.stats)
	sweep.stats.ZeroRemoved += zero
	sweep.stats.DanglingRemoved += dangling
	if err != nil || more {
		return onlineStorageGCResult{more: more}, err
	}
	c.mu.Lock()
	c.shrinkVertexHLCLocked(sweep.vertexHLCBefore)
	c.vertexTombstoneDeadlines.shrink()
	if !c.storage.omitsSettledEdgeTombstoneDeadlines {
		c.edgeTombstoneDeadlines.shrink()
	}
	c.edgeContributionTombstones.shrink()
	sweep.stats.ZeroRemoved += sweep.edges
	c.gcLastSweep = sweep.stats
	c.mu.Unlock()
	return onlineStorageGCResult{vertices: sweep.vertices, edges: sweep.stats.ZeroRemoved, dangling: sweep.stats.DanglingRemoved}, err
}

func (c *GraphCache[S, T]) refreshDurableVertexTombstoneAfterExpiryLocked(expired []graphstore.FloorExpiry[S]) error {
	if !c.durableVertexTombstones.active {
		return nil
	}
	for _, effect := range expired {
		if effect.Key.Kind == graphstore.VertexTombstone && effect.Floor.Expiration.Equal(c.durableVertexTombstones.oldest) {
			if err := c.refreshDurableVertexTombstoneOldestLocked(); err != nil {
				return c.storage.fence(err)
			}
			return nil
		}
	}
	return nil
}

// The ordinary TTL pass above can remove an individual Source. Structural
// deletion removes the header and every surviving Source of one Edge together.
// Discover that work on a read cut and repeat the exact predicate on the writer
// cut so a resurrected endpoint saves the whole bucket. Discovery can
// also keep one partial anonymous Source fold while it scans later Edges.
// A revision change defers a partial fold to a later sweep. A finished
// proof lets the writer retire a large bucket using a bounded debt record.
func (c *GraphCache[S, T]) reclaimStoredStructuralEdges(ctx context.Context, maintenance storageMaintenance, now time.Time, stats *GCSweepStats) (zero, dangling int, more bool, err error) {
	c.mu.RLock()
	cursor := c.storage.structuralCursor
	budget, retainDangling := c.gcEdgeBudget, c.retainDanglingEdgeHistory
	c.mu.RUnlock()
	tail, haveTail := cursor.after.Tail, cursor.hasAfter && stats.ScannedTails > 0
	advance := func(key graphstore.EdgeKey[S]) {
		if !haveTail || key.Tail != tail {
			tail, haveTail = key.Tail, true
			stats.ScannedTails++
			cursor.remaining = max(0, cursor.remaining-1)
		}
		stats.ScannedEdges++
		cursor.after, cursor.hasAfter = key, true
	}
	saveCursor := func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.gcEdgeBudget == budget {
			c.storage.structuralCursor = cursor
			stats.BacklogTails = cursor.remaining
		}
	}
	interrupted := func(err error) (int, int, bool, error) {
		if c.StorageError() != nil {
			return zero, dangling, false, err
		}
		saveCursor()
		return zero, dangling, true, err
	}
	started := time.Now()
	visited := 0
	remaining := structuralExpiryTurnBytes
	admit := func(bytes int, first bool) error {
		if !first && (bytes > remaining || time.Since(started) >= onlineExpiryTurnTime) {
			return errStructuralTurnFull
		}
		remaining -= bytes
		return nil
	}
	admitHeader := func(bytes int) error {
		if visited >= structuralExpiryTurnEdges {
			return errStructuralTurnFull
		}
		return admit(bytes, visited == 0)
	}
	admitSource := func(bytes int) error {
		// The first Edge can finish its bounded probe, even when wide.
		// A later Edge that yields restarts its fold on the next turn.
		return admit(bytes, visited == 1)
	}
	pageScanned := false
	for {
		var pending, paused, budgetReached bool
		var candidate graphstore.EdgeKey[S]
		var sourceProof *graphstore.EdgeSourceRetirementCursor[S]
		before, beforeStats := cursor, *stats
		err := c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
			gen, snap := view.Generation, view.Snapshot
			if gen != cursor.generation {
				if cursor.probe.active {
					stats.DeferredStructuralEdges++
				}
				rotation := cursor.rotation
				if rotation.generation != gen {
					rotation = structuralSourceRetirementRotation[S]{}
				}
				cursor = storageStructuralCursor[S]{generation: gen, rotation: rotation}
				if budget > 0 {
					remaining, err := c.structuralTailCount(snap, gen)
					if err != nil {
						return err
					}
					cursor.remaining = remaining
				}
				haveTail = false
				stats.ScannedTails = 0
			}
			if cursor.probe.ready && !pageScanned {
				pageScanned = true
				probe := &cursor.probe
				key := probe.entry.Key
				header, found, err := c.storage.rows.GetEdge(snap, gen, key)
				if err != nil {
					return err
				}
				if !found {
					*probe = structuralSourceRetirementProbe[S]{}
				} else if header != probe.entry.Edge {
					*probe = structuralSourceRetirementProbe[S]{}
					stats.DeferredStructuralEdges++
				} else {
					scan := c.storage.rows.ScanEdgeSourceRetirementPage
					if probe.dangling {
						scan = c.storage.rows.ScanDanglingEdgeSourceRetirementPage
					}
					reclaim, more, err := scan(ctx, view, probe.entry, now, &probe.cursor)
					if errors.Is(err, graphstore.ErrGenerationChanged) {
						stats.DeferredStructuralEdges++
					} else if err != nil {
						return err
					}
					if reclaim {
						proof := probe.cursor
						sourceProof = &proof
						candidate, pending = key, true
						return nil
					}
					if !more {
						*probe = structuralSourceRetirementProbe[S]{}
					}
				}
			}
			var after *graphstore.EdgeKey[S]
			if cursor.hasAfter {
				after = &cursor.after
			}
			for entry, err := range c.storage.rows.EdgeHeadersAfterWithReadAdmission(ctx, view.Rows(), after, admitHeader) {
				if errors.Is(err, errStructuralTurnFull) {
					paused = true
					return nil
				}
				if err != nil {
					return err
				}
				if (!haveTail || entry.Key.Tail != tail) && budget > 0 && stats.ScannedTails >= budget {
					budgetReached = true
					return nil
				}
				visited++
				reason, err := c.storedStructuralReason(ctx, snap, gen, entry, now, retainDangling, maintenance.ownsSettledGraph, nil, admitSource)
				if errors.Is(err, errStructuralTurnFull) {
					paused = true
					return nil
				}
				if err != nil {
					return err
				}
				if reason == structuralEdgeZero || reason == structuralEdgeDangling {
					// Save progress only up to the unselected writer candidate.
					candidate, pending = entry.Key, true
					return nil
				}
				advance(entry.Key)
				switch reason {
				case structuralEdgeNeedsProbe, structuralEdgeNeedsDanglingProbe:
					if cursor.probe.active || pageScanned {
						stats.DeferredStructuralEdges++
						continue
					}
					if cursor.rotation.generation != 0 {
						after, err := c.storage.rows.EdgeKeyFollows(gen, entry.Key, cursor.rotation.after)
						if err != nil {
							return err
						}
						if !after {
							stats.DeferredStructuralEdges++
							continue
						}
					}
					// Continue ordinary candidates before borrowing this
					// bucket's first Source page on the next turn.
					cursor.probe = structuralSourceRetirementProbe[S]{
						active: true, dangling: reason == structuralEdgeNeedsDanglingProbe, entry: entry,
					}
					cursor.rotation = structuralSourceRetirementRotation[S]{generation: gen, after: entry.Key, nominated: true}
					pageScanned = true
				case structuralEdgeDeferred:
					stats.DeferredStructuralEdges++
				}
			}
			return nil
		})
		if err != nil {
			cursor, *stats = before, beforeStats
			return interrupted(c.onlineStorageError(ctx, err))
		}
		if !pending {
			// Later small candidates get their normal turn before the
			// probe fixes a revision. Their own commits cannot then
			// invalidate an otherwise quiescent anonymous bucket.
			if cursor.probe.active && !paused {
				cursor.probe.ready = true
			}
			more := paused || cursor.probe.active
			if !more && !budgetReached {
				rotation := cursor.rotation
				if !rotation.nominated {
					// There are no more anonymous candidates after the
					// previous nomination. Wrap on the next sweep.
					rotation = structuralSourceRetirementRotation[S]{}
				}
				rotation.nominated = false
				cursor = storageStructuralCursor[S]{rotation: rotation}
			}
			saveCursor()
			return zero, dangling, more, nil
		}
		var reason structuralEdgeExpiry
		err = maintenance.run(func() error {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.publicationGate != nil {
				c.publicationGate.Lock()
				defer c.publicationGate.Unlock()
			}
			if fault := c.StorageError(); fault != nil {
				return fault
			}
			var err error
			reason, err = c.pruneStoredStructuralEdge(ctx, cursor.generation, candidate, now, maintenance.ownsSettledGraph, sourceProof)
			return err
		})
		if err != nil {
			return interrupted(err)
		}
		if sourceProof != nil {
			cursor.probe = structuralSourceRetirementProbe[S]{}
		} else {
			advance(candidate)
		}
		switch reason {
		case structuralEdgeZero:
			zero++
		case structuralEdgeDangling:
			dangling++
		case structuralEdgeDeferred:
			stats.DeferredStructuralEdges++
		}
	}
}

func (c *GraphCache[S, T]) structuralTailCount(snap *tarp.Snapshot, gen uint64) (int, error) {
	stats, ready, err := c.storage.rows.GetTopologyStats(snap, gen)
	if err != nil {
		return 0, err
	}
	if ready {
		if stats.NonemptyTails > math.MaxInt {
			return 0, fmt.Errorf("%w: retained Edge tail count overflow", graphstore.ErrInvalidRow)
		}
		return int(stats.NonemptyTails), nil
	}
	// Standalone recovery can still have a complete resident projection of an
	// older generation, for which the physical census has not been prepared.
	c.mu.RLock()
	defer c.mu.RUnlock()
	c.edges.mu.RLock()
	defer c.edges.mu.RUnlock()
	return len(c.edges.tf), nil
}

// When writer is present, stage the Source deletions for the exact predicate
// on that cut. The caller still owns the header, topology and floor effects.
func (c *GraphCache[S, T]) storedStructuralReason(ctx context.Context, snap *tarp.Snapshot, gen uint64, entry graphstore.EdgeEntry[S], now time.Time, retainDangling, ownsSettledGraph bool, writer graphstore.Writer, admit func(int) error) (structuralEdgeExpiry, error) {
	var zero, known bool
	if writer == nil {
		c.mu.RLock()
		w := c.edges.bucket(entry.Key.Tail, entry.Key.Head)
		c.mu.RUnlock()
		if w != nil {
			w.mu.Lock()
			known = w.cold && w.changes == nil && !w.storedSummaryInvalid && (w.fold.Earliest.IsZero() || now.Before(w.fold.Earliest))
			zero = w.fold.Reclaimable()
			w.mu.Unlock()
		}
	}
	rows := c.storage.rows
	if ownsSettledGraph && c.storage.sourceOrderVerified.Load() && (!retainDangling || !known) {
		if !retainDangling {
			live, err := rows.EdgeEndpointsLiveAt(ctx, snap, gen, entry.Key, now)
			if err != nil {
				return structuralEdgeLive, err
			}
			if !live {
				zero, deferred, err := rows.CheckBoundedDanglingEdgeSourceRetirement(ctx, snap, gen, entry, now, writer, admit)
				if err != nil {
					return structuralEdgeLive, err
				}
				switch {
				case !deferred && zero:
					return structuralEdgeZero, nil
				case !deferred:
					return structuralEdgeDangling, nil
				case writer == nil:
					return structuralEdgeNeedsDanglingProbe, nil
				default:
					return structuralEdgeDeferred, nil
				}
			}
		}
		zero, deferred, err := rows.CheckBoundedEdgeSourceRetirement(ctx, snap, gen, entry, now, writer, admit)
		if err != nil {
			return structuralEdgeLive, err
		}
		if !deferred {
			if zero {
				return structuralEdgeZero, nil
			}
			return structuralEdgeLive, nil
		}
		// A bucket may have grown since discovery. Its writer recheck
		// stays bounded; a later sweep can prepare the full Source proof.
		// Source expiry can shrink oversized buckets without local rows.
		if writer != nil || entry.Edge.LastOrdinal == 0 {
			return structuralEdgeDeferred, nil
		}
		hasLocal, err := rows.HasLocalEdgeSources(ctx, snap, gen, entry.Key, admit)
		if err != nil {
			return structuralEdgeLive, err
		}
		if !hasLocal {
			return structuralEdgeDeferred, nil
		}
		return structuralEdgeNeedsProbe, nil
	}
	if !known {
		var err error
		zero, err = c.storage.rows.EdgeSourcesReclaimable(ctx, snap, gen, entry, now, retainDangling)
		if err != nil {
			return structuralEdgeLive, err
		}
	}
	reason := structuralEdgeLive
	if zero {
		reason = structuralEdgeZero
	} else if !retainDangling {
		for _, endpoint := range [...]S{entry.Key.Tail, entry.Key.Head} {
			meta, found, err := c.storage.rows.GetVertexMetadata(snap, gen, endpoint)
			if err != nil {
				return structuralEdgeLive, err
			}
			if !found || !cache.IsLiveAt(meta.Expiration, now) {
				reason = structuralEdgeDangling
				break
			}
		}
	}
	if reason != structuralEdgeLive && writer != nil {
		if err := c.storage.rows.DeleteSources(ctx, snap, writer, gen, entry.Key); err != nil {
			return structuralEdgeLive, err
		}
	}
	return reason, nil
}

// Caller owns the publication gate and c.mu.
func (c *GraphCache[S, T]) pruneStoredStructuralEdge(ctx context.Context, generation uint64, key graphstore.EdgeKey[S], now time.Time, ownsSettledGraph bool, sourceProof *graphstore.EdgeSourceRetirementCursor[S]) (structuralEdgeExpiry, error) {
	var reason structuralEdgeExpiry
	var retirement storedEdgeRetirement[S]
	var topology terminalEdgeTopology[S]
	var endpointRelease maintenanceEndpointRelease[S]
	rows := c.storage.rows
	sampleWriterTime := sourceProof != nil
	prepare := func(gen uint64, snap *tarp.Snapshot, b graphstore.Writer) error {
		reason, topology, endpointRelease = structuralEdgeLive, nil, maintenanceEndpointRelease[S]{}
		if gen != generation {
			return nil
		}
		if sampleWriterTime {
			// A row-run retry on the same writer cut retains this sample.
			now, sampleWriterTime = c.applicationTime().Round(0), false
		}
		edge, found, err := rows.GetEdge(snap, gen, key)
		if err != nil || !found {
			return err
		}
		entry := graphstore.EdgeEntry[S]{Key: key, Edge: edge}
		if sourceProof != nil {
			reused, err := rows.StageProvenEdgeSourceRetirement(ctx, c.storage.db, snap, b, gen, entry, now, sourceProof)
			if err != nil {
				return err
			}
			if !reused {
				// A large bucket must be re-proved on a later turn. Neither
				// clock drift nor a busy retirement slot expands writer work.
				reason = structuralEdgeDeferred
				return nil
			}
			if sourceProof.ReclaimableByWeight() {
				reason = structuralEdgeZero
			} else {
				reason = structuralEdgeDangling
			}
		}
		if reason == structuralEdgeLive {
			reason, err = c.storedStructuralReason(ctx, snap, gen, entry, now, c.retainDanglingEdgeHistory, ownsSettledGraph, b, nil)
		}
		if err != nil || reason == structuralEdgeLive || reason == structuralEdgeDeferred {
			return err
		}
		effect, err := rows.StageEdgeRetirement(ctx, snap, b, gen, key, edge)
		if err != nil {
			return err
		}
		lookup := c.settledWriterEdgeHeaderLookupLocked(ctx, snap, gen)
		retirement, err = c.planEdgeRetirementLocked(effect, false, lookup)
		if err != nil || !retirement.causal.before.present && c.storage.contributionEdgeRetirements[retirement.key].endpointRelease == 0 {
			return err
		}
		terminal := slices.Values([]graphstore.EdgeKey[S]{key})
		topology, err = c.readTerminalEdgeTopology(ctx, snap, gen, terminal)
		if err != nil {
			return err
		}
		endpointRelease, err = c.planMaintenanceEndpointReleaseLocked(ctx, snap, gen, topology, []storedEdgeRetirement[S]{retirement}, ownsSettledGraph)
		return err
	}
	expected := c.appliedEdgeTombstoneWitness()
	var published graphstore.TombstoneWitnesses
	var err error
	if expected.Certified() {
		published, err = c.storage.db.UpdateRowsWithTombstoneWitnesses(ctx, prepare, nil, graphstore.TombstoneWitnesses{Edge: expected})
	} else {
		err = c.storage.db.UpdateRows(ctx, prepare)
	}
	if err != nil {
		return structuralEdgeLive, c.onlineStorageError(ctx, err)
	}
	if reason == structuralEdgeZero || reason == structuralEdgeDangling {
		if err := c.installEdgeExpiryLocked(retirement); err != nil {
			return structuralEdgeLive, c.storage.fence(err)
		}
		if endpointRelease.endpoints != nil {
			c.releaseMaintenanceEndpointsLocked(endpointRelease.endpoints)
			if err := c.installMaintenanceEndpointHandoffsLocked(endpointRelease.handoffs); err != nil {
				return structuralEdgeLive, c.storage.fence(err)
			}
		} else if retirement.causal.before.present {
			for _, endpoint := range [...]S{key.Tail, key.Head} {
				if topology.permitsRetiringEndpoint(endpoint) {
					c.retireIsolatedStoredEndpointLocked(endpoint)
				}
			}
		}
	}
	if err := c.StorageEdgeTombstonesPublished(expected, published.Edge); err != nil {
		return structuralEdgeLive, err
	}
	return reason, nil
}

func (c *GraphCache[S, T]) onlineStorageError(ctx context.Context, err error) error {
	var op *tarp.OpError
	if errors.Is(err, tarp.ErrUnhealthy) || errors.Is(err, tarp.ErrCommitUncertain) ||
		errors.As(err, &op) && op.Outcome != tarp.NotApplied {
		return c.storage.fence(err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
		return err
	}
	// A definitely rejected maintenance write leaves the selected rows
	// intact. Retry on the next tick after compaction or space pressure.
	if errors.Is(err, graphstore.ErrSourceRetirementPending) || errors.Is(err, graphstore.ErrSourceRetirementStagedLimit) ||
		op != nil && (errors.Is(err, tarp.ErrBusy) || errors.Is(err, tarp.ErrNoSpace) ||
			errors.Is(err, scratch.ErrVolumeBudget) || errors.Is(err, graphstore.ErrRowRunScratchBudget)) {
		return err
	}
	return c.storage.fence(err)
}

// installExpiryEffectsLocked is called only after a durable chunk commits
// under the serving maintenance gate, which excludes unpublished effects.
func (c *GraphCache[S, T]) installExpiryEffectsLocked(effects graphstore.ExpiryEffects[S], projection onlineExpiryProjection[S]) (int, error) {
	if len(projection.edgeRetirements) != len(effects.Edges) || projection.sources.count != len(effects.Sources) {
		return 0, fmt.Errorf("%w: selected expiry chunk lost its retirement proof", graphstore.ErrInvalidRow)
	}
	if len(effects.Vertices) != 0 {
		c.storage.vertexCount -= projection.omittedVertices
	}
	for _, v := range effects.Vertices {
		c.deleteVertexLocked(v.Key)
		// A nonzero watermark in the exact reclaimed preimage already
		// owns a causal identity. Moving it to a permanent floor leaves
		// the scalar unchanged even without a resident watermark entry.
		c.installSettledVertexBarrierLocked(v.Key, v.BarrierBefore, v.BarrierAfter, true)
		delete(c.vertexHLC, v.Key)
	}
	if err := c.installStoredSourceExpiryLocked(projection.sources); err != nil {
		return 0, err
	}
	if err := c.installEdgeExpiryEffectsLocked(projection.edgeRetirements, projection.topology, projection.endpointRelease.endpoints); err != nil {
		return 0, err
	}
	if err := c.installMaintenanceEndpointHandoffsLocked(projection.endpointRelease.handoffs); err != nil {
		return 0, err
	}
	if err := c.installOnlineExpiryFloorsLocked(effects.Floors, projection.edgeDeadlines); err != nil {
		return 0, err
	}
	return len(projection.edgeRetirements), nil
}

// Verify the applied census before the selected writer removes the expired
// rows. Startup excludes elapsed rows before counting them and uses its own
// expiry installer.
func (c *GraphCache[S, T]) countOmittedVertexExpiryLocked(
	ctx context.Context, snap *tarp.Snapshot, gen uint64, effects []graphstore.VertexExpiryEffect[S],
) (int, error) {
	if !c.storage.readsOmittedVertexSlots() || c.storage.expectedGeneration != 0 ||
		c.storage.recoveryExpired || c.storage.hasDetachedReset.Load() || c.hasPendingVertexAbsencesLocked() {
		return 0, graphstore.ErrGenerationChanged
	}
	settledTopology := c.usesSettledUnprojectedEdgeHeadersLocked()
	omitted := 0
	var checked []graphstore.VertexExpiryEffect[S]
	for _, effect := range effects {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		key := effect.Key
		_, clockEdited := c.vertexHLC[key]
		_, barrierEdited := c.vertexBarrierEdits[key]
		_, tombstoneEdited := c.vertexTombstoneEdits[key]
		if effect.Metadata.Expiration.IsZero() || clockEdited || barrierEdited || tombstoneEdited {
			return 0, fmt.Errorf("%w: expired Vertex has no settled finite preimage", graphstore.ErrInvalidRow)
		}
		slot := c.appliedVertexSlotLocked(key)
		switch {
		case slot.kind == appliedVertexCold && slot.expiration.Equal(effect.Metadata.Expiration):
			// The resident deletion accounts for this row.
		case slot.kind == appliedVertexMissing && settledTopology:
			checked = append(checked, effect)
			omitted++
		case slot.kind == appliedVertexMissing && c.canOmitVertexDescriptorLocked(key, effect.Metadata.Expiration, c.storage.omitsFiniteIsolatedVertices):
			omitted++
		case slot.kind == appliedVertexMissing && !c.isolatedVertexLocked(key):
			checked = append(checked, effect)
			omitted++
		default:
			return 0, fmt.Errorf("%w: expired Vertex disagrees with applied membership", graphstore.ErrInvalidRow)
		}
	}
	if omitted > c.storage.vertexCount-c.vertices.Count() {
		return 0, fmt.Errorf("%w: expired omitted Vertices exceed the applied census", graphstore.ErrInvalidRow)
	}
	if len(checked) != 0 {
		check := c.checkConnectedVertexExpiryPreimagesLocked
		if settledTopology {
			check = c.checkSettledVertexExpiryPreimagesLocked
		}
		if err := check(ctx, snap, gen, checked); err != nil {
			return 0, err
		}
	}
	return omitted, nil
}

// The active topology may omit the dictionary entries for incident Edges.
// Confirm the canonical header/attachment and both incidence directions
// from the expiry writer's cut. Acknowledged Contribution retirements
// can leave physical incidence until the later Source and Edge GC turns;
// expiring a Vertex neither requires zero degree nor changes that ownership.
func (c *GraphCache[S, T]) checkSettledVertexExpiryPreimagesLocked(
	ctx context.Context, snap *tarp.Snapshot, gen uint64, effects []graphstore.VertexExpiryEffect[S],
) error {
	store := c.storage
	if !store.readsSettledVertexBarriers() || !c.readsSettledVertexTombstones() || !c.AppliedVertexTombstoneWitness().Certified() {
		return fmt.Errorf("%w: finite Vertex expiry has no certified causal cut", graphstore.ErrInvalidRow)
	}
	return store.withBorrowedRows(snap, gen, func(view *graphstore.ReadView) error {
		if view.Lineage() != store.settledEdgeHeaderLineage {
			return graphstore.ErrGenerationChanged
		}
		if err := c.checkAppliedVertexTombstoneWitness(ctx, view); err != nil {
			return err
		}
		ready, err := store.rows.HasIncomingEdgeIndex(snap, gen)
		if err != nil {
			return err
		}
		if !ready {
			return fmt.Errorf("%w: finite Vertex expiry has no certified incoming Edge index", graphstore.ErrInvalidRow)
		}
		for _, effect := range effects {
			header, found, err := store.rows.GetVertexHeader(ctx, snap, gen, effect.Key)
			if err != nil {
				return err
			}
			if !found || header.Metadata.HLC != effect.Metadata.HLC || !header.Metadata.Expiration.Equal(effect.Metadata.Expiration) {
				return fmt.Errorf("%w: finite Vertex expiry differs from the canonical header", graphstore.ErrInvalidRow)
			}
			if _, err := c.committedEndpointIncidenceLocked(ctx, view, effect.Key); err != nil {
				return err
			}
		}
		return nil
	})
}

// An accepted protected peer Add can connect an omitted finite Vertex without
// changing its rows. Before retiring that identity, verify the exact pair and
// incidence on the writer cut that already proved the deadline is due.
func (c *GraphCache[S, T]) checkConnectedVertexExpiryPreimagesLocked(ctx context.Context, snap *tarp.Snapshot, gen uint64, effects []graphstore.VertexExpiryEffect[S]) error {
	return c.storage.withBorrowedRows(snap, gen, func(view *graphstore.ReadView) error {
		for _, effect := range effects {
			if err := ctx.Err(); err != nil {
				return err
			}
			before := storedVertexBefore{meta: effect.Metadata, present: true}
			// Vertex expiry precedes Source and Edge expiry in the sweep.
			// Acknowledge exactly proved, already-applied C2 incidence here
			// so this chunk cannot obstruct its later physical retirement.
			proof, err := c.readOmittedEndpointPreimageLocked(ctx, view, effect.Key, &before, true, nil, true)
			if errors.Is(err, ErrStoredVertexPutPreimage) || err == nil && !proof.present {
				return fmt.Errorf("%w: expired connected Vertex has no certified applied preimage", graphstore.ErrInvalidRow)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (c *GraphCache[S, T]) installExpiryFloorLocked(floor graphstore.FloorExpiry[S], clean bool) {
	key := floor.Key
	switch key.Kind {
	case graphstore.VertexTombstone:
		settled := c.readsSettledVertexTombstones()
		if !settled || !c.AppliedVertexTombstoneWitness().Certified() {
			deadline, present := c.vertexTombstoneDeadlineLocked(key.Key)
			if !present || !deadline.Equal(floor.Floor.Expiration) {
				return
			}
		}
		if pending, changed := c.vertexTombstoneEdits[key.Key]; changed {
			if !pending.matchesFloor(floor.Floor) {
				return
			}
		} else if !settled && !c.vertexTombstones[key.Key].matchesFloor(floor.Floor) {
			return
		}
		hasBarrier := floor.RetainedVertexBarrier
		retainedClock := floor.RetainedVertexClock
		if !clean {
			if applied, known := c.appliedVertexBarrierOverrideLocked(key.Key); known {
				hasBarrier = applied.HLC != (hlc.Timestamp{})
			}
			_, clocked := c.vertexHLC[key.Key]
			retainedClock = retainedClock || clocked
		}
		c.clearVertexTombstoneProjectionFromPreimageLocked(key.Key, floor.Floor.Expiration)
		c.updateVertexCausalIdentityLocked(key.Key, true, retainedClock || hasBarrier)
		c.releaseVertexTombstoneEditLocked(key.Key, floor.Floor)
	case graphstore.EdgeTombstone:
		edge := EdgeKey[S]{Tail: key.Tail, Head: key.Head}
		if current, present := c.edgeTombstoneLocked(edge); present && current.matchesFloor(floor.Floor) {
			c.clearEdgeTombstoneLocked(key.Tail, key.Head)
		}
	case graphstore.ContributionTombstone:
		contribution := EdgeContributionKey[S]{Tail: key.Tail, Head: key.Head, ContribID: key.ContribID}
		current, present := c.residentContributionFloorLocked(contribution)
		if c.durableContributionTombstones.active {
			if present && !current.matchesFloor(floor.Floor) {
				return
			}
			c.edgeContributionTombstones.remove(contribution)
			c.durableContributionTombstones.count--
			c.edgeContributionTombstoneBytes -= edgeContributionEstimatedBytes(contribution)
			c.contributionTombstonesPresent.Store(c.durableContributionTombstones.count > 0)
		} else if present && current.matchesFloor(floor.Floor) {
			c.clearEdgeContributionTombstoneLocked(contribution)
		}
	}
}

// Use only the effects that survived revalidation on this writer cut. The
// result belongs to this expiry chunk, including its bounded terminal edges.
func (c *GraphCache[S, T]) checkOnlineExpiryEffectsLocked(
	ctx context.Context, snap *tarp.Snapshot, gen uint64, effects graphstore.ExpiryEffects[S], ownsSettledGraph bool,
) (onlineExpiryProjection[S], error) {
	lookup := c.settledWriterEdgeHeaderLookupLocked(ctx, snap, gen)
	projection, err := c.checkExpiryEffectsAndEdgeDeadlinesLocked(effects, lookup)
	if err != nil {
		return projection, err
	}
	projection.sources, err = c.planStoredSourceExpiryLocked(ctx, snap, gen, effects.Sources, lookup)
	if err != nil {
		return projection, err
	}
	if len(effects.Vertices) != 0 && c.storage.omitsFiniteIsolatedVertices {
		omitted, err := c.countOmittedVertexExpiryLocked(ctx, snap, gen, effects.Vertices)
		if err != nil {
			return projection, err
		}
		projection.omittedVertices = omitted
	}
	if len(effects.Edges) == 0 || !c.storage.topologyRequired || !c.readsCertifiedServingEdgeFloorsLocked() {
		return projection, nil
	}
	topology, err := c.readTerminalEdgeTopology(ctx, snap, gen, func(yield func(graphstore.EdgeKey[S]) bool) {
		for _, effect := range effects.Edges {
			if !yield(effect.Key) {
				return
			}
		}
	})
	if err != nil {
		return projection, err
	}
	projection.topology = topology
	projection.endpointRelease, err = c.planMaintenanceEndpointReleaseLocked(ctx, snap, gen, topology, projection.edgeRetirements, ownsSettledGraph)
	return projection, err
}

func (c *GraphCache[S, T]) checkExpiryEffectsLocked(effects graphstore.ExpiryEffects[S]) error {
	_, err := c.checkExpiryEffectsAndEdgeDeadlinesLocked(effects, nil)
	return err
}

func (c *GraphCache[S, T]) planEdgeRetirementsLocked(effects []graphstore.EdgeExpiry[S], lookup settledEdgeHeaderLookup[S]) ([]storedEdgeRetirement[S], error) {
	retirements := make([]storedEdgeRetirement[S], 0, len(effects))
	var omitted, retiredUnprojected int
	for _, effect := range effects {
		retirement, err := c.planEdgeRetirementLocked(effect, c.storage.recoveryExpired, lookup)
		if err != nil {
			return nil, err
		}
		if !retirement.causal.before.present {
			omitted++
		}
		if retirement.settledUnprojected {
			retiredUnprojected++
		}
		retirements = append(retirements, retirement)
	}
	if startup := c.storage.startupEdgeFloors; startup != nil && omitted > startup.omittedHeaders {
		return nil, fmt.Errorf("%w: surplus expired Edge headers in private startup recovery", graphstore.ErrInvalidRow)
	}
	if err := c.checkUnprojectedEdgeRetirementsLocked(retiredUnprojected); err != nil {
		return nil, err
	}
	return retirements, nil
}

func (c *GraphCache[S, T]) checkExpiryEffectsAndEdgeDeadlinesLocked(effects graphstore.ExpiryEffects[S], lookup settledEdgeHeaderLookup[S]) (onlineExpiryProjection[S], error) {
	var projection onlineExpiryProjection[S]
	retirements, err := c.planEdgeRetirementsLocked(effects.Edges, lookup)
	if err != nil {
		return projection, err
	}
	projection.edgeRetirements = retirements
	projection.edgeDeadlines, err = c.planStoredEdgeDeadlineExpiryLocked(effects.Floors, lookup)
	return projection, err
}

func (c *GraphCache[S, T]) installEdgeExpiryEffectsLocked(retirements []storedEdgeRetirement[S], topology terminalEdgeTopology[S], endpointRelease []S) error {
	var isolated []S
	for _, retirement := range retirements {
		if err := c.installEdgeExpiryLocked(retirement); err != nil {
			return err
		}
		if !retirement.causal.before.present || endpointRelease != nil {
			continue
		}
		for _, endpoint := range [...]S{retirement.key.Tail, retirement.key.Head} {
			if topology == nil {
				c.retireIsolatedStoredEndpointLocked(endpoint)
			} else if topology.permitsRetiringEndpoint(endpoint) {
				isolated = append(isolated, endpoint)
			}
		}
	}
	// A C2 retirement that already removed its applied bucket still
	// participates in the physical degree delta.
	for _, endpoint := range isolated {
		c.retireIsolatedStoredEndpointLocked(endpoint)
	}
	c.releaseMaintenanceEndpointsLocked(endpointRelease)
	return nil
}

// The writer owns the exact retained header and floors. Check the existing
// projection once on that cut and keep only its identity for removal after
// commit. Startup and acknowledged C2 can already own a logical absence.
func (c *GraphCache[S, T]) planEdgeRetirementLocked(effect graphstore.EdgeExpiry[S], allowNormalized bool, lookup settledEdgeHeaderLookup[S]) (storedEdgeRetirement[S], error) {
	key := EdgeKey[S](effect.Key)
	bucket := c.edges.bucket(key.Tail, key.Head)
	before := edgeCausalPreimage{
		present: true, header: effect.Before, barrier: effect.BarrierBefore,
		tombstone: tombstoneEntry{ts: effect.Tombstone.HLC, expiration: effect.Tombstone.Expiration},
	}
	after := edgeCausalPreimage{barrier: effect.BarrierAfter, tombstone: before.tombstone}
	plan := storedEdgeRetirement[S]{key: key, projection: bucket, causal: edgeCausalOverlay{before: before, after: after}}
	if allowNormalized && c.storage.startupEdgeFloors != nil {
		applied := c.appliedEdgeHeaderLocked(key, bucket)
		if applied.kind == appliedEdgeUnprojected {
			plan.causal = edgeCausalOverlay{before: after, after: after}
			return plan, nil
		}
		if !applied.agreesWithCommitted(before.header, before.present) {
			return storedEdgeRetirement[S]{}, fmt.Errorf("%w: reclaimed Edge differs from the private recovery topology", graphstore.ErrInvalidRow)
		}
		return plan, nil
	}
	if retained, ok := c.storage.contributionEdgeRetirements[key]; ok {
		applied := c.appliedEdgeHeaderLocked(key, bucket)
		if c.storage.pendingContributionDeletes[key] != 0 || applied.kind != appliedEdgeUnprojected ||
			!retained.before.equal(before) || !retained.after.equal(after) {
			return storedEdgeRetirement[S]{}, fmt.Errorf("%w: reclaimed Edge differs from its pending contribution retirement", graphstore.ErrInvalidRow)
		}
		plan.causal = edgeCausalOverlay{before: after, after: after}
		return plan, nil
	}
	if !allowNormalized && c.readsCertifiedServingEdgeFloorsLocked() {
		if c.storage.hasPendingEdgeFloor(key) || c.storage.pendingContributionDeletes[key] != 0 {
			return storedEdgeRetirement[S]{}, errStoredEdgeAddNeedsOwner
		}
		applied := c.appliedEdgeHeaderLocked(key, bucket)
		if applied.kind == appliedEdgeUnprojected && lookup != nil {
			header, present, err := lookup(key)
			if err != nil {
				return storedEdgeRetirement[S]{}, err
			}
			if !present || header != before.header {
				return storedEdgeRetirement[S]{}, fmt.Errorf("%w: retirement differs from its settled Edge header", graphstore.ErrInvalidRow)
			}
			if err := c.checkUnprojectedEdgeRetirementsLocked(1); err != nil {
				return storedEdgeRetirement[S]{}, err
			}
			plan.settledUnprojected = true
		} else if !applied.agreesWithCommitted(before.header, before.present) {
			return storedEdgeRetirement[S]{}, fmt.Errorf("%w: reclaimed Edge differs from the applied topology", graphstore.ErrInvalidRow)
		}
		return plan, nil
	}
	applied := c.appliedEdgePreimageLocked(key, bucket)
	// Private recovery has already skipped expired buckets and transferred
	// their clocks to D3 at its original application sample.
	if allowNormalized && applied.kind == appliedEdgeUnprojected && applied.matchesNormalized(after, c.storage.recoveryAt) {
		plan.causal = edgeCausalOverlay{before: applied.edgeCausalPreimage, after: applied.edgeCausalPreimage}
		return plan, nil
	}
	if applied.kind != appliedEdgeCold || !applied.matchesNormalized(before, c.storage.recoveryAt) {
		return storedEdgeRetirement[S]{}, fmt.Errorf("%w: reclaimed Edge differs from the applied causal preimage", graphstore.ErrInvalidRow)
	}
	// A normalized elapsed D4 is still present on disk until the floor pass.
	after.tombstone = applied.tombstone
	plan.causal = edgeCausalOverlay{before: applied.edgeCausalPreimage, after: after}
	return plan, nil
}

func (c *GraphCache[S, T]) installEdgeExpiryLocked(retirement storedEdgeRetirement[S]) error {
	key := retirement.key
	if c.edges.bucket(key.Tail, key.Head) != retirement.projection {
		return fmt.Errorf("%w: Edge projection changed after retirement proof", graphstore.ErrInvalidRow)
	}
	if !retirement.causal.before.present {
		if startup := c.storage.startupEdgeFloors; startup != nil {
			if startup.omittedHeaders == 0 {
				return fmt.Errorf("%w: surplus expired Edge header in private startup recovery", graphstore.ErrInvalidRow)
			}
			startup.omittedHeaders--
			return nil
		}
		c.storage.installContributionEdgeRetirementLocked(key, retirement.causal.after, retirement.causal.after, time.Time{})
		return nil
	}
	if retirement.settledUnprojected {
		if err := c.checkUnprojectedEdgeRetirementsLocked(1); err != nil {
			return err
		}
		c.storage.unprojectedEdgeCount--
	} else if c.removeEdgeBucketLocked(key.Tail, key.Head) == nil {
		return fmt.Errorf("%w: retired Edge is missing from the applied topology", graphstore.ErrInvalidRow)
	}
	if c.storage.startupEdgeFloors == nil {
		c.applyEdgeCausalOverlayLocked(key, retirement.causal)
	}
	return nil
}
