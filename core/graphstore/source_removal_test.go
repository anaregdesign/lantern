package graphstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestSourceRemovalRejectsIncompleteOrCanceledEdit(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "a", Head: "b"}
	header := Edge{LastOrdinal: 1}
	reset := Source{Weight: 2}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		if err := putResetForTest(rows, b, gen, key, header, reset); err != nil {
			return err
		}
		return rows.MarkSourceOrder(b, gen)
	}); err != nil {
		t.Fatal(err)
	}
	planRemoval := func() (SourceRemoval[string], error) {
		view, err := db.Read()
		if err != nil {
			return SourceRemoval[string]{}, err
		}
		defer func() { _ = view.Close() }()
		return rows.PlanSourceRemoval(ctx, view, key, header, header, time.Unix(100, 0), func(SourceID, Source) bool { return false })
	}
	plan, err := planRemoval()
	if err != nil {
		t.Fatal(err)
	}
	stage := func(editCtx context.Context) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, b Writer) error {
			return rows.StageSourceRemoval(editCtx, snap, b, gen, plan)
		})
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := stage(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled edit = %v", err)
	}
	// An unindexed canonical row is detected even when the edit would remove
	// every source. Reject its batch before any header or source disappears.
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		return rows.PutSource(b, gen, key, SourceID{Ordinal: 1}, Source{Weight: 3})
	}); err != nil {
		t.Fatal(err)
	}
	if err := stage(ctx); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("unindexed source edit = %v", err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, b Writer) error {
		if source, found, err := rows.GetSource(snap, gen, key, SourceID{}); err != nil || !found || source != reset {
			t.Fatalf("rejected edit affected reset: %+v, %t, %v", source, found, err)
		}
		// Leave the order locator pointing at a missing canonical source.
		return rows.DeleteSource(b, gen, key, SourceID{})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := planRemoval(); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("missing source during planning = %v", err)
	}
}
