package graphcache

import (
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/tarp"
)

// A value loaded from the committed store has a known starting state. Track
// only changed sources while editing that bucket, including TTL collection.
// New or completely replaced buckets still use the full postimage path.
type sourceChanges map[graphstore.SourceID]sourceChange

type sourceChange struct {
	source  graphstore.Source
	deleted bool
}

func (v weightValue) sourceEntry() graphstore.SourceEntry {
	return graphstore.SourceEntry{
		ID:     graphstore.SourceID{ContribID: v.contribID, Ordinal: v.ordinal},
		Source: graphstore.Source{Weight: v.value, Expiration: v.expiration, HLC: v.hlc, DerivedAggregate: v.derivedAggregate},
	}
}

func weightFromSource(row graphstore.SourceEntry) weightValue {
	return weightValue{value: row.Source.Weight, expiration: row.Source.Expiration, hlc: row.Source.HLC,
		contribID: row.ID.ContribID, ordinal: row.ID.Ordinal, derivedAggregate: row.Source.DerivedAggregate}
}

func (changes sourceChanges) note(v weightValue, deleted bool) {
	if changes == nil {
		return
	}
	row := v.sourceEntry()
	changes[row.ID] = sourceChange{source: row.Source, deleted: deleted}
}

func writeSourceChanges[S comparable, T any](w *weight, rows *graphstore.Rows[S, T], snap *tarp.Snapshot, b graphstore.Writer, gen uint64, key graphstore.EdgeKey[S]) error {
	edge := graphstore.Edge{HLC: w.lastHLC, LastOrdinal: w.lastOrdinal}
	for id, change := range w.changes {
		old, found, err := rows.GetSource(snap, gen, key, id)
		if err != nil {
			return err
		}
		var before, after *graphstore.Source
		if found {
			before = &old
		}
		if !change.deleted {
			after = &change.source
		}
		if err := rows.ReplaceSource(b, gen, key, id, before, after); err != nil {
			return err
		}
	}
	return rows.UpdateEdge(b, gen, key, edge)
}
