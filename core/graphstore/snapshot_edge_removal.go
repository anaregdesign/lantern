package graphstore

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

// SnapshotEdgeRemoval certifies one terminal Delete of a whole Edge bucket.
// Its Source proof streams the old bucket; the plan retains only the header,
// Source count and the new tombstone.
type SnapshotEdgeRemoval[K comparable] struct {
	key             EdgeKey[K]
	header          Edge
	tombstone       Floor
	sourceCount     int
	staged          uint64
	deadlineIndexed bool
}

// Bucket returns the exact prior bucket and its replacement Delete floor.
func (p *SnapshotEdgeRemoval[K]) Bucket() (EdgeKey[K], Edge, int, Floor) {
	return p.key, p.header, p.sourceCount, p.tombstone
}

// VerifySnapshotEdgeRemoval rechecks the bounded postimage at selection.
func (r *Rows[K, V]) VerifySnapshotEdgeRemoval(ctx context.Context, snap *tarp.Snapshot, gen uint64, plan *SnapshotEdgeRemoval[K]) error {
	if plan == nil || gen != plan.staged {
		return ErrGenerationChanged
	}
	if err := r.VerifyNoEdgeRows(ctx, snap, gen, plan.key); err != nil {
		return err
	}
	key := FloorKey[K]{Kind: EdgeTombstone, Tail: plan.key.Tail, Head: plan.key.Head}
	floor, found, err := r.GetFloor(snap, gen, key)
	if err != nil {
		return err
	}
	if !found || floor.HLC != plan.tombstone.HLC || !floor.Expiration.Equal(plan.tombstone.Expiration) {
		return ErrGenerationChanged
	}
	index := tombstoneDeadlineIndexes[edgeDeadlineIndex]
	indexed, err := index.ready(ctx, snap, gen)
	if err != nil {
		return err
	}
	if indexed != plan.deadlineIndexed {
		return ErrGenerationChanged
	}
	if indexed {
		primary, err := r.floorKey(gen, key)
		if err != nil {
			return err
		}
		if err := index.checkCompanion(ctx, snap, gen, primary, floor.Expiration); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// compareSnapshotEdgeRemoval is reached only for a smaller Edge count. The
// caller owns sealed native protected input and independently certifies the RAM
// projection. All other Graph rows, including the endpoints, must stay exact.
func (r *Rows[K, V]) compareSnapshotEdgeRemoval(
	ctx context.Context, active, staged GenerationRows, at time.Time, oldStats, newStats TopologyStats,
) (*SnapshotEdgeRemoval[K], error) {
	if oldStats.Edges == 0 || newStats.Edges != oldStats.Edges-1 {
		return nil, ctx.Err()
	}
	// Undoing this topology change is exactly one proven insertion.
	keys, err := r.viewInsertedEdges(ctx, staged, active, 1)
	if err != nil || len(keys) != 1 {
		return nil, err
	}
	key := keys[0]
	after, before, err := r.snapshotEdgeTopologyChanges(staged, active, keys, newStats, oldStats)
	if err != nil || before == nil {
		return nil, err
	}
	selected, err := r.edgeSourceScopeOnCut(ctx, active.snapshot, active.generation, key)
	if err != nil || !selected.found || selected.header.edge.LastOrdinal != 0 {
		return nil, err
	}
	header := selected.header.edge
	if err := r.VerifyNoEdgeRows(ctx, staged.snapshot, staged.generation, key); err != nil {
		return nil, err
	}
	primary, incoming, err := r.edgeKeys(active.generation, key)
	if err != nil {
		return nil, err
	}
	before[string(primary)] = encodeEdge(header)
	before[string(incoming)] = nil
	floorKey := FloorKey[K]{Kind: EdgeBarrier, Tail: key.Tail, Head: key.Head}
	if _, found, err := r.GetFloor(active.snapshot, active.generation, floorKey); err != nil || found {
		return nil, err
	}
	floorKey.Kind = EdgeTombstone
	if _, found, err := r.GetFloor(active.snapshot, active.generation, floorKey); err != nil || found {
		return nil, err
	}
	tombstone, found, err := r.GetFloor(staged.snapshot, staged.generation, floorKey)
	if err != nil || !found || !header.HLC.Less(tombstone.HLC) || !at.Before(tombstone.Expiration) {
		return nil, err
	}
	floorRaw, err := r.floorKey(staged.generation, floorKey)
	if err != nil {
		return nil, err
	}
	after[string(floorRaw)] = rowcodec.AppendMetadata(nil, tombstone.Expiration, tombstone.HLC)
	index := tombstoneDeadlineIndexes[edgeDeadlineIndex]
	indexed, err := index.ready(ctx, staged.snapshot, staged.generation)
	if err != nil {
		return nil, err
	}
	if indexed {
		// A certified Delete also introduces exactly one empty deadline
		// companion. All other projected rows still participate in equality.
		projected, err := index.key(staged.generation, floorRaw, tombstone.Expiration)
		if err != nil {
			return nil, err
		}
		after[string(projected)] = nil
	}

	source, err := r.edgeKey(active.generation, rowcodec.SourceFamily, key)
	if err != nil {
		return nil, err
	}
	order, err := r.edgeKey(active.generation, rowcodec.SourceOrderFamily, key)
	if err != nil {
		return nil, err
	}
	keyBytes := len(source) + len(order)
	for _, records := range []map[string][]byte{before, after} {
		for key, value := range records {
			keyBytes += len(key) + len(value)
		}
	}
	if keyBytes > MaxSnapshotSourceAppendKeyBytes {
		return nil, ctx.Err()
	}
	plan := &SnapshotEdgeRemoval[K]{
		key: key, header: header, tombstone: tombstone, staged: staged.generation, deadlineIndexed: indexed,
	}
	proof := snapshotRemovedSources{
		snap: active.snapshot, selected: selected, sourcePrefix: source, orderPrefix: order,
	}
	activeRecords := withoutSnapshotEdgeRecords(active.snapshotGraphDomain(ctx), before)
	kept := proof.filter(ctx, activeRecords, tombstone)
	matches, err := compareGraphRecords(ctx, withoutSnapshotEdgeRecords(staged.snapshotGraphDomain(ctx), after), kept, nil, false)
	if err != nil || !matches || len(before)+len(after) != 0 || proof.sourceCount == 0 || proof.sourceCount != proof.orderCount {
		return nil, err
	}
	plan.sourceCount = proof.sourceCount
	return plan, nil
}

type snapshotRemovedSources struct {
	snap                      *tarp.Snapshot
	selected                  EdgeSourceSelection
	sourcePrefix, orderPrefix []byte
	sourceCount, orderCount   int
}

func (p *snapshotRemovedSources) filter(ctx context.Context, rows iter.Seq2[tarp.Entry, error], floor Floor) iter.Seq2[tarp.Entry, error] {
	return func(yield func(tarp.Entry, error) bool) {
		for raw, err := range rows {
			if err == nil && bytes.HasPrefix(raw.Key, p.sourcePrefix) {
				var skip bool
				skip, err = p.retiredSource(ctx, raw, floor)
				if skip {
					p.sourceCount++
					continue
				}
			}
			if err == nil && bytes.HasPrefix(raw.Key, p.orderPrefix) && len(raw.Value) == 0 {
				// Each skipped primary required its exact canonical order key.
				// The equal exhaustive count excludes orphan order records.
				p.orderCount++
				continue
			}
			if !yield(raw, err) || err != nil {
				return
			}
		}
	}
}

func (p *snapshotRemovedSources) retiredSource(ctx context.Context, raw tarp.Entry, floor Floor) (bool, error) {
	_, row, err := decodeSourceRow(raw)
	if err != nil || row.ID.Ordinal != 0 || floor.HLC.Less(row.Source.HLC) {
		return false, err
	}
	tuple, err := p.selected.sourceTuple(row.ID)
	if err != nil {
		return false, err
	}
	key, err := tuple.OrderKey(row.Source.HLC)
	if err != nil {
		return false, err
	}
	value, err := p.snap.GetContext(ctx, key)
	if errors.Is(err, tarp.ErrNotFound) {
		return false, nil
	}
	return err == nil && len(value) == 0, err
}
