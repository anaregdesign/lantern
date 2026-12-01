package graphcache

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

var errStoredEdgeAddNeedsOwner = errors.New("graphcache: pending Edge Add requires its original row owner")
var errExpiredStoredEdgeAddPreimage = errors.New("graphcache: owned Edge Add requires a live Source preimage")

type storedEdgeAddOwnership struct {
	isolated atomic.Bool
}

// StoredEdgeAddOwner is private-to-runtime evidence of accepted Sources
// whose graph-first Add can be repaired independently of other relay owners.
// It belongs to the original immutable WAL operation and is never encoded.
type StoredEdgeAddOwner[S comparable, T any] struct {
	cache   *GraphCache[S, T]
	storage *storageResidency[S, T]
	key     graphstore.EdgeKey[S]
	header  graphstore.Edge
	lineage uint64
	token   *storedEdgeAddOwnership
	rows    []storedEdgeAppendSource
}

// StoredEdgeAddOwner returns the exact runtime row owner, when available.
// A clean Add supplies one after definite rejection. An overlapping stage
// supplies it before publication.
func (tx *EdgeAddTransaction[S, T]) StoredEdgeAddOwner() *StoredEdgeAddOwner[S, T] {
	if tx == nil {
		return nil
	}
	return tx.stage.storedOwner
}

// OverlapsStoredEdgeAddOwner identifies a fresh, independently scoped stage.
// Its successful publication must acknowledge this Source alone.
func (tx *EdgeAddTransaction[S, T]) OverlapsStoredEdgeAddOwner() bool {
	return tx != nil && tx.stage.overlapsStoredOwner
}

// RequiresIsolatedStorage reports whether ordinary whole-bucket repair may
// publish another owner's pending row.
func (o *StoredEdgeAddOwner[S, T]) RequiresIsolatedStorage() bool {
	return o != nil && o.token.isolated.Load()
}

func (r *pendingStoredEdgeReader[S, T]) requiresOwnedStorage() bool {
	for _, row := range r.sources {
		if row.owner != nil && row.owner.isolated.Load() {
			return true
		}
	}
	return false
}

// captureStoredEdgeAddOwner tags only existing-bucket explicit Source appends
// that had no endpoint, reset or expiry effects in their original plan.
func (s *stagedEdgeAdd[S, T]) captureStoredEdgeAddOwner() {
	if len(s.storedAppend.buckets) != 1 || len(s.vertex.keys) != 0 {
		return
	}
	bucket := s.storedAppend.buckets[0]
	if !bucket.present || bucket.create || bucket.pruneExpired || len(bucket.sources) == 0 || len(bucket.sources) != len(s.results) ||
		slices.ContainsFunc(bucket.sources, func(row storedEdgeAppendSource) bool { return row.before != nil }) {
		return
	}
	token := &storedEdgeAddOwnership{}
	for i := range bucket.sources {
		bucket.sources[i].owner = token
	}
	s.storedOwner = &StoredEdgeAddOwner[S, T]{
		cache: s.cache, storage: s.cache.storage, key: graphstore.EdgeKey[S](bucket.plan.key),
		header: bucket.header, lineage: s.storedAppend.lineage, token: token, rows: bucket.sources,
	}
}

func (s *stagedEdgeAdd[S, T]) planStoredEdgeAppendOverPending(ctx context.Context, items []EdgeItem[S], stamp hlc.Timestamp, now time.Time) (err error) {
	c := s.cache
	store := c.storage
	if store == nil || store.recoveryExpired || !store.sourceOrderVerified.Load() || stamp == (hlc.Timestamp{}) {
		return nil
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	key := graphstore.EdgeKey[S]{Tail: items[0].Tail, Head: items[0].Head}
	identities := make(map[ContribID]struct{}, len(items))
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if item.Tail != key.Tail || item.Head != key.Head || item.ContribID.IsZero() || !cache.IsLiveAt(item.Expiration, now) ||
			c.edgeAddEffectLocked(item.Tail, item.Head, item.ContribID, stamp, now) != appendSource {
			return nil
		}
		if _, duplicate := identities[item.ContribID]; duplicate {
			return nil
		}
		identities[item.ContribID] = struct{}{}
	}
	before := c.edges.bucket(key.Tail, key.Head)
	if before == nil || !c.vertices.HasAt(key.Tail, now) || !c.vertices.HasAt(key.Head, now) {
		return nil
	}
	before.mu.Lock()
	defer before.mu.Unlock()
	pending, ok := before.reader.(*pendingStoredEdgeReader[S, T])
	if !ok || !before.cold || pending.created || pending.pruneExpired || before.storedSummaryInvalid ||
		!cache.IsLiveAt(before.stored.Earliest, now) || len(pending.sources) == 0 || len(pending.sources) != len(before.changes) {
		return nil
	}
	header := graphstore.Edge{HLC: before.lastHLC, LastOrdinal: before.lastOrdinal}
	if pending.base.store != store || pending.base.key != key || pending.header != header {
		return nil
	}
	view, err := store.read()
	if err != nil {
		return store.fence(err)
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			err = store.fence(errors.Join(err, closeErr))
		}
		if err != nil && !errors.Is(err, ctx.Err()) {
			err = store.fence(err)
		}
	}()
	if view.Lineage() != pending.lineage {
		return graphstore.ErrGenerationChanged
	}
	rows := store.rows
	committed, present, err := rows.GetEdge(view.Snapshot, view.Generation, key)
	if err != nil || !present || committed != header {
		return err
	}
	for _, endpoint := range [...]S{key.Tail, key.Head} {
		live, err := rows.HasVertexAt(view.Rows(), endpoint, now)
		if err != nil || !live {
			return err
		}
	}
	state, err := readStoredEdgeCausalState(rows, view, key, header)
	if err != nil {
		return err
	}
	for _, row := range pending.sources {
		change, exists := before.changes[row.ID]
		if row.owner == nil || row.before != nil || !exists || change.deleted || !row.Source.Equal(change.source) ||
			!cache.IsLiveAt(row.Source.Expiration, now) {
			return nil
		}
		if _, found, err := rows.GetSource(view.Snapshot, view.Generation, key, row.ID); err != nil || found {
			return err
		}
	}
	token := &storedEdgeAddOwnership{}
	added := make([]storedEdgeAppendSource, len(items))
	for i, item := range items {
		id := graphstore.SourceID{ContribID: item.ContribID}
		if _, exists := before.changes[id]; exists {
			return nil
		}
		floor, _, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[S]{
			Kind: graphstore.ContributionTombstone, Tail: key.Tail, Head: key.Head, ContribID: item.ContribID,
		})
		if err != nil {
			return err
		}
		state.contribution = tombstoneEntry{ts: floor.HLC, expiration: floor.Expiration}
		if state.transition(addWrite, stamp, now) != appendSource {
			return nil
		}
		if _, found, err := rows.GetSource(view.Snapshot, view.Generation, key, id); err != nil || found {
			return err
		}
		added[i] = storedEdgeAppendSource{
			SourceEntry: graphstore.SourceEntry{
				ID: id, Source: graphstore.Source{HLC: stamp, Weight: item.Weight, Expiration: item.Expiration},
			},
			requestIndex: i, owner: token,
		}
	}
	owned := make([]storedEdgeAppendSource, len(pending.sources)+len(added))
	copy(owned, pending.sources)
	copy(owned[len(pending.sources):], added)
	slices.SortFunc(owned, func(a, b storedEdgeAppendSource) int {
		if a.Source.HLC.Less(b.Source.HLC) {
			return -1
		}
		if b.Source.HLC.Less(a.Source.HLC) {
			return 1
		}
		return compareStoredAppendSources(a, b)
	})
	summary, results, err := foldOwnedEdgeAppend(ctx, rows, view, key, header, owned, token, len(items), now)
	if errors.Is(err, errExpiredStoredEdgeAddPreimage) {
		return nil
	}
	if err != nil {
		return err
	}
	tailID, headID, found := c.edges.lookupIDs(key.Tail, key.Head)
	if !found {
		return fmt.Errorf("%w: owned Edge Add dictionary drift", graphstore.ErrInvalidRow)
	}
	after := newStoredWeight(header, summary)
	next := *pending
	next.generation, next.revision, next.appliedAt, next.sources = view.Generation, view.Revision, now, owned
	after.reader = &next
	after.cold = true
	after.changes = make(sourceChanges, len(owned))
	for _, row := range owned {
		after.changes[row.ID] = sourceChange{source: row.Source}
	}
	plan := &stagedEdgeAddPlan[S]{
		key: EdgeKey[S](key), tailID: tailID, headID: headID, before: before, after: after,
	}
	bucket := &storedEdgeAppendBucket[S]{
		plan: plan, header: header, present: true, sources: added,
	}
	s.storedAppend = &storedEdgeAppend[S]{
		generation: view.Generation, lineage: view.Lineage(), revision: view.Revision, appliedAt: now,
		buckets: []*storedEdgeAppendBucket[S]{bucket}, endpoints: map[S]bool{key.Tail: true, key.Head: true},
	}
	s.storedOwner = &StoredEdgeAddOwner[S, T]{cache: c, storage: store, key: key, header: header, lineage: view.Lineage(), token: token, rows: added}
	s.overlapsStoredOwner = true
	s.plans = []*stagedEdgeAddPlan[S]{plan}
	s.results = results
	return nil
}

// foldOwnedEdgeAppend gives each input its request-prefix weight in the
// canonical Source order. Previous owners and committed Sources are visible in
// every prefix. Future inputs in this request are excluded.
func foldOwnedEdgeAppend[S comparable, T any](ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key graphstore.EdgeKey[S], header graphstore.Edge, sources []storedEdgeAppendSource, owner *storedEdgeAddOwnership, count int, now time.Time) (graph.EdgeSummary, EdgeAddOutcomes, error) {
	var summary graph.EdgeSummary
	results := make(EdgeAddOutcomes, count)
	for i := range results {
		results[i].Accepted = true
	}
	accumulate := func(id graphstore.SourceID, row graphstore.Source, firstResult int) error {
		if !cache.IsLiveAt(row.Expiration, now) {
			return errExpiredStoredEdgeAddPreimage
		}
		for i := firstResult; i < len(results)-1; i++ {
			results[i].Effective += row.Weight
		}
		summary.AddSource(row.Weight, row.Expiration, id.ContribID != (ContribID{}))
		return nil
	}
	err := mergeStoredEdgeAppendSources(ctx, rows, view, key, header, sources, time.Time{},
		func(id graphstore.SourceID, row graphstore.Source) error { return accumulate(id, row, 0) },
		func(row storedEdgeAppendSource) error {
			firstResult := 0
			if row.owner == owner {
				firstResult = row.requestIndex
			}
			return accumulate(row.ID, row.Source, firstResult)
		})
	results[len(results)-1].Effective = summary.Weight
	return summary, results, err
}

// StoreRows repairs this accepted operation against its current applied
// identity and the corresponding pinned physical preimage. It never writes
// another Source, endpoint, or floor.
func (o *StoredEdgeAddOwner[S, T]) StoreRows(ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64, _ StorageKeys[S]) error {
	if !o.RequiresIsolatedStorage() {
		return errStoredEdgeAddNeedsOwner
	}
	c := o.cache
	c.mu.RLock()
	defer c.mu.RUnlock()
	c.publicationGate.Lock()
	defer c.publicationGate.Unlock()
	if c.storage != o.storage {
		return graphstore.ErrGenerationChanged
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	return o.storage.withBorrowedRows(snapshot, generation, func(view *graphstore.ReadView) error {
		if view.Lineage() != o.lineage {
			return graphstore.ErrGenerationChanged
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		bucket := c.edges.bucket(o.key.Tail, o.key.Head)
		if bucket == nil {
			return errStoredEdgeAddNeedsOwner
		}
		bucket.mu.Lock()
		defer bucket.mu.Unlock()
		pending, ok := bucket.reader.(*pendingStoredEdgeReader[S, T])
		if !ok {
			return errStoredEdgeAddNeedsOwner
		}
		owned := 0
		for _, row := range pending.sources {
			if o.matches(row) {
				owned++
			}
		}
		if owned != len(o.rows) {
			return errStoredEdgeAddNeedsOwner
		}
		header, found, err := rows.GetEdge(snapshot, generation, o.key)
		if err != nil {
			return err
		}
		if !found || header != o.header {
			return errStoredEdgeAddNeedsOwner
		}
		for _, row := range o.rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			change, exists := bucket.changes[row.ID]
			if !exists {
				return errStoredEdgeAddNeedsOwner
			}
			if change.deleted {
				continue
			}
			if !change.source.Equal(row.Source) {
				return errStoredEdgeAddNeedsOwner
			}
			actual, found, err := rows.GetSource(snapshot, generation, o.key, row.ID)
			if err != nil {
				return err
			}
			if found {
				if !actual.Equal(row.Source) {
					return errStoredEdgeAddNeedsOwner
				}
				continue
			}
			if err := rows.ReplaceSource(batch, generation, o.key, row.ID, nil, &row.Source); err != nil {
				return err
			}
		}
		return nil
	})
}

func (o *StoredEdgeAddOwner[S, T]) matches(row storedEdgeAppendSource) bool {
	return row.owner == o.token
}

// StoragePublished removes just this owner's overlay entry. The durable
// Source is now part of the base, so the applied fold remains unchanged.
// The caller must hold its serving publication cut.
func (o *StoredEdgeAddOwner[S, T]) StoragePublished() {
	if o == nil {
		return
	}
	bucket := o.cache.edges.bucket(o.key.Tail, o.key.Head)
	if bucket == nil {
		return
	}
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	pending, ok := bucket.reader.(*pendingStoredEdgeReader[S, T])
	if !ok {
		return
	}
	next := *pending
	next.sources = slices.DeleteFunc(slices.Clone(pending.sources), func(row storedEdgeAppendSource) bool {
		if !o.matches(row) {
			return false
		}
		delete(bucket.changes, row.ID)
		return true
	})
	if len(next.sources) == len(pending.sources) {
		return
	}
	if len(next.sources) != 0 {
		bucket.reader = &next
		return
	}
	bucket.reader = pending.base
	if len(bucket.changes) == 0 {
		o.storage.releaseWeightLocked(o.key, bucket)
	}
}
