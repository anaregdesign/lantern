package graphcache

import (
	"context"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/tarp"
)

type storedSourceExpiryPlan[S comparable] struct {
	buckets []storedSourceExpiryBucket[S]
	count   int
}

type storedSourceExpiryBucket[S comparable] struct {
	key                EdgeKey[S]
	header             graphstore.Edge
	projection         *weight
	settledUnprojected bool
	retiredAt          time.Time
	before, drop       int
}

// Each effect already names the Source row revalidated by GraphStore on the
// writer cut. Verify its retained Edge once for the whole bounded chunk.
// A settled Contribution Delete can own a physical Source without a bucket.
func (c *GraphCache[S, T]) planStoredSourceExpiryLocked(
	ctx context.Context, snap *tarp.Snapshot, gen uint64, effects []graphstore.SourceExpiry[S], lookup settledEdgeHeaderLookup[S],
) (storedSourceExpiryPlan[S], error) {
	var plan storedSourceExpiryPlan[S]
	if len(effects) == 0 {
		return plan, nil
	}
	store := c.storage
	if store.topologyRequired {
		ready, err := store.rows.HasIncomingEdgeIndex(snap, gen)
		if err != nil {
			return plan, err
		}
		if !ready {
			return plan, fmt.Errorf("%w: Source expiry has no certified incoming Edge index", graphstore.ErrInvalidRow)
		}
	}
	byKey := make(map[EdgeKey[S]]int)
	for _, effect := range effects {
		if err := ctx.Err(); err != nil {
			return plan, err
		}
		key := EdgeKey[S](effect.Key)
		index, found := byKey[key]
		if !found {
			bucket, err := c.planStoredSourceExpiryBucketLocked(snap, gen, key, lookup)
			if err != nil {
				return plan, err
			}
			index = len(plan.buckets)
			byKey[key] = index
			plan.buckets = append(plan.buckets, bucket)
		}
		bucket := &plan.buckets[index]
		if effect.Source.ID.Ordinal > bucket.header.LastOrdinal {
			return plan, fmt.Errorf("%w: expired Source exceeds its writer Edge ordinal", graphstore.ErrInvalidRow)
		}
		bucket.drop++
		if bucket.settledUnprojected {
			continue
		}
		if bucket.projection == nil {
			expiration := effect.Source.Source.Expiration
			if expiration.IsZero() || expiration.After(bucket.retiredAt) {
				return plan, fmt.Errorf("%w: expired Source is outside the acknowledged Contribution retirement", graphstore.ErrInvalidRow)
			}
		} else if bucket.drop > bucket.before {
			return plan, fmt.Errorf("%w: expired Sources exceed the committed Edge projection count", graphstore.ErrInvalidRow)
		}
	}
	plan.count = len(effects)
	return plan, nil
}

func (c *GraphCache[S, T]) planStoredSourceExpiryBucketLocked(
	snap *tarp.Snapshot, gen uint64, key EdgeKey[S], lookup settledEdgeHeaderLookup[S],
) (storedSourceExpiryBucket[S], error) {
	store := c.storage
	bucket := storedSourceExpiryBucket[S]{key: key}
	physical := graphstore.EdgeKey[S](key)
	if store.hasPendingEdgeFloor(key) || store.pendingContributionDeletes[key] != 0 || store.detachedReset(physical) != nil {
		return bucket, errStoredEdgeAddNeedsOwner
	}
	header, found, err := store.rows.GetEdge(snap, gen, physical)
	if err != nil {
		return bucket, err
	}
	if !found {
		return bucket, fmt.Errorf("%w: expired Source has no Edge header on the writer cut", graphstore.ErrInvalidRow)
	}
	bucket.header = header
	if store.topologyRequired {
		if err := store.rows.CheckIncomingEdge(snap, gen, physical); err != nil {
			return bucket, err
		}
	}

	projection := c.edges.bucket(key.Tail, key.Head)
	if retired, owned := store.contributionEdgeRetirements[key]; owned {
		if projection != nil || !retired.before.present || retired.before.header != header || retired.after.present {
			return bucket, fmt.Errorf("%w: expired Source differs from its acknowledged Contribution retirement", graphstore.ErrInvalidRow)
		}
		bucket.retiredAt = retired.appliedAt
		return bucket, nil
	}
	if projection == nil {
		if lookup == nil {
			return bucket, fmt.Errorf("%w: expired Source has no applied Edge owner", graphstore.ErrInvalidRow)
		}
		settled, present, err := lookup(key)
		if err != nil {
			return bucket, err
		}
		if !present || settled != header {
			return bucket, fmt.Errorf("%w: expired Source differs from its settled Edge header", graphstore.ErrInvalidRow)
		}
		bucket.settledUnprojected = true
		return bucket, nil
	}

	applied := c.appliedEdgeHeaderLocked(key, projection)
	if applied.kind == appliedEdgeDirty || applied.kind == appliedEdgeOwnedAbsence {
		return bucket, errStoredEdgeAddNeedsOwner
	}
	if !applied.agreesWithCommitted(header, true) {
		return bucket, fmt.Errorf("%w: expired Source writer header differs from its Edge projection", graphstore.ErrInvalidRow)
	}
	bucket.projection, bucket.before = projection, applied.summary.Count
	return bucket, nil
}

func (c *GraphCache[S, T]) installStoredSourceExpiryLocked(plan storedSourceExpiryPlan[S]) error {
	for _, edit := range plan.buckets {
		// Unprojected headers and C2 retirements have no compatibility
		// count. The separate terminal Edge chunk still owns the header.
		if edit.projection == nil {
			continue
		}
		if c.edges.bucket(edit.key.Tail, edit.key.Head) != edit.projection {
			return fmt.Errorf("%w: Source expiry lost its original Edge projection", graphstore.ErrInvalidRow)
		}
		if err := edit.apply(); err != nil {
			return err
		}
	}
	return nil
}

func (edit storedSourceExpiryBucket[S]) apply() error {
	bucket := edit.projection
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	if bucket.fold.Count != edit.before {
		return fmt.Errorf("%w: Source expiry Edge count changed after validation", graphstore.ErrInvalidRow)
	}
	// A cached aggregate can now be wrong even at an earlier observation
	// time. Keep its exact retained count and force the next fold to use rows.
	bucket.fold.Count -= edit.drop
	bucket.storedSummaryInvalid = true
	return nil
}
