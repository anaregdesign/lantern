package graphcache

import (
	"cmp"
	"context"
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
	bytes   int
}

type snapshotNewProtectedEdge[S comparable] struct {
	key     graphstore.EdgeKey[S]
	sources map[[24]byte]graphstore.Source
}

// Called only after accepting a protected Source on a previously absent
// bucket. The witness covers a bounded Source set on exactly one new bucket.
func (s *VertexGraphSnapshot[S, T]) recordNewProtectedEdge(key graphstore.EdgeKey[S], source graphstore.SourceEntry) {
	if s.coldBase == nil || s.newEdgeIneligible {
		return
	}
	plan := s.newProtectedEdge
	var outsideBucket bool
	if plan != nil {
		_, duplicate := plan.sources[source.ID.ContribID]
		outsideBucket = plan.key != key || duplicate || len(plan.sources) == maxSnapshotAddedSources
	}
	if outsideBucket || key.Tail == key.Head || source.ID.Ordinal != 0 || source.ID.ContribID == ([24]byte{}) ||
		!source.Source.Expiration.IsZero() || source.Source.Weight == 0 || len(key.Tail)+len(key.Head) > maxSnapshotAddedBytes/8 {
		s.newProtectedEdge = nil
		s.newEdgeIneligible = true
		return
	}
	if plan == nil {
		plan = &snapshotNewProtectedEdge[S]{key: key, sources: make(map[[24]byte]graphstore.Source)}
		s.newProtectedEdge = plan
	}
	plan.sources[source.ID.ContribID] = source.Source
}

// CompareNewProtectedEdge admits the raw insertion only if it is the exact
// Source set accepted with NoEndpointCreation by this completed native replay.
func (s *VertexGraphSnapshot[S, T]) CompareNewProtectedEdge(
	active, staged graphstore.GenerationRows,
) (*graphstore.SnapshotEdgeInsertion[S], error) {
	proof := s.newProtectedEdge
	if !s.finished || s.failure != nil || proof == nil {
		return nil, nil
	}
	plan, err := s.rows.CompareSnapshotEdgeInsertion(s.ctx, active, staged, s.now)
	if err != nil || !plan.MatchesSources(proof.key, proof.sources) {
		return nil, err
	}
	return plan, nil
}

func (s *VertexGraphSnapshot[S, T]) recordAddedSource(key graphstore.EdgeKey[S], row graphstore.SourceEntry, protectedExisting bool) {
	plan := s.addedSources
	if plan == nil {
		return
	}
	identity := EdgeContributionKey[S]{Tail: key.Tail, Head: key.Head, ContribID: row.ID.ContribID}
	_, duplicate := plan.sources[identity]
	// Charge logical endpoint bytes per Source even when several Sources
	// share the same frame or Edge key.
	cost := len(key.Tail) + len(key.Head)
	if !protectedExisting || row.ID.IsReset() || !cache.IsLiveAt(row.Source.Expiration, s.now) || duplicate ||
		len(plan.sources) == maxSnapshotAddedSources || cost > maxSnapshotAddedBytes-plan.bytes {
		s.addedSources = nil
		return
	}
	if plan.sources == nil {
		plan.sources = make(map[EdgeContributionKey[S]]graphstore.Source)
		plan.counts = make(map[graphstore.EdgeKey[S]]int)
	}
	plan.sources[identity] = row.Source
	plan.counts[key]++
	plan.bytes += cost
}

// AddedSourceInsertions describes the exact additional rows observed during
// replay. The complete Graph comparison must succeed before this witness can
// prepare in-place changes to the serving graph.
func (s *VertexGraphSnapshot[S, T]) AddedSourceInsertions() (*graphstore.GraphSourceInsertions, error) {
	plan := s.addedSources
	if !s.finished || s.failure != nil || plan == nil || len(plan.sources) == 0 {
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

type snapshotAddedSourceFold[S comparable] struct {
	key            graphstore.EdgeKey[S]
	weight         *weight
	tailID, headID vertexID
	header         graphstore.Edge
	before, after  graph.EdgeSummary
	insertions     int
}

// PrepareAddedSourceReuse reads only the affected committed buckets from
// the finished staged cut. Callers must already have proved the complete
// raw Graph difference contains only AddedSourceInsertions.
func (s *VertexGraphSnapshot[S, T]) PrepareAddedSourceReuse(c *GraphCache[S, T]) (func() (func(bool), error), error) {
	if !s.finished || s.failure != nil || s.addedSources == nil {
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
		proof := &proofs[i]
		header, found, err := staged.GetEdge(proof.key)
		if err != nil || !found || header != proof.header {
			return nil, err
		}
		fold, err := staged.SummarizeEdgeSources(ctx, proof.key, header, at)
		if err != nil {
			return nil, err
		}
		if fold.Count-proof.before.Count != proof.insertions || fold.Count != fold.Retained.Count {
			return nil, nil
		}
		// Cache the exact first deadline with the fold. On expiry the cold
		// reader recomputes from the selected ordered Source rows.
		proof.after = fold.EdgeSummary
	}
	return &SnapshotAddedSourceReuse[S, T]{cache: c, store: store, proofs: proofs}, nil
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
		proof := snapshotAddedSourceFold[S]{
			key: key, weight: w, tailID: tail, headID: head,
			header: graphstore.Edge{HLC: w.lastHLC, LastOrdinal: w.lastOrdinal}, before: w.fold,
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

func (r *SnapshotAddedSourceReuse[S, T]) begin() (func(bool), error) {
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
func (r *SnapshotAddedSourceReuse[S, T]) beginLocked(c *GraphCache[S, T]) (func(bool), error) {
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
			}
		}
		release(len(r.proofs))
	}, nil
}
