package graphstore

import "testing"

func putResetForTest[K comparable, V any](rows *Rows[K, V], w Writer, gen uint64, key EdgeKey[K], edge Edge, source Source) error {
	if err := rows.PutEdge(w, gen, key, edge); err != nil {
		return err
	}
	return rows.ReplaceSource(w, gen, key, SourceID{}, nil, &source)
}

func assertSourceRetirementObservation(t *testing.T, db *DB, pairs, encodedBytes uint64) {
	t.Helper()
	got := db.StorageObservation()
	if got.GraphSourceRetirementPendingPairs != pairs || got.GraphSourceRetirementPendingEncodedBytes != encodedBytes {
		t.Fatalf("Source retirement observation = %d pairs/%d bytes, want %d/%d",
			got.GraphSourceRetirementPendingPairs, got.GraphSourceRetirementPendingEncodedBytes, pairs, encodedBytes)
	}
}
