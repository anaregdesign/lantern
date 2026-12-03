package graphcache

import (
	"cmp"
	"context"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
)

// This limit is only for descriptor reuse. The normal hidden writer and
// detached projection still handle the complete admitted Snapshot.
const (
	maxSnapshotAddedSources = graphstore.MaxSnapshotSourceAppends
	maxSnapshotAddedBytes   = graphstore.MaxSnapshotSourceAppendKeyBytes
)

type snapshotAddedSources[S comparable] struct {
	sources map[EdgeContributionKey[S]]graphstore.Source
	counts  map[graphstore.EdgeKey[S]]int
	newKeys map[graphstore.EdgeKey[S]]bool
	bytes   int
}

func (s *VertexGraphSnapshot[S, T]) recordAddedSource(key graphstore.EdgeKey[S], row graphstore.SourceEntry, protected, existing bool) {
	plan := s.addedSources
	if plan == nil {
		return
	}
	identity := EdgeContributionKey[S]{Tail: key.Tail, Head: key.Head, ContribID: row.ID.ContribID}
	_, duplicate := plan.sources[identity]
	// Charge logical endpoint bytes per Source even when several Sources
	// share the same frame or Edge key. The raw proof further charges both
	// complete canonical storage keys.
	cost := len(key.Tail) + len(key.Head)
	if !protected || row.ID.Ordinal != 0 || row.ID.ContribID == ([24]byte{}) ||
		!cache.IsLiveAt(row.Source.Expiration, s.now) || duplicate ||
		len(plan.sources) == maxSnapshotAddedSources || cost > maxSnapshotAddedBytes-plan.bytes ||
		!existing && (key.Tail == key.Head || !row.Source.Expiration.IsZero() || row.Source.Weight == 0) ||
		plan.counts[key] != 0 && plan.newKeys[key] == existing {
		s.addedSources = nil
		return
	}
	if plan.sources == nil {
		plan.sources = make(map[EdgeContributionKey[S]]graphstore.Source)
		plan.counts = make(map[graphstore.EdgeKey[S]]int)
	}
	if !existing {
		if plan.newKeys == nil {
			plan.newKeys = make(map[graphstore.EdgeKey[S]]bool)
		}
		plan.newKeys[key] = true
	}
	plan.sources[identity] = row.Source
	plan.counts[key]++
	plan.bytes += cost
}

// CompareProtectedGraphInsertions requires the exact protected Source effects
// and newly created buckets from the completed native replay.
func (s *VertexGraphSnapshot[S, T]) CompareProtectedGraphInsertions(
	active, staged graphstore.GenerationRows,
) (plan *graphstore.SnapshotGraphEdits[S], edgeCountChanged bool, err error) {
	proof := s.addedSources
	if !s.finished || s.failure != nil || proof == nil || len(proof.newKeys) == 0 {
		return nil, false, nil
	}
	plan, edgeCountChanged, err = s.rows.CompareSnapshotGraphInsertions(s.ctx, active, staged, s.now)
	if err != nil || plan == nil {
		return nil, edgeCountChanged, err
	}
	if !plan.Insertions.MatchesSources(proof.newKeys, len(proof.sources), func(key graphstore.EdgeKey[S], id [24]byte) (graphstore.Source, bool) {
		row, found := proof.sources[EdgeContributionKey[S]{Tail: key.Tail, Head: key.Head, ContribID: id}]
		return row, found
	}) {
		return nil, edgeCountChanged, nil
	}
	return plan, edgeCountChanged, nil
}

// AddedSourceInsertions describes the exact additional rows observed during
// replay. The complete Graph comparison must succeed before this witness can
// prepare in-place changes to the serving graph.
func (s *VertexGraphSnapshot[S, T]) AddedSourceInsertions() (*graphstore.GraphSourceInsertions, error) {
	plan := s.addedSources
	if !s.finished || s.failure != nil || plan == nil || len(plan.sources) == 0 || len(plan.newKeys) != 0 {
		return nil, nil
	}
	keys := make([]graphstore.EdgeKey[S], 0, len(plan.counts))
	for key := range plan.counts {
		keys = append(keys, key)
	}
	return s.rows.SourceInsertionsForEdges(s.target.ID(), keys, len(plan.sources), func(key graphstore.EdgeKey[S], id [24]byte) (graphstore.Source, bool) {
		source, found := plan.sources[EdgeContributionKey[S]{Tail: key.Tail, Head: key.Head, ContribID: id}]
		return source, found
	})
}

// SparseSnapshotEdgeInsertion holds one proved new bucket. Isolated
// endpoints need cold slots after selection. Already connected omitted
// endpoints keep using their durable rows without a slot.
type SparseSnapshotEdgeInsertion[S comparable, T any] struct {
	graph      *GraphCache[S, T]
	base       *ColdVertexSnapshotBase
	target     *graphstore.Generation
	insertions *graphstore.SnapshotEdgeInsertions[S]
	key        graphstore.EdgeKey[S]
	bucket     *weight
	endpoints  [2]snapshotInsertionEndpoint
}

type snapshotInsertionEndpoint uint8

const (
	snapshotInsertionCold snapshotInsertionEndpoint = iota + 1
	snapshotInsertionPromote
	snapshotInsertionConnectedOmission
)

// PrepareSparseSnapshotEdgeInsertion verifies omitted endpoints on the same
// active cut as the sealed GraphOnly new-bucket proof. Mixed Vertex changes,
// existing Source appends and multiple new buckets remain outside this path.
func (c *GraphCache[S, T]) PrepareSparseSnapshotEdgeInsertion(
	ctx context.Context, active *graphstore.ReadView, base *ColdVertexSnapshotBase, target *graphstore.Generation, edits *graphstore.SnapshotGraphEdits[S],
) (*SparseSnapshotEdgeInsertion[S, T], error) {
	if !base.CanReuseSparseColdProjection(active) || target == nil || target.Database() != active.Database() ||
		edits == nil || edits.Insertions == nil || edits.Vertices != nil || edits.Resets != nil || len(edits.Insertions.ExistingSourceAppends()) != 0 {
		return nil, nil
	}
	var key graphstore.EdgeKey[S]
	var fold graph.EdgeSummary
	count := 0
	for candidate, summary := range edits.Insertions.Buckets() {
		if count != 0 {
			return nil, nil
		}
		key, fold = candidate, summary
		count++
	}
	if count == 0 {
		return nil, nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.storage == nil || c.storage.db != active.Database() || !c.storage.readsOmittedVertexSlots() || c.hasPendingVertexAbsencesLocked() {
		return nil, nil
	}
	if active.Revision != active.Database().CommittedRevision() {
		return nil, graphstore.ErrGenerationChanged
	}
	var endpoints [2]snapshotInsertionEndpoint
	for i, endpoint := range [...]S{key.Tail, key.Head} {
		proof, err := c.snapshotInsertionEndpointLocked(ctx, active, endpoint)
		if errors.Is(err, graphstore.ErrGenerationChanged) {
			return nil, nil
		}
		if err != nil || proof == 0 {
			return nil, err
		}
		endpoints[i] = proof
	}
	if endpoints[0] == snapshotInsertionCold && endpoints[1] == snapshotInsertionCold {
		return nil, nil
	}
	bucket := projectStoredBucket(graphstore.Edge{}, fold)
	if bucket == nil {
		return nil, nil
	}
	return &SparseSnapshotEdgeInsertion[S, T]{graph: c, base: base, target: target, insertions: edits.Insertions, key: key, bucket: bucket, endpoints: endpoints}, nil
}

func (c *GraphCache[S, T]) snapshotInsertionEndpointLocked(ctx context.Context, active *graphstore.ReadView, endpoint S) (snapshotInsertionEndpoint, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	slot := c.appliedVertexSlotLocked(endpoint)
	if slot.kind == appliedVertexCold && slot.expiration.IsZero() {
		return snapshotInsertionCold, nil
	}
	if slot.kind != appliedVertexMissing {
		return 0, nil
	}
	rows := c.storage.rows
	meta, found, err := rows.GetVertexMetadata(active.Snapshot, active.Generation, endpoint)
	if err != nil || !found || !meta.Expiration.IsZero() {
		return 0, err
	}
	if c.isolatedVertexLocked(endpoint) {
		before := storedEdgeEndpointBefore{meta: meta, present: true}
		if err := c.checkStoredFirstBucketEndpointLocked(ctx, active, endpoint, slot.kind, before, storedVertexBefore{}); err != nil {
			return 0, err
		}
		return snapshotInsertionPromote, nil
	}
	row, err := readVertexPrimaryMatching(rows, active.Snapshot, active.Generation, endpoint, meta, true)
	if err != nil {
		return 0, err
	}
	if err := c.checkOmittedConnectedSnapshotVertexLocked(ctx, active, endpoint, row); err != nil {
		return 0, err
	}
	return snapshotInsertionConnectedOmission, nil
}

// Begin rechecks the serving slots behind the common publication owner. The
// reserved revision and the Source rows are checked by the durable selector.
func (p *SparseSnapshotEdgeInsertion[S, T]) Begin(
	ctx context.Context, graph *GraphCache[S, T], candidate *GraphCache[S, T], target *graphstore.Generation, insertions *graphstore.SnapshotEdgeInsertions[S],
) (*WholeStateInstall[S, T], error) {
	if p == nil || p.graph != graph || p.target != target || p.insertions != insertions {
		return nil, graphstore.ErrGenerationChanged
	}
	stage, err := graph.beginReusedStorageGenerationInstall(candidate, p.base, nil)
	if err != nil {
		return nil, err
	}
	if !graph.hasReusableVertexStorageLocked() || !graph.storage.readsOmittedVertexSlots() ||
		!graph.canInstallSnapshotEdgeBucketLocked(p.key, insertions.SourceIDs(p.key)) {
		stage.Abort()
		return nil, graphstore.ErrGenerationChanged
	}
	err = graph.storage.db.WithReadView(func(active *graphstore.ReadView) error {
		if !p.base.Matches(active) {
			return graphstore.ErrGenerationChanged
		}
		for i, key := range [...]S{p.key.Tail, p.key.Head} {
			proof, err := graph.snapshotInsertionEndpointLocked(ctx, active, key)
			if err != nil {
				return err
			}
			if proof != p.endpoints[i] {
				return graphstore.ErrGenerationChanged
			}
		}
		return ctx.Err()
	})
	if err != nil {
		stage.Abort()
		return nil, err
	}
	stage.commitDescriptors = func() {
		graph.edges.mu.Lock()
		defer graph.edges.mu.Unlock()
		graph.installRecoveredBucket(p.key, p.bucket)
		for i, key := range [...]S{p.key.Tail, p.key.Head} {
			if p.endpoints[i] == snapshotInsertionPromote {
				// Reuse the new dictionary key. The permanent primary already
				// owns its physical census and original HLC in both cuts.
				graph.materializeOmittedEndpointLocked(key, time.Time{})
			}
		}
	}
	return stage, nil
}

type snapshotAddedSourceFold[S comparable] struct {
	key            graphstore.EdgeKey[S]
	weight         *weight
	tailID, headID vertexID
	header         graphstore.Edge
	nextHeader     graphstore.Edge
	before, after  graph.EdgeSummary
	insertions     int
}

// PrepareAddedSourceReuse reads only the affected committed buckets from
// the finished staged cut. Callers must already have proved the complete
// raw Graph difference contains only AddedSourceInsertions.
func (s *VertexGraphSnapshot[S, T]) PrepareAddedSourceReuse(c *GraphCache[S, T]) (func() (func(bool), error), error) {
	if !s.finished || s.failure != nil || s.addedSources == nil || len(s.addedSources.newKeys) != 0 {
		return nil, nil
	}
	var reuse *SnapshotAddedSourceReuse[S, T]
	err := s.target.Inspect(s.ctx, func(_, staged graphstore.GenerationRows) error {
		var err error
		reuse, err = c.PrepareSnapshotAddedSourceReuse(s.ctx, s.target.Database(), s.rows.Recovery(staged), s.addedSources.counts, s.now)
		return err
	})
	if err != nil || reuse == nil {
		return nil, err
	}
	return reuse.begin, nil
}

// SnapshotAddedSourceReuse holds canonical folds for the affected existing
// buckets. It contains no new topology, endpoint, or Search descriptors.
type SnapshotAddedSourceReuse[S comparable, T any] struct {
	snapshotSourceFoldReuse[S, T]
}

type snapshotSourceFoldReuse[S comparable, T any] struct {
	cache  *GraphCache[S, T]
	store  *storageResidency[S, T]
	proofs []snapshotAddedSourceFold[S]
}

// PrepareSnapshotAddedSourceReuse requires a proved exact, bounded append-only
// raw Graph diff against the certified active cut. It checks every affected
// cold bucket and reads the canonical fold from that same staged cut.
func (c *GraphCache[S, T]) PrepareSnapshotAddedSourceReuse(
	ctx context.Context, db *graphstore.DB, staged graphstore.RecoveryRows[S, T],
	counts map[graphstore.EdgeKey[S]]int, at time.Time,
) (*SnapshotAddedSourceReuse[S, T], error) {
	proofs, store := c.captureAddedSourceFolds(db, counts)
	if len(proofs) == 0 {
		return nil, nil
	}
	for i := range proofs {
		if matched, err := prepareSnapshotSourceAppend(ctx, staged, &proofs[i], at); err != nil || !matched {
			return nil, err
		}
	}
	return &SnapshotAddedSourceReuse[S, T]{
		snapshotSourceFoldReuse: snapshotSourceFoldReuse[S, T]{cache: c, store: store, proofs: proofs},
	}, nil
}

func prepareSnapshotSourceAppend[S comparable, T any](
	ctx context.Context, staged graphstore.RecoveryRows[S, T], proof *snapshotAddedSourceFold[S], at time.Time,
) (bool, error) {
	header, found, err := staged.GetEdge(proof.key)
	if err != nil || !found || header != proof.header {
		return false, err
	}
	fold, err := staged.SummarizeEdgeSources(ctx, proof.key, header, at)
	if err != nil || fold.Count-proof.before.Count != proof.insertions || fold.Count != fold.Retained.Count {
		return false, err
	}
	// Cache the exact first deadline with the fold. On expiry the cold
	// reader recomputes from the selected ordered Source rows.
	proof.after = fold.EdgeSummary
	return true, nil
}

func (c *GraphCache[S, T]) captureAddedSourceFolds(
	db *graphstore.DB, counts map[graphstore.EdgeKey[S]]int,
) ([]snapshotAddedSourceFold[S], *storageResidency[S, T]) {
	if c == nil || c.publicationGate == nil || len(counts) == 0 || len(counts) > maxSnapshotAddedSources {
		return nil, nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.storage == nil || c.storage.db != db || !c.cleanAddedSourceBase(c.storage) {
		return nil, nil
	}
	proofs := make([]snapshotAddedSourceFold[S], 0, len(counts))
	seen := make(map[*weight]struct{}, len(counts))
	total := 0
	for key, inserts := range counts {
		if inserts <= 0 || inserts > maxSnapshotAddedSources-total {
			return nil, nil
		}
		total += inserts
		tail, head, resolved := c.edges.lookupIDs(key.Tail, key.Head)
		w := c.edges.bucket(key.Tail, key.Head)
		if !resolved || w == nil {
			return nil, nil
		}
		if _, duplicate := seen[w]; duplicate {
			return nil, nil
		}
		seen[w] = struct{}{}
		w.mu.Lock()
		header := graphstore.Edge{HLC: w.lastHLC, LastOrdinal: w.lastOrdinal}
		proof := snapshotAddedSourceFold[S]{
			key: key, weight: w, tailID: tail, headID: head,
			header: header, nextHeader: header, before: w.fold,
			insertions: inserts,
		}
		valid := proof.matches()
		w.mu.Unlock()
		if !valid {
			return nil, nil
		}
		proofs = append(proofs, proof)
	}
	slices.SortFunc(proofs, func(a, b snapshotAddedSourceFold[S]) int {
		if tail := cmp.Compare(a.tailID, b.tailID); tail != 0 {
			return tail
		}
		return cmp.Compare(a.headID, b.headID)
	})
	return proofs, c.storage
}

// The caller holds the Graph lock followed by the weight lock.
func (p snapshotAddedSourceFold[S]) matches() bool {
	w := p.weight
	return w.cold && w.reader == nil && len(w.changes) == 0 && len(w.values) == 0 && !w.storedSummaryInvalid &&
		w.lastHLC == p.header.HLC && w.lastOrdinal == p.header.LastOrdinal &&
		w.fold.Count > 0 && w.fold.Count == p.before.Count && w.fold.Earliest.IsZero() &&
		math.Float32bits(w.fold.Weight) == math.Float32bits(p.before.Weight) && matchesStoredSummary(w.fold, p.before)
}

func (c *GraphCache[S, T]) cleanAddedSourceBase(store *storageResidency[S, T]) bool {
	return c.searchIndex == nil && c.storage == store && store.expectedGeneration == 0 &&
		store.sourceOrderVerified.Load() && store.ownsEdgeReaders(c.edges) && !store.hasDetachedReset.Load()
}

func (r *snapshotSourceFoldReuse[S, T]) begin() (func(bool), error) {
	c := r.cache
	c.mu.Lock()
	c.publicationGate.Lock()
	finish, err := r.beginLocked(c)
	if err != nil {
		c.publicationGate.Unlock()
		c.mu.Unlock()
		return nil, err
	}
	closed := false
	return func(selected bool) {
		if closed {
			return
		}
		closed = true
		finish(selected)
		if selected {
			c.resetStorageGenerationMaintenanceLocked()
		}
		c.publicationGate.Unlock()
		c.mu.Unlock()
	}, nil
}

// beginLocked checks the same exact bucket preimage for both Snapshot
// publishers. The caller already holds the Graph and publication locks.
func (r *snapshotSourceFoldReuse[S, T]) beginLocked(c *GraphCache[S, T]) (func(bool), error) {
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	if r.cache != c || !c.cleanAddedSourceBase(r.store) {
		return nil, graphstore.ErrGenerationChanged
	}
	for _, proof := range r.proofs {
		tail, head, found := c.edges.lookupIDs(proof.key.Tail, proof.key.Head)
		if !found || tail != proof.tailID || head != proof.headID || c.edges.bucket(proof.key.Tail, proof.key.Head) != proof.weight {
			return nil, graphstore.ErrGenerationChanged
		}
	}
	release := func(locked int) {
		for i := locked - 1; i >= 0; i-- {
			r.proofs[i].weight.mu.Unlock()
		}
	}
	for i, proof := range r.proofs {
		proof.weight.mu.Lock()
		if !proof.matches() {
			release(i + 1)
			return nil, graphstore.ErrGenerationChanged
		}
	}
	return func(selected bool) {
		if selected {
			for _, proof := range r.proofs {
				proof.weight.fold = proof.after
				proof.weight.lastHLC = proof.nextHeader.HLC
			}
		}
		release(len(r.proofs))
	}, nil
}
