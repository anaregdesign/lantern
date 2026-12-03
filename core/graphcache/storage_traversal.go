package graphcache

import (
	"time"

	"github.com/anaregdesign/lantern/core/graphcache/internal/storedquery"
	"github.com/anaregdesign/lantern/core/graphstore"
)

// ErrStoredTraversalBudgetExceeded identifies exhausted stored graph query budgets.
var ErrStoredTraversalBudgetExceeded = storedquery.ErrStoredTraversalBudgetExceeded

// StoredTraversal evaluates graph queries against an admitted, immutable cut.
// The caller owns the cut and uses one traversal reader per attempt.
type StoredTraversal[V any] = storedquery.Traversal[V]

// NewStoredTraversal binds the reader to the selected storage cut and scope.
func NewStoredTraversal[V any](rows *graphstore.Rows[string, V], cut *graphstore.ReadView, now time.Time, scope *QueryView, budget PPRWorkBudget) *StoredTraversal[V] {
	return storedquery.NewTraversal(rows, cut, now, scope, budget)
}
