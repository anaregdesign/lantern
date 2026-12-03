package graphcache

import (
	"errors"
	"iter"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphcache/internal/radix"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
)

// WholeStateInstall holds a GraphCache's publication and search locks while
// the caller selects a replacement or equivalent generation. The GraphCache
// pointer stays stable for long-lived readers. The caller must defer Abort
// immediately and finish the stage exactly once.
type WholeStateInstall[S comparable, T any] struct {
	cache                    *GraphCache[S, T]
	previous                 graphCacheWholeState[S, T]
	reuseStorageProjection   bool
	requiresStorageSelector  bool
	materializedVertexFloors materializedVertexFloors
	finishSourceFolds        func(bool)
	commitDescriptors        func()
	closed                   bool
}

type graphCacheWholeState[S comparable, T any] struct {
	vertices               *cache.Cache[S, T]
	vertexCount            int
	largeVertexDescriptors map[S]struct{}
	edges                  *edgeCache[S]
	dict                   *dictionary[S]

	prefixIndex *radix.Tree
	headByTail  map[vertexID]*headIndex

	searchIndex   *search.InvertedIndex[S, search.Document]
	searchExtract func(S, T) search.Document

	vertexHLC                      map[S]hlc.Timestamp
	vertexHLCHighWater             int
	vertexTombstones               map[S]tombstoneEntry
	vertexTombstoneEdits           map[S]tombstoneEntry
	vertexDeadlinesOwnMembership   bool
	edgeContributionTombstones     indexedCausalDeadlineHeap[EdgeContributionKey[S], hlc.Timestamp]
	durableContributionTombstones  durableContributionTombstones
	vertexDeadlines                indexedCausalDeadlineHeap[S, struct{}]
	durableVertexTombstones        durableVertexTombstoneStats
	edgeDeadlines                  indexedCausalDeadlineHeap[EdgeKey[S], hlc.Timestamp]
	vertexDeadlineBytes            uint64
	edgeDeadlineBytes              uint64
	edgeContributionTombstoneBytes uint64

	vertexBarriers     map[S]hlc.Timestamp
	vertexBarrierEdits map[S]hlc.Timestamp
	vertexBarrierCount int
	edgeBarriers       map[EdgeKey[S]]hlc.Timestamp

	vertexIdentities     int
	edgeIdentities       int
	vertexUsageBytes     uint64
	edgeUsageBytes       uint64
	vertexHighWater      int
	edgeHighWater        int
	vertexBytesHighWater uint64
	edgeBytesHighWater   uint64
	vertexRejected       uint64
	edgeRejected         uint64
}

// BeginWholeStateInstall stages candidate's complete data and derived indexes
// into c. Candidate must be detached, use the same immutable capacity/index
// policy, and have staging enabled. All direct graph and search readers are
// blocked until Commit or Abort, so no pointer outside GraphCache can observe
// a partial replacement.
func (c *GraphCache[S, T]) BeginWholeStateInstall(candidate *GraphCache[S, T]) (*WholeStateInstall[S, T], error) {
	return c.beginWholeStateInstall(candidate, nil, nil, 0)
}

// BeginRestoredStorageGenerationInstall stages a detached projection built
// from the same hidden generation the caller is about to select. Omitted
// descriptors require the agreed storage policy and the durable selector.
func (c *GraphCache[S, T]) BeginRestoredStorageGenerationInstall(candidate *GraphCache[S, T], target *graphstore.Generation) (*WholeStateInstall[S, T], error) {
	if target == nil {
		return nil, graphstore.ErrGenerationChanged
	}
	return c.beginWholeStateInstall(candidate, nil, target, 0)
}

// BeginEquivalentStorageGenerationInstall holds the existing cold projection
// through selection. The caller has certified the live projection against
// the reserved active cut and proved the hidden Graph rows exactly equal.
// The candidate supplies the same policy check as a normal replacement.
func (c *GraphCache[S, T]) BeginEquivalentStorageGenerationInstall(candidate *GraphCache[S, T], base *ColdVertexSnapshotBase) (*WholeStateInstall[S, T], error) {
	return c.beginReusedStorageGenerationInstall(candidate, base, nil)
}

// BeginVertexReplacementStorageGenerationInstall holds the certified cold
// descriptors and optional Edge folds through selection. The serving owner
// fences the applied graph, uses replacement from the same reserved cut as
// base, and publishes only that hidden generation.
func (c *GraphCache[S, T]) BeginVertexReplacementStorageGenerationInstall(
	candidate *GraphCache[S, T], base *ColdVertexSnapshotBase, replacement *graphstore.GraphVertexReplacement[S],
	appends *SnapshotAddedSourceReuse[S, T],
) (*WholeStateInstall[S, T], error) {
	var folds *snapshotSourceFoldReuse[S, T]
	if appends != nil {
		folds = &appends.snapshotSourceFoldReuse
	}
	return c.beginVertexReplacementStorageGenerationInstall(candidate, base, replacement, folds)
}

// BeginVertexReplacementStorageGenerationInstallWithEdgeReset stages one
// certified set of isolated Vertex edits and optional disjoint Source folds
// along with existing Edge Reset replacements under the same selector.
func (c *GraphCache[S, T]) BeginVertexReplacementStorageGenerationInstallWithEdgeReset(
	candidate *GraphCache[S, T], base *ColdVertexSnapshotBase, replacement *graphstore.GraphVertexReplacement[S],
	reset *SnapshotEdgeResetReuse[S, T],
) (*WholeStateInstall[S, T], error) {
	if reset == nil || reset.snapshotSourceFoldReuse == nil {
		return nil, errors.New("graphcache: missing certified Edge Reset")
	}
	return c.beginVertexReplacementStorageGenerationInstall(candidate, base, replacement, reset.snapshotSourceFoldReuse)
}

func (c *GraphCache[S, T]) beginVertexReplacementStorageGenerationInstall(
	candidate *GraphCache[S, T], base *ColdVertexSnapshotBase, replacement *graphstore.GraphVertexReplacement[S],
	folds *snapshotSourceFoldReuse[S, T],
) (*WholeStateInstall[S, T], error) {
	if base == nil || replacement == nil || !base.reuseVertexReplacementDescriptors &&
		(!base.reuseSparseColdProjection || !replacement.OnlyPermanentPayloadReplacements() || folds != nil) {
		return nil, errors.New("graphcache: missing certified cold Vertex replacement base")
	}
	stage, err := c.beginReusedStorageGenerationInstall(candidate, base, folds)
	if err != nil {
		return nil, err
	}
	if !base.reuseVertexReplacementDescriptors && !c.storage.readsOmittedVertexSlots() {
		stage.Abort()
		return nil, graphstore.ErrGenerationChanged
	}
	stage.commitDescriptors, err = c.prepareSnapshotVertexDescriptorsLocked(base, replacement)
	if err != nil {
		stage.Abort()
		return nil, err
	}
	return stage, nil
}

func (c *GraphCache[S, T]) prepareSnapshotVertexDescriptorsLocked(
	base *ColdVertexSnapshotBase, replacement *graphstore.GraphVertexReplacement[S],
) (func(), error) {
	if !c.hasReusableVertexStorageLocked() {
		return nil, graphstore.ErrGenerationChanged
	}
	if replacement.ChangesVertexMembership() && (!base.reuseVertexMembershipDescriptors || c.hasVertexDictionaryRefs()) {
		return nil, graphstore.ErrGenerationChanged
	}
	var renew func()
	if changes := replacement.ExpirationChanges(); changes != nil {
		commit, ok := c.vertices.PrepareColdExpirationChanges(changes)
		if !ok {
			return nil, graphstore.ErrGenerationChanged
		}
		renew = commit
	}
	additions := replacement.VertexInsertions()
	if additions != nil {
		for addition := range additions {
			_, _, present, _ := c.vertices.PeekResident(addition.Key)
			_, shared := c.dict.lookup(addition.Key)
			if present || shared || c.vertexHasFloorsLocked(addition.Key) {
				return nil, graphstore.ErrGenerationChanged
			}
		}
	}
	removals := replacement.VertexRemovals()
	if removals != nil {
		for removal := range removals {
			_, expiration, present, cold := c.vertices.PeekResident(removal.Key)
			_, shared := c.dict.lookup(removal.Key)
			if !present || !cold || !expiration.Equal(removal.Expiration) || shared || c.vertexHasFloorsLocked(removal.Key) {
				return nil, graphstore.ErrGenerationChanged
			}
		}
	}
	if renew != nil || additions != nil || removals != nil {
		return func() {
			if renew != nil {
				renew()
			}
			if removals != nil {
				for removal := range removals {
					c.deleteVertexStoragePreindexedLocked(removal.Key)
					hasFloor := removal.Tombstone != (graphstore.Floor{})
					if hasFloor {
						c.setVertexTombstoneProjectionLocked(removal.Key, tombstoneEntry{
							ts: removal.Tombstone.HLC, expiration: removal.Tombstone.Expiration,
						})
					}
					c.updateVertexCausalIdentityLocked(removal.Key, removal.Clocked, hasFloor)
				}
			}
			if additions != nil {
				for addition := range additions {
					var zero T
					c.upsertVertexStorageLocked(addition.Key, zero, addition.Expiration)
					c.vertices.ReleaseValue(addition.Key)
					c.updateVertexCausalIdentityLocked(addition.Key, false, addition.Clocked)
				}
			}
		}, nil
	}
	return nil, nil
}

// BeginSnapshotEdgeInsertionsStorageGenerationInstall retains the existing
// projection through selection. The owner uses insertions and appends from
// the same reserved cut as base and publishes only that hidden generation.
func (c *GraphCache[S, T]) BeginSnapshotEdgeInsertionsStorageGenerationInstall(
	candidate *GraphCache[S, T], base *ColdVertexSnapshotBase, insertions *graphstore.SnapshotEdgeInsertions[S],
	appends *SnapshotAddedSourceReuse[S, T],
) (*WholeStateInstall[S, T], error) {
	return c.BeginSnapshotGraphEditsStorageGenerationInstall(candidate, base, nil, insertions, appends)
}

// BeginSnapshotGraphEditsStorageGenerationInstall holds one private stage
// for the proved new Edge buckets and optional disjoint Vertex descriptors.
// All edits must come from the same reserved cut as base.
func (c *GraphCache[S, T]) BeginSnapshotGraphEditsStorageGenerationInstall(
	candidate *GraphCache[S, T], base *ColdVertexSnapshotBase, replacement *graphstore.GraphVertexReplacement[S],
	insertions *graphstore.SnapshotEdgeInsertions[S], appends *SnapshotAddedSourceReuse[S, T],
) (*WholeStateInstall[S, T], error) {
	if insertions == nil || base == nil || !base.reuseVertexReplacementDescriptors {
		return nil, errors.New("graphcache: missing Snapshot Edge insertions")
	}
	stage, err := c.beginReusedStorageGenerationInstall(candidate, base, nil)
	if err != nil {
		return nil, err
	}
	if !c.hasReusableVertexStorageLocked() {
		stage.Abort()
		return nil, graphstore.ErrGenerationChanged
	}
	var commitVertices func()
	if replacement != nil {
		commitVertices, err = c.prepareSnapshotVertexDescriptorsLocked(base, replacement)
		if err != nil {
			stage.Abort()
			return nil, err
		}
	}
	type coldBucket struct {
		key    graphstore.EdgeKey[S]
		weight *weight
	}
	var buckets []coldBucket
	for key, fold := range insertions.Buckets() {
		if !c.canInstallSnapshotEdgeLocked(key, insertions.SourceIDs(key)) {
			stage.Abort()
			return nil, graphstore.ErrGenerationChanged
		}
		bucket := projectStoredBucket(graphstore.Edge{}, fold)
		if bucket == nil {
			stage.Abort()
			return nil, graphstore.ErrGenerationChanged
		}
		buckets = append(buckets, coldBucket{key, bucket})
	}
	if len(buckets) == 0 {
		stage.Abort()
		return nil, graphstore.ErrGenerationChanged
	}
	expected := insertions.ExistingSourceAppends()
	if (len(expected) != 0) != (appends != nil) {
		stage.Abort()
		return nil, graphstore.ErrGenerationChanged
	}
	if appends != nil {
		if len(expected) != len(appends.proofs) {
			stage.Abort()
			return nil, graphstore.ErrGenerationChanged
		}
		for _, proof := range appends.proofs {
			if expected[proof.key] != proof.insertions {
				stage.Abort()
				return nil, graphstore.ErrGenerationChanged
			}
		}
		stage.finishSourceFolds, err = appends.beginLocked(c)
		if err != nil {
			stage.Abort()
			return nil, err
		}
	}
	stage.commitDescriptors = func() {
		if commitVertices != nil {
			commitVertices()
		}
		c.edges.mu.Lock()
		defer c.edges.mu.Unlock()
		for _, bucket := range buckets {
			c.installRecoveredBucket(bucket.key, bucket.weight)
		}
	}
	return stage, nil
}

func (c *GraphCache[S, T]) canInstallSnapshotEdgeBucketLocked(key graphstore.EdgeKey[S], sources iter.Seq[[24]byte]) bool {
	if c.edges.bucket(key.Tail, key.Head) != nil || c.edgeHasFloorsLocked(key) {
		return false
	}
	for id := range sources {
		contribution := EdgeContributionKey[S]{Tail: key.Tail, Head: key.Head, ContribID: id}
		if _, retained := c.edgeContributionTombstoneLocked(contribution); retained {
			return false
		}
	}
	return c.StorageError() == nil
}

func (c *GraphCache[S, T]) canInstallSnapshotEdgeLocked(key graphstore.EdgeKey[S], sources iter.Seq[[24]byte]) bool {
	if !c.canInstallSnapshotEdgeBucketLocked(key, sources) {
		return false
	}
	for _, endpoint := range [...]S{key.Tail, key.Head} {
		_, expiration, present, cold := c.vertices.PeekResident(endpoint)
		if !present || !cold || !expiration.IsZero() {
			return false
		}
	}
	return true
}

// BeginStorageGenerationInstallWithSourceAppends holds the certified cold
// projection and the affected folds until the durable selector succeeds.
func (c *GraphCache[S, T]) BeginStorageGenerationInstallWithSourceAppends(
	candidate *GraphCache[S, T], base *ColdVertexSnapshotBase, appends *SnapshotAddedSourceReuse[S, T],
) (*WholeStateInstall[S, T], error) {
	if appends == nil {
		return nil, errors.New("graphcache: missing certified Source appends")
	}
	return c.beginReusedStorageGenerationInstall(candidate, base, &appends.snapshotSourceFoldReuse)
}

// BeginStorageGenerationInstallWithEdgeReset keeps the verified Reset
// replacements private until the selector that publishes the baseline.
func (c *GraphCache[S, T]) BeginStorageGenerationInstallWithEdgeReset(
	candidate *GraphCache[S, T], base *ColdVertexSnapshotBase, reset *SnapshotEdgeResetReuse[S, T],
) (*WholeStateInstall[S, T], error) {
	if reset == nil || reset.snapshotSourceFoldReuse == nil {
		return nil, errors.New("graphcache: missing certified Edge Reset")
	}
	return c.beginReusedStorageGenerationInstall(candidate, base, reset.snapshotSourceFoldReuse)
}

func (c *GraphCache[S, T]) beginReusedStorageGenerationInstall(
	candidate *GraphCache[S, T], base *ColdVertexSnapshotBase, folds *snapshotSourceFoldReuse[S, T],
) (*WholeStateInstall[S, T], error) {
	if base == nil || !base.reuseDescriptors {
		return nil, errors.New("graphcache: missing certified storage projection base")
	}
	stage, err := c.beginWholeStateInstall(candidate, base, nil, 0)
	if err != nil || folds == nil {
		return stage, err
	}
	stage.finishSourceFolds, err = folds.beginLocked(c)
	if err != nil {
		stage.Abort()
		return nil, err
	}
	return stage, nil
}

func (c *GraphCache[S, T]) beginWholeStateInstall(candidate *GraphCache[S, T], equivalent *ColdVertexSnapshotBase,
	target *graphstore.Generation, sealedDetachedLineage uint64,
) (*WholeStateInstall[S, T], error) {
	if c == nil || candidate == nil || c == candidate ||
		c.publicationGate == nil || candidate.publicationGate == nil {
		return nil, errors.New("graphcache: whole-state install requires distinct staged caches")
	}

	candidate.mu.RLock()
	candidate.searchCommitMu.RLock()
	candidateRetainsEdgeHistory := candidate.retainDanglingEdgeHistory
	candidateDefaultTTL := candidate.defaultTTL
	candidateCausalLimits := candidate.causalLimits
	candidateHasPrefixIndex := candidate.prefixKeys != nil
	candidateHasSearchIndex := candidate.searchIndex != nil
	candidateHasAbsences := candidate.hasPendingVertexAbsencesLocked()
	candidateStore := candidate.storage
	candidateOmission := candidateStore.vertexOmissionPolicy()
	var next graphCacheWholeState[S, T]
	var materialized materializedVertexFloors
	if equivalent == nil {
		next = candidate.wholeStateLocked()
		// Only a detached restore can normalize floors that are still
		// represented differently in its physical rows.
		if candidate.storage != nil {
			materialized = candidate.storage.materializedVertexFloors
		}
	}
	candidate.searchCommitMu.RUnlock()
	candidate.mu.RUnlock()

	c.mu.Lock()
	c.publicationGate.Lock()
	c.searchCommitMu.Lock()
	var err error
	receiverOmission := c.storage.vertexOmissionPolicy()
	switch {
	case c.hasPendingVertexAbsencesLocked() || candidateHasAbsences:
		err = ErrStoredVertexAbsencePending
	case sealedDetachedLineage != 0 && (target == nil || !c.usesSettledUnprojectedEdgeHeadersLocked() ||
		c.storage.settledEdgeHeaderLineage != sealedDetachedLineage):
		err = graphstore.ErrGenerationChanged
	case sealedDetachedLineage == 0 && c.storage != nil && c.storage.settledEdgeHeaderLineage != 0 &&
		(equivalent == nil || equivalent.edgePartition == nil):
		// A partitioned Edge projection can move only through a selected
		// rebuild that proves and rebinds its durable topology.
		err = graphstore.ErrGenerationChanged
	case c.retainDanglingEdgeHistory != candidateRetainsEdgeHistory ||
		c.defaultTTL != candidateDefaultTTL ||
		c.causalLimits != candidateCausalLimits ||
		(c.prefixKeys != nil) != candidateHasPrefixIndex ||
		(c.searchIndex != nil) != candidateHasSearchIndex:
		err = errors.New("graphcache: whole-state candidate policy differs")
	case target != nil && (c.storage == nil || c.storage.db != target.Database() || c.storage.expectedGeneration != 0 ||
		candidateStore == nil || candidateStore.db != target.Database() || candidateStore.expectedGeneration != target.ID() ||
		receiverOmission != candidateOmission):
		err = graphstore.ErrGenerationChanged
	case target == nil && equivalent == nil && (receiverOmission != 0 || candidateOmission != 0):
		err = graphstore.ErrGenerationChanged
	case equivalent != nil && (c.storage == nil || c.storage.db != equivalent.db || c.storage.expectedGeneration != 0 ||
		c.searchIndex != nil || !c.storage.ownsEdgeReaders(c.edges) || c.storage.hasDetachedReset.Load()):
		err = errors.New("graphcache: equivalent whole-state install requires the bound storage projection")
	case equivalent != nil:
		// A retained older pin can still be read, but only the active
		// revision may authorize reuse of the current descriptors.
		var active *graphstore.ReadView
		active, err = c.storage.read()
		if err == nil {
			if !equivalent.Matches(active) {
				err = graphstore.ErrGenerationChanged
			}
			if closeErr := active.Close(); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
	}
	if err != nil {
		c.searchCommitMu.Unlock()
		c.publicationGate.Unlock()
		c.mu.Unlock()
		return nil, err
	}
	if equivalent != nil {
		return &WholeStateInstall[S, T]{cache: c, reuseStorageProjection: true}, nil
	}
	previous := c.wholeStateLocked()
	next.preserveLifetimeLocked(c)
	stage := &WholeStateInstall[S, T]{
		cache: c, previous: previous, materializedVertexFloors: materialized, requiresStorageSelector: target != nil,
	}
	c.installWholeStateLocked(next)
	return stage, nil
}

func (state *graphCacheWholeState[S, T]) preserveLifetimeLocked(c *GraphCache[S, T]) {
	state.vertexHLCHighWater = max(state.vertexHLCHighWater, c.vertexHLCHighWater)
	state.vertexHighWater = max(state.vertexHighWater, c.vertexCausalHighWater)
	state.edgeHighWater = max(state.edgeHighWater, c.edgeCausalHighWater)
	state.vertexBytesHighWater = max(state.vertexBytesHighWater, c.vertexCausalBytesHighWater)
	state.edgeBytesHighWater = max(state.edgeBytesHighWater, c.edgeCausalBytesHighWater)
	state.vertexRejected = c.vertexCausalRejected
	state.edgeRejected = c.edgeCausalRejected
}

func (c *GraphCache[S, T]) wholeStateLocked() graphCacheWholeState[S, T] {
	var largeVertices map[S]struct{}
	if c.storage != nil {
		largeVertices = c.storage.largeVertexDescriptors
	}
	return graphCacheWholeState[S, T]{
		vertices:               c.vertices,
		vertexCount:            c.vertexCountLocked(),
		largeVertexDescriptors: largeVertices,
		edges:                  c.edges,
		dict:                   c.dict,

		prefixIndex:   c.prefixIndex,
		headByTail:    c.headByTail,
		searchIndex:   c.searchIndex,
		searchExtract: c.searchExtract,

		vertexHLC:                      c.vertexHLC,
		vertexHLCHighWater:             c.vertexHLCHighWater,
		vertexTombstones:               c.vertexTombstones,
		vertexTombstoneEdits:           c.vertexTombstoneEdits,
		vertexDeadlinesOwnMembership:   c.vertexDeadlinesOwnMembership,
		edgeContributionTombstones:     c.edgeContributionTombstones,
		durableContributionTombstones:  c.durableContributionTombstones,
		vertexDeadlines:                c.vertexTombstoneDeadlines,
		durableVertexTombstones:        c.durableVertexTombstones,
		edgeDeadlines:                  c.edgeTombstoneDeadlines,
		vertexDeadlineBytes:            c.vertexTombstoneDeadlineBytes,
		edgeDeadlineBytes:              c.edgeTombstoneDeadlineBytes,
		edgeContributionTombstoneBytes: c.edgeContributionTombstoneBytes,

		vertexBarriers:     c.vertexCausalBarriers,
		vertexBarrierEdits: c.vertexBarrierEdits,
		vertexBarrierCount: c.vertexBarrierCount,
		edgeBarriers:       c.edgeCausalBarriers,

		vertexIdentities:     c.vertexCausalIdentityCount,
		edgeIdentities:       c.edgeCausalIdentityCount,
		vertexUsageBytes:     c.vertexCausalUsageBytes,
		edgeUsageBytes:       c.edgeCausalUsageBytes,
		vertexHighWater:      c.vertexCausalHighWater,
		edgeHighWater:        c.edgeCausalHighWater,
		vertexBytesHighWater: c.vertexCausalBytesHighWater,
		edgeBytesHighWater:   c.edgeCausalBytesHighWater,
		vertexRejected:       c.vertexCausalRejected,
		edgeRejected:         c.edgeCausalRejected,
	}
}

func (c *GraphCache[S, T]) installWholeStateLocked(state graphCacheWholeState[S, T]) {
	c.vertices = state.vertices
	if c.storage != nil {
		c.storage.vertexCount = state.vertexCount
		c.storage.largeVertexDescriptors = state.largeVertexDescriptors
	}
	c.edges = state.edges
	c.dict = state.dict

	c.prefixIndex = state.prefixIndex
	c.headByTail = state.headByTail
	c.searchIndex = state.searchIndex
	c.searchExtract = state.searchExtract

	c.vertexHLC = state.vertexHLC
	c.vertexHLCHighWater = state.vertexHLCHighWater
	c.vertexTombstones = state.vertexTombstones
	c.vertexTombstoneEdits = state.vertexTombstoneEdits
	c.vertexDeadlinesOwnMembership = state.vertexDeadlinesOwnMembership
	c.edgeContributionTombstones = state.edgeContributionTombstones
	c.durableContributionTombstones = state.durableContributionTombstones
	c.contributionTombstonesPresent.Store(c.contributionTombstoneCountLocked() > 0)
	c.vertexTombstoneDeadlines = state.vertexDeadlines
	c.durableVertexTombstones = state.durableVertexTombstones
	c.edgeTombstoneDeadlines = state.edgeDeadlines
	c.vertexTombstoneDeadlineBytes = state.vertexDeadlineBytes
	c.edgeTombstoneDeadlineBytes = state.edgeDeadlineBytes
	c.edgeContributionTombstoneBytes = state.edgeContributionTombstoneBytes

	c.vertexCausalBarriers = state.vertexBarriers
	c.vertexBarrierEdits = state.vertexBarrierEdits
	c.vertexBarrierCount = state.vertexBarrierCount
	c.edgeCausalBarriers = state.edgeBarriers

	c.vertexCausalIdentityCount = state.vertexIdentities
	c.edgeCausalIdentityCount = state.edgeIdentities
	c.vertexCausalUsageBytes = state.vertexUsageBytes
	c.edgeCausalUsageBytes = state.edgeUsageBytes
	c.vertexCausalHighWater = state.vertexHighWater
	c.edgeCausalHighWater = state.edgeHighWater
	c.vertexCausalBytesHighWater = state.vertexBytesHighWater
	c.edgeCausalBytesHighWater = state.edgeBytesHighWater
	c.vertexCausalRejected = state.vertexRejected
	c.edgeCausalRejected = state.edgeRejected
}

// Commit publishes the staged state and releases the already-held locks.
func (s *WholeStateInstall[S, T]) Commit() {
	if s == nil || s.closed {
		return
	}
	if s.requiresStorageSelector || s.finishSourceFolds != nil || s.commitDescriptors != nil {
		// A stored image or reused descriptors must follow the durable selector.
		s.Abort()
		return
	}
	// The incremental sweep names dictionary IDs from the previous graph.
	s.cache.gcSweepPlan = nil
	s.cache.gcSweepPos = 0
	s.closed = true
	s.cache.searchCommitMu.Unlock()
	s.cache.publicationGate.Unlock()
	s.cache.mu.Unlock()
}

// CommitStorageGeneration finishes an install after its durable generation
// has been selected. Bind all cold reads to the receiver's store while graph
// and search readers are still excluded.
func (s *WholeStateInstall[S, T]) CommitStorageGeneration() {
	if s == nil || s.closed {
		return
	}
	s.finishStorageGenerationLocked()
	s.Commit()
}

func (s *WholeStateInstall[S, T]) finishStorageGenerationLocked() {
	if s.finishSourceFolds != nil {
		s.finishSourceFolds(true)
		s.finishSourceFolds = nil
	}
	if s.commitDescriptors != nil {
		s.commitDescriptors()
		s.commitDescriptors = nil
	}
	if s.reuseStorageProjection {
		s.cache.resetStorageGenerationMaintenanceLocked()
	} else if s.cache.storage != nil {
		// Detached candidates currently restore their Edge deadline heap.
		// Keep the serving residency policy, and adopt what this cut built.
		s.cache.storage.omitsSettledEdgeTombstoneDeadlines = false
		s.cache.vertexHLCHighWater = max(s.cache.vertexHLCHighWater, len(s.previous.vertexHLC))
		s.cache.storageGenerationPublishedLocked(s.materializedVertexFloors)
	}
	s.requiresStorageSelector = false
}

// Abort restores the exact pre-install state and releases the visibility
// locks. It is safe after Commit and may be deferred as a panic guard.
func (s *WholeStateInstall[S, T]) Abort() {
	if s == nil || s.closed {
		return
	}
	if s.finishSourceFolds != nil {
		s.finishSourceFolds(false)
		s.finishSourceFolds = nil
	}
	s.commitDescriptors = nil
	if !s.reuseStorageProjection {
		s.cache.installWholeStateLocked(s.previous)
	}
	s.closed = true
	s.cache.searchCommitMu.Unlock()
	s.cache.publicationGate.Unlock()
	s.cache.mu.Unlock()
}
