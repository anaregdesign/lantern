package storedquery

import (
	"context"
	"fmt"
	"iter"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphcache/internal/ranking"
	"github.com/anaregdesign/lantern/core/graphstore"
)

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
	for interval := range r.scope.Ranges(prefix, false, false) {
		for tail, err := range r.rows.VertexKeysRange(ctx, r.cut.Rows(), interval.Lower, interval.Upper, nil, false) {
			if err == nil {
				err = r.chargeStorageRow(len(tail))
			}
			if err != nil {
				return nil, err
			}
			present, err := r.rows.HasVertexAtWithReadCharge(r.cut.Rows(), tail, r.now, r.chargeStorageRow)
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
			ranker.Add(candidate)
		}
	}
	return ranker.Sorted(), ctx.Err()
}
