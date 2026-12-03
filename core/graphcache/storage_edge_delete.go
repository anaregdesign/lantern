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

type storedEdgeDeletes[S comparable] struct {
	generation uint64
	edits      map[EdgeKey[S]]storedEdgeDeleteEdit[S]
}

type storedEdgeDeleteEdit[S comparable] struct {
	causal  edgeCausalOverlay
	removal graphstore.SourceRemoval[S]
}

// StorageEdgesPublished acknowledges a successful durable commit while the
// transaction still owns graph visibility. Only certified terminal edits can
// release endpoint descriptors.
func (tx *EdgeDeleteTransaction[S, T]) StorageEdgesPublished() {
	if tx == nil || tx.closed || !tx.stage.applied || tx.stage.undo.retiredEndpoints == nil {
		return
	}
	s := tx.stage
	for _, plan := range s.plans {
		if plan.before == nil || plan.after != nil {
			continue
		}
		for _, endpoint := range [...]S{plan.key.Tail, plan.key.Head} {
			if expiry, retired := s.cache.retireIsolatedStoredEndpointLocked(endpoint); retired {
				s.undo.retiredEndpoints = append(s.undo.retiredEndpoints, retiredEdgeEndpoint[S]{key: endpoint, expiration: expiry})
			}
		}
	}
}

func (s *stagedEdgeDelete[S, T]) planStoredDeletes(ctx context.Context, keys []EdgeKey[S], now time.Time) (err error) {
	c := s.cache
	if c.storage == nil {
		return errors.New("graphcache: committed Edge Delete requires bound storage")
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
			err = errors.Join(err, c.storage.fence(closeErr))
		}
		if err != nil && !errors.Is(err, ctx.Err()) && !errors.Is(err, errStoredEdgeAddNeedsOwner) {
			err = c.storage.fence(err)
		}
	}()
	if err := c.storage.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
		return err
	}
	s.stored = &storedEdgeDeletes[S]{
		generation: view.Generation,
		edits:      make(map[EdgeKey[S]]storedEdgeDeleteEdit[S]),
	}
	// Only accepted keys need a projected bucket. Later occurrences see that
	// postimage, including a zero-sum bucket with surviving original IDs.
	accepted := make(map[EdgeKey[S]]bool)
	for i, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		remains, seen := accepted[key]
		if seen {
			s.outcomes[i].Existed = remains
		} else {
			if c.storage.hasPendingEdgeFloor(key) || c.storage.hasContributionEdgeDependencyLocked(key) {
				return errStoredEdgeAddNeedsOwner
			}
			physical := graphstore.EdgeKey[S](key)
			decision, err := readCommittedEdgeDelete(ctx, c.storage.rows, view, physical, s.ts, now)
			if err != nil {
				return err
			}
			if !decision.accepted {
				continue
			}
			var committed *edgeCausalPreimage
			if c.readsCertifiedServingEdgeFloorsLocked() {
				committed = &decision.edgeCausalPreimage
			}
			plan, err := s.planBucketLocked(key, committed)
			if err != nil {
				return err
			}
			preimage := c.appliedEdgeHeaderLocked(key, plan.before)
			if preimage.kind == appliedEdgeOwnedAbsence {
				return errStoredEdgeAddNeedsOwner
			}
			if !preimage.agreesWithCommitted(decision.header, decision.present) {
				return fmt.Errorf("%w: committed Edge differs from its projection", graphstore.ErrInvalidRow)
			}
			var edit storedEdgeDeleteEdit[S]
			if decision.present {
				keep := func(id graphstore.SourceID, source graphstore.Source) bool {
					return id.ContribID != ([24]byte{}) && addWrite.admits(source.HLC, s.ts) && cache.IsLiveAt(source.Expiration, now)
				}
				after := graphstore.Edge{LastOrdinal: decision.header.LastOrdinal}
				removal, err := c.storage.rows.PlanSourceRemoval(ctx, view, physical, decision.header, after, now, keep)
				if err != nil {
					return err
				}
				edit.removal = removal
				plan.after = projectStoredBucket(removal.Header(), removal.Remaining())
			}
			edit.causal = edgeCausalOverlay{before: decision.edgeCausalPreimage, after: plan.causalBefore.afterDelete(plan.after, s.ts, s.expireAt)}
			s.stored.edits[key] = edit
			s.plans = append(s.plans, plan)
			s.outcomes[i].Existed = decision.present
			accepted[key] = plan.after != nil
		}
		s.outcomes[i].Accepted = true
		s.accepted = append(s.accepted, IndexedEdgeDelete[S]{Index: i, Key: key})
	}
	return ctx.Err()
}

type committedEdgeDelete struct {
	edgeCausalPreimage
	accepted bool
}

// Prove the header and causal decision before scanning any retained Sources.
// The caller must also match the applied topology on this view.
func readCommittedEdgeDelete[S comparable, T any](ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key graphstore.EdgeKey[S], ts hlc.Timestamp, now time.Time) (committedEdgeDelete, error) {
	before, err := readStoredEdgeCausalPreimage(ctx, rows, view, key)
	if err != nil {
		return committedEdgeDelete{}, err
	}
	return committedEdgeDelete{edgeCausalPreimage: before, accepted: before.state().transition(deleteWrite, ts, now) == installDelete}, nil
}

func (s *stagedEdgeDelete[S, T]) checkCausalCapacityLocked() error {
	if s.stored != nil && s.cache.appliedEdgeTombstoneWitness().Certified() {
		requested := 0
		for _, plan := range s.plans {
			if !plan.causalBefore.state().hasEdgeCausalIdentity() {
				requested++
			}
		}
		return s.cache.checkEdgeCausalGrowthLocked(requested)
	}
	accepted := make([]EdgeKey[S], len(s.plans))
	for i, plan := range s.plans {
		accepted[i] = plan.key
	}
	return s.cache.checkEdgeCausalCapacityOnCutLocked(accepted, &s.fallback)
}

func (s *stagedEdgeDelete[S, T]) storeDeleteRows(ctx context.Context, rows *graphstore.Rows[S, T], snap *tarp.Snapshot, b graphstore.Writer, gen uint64) error {
	if gen != s.stored.generation {
		return fmt.Errorf("%w: Edge Delete crossed a graph generation", graphstore.ErrInvalidRow)
	}
	if err := s.cache.StorageError(); err != nil {
		return err
	}
	return s.cache.storage.withBorrowedEdgeFloorCut(ctx, snap, gen, func(view *graphstore.ReadView) error {
		for _, plan := range s.plans {
			if err := ctx.Err(); err != nil {
				return err
			}
			key := graphstore.EdgeKey[S](plan.key)
			edit := s.stored.edits[plan.key]
			current, err := readStoredEdgeCausalPreimage(ctx, rows, view, key)
			if err != nil {
				return err
			}
			if !current.equal(edit.causal.before) {
				return fmt.Errorf("%w: Edge Delete causal preimage changed before publication", graphstore.ErrInvalidRow)
			}
			if edit.causal.before.present {
				if err := rows.StageSourceRemoval(ctx, snap, b, gen, edit.removal); err != nil {
					return err
				}
			}
			if err := stageEdgeCausalFloors(rows, b, gen, key, edit.causal); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
}
