package graphcache

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestOwnedPeerVertexPutUpdatesOmittedAndEqualHLCPrimaries(t *testing.T) {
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
	stamp := hlc.Timestamp{WallNs: 5}
	deadline := time.Now().UTC().Add(time.Hour)
	original := graphstore.Vertex[string]{Value: "original", HLC: stamp}
	keys := []string{"delete", "replace"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range keys {
			if err := rows.PutVertex(w, gen, key, original); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	graph := NewGraphCacheWithStaging[string, string](0)
	if err := graph.RestoreGraphOnlyStorageForServing(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if graph.vertices.Count() != 0 || graph.VertexCount() != 2 {
		t.Fatal("expected both selected preimages without descriptors")
	}
	items := []VertexItem[string, string]{
		{Key: "delete", CausalBarrier: true}, {Key: "replace", Value: "replacement", Expiration: deadline},
	}
	outcomes, final, owner, err := graph.TryApplyOwnedPeerVertexPuts(ctx, items, stamp, func(a, b string) bool { return a == b })
	if err != nil || owner == nil || !owner.HoldsLivePreimage("replace") || owner.Absence() == nil ||
		!slices.Equal(outcomes, []PutOutcome{PutOutcomeExpired, PutOutcomeAppliedAndLive}) || !slices.Equal(final, []int{0, 1}) {
		t.Fatalf("equal-HLC exact peer effects = %v/%v/%v", outcomes, final, err)
	}
	if graph.VertexCount() != 1 {
		t.Fatal("omitted replacement and removal changed physical census incorrectly")
	}
	if _, _, duplicate, err := graph.TryApplyOwnedPeerVertexPuts(ctx, items, stamp, func(a, b string) bool { return a == b }); duplicate != nil || !errors.Is(err, ErrStoredVertexAbsencePending) {
		t.Fatalf("overlapping batch bypassed pending absence: %v", err)
	}
	terminalScope := StorageKeys[string]{Vertices: []string{"delete"}}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return graph.storage.withBorrowedRows(snap, gen, func(view *graphstore.ReadView) error {
			handled, err := owner.StoreLiveReplacement(ctx, view, rows, w, "replace")
			if err != nil || !handled {
				t.Fatalf("equal-HLC replacement writer = %t/%v", handled, err)
			}
			return owner.Absence().StoreTerminalRows(ctx, view, rows, w, terminalScope, graphstore.Floor{HLC: stamp})
		})
	}); err != nil {
		t.Fatal(err)
	}
	owner.Absence().StorageVerticesPublished(terminalScope)
	if !owner.StorageLiveReplacementPublished("replace") || graph.StorageError() != nil || graph.hasPendingVertexAbsencesLocked() {
		t.Fatalf("exact ack did not settle both keys: %v", graph.StorageError())
	}
	if graph.vertices.Count() != 0 || graph.VertexCount() != 1 || graph.VertexHLCCount() != 0 {
		t.Fatal("exact peer repair retained the isolated finite descriptor or lost its census")
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		for _, key := range keys {
			before, found, err := rows.GetVertex(old.Snapshot, old.Generation, key)
			if err != nil || !found || before != original {
				t.Fatalf("old pin %q changed: %+v/%t/%v", key, before, found, err)
			}
			selected, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
			if err != nil || found != (key == "replace") || found && (selected.HLC != stamp || selected.Value != "replacement" || !selected.Expiration.Equal(deadline)) {
				t.Fatalf("exact selected row %q = %+v/%t/%v", key, selected, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGraphOnlyPeerPutChecksPermanentConnectedReplacement(t *testing.T) {
	f := newGraphOnlyVertexFixture(t)
	ctx := t.Context()
	stamp := hlc.Timestamp{WallNs: 2}
	item := VertexItem[string, string]{Key: f.key, Value: "peer replacement"}
	equal := func(a, b string) bool { return a == b }
	outcomes, final, owner, err := f.graph.TryApplyGraphOnlyPeerVertexPuts(ctx, []VertexItem[string, string]{item}, stamp, equal)
	if err != nil || owner == nil || !owner.HoldsLivePreimage(f.key) ||
		!slices.Equal(outcomes, []PutOutcome{PutOutcomeAppliedAndLive}) || !slices.Equal(final, []int{0}) ||
		f.graph.VertexCount() != 2 {
		t.Fatalf("peer Put = %v/%v/%v/%v, count=%d", outcomes, final, owner, err, f.graph.VertexCount())
	}
	write := func(refused error) error {
		return f.db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return f.graph.storage.withBorrowedRows(snap, gen, func(view *graphstore.ReadView) error {
				handled, err := owner.StoreLiveReplacement(ctx, view, f.rows, w, f.key)
				if !handled {
					t.Fatal("peer retry did not own the exact writer row")
				}
				if err != nil {
					return err
				}
				return refused
			})
		})
	}
	refused := errors.New("definite peer WAL refusal")
	if err := write(refused); !errors.Is(err, refused) {
		t.Fatalf("initial peer WAL = %v", err)
	}
	if err := write(nil); err != nil {
		t.Fatal(err)
	}
	if !owner.StorageLiveReplacementPublished(f.key) {
		t.Fatal("peer Put did not acknowledge selection")
	}
	f.checkSelected(t, item.Value, true, graphstore.Floor{})
}

func TestStoredGraphOnlyPeerVertexPutProjectsOnlySelectedEffects(t *testing.T) {
	f := openTestGraphOnlyVertexFixture(t, true)
	ctx := t.Context()
	equal := func(a, b string) bool { return a == b }
	keys := StorageKeys[string]{Vertices: []string{f.key}}
	attempt := func(item VertexItem[string, string], stamp hlc.Timestamp, want PutOutcome, refusal error) {
		t.Helper()
		tx, err := f.graph.BeginStoredGraphOnlyPeerVertexPut(ctx, []VertexItem[string, string]{item}, stamp, equal)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Abort()
		if result := tx.Result().Outcomes; !slices.Equal(result, []PutOutcome{want}) {
			t.Fatalf("peer Put outcomes = %v, want %v", result, want)
		}
		revision := f.db.CommittedRevision()
		tx.ApplyPreparedPeerPut()
		expected := f.graph.AppliedTombstoneWitnesses()
		published, err := f.db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := tx.StoreRows(ctx, f.rows, snap, w, gen, keys); err != nil {
				return err
			}
			return refusal
		}, nil, expected)
		if refusal != nil {
			if !errors.Is(err, refusal) || f.db.CommittedRevision() != revision {
				t.Fatalf("refused Put writer = %v", err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		tx.StorageVerticesPublished(keys)
		if err := errors.Join(f.graph.StorageVertexTombstonesPublished(expected.Vertex, published.Vertex),
			f.graph.StorageEdgeWritePublished(expected.Edge, published.Edge, keys),
			tx.StorageVerticesSettled(ctx, keys.Vertices)); err != nil {
			t.Fatal(err)
		}
		tx.Commit()
	}
	item := VertexItem[string, string]{Key: f.key, Value: "exact peer successor"}
	stamp := hlc.Timestamp{WallNs: 2}
	attempt(item, stamp, PutOutcomeAppliedAndLive, errors.New("definite peer WAL refusal"))
	f.checkSelected(t, f.before.Value, true, graphstore.Floor{})
	attempt(item, stamp, PutOutcomeAppliedAndLive, nil)
	f.checkSelected(t, item.Value, true, graphstore.Floor{})
	old := VertexItem[string, string]{Key: f.key, Value: "older peer effect"}
	attempt(old, f.before.HLC, PutOutcomeSuperseded, nil)
	f.checkSelected(t, item.Value, true, graphstore.Floor{})
	if f.graph.vertices.Count() != 0 {
		t.Fatal("selected permanent replacement hydrated the connected descriptor")
	}
}
