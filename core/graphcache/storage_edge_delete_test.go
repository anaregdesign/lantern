package graphcache

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/tarp"
)

func TestStoredEdgeDeleteWithoutRetentionClearsNewerBucketAndBarrier(t *testing.T) {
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
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	stamp := func(at int64) hlc.Timestamp { return hlc.Timestamp{WallNs: at} }
	now := time.Unix(100, 0)
	d4 := graphstore.Floor{HLC: stamp(2), Expiration: now.Add(time.Hour)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp(4)}, graphstore.Source{HLC: stamp(4), Weight: 1}),
			rows.ReplaceSource(w, gen, key, graphstore.SourceID{ContribID: ContribID{1}}, nil, &graphstore.Source{HLC: stamp(5), Weight: 2}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}, graphstore.Floor{HLC: stamp(3)}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}, d4),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return graph.RestoreStorage(ctx, rows, view) }); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	graph.SetCausalMetadataLimits(CausalMetadataLimits{MaxEdgeEntries: 1})
	graph.edgeTombstoneDeadlines = indexedCausalDeadlineHeap[EdgeKey[string], hlc.Timestamp]{}
	keys := []EdgeKey[string]{EdgeKey[string](key), EdgeKey[string](key), {Tail: "absent", Head: "head"}}
	want := DeleteOutcomes{{Accepted: true, Existed: true}, {Accepted: true}, {Accepted: true}}
	prepare := func() *EdgeDeleteTransaction[string, string] {
		t.Helper()
		tx, err := graph.PrepareStoredEdgeDelete(ctx, keys, stamp(1), time.Time{}, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		if actual := tx.Result(); !reflect.DeepEqual(actual, want) {
			t.Fatalf("floor-free acceptance = %+v, want %+v", actual, want)
		}
		tx.Apply()
		return tx
	}
	prepare().Abort()
	if graph.edgeTombstoneDeadlines.Len() != 0 {
		t.Fatal("unapplied D3 deletion materialized its unchanged D4")
	}
	tx := prepare()
	expected := graph.AppliedTombstoneWitnesses()
	published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return tx.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Edges: keys})
	}, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.StorageEdgeTombstonesPublished(expected.Edge, published.Edge); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key)
		if err != nil || floors.Barrier != (hlc.Timestamp{}) || floors.Tombstone.HLC != d4.HLC || !floors.Tombstone.Expiration.Equal(d4.Expiration) {
			t.Fatalf("selected floors = %+v/%v, want D4 %+v", floors, err, d4)
		}
		return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestFloorFreeStoredDeleteRepairsCertifiedUnprojectedHeader(t *testing.T) {
	for _, omitFloors := range []bool{false, true} {
		name := "materialized floors"
		if omitFloors {
			name = "certified unprojected floors"
		}
		t.Run(name, func(t *testing.T) { checkFloorFreeUnprojectedDelete(t, omitFloors) })
	}
}

func checkFloorFreeUnprojectedDelete(t *testing.T, omitFloors bool) {
	t.Helper()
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
	at := time.Unix(3300, 0).UTC()
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "shared"}
	survivor := graphstore.EdgeKey[string]{Tail: "shared", Head: "b"}
	header := graphstore.Edge{HLC: stamp(4), LastOrdinal: 11}
	d3 := graphstore.Floor{HLC: stamp(3)}
	d4 := graphstore.Floor{HLC: stamp(2), Expiration: at.Add(time.Hour)}
	newer := graphstore.Source{HLC: stamp(9), Weight: 3}
	newerID := graphstore.SourceID{ContribID: ContribID{1}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, endpoint := range []string{"a", "shared", "b"} {
			if err := rows.PutVertex(w, gen, endpoint, graphstore.Vertex[string]{Value: endpoint}); err != nil {
				return err
			}
		}
		return errors.Join(
			putTestResetEdge(rows, w, gen, key, header, graphstore.Source{HLC: header.HLC, Weight: 1}),
			rows.ReplaceSource(w, gen, key, newerID, nil, &newer),
			putTestResetEdge(rows, w, gen, survivor, graphstore.Edge{}, graphstore.Source{Weight: 2}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}, d3),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}, d4),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.applicationClock = func() time.Time { return at }
	mode := restoreStorageSparseStartup | restoreStorageOmitFinite
	if omitFloors {
		mode |= restoreStorageOmitEdgeBarriersStartup | restoreStorageOmitEdgeDeadlinesStartup
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.restoreActiveStorage(ctx, rows, view, mode)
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
	prepareTestUnprojectedEdges(t, graph, old, EdgeKey[string](key))
	checkTestEdgeOccupancy(t, graph, 2, 3)
	if graph.storage.omitsSettledEdgeBarriers != omitFloors || graph.storage.omitsSettledEdgeTombstoneDeadlines != omitFloors {
		t.Fatal("private fixture did not establish the requested projection")
	}
	beforeUsage := graph.CausalMetadataStats()
	keys := []EdgeKey[string]{EdgeKey[string](key), {Tail: key.Tail, Head: "missing"}, EdgeKey[string](key)}
	checkOmittedFloors := func() {
		t.Helper()
		if omitFloors && (graph.edgeCausalBarriers != nil || graph.edgeTombstoneDeadlines.entries != nil ||
			graph.edgeTombstoneDeadlines.positions != nil) {
			t.Fatal("stage materialized settled Edge floors")
		}
	}
	want := DeleteOutcomes{{Accepted: true, Existed: true}, {Accepted: true}, {Accepted: true}}
	prepare := func() *EdgeDeleteTransaction[string, string] {
		t.Helper()
		tx, err := graph.PrepareStoredEdgeDelete(ctx, keys, stamp(1), time.Time{}, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		if got := tx.Result(); !reflect.DeepEqual(got, want) || len(tx.stage.stored.terminalUnprojected) != 1 ||
			tx.stage.stored.terminalUnprojected[0] != key || tx.stage.stored.edits[keys[0]].causal.before.header != header {
			t.Fatalf("original accepted slots = %+v, want %+v", got, want)
		}
		return tx
	}

	const intentFamily byte = 0xee
	intent := []byte("floor-free Delete (a,shared), (a,missing), (a,shared); existed=100")
	write := func(tx *EdgeDeleteTransaction[string, string], refuse error) error {
		t.Helper()
		tx.Apply()
		if graph.edgeCountLocked() != 1 {
			t.Fatal("accepted unprojected removal did not debit its logical header")
		}
		expected := graph.AppliedTombstoneWitnesses()
		selected, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := tx.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Edges: keys, SkipImplicitVertices: true}); err != nil {
				return err
			}
			w.Put(append(graphstore.ServicePrefix(gen), intentFamily), intent)
			return refuse
		}, nil, expected)
		if err != nil {
			return err
		}
		tx.StorageEdgesPublished()
		if err := graph.StorageEdgeTombstonesPublished(expected.Edge, selected.Edge); err != nil {
			return err
		}
		tx.Commit()
		return nil
	}
	revision := db.CommittedRevision()
	rejected := errors.New("refuse the original graph and WAL write")
	tx := prepare()
	if err := write(tx, rejected); !errors.Is(err, rejected) {
		t.Fatalf("definite refusal = %v", err)
	}
	tx.Abort()
	checkTestEdgeOccupancy(t, graph, 2, 3)
	checkOmittedFloors()
	if db.CommittedRevision() != revision || graph.CausalMetadataStats() != beforeUsage ||
		graph.edges.bucket(key.Tail, key.Head) != nil {
		t.Fatal("refused write changed the old applied or selected cut")
	}
	if _, _, present, cold := graph.vertices.PeekResident(key.Tail); !present || !cold {
		t.Fatal("refused staged Delete retired its endpoint")
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if _, err := view.Rows().ServiceRecord(intentFamily); !errors.Is(err, tarp.ErrNotFound) {
			t.Fatalf("refused intent reached the selected WAL cut: %v", err)
		}
		floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key)
		if err != nil || floors.Barrier != d3.HLC || floors.Tombstone != d4 {
			t.Fatalf("refused write changed the original floors: %+v/%v", floors, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := write(prepare(), nil); err != nil {
		t.Fatal(err)
	}
	checkOmittedFloors()
	checkTestEdgeOccupancy(t, graph, 1, 1)
	if _, _, present, _ := graph.vertices.PeekResident(key.Tail); present {
		t.Fatal("committed terminal writer kept an isolated descriptor")
	}
	if _, _, present, cold := graph.vertices.PeekResident(key.Head); !present || !cold {
		t.Fatal("committed terminal writer released a shared descriptor")
	}
	if value, found := graph.GetVertex(key.Tail); !found || value != key.Tail || graph.VertexCount() != 3 {
		t.Fatalf("descriptor retirement changed logical Vertex custody: %q/%t", value, found)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if got, err := view.Rows().ServiceRecord(intentFamily); err != nil || !bytes.Equal(got, intent) {
			t.Fatalf("repair did not publish the original intent bytes: %q/%v", got, err)
		}
		if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key); err != nil {
			return err
		}
		floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key)
		if err != nil || floors.Barrier != (hlc.Timestamp{}) || floors.Tombstone != d4 {
			t.Fatalf("floor-free repair cleared the wrong floor: %+v/%v", floors, err)
		}
		if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, survivor); err != nil || !found {
			t.Fatalf("repair widened to the neighboring Edge: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, found, err := rows.GetEdge(old.Snapshot, old.Generation, key); err != nil || !found || got != header {
		t.Fatalf("old pin lost the original header: %+v/%t/%v", got, found, err)
	}
	if got, found, err := rows.GetSource(old.Snapshot, old.Generation, key, newerID); err != nil || !found || !got.Equal(newer) {
		t.Fatalf("old pin lost the newer Source: %+v/%t/%v", got, found, err)
	}
	if got, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), key); err != nil || got.Barrier != d3.HLC || got.Tombstone != d4 {
		t.Fatalf("old pin lost its original floors: %+v/%v", got, err)
	}
}

func TestCausalStoredDeleteRetainsPhysicalPostimageWithoutProjectingHeader(t *testing.T) {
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
	start := time.Unix(3400, 0).UTC()
	now := start
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	kept := EdgeKey[string]{Tail: "a", Head: "b"}
	terminal := EdgeKey[string]{Tail: "c", Head: "d"}
	stale := EdgeKey[string]{Tail: "e", Head: "f"}
	missing := EdgeKey[string]{Tail: "a", Head: "missing"}
	pending := EdgeKey[string]{Tail: "p", Head: "q"}
	physical := func(key EdgeKey[string]) graphstore.EdgeKey[string] { return graphstore.EdgeKey[string](key) }
	header := graphstore.Edge{HLC: stamp(4), LastOrdinal: 11}
	d3 := graphstore.Floor{HLC: stamp(3)}
	d4 := graphstore.Floor{HLC: stamp(2), Expiration: start.Add(time.Hour)}
	id := func(n byte) graphstore.SourceID { return graphstore.SourceID{ContribID: ContribID{n}} }
	sources := []graphstore.SourceEntry{
		{ID: id(1), Source: graphstore.Source{HLC: stamp(6), Weight: 4}},
		{ID: id(2), Source: graphstore.Source{HLC: stamp(10), Weight: 7, Expiration: start.Add(time.Minute)}},
		{ID: id(3), Source: graphstore.Source{HLC: stamp(8), Weight: 6}},
		{ID: id(4), Source: graphstore.Source{HLC: stamp(9), Weight: -6}},
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, endpoint := range []string{"a", "b", "c", "d", "e", "f"} {
			if err := rows.PutVertex(w, gen, endpoint, graphstore.Vertex[string]{Value: endpoint}); err != nil {
				return err
			}
		}
		for _, edge := range []EdgeKey[string]{kept, terminal} {
			if err := putTestResetEdge(rows, w, gen, physical(edge), header, graphstore.Source{HLC: header.HLC, Weight: 1}); err != nil {
				return err
			}
			if err := rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: edge.Tail, Head: edge.Head}, d3); err != nil {
				return err
			}
		}
		for _, source := range sources {
			if err := rows.ReplaceSource(w, gen, physical(kept), source.ID, nil, &source.Source); err != nil {
				return err
			}
		}
		return errors.Join(
			putTestResetEdge(rows, w, gen, physical(stale), graphstore.Edge{HLC: stamp(12)}, graphstore.Source{HLC: stamp(12), Weight: 2}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: kept.Tail, Head: kept.Head}, d4),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: pending.Tail, Head: pending.Head}, d4),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.applicationClock = func() time.Time { return now }
	mode := restoreStorageSparseStartup | restoreStorageOmitFinite | restoreStorageOmitEdgeBarriersStartup | restoreStorageOmitEdgeDeadlinesStartup
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.restoreActiveStorage(ctx, rows, view, mode)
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
	prepareTestUnprojectedEdges(t, graph, old, kept, terminal)
	checkTestEdgeOccupancy(t, graph, 3, 5)
	now = start.Add(time.Minute)
	deadline := now.Add(2 * time.Hour)
	_, owner, err := graph.DeleteEdgesCapturingRemovals(ctx, []EdgeKey[string]{pending}, stamp(20), deadline, true)
	if err != nil || owner.floorOwner == nil {
		t.Fatalf("disjoint D4 owner = %v/%v", owner.floorOwner, err)
	}
	pendingFloor := graph.storage.pendingEdgeFloors[pending]
	if tx, err := graph.PrepareStoredEdgeDelete(ctx, []EdgeKey[string]{pending}, stamp(21), deadline, true); tx != nil ||
		!errors.Is(err, errStoredEdgeAddNeedsOwner) || graph.StorageError() != nil {
		if tx != nil {
			tx.Abort()
		}
		t.Fatalf("staged Delete crossed a pending owner: %v", err)
	}

	keys := []EdgeKey[string]{kept, terminal, stale, kept, missing, terminal, missing}
	want := DeleteOutcomes{
		{Accepted: true, Existed: true}, {Accepted: true, Existed: true}, {},
		{Accepted: true, Existed: true}, {Accepted: true}, {Accepted: true}, {Accepted: true},
	}
	prepare := func() *EdgeDeleteTransaction[string, string] {
		t.Helper()
		tx, err := graph.PrepareStoredEdgeDelete(ctx, keys, stamp(6), deadline, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		if got := tx.Result(); !reflect.DeepEqual(got, want) {
			t.Fatalf("request slots = %+v, want %+v", got, want)
		}
		plan := tx.stage.plans[0]
		edit := tx.stage.stored.edits[kept]
		remaining := edit.removal.Remaining()
		if plan.before != nil || plan.after != nil || !edit.causal.after.present ||
			edit.causal.after.header != (graphstore.Edge{LastOrdinal: header.LastOrdinal}) ||
			remaining.Count != 2 || remaining.Weight != 0 {
			t.Fatalf("zero-sum retained Sources changed physical or resident presence: %+v/%+v", edit.causal, remaining)
		}
		if got := tx.stage.stored.terminalUnprojected; len(got) != 1 || got[0] != physical(terminal) || len(tx.stage.topology) != 2 {
			t.Fatalf("terminal topology included a surviving Edge: %+v/%+v", got, tx.stage.topology)
		}
		return tx
	}

	reject := errors.New("refuse causal Delete after exact staging")
	write := func(tx *EdgeDeleteTransaction[string, string], failure error) error {
		t.Helper()
		tx.Apply()
		if graph.edgeCountLocked() != 2 {
			t.Fatal("only the accepted terminal header should consume an unprojected credit")
		}
		expected := graph.AppliedTombstoneWitnesses()
		selected, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := tx.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Edges: keys, SkipImplicitVertices: true}); err != nil {
				return err
			}
			return failure
		}, nil, expected)
		if err != nil {
			return err
		}
		tx.StorageEdgesPublished()
		if err := graph.StorageEdgeTombstonesPublished(expected.Edge, selected.Edge); err != nil {
			return err
		}
		tx.Commit()
		return nil
	}
	revision := db.CommittedRevision()
	witness := graph.AppliedTombstoneWitnesses()
	usage := graph.CausalMetadataStats()
	tx := prepare()
	if err := write(tx, reject); !errors.Is(err, reject) {
		t.Fatalf("definite refusal = %v", err)
	}
	tx.Abort()
	checkTestEdgeOccupancy(t, graph, 3, 5)
	if db.CommittedRevision() != revision || graph.AppliedTombstoneWitnesses() != witness || graph.CausalMetadataStats() != usage {
		t.Fatal("refusal advanced the selected cut or applied metadata")
	}
	if err := write(prepare(), nil); err != nil {
		t.Fatal(err)
	}
	checkTestEdgeOccupancy(t, graph, 2, 2)
	for _, edge := range []EdgeKey[string]{kept, terminal} {
		if graph.edges.bucket(edge.Tail, edge.Head) != nil {
			t.Fatalf("staged Delete materialized %v", edge)
		}
	}
	if got := graph.storage.pendingEdgeFloors[pending]; !got.matches(pendingFloor.owner, pendingFloor.edgeCausalOverlay) {
		t.Fatal("staged Delete changed the disjoint pending owner")
	}
	if graph.edgeCausalBarriers != nil || graph.edgeTombstoneDeadlines.entries != nil {
		t.Fatal("staged Delete materialized settled floors")
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if got, found, err := rows.GetEdge(view.Snapshot, view.Generation, physical(kept)); err != nil || !found ||
			got != (graphstore.Edge{LastOrdinal: header.LastOrdinal}) {
			t.Fatalf("durable survivor header = %+v/%t/%v", got, found, err)
		}
		if _, found, err := rows.GetSource(view.Snapshot, view.Generation, physical(kept), graphstore.SourceID{}); err != nil || found {
			t.Fatalf("causal Delete retained the reset Source: %t/%v", found, err)
		}
		for i, source := range sources {
			got, found, err := rows.GetSource(view.Snapshot, view.Generation, physical(kept), source.ID)
			if err != nil || found != (i >= 2) || found && !got.Equal(source.Source) {
				t.Fatalf("selected Source %d = %+v/%t/%v", i, got, found, err)
			}
		}
		for _, edge := range []EdgeKey[string]{kept, terminal, missing} {
			floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), physical(edge))
			if err != nil || floors.Barrier != (hlc.Timestamp{}) || floors.Tombstone.HLC != stamp(6) ||
				!floors.Tombstone.Expiration.Equal(deadline) {
				t.Fatalf("postimage floors %v = %+v/%v", edge, floors, err)
			}
		}
		if stats, ready, err := rows.GetTopologyStats(view.Snapshot, view.Generation); err != nil || !ready || stats.Edges != 2 {
			t.Fatalf("selected topology dropped surviving membership: %+v/%t/%v", stats, ready, err)
		}
		return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, physical(terminal))
	}); err != nil {
		t.Fatal(err)
	}
	if got, found, err := rows.GetEdge(old.Snapshot, old.Generation, physical(kept)); err != nil || !found || got != header {
		t.Fatalf("old pin header = %+v/%t/%v", got, found, err)
	}
	for _, source := range sources {
		if got, found, err := rows.GetSource(old.Snapshot, old.Generation, physical(kept), source.ID); err != nil || !found || !got.Equal(source.Source) {
			t.Fatalf("old pin lost Source %+v: %+v/%t/%v", source.ID, got, found, err)
		}
	}

	scope := StorageKeys[string]{Edges: []EdgeKey[string]{pending}, EdgeRemovals: owner, SkipImplicitVertices: true}
	expected := graph.AppliedTombstoneWitnesses()
	selected, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return graph.StoreRows(ctx, rows, snap, w, gen, scope)
	}, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.StorageEdgeWritePublished(expected.Edge, selected.Edge, scope); err != nil {
		t.Fatal(err)
	}
	if graph.storage.hasPendingEdgeFloor(pending) {
		t.Fatal("original pending repair did not release its owner")
	}
}

func TestStoredEdgeDeleteStreamsSurvivorsAndReleasesRejectedEdit(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	now := time.Unix(100, 0)
	pair := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	barrier := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: pair.Tail, Head: pair.Head}
	tombstone := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: pair.Tail, Head: pair.Head}
	const sources = 1024
	deadline := now.Add(time.Second)
	oldD4 := graphstore.Floor{HLC: stamp(1), Expiration: deadline.Add(time.Minute)}
	err = db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := errors.Join(rows.PutFloor(w, g, barrier, graphstore.Floor{HLC: stamp(1)}), rows.PutFloor(w, g, tombstone, oldD4)); err != nil {
			return err
		}
		if err := putTestResetEdge(rows, w, g, pair, graphstore.Edge{HLC: stamp(1), LastOrdinal: 1}, graphstore.Source{Weight: 12, HLC: stamp(1)}); err != nil {
			return err
		}
		if err := rows.ReplaceSource(w, g, pair, graphstore.SourceID{Ordinal: 1}, nil, &graphstore.Source{Weight: 10}); err != nil {
			return err
		}
		for i := range sources {
			var id graphstore.SourceID
			binary.BigEndian.PutUint32(id.ContribID[20:], uint32(i+1))
			source := graphstore.Source{Weight: 1, HLC: stamp(2)} // old or equal
			switch i {
			case 0:
				source.HLC = stamp(3)
				source.Weight = 1 << 50
			case 1:
				source.HLC = stamp(4)
				source.Weight = -(1 << 50)
			case 2:
				source.HLC = stamp(4)
				source.Weight = 7
			case 3:
				source.HLC = stamp(6)
				source.Expiration = deadline
			}
			if err := rows.ReplaceSource(w, g, pair, id, nil, &source); err != nil {
				return err
			}
		}
		return rows.MarkSourceOrder(w, g)
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := c.RestoreStorage(ctx, rows, view); err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string](pair)
	absent := EdgeKey[string]{Tail: "a", Head: "missing"}
	keys := []EdgeKey[string]{key, absent, key, absent}
	now = deadline
	ram, err := c.PrepareEdgeDelete(keys, stamp(2), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := ram.Result()
	wantBits := math.Float32bits(ram.stage.plans[0].after.fold.Weight)
	ram.Abort()
	before := c.edges.bucket(key.Tail, key.Head)
	before.reader = summaryOnlyReader{c.edges.edgeReader(key.Tail, key.Head).load(), t}
	beforeUsage := c.CausalMetadataStats()
	prepare := func() *EdgeDeleteTransaction[string, string] {
		t.Helper()
		tx, err := c.PrepareStoredEdgeDelete(ctx, keys, stamp(2), now.Add(time.Hour), true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		if !reflect.DeepEqual(tx.Result(), want) || len(tx.stage.stored.edits) != 2 ||
			math.Float32bits(tx.stage.stored.edits[key].removal.Remaining().Weight) != wantBits {
			t.Fatalf("stored result %+v, want %+v; edits %+v", tx.Result(), want, tx.stage.stored)
		}
		tx.Apply()
		return tx
	}
	write := func(tx *EdgeDeleteTransaction[string, string], rejection error) error {
		return db.UpdateRows(ctx, func(g uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := tx.StoreRows(ctx, rows, snap, w, g, StorageKeys[string]{Edges: keys}); err != nil {
				return err
			}
			return rejection
		})
	}
	failed := prepare()
	writeBarrier := func(ts hlc.Timestamp) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.PutFloor(w, g, barrier, graphstore.Floor{HLC: ts})
		}); err != nil {
			t.Fatal(err)
		}
	}
	writeBarrier(stamp(3))
	if err := write(failed, nil); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("staged Delete replaced a different causal cut: %v", err)
	}
	writeBarrier(stamp(1))
	rejected := errors.New("definite rejection")
	if err := write(failed, rejected); !errors.Is(err, rejected) {
		t.Fatal(err)
	}
	failed.Abort()
	if failed.stage.stored != nil || c.edges.bucket(key.Tail, key.Head) != before {
		t.Fatal("aborted source edit remained installed")
	}
	if usage := c.CausalMetadataStats(); usage != beforeUsage {
		t.Fatalf("rejected Delete changed causal usage: %+v, want %+v", usage, beforeUsage)
	}
	committed := prepare()
	if err := write(committed, nil); err != nil {
		t.Fatal(err)
	}
	c.StoragePublished(StorageKeys[string]{Edges: keys})
	committed.Commit()
	if committed.stage.stored != nil {
		t.Fatal("published edit retained operation workspace")
	}
	if _, found, err := rows.GetSource(view.Snapshot, view.Generation, pair, graphstore.SourceID{}); err != nil || !found {
		t.Fatalf("pinned reset source found=%v, err=%v", found, err)
	}
	if old, found, err := rows.GetFloor(view.Snapshot, view.Generation, tombstone); err != nil || !found ||
		old.HLC != oldD4.HLC || !old.Expiration.Equal(oldD4.Expiration) {
		t.Fatalf("pinned D4 = %+v/%t/%v", old, found, err)
	}
	if err := db.WithCommittedSnapshot(func(g uint64, snap *tarp.Snapshot) error {
		header, present, err := rows.GetEdge(snap, g, pair)
		if err != nil {
			return err
		}
		if !present || header != (graphstore.Edge{LastOrdinal: 1}) {
			t.Fatalf("retained header %+v, present=%v", header, present)
		}
		if floor, found, err := rows.GetFloor(snap, g, barrier); err != nil || found {
			t.Fatalf("covered D3 survived the accepted Delete: %+v/%t/%v", floor, found, err)
		}
		floor, found, err := rows.GetFloor(snap, g, tombstone)
		if err != nil || !found || floor.HLC != stamp(2) || !floor.Expiration.Equal(now.Add(time.Hour)) {
			t.Fatalf("committed D4 = %+v/%t/%v", floor, found, err)
		}
		summary, err := rows.SummarizeEdgeSources(ctx, snap, g, pair, header, now, nil)
		if err == nil && (summary.Count != 3 || summary.Retained.Count != 3 || summary.Weight != 7 || math.Float32bits(summary.Weight) != wantBits) {
			t.Fatalf("retained source fold %+v", summary)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCertifiedEdgeDeleteRollbackUsesSelectedFloorPreimage(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		fallback, omitD3, omitD4 bool
	}{
		{name: "stored"},
		{name: "fallback", fallback: true},
		{name: "stored without deadline heap", omitD4: true},
		{name: "stored without D3 map", omitD3: true},
		{name: "fallback without D3 map", fallback: true, omitD3: true},
		{name: "stored without D3 or D4 projection", omitD3: true, omitD4: true},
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
			stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
			key := EdgeKey[string]{Tail: "tail", Head: "head"}
			barrierKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
			old := graphstore.Floor{HLC: stamp(1), Expiration: now.Add(time.Hour)}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(
					putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp(2)}, graphstore.Source{HLC: stamp(2), Weight: 3}),
					rows.PutFloor(w, gen, barrierKey, graphstore.Floor{HLC: stamp(1)}),
					rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}, old),
					rows.MarkSourceOrder(w, gen),
				)
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			c := NewGraphCacheWithStaging[string, string](time.Hour)
			c.applicationClock = func() time.Time { return now }
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				if tc.omitD3 || tc.omitD4 {
					mode := restoreStorageStartup
					if tc.omitD3 {
						mode |= restoreStorageOmitEdgeBarriersStartup
					}
					if tc.omitD4 {
						mode |= restoreStorageOmitEdgeDeadlinesStartup
					}
					return c.restoreActiveStorage(ctx, rows, view, mode)
				}
				return c.RestoreStorage(ctx, rows, view)
			}); err != nil {
				t.Fatal(err)
			}
			if tc.omitD3 || tc.omitD4 {
				if err := c.CompleteStorageRecovery(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			oldView, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = oldView.Close() })
			other := EdgeKey[string]{Tail: "another", Head: "pending"}
			var unrelated pendingEdgeFloorEdit
			if tc.omitD3 {
				outcomes, _, err := c.PutEdgesCapturingStorageEffects(ctx, []EdgeItem[string]{
					{Tail: other.Tail, Head: other.Head, CausalBarrier: true},
				}, stamp(5), nil, true)
				unrelated = c.storage.pendingEdgeFloors[other]
				if err != nil || len(outcomes) != 1 || outcomes[0] != PutOutcomeExpired || unrelated.owner == nil {
					t.Fatalf("prepare an independent graph-first owner: %v/%v", outcomes, err)
				}
			}
			before := c.edges.bucket(key.Tail, key.Head)
			usage := c.CausalMetadataStats()
			originalWitnesses := c.AppliedTombstoneWitnesses()
			// Old resident bytes are neither admission proof nor undo data.
			if !tc.omitD3 {
				c.edgeCausalBarriers[key] = stamp(9)
			}
			if !tc.omitD4 {
				c.edgeTombstoneDeadlines.upsert(key, now.Add(7*time.Hour), stamp(9))
			}
			keys := []EdgeKey[string]{key}
			deadline := now.Add(2 * time.Hour)
			prepare := func() (*EdgeDeleteTransaction[string, string], error) {
				if tc.fallback {
					return c.PrepareReplicatedEdgeDelete(keys, stamp(3), deadline)
				}
				return c.PrepareStoredEdgeDelete(ctx, keys, stamp(3), deadline, false)
			}
			tx, err := prepare()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Abort()
			if !tx.stage.certifiedFloors || tx.stage.undo.barriers != nil || tx.stage.undo.deadlines.keys != nil {
				t.Fatal("certified rollback captured resident floor proof")
			}
			if got := tx.stage.plans[0].causalBefore.barrier; got != stamp(1) {
				t.Fatalf("staged Delete did not capture its exact D3: %v", got)
			}
			tx.Apply()
			if tc.omitD3 && (c.edgeCausalBarriers != nil || tx.stage.plans[0].barrierEdited || len(c.storage.pendingEdgeFloors) != 1) {
				t.Fatal("staged Delete allocated a D3 projection or borrowed graph-first ownership")
			}
			if tc.omitD4 && c.edgeTombstoneDeadlines.Len() != 0 {
				t.Fatal("typed Delete allocated a pending D4 heap entry")
			}
			refused := errors.New("definite WAL refusal")
			err = db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				if err := tx.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Edges: keys, SkipImplicitVertices: true}); err != nil {
					return err
				}
				return refused
			})
			if !errors.Is(err, refused) {
				t.Fatalf("staged Delete = %v", err)
			}
			tx.Abort()
			d4, present := c.edgeTombstoneLocked(key)
			if c.edges.bucket(key.Tail, key.Head) != before || present == tc.omitD4 || present && !d4.matchesFloor(old) ||
				c.CausalMetadataStats() != usage || c.AppliedTombstoneWitnesses() != originalWitnesses {
				t.Fatalf("rollback did not restore the selected D3/D4: %+v/%t", d4, present)
			}
			if tc.omitD3 {
				c.mu.Lock()
				got, err := c.appliedEdgeBarrierFromCutLocked(ctx, oldView, key)
				c.mu.Unlock()
				if got != stamp(1) || err != nil || c.edgeCausalBarriers != nil {
					t.Fatalf("rollback did not recover the original D3 through its pin: %v/%v", got, err)
				}
			} else if c.edgeCausalBarriers[key] != stamp(1) {
				t.Fatalf("rollback did not repair the compatibility D3: %v", c.edgeCausalBarriers[key])
			}
			if !tc.omitD3 && !tc.omitD4 {
				return
			}
			scope := StorageKeys[string]{Edges: keys, SkipImplicitVertices: true}
			if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				return c.StoreRows(ctx, rows, snap, w, gen, scope)
			}); !errors.Is(err, errStoredEdgeAddNeedsOwner) {
				t.Fatalf("unowned writer could infer omitted Edge floors: %v", err)
			}
			selected, err := prepare()
			if err != nil {
				t.Fatal(err)
			}
			defer selected.Abort()
			selected.Apply()
			prior := c.AppliedTombstoneWitnesses()
			published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				return selected.StoreRows(ctx, rows, snap, w, gen, scope)
			}, nil, prior)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.StorageEdgeTombstonesPublished(prior.Edge, published.Edge); err != nil {
				t.Fatal(err)
			}
			selected.Commit()
			if tc.omitD4 && (c.edgeTombstoneDeadlines.Len() != 0 || c.edgeTombstoneDeadlines.peak != 0) ||
				!c.CausalMetadataStats().OldestEdgeRetentionDeadline.Equal(deadline) {
				t.Fatal("committed D4 changed its required projection or deadline")
			}
			if tc.omitD3 {
				if c.edgeCausalBarriers != nil {
					t.Fatal("the retried Delete materialized settled D3")
				}
				if !c.storage.pendingEdgeFloors[other].matches(unrelated.owner, unrelated.edgeCausalOverlay) {
					t.Fatal("staged Delete released an unrelated graph-first D3 owner")
				}
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					c.mu.Lock()
					defer c.mu.Unlock()
					got, err := c.appliedEdgeBarrierFromCutLocked(ctx, view, key)
					if got != (hlc.Timestamp{}) || err != nil {
						t.Fatalf("acknowledged Delete kept the old D3: %v/%v", got, err)
					}
					if got, err := c.appliedEdgeBarrierFromCutLocked(ctx, view, other); got != stamp(5) || err != nil {
						t.Fatalf("retried Delete changed the disjoint owner: %v/%v", got, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if floor, found, err := rows.GetFloor(oldView.Snapshot, oldView.Generation, barrierKey); err != nil || !found || floor.HLC != stamp(1) {
				t.Fatalf("staged retry changed the old pin: %+v/%t/%v", floor, found, err)
			}
		})
	}
}

func TestStoredEdgeDeleteRetiresOnlyCommittedTerminalEndpoints(t *testing.T) {
	for _, name := range []string{"permanent", "finite"} {
		t.Run(name, func(t *testing.T) {
			finite := name == "finite"
			t.Run("publish", func(t *testing.T) { testStoredTerminalEndpointRetirement(t, finite, false) })
			t.Run("interrupt before ring", func(t *testing.T) { testStoredTerminalEndpointRetirement(t, finite, true) })
		})
	}
}

func testStoredTerminalEndpointRetirement(t *testing.T, finite, interrupt bool) {
	t.Helper()
	ctx := t.Context()
	node := hlc.NodeID{1}
	now := time.Unix(100, 0)
	stamp := func(tick int64) hlc.Timestamp { return hlc.Timestamp{WallNs: tick, NodeID: node} }
	db, err := graphstore.Open(ctx, t.TempDir(), node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	terminal := graphstore.EdgeKey[string]{Tail: "a", Head: "shared"}
	warmTerminal := graphstore.EdgeKey[string]{Tail: "warm", Head: "cold"}
	survives := graphstore.EdgeKey[string]{Tail: "shared", Head: "survivor"}
	vertices := []string{"a", "shared", "warm", "cold", "survivor", "unused"}
	mode := restoreStorageSparseStartup
	deadlines := map[string]time.Time{}
	if finite {
		mode |= restoreStorageOmitFinite
		terminal.Head = terminal.Tail // Two references to one retiring endpoint.
		for _, key := range vertices {
			deadlines[key] = now.Add(time.Hour)
		}
		deadlines["cold"] = now.Add(time.Minute)
	}
	newer := graphstore.SourceID{ContribID: [24]byte{3}}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range vertices {
			if err := rows.PutVertex(w, g, key, graphstore.Vertex[string]{Value: "original " + key, HLC: stamp(1), Expiration: deadlines[key]}); err != nil {
				return err
			}
		}
		for _, key := range []graphstore.EdgeKey[string]{terminal, warmTerminal, survives} {
			if err := putTestResetEdge(rows, w, g, key, graphstore.Edge{HLC: stamp(1)}, graphstore.Source{Weight: 1, HLC: stamp(1)}); err != nil {
				return err
			}
		}
		return rows.ReplaceSource(w, g, survives, newer, nil, &graphstore.Source{Weight: 4, HLC: stamp(3)})
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return now }
	EnableStorageKeyPrefixIndex(graph)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.restoreActiveStorage(ctx, rows, view, mode)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if finite {
		now = deadlines["cold"] // Elapsed but physically retained until Vertex GC.
	}
	stats := graph.CausalMetadataStats()
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	})
	// The isolated test leaves one applied Vertex value outside the durable
	// Edge owner. The acknowledgement must leave that value warm.
	if err := graph.PutVertexWithExpiration("warm", "new applied value", time.Time{}); err != nil {
		t.Fatal(err)
	}
	keys := []EdgeKey[string]{
		EdgeKey[string](terminal), EdgeKey[string](warmTerminal), EdgeKey[string](survives),
		{Tail: "unused", Head: "missing"}, EdgeKey[string](terminal), EdgeKey[string](survives),
	}
	scope := StorageKeys[string]{Edges: keys, SkipImplicitVertices: true}
	prepare := func() *EdgeDeleteTransaction[string, string] {
		t.Helper()
		tx, err := graph.PrepareStoredEdgeDelete(ctx, keys, stamp(2), now.Add(time.Hour), true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		want := DeleteOutcomes{
			{Accepted: true, Existed: true}, {Accepted: true, Existed: true}, {Accepted: true, Existed: true},
			{Accepted: true}, {Accepted: true}, {Accepted: true, Existed: true},
		}
		if got := tx.Result(); !reflect.DeepEqual(got, want) {
			t.Fatalf("Delete outcomes = %v, want %v", got, want)
		}
		wantRemoved := graphstore.TopologyDegree{Out: 1}
		if finite {
			wantRemoved.In = 1
		}
		degree := tx.stage.topology[terminal.Tail]
		if degree.before != wantRemoved || degree.removed != wantRemoved || tx.stage.undo.tailsBefore != nil {
			t.Fatalf("terminal endpoint degree = %+v, want one removal of %+v", degree, wantRemoved)
		}
		tx.Apply()
		if graph.vertices.Count() != 5 || graph.vertexCountLocked() != len(vertices) {
			t.Fatal("tentative Delete demoted or recounted an endpoint before durable selection")
		}
		return tx
	}
	write := func(tx *EdgeDeleteTransaction[string, string], reject error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := tx.StoreRows(ctx, rows, snap, w, gen, scope); err != nil {
				return err
			}
			return reject
		})
	}
	rejected := errors.New("definite Edge Delete refusal")
	tx := prepare()
	if err := write(tx, rejected); !errors.Is(err, rejected) {
		t.Fatalf("staged Edge Delete refusal = %v", err)
	}
	tx.Abort()
	if graph.EdgeCount() != 3 || graph.vertices.Count() != 5 || graph.VertexCount() != len(vertices) {
		t.Fatal("aborted Delete changed the applied topology or resident endpoints")
	}
	tx = prepare()
	if err := write(tx, nil); err != nil {
		t.Fatal(err)
	}
	tx.StorageEdgesPublished()
	graph.StoragePublished(scope)
	if got := len(tx.stage.undo.retiredEndpoints); got != 2 {
		t.Errorf("recorded %d retiring endpoint slots, want 2 distinct endpoints", got)
	}
	for _, key := range []string{"a", "cold", "unused"} {
		if _, _, present, _ := graph.vertices.PeekResident(key); present {
			t.Errorf("isolated endpoint %q remained resident", key)
		}
	}
	for _, key := range []string{"shared", "survivor"} {
		if _, _, present, cold := graph.vertices.PeekResident(key); !present || !cold {
			t.Errorf("endpoint %q of retained Source became nonresident", key)
		}
	}
	if got, _, present, cold := graph.vertices.PeekResident("warm"); !present || cold || got != "new applied value" {
		t.Errorf("Edge Delete changed uncommitted Vertex: %q/%t/%t", got, present, cold)
	}
	if interrupt {
		// The outer log fences serving after a committed WAL whose ring
		// publication is interrupted. Its caller still unwinds this stage.
		tx.Abort()
		if graph.EdgeCount() != 3 || graph.vertices.Count() != 5 || graph.VertexCount() != len(vertices) {
			t.Fatal("interrupted publication did not undo the applied topology and slots")
		}
		for _, key := range []string{"a", "cold"} {
			if _, expiry, present, cold := graph.vertices.PeekResident(key); !present || !cold || !expiry.Equal(deadlines[key]) {
				t.Errorf("interrupted publication did not restore cold descriptor %q at %v", key, deadlines[key])
			}
		}
	} else {
		tx.Commit()
		if graph.VertexCount() != len(vertices) || graph.EdgeCount() != 1 {
			t.Fatalf("Vertex/Edge counts after Delete = %d/%d", graph.VertexCount(), graph.EdgeCount())
		}
		graph.mu.RLock()
		err := graph.visitStoredVerticesLocked(ctx, []string{"a", "cold", "unused"}, now, func(key, value string, found bool) {
			live := !finite || key != "cold"
			if found != live || found && value != "original "+key {
				t.Errorf("isolated Vertex %q at the Delete sample = %q/%t", key, value, found)
			}
		})
		graph.mu.RUnlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := graph.CausalMetadataStats(); got.VertexEntries != stats.VertexEntries || got.VertexEstimatedBytes != stats.VertexEstimatedBytes {
		t.Fatalf("Edge selection changed Vertex causal accounting: before=%+v after=%+v", stats, got)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		for _, key := range vertices {
			before, found, err := rows.GetVertexBytes(old.Snapshot, old.Generation, key)
			if err != nil || !found {
				t.Fatalf("old Vertex %q = %t/%v", key, found, err)
			}
			after, found, err := rows.GetVertexBytes(view.Snapshot, view.Generation, key)
			if err != nil || !found || !reflect.DeepEqual(before, after) {
				t.Errorf("Edge Delete changed primary for %q: %+v/%t/%v", key, after, found, err)
			}
		}
		for _, key := range []graphstore.EdgeKey[string]{terminal, warmTerminal} {
			if _, found, err := rows.GetEdge(old.Snapshot, old.Generation, key); err != nil || !found {
				t.Errorf("old pin lost %v: %t/%v", key, found, err)
			}
			if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, key); err != nil || found {
				t.Errorf("new cut retained terminal bucket %v: %t/%v", key, found, err)
			}
		}
		if got, found, err := rows.GetSource(view.Snapshot, view.Generation, survives, newer); err != nil || !found || got.HLC != stamp(3) || got.Weight != 4 {
			t.Errorf("newer Source did not survive: %+v/%t/%v", got, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if finite && !interrupt {
		item := EdgeItem[string]{Tail: terminal.Tail, Head: terminal.Head, Weight: 2,
			ContribID: ContribID{4}, NoEndpointCreation: true, Expiration: now.Add(time.Hour)}
		add, err := graph.TryStoredEdgeAppend(ctx, []EdgeItem[string]{item}, stamp(4), &WriteAdmission{RequireLiveEndpoints: true})
		if err != nil || add == nil {
			t.Fatalf("new protected Edge over retired endpoint = %v/%v", add, err)
		}
		defer add.Abort()
		if _, expiry, present, cold := graph.vertices.PeekResident(terminal.Tail); !present || !cold || !expiry.Equal(deadlines[terminal.Tail]) {
			t.Fatalf("new first Edge changed the retired endpoint deadline: %v/%t/%t", expiry, present, cold)
		}
		add.Abort()
		if _, _, present, _ := graph.vertices.PeekResident(terminal.Tail); present || graph.VertexCount() != len(vertices) {
			t.Fatal("aborted first Edge retained or recounted its endpoint descriptor")
		}
	}
}

func TestStoredEdgeDeleteChecksTouchedDegreeBeforePublishing(t *testing.T) {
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
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	peer := EdgeKey[string]{Tail: "tail", Head: "other"}
	write := func(edge EdgeKey[string]) error {
		return db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return errors.Join(putTestResetEdge(rows, w, gen, edge, graphstore.Edge{}, graphstore.Source{Weight: 3}),
				rows.MarkSourceOrder(w, gen))
		})
	}
	if err := write(key); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	now := time.Unix(100, 0)
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	old := graph.edges.bucket(key.Tail, key.Head)
	tx, err := graph.PrepareStoredEdgeDelete(ctx, []EdgeKey[string]{key}, hlc.Timestamp{WallNs: 2}, now.Add(time.Hour), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tx.Abort)
	tx.Apply()
	if err := write(peer); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return tx.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Edges: []EdgeKey[string]{key}, SkipImplicitVertices: true})
	}); !errors.Is(err, graphstore.ErrInvalidRow) || !strings.Contains(err.Error(), "Edge Delete topology preimage changed before publication") {
		t.Fatalf("publication did not reject the changed adjacent degree: %v", err)
	}
	tx.Abort()
	if graph.edges.bucket(key.Tail, key.Head) != old || graph.EdgeCount() != 1 {
		t.Fatal("refused publication did not restore the exact prior bucket and count")
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		for _, edge := range []EdgeKey[string]{key, peer} {
			if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, edge); err != nil || !found {
				t.Fatalf("selected Edge %v = %t/%v", edge, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStoredEdgeDeleteDefersFullSourceRetirement(t *testing.T) {
	t.Run("whole scopes", func(t *testing.T) {
		checkStoredEdgeDeleteRetirement(t, 0)
	})
	t.Run("one scope retains a live Source", func(t *testing.T) {
		checkStoredEdgeDeleteRetirement(t, 1)
	})
	t.Run("spilled survivors share an already occupied retirement ledger", func(t *testing.T) {
		checkStoredEdgeDeleteRetirement(t, 130)
	})
}

func checkStoredEdgeDeleteRetirement(t *testing.T, survivors int) {
	t.Helper()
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
	now := time.Unix(5300, 0).UTC()
	keys := []EdgeKey[string]{
		{Tail: "a", Head: "b"},
		{Tail: "a", Head: "c"},
		{Tail: "a", Head: "d"},
	}
	source := graphstore.Source{HLC: hlc.Timestamp{WallNs: 2}, Weight: 1}
	lastID := graphstore.SourceID{Ordinal: 130}
	survivor := graphstore.Source{HLC: hlc.Timestamp{WallNs: 7}, Weight: 0}
	survivorID := graphstore.SourceID{ContribID: ContribID{1}}
	partialKey := keys[len(keys)-1]
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, end := range []string{"a", "b", "c", "d"} {
			if err := rows.PutVertex(w, gen, end, graphstore.Vertex[string]{Value: end}); err != nil {
				return err
			}
		}
		for _, key := range keys {
			edge := graphstore.Edge{HLC: source.HLC, LastOrdinal: lastID.Ordinal}
			if err := rows.StageEdgeSources(ctx, w, graphstore.EdgeKey[string](key), nil, &edge, func(edit *graphstore.EdgeSourceEdits) error {
				for ordinal := uint64(1); ordinal <= lastID.Ordinal; ordinal++ {
					if err := edit.Replace(graphstore.SourceID{Ordinal: ordinal}, nil, &source); err != nil {
						return err
					}
				}
				if key == partialKey {
					for i := 1; i <= survivors; i++ {
						if err := edit.Replace(graphstore.SourceID{ContribID: ContribID{byte(i)}}, nil, &survivor); err != nil {
							return err
						}
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return rows.MarkSourceOrder(w, gen)
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(db.EnsureTombstoneDeadlines(ctx), rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
		t.Fatal(err)
	}
	graph := recoverTestReceiptTopology(t, db, rows, func() time.Time { return now })
	volume := scratch.NewVolumeBudget(1 << 20)
	if err := db.SetVolumeBudget(volume); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	deadline := now.Add(time.Hour)
	first, next := hlc.Timestamp{WallNs: 3}, hlc.Timestamp{WallNs: 4}
	remove := func(batch []EdgeKey[string], stamp hlc.Timestamp, abort bool) {
		t.Helper()
		tx, err := graph.PrepareStoredEdgeDelete(ctx, batch, stamp, deadline, false)
		if err != nil {
			t.Fatal(err)
		}
		if tx == nil || len(tx.Result()) != len(batch) {
			t.Fatalf("staged Delete = %+v", tx)
		}
		defer tx.Abort()
		for index, outcome := range tx.Result() {
			if !outcome.Accepted || !outcome.Existed {
				t.Fatalf("staged Delete slot %d = %+v", index, outcome)
			}
		}
		spilled := survivors > 128 && slices.Contains(batch, partialKey)
		if tx.stage.stored.retirementBudget.HasSpilled() != spilled ||
			(volume.Observe().AccountedBytes != 0) != spilled {
			t.Fatalf("staged Delete spill = %t, volume = %+v", spilled, volume.Observe())
		}
		tx.Apply()
		if abort {
			return
		}
		expected := graph.AppliedTombstoneWitnesses()
		selected, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return tx.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Edges: batch, SkipImplicitVertices: true})
		}, nil, expected)
		if err != nil {
			t.Fatal(err)
		}
		tx.StorageEdgesPublished()
		if err := graph.StorageEdgeTombstonesPublished(expected.Edge, selected.Edge); err != nil {
			t.Fatal(err)
		}
		tx.Commit()
	}

	remove(keys[:1], first, false)
	if obs := db.StorageObservation(); obs.GraphSourceRetirementPendingPairs != lastID.Ordinal {
		t.Fatalf("first Delete did not occupy the retirement ledger: %+v", obs)
	}
	if survivors > 128 {
		revision := db.CommittedRevision()
		remove(keys[1:], next, true)
		if db.CommittedRevision() != revision || volume.Observe().AccountedBytes != 0 ||
			db.StorageObservation().GraphSourceRetirementPendingPairs != lastID.Ordinal {
			t.Fatalf("aborted Delete changed the cut or leaked scratch: %+v", db.StorageObservation())
		}
	}
	remove(keys[1:], next, false)
	if volume.Observe().AccountedBytes != 0 {
		t.Fatalf("settled Delete retained scratch: %+v", volume.Observe())
	}
	checkAbsent := func() {
		t.Helper()
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			for index, key := range keys {
				physical := graphstore.EdgeKey[string](key)
				if survivors > 0 && key == partialKey {
					got, found, err := rows.GetSelectedSource(ctx, view, physical, survivorID)
					if err != nil || !found || !got.Equal(survivor) {
						t.Fatalf("selected partial scope = %v/%t/%v", got, found, err)
					}
					if _, found, err := rows.GetSelectedSource(ctx, view, physical, lastID); err != nil || found {
						t.Fatalf("partial scope still selects a masked Source: %t/%v", found, err)
					}
				} else if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, physical); err != nil {
					return err
				}
				tombstone := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}
				stamp := next
				if index == 0 {
					stamp = first
				}
				if floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, tombstone); err != nil || !found ||
					floor.HLC != stamp || !floor.Expiration.Equal(deadline) {
					t.Fatalf("terminal D4 for %+v = %+v/%t/%v", key, floor, found, err)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkAbsent()
	wantPairs := uint64(len(keys))*lastID.Ordinal + uint64(survivors)
	if obs := db.StorageObservation(); obs.GraphSourceRetirementPendingPairs != wantPairs ||
		obs.GraphSourceRetirementPendingEncodedBytes == 0 {
		t.Fatalf("the occupied ledger did not receive both newly retired scopes: %+v", obs)
	}
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	checkAbsent()
	if obs := db.StorageObservation(); obs.GraphSourceRetirementPendingPairs != 0 || obs.GraphSourceRetirementPendingEncodedBytes != 0 {
		t.Fatalf("terminal debt remained after reclamation: %+v", obs)
	}
	for _, key := range keys {
		if got, found, err := rows.GetSelectedSource(ctx, old, graphstore.EdgeKey[string](key), lastID); err != nil || !found || !got.Equal(source) {
			t.Fatalf("prior pin after reclamation for %+v = %+v/%t/%v", key, got, found, err)
		}
	}
}

func TestStoredEdgeDeleteRetriesAfterPriorGenerationSourceRetirement(t *testing.T) {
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
	now := time.Unix(6100, 0).UTC()
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	physical := graphstore.EdgeKey[string](key)
	source := graphstore.Source{HLC: hlc.Timestamp{WallNs: 2}, Weight: 1}
	const sources = 130
	seed := func(gen uint64, w graphstore.Writer) error {
		for _, end := range []string{key.Tail, key.Head} {
			if err := rows.PutVertex(w, gen, end, graphstore.Vertex[string]{Value: end}); err != nil {
				return err
			}
		}
		if err := rows.PutEdge(w, gen, physical, graphstore.Edge{HLC: source.HLC, LastOrdinal: sources}); err != nil {
			return err
		}
		for ordinal := uint64(1); ordinal <= sources; ordinal++ {
			if err := rows.ReplaceSource(w, gen, physical, graphstore.SourceID{Ordinal: ordinal}, nil, &source); err != nil {
				return err
			}
		}
		return rows.MarkSourceOrder(w, gen)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return seed(gen, w)
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(db.EnsureTombstoneDeadlines(ctx), rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
		t.Fatal(err)
	}
	graph := recoverTestReceiptTopology(t, db, rows, func() time.Time { return now })
	keys := []EdgeKey[string]{key}
	stamp, deadline := hlc.Timestamp{WallNs: 3}, now.Add(time.Hour)
	deleteEdge := func() {
		t.Helper()
		tx, err := graph.PrepareStoredEdgeDelete(ctx, keys, stamp, deadline, false)
		if err != nil {
			t.Fatal(err)
		}
		if tx == nil || !reflect.DeepEqual(tx.Result(), DeleteOutcomes{{Accepted: true, Existed: true}}) {
			t.Fatalf("staged Delete = %+v", tx)
		}
		defer tx.Abort()
		tx.Apply()
		expected := graph.AppliedTombstoneWitnesses()
		selected, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return tx.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Edges: keys, SkipImplicitVertices: true})
		}, nil, expected)
		if err != nil {
			t.Fatal(err)
		}
		tx.StorageEdgesPublished()
		if err := graph.StorageEdgeTombstonesPublished(expected.Edge, selected.Edge); err != nil {
			t.Fatal(err)
		}
		tx.Commit()
	}
	deleteEdge()
	target, err := db.BeginGenerationContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.ApplyContext(ctx, seed); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
		t.Fatal(err)
	}
	graph = recoverTestReceiptTopology(t, db, rows, func() time.Time { return now })
	before := db.CommittedRevision()
	if tx, err := graph.PrepareStoredEdgeDelete(ctx, keys, stamp, deadline, false); tx != nil ||
		!errors.Is(err, graphstore.ErrSourceRetirementPending) {
		if tx != nil {
			tx.Abort()
		}
		t.Fatalf("Delete while older generation owns the ledger = %v, %v", tx, err)
	}
	if graph.StorageError() != nil || db.CommittedRevision() != before {
		t.Fatal("definite admission wait changed the selected cut or fenced storage")
	}
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	deleteEdge()
	if obs := db.StorageObservation(); obs.GraphSourceRetirementPendingPairs != sources {
		t.Fatalf("same Delete after old generation reclaimed failed to own its Sources: %+v", obs)
	}
}
