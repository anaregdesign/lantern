package storedquery

import (
	"context"
	"fmt"
	"iter"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphcache/internal/ranking"
	"github.com/anaregdesign/lantern/core/graphstore"
)

const degreeRankSlotBytes = 32 // string header, count and weighted sum

// Degree selects the highest live degrees in the admitted prefix. It only
// keeps k ranking entries, including zero-degree candidates. IN and BOTH
// require a complete incoming projection on this cut.
func (r *Traversal[V]) Degree(ctx context.Context, prefix string, k int, direction graph.DegreeDirection, weighted bool) ([]graph.DegreeEntry[string], error) {
	if direction != graph.DegreeOut {
		if err := r.chargeStorageRow(10); err != nil {
			return nil, err
		}
		ready, err := r.rows.HasIncomingEdgeIndex(r.cut.Snapshot, r.cut.Generation)
		if err != nil {
			return nil, err
		}
		if !ready {
			return nil, fmt.Errorf("%w: missing incoming Edge projection", graphstore.ErrInvalidRow)
		}
	}
	ranker := ranking.NewDegreeRanker(k, weighted, func(key string) string { return key })
	var retainedKeys, retainedBytes uint64
	for interval, err := range r.ranges(ctx, prefix, false) {
		if err != nil {
			return nil, err
		}
		seek := projectedSeekWork("", interval.Lower, interval.Upper)
		keys := readTraversalKeys(ctx, &r.workspace, seek, false, nil, func(admit func(int) error) iter.Seq2[string, error] {
			return r.rows.VertexKeysRangeWithReadAdmission(ctx, r.cut.Rows(), interval.Lower, interval.Upper, nil, false, admit)
		}, func(key string) (uint64, uint64) { return uint64(len(key)), uint64(len(key)) })
		for tail, err := range keys {
			if err == nil {
				err = r.chargeStorageRow(len(tail))
			}
			if err != nil {
				return nil, err
			}
			present, err := r.liveDegreeCandidate(ctx, tail)
			if err != nil {
				return nil, err
			}
			if !present {
				continue
			}
			candidate := graph.DegreeEntry[string]{Key: tail}
			count := func(edges iter.Seq2[graphstore.FoldedEdge[string], error]) error {
				for edge, err := range edges {
					if err != nil {
						return err
					}
					candidate.Degree++
					candidate.WeightedDegree += float64(edge.Detail.Weight)
				}
				return nil
			}
			if direction != graph.DegreeIn {
				if err := count(r.outgoing(ctx, tail, "")); err != nil {
					return nil, err
				}
			}
			if direction != graph.DegreeOut {
				if err := count(r.incoming(ctx, tail)); err != nil {
					return nil, err
				}
			}
			if r.reserveWork == nil {
				ranker.Add(candidate)
				continue
			}
			if err := ranker.AddAdmitted(candidate, func(evicted graph.DegreeEntry[string], oldSlots, newSlots int) error {
				keys := retainedKeys + uint64(len(candidate.Key))
				peak := keys + uint64(newSlots)*degreeRankSlotBytes
				if oldSlots != newSlots {
					peak += uint64(oldSlots) * degreeRankSlotBytes
				}
				keys -= uint64(len(evicted.Key))
				retained := keys + uint64(newSlots)*degreeRankSlotBytes
				if err := chargeWorkspace(ctx, r.workspace.admitKey, peak, retained); err != nil {
					return err
				}
				retainedKeys, retainedBytes = keys, retained
				return nil
			}); err != nil {
				return nil, err
			}
		}
	}
	ranked := ranker.Sorted()
	err := ctx.Err()
	if err == nil && r.retainWorkResult != nil {
		r.retainWorkResult(retainedBytes)
	}
	return ranked, err
}

func (r *Traversal[V]) liveDegreeCandidate(ctx context.Context, key string) (bool, error) {
	charge := r.chargeStorageRow
	if r.reserveWork != nil {
		point := pointKeyWork(key)
		if err := r.workspace.read(ctx, point); err != nil {
			return false, err
		}
		charge = func(bytes int) error {
			if err := r.chargeStorageRow(bytes); err != nil {
				return err
			}
			return r.workspace.read(ctx, point+uint64(bytes))
		}
	}
	return r.rows.HasVertexAtWithReadCharge(r.cut.Rows(), key, r.now, charge)
}
