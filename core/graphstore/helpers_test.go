package graphstore

func putResetForTest[K comparable, V any](rows *Rows[K, V], w Writer, gen uint64, key EdgeKey[K], edge Edge, source Source) error {
	if err := rows.PutEdge(w, gen, key, edge); err != nil {
		return err
	}
	return rows.ReplaceSource(w, gen, key, SourceID{}, nil, &source)
}
