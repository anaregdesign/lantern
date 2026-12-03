package storedquery

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graph/traversal"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredTraversalStorageBytesDoNotConsumeRemainingRows(t *testing.T) {
	reader := NewTraversal[struct{}](nil, nil, time.Time{}, nil, traversal.PPRWorkBudget{MaxTouchedEdges: 2})
	if err := reader.chargeStorageRow(maxStoredTraversalReadBytes); err != nil {
		t.Fatal(err)
	}
	err := reader.chargeStorageRow(1)
	var exhaustion *storedTraversalBudgetError
	if !errors.Is(err, ErrStoredTraversalBudgetExceeded) || !errors.As(err, &exhaustion) ||
		exhaustion.resource != storedTraversalBytes || exhaustion.limit != maxStoredTraversalReadBytes {
		t.Fatalf("expected byte budget error, got %v", err)
	}
	if reader.storageRows != 1 || reader.storageBytes != maxStoredTraversalReadBytes {
		t.Fatalf("rejected row charged counters: rows=%d bytes=%d", reader.storageRows, reader.storageBytes)
	}
}

func TestStoredTraversalVertexMaterializationKeepsOnlyLiveOwnedReads(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0).UTC()
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(writer, gen, "old", graphstore.Vertex[string]{Value: "elapsed", Expiration: now.Add(-time.Second)}),
			rows.PutVertex(writer, gen, "new", graphstore.Vertex[string]{Value: "live", Expiration: now.Add(time.Second)}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		var reserved, retained []uint64
		reserve := func(bytes uint64) error {
			reserved = append(reserved, bytes)
			return nil
		}
		retain := func(bytes uint64) { retained = append(retained, bytes) }
		walk := NewTraversal(rows, view, now, nil, traversal.PPRWorkBudget{})
		walk.WithVertexMaterialization(reserve, retain)
		if value, found, err := walk.vertex("old"); value != "" || found || err != nil || len(reserved) != 1 || reserved[0] <= uint64(len("elapsed")) || len(retained) != 0 {
			t.Fatalf("elapsed body reservation/ownership = %q/%t/%v, reserved %v, retained %v", value, found, err, reserved, retained)
		}
		if value, found, err := walk.vertex("new"); value != "live" || !found || err != nil || len(reserved) != 2 || len(retained) != 1 || retained[0] != reserved[1] {
			t.Fatalf("live body reservation/ownership = %q/%t/%v, reserved %v, retained %v", value, found, err, reserved, retained)
		}
		reserved, retained = nil, nil
		limited := NewTraversal(rows, view, now, nil, traversal.PPRWorkBudget{MaxTouchedEdges: 1})
		limited.WithVertexMaterialization(reserve, retain)
		if _, _, err := limited.vertex("old"); err != nil {
			return err
		}
		if value, found, err := limited.vertex("new"); value != "" || found || !errors.Is(err, ErrStoredTraversalBudgetExceeded) || len(reserved) != 1 || len(retained) != 0 {
			t.Fatalf("transport allowance displaced the storage row limit: %q/%t/%v, reserved %v, retained %v", value, found, err, reserved, retained)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
