package graphcache

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredEdgePrefixResetPublishesOrRetainsWholeBucket(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		floorFree, unprojected bool
		refuse                 bool
	}{
		{name: "causal selected"},
		{name: "floor-free retained", floorFree: true, refuse: true},
		{name: "causal retained without a projected bucket", unprojected: true, refuse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			key := EdgeKey[string]{Tail: "tail", Head: "first"}
			later := EdgeKey[string]{Tail: "tail", Head: "later"}
			physical := graphstore.EdgeKey[string](key)
			laterPhysical := graphstore.EdgeKey[string](later)
			stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall} }
			newer := graphstore.SourceID{ContribID: ContribID{1}}
			originalD4 := graphstore.Floor{HLC: stamp(2), Expiration: now.Add(time.Hour)}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(
					rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{Value: "tail"}),
					rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{Value: "first"}),
					rows.PutVertex(w, gen, later.Head, graphstore.Vertex[string]{Value: "later"}),
					putTestResetEdge(rows, w, gen, physical, graphstore.Edge{HLC: stamp(4)}, graphstore.Source{HLC: stamp(4), Weight: 1}),
					putTestResetEdge(rows, w, gen, laterPhysical, graphstore.Edge{HLC: stamp(9)}, graphstore.Source{HLC: stamp(9), Weight: 4}),
					rows.ReplaceSource(w, gen, physical, newer, nil, &graphstore.Source{HLC: stamp(8), Weight: 2}),
					rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}, graphstore.Floor{HLC: stamp(3)}),
					rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}, originalD4),
					rows.MarkSourceOrder(w, gen),
				)
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(db.EnsureTombstoneDeadlines(ctx), rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
				t.Fatal(err)
			}
			graph := NewGraphCacheWithStaging[string, string](time.Hour)
			graph.applicationClock = func() time.Time { return now }
			restore := graph.RestoreGraphOnlyStorageForServing
			if tc.unprojected {
				restore = graph.RestoreGraphOnlyStorageWithConnectedOmission
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				return restore(ctx, rows, view)
			}); err != nil {
				t.Fatal(err)
			}
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			if tc.unprojected && !graph.UsesSettledUnprojectedEdgeHeaders() {
				prepareTestUnprojectedEdges(t, graph, old, key, later)
			}
			priorBucket := graph.edges.bucket(key.Tail, key.Head)
			priorOccupancy := graph.storage.unprojectedEdgeCount
			if (priorBucket == nil) != tc.unprojected {
				t.Fatal("fixture has the wrong Edge residency")
			}
			wantD4 := graphstore.Floor{HLC: stamp(5), Expiration: now.Add(2 * time.Hour)}
			expiration := wantD4.Expiration
			candidates := []EdgeKey[string]{key, later}
			want := DeleteOutcomes{{Accepted: true, Existed: true}, {}}
			if tc.floorFree {
				expiration = time.Time{}
				wantD4 = originalD4
				candidates, want = candidates[:1], want[:1]
			}
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			if _, _, err := graph.PrepareStoredEdgePrefixReset(canceled, candidates, stamp(5), expiration); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled prefix preparation = %v", err)
			}
			if _, _, err := graph.PrepareStoredEdgePrefixReset(ctx, []EdgeKey[string]{key, key}, stamp(5), expiration); !errors.Is(err, ErrStoredEdgePrefixOrder) {
				t.Fatalf("duplicate candidate = %v", err)
			}
			if !tc.floorFree && !tc.unprojected {
				stage, outcomes, err := graph.PrepareStoredEdgePrefixReset(ctx, nil, stamp(5), expiration)
				if stage != nil || len(outcomes) != 0 || err != nil {
					stage.Abort()
					t.Fatalf("empty selection = %v/%+v/%v", stage, outcomes, err)
				}
				stage, outcomes, err = graph.PrepareStoredEdgePrefixReset(ctx, []EdgeKey[string]{later}, stamp(5), expiration)
				if stage != nil || !slices.Equal(outcomes, DeleteOutcomes{{}}) || err != nil {
					stage.Abort()
					t.Fatalf("superseded Edge acquired a stage = %v/%+v/%v", stage, outcomes, err)
				}
				stage, outcomes, err = graph.PrepareStoredEdgePrefixReset(ctx, []EdgeKey[string]{{Tail: key.Tail, Head: "absent"}}, stamp(5), expiration)
				if stage != nil || len(outcomes) != 0 || !errors.Is(err, ErrStoredEdgePrefixPreimage) {
					stage.Abort()
					t.Fatalf("unproven Edge preimage = %v/%+v/%v", stage, outcomes, err)
				}
			}
			stage, outcomes, err := graph.PrepareStoredEdgePrefixReset(ctx, candidates, stamp(5), expiration)
			if err != nil || stage == nil || !slices.Equal(outcomes, want) {
				t.Fatalf("prefix stage = %v/%+v/%v", stage != nil, outcomes, err)
			}
			defer stage.Abort()
			expected := graph.AppliedTombstoneWitnesses()
			write := func(writer StorageRowWriter[string, string], refuse error) (graphstore.TombstoneWitnesses, error) {
				return db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					if err := writer.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{}); err != nil {
						return err
					}
					return refuse
				}, nil, expected)
			}
			checkUnapplied := func() {
				if graph.edges.bucket(key.Tail, key.Head) != priorBucket || graph.storage.unprojectedEdgeCount != priorOccupancy {
					t.Fatal("planned delete changed the applied Edge before selection or retention")
				}
			}
			checkUnapplied()
			if tc.refuse {
				refusal := errors.New("definite WAL refusal")
				if _, err := write(stage, refusal); !errors.Is(err, refusal) {
					t.Fatalf("WAL refusal = %v", err)
				}
				checkUnapplied()
				retained := stage.RetainForRepair()
				stage.Commit()
				if !retained.TouchesEdges(func(actual EdgeKey[string]) bool { return actual == key }) ||
					retained.TouchesEdges(func(actual EdgeKey[string]) bool { return actual == later }) {
					t.Fatal("retained owner did not bind the exact victim")
				}
				if _, _, err := graph.PrepareStoredEdgePrefixReset(ctx, candidates, stamp(5), expiration); !errors.Is(err, ErrStoredEdgePrefixPreimage) {
					t.Fatalf("another owner claimed the same victim: %v", err)
				}
				published, err := write(retained, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := graph.StorageRetainedEdgeResetsPublished(expected.Edge, published.Edge, retained); err != nil {
					t.Fatal(err)
				}
			} else {
				published, err := write(stage, nil)
				if err != nil {
					t.Fatal(err)
				}
				checkUnapplied()
				if err := stage.StorageEdgeResetsPublished(expected.Edge, published.Edge); err != nil {
					t.Fatal(err)
				}
				stage.Commit()
			}
			if graph.EdgeCount() != 1 || graph.storage.detachedReset(physical) != nil || graph.StorageError() != nil {
				t.Fatal("published prefix left stale Edge occupancy or a repair owner")
			}
			if src, found, err := rows.GetSource(old.Snapshot, old.Generation, physical, newer); err != nil || !found || src.HLC != stamp(8) {
				t.Fatalf("old reader lost its later Source: %+v/%t/%v", src, found, err)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), physical)
				if err != nil || floors.Barrier != (hlc.Timestamp{}) || floors.Tombstone.HLC != wantD4.HLC || !floors.Tombstone.Expiration.Equal(wantD4.Expiration) {
					t.Fatalf("selected victim floors = %+v/%v, want D4 %+v", floors, err, wantD4)
				}
				if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, physical); err != nil {
					return err
				}
				if header, found, err := rows.GetEdge(view.Snapshot, view.Generation, laterPhysical); err != nil || !found || header.HLC != stamp(9) {
					t.Fatalf("unaccepted candidate changed: %+v/%t/%v", header, found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStoredEdgePrefixResetRefusesNewCausalIdentityAtCapacity(t *testing.T) {
	plain := EdgeKey[string]{Tail: "a", Head: "c"}
	physical := graphstore.EdgeKey[string](plain)
	graph, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, _ graphstore.EdgeKey[string]) error {
		return errors.Join(rows.PutVertex(w, gen, plain.Head, graphstore.Vertex[string]{}),
			putTestResetEdge(rows, w, gen, physical, graphstore.Edge{}, graphstore.Source{Weight: 2}))
	})
	ctx := t.Context()
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	graph.SetCausalMetadataLimits(CausalMetadataLimits{MaxEdgeEntries: 1})
	revision := db.CommittedRevision()
	expiration := time.Now().Add(time.Hour)
	stage, outcomes, err := graph.PrepareStoredEdgePrefixReset(ctx, []EdgeKey[string]{plain}, hlc.Timestamp{WallNs: 2}, expiration)
	stage.Abort()
	var capacity *CausalMetadataCapacityError
	if stage != nil || len(outcomes) != 0 || !errors.As(err, &capacity) || capacity.Kind != "edge" || capacity.Current != 1 || capacity.Requested != 1 {
		t.Fatalf("causal admission = %v/%v/%v", stage, outcomes, err)
	}
	if graph.EdgeCount() != 2 || graph.CausalMetadataStats().EdgeRejected != 1 || db.CommittedRevision() != revision {
		t.Fatal("causal refusal changed the selected Edge graph")
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if source, ok, err := rows.GetSource(view.Snapshot, view.Generation, physical, graphstore.SourceID{}); err != nil || !ok || source.Weight != 2 {
			t.Fatalf("refused prefix changed its live Source: %+v/%t/%v", source, ok, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStoredEdgePrefixResetRequiresCertifiedStorage(t *testing.T) {
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	for _, tc := range []struct {
		name  string
		graph *GraphCache[string, string]
	}{
		{name: "RAM graph", graph: NewGraphCache[string, string](time.Hour)},
		{name: "staging without storage", graph: NewGraphCacheWithStaging[string, string](time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stage, outcomes, err := tc.graph.PrepareStoredEdgePrefixReset(t.Context(), []EdgeKey[string]{key}, hlc.Timestamp{WallNs: 1}, time.Time{})
			stage.Abort()
			if stage != nil || len(outcomes) != 0 || !errors.Is(err, ErrStoredEdgePrefixPreimage) {
				t.Fatalf("uncertified prefix stage = %v/%+v/%v", stage, outcomes, err)
			}
		})
	}
}
