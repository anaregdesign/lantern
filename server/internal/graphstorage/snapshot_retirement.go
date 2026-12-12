package graphstorage

import (
	"context"
	"iter"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/server/internal/snapshotretirement"
)

// MergeSnapshotRetiredD4 translates verified wire cells into the hidden
// generation's retirement rows and preserves the iterator's failure.
func MergeSnapshotRetiredD4(ctx context.Context, target *graphstore.Generation, source iter.Seq2[snapshotretirement.Cell, error]) error {
	return target.MergeRetiredD4(ctx, func(yield func(graphstore.RetiredD4Cell, error) bool) {
		for cell, err := range source {
			if err != nil {
				yield(graphstore.RetiredD4Cell{}, err)
				return
			}
			var family graphstore.FloorKind
			switch cell.Family {
			case snapshotretirement.VertexD4:
				family = graphstore.VertexTombstone
			case snapshotretirement.EdgeD4:
				family = graphstore.EdgeTombstone
			case snapshotretirement.ContributionD4:
				family = graphstore.ContributionTombstone
			default:
				yield(graphstore.RetiredD4Cell{}, snapshotretirement.ErrInvalid)
				return
			}
			if !yield(graphstore.RetiredD4Cell{Family: family, Bucket: cell.Bucket, HLC: cell.HLC}, nil) {
				return
			}
		}
	})
}
