package graphstore

import (
	"errors"
	"fmt"
	"testing"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestSpilledUpdateFoldsFinalTopologyByEndpoint(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{21})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	self := EdgeKey[string]{Tail: "head", Head: "head"}
	removed := EdgeKey[string]{Tail: "gone", Head: "head\x00"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(rows.PutEdge(w, gen, self, Edge{}), rows.PutEdge(w, gen, removed, Edge{}), rows.MarkIncomingEdgeIndex(w, gen))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	const pairs = 4200
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		// Flood only the first batch sizer. The distinct row plan is small
		// enough for the coalesced path after its topology projection spills.
		key := append(ServicePrefix(gen), 0)
		for range tarp.MaxWriteBatchEntries {
			w.Delete(key)
		}
		if err := rows.DeleteEdge(w, gen, self); err != nil {
			return err
		}
		for i := range pairs {
			key := EdgeKey[string]{Tail: fmt.Sprintf("tail/%04d", i), Head: "head\x00"}
			if err := rows.PutEdge(w, gen, key, Edge{}); err != nil {
				return err
			}
		}
		return errors.Join(rows.PutEdge(w, gen, self, Edge{}), rows.DeleteEdge(w, gen, removed))
	}); err != nil {
		t.Fatal(err)
	}
	scratch := db.StorageObservation()
	if scratch.GraphRowRunOpenFiles != 0 || scratch.GraphRowRunEncodedBytes != 0 ||
		scratch.GraphRowRunPeakOpenFiles < 4 || scratch.GraphRowRunPeakEncodedBytes == 0 {
		t.Fatalf("ordinary rows and topology workspace were not observed and released: %+v", scratch)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	if got, ok, err := rows.GetTopologyStats(view.Snapshot, view.Generation); err != nil || !ok || got != (TopologyStats{NonemptyTails: pairs + 1, Edges: pairs + 1}) {
		t.Fatalf("new topology totals = %+v, %v, %v", got, ok, err)
	}
	for key, want := range map[string]TopologyDegree{
		"head": {In: 1, Out: 1}, "head\x00": {In: pairs}, "gone": {}, "tail/0000": {Out: 1}, "tail/4199": {Out: 1},
	} {
		if got, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, key); err != nil || got != want {
			t.Fatalf("degree %q = %+v, %v; want %+v", key, got, err, want)
		}
	}
	if got, err := rows.GetTopologyDegree(old.Snapshot, old.Generation, "head\x00"); err != nil || got != (TopologyDegree{In: 1}) {
		t.Fatalf("old topology cut changed: %+v, %v", got, err)
	}
}
