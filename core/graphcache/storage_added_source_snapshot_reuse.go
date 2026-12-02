package graphcache

import (
	"cmp"
	"math"
	"slices"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
)

// This limit is only for descriptor reuse. The normal hidden writer and
// detached projection still handle the complete admitted Snapshot.
const (
	maxSnapshotAddedSources = 512
	maxSnapshotAddedBytes   = 4 << 20
)

type snapshotAddedSources[S comparable] struct {
	sources map[EdgeContributionKey[S]]graphstore.Source
	counts  map[graphstore.EdgeKey[S]]int
	bytes   int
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
	if !protectedExisting || row.ID.IsReset() || !row.Source.Expiration.IsZero() || duplicate ||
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
	proofs, store := s.captureAddedSourceFolds(c)
	if len(proofs) == 0 {
		return nil, nil
	}
	matches := true
	err := s.target.Inspect(s.ctx, func(_, staged graphstore.GenerationRows) error {
		recovery := s.rows.Recovery(staged)
		for i := range proofs {
			proof := &proofs[i]
			header, found, err := recovery.GetEdge(proof.key)
			if err != nil {
				return err
			}
			if !found || header != proof.header {
				matches = false
				return nil
			}
			fold, err := recovery.SummarizeEdgeSources(s.ctx, proof.key, header, s.now)
			if err != nil {
				return err
			}
			if fold.Count-proof.before.Count != proof.insertions || fold.Count != fold.Retained.Count || !fold.Earliest.IsZero() {
				matches = false
				return nil
			}
			proof.after = fold.EdgeSummary
		}
		return nil
	})
	if err != nil || !matches {
		return nil, err
	}
	return func() (func(bool), error) { return beginAddedSourceReuse(c, store, proofs) }, nil
}

func (s *VertexGraphSnapshot[S, T]) captureAddedSourceFolds(c *GraphCache[S, T]) ([]snapshotAddedSourceFold[S], *storageResidency[S, T]) {
	if !s.finished || s.failure != nil || s.addedSources == nil || c == nil || c.publicationGate == nil {
		return nil, nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.storage == nil || c.storage.db != s.target.Database() || !c.cleanAddedSourceBase(c.storage) {
		return nil, nil
	}
	counts := s.addedSources.counts
	proofs := make([]snapshotAddedSourceFold[S], 0, len(counts))
	seen := make(map[*weight]struct{}, len(counts))
	for key, inserts := range counts {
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

func beginAddedSourceReuse[S comparable, T any](
	c *GraphCache[S, T], store *storageResidency[S, T], proofs []snapshotAddedSourceFold[S],
) (func(bool), error) {
	c.mu.Lock()
	c.publicationGate.Lock()
	locked := 0
	release := func() {
		for i := locked - 1; i >= 0; i-- {
			proofs[i].weight.mu.Unlock()
		}
		c.publicationGate.Unlock()
		c.mu.Unlock()
	}
	if err := c.StorageError(); err != nil {
		release()
		return nil, err
	}
	if !c.cleanAddedSourceBase(store) {
		release()
		return nil, graphstore.ErrGenerationChanged
	}
	for _, proof := range proofs {
		tail, head, found := c.edges.lookupIDs(proof.key.Tail, proof.key.Head)
		if !found || tail != proof.tailID || head != proof.headID || c.edges.bucket(proof.key.Tail, proof.key.Head) != proof.weight {
			release()
			return nil, graphstore.ErrGenerationChanged
		}
	}
	for _, proof := range proofs {
		proof.weight.mu.Lock()
		locked++
		if !proof.matches() {
			release()
			return nil, graphstore.ErrGenerationChanged
		}
	}
	closed := false
	return func(selected bool) {
		if closed {
			return
		}
		closed = true
		if selected {
			for _, proof := range proofs {
				proof.weight.fold = proof.after
			}
			c.resetStorageGenerationMaintenanceLocked()
		}
		release()
	}, nil
}
