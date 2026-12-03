package graphcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

type storedContributionDelete[S comparable] struct {
	generation uint64
	buckets    map[EdgeKey[S]]*storedContributionBucket
}

type storedContributionBucket struct {
	edgeCausalPreimage
	removed map[graphstore.SourceID]graphstore.Source
}

func (s *stagedEdgeContributionDelete[S, T]) planStoredLocked(ctx context.Context, keys []EdgeContributionKey[S]) (err error) {
	c := s.base.cache
	if c.storage == nil {
		return errors.New("graphcache: stored contribution Delete requires a storage binding")
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	view, err := c.storage.read()
	if err != nil {
		return c.storage.fence(err)
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			err = c.storage.fence(errors.Join(err, closeErr))
		}
	}()
	err = s.prepareStoredBuckets(ctx, view, keys)
	if err != nil && !errors.Is(err, ctx.Err()) && !errors.Is(err, errStoredEdgeAddNeedsOwner) {
		return c.storage.fence(err)
	}
	return err
}

func (s *stagedEdgeContributionDelete[S, T]) prepareStoredBuckets(ctx context.Context, view *graphstore.ReadView, keys []EdgeContributionKey[S]) error {
	c := s.base.cache
	storage := c.storage
	if err := storage.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
		return err
	}
	if c.durableContributionTombstones.active {
		if err := c.checkContributionTombstoneWitness(ctx, view); err != nil {
			return err
		}
	}
	s.stored = &storedContributionDelete[S]{generation: view.Generation, buckets: make(map[EdgeKey[S]]*storedContributionBucket)}
	for index, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		allowed, err := s.storedDeleteAllowed(ctx, view, key)
		if err != nil {
			return err
		}
		if !allowed {
			continue
		}
		s.base.outcomes[index].Accepted = true
		s.accepted = append(s.accepted, IndexedEdgeContributionDelete[S]{Index: index, Key: key})
		pair := EdgeKey[S]{Tail: key.Tail, Head: key.Head}
		physical := graphstore.EdgeKey[S](pair)
		bucket := s.stored.buckets[pair]
		if bucket == nil {
			committed, err := readStoredEdgeCausalPreimage(ctx, storage.rows, view, physical)
			if err != nil {
				return err
			}
			preimage := c.appliedEdgePreimageLocked(pair, c.edges.bucket(pair.Tail, pair.Head))
			if preimage.kind == appliedEdgeOwnedAbsence {
				return errStoredEdgeAddNeedsOwner
			}
			if !preimage.agreesWithCommitted(committed.header, committed.present) {
				return fmt.Errorf("%w: committed contribution bucket differs from the cache", graphstore.ErrInvalidRow)
			}
			if c.appliedEdgeTombstoneWitness().Certified() && !preimage.matchesNormalized(committed, s.now) {
				return fmt.Errorf("%w: committed contribution bucket floors differ from the applied union", graphstore.ErrInvalidRow)
			}
			bucket = &storedContributionBucket{edgeCausalPreimage: committed}
			s.stored.buckets[pair] = bucket
		}
		if !bucket.present {
			continue
		}
		id := graphstore.SourceID{ContribID: key.ContribID}
		if _, removed := bucket.removed[id]; removed {
			continue
		}
		source, found, err := storage.rows.GetSource(view.Snapshot, view.Generation, physical, id)
		if err != nil {
			return err
		}
		if found {
			if bucket.removed == nil {
				bucket.removed = make(map[graphstore.SourceID]graphstore.Source)
			}
			bucket.removed[id] = source
			s.base.outcomes[index].Existed = cache.IsLiveAt(source.Expiration, s.now)
		}
	}
	for pair, bucket := range s.stored.buckets {
		if len(bucket.removed) == 0 {
			continue
		}
		plan, err := s.base.planBucketLocked(pair)
		if err != nil {
			return err
		}
		physical := graphstore.EdgeKey[S](pair)
		keep := func(id graphstore.SourceID, _ graphstore.Source) bool {
			_, removed := bucket.removed[id]
			return !removed
		}
		summary, err := storage.rows.SummarizeEdgeSources(ctx, view.Snapshot, view.Generation, physical, bucket.header, s.now, keep)
		if err != nil {
			return err
		}
		plan.after = projectStoredBucket(bucket.header, summary.Retained)
		s.base.plans = append(s.base.plans, plan)
	}
	return ctx.Err()
}

func (s *stagedEdgeContributionDelete[S, T]) storedDeleteAllowed(ctx context.Context, view *graphstore.ReadView, key EdgeContributionKey[S]) (bool, error) {
	c := s.base.cache
	if c.durableContributionTombstones.active {
		floor, err := c.storage.rows.CertifiedContributionTombstone(ctx, view.Rows(), contributionDeleteFloor(key))
		if err != nil {
			return false, err
		}
		if edit, pending := c.residentContributionFloorLocked(key); pending && !edit.matchesFloor(floor) {
			return false, errStoredEdgeAddNeedsOwner
		}
		state := causalState{contribution: tombstoneEntry{ts: floor.HLC, expiration: floor.Expiration}}
		return state.transition(contributionDeleteWrite, s.base.ts, s.now) == removeSource, nil
	}
	floor, found, err := c.storage.rows.GetFloor(view.Snapshot, view.Generation, contributionDeleteFloor(key))
	if err != nil {
		return false, err
	}
	live := found && !floor.Expiration.IsZero() && s.now.Before(floor.Expiration)
	resident, _ := c.edgeContributionTombstoneLocked(key)
	residentLive := !resident.expiration.IsZero() && s.now.Before(resident.expiration)
	if live != residentLive || live && (floor.HLC != resident.ts || !floor.Expiration.Equal(resident.expiration)) {
		return false, fmt.Errorf("%w: committed contribution tombstone differs from the cache", graphstore.ErrInvalidRow)
	}
	state := causalState{contribution: tombstoneEntry{ts: floor.HLC, expiration: floor.Expiration}}
	return state.transition(contributionDeleteWrite, s.base.ts, s.now) == removeSource, nil
}

func contributionDeleteFloor[S comparable](key EdgeContributionKey[S]) graphstore.FloorKey[S] {
	return graphstore.FloorKey[S]{Kind: graphstore.ContributionTombstone, Tail: key.Tail, Head: key.Head, ContribID: key.ContribID}
}

func (s *stagedEdgeContributionDelete[S, T]) storeContributionRows(ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64) error {
	// The serving publication gate excludes intervening graph writes. Search
	// can advance the application revision with service rows on the same cut.
	if generation != s.stored.generation {
		return fmt.Errorf("%w: contribution Delete crossed a graph generation", graphstore.ErrInvalidRow)
	}
	if err := s.base.cache.StorageError(); err != nil {
		return err
	}
	for _, change := range s.durablePlan.changes {
		if err := storeFloor(rows, batch, generation, contributionDeleteFloor(change.key), change.after); err != nil {
			return err
		}
	}
	for key, before := range s.original {
		if err := ctx.Err(); err != nil {
			return err
		}
		after, present := s.base.cache.edgeContributionTombstoneLocked(key)
		if present == before.set && after.ts == before.value.ts && after.expiration.Equal(before.value.expiration) {
			continue
		}
		if err := storeFloor(rows, batch, generation, contributionDeleteFloor(key), after); err != nil {
			return err
		}
	}
	return s.base.cache.storage.withBorrowedRows(snapshot, generation, func(view *graphstore.ReadView) error {
		return s.storeContributionSources(ctx, rows, view, batch)
	})
}

func (s *stagedEdgeContributionDelete[S, T]) storeContributionSources(
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, batch graphstore.Writer,
) error {
	generation := view.Generation
	for _, plan := range s.base.plans {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := graphstore.EdgeKey[S](plan.key)
		bucket := s.stored.buckets[plan.key]
		current, err := readStoredEdgeCausalPreimage(ctx, rows, view, key)
		if err != nil {
			return err
		}
		if !current.equal(bucket.edgeCausalPreimage) {
			return fmt.Errorf("%w: contribution Delete Edge predecessor changed before publication", graphstore.ErrInvalidRow)
		}
		for id, original := range bucket.removed {
			current, found, err := rows.GetSource(view.Snapshot, generation, key, id)
			if err != nil {
				return err
			}
			if !found || !original.Equal(current) {
				return fmt.Errorf("%w: contribution Delete source changed before publication", graphstore.ErrInvalidRow)
			}
			if err := rows.ReplaceSource(batch, generation, key, id, &original, nil); err != nil {
				return err
			}
		}
		if plan.after == nil {
			survives, err := hasStoredContributionSurvivor(ctx, rows, view, key, bucket.removed)
			if err != nil {
				return err
			}
			if survives {
				return fmt.Errorf("%w: contribution Delete gained a surviving Source before publication", graphstore.ErrInvalidRow)
			}
			if err := rows.DeleteEdge(batch, generation, key); err != nil {
				return err
			}
			if err := stageEdgeCausalFloors(rows, batch, generation, key, current.retireBucket()); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// AppliedContributionDeletes holds the committed preimages of the exact
// identities accepted by a graph-first Delete. The applied Edge bucket can
// contain unpublished effects from other origins and is never a row source.
type AppliedContributionDeletes[S comparable, T any] struct {
	storage                     *storageResidency[S, T]
	lineage                     uint64
	stamp                       hlc.Timestamp
	expiration, applicationTime time.Time
	buckets                     map[graphstore.EdgeKey[S]]map[graphstore.SourceID]appliedContributionSource
}

// TouchesEdges reports whether this exact point writer accepted any Source
// or tombstone edits on a bucket addressed by another writer.
func (p *AppliedContributionDeletes[S, T]) TouchesEdges(match func(EdgeKey[S]) bool) bool {
	for key := range p.buckets {
		if match(EdgeKey[S](key)) {
			return true
		}
	}
	return false
}

type appliedContributionSource struct {
	source graphstore.Source
	found  bool
}

func (c *GraphCache[S, T]) captureAppliedContributionDeletes(
	keys []EdgeContributionKey[S], stamp hlc.Timestamp, expiration, applicationTime time.Time,
) (*AppliedContributionDeletes[S, T], error) {
	if c.storage == nil {
		return nil, errors.New("graphcache: applied contribution Delete requires bound storage")
	}
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	plan := &AppliedContributionDeletes[S, T]{
		storage: c.storage, stamp: stamp, expiration: expiration, applicationTime: applicationTime,
		buckets: make(map[graphstore.EdgeKey[S]]map[graphstore.SourceID]appliedContributionSource),
	}
	if len(keys) == 0 {
		return plan, nil
	}
	err := c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		plan.lineage = view.Lineage()
		for _, key := range keys {
			edge := graphstore.EdgeKey[S]{Tail: key.Tail, Head: key.Head}
			ids := plan.buckets[edge]
			if ids == nil {
				ids = make(map[graphstore.SourceID]appliedContributionSource)
				plan.buckets[edge] = ids
			}
			id := graphstore.SourceID{ContribID: key.ContribID}
			if _, exists := ids[id]; exists {
				continue
			}
			before, found, err := c.storage.rows.GetSource(view.Snapshot, view.Generation, edge, id)
			if err != nil {
				return err
			}
			ids[id] = appliedContributionSource{source: before, found: found}
		}
		return nil
	})
	if err != nil {
		return nil, c.storage.fence(err)
	}
	return plan, nil
}

// StoreRows stages a graph-first contribution Delete on the current commit
// cut. A later committed replacement of the same identity is preserved during
// retry. Other Sources and both endpoint rows are outside this operation.
func (p *AppliedContributionDeletes[S, T]) StoreRows(
	ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64,
	_ StorageKeys[S],
) error {
	if fault := p.storage.fault.Load(); fault != nil {
		return *fault
	}
	if len(p.buckets) == 0 {
		return ctx.Err()
	}
	return p.storage.withBorrowedRows(snapshot, generation, func(view *graphstore.ReadView) error {
		if view.Lineage() != p.lineage {
			return graphstore.ErrGenerationChanged
		}
		for edge, ids := range p.buckets {
			if err := p.storeBucket(ctx, rows, view, batch, edge, ids); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
}

func (p *AppliedContributionDeletes[S, T]) storeBucket(
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, batch graphstore.Writer,
	edge graphstore.EdgeKey[S], ids map[graphstore.SourceID]appliedContributionSource,
) error {
	snapshot, generation := view.Snapshot, view.Generation
	removed := make(map[graphstore.SourceID]struct{})
	for id, before := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := p.storeFloor(rows, snapshot, batch, generation, edge, id); err != nil {
			return err
		}
		if !before.found {
			continue
		}
		source, found, err := rows.GetSource(snapshot, generation, edge, id)
		if err != nil {
			return err
		}
		if !found || !source.Equal(before.source) {
			continue
		}
		if err := rows.ReplaceSource(batch, generation, edge, id, &source, nil); err != nil {
			return err
		}
		removed[id] = struct{}{}
	}
	if len(removed) == 0 {
		return nil
	}
	survives, err := hasStoredContributionSurvivor(ctx, rows, view, edge, removed)
	if err != nil || survives {
		return err
	}
	preimage, err := readStoredEdgeCausalPreimage(ctx, rows, view, edge)
	if err != nil {
		return err
	}
	if !preimage.present {
		return fmt.Errorf("%w: contribution Delete found a Source without an Edge", graphstore.ErrInvalidRow)
	}
	if err := rows.DeleteEdge(batch, generation, edge); err != nil {
		return err
	}
	return stageEdgeCausalFloors(rows, batch, generation, edge, preimage.retireBucket())
}

// A retained Source, including an expired one awaiting GC, owns its header.
// A terminal edit reads through at most the Sources it removes and the first survivor.
func hasStoredContributionSurvivor[S comparable, T, Removed any](
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key graphstore.EdgeKey[S], removed map[graphstore.SourceID]Removed,
) (bool, error) {
	for source, err := range rows.Sources(ctx, view.Snapshot, view.Generation, key) {
		if err != nil {
			return false, err
		}
		if _, deleting := removed[source.ID]; !deleting {
			return true, nil
		}
	}
	return false, ctx.Err()
}

func (p *AppliedContributionDeletes[S, T]) storeFloor(
	rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64,
	edge graphstore.EdgeKey[S], id graphstore.SourceID,
) error {
	if !p.applicationTime.Before(p.expiration) {
		return nil
	}
	key := contributionDeleteFloor(EdgeContributionKey[S]{Tail: edge.Tail, Head: edge.Head, ContribID: id.ContribID})
	old, _, err := rows.GetFloor(snapshot, generation, key)
	if err != nil {
		return err
	}
	next, changed := (tombstoneEntry{ts: old.HLC, expiration: old.Expiration}).replace(p.stamp, p.expiration)
	if !changed {
		return nil
	}
	return storeFloor(rows, batch, generation, key, next)
}
