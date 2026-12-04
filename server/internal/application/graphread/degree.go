package graphread

import (
	"context"

	"github.com/anaregdesign/lantern/core/graph"
)

// DegreeView ranks admitted Vertices on one committed read attempt.
type DegreeView interface {
	Degree(context.Context, DegreeQuery) ([]graph.DegreeEntry[string], error)
}

type DegreeQuery struct {
	Prefix    string
	Limit     int
	Direction graph.DegreeDirection
	Weighted  bool
}

type BorrowDegree func(context.Context, func(DegreeView) error) error

func TopVerticesByDegree(ctx context.Context, borrow BorrowDegree, query DegreeQuery) ([]graph.DegreeEntry[string], error) {
	var ranked []graph.DegreeEntry[string]
	err := borrow(ctx, func(view DegreeView) error {
		// Release a discarded cut's ranking before building its replacement.
		ranked = nil
		var err error
		ranked, err = view.Degree(ctx, query)
		return err
	})
	if err != nil {
		return nil, err
	}
	return ranked, nil
}
