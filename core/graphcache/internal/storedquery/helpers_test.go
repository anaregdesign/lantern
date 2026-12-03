package storedquery

import (
	"github.com/anaregdesign/lantern/core/graphstore"
)

// putTestResetEdge seeds the metadata and the weight produced by one Put.
func putTestResetEdge[K comparable, V any](rows *graphstore.Rows[K, V], batch graphstore.Writer, gen uint64, key graphstore.EdgeKey[K], edge graphstore.Edge, reset graphstore.Source) error {
	if err := rows.PutEdge(batch, gen, key, edge); err != nil {
		return err
	}
	return rows.ReplaceSource(batch, gen, key, graphstore.SourceID{}, nil, &reset)
}
