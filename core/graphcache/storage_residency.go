package graphcache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/tarp"
)

// A detached candidate can normalize floors without changing the physical
// rows it inspected. Retain its materialized authority until a full write.
type materializedVertexFloors struct {
	barriers   bool
	tombstones bool
}

// A mixed request can prove at most two endpoints per item. Limiting each
// omitted payload to 8 KiB keeps their combined proof at or below 1 MiB,
// leaving room in the mixed scratch budget for the wire and Edge buckets.
const maxOmittedReceiptVertexPayload = 8 << 10

type storageResidency[S comparable, T any] struct {
	rows                        *graphstore.Rows[S, T]
	db                          *graphstore.DB
	expectedGeneration          uint64
	fault                       atomic.Pointer[error]
	vertexD4                    atomic.Pointer[graphstore.VertexTombstoneWitness]
	contributionD4              atomic.Pointer[graphstore.ContributionTombstoneWitness]
	edgeFloors                  atomic.Pointer[appliedEdgeFloorCut]
	edgeDeadlineMu              sync.Mutex
	pendingEdgeDeadlines        map[EdgeKey[S]]edgeCausalOverlay         // edgeDeadlineMu
	pendingEdgeFloors           map[EdgeKey[S]]pendingEdgeFloorEdit      // graph mu
	pendingEdgeTopology         pendingEdgeTopology[S]                   // graph mu
	pendingExistingEdgeAppends  map[EdgeKey[S]]pendingExistingEdgeAppend // graph mu
	pendingContributionDeletes  map[EdgeKey[S]]int                       // graph mu
	pendingContributionWriters  map[*AppliedContributionDeletes[S, T]]struct{}
	contributionEdgeRetirements map[EdgeKey[S]]contributionEdgeRetirement // graph mu
	pendingProtectedIncidence   pendingProtectedEdgeIncidence[S]
	recoveryAt                  time.Time
	recoveryExpired             bool
	startupEdgeFloors           *startupEdgeFloorRecovery
	startupEmptyEdgeTopology    *startupEmptyEdgeTopology

	// Graph lock. The startup policy persists across selected cuts that need
	// the compatibility heap. Only a qualifying cut can omit that heap.
	requestsSettledEdgeTombstoneDeadlineOmission bool
	omitsSettledEdgeTombstoneDeadlines           bool

	// Graph lock. Only a qualifying cut owns settled D3 without a map.
	requestsSettledEdgeBarrierOmission bool
	readsSettledEdgeBarrierPoints      bool
	omitsSettledEdgeBarriers           bool

	// Borrows the exact private restoration cut until the row walk returns.
	recoveryVertexTombstones *graphstore.RecoveryRows[S, T]
	vertexFloorReplay        *graphstore.VertexFloorReplayOverlay[S, T] // Retained across rejected Snapshot selectors.
	edgeFloorReplay          *graphstore.EdgeFloorReplayOverlay[S, T]
	edgeFloorReplayStats     replayEdgeFloorStats
	// Count the applied physical Vertex set independently of payload residency.
	// The graph lock covers its mutation, rollback and whole-state replacement.
	vertexCount int
	// Omission is allowed only with a serving projection that owns every
	// applied Vertex absence and resolves a missing isolated slot on disk.
	omitsPermanentIsolatedVertices bool
	// Finite isolated Vertices use the same checked disk lookup. Their expiry
	// and causal clocks remain owned by the durable row until reclamation.
	omitsFiniteIsolatedVertices bool
	limitOmittedVertexPayload   bool
	largeVertexDescriptors      map[S]struct{} // Cold descriptors with an oversized or unsized payload.

	// Requested GraphOnly policy. Each cut still needs its own proof.
	omitsPermanentConnectedVertices bool
	// Startup has validated elapsed Vertex payloads and will install their D3
	// transitions from committed chunks after the serving owner's admission.
	recoveryVertexFloorsPending bool
	trackVertexBarrierEdits     bool
	materializedVertexFloors    materializedVertexFloors
	graphSnapshotReplay         bool
	sourceOrderVerified         atomic.Bool
	topologyRequired            bool // Serving startup completed under the graph lock.
	pending                     storageSweep[S]
	structuralCursor            storageStructuralCursor[S]
	maintenance                 func(func() error) error
	vertexAbsences              map[S]*StoredVertexAbsence[S, T]
	onlineExpiryMu              sync.Mutex // owns onlineExpiry across Watch turns and worker restarts
	onlineExpiry                *onlineStorageExpiry

	// A terminal scoped Delete removes the applied topology immediately.
	// Pending WAL owners alone retain its old bucket journal until each
	// has acknowledged its exact rows or its original masked result.
	hasDetachedReset atomic.Bool
	detachedMu       sync.RWMutex
	detachedResets   map[graphstore.EdgeKey[S]]*weight

	// A sparse Edge projection may only borrow headers from its admitted
	// selected image. Serving startup currently installs the complete projection.
	settledEdgeHeaderLineage uint64
	unprojectedEdgeCount     int // Applied structural headers without compatibility buckets.
}

func (s *storageResidency[S, T]) retainLargeVertexDescriptor(key S, retain bool) {
	if retain {
		if s.largeVertexDescriptors == nil {
			s.largeVertexDescriptors = make(map[S]struct{})
		}
		s.largeVertexDescriptors[key] = struct{}{}
		return
	}
	delete(s.largeVertexDescriptors, key)
	if len(s.largeVertexDescriptors) == 0 {
		s.largeVertexDescriptors = nil
	}
}

// During legacy Snapshot replay a missing slot is an applied absence. Its
// committed preimage may still exist until the replacement generation wins.
func (s *storageResidency[S, T]) readsOmittedVertexSlots() bool {
	return s != nil && s.omitsPermanentIsolatedVertices && !s.graphSnapshotReplay
}

func (s *storageResidency[S, T]) detachedReset(key graphstore.EdgeKey[S]) *weight {
	if !s.hasDetachedReset.Load() {
		return nil
	}
	s.detachedMu.RLock()
	defer s.detachedMu.RUnlock()
	return s.detachedResets[key]
}

func (s *storageResidency[S, T]) retainDetachedReset(key graphstore.EdgeKey[S], bucket *weight) {
	s.detachedMu.Lock()
	defer s.detachedMu.Unlock()
	if s.detachedResets == nil {
		s.detachedResets = make(map[graphstore.EdgeKey[S]]*weight)
	}
	s.detachedResets[key] = bucket
	s.hasDetachedReset.Store(true)
}

func (s *storageResidency[S, T]) releaseDetachedReset(key graphstore.EdgeKey[S], bucket *weight) {
	s.detachedMu.Lock()
	defer s.detachedMu.Unlock()
	if s.detachedResets[key] == bucket {
		delete(s.detachedResets, key)
		if len(s.detachedResets) == 0 {
			s.detachedResets = nil
			s.hasDetachedReset.Store(false)
		}
	}
}

// StorageBoundTo reports whether the cache restored its row access from db.
// A custom publication stager does not establish this binding.
func (c *GraphCache[S, T]) StorageBoundTo(db *graphstore.DB) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return db != nil && c.storage != nil && c.storage.db == db
}

// StorageError reports a required row that could not be hydrated. Recovery
// starts a fresh serving runtime. A failed read must never publish a partial
// mutation or a response built from incomplete state.
func (c *GraphCache[S, T]) StorageError() error {
	if c.storage != nil {
		if fault := c.storage.fault.Load(); fault != nil {
			return *fault
		}
	}
	return nil
}

func (s *storageResidency[S, T]) fence(err error) error {
	s.fault.CompareAndSwap(nil, &err)
	return err
}

func (s *storageResidency[S, T]) read() (*graphstore.ReadView, error) {
	view, err := s.db.Read()
	if err != nil {
		return nil, err
	}
	if err := s.checkReadView(view); err != nil {
		return nil, errors.Join(err, view.Close())
	}
	return view, nil
}

func (s *storageResidency[S, T]) checkReadView(view *graphstore.ReadView) error {
	if view == nil || view.Database() != s.db || s.expectedGeneration != 0 && view.Generation != s.expectedGeneration {
		return graphstore.ErrGenerationChanged
	}
	return nil
}

func (s *storageResidency[S, T]) vertex(key S, expiry time.Time) (T, error) {
	vertex, err := s.currentColdVertex(key, expiry)
	return vertex.Value, err
}

func (s *storageResidency[S, T]) currentColdVertex(key S, expiry time.Time) (graphstore.Vertex[T], error) {
	var vertex graphstore.Vertex[T]
	err := s.db.WithCommittedSnapshot(func(g uint64, snap *tarp.Snapshot) error {
		if s.expectedGeneration != 0 && g != s.expectedGeneration {
			return graphstore.ErrGenerationChanged
		}
		var err error
		vertex, err = s.readColdVertex(snap, g, key, expiry)
		return err
	})
	if err != nil {
		return vertex, s.fence(err)
	}
	return vertex, nil
}

func (s *storageResidency[S, T]) readColdVertex(snap *tarp.Snapshot, generation uint64, key S, expiry time.Time) (graphstore.Vertex[T], error) {
	vertex, found, err := s.rows.GetVertex(snap, generation, key)
	if err != nil {
		return graphstore.Vertex[T]{}, err
	}
	if !found || !vertex.Expiration.Equal(expiry) {
		return graphstore.Vertex[T]{}, fmt.Errorf("%w: cold vertex does not match the committed row", graphstore.ErrInvalidRow)
	}
	return vertex, nil
}

// StoragePublished drops the payloads in a freshly committed publication
// without entering the aggregate graph lock, which a staged writer can own.
func (c *GraphCache[S, T]) StoragePublished(keys StorageKeys[S]) {
	c.storagePublished(keys, nil)
}

func (c *GraphCache[S, T]) storagePublished(keys StorageKeys[S], revivals EdgeEndpointRevivals[S]) {
	if c.storage == nil {
		return
	}
	for _, key := range keys.Vertices {
		c.vertices.ReleaseValue(key)
	}
	releaseEdge := func(tail, head S) {
		if w := c.edges.bucket(tail, head); w != nil {
			bindWeight(w)
		} else if edit := keys.EdgeRemovals.causal[EdgeKey[S]{Tail: tail, Head: head}]; edit.promoted && keys.EdgeRemovals.tracksExistingAppend(edit) {
			// A terminal C2 can consume a promoted ordinary Add without
			// releasing any endpoint rows through that Add's WAL.
			return
		}
		if !keys.SkipImplicitVertices {
			for _, key := range [...]S{tail, head} {
				if _, captured := revivals[key]; !captured {
					c.vertices.ReleaseValue(key)
				}
			}
		}
	}
	for _, e := range keys.Edges {
		releaseEdge(e.Tail, e.Head)
	}
	for _, e := range keys.Contributions {
		releaseEdge(e.Tail, e.Head)
	}
}

// StorageVertexRowsPublished releases payloads and clocks for the exact
// Vertex rows committed by a writer that does not hold the graph lock.
func (c *GraphCache[S, T]) StorageVertexRowsPublished(keys []S) {
	if len(keys) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.storage != nil {
		c.releasePublishedVerticesLocked(keys)
		c.acknowledgeVertexFloorEditsLocked(keys, nil)
	}
}

func (c *GraphCache[S, T]) releasePublishedVerticesLocked(keys []S) {
	c.releasePublishedVerticesOnCutLocked(keys, nil)
}

func (c *GraphCache[S, T]) releasePublishedVerticesOnCutLocked(keys []S, view *graphstore.ReadView) {
	if view == nil && len(keys) != 0 && c.usesSettledUnprojectedEdgeHeadersLocked() {
		// Acknowledgement runs after the row writer has unlocked. A failed
		// optional pin retains the cold descriptor.
		if selected, err := c.storage.read(); err == nil {
			view = selected
			defer func() { _ = selected.Close() }()
		}
	}
	before := len(c.vertexHLC)
	for _, key := range keys {
		c.releasePublishedVertexLocked(key, view)
	}
	c.compactPublishedVertexClocksLocked(before)
}

// The exact durable row retains the clock and owns its counted identity.
func (c *GraphCache[S, T]) releasePublishedVertexLocked(key S, view *graphstore.ReadView) {
	delete(c.vertexHLC, key)
	if c.storage.omitsPermanentIsolatedVertices {
		value, expiration, present, cold := c.vertices.PeekResident(key)
		if c.storage.limitOmittedVertexPayload && !cold {
			var large bool
			if present {
				size, sized := c.storage.rows.VertexPayloadSize(value)
				large = !sized || size > maxOmittedReceiptVertexPayload
			}
			c.storage.retainLargeVertexDescriptor(key, large)
		}
		// A detached Reset can retain committed incidence outside the
		// applied dictionary until its original WAL settles.
		allowFinite := c.storage.omitsFiniteIsolatedVertices && c.storage.readsOmittedVertexSlots() &&
			c.storage.expectedGeneration == 0 && !c.storage.recoveryExpired && !c.storage.hasDetachedReset.Load() &&
			c.pendingVertexAbsenceLocked(key) == nil
		if present && (expiration.IsZero() || allowFinite) {
			if c.storage.settledEdgeHeaderLineage == 0 {
				if c.canOmitVertexDescriptorLocked(key, expiration, allowFinite) {
					c.vertices.Detach(key)
					return
				}
			} else if c.publishedVertexIsolatedOnCutLocked(view, key, expiration) {
				c.vertices.Detach(key)
				return
			}
		}
	}
	c.vertices.ReleaseValue(key)
}

func (c *GraphCache[S, T]) publishedVertexIsolatedOnCutLocked(view *graphstore.ReadView, key S, expiration time.Time) bool {
	if c.pendingVertexAbsenceLocked(key) != nil {
		return false
	}
	degree, err := c.selectedVertexReleaseDegreeLocked(context.Background(), view, key)
	if err != nil || degree != (graphstore.TopologyDegree{}) {
		return false
	}
	meta, found, err := c.storage.rows.GetVertexMetadata(view.Snapshot, view.Generation, key)
	return err == nil && found && meta.Expiration.Equal(expiration)
}

// Descriptor release is optional while an incidence owner is pending.
// Confirm the selected degree in both directions, including zero, before
// classifying an endpoint with no resident Edge buckets.
func (c *GraphCache[S, T]) selectedVertexReleaseDegreeLocked(ctx context.Context, view *graphstore.ReadView, key S) (graphstore.TopologyDegree, error) {
	store := c.storage
	if view == nil || !c.usesSettledUnprojectedEdgeHeadersLocked() || len(store.pendingEdgeTopology.byEndpoint[key]) != 0 {
		return graphstore.TopologyDegree{}, ErrStoredVertexPutPreimage
	}
	incidence := &store.pendingProtectedIncidence
	incidence.mu.RLock()
	pending := len(incidence.byEndpoint[key]) != 0
	incidence.mu.RUnlock()
	if pending {
		return graphstore.TopologyDegree{}, ErrStoredVertexPutPreimage
	}
	degree, err := c.storedEndpointIncidenceWithPendingLocked(ctx, view, key, nil, false)
	if err != nil {
		return graphstore.TopologyDegree{}, err
	}
	rows := store.rows
	ready, err := rows.HasIncomingEdgeIndex(view.Snapshot, view.Generation)
	if err != nil {
		return graphstore.TopologyDegree{}, err
	}
	if !ready {
		return graphstore.TopologyDegree{}, graphstore.ErrInvalidRow
	}
	if err := checkStoredIncidencePresence(rows.EdgeHeadsRange(ctx, view.Rows(), key, "", "", nil), degree.Out); err != nil {
		return graphstore.TopologyDegree{}, err
	}
	if err := checkStoredIncidencePresence(rows.IncomingEdges(ctx, view.Snapshot, view.Generation, key), degree.In); err != nil {
		return graphstore.TopologyDegree{}, err
	}
	return degree, nil
}

func (c *GraphCache[S, T]) compactPublishedVertexClocksLocked(before int) {
	if len(c.vertexHLC) != before {
		c.vertexHLCHighWater = max(c.vertexHLCHighWater, before)
		c.shrinkVertexHLCLocked(before)
	}
}

// StorageGenerationPublished releases the payloads and watermarks of a
// newly installed complete image. The publisher owns the exclusive serving
// publication cut.
func (c *GraphCache[S, T]) StorageGenerationPublished() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.storageGenerationPublishedLocked(materializedVertexFloors{})
}

// EquivalentStorageGenerationPublished clears maintenance state after selecting
// a generation with the exact same Graph rows as the serving clean projection.
// The publisher owns the exclusive serving cut and has proved descriptor
// equivalence. The existing cold readers already follow the active store.
func (c *GraphCache[S, T]) EquivalentStorageGenerationPublished() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resetStorageGenerationMaintenanceLocked()
}

func (c *GraphCache[S, T]) resetStorageGenerationMaintenanceLocked() {
	if len(c.storage.pendingEdgeTopology.edits) != 0 || len(c.storage.pendingExistingEdgeAppends) != 0 {
		_ = c.storage.fence(fmt.Errorf("%w: graph selection left a pending Edge topology owner", graphstore.ErrGenerationChanged))
		return
	}
	if len(c.storage.pendingEdgeFloors) != 0 || len(c.storage.pendingContributionDeletes) != 0 {
		_ = c.storage.fence(fmt.Errorf("%w: graph selection left a pending Edge floor owner", graphstore.ErrGenerationChanged))
		return
	}
	if c.hasPendingVertexAbsencesLocked() {
		_ = c.storage.fence(ErrStoredVertexAbsencePending)
		return
	}
	if c.storage.graphSnapshotReplay {
		c.releaseVertexFloorReplayLocked()
		c.releaseEdgeFloorReplayLocked()
		c.storage.graphSnapshotReplay = false
		c.storage.contributionEdgeRetirements = nil
		c.vertexBarrierEdits = nil
		c.vertexTombstoneEdits = nil
		if c.storage.readsSettledVertexBarriers() {
			c.vertexCausalBarriers = nil
		}
		if c.readsSettledVertexTombstones() {
			c.vertexTombstones = nil
		}
	}
	c.storage.pending = storageSweep[S]{}
	c.storage.structuralCursor = storageStructuralCursor[S]{}
	c.gcSweepPlan = nil
	c.gcSweepPos = 0
}

func (c *GraphCache[S, T]) storageGenerationPublishedLocked(materialized materializedVertexFloors) {
	if c.storage == nil {
		return
	}
	// Whole-state publication can install locally normalized D3. Only an
	// exact witnessed replacement can retain the durable point election.
	c.storage.readsSettledEdgeBarrierPoints = false
	c.storage.omitsSettledEdgeBarriers = false
	if len(c.storage.pendingContributionDeletes) != 0 {
		_ = c.storage.fence(fmt.Errorf("%w: graph selection left a pending contribution writer", graphstore.ErrGenerationChanged))
		return
	}
	if c.hasPendingVertexAbsencesLocked() {
		_ = c.storage.fence(ErrStoredVertexAbsencePending)
		return
	}
	if len(c.storage.pendingEdgeTopology.edits) != 0 || len(c.storage.pendingExistingEdgeAppends) != 0 {
		_ = c.storage.fence(fmt.Errorf("%w: graph selection left a pending Edge topology owner", graphstore.ErrGenerationChanged))
		return
	}
	// This selected image replaces all previous pending Edge journals.
	c.storage.pendingProtectedIncidence.mu.Lock()
	c.storage.pendingProtectedIncidence.byEndpoint = nil
	c.storage.pendingProtectedIncidence.mu.Unlock()
	c.vertices.SetValueLoader(c.storage.vertex)
	c.vertices.ReleaseValues()
	c.vertexHLCHighWater = max(c.vertexHLCHighWater, len(c.vertexHLC))
	c.vertexHLC = nil
	c.vertexBarrierEdits = nil
	c.vertexTombstoneEdits = nil
	c.releaseVertexFloorReplayLocked()
	c.releaseEdgeFloorReplayLocked()
	c.storage.graphSnapshotReplay = false
	c.storage.contributionEdgeRetirements = nil
	c.storage.materializedVertexFloors = materialized
	if c.storage.readsSettledVertexBarriers() {
		c.vertexCausalBarriers = nil
	}
	if c.readsSettledVertexTombstones() {
		c.vertexTombstones = nil
	}
	c.storage.pending = storageSweep[S]{}
	c.storage.structuralCursor = storageStructuralCursor[S]{}
	c.bindStorageGCHooks()
	c.releaseStorageIndexes()
	// The detached candidate's captured generation is no longer the serving
	// reader authority. Rebind the Edge cache once, before releasing the cut.
	c.storage.bindEdgeReaders(c.edges)
	c.edges.rangeBuckets(func(_, _ S, w *weight) bool {
		bindWeight(w)
		return true
	})
}

func (c *GraphCache[S, T]) releaseVertexFloorReplayLocked() {
	if c.storage.vertexFloorReplay != nil {
		c.storage.vertexFloorReplay.Close()
		c.storage.vertexFloorReplay = nil
	}
}

func (c *GraphCache[S, T]) releaseEdgeFloorReplayLocked() {
	if c.storage.edgeFloorReplay != nil {
		c.storage.edgeFloorReplay.Close()
		c.storage.edgeFloorReplay = nil
		c.storage.edgeFloorReplayStats = replayEdgeFloorStats{}
	}
}

// ReadVertex preserves the distinction between a missing vertex and an
// unreadable payload for clients of a disk-backed GraphCache.
func (c *GraphCache[S, T]) ReadVertex(key S) (T, bool, error) {
	v, ok, err := c.getVertex(key)
	if err != nil {
		return v, ok, err
	}
	return v, ok, c.StorageError()
}

// OmitsPermanentIsolatedVertices reports whether unresolved missing
// descriptors need checked durable primary membership during application.
func (c *GraphCache[S, T]) OmitsPermanentIsolatedVertices() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.storage != nil && c.storage.omitsPermanentIsolatedVertices
}

func (c *GraphCache[S, T]) bindStorage(rows *graphstore.Rows[S, T], db *graphstore.DB) error {
	if rows == nil || db == nil {
		return errors.New("graphcache: storage requires bound rows and database")
	}
	c.storage = &storageResidency[S, T]{rows: rows, db: db}
	c.dict.edgeOnly = true
	c.edges.df = nil
	c.vertices.SetValueLoader(c.storage.vertex)
	c.storage.bindEdgeReaders(c.edges)
	c.bindStorageGCHooks()
	c.releaseStorageIndexes()
	return nil
}
