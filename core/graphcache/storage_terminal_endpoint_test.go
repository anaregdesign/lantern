package graphcache

import (
	"errors"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore"
)

func TestTerminalEndpointIncidenceProofStopsAtFirstExtraMembership(t *testing.T) {
	for _, tc := range []struct {
		name    string
		want    uint64
		rows    int
		visited int
		invalid bool
	}{
		{name: "complete", want: 3, rows: 3, visited: 3},
		{name: "missing", want: 3, rows: 2, visited: 2, invalid: true},
		{name: "additional", want: 3, rows: 20, visited: 4, invalid: true},
		{name: "unexpected membership of zero-degree endpoint", rows: 20, visited: 1, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			visited := 0
			rows := func(yield func(int, error) bool) {
				for i := range tc.rows {
					visited++
					if !yield(i, nil) {
						return
					}
				}
			}
			err := checkMaintenanceIncidenceCount(rows, tc.want)
			if (err != nil) != tc.invalid || tc.invalid && !errors.Is(err, graphstore.ErrInvalidRow) || visited != tc.visited {
				t.Fatalf("checked %d memberships, error %v, want %d/%t", visited, err, tc.visited, tc.invalid)
			}
		})
	}
}
