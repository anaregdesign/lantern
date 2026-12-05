package graphcache

import (
	"context"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/tarp"
)

// retireStoredEdgeSources deletes expired preimages without keeping a full
// source bucket or a list of expired identities. Explicit replacements in the
// same row plan update their primary keys and previous order keys separately.
func retireStoredEdgeSources[S comparable, T any](ctx context.Context, rows *graphstore.Rows[S, T], snap *tarp.Snapshot, b graphstore.Writer, gen uint64, key graphstore.EdgeKey[S], cutoff time.Time, replaced func(graphstore.SourceID) bool) (bool, error) {
	removed := false
	for row, err := range rows.Sources(ctx, snap, gen, key) {
		if err != nil {
			return false, err
		}
		if !cache.IsLiveAt(row.Source.Expiration, cutoff) && !replaced(row.ID) {
			if err := rows.ReplaceSource(b, gen, key, row.ID, &row.Source, nil); err != nil {
				return false, err
			}
			removed = true
		}
	}
	return removed, ctx.Err()
}

func stageOwnedExpiredEdgeSources[S comparable, T any](ctx context.Context, rows *graphstore.Rows[S, T], snap *tarp.Snapshot, batch graphstore.Writer, generation uint64, key graphstore.EdgeKey[S], cutoff time.Time, want graphstore.ExpiredSourceDigest, replacements []storedEdgeAppendSource) (bool, error) {
	replaced := make(map[graphstore.SourceID]struct{}, len(replacements))
	for _, row := range replacements {
		if row.before != nil {
			replaced[row.ID] = struct{}{}
		}
	}
	removed := false
	got, err := rows.WalkExpiredEdgeSources(ctx, snap, generation, key, cutoff, func(row graphstore.SourceEntry) error {
		if _, keep := replaced[row.ID]; keep {
			return nil
		}
		if err := rows.ReplaceSource(batch, generation, key, row.ID, &row.Source, nil); err != nil {
			return err
		}
		removed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if got != want {
		return false, fmt.Errorf("%w: expired Edge Sources changed before Add publication", graphstore.ErrInvalidRow)
	}
	return removed, nil
}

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

func writeSourceChanges[S comparable, T any](w *weight, rows *graphstore.Rows[S, T], snap *tarp.Snapshot, b graphstore.Writer, gen uint64, key graphstore.EdgeKey[S], present bool) error {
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
	if present {
		return rows.UpdateEdge(b, gen, key, edge)
	}
	return rows.PutEdge(b, gen, key, edge)
}
