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

func TestOwnedPeerVertexDeletesMaskOmittedPhysicalRows(t *testing.T) {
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
	original := graphstore.Vertex[string]{Value: "original", HLC: hlc.Timestamp{WallNs: 1}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range []string{"first", "other"} {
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
	if err := graph.RestoreStorageForServing(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	graph.storage.omitsPermanentIsolatedVertices = true
	for _, key := range []string{"first", "other"} {
		if !graph.vertices.Detach(key) {
			t.Fatalf("expected omitted positive seed for %q", key)
		}
	}
	floor := graphstore.Floor{HLC: hlc.Timestamp{WallNs: 2}, Expiration: time.Now().Add(time.Minute)}
	outcomes, first, err := graph.TryApplyOwnedPeerVertexDeletes(ctx, []string{"first", "first"}, floor.HLC, floor.Expiration)
	if err != nil || first == nil || !slices.Equal(outcomes, DeleteOutcomes{{Accepted: true, Existed: true}, {Accepted: true}}) {
		t.Fatalf("first sparse owner's exact outcomes = %v, %v", outcomes, err)
	}
	if _, owner, err := graph.TryApplyOwnedPeerVertexDeletes(ctx, []string{"other", "first"}, floor.HLC, floor.Expiration); owner != nil ||
		!errors.Is(err, ErrStoredVertexAbsencePending) || graph.VertexCount() != 1 {
		t.Fatalf("intersecting batch changed another applied preimage: %v, count %d", err, graph.VertexCount())
	}
	_, other, err := graph.TryApplyOwnedPeerVertexDeletes(ctx, []string{"other"}, hlc.Timestamp{}, time.Time{})
	if err != nil || other == nil || graph.VertexCount() != 0 {
		t.Fatalf("second sparse owner failed: %v, count %d", err, graph.VertexCount())
	}
	for _, key := range []string{"other", "first"} {
		if got, present, err := graph.ReadVertex(key); err != nil || present {
			t.Fatalf("pending sparse absence %q = %q/%t/%v", key, got, present, err)
		}
	}
	for _, entry := range []struct {
		key   string
		owner *StoredVertexAbsence[string, string]
	}{{"other", other}, {"first", first}} {
		scope := StorageKeys[string]{Vertices: []string{entry.key}}
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if entry.owner == other {
				return other.StoreRows(ctx, rows, snap, w, gen, scope)
			}
			return graph.storage.withBorrowedRows(snap, gen, func(view *graphstore.ReadView) error {
				return entry.owner.StoreTerminalRows(ctx, view, rows, w, scope, floor)
			})
		}); err != nil {
			t.Fatal(err)
		}
		entry.owner.StorageVerticesPublished(scope)
		if got, present, err := graph.ReadVertex(entry.key); err != nil || present {
			t.Fatalf("selected sparse absence %q = %q/%t/%v", entry.key, got, present, err)
		}
		if got, present, err := rows.GetVertex(old.Snapshot, old.Generation, entry.key); err != nil || !present || got != original {
			t.Fatalf("old cut %q = %v/%t/%v", entry.key, got, present, err)
		}
	}
	if graph.hasPendingVertexAbsencesLocked() || graph.VertexHLCCount() != 0 || graph.CausalMetadataStats().VertexEntries != 1 {
		t.Fatal("settled sparse Deletes left pending ownership or incorrect causal accounting")
	}
}

func TestGraphOnlyPeerDeleteOwnsPermanentConnectedPreimage(t *testing.T) {
	f := newGraphOnlyVertexFixture(t)
	ctx := t.Context()
	floor := graphstore.Floor{HLC: hlc.Timestamp{WallNs: 2}, Expiration: time.Now().Add(time.Hour)}
	keys := StorageKeys[string]{Vertices: []string{f.key, f.key}}
	outcomes, owner, err := f.graph.TryApplyGraphOnlyPeerVertexDeletes(ctx, keys.Vertices, floor.HLC, floor.Expiration)
	if err != nil || owner == nil || !slices.Equal(outcomes.Existed(), []bool{true, false}) || f.graph.VertexCount() != 1 {
		t.Fatalf("peer Delete = %v/%v/%v, count=%d", outcomes, owner, err, f.graph.VertexCount())
	}
	refused := errors.New("definite peer WAL refusal")
	if err := f.writeAbsence(t, owner, floor, refused); !errors.Is(err, refused) {
		t.Fatalf("initial peer WAL = %v", err)
	}
	if _, extra, err := f.graph.TryApplyOwnedPeerVertexDeletes(ctx, []string{f.key}, floor.HLC, floor.Expiration); extra != nil ||
		!errors.Is(err, ErrStoredVertexAbsencePending) {
		t.Fatalf("pending owner overlap = %v/%v", extra, err)
	}
	if err := f.writeAbsence(t, owner, floor, nil); err != nil {
		t.Fatal(err)
	}
	owner.StorageVerticesPublished(keys)
	f.checkSelected(t, "", false, floor)
}

func TestStoredGraphOnlyPeerVertexDeleteRefusalAndSelection(t *testing.T) {
	for _, tc := range []struct {
		name       string
		expiration time.Time
	}{
		{name: "causal", expiration: time.Now().UTC().Add(time.Hour)},
		{name: "floor-free"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := openTestGraphOnlyVertexFixture(t, true)
			ctx := t.Context()
			stamp := hlc.Timestamp{WallNs: 2}
			keys := StorageKeys[string]{Vertices: []string{f.key, f.key}}
			expectFloor := graphstore.Floor{}
			if !tc.expiration.IsZero() {
				expectFloor = graphstore.Floor{HLC: stamp, Expiration: tc.expiration}
			}
			refused := errors.New("definite peer WAL refusal")
			attempt := func(refusal error) {
				t.Helper()
				tx, err := f.graph.BeginStoredGraphOnlyPeerVertexDelete(ctx, keys.Vertices, stamp, tc.expiration)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Abort()
				if result := tx.Result(); !slices.Equal(result, DeleteOutcomes{{Accepted: true, Existed: true}, {Accepted: true}}) {
					t.Fatalf("duplicate Delete decisions = %+v", result)
				}
				revision := f.db.CommittedRevision()
				if err := f.db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					return tx.StoreRows(ctx, f.rows, snap, w, gen, keys)
				}); !errors.Is(err, ErrStoredVertexWriterPreimage) || f.db.CommittedRevision() != revision {
					t.Fatalf("unapplied Delete writer = %v", err)
				}
				tx.ApplyPreparedPeerDelete()
				expected := f.graph.AppliedTombstoneWitnesses()
				published, err := f.db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					if err := tx.StoreRows(ctx, f.rows, snap, w, gen, keys); err != nil {
						return err
					}
					return refusal
				}, nil, expected)
				if refusal != nil {
					if !errors.Is(err, refusal) || f.db.CommittedRevision() != revision {
						t.Fatalf("refused Delete writer = %v", err)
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
			attempt(refused)
			f.checkSelected(t, f.before.Value, true, graphstore.Floor{})
			attempt(nil)
			f.checkSelected(t, "", false, expectFloor)
		})
	}
}
