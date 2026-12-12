package graphcache

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredAddUsesCertifiedUnprojectedExistingEdge(t *testing.T) {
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
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	now := time.Unix(100, 0).UTC()
	vertex := graphstore.Vertex[string]{Value: "original", Expiration: now.Add(time.Hour)}
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	physical := graphstore.EdgeKey[string](key)
	header := graphstore.Edge{HLC: stamp(1), LastOrdinal: 17}
	const large = 1 << 24
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, key.Tail, vertex), rows.PutVertex(w, gen, key.Head, vertex),
			putTestResetEdge(rows, w, gen, physical, header, graphstore.Source{HLC: header.HLC, Weight: large}),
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
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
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
	prepareTestUnprojectedEdges(t, graph, old, key)
	scope := StorageKeys[string]{Edges: []EdgeKey[string]{key}}
	item := func(id byte, weight float32) EdgeItem[string] {
		return EdgeItem[string]{Tail: key.Tail, Head: key.Head, ContribID: ContribID{id}, Weight: weight}
	}
	batch := []EdgeItem[string]{item(9, -large), item(3, 1), item(9, 99)}
	begin := func(items []EdgeItem[string], ts hlc.Timestamp, want EdgeAddOutcomes) *EdgeAddTransaction[string, string] {
		t.Helper()
		tx, err := graph.TryStoredEdgeAppend(ctx, items, ts, &WriteAdmission{RequireLiveEndpoints: true})
		if err != nil || tx == nil {
			t.Fatalf("begin existing unprojected Add = %v/%v", tx, err)
		}
		t.Cleanup(tx.Abort)
		if got := tx.Result(); !slices.Equal(got, want) || graph.edges.bucket(key.Tail, key.Head) != nil {
			t.Fatalf("request-order outcomes = %+v, want %+v with no projected Edge", got, want)
		}
		return tx
	}
	write := func(writer StorageRowWriter[string, string], refuse error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := writer.StoreRows(ctx, rows, snap, w, gen, scope); err != nil {
				return err
			}
			return refuse
		})
	}
	verify := func(view *graphstore.ReadView, want float32, sources int) {
		t.Helper()
		got, present, err := rows.GetEdge(view.Snapshot, view.Generation, physical)
		if err != nil || !present || got != header {
			t.Fatalf("stored Edge header = %+v/%t/%v, want %+v", got, present, err, header)
		}
		summary, err := rows.Recovery(view.Rows()).SummarizeEdgeSources(ctx, physical, header, now)
		if err != nil || summary.Count != sources || summary.Weight != want {
			t.Fatalf("ordered Sources = %+v/%v, want count=%d weight=%g", summary, err, sources, want)
		}
		stats, ready, err := rows.GetTopologyStats(view.Snapshot, view.Generation)
		if err != nil || !ready || stats.Edges != 1 || stats.NonemptyTails != 1 || rows.CheckIncomingEdge(view.Snapshot, view.Generation, physical) != nil {
			t.Fatalf("selected topology changed: %+v/%t/%v", stats, ready, err)
		}
	}
	verifyCurrent := func(want float32, sources int) {
		t.Helper()
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			verify(view, want, sources)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	readSelection := func() graphstore.EdgeSourceSelection {
		t.Helper()
		var selection graphstore.EdgeSourceSelection
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			var err error
			selection, err = rows.SelectedEdgeSources(ctx, view, physical)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		selectedHeader, found := selection.Header()
		if !found || selectedHeader != header {
			t.Fatalf("Source selection lost its logical Edge header: %+v/%t", selectedHeader, found)
		}
		return selection
	}
	initialSelection := readSelection()
	want := EdgeAddOutcomes{{Accepted: true}, {Accepted: true}, {}}
	tx := begin(batch, stamp(2), want)
	changeEndpoint := func(row graphstore.Vertex[string]) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.PutVertex(w, gen, key.Head, row)
		}); err != nil {
			t.Fatal(err)
		}
	}
	changed := vertex
	changed.Expiration = now
	changeEndpoint(changed)
	if err := write(tx, nil); !errors.Is(err, ErrProtectedEdgeAddEndpointChanged) {
		t.Fatalf("changed endpoint authorized a staged Source append: %v", err)
	}
	tx.Abort()
	verifyCurrent(large, 1)
	changeEndpoint(vertex)
	tx = begin(batch, stamp(2), want)
	if err := write(tx, nil); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if graph.edges.bucket(key.Tail, key.Head) != nil || graph.EdgeCount() != 1 || graph.storage.unprojectedEdgeCount != 1 {
		t.Fatal("successful WAL hydrated the settled Edge or changed its occupancy")
	}
	verifyCurrent(0, 3)
	verify(old, large, 1)
	appendSelection := readSelection()
	if appendSelection == initialSelection {
		t.Fatal("the staged existing Add did not advance Source selection")
	}

	refusedItems := []EdgeItem[string]{item(4, 3)}
	refusedOutcomes := EdgeAddOutcomes{{Effective: 3, Accepted: true}}
	refused := errors.New("refuse the ordinary Add WAL")
	retainRefusal := func() *EdgeAddTransaction[string, string] {
		t.Helper()
		tx := begin(refusedItems, stamp(3), refusedOutcomes)
		if err := write(tx, refused); !errors.Is(err, refused) {
			t.Fatalf("staged ordinary Add = %v, want definite refusal", err)
		}
		if err := tx.RetainStoredEdgeAppend(true); err != nil {
			t.Fatal(err)
		}
		if graph.edgeCountLocked() != 1 || graph.storage.unprojectedEdgeCount != 0 || graph.edges.bucket(key.Tail, key.Head) == nil {
			t.Fatal("retained Add did not transfer the existing occupancy to its pending bucket")
		}
		return tx
	}
	tx = retainRefusal()
	tx.Abort()
	if graph.EdgeCount() != 1 || graph.storage.unprojectedEdgeCount != 1 || graph.edges.bucket(key.Tail, key.Head) != nil {
		t.Fatal("aborted retained Add did not restore unprojected occupancy")
	}
	tx = retainRefusal()
	owner := tx.StoredEdgeAddOwner()
	if owner == nil || !owner.RequiresIsolatedStorage() {
		t.Fatal("refused Add lost its original Source owner")
	}
	tx.Commit()
	verifyCurrent(0, 3)
	if got := readSelection(); got != appendSelection {
		t.Fatal("a definite refusal advanced the Source selection")
	}
	peer, err := graph.TryStoredEdgeBatchAppendOverPendingFromCommittedEndpoints(ctx, []EdgeItem[string]{item(5, 4)}, stamp(4))
	if err != nil || peer == nil || !peer.OverlapsStoredEdgeAddOwner() {
		t.Fatalf("overlapping append = %v/%v", peer, err)
	}
	defer peer.Abort()
	if err := write(peer, nil); err != nil {
		t.Fatal(err)
	}
	if err := peer.StorageScopedAppendPublished(); err != nil {
		t.Fatal(err)
	}
	peer.Commit()
	if graph.EdgeCount() != 1 || graph.storage.unprojectedEdgeCount != 0 || graph.edges.bucket(key.Tail, key.Head) == nil {
		t.Fatal("overlapping publication dropped the original pending bucket")
	}
	verifyCurrent(4, 4)
	peerSelection := readSelection()
	if peerSelection == appendSelection {
		t.Fatal("an independently selected Append retained the previous Source revision")
	}
	if err := write(owner, nil); err != nil {
		t.Fatal(err)
	}
	repairSelection := readSelection()
	if repairSelection == peerSelection {
		t.Fatal("the original's repair did not advance the rebased Source selection")
	}
	if err := write(owner, nil); err != nil {
		t.Fatal(err)
	}
	if got := readSelection(); got != repairSelection {
		t.Fatal("an already-selected Source advanced the revision")
	}
	if err := owner.StorageRepairPublished(); err != nil {
		t.Fatal(err)
	}
	if graph.EdgeCount() != 1 || graph.storage.unprojectedEdgeCount != 1 || graph.edges.bucket(key.Tail, key.Head) != nil {
		t.Fatal("repaired Add did not restore the settled header's omitted occupancy")
	}
	verifyCurrent(7, 5)
	verify(old, large, 1)

	reverse := EdgeKey[string]{Tail: key.Head, Head: key.Tail}
	newStage, err := graph.TryStoredEdgeAppend(ctx, []EdgeItem[string]{
		{Tail: reverse.Tail, Head: reverse.Head, ContribID: ContribID{6}, Weight: 2},
	}, stamp(5), &WriteAdmission{RequireLiveEndpoints: true})
	if err != nil || newStage == nil || !slices.Equal(newStage.Result(), EdgeAddOutcomes{{Accepted: true, Effective: 2}}) {
		t.Fatalf("new Edge stage = %v/%v", newStage, err)
	}
	defer newStage.Abort()
	newScope := StorageKeys[string]{Edges: []EdgeKey[string]{reverse}}
	witness := graph.AppliedTombstoneWitnesses()
	published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return newStage.StoreRows(ctx, rows, snap, w, gen, newScope)
	}, nil, witness)
	if err != nil {
		t.Fatal(err)
	}
	graph.StoragePublished(newScope)
	if err := graph.StorageEdgeWritePublished(witness.Edge, published.Edge, newScope); err != nil {
		t.Fatal(err)
	}
	if err := newStage.StorageNewEdgesSettled(ctx); err != nil {
		t.Fatal(err)
	}
	newStage.Commit()
	if graph.EdgeCount() != 2 || graph.storage.unprojectedEdgeCount != 2 || graph.edges.bucket(reverse.Tail, reverse.Head) != nil {
		t.Fatal("the new published Edge did not transfer its occupancy to the selected cut")
	}
}

func TestCertifiedProtectedStagedAddUsesLogicalEndpoints(t *testing.T) {
	t.Run("committed", func(t *testing.T) { testCertifiedProtectedStagedAddUsesLogicalEndpoints(t, false) })
	t.Run("graph-first", func(t *testing.T) { testCertifiedProtectedStagedAddUsesLogicalEndpoints(t, true) })
}

func TestReceiptStoredAppendWithScopedRepairQualifiesWholeBatch(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	deadline := now.Add(time.Hour)
	_, db, rows := newStoredEdgeReadTestGraph(t, deadline, nil)
	graph := recoverTestReceiptTopology(t, db, rows, func() time.Time { return now })
	if graph.appliedVertexSlotLocked("a").kind != appliedVertexMissing {
		t.Fatal("fixture retained the finite connected Vertex")
	}
	stamp := hlc.Timestamp{WallNs: 2}
	first := EdgeItem[string]{Tail: "a", Head: "b", ContribID: ContribID{1}, Weight: 4}
	second := EdgeItem[string]{Tail: "b", Head: "new", ContribID: ContribID{2}, Weight: 8}
	duplicate := first
	duplicate.Weight = 100
	items := []EdgeItem[string]{first, second, duplicate}
	unsupported := second
	unsupported.ContribID = ContribID{}
	requiresMissing := &WriteAdmission{RequireLiveEndpoints: true}
	ctxCancelled, cancel := context.WithCancel(ctx)
	cancel()
	for _, trial := range []struct {
		name      string
		ctx       context.Context
		items     []EdgeItem[string]
		admission *WriteAdmission
		want      error
	}{
		{name: "empty", ctx: ctx},
		{name: "unidentified Source declines the whole batch", ctx: ctx, items: []EdgeItem[string]{second, unsupported}},
		{name: "admission error propagates", ctx: ctx, items: items, admission: requiresMissing, want: ErrEdgeEndpointNotLive},
		{name: "cancellation propagates", ctx: ctxCancelled, items: items, want: context.Canceled},
	} {
		t.Run(trial.name, func(t *testing.T) {
			tx, err := graph.TryStoredEdgeAppendWithScopedRepair(trial.ctx, trial.items, stamp, trial.admission)
			if tx != nil {
				tx.Abort()
			}
			if tx != nil || !errors.Is(err, trial.want) || graph.edges.count() != 0 || graph.EdgeCount() != 1 || graph.StorageError() != nil {
				t.Fatalf("declined scoped stage = %v/%v, want %v; storage error %v", tx, err, trial.want, graph.StorageError())
			}
		})
	}
	// A new bucket on a finite omitted endpoint may stage, but it cannot
	// retain an independent Original under the same scope proof.
	third := EdgeItem[string]{Tail: "a", Head: "other", ContribID: ContribID{3}, Weight: 16}
	if tx, err := graph.TryStoredEdgeAppendWithScopedRepair(ctx, []EdgeItem[string]{first, third}, stamp, nil); tx != nil || err != nil {
		if tx != nil {
			tx.Abort()
		}
		t.Fatalf("scoped stage acquired an unqualified finite endpoint owner: %v/%v", tx, err)
	}
	if graph.edges.count() != 0 || graph.EdgeCount() != 1 || graph.appliedVertexSlotLocked("other").kind != appliedVertexMissing {
		t.Fatal("decline did not roll back the entire prepared batch")
	}

	keys := StorageKeys[string]{Edges: []EdgeKey[string]{{Tail: first.Tail, Head: first.Head}, {Tail: second.Tail, Head: second.Head}}}
	write := func(writer StorageRowWriter[string, string], refusal error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := writer.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
				return err
			}
			return refusal
		})
	}
	tx, err := graph.TryStoredEdgeAppendWithScopedRepair(ctx, items, stamp, nil)
	if err != nil || tx == nil {
		t.Fatalf("mixed scoped stage = %v/%v", tx, err)
	}
	defer tx.Abort()
	const base = 1 << 24
	want := EdgeAddOutcomes{{Accepted: true, Effective: base + 4}, {Accepted: true, Effective: 8}, {Effective: base + 4}}
	owner := tx.StoredEdgeAddOwner()
	if got := tx.Result(); !slices.Equal(got, want) || owner == nil || !owner.RequiresIsolatedStorage() || owner.PreservesEndpoints() || owner.WALOnly() {
		t.Fatalf("original mixed stage = %v/%+v, want %v with an independent row owner", got, owner, want)
	}
	refusal := errors.New("definite WAL refusal")
	if err := write(tx, refusal); !errors.Is(err, refusal) {
		t.Fatalf("initial stage did not reach WAL refusal: %v", err)
	}
	if ok, err := tx.TryRetainScopedStoredEdgeAppend(); err != nil || !ok || tx.StoredEdgeAddOwner() != owner {
		t.Fatalf("transfer replaced the prepared original owner: %t/%v", ok, err)
	}
	tx.Commit()
	var slots []int
	for _, bucket := range owner.buckets {
		for _, row := range bucket.rows {
			if !owner.matches(row) {
				t.Fatal("a retained Source lost its exact owner token")
			}
			slots = append(slots, row.requestIndex)
		}
	}
	if !slices.Equal(slots, []int{0, 1}) {
		t.Fatalf("original owned accepted positions = %v, want [0 1]", slots)
	}
	if err := write(owner, nil); err != nil {
		t.Fatalf("repair original = %v", err)
	}
	if err := owner.StorageRepairPublished(); err != nil {
		t.Fatal(err)
	}
	if graph.edges.count() != 0 || graph.EdgeCount() != 2 {
		t.Fatal("repaired rows left behind a resident bucket")
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		for _, item := range items[:2] {
			key := graphstore.EdgeKey[string]{Tail: item.Tail, Head: item.Head}
			want := graphstore.Source{HLC: stamp, Weight: item.Weight}
			got, present, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: item.ContribID})
			if err != nil || !present || !got.Equal(want) {
				t.Fatalf("repaired Source at %v = %v/%t/%v, want %v", key, got, present, err, want)
			}
		}
		if _, present, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, second.Head); err != nil || !present {
			t.Fatalf("repaired implicit Vertex = %t/%v", present, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	duplicateStage, err := graph.TryStoredEdgeAppendWithScopedRepair(ctx, []EdgeItem[string]{duplicate}, hlc.Timestamp{WallNs: 3}, nil)
	if err != nil || duplicateStage == nil {
		t.Fatalf("duplicate-only stage = %v/%v", duplicateStage, err)
	}
	defer duplicateStage.Abort()
	duplicateOwner := duplicateStage.StoredEdgeAddOwner()
	if outcomes := EdgeAddOutcomes(duplicateStage.Result()); !slices.Equal(outcomes, EdgeAddOutcomes{{Effective: base + 4}}) ||
		outcomes.RejectedCount() != 1 || duplicateOwner == nil || !duplicateOwner.WALOnly() {
		t.Fatalf("duplicate retained a row owner or lost its outcome: %v/%+v", outcomes, duplicateOwner)
	}
	if ok, err := duplicateStage.TryRetainScopedStoredEdgeAppend(); err != nil || !ok {
		t.Fatalf("duplicate-only WAL custody = %t/%v", ok, err)
	}
	duplicateStage.Commit()
	if err := write(duplicateOwner, nil); err != nil {
		t.Fatalf("repair duplicate outcome = %v", err)
	}
}

func TestReceiptStoredAppendUsesOmittedFiniteConnectedEndpoint(t *testing.T) {
	for _, trial := range []struct {
		name                                      string
		protected, existing, receipt, headerDrift bool
	}{
		{name: "ordinary existing", existing: true},
		{name: "protected existing", protected: true, existing: true},
		{name: "protected new", protected: true},
		{name: "ordinary new"},
		{name: "Receipt ordinary new", receipt: true},
		{name: "Receipt protected new", receipt: true, protected: true},
		{name: "Receipt ordinary new refuses a substituted attachment", receipt: true, headerDrift: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			testReceiptStoredAppendUsesOmittedFiniteConnectedEndpoint(t, trial.protected, trial.existing, trial.receipt, trial.headerDrift)
		})
	}
}

func testReceiptStoredAppendUsesOmittedFiniteConnectedEndpoint(t *testing.T, protected, existing, receipt, headerDrift bool) {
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
	stamp := hlc.Timestamp{WallNs: 1}
	finite := graphstore.Vertex[string]{Value: "original finite value", HLC: stamp, Expiration: now.Add(time.Hour)}
	anchor := EdgeKey[string]{Tail: "finite", Head: "anchor"}
	key := EdgeKey[string]{Tail: "finite", Head: "other"}
	weight := float32(2)
	if existing {
		key = anchor
		weight++
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, "finite", finite),
			rows.PutVertex(w, gen, "anchor", graphstore.Vertex[string]{Value: "anchor", HLC: stamp}),
			rows.PutVertex(w, gen, "other", graphstore.Vertex[string]{Value: "other", HLC: stamp}),
			putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string](anchor), graphstore.Edge{HLC: stamp}, graphstore.Source{Weight: 1, HLC: stamp}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(rows.EnsureSourceOrder(ctx, db), rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx), db.EnsureTombstoneDeadlines(ctx)); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.RetainDanglingEdgeHistory()
	graph.applicationClock = func() time.Time { return now }
	EnableStorageKeyPrefixIndex(graph)
	if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreReceiptStorageWithConnectedOmission(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(graph.CompleteStorageRecovery(ctx), graph.CertifyStorageVertexTombstones(ctx),
		graph.CertifyStorageContributionTombstones(ctx), graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	if _, _, resident, _ := graph.vertices.PeekResident("finite"); !graph.UsesSettledUnprojectedEdgeHeaders() || resident {
		t.Fatal("certified Receipt restore retained the finite connected descriptor")
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	oldHeader, found, err := rows.GetVertexHeader(ctx, old.Snapshot, old.Generation, "finite")
	if err != nil || !found || !oldHeader.Metadata.Expiration.Equal(finite.Expiration) {
		t.Fatalf("old finite Vertex header = %+v/%t/%v", oldHeader, found, err)
	}
	id := graphstore.SourceID{ContribID: ContribID{2}}
	item := EdgeItem[string]{Tail: key.Tail, Head: key.Head, ContribID: id.ContribID, Weight: 2, NoEndpointCreation: protected}
	addStamp := hlc.Timestamp{WallNs: 2}
	beginAdd := graph.TryStoredEdgeAppend
	if receipt {
		beginAdd = graph.BeginStoredEdgeAdd
	}
	begin := func() *EdgeAddTransaction[string, string] {
		t.Helper()
		tx, err := beginAdd(ctx, []EdgeItem[string]{item}, addStamp, nil)
		if err != nil || tx == nil {
			t.Fatalf("staged Add = %v/%v", tx, err)
		}
		t.Cleanup(tx.Abort)
		if got := tx.Result(); !slices.Equal(got, EdgeAddOutcomes{{Effective: weight, Accepted: true}}) {
			t.Fatalf("staged Add result = %+v, want weight %v and accepted", got, weight)
		}
		if graph.appliedVertexSlotLocked("finite").kind != appliedVertexMissing {
			t.Fatal("staged Add materialized the finite connected endpoint")
		}
		return tx
	}
	scope := StorageKeys[string]{Edges: []EdgeKey[string]{key}, SkipImplicitVertices: protected}
	write := func(tx *EdgeAddTransaction[string, string], refuse error) error {
		witness := graph.AppliedTombstoneWitnesses()
		published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := tx.StoreRows(ctx, rows, snap, w, gen, scope); err != nil {
				return err
			}
			return refuse
		}, nil, witness)
		if err != nil {
			return err
		}
		graph.StoragePublished(scope)
		if err := graph.StorageEdgeWritePublished(witness.Edge, published.Edge, scope); err != nil {
			return err
		}
		return tx.StorageNewEdgesSettled(ctx)
	}
	verify := func(view *graphstore.ReadView, saved bool) {
		t.Helper()
		got, found, err := rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, "finite")
		if err != nil || !found || got != oldHeader {
			t.Fatalf("finite Vertex header changed: %+v/%t/%v, want %+v", got, found, err, oldHeader)
		}
		physical := graphstore.EdgeKey[string](key)
		edge, found, err := rows.GetEdge(view.Snapshot, view.Generation, physical)
		if err != nil || found != (existing || saved) || existing && edge.HLC != stamp {
			t.Fatalf("Edge header = %+v/%t/%v, want present=%t", edge, found, err, existing || saved)
		}
		source, found, err := rows.GetSource(view.Snapshot, view.Generation, physical, id)
		if err != nil || found != saved || saved && (source.HLC != addStamp || source.Weight != item.Weight) {
			t.Fatalf("selected Add Source = %+v/%t/%v, want present=%t", source, found, err, saved)
		}
		want := graphstore.TopologyDegree{Out: 1}
		if saved && !existing {
			want.Out++
		}
		if got, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, "finite"); err != nil || got != want {
			t.Fatalf("finite Vertex incidence = %+v/%v, want %+v", got, err, want)
		}
	}
	verifyCurrent := func(saved bool) {
		t.Helper()
		if err := db.WithReadView(func(view *graphstore.ReadView) error { verify(view, saved); return nil }); err != nil {
			t.Fatal(err)
		}
		if _, _, resident, _ := graph.vertices.PeekResident("finite"); resident {
			t.Fatal("staged Add materialized the finite connected endpoint")
		}
	}
	refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject Add WAL")}
	tx := begin()
	if err := write(tx, refused); !errors.Is(err, refused) {
		t.Fatalf("staged Add WAL refusal = %v", err)
	}
	if !protected && !existing && !receipt {
		if retained, err := tx.TryRetainScopedStoredEdgeAppend(); err != nil || retained {
			t.Fatalf("independent retry acquired an unqualified endpoint owner: %t/%v", retained, err)
		}
	}
	tx.Abort()
	verifyCurrent(false)
	if err := graph.StorageError(); err != nil {
		t.Fatalf("definite refusal fenced the graph: %v", err)
	}
	tx = begin()
	if headerDrift {
		changed := finite
		changed.Value = "same clock and TTL, different attachment"
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.PutVertex(w, gen, "finite", changed)
		}); err != nil {
			t.Fatal(err)
		}
		if err := write(tx, nil); !errors.Is(err, graphstore.ErrInvalidRow) {
			t.Fatalf("staged Add accepted a changed Vertex header: %v", err)
		}
		tx.Abort()
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, graphstore.EdgeKey[string](key))
		}); err != nil {
			t.Fatal(err)
		}
		verify(old, false)
		return
	}
	if err := write(tx, nil); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	verifyCurrent(true)
	verify(old, false)
	now = finite.Expiration
	if tx, err := beginAdd(ctx, []EdgeItem[string]{item}, addStamp, &WriteAdmission{RequireLiveEndpoints: true}); tx != nil || !errors.Is(err, ErrEdgeEndpointNotLive) {
		if tx != nil {
			tx.Abort()
		}
		t.Fatalf("live endpoint admission at expiry = %v/%v", tx, err)
	}
}

func testCertifiedProtectedStagedAddUsesLogicalEndpoints(t *testing.T, graphFirst bool) {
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
	stamp := hlc.Timestamp{WallNs: 1}
	start := time.Unix(100, 0).UTC()
	now := start
	tail := graphstore.Vertex[string]{Value: "tail value", HLC: stamp}
	head := graphstore.Vertex[string]{Value: "head value", HLC: stamp, Expiration: start.Add(time.Hour)}
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	dangling := EdgeKey[string]{Tail: key.Tail, Head: "missing"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, key.Tail, tail),
			rows.PutVertex(w, gen, key.Head, head),
			putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string]{Tail: key.Tail, Head: key.Tail}, graphstore.Edge{HLC: stamp}, graphstore.Source{HLC: stamp, Weight: 1}),
			putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string]{Tail: key.Head, Head: key.Head}, graphstore.Edge{HLC: stamp}, graphstore.Source{HLC: stamp, Weight: 1}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.RetainDanglingEdgeHistory()
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreReceiptStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageVertexTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if !graph.vertices.Detach(key.Tail) || !graph.vertices.Detach(key.Head) {
		t.Fatal("expected both retained endpoints to have cold slots before the test")
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	items := []EdgeItem[string]{
		{Tail: key.Tail, Head: key.Head, ContribID: ContribID{1}, Weight: 2, NoEndpointCreation: true},
		{Tail: key.Tail, Head: key.Head, ContribID: ContribID{1}, Weight: 9, NoEndpointCreation: true},
		{Tail: dangling.Tail, Head: dangling.Head, ContribID: ContribID{2}, Weight: 3, NoEndpointCreation: true},
	}
	addStamp := hlc.Timestamp{WallNs: 2}
	requireLive := &WriteAdmission{RequireLiveEndpoints: true}
	beginAdd := graph.BeginStoredEdgeAdd
	if graphFirst {
		beginAdd = graph.TryStoredEdgeAppend
	}
	now = head.Expiration
	if tx, err := beginAdd(ctx, items[:1], addStamp, requireLive); !errors.Is(err, ErrEdgeEndpointNotLive) || tx != nil {
		if tx != nil {
			tx.Abort()
		}
		t.Fatalf("local protected Add used an elapsed endpoint: %v/%v", tx, err)
	}
	checkApplied := func(accepted bool) {
		t.Helper()
		for _, endpoint := range []string{key.Tail, key.Head, dangling.Head} {
			if _, _, resident, _ := graph.vertices.PeekResident(endpoint); resident {
				t.Fatalf("protected Add promoted or revived %q", endpoint)
			}
		}
		want := 2
		if accepted {
			want = 4
		}
		if graph.edges.count() != want || graph.vertexCountLocked() != 2 {
			t.Fatal("protected Add lost a bucket or changed Vertex membership")
		}
	}
	checkApplied(false)
	begin := func() *EdgeAddTransaction[string, string] {
		t.Helper()
		tx, err := beginAdd(ctx, items, addStamp, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		want := EdgeAddOutcomes{{Accepted: true, Effective: 2}, {Effective: 2}, {Accepted: true, Effective: 3}}
		if !slices.Equal(tx.Result(), want) || tx.stage.storedAppend == nil || len(tx.stage.storedAppend.protectedEndpoints) != 3 {
			t.Fatalf("protected Add stage=%+v, want exact logical proof and %+v", tx.Result(), want)
		}
		return tx
	}
	scope := StorageKeys[string]{Edges: []EdgeKey[string]{key, dangling}, SkipImplicitVertices: true}
	publish := func(tx *EdgeAddTransaction[string, string]) error {
		return db.UpdateRows(ctx, func(g uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return tx.StoreRows(ctx, rows, snap, w, g, scope)
		})
	}
	tx := begin()
	checkApplied(true)
	putHead := func(vertex graphstore.Vertex[string]) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.PutVertex(w, g, key.Head, vertex)
		}); err != nil {
			t.Fatal(err)
		}
	}
	changed := head
	changed.Expiration = now.Add(time.Hour)
	putHead(changed)
	var refusal *tarp.OpError
	if err := publish(tx); !errors.Is(err, ErrProtectedEdgeAddEndpointChanged) ||
		!errors.Is(err, graphstore.ErrGenerationChanged) || !errors.As(err, &refusal) || refusal.Outcome != tarp.NotApplied {
		t.Fatalf("protected Add published from obsolete endpoint evidence: %v", err)
	}
	tx.Abort()
	checkApplied(false)
	if graph.StorageError() != nil {
		t.Fatal(graph.StorageError())
	}
	putHead(head)
	tx = begin()
	if err := publish(tx); err != nil {
		t.Fatal(err)
	}
	graph.StoragePublished(scope)
	tx.Commit()
	checkApplied(true)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		for i, edge := range []EdgeKey[string]{key, dangling} {
			id := graphstore.SourceID{ContribID: ContribID{byte(i + 1)}}
			if got, found, err := rows.GetSource(view.Snapshot, view.Generation, edge, id); err != nil || !found || got.Weight != float32(i+2) {
				t.Fatalf("protected Add Source = %+v/%t/%v", got, found, err)
			}
			if _, found, err := rows.GetSource(old.Snapshot, old.Generation, edge, id); err != nil || found {
				t.Fatalf("old pin observed protected Add: %t/%v", found, err)
			}
		}
		if got, present, err := rows.GetVertex(view.Snapshot, view.Generation, key.Head); err != nil || !present || got != head {
			t.Fatalf("protected Add changed its expired endpoint = %+v/%t/%v", got, present, err)
		}
		if _, present, err := rows.GetVertex(view.Snapshot, view.Generation, dangling.Head); err != nil || present {
			t.Fatalf("protected Add created a dangling endpoint = %t/%v", present, err)
		}
		if got, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, key.Tail); err != nil || got != (graphstore.TopologyDegree{In: 1, Out: 3}) {
			t.Fatalf("protected Add tail degree = %+v/%v", got, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStagedEdgeAddRejectsFloorCutDriftBeforeSourceWrite(t *testing.T) {
	for _, mode := range []string{"stored", "fallback"} {
		t.Run(mode, func(t *testing.T) {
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
			key := graphstore.EdgeKey[string]{Tail: "t", Head: "h"}
			d3 := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
			stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
			if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(
					rows.PutVertex(w, g, key.Tail, graphstore.Vertex[string]{Value: "tail", HLC: stamp(1)}),
					rows.PutVertex(w, g, key.Head, graphstore.Vertex[string]{Value: "head", HLC: stamp(1)}),
					putTestResetEdge(rows, w, g, key, graphstore.Edge{HLC: stamp(2)}, graphstore.Source{HLC: stamp(2), Weight: 3}),
					rows.PutFloor(w, g, d3, graphstore.Floor{HLC: stamp(1)}),
					rows.MarkSourceOrder(w, g),
				)
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			graph := NewGraphCacheWithStaging[string, string](time.Hour)
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				return graph.RestoreStorage(ctx, rows, view)
			}); err != nil {
				t.Fatal(err)
			}
			if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			id := ContribID{3}
			items := []EdgeItem[string]{{Tail: key.Tail, Head: key.Head, ContribID: id, Weight: 2, NoEndpointCreation: true}}
			var tx *EdgeAddTransaction[string, string]
			if mode == "stored" {
				tx, err = graph.TryStoredEdgeAppend(ctx, items, stamp(5), nil)
			} else {
				// The fallback uses the same selected predecessor when it
				// records the accepted image after applying the Source.
				graph.edgeCausalBarriers[key] = stamp(9)
				tx, err = graph.BeginReplicatedEdgeAdd(items, stamp(5))
			}
			if err != nil || tx == nil || len(tx.Result()) != 1 || !tx.Result()[0].Accepted {
				t.Fatalf("initial Add = %v/%v", tx, err)
			}
			defer tx.Abort()
			if mode == "fallback" {
				edit := tx.stage.floorReads.causal[key]
				if !edit.applied || edit.after.barrier != stamp(1) {
					t.Fatalf("staged Add recorded the resident barrier: %+v", edit)
				}
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				unrelated := d3
				unrelated.Head = "unrelated"
				return rows.PutFloor(w, gen, unrelated, graphstore.Floor{HLC: stamp(4)})
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				return tx.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{
					Edges: []EdgeKey[string]{key}, SkipImplicitVertices: true,
				})
			}); !errors.Is(err, graphstore.ErrInvalidRow) {
				t.Fatalf("staged Add accepted an unacknowledged Edge cut: %v", err)
			}
			tx.Abort()
			if got, found := graph.GetWeight(key.Tail, key.Head); !found || got != 3 {
				t.Fatalf("staged Add leaked into applied state after Abort: %v/%t", got, found)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				if _, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: id}); err != nil || found {
					t.Fatalf("refused Add published its Source: %t/%v", found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStoredFirstEdgePromotesOmittedPermanentEndpoints(t *testing.T) {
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
	const tail, head = "tail", "head"
	vertices := []string{tail, head}
	before := map[string]graphstore.Vertex[string]{
		tail: {Value: "committed tail", HLC: hlc.Timestamp{WallNs: 8}},
		head: {Value: "committed head", HLC: hlc.Timestamp{WallNs: 9}},
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		for _, key := range vertices {
			if err := rows.PutVertex(writer, gen, key, before[key]); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.RetainDanglingEdgeHistory()
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return graph.RestoreStorageForServing(ctx, rows, view) }); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	graph.storage.omitsPermanentIsolatedVertices = true
	for _, key := range vertices {
		if !graph.vertices.Detach(key) {
			t.Fatalf("expected initially resident %q", key)
		}
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	items := []EdgeItem[string]{
		{Tail: tail, Head: head, Weight: 2, ContribID: ContribID{1}, NoEndpointCreation: true},
		{Tail: head, Head: head, Weight: 3, ContribID: ContribID{2}, NoEndpointCreation: true},
	}
	scope := StorageKeys[string]{Edges: []EdgeKey[string]{{Tail: tail, Head: head}, {Tail: head, Head: head}}, SkipImplicitVertices: true}
	generic, err := graph.BeginEdgeAdd(items, hlc.Timestamp{WallNs: 20}, &WriteAdmission{RequireLiveEndpoints: true})
	if err != nil || generic == nil {
		t.Fatalf("applied-view Add with omitted endpoints = %v/%v", generic, err)
	}
	t.Cleanup(generic.Abort)
	if graph.vertexCountLocked() != 2 || graph.vertices.Count() != 2 {
		t.Fatal("applied-view Add did not promote exactly two retained endpoint descriptors")
	}
	generic.Abort()
	if graph.VertexCount() != 2 || graph.vertices.Count() != 0 || graph.edges.count() != 0 {
		t.Fatal("aborting the applied-view Add did not restore the sparse state")
	}
	begin := func() *EdgeAddTransaction[string, string] {
		t.Helper()
		tx, err := graph.TryStoredEdgeAppend(ctx, items, hlc.Timestamp{WallNs: 20}, &WriteAdmission{RequireLiveEndpoints: true})
		if err != nil || tx == nil {
			t.Fatalf("first Edge with omitted endpoints = %v, %v", tx, err)
		}
		if got := tx.Result(); !slices.Equal(got, EdgeAddOutcomes{
			{Accepted: true, Effective: 2}, {Accepted: true, Effective: 3},
		}) || len(tx.stage.promotedEndpoints) != 2 || graph.vertexCountLocked() != 2 {
			t.Fatalf("first Edge repeated or recounted an endpoint: %+v, promoted %v", got, tx.stage.promotedEndpoints)
		}
		for _, key := range vertices {
			if _, expiration, present, cold := graph.vertices.PeekResident(key); !present || !cold || !expiration.IsZero() {
				t.Fatalf("committed endpoint %q was not promoted as cold", key)
			}
		}
		return tx
	}
	tx := begin()
	tx.Abort()
	if graph.vertices.Count() != 0 || graph.VertexCount() != 2 || graph.EdgeCount() != 0 {
		t.Fatal("abort changed physical Vertex count or left hydrated endpoints")
	}
	tx = begin()
	defer tx.Abort()
	rejected := errors.New("reject original staged selection")
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
		if err := tx.StoreRows(ctx, rows, snap, writer, gen, scope); err != nil {
			return err
		}
		return rejected
	}); !errors.Is(err, rejected) {
		t.Fatalf("staged refusal = %v", err)
	}
	if err := tx.RetainStoredEdgeAppend(true); err != nil {
		t.Fatal(err)
	}
	owner := tx.StoredEdgeAddOwner()
	if !owner.RequiresIsolatedStorage() || !owner.PreservesEndpoints() {
		t.Fatal("repair incorrectly claimed Vertex writes")
	}
	tx.Commit()
	if value, ok := graph.GetVertex(tail); !ok || value != before[tail].Value {
		t.Fatalf("applied cold tail was replaced: %q, %t", value, ok)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
		return owner.StoreRows(ctx, rows, snap, writer, gen, scope)
	}); err != nil {
		t.Fatal(err)
	}
	owner.StoragePublished()
	if graph.StorageError() != nil || graph.VertexCount() != 2 || graph.EdgeCount() != 2 {
		t.Fatalf("exact first-bucket repair changed the graph projection: %v", graph.StorageError())
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		for _, key := range vertices {
			got, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
			if err != nil || !found || got != before[key] {
				t.Fatalf("repair changed committed endpoint %q: %+v/%t/%v", key, got, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := rows.GetEdge(old.Snapshot, old.Generation, graphstore.EdgeKey[string]{Tail: tail, Head: head}); err != nil || found {
		t.Fatalf("old cut acquired the new bucket: %t/%v", found, err)
	}
	dangling := EdgeItem[string]{Tail: tail, Head: "missing", Weight: 4, ContribID: ContribID{3}, NoEndpointCreation: true}
	tx, err = graph.TryStoredEdgeAppend(ctx, []EdgeItem[string]{dangling}, hlc.Timestamp{WallNs: 30}, nil)
	if err != nil || tx == nil {
		t.Fatalf("protected dangling replay = %v, %v", tx, err)
	}
	defer tx.Abort()
	if !tx.Result()[0].Accepted || len(tx.stage.promotedEndpoints) != 0 || graph.vertices.Has("missing") {
		t.Fatal("protected replay changed the absent endpoint")
	}
}

func TestPendingStoredEdgeAddCertifiesPhysicalRebind(t *testing.T) {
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
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{EdgeKey[string](key)}}
	now := time.Unix(100, 0)
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall} }
	header := graphstore.Edge{HLC: stamp(1)}
	base := graphstore.Source{Weight: 1, HLC: header.HLC}
	old := graphstore.Source{Weight: 9, HLC: stamp(2), Expiration: now.Add(time.Second)}
	id := graphstore.SourceID{ContribID: ContribID{1}}
	seed := func(gen uint64, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{}),
			rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{}),
			putTestResetEdge(rows, w, gen, key, header, base),
			rows.ReplaceSource(w, gen, key, id, nil, &old),
			rows.MarkSourceOrder(w, gen),
		)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error { return seed(gen, w) }); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(v *graphstore.ReadView) error { return c.RestoreStorage(ctx, rows, v) }); err != nil {
		t.Fatal(err)
	}
	now = old.Expiration
	item := EdgeItem[string]{Tail: key.Tail, Head: key.Head, ContribID: id.ContribID, Weight: 4, Expiration: now.Add(time.Second)}
	stage, err := c.TryStoredEdgeAppend(ctx, []EdgeItem[string]{item}, stamp(3), nil)
	if err != nil || stage == nil {
		t.Fatalf("stored Add stage = %v, %v", stage, err)
	}
	defer stage.Abort()
	if got := stage.Result()[0]; got != (EdgeAddOutcome{Accepted: true, Effective: 5}) {
		t.Fatalf("pending Add outcome = %+v", got)
	}
	if err := stage.RetainStoredEdgeAppend(true); err != nil {
		t.Fatal(err)
	}
	stage.Commit()
	w := c.edges.bucket(key.Tail, key.Head)
	pending := w.reader.(*pendingStoredEdgeReader[string, string])
	active, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer active.Close()
	if pending.generation != active.Generation || pending.lineage != active.Lineage() ||
		len(pending.sources) != 1 || pending.sources[0].before == nil || !pending.sources[0].before.Equal(old) {
		t.Fatal("pending Add did not retain its exact committed preimage and lineage")
	}

	// The graphstore tests exercise actual copy fallback. Here select the
	// cross-physical proof against real pinned rows without forcing a huge batch.
	pending.generation = active.Generation + 100
	checkSum := func(view *graphstore.ReadView, want float32, wantErr error) {
		t.Helper()
		var got float32
		err := pending.visitPinned(ctx, view, header, true, func(_ graphstore.SourceID, row graphstore.Source) error {
			got += row.Weight
			return nil
		})
		if !errors.Is(err, wantErr) || got != want {
			t.Fatalf("pending sum = %g, %v; want %g, %v", got, err, want, wantErr)
		}
	}
	checkSum(active, 5, nil)
	if err := pending.validateBase(ctx, active, graphstore.Edge{}, true); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("different header accepted: %v", err)
	}
	if err := pending.validateBase(ctx, active, graphstore.Edge{}, false); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("missing header accepted: %v", err)
	}
	if got, err := pending.summaryAt(item.Expiration); err != nil || got.Weight != 1 {
		t.Fatalf("pending Add at expiration = %+v, %v", got, err)
	}
	wrong := old
	wrong.Weight++
	changeSource := func(before, after *graphstore.Source) error {
		return db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.ReplaceSource(w, gen, key, id, before, after)
		})
	}
	repair := func(ctx context.Context) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return c.StoreRows(ctx, rows, snap, w, gen, keys)
		})
	}
	if err := changeSource(&old, &wrong); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		checkSum(view, 0, graphstore.ErrInvalidRow)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repair(ctx); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("repair overwrote a changed preimage: %v", err)
	}
	checkSum(active, 5, nil)
	if err := changeSource(&wrong, &old); err != nil {
		t.Fatal(err)
	}
	if err := repair(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		// The exact postimage now exists on disk but the graph journal has
		// not yet been released. Folding must still emit the Add only once.
		checkSum(view, 5, nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	replacement, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Abort()
	if err := replacement.Apply(seed); err != nil {
		t.Fatal(err)
	}
	if err := replacement.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		checkSum(view, 0, graphstore.ErrGenerationChanged)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repair(ctx); !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("repair crossed a logical replacement: %v", err)
	}
	checkSum(active, 5, nil)
}

func TestStoredEdgeAddPreservesFoldAndPublication(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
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
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	reverse := graphstore.EdgeKey[string]{Tail: "b", Head: "a"}
	now := time.Unix(100, 0)
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	deadline := now.Add(time.Minute)
	err = db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp(1)}, graphstore.Source{Weight: 1 << 50, HLC: stamp(1)}); err != nil {
			return err
		}
		return errors.Join(
			putTestResetEdge(rows, w, gen, reverse, graphstore.Edge{HLC: stamp(1)}, graphstore.Source{Weight: 7, HLC: stamp(1)}),
			rows.ReplaceSource(w, gen, reverse, graphstore.SourceID{ContribID: ContribID{51}}, nil, &graphstore.Source{Weight: 4, HLC: stamp(4)}),
			rows.PutVertex(w, gen, "a", graphstore.Vertex[string]{}),
			rows.PutVertex(w, gen, "b", graphstore.Vertex[string]{}),
			rows.ReplaceSource(w, gen, key, graphstore.SourceID{ContribID: ContribID{50}}, nil, &graphstore.Source{Weight: -(1 << 50), HLC: stamp(3), Expiration: deadline}),
			rows.MarkSourceOrder(w, gen),
		)
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := view.Close(); err != nil {
			t.Error(err)
		}
	})
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := c.RestoreStorage(ctx, rows, view); err != nil {
		t.Fatal(err)
	}
	item := EdgeItem[string]{Tail: "a", Head: "b", ContribID: ContribID{100}, Weight: 1}
	prepare := func(item EdgeItem[string], ts hlc.Timestamp, accepted bool, effective float32, stored bool) *EdgeAddTransaction[string, string] {
		t.Helper()
		tx, err := c.BeginStoredEdgeAdd(ctx, []EdgeItem[string]{item}, ts, &WriteAdmission{RequireLiveEndpoints: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		outcome := tx.Result()[0]
		if outcome.Accepted != accepted || math.Float32bits(outcome.Effective) != math.Float32bits(effective) || (tx.stage.storedAppend != nil) != stored {
			t.Fatalf("ts=%v id=%x: outcome=%+v, stored=%t; want %t/%v, stored=%t", ts, item.ContribID, outcome, tx.stage.storedAppend != nil, accepted, effective, stored)
		}
		return tx
	}
	// An equal-HLC source with an earlier identity folds before the large
	// negative weight. Adding its 1 to the cached zero would be incorrect.
	earlier := item
	earlier.ContribID = ContribID{42}
	before := c.edges.bucket("a", "b")
	reader := before.reader
	before.reader = summaryOnlyReader{c.edges.edgeReader("a", "b").load(), t}
	prepare(earlier, stamp(3), true, 0, true).Abort()
	// A strictly earlier HLC also sorts before the large negative Source.
	prepare(item, stamp(2), true, 0, true).Abort()
	other := EdgeItem[string]{Tail: reverse.Tail, Head: reverse.Head, Weight: 5, ContribID: ContribID{42}}
	otherBucket := c.edges.bucket(reverse.Tail, reverse.Head)
	otherReader := otherBucket.reader
	otherBucket.reader = summaryOnlyReader{c.edges.edgeReader(reverse.Tail, reverse.Head).load(), t}
	distinct := []EdgeItem[string]{other, earlier}
	tryBatch := func(items []EdgeItem[string]) *EdgeAddTransaction[string, string] {
		t.Helper()
		tx, err := c.TryStoredEdgeAppend(ctx, items, stamp(3), &WriteAdmission{RequireLiveEndpoints: true})
		if err != nil {
			t.Fatal(err)
		}
		if tx != nil {
			t.Cleanup(tx.Abort)
		}
		return tx
	}
	tx := tryBatch(distinct)
	if tx == nil || !slices.Equal(tx.Result(), []EdgeAddOutcome{{Effective: 16, Accepted: true}, {Effective: 0, Accepted: true}}) {
		t.Fatal("independent buckets did not preserve their request-order folds")
	}
	tx.Abort()
	// Both incoming IDs follow the existing equal-HLC Source (50).
	// The second public outcome includes both in canonical order.
	upper, lower := item, item
	upper.ContribID, lower.ContribID = ContribID{90}, ContribID{60}
	upper.Weight, lower.Weight = 4, 3
	lower.Expiration = deadline.Add(-time.Second)
	tx = tryBatch([]EdgeItem[string]{upper, lower})
	if tx == nil || !slices.Equal(tx.Result(), []EdgeAddOutcome{{Effective: 4, Accepted: true}, {Effective: 7, Accepted: true}}) {
		t.Fatal("inverted tail pair did not stage both prefixes")
	}
	bucket := tx.stage.storedAppend.buckets[0]
	if len(bucket.sources) != 2 || bucket.sources[0].ID.ContribID != lower.ContribID || bucket.sources[1].ID.ContribID != upper.ContribID ||
		bucket.summary.Count != 4 || !bucket.summary.Earliest.Equal(lower.Expiration) || !bucket.summary.Permanent {
		t.Fatalf("inverted pair has incorrect retained Sources or TTL: %+v", bucket)
	}
	tx.Abort()
	third := upper
	third.ContribID = ContribID{95}
	elapsed := lower
	elapsed.Expiration = now
	repeat := other
	repeat.ContribID = ContribID{43}
	for _, tc := range []struct {
		name  string
		items []EdgeItem[string]
		want  []float32
	}{
		{"wider tail inversion", []EdgeItem[string]{upper, lower, third}, []float32{4, 7, 11}},
		{"interleaved Sources and buckets", []EdgeItem[string]{other, upper, earlier, repeat, lower}, []float32{16, 4, 4, 21, 7}},
		{"born expired before live retry", []EdgeItem[string]{upper, elapsed, lower}, []float32{4, 4, 7}},
	} {
		tx = tryBatch(tc.items)
		if tx == nil {
			t.Fatalf("%s: did not stream the stored bucket", tc.name)
		}
		for i, out := range tx.Result() {
			if !out.Accepted || math.Float32bits(out.Effective) != math.Float32bits(tc.want[i]) {
				t.Fatalf("%s outcome %d: %+v, want accepted with weight %v", tc.name, i, out, tc.want[i])
			}
		}
		tx.Abort()
	}
	duplicateStored := upper
	duplicateStored.ContribID = ContribID{50}
	tx = tryBatch([]EdgeItem[string]{duplicateStored, upper, lower, upper, duplicateStored})
	if tx == nil || !slices.Equal(tx.Result(), []EdgeAddOutcome{
		{Effective: 0}, {Effective: 4, Accepted: true}, {Effective: 7, Accepted: true}, {Effective: 7}, {Effective: 7},
	}) {
		t.Fatal("duplicate IDs changed accepted Source rows or request-prefix outcomes")
	}
	tx.Abort()
	otherBucket.reader = otherReader
	before.reader = reader
	prepare(item, stamp(1), false, 0, true).Abort()
	expired := item
	expired.Expiration = now
	prepare(expired, stamp(4), true, 0, true).Abort()

	keys := StorageKeys[string]{Edges: []EdgeKey[string]{EdgeKey[string](key)}}
	write := func(tx *EdgeAddTransaction[string, string], reject error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := tx.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
				return err
			}
			return reject
		})
	}
	failed := prepare(item, stamp(3), true, 1, true)
	rejected := errors.New("reject after row staging")
	if err := write(failed, rejected); !errors.Is(err, rejected) {
		t.Fatal(err)
	}
	failed.Abort()
	applied := prepare(item, stamp(3), true, 1, true)
	if err := write(applied, nil); err != nil {
		t.Fatal(err)
	}
	c.StoragePublished(keys)
	applied.Commit()
	duplicate := prepare(item, stamp(4), false, 1, true)
	if len(duplicate.stage.plans) != 0 {
		t.Fatal("duplicate hydrated a projected bucket")
	}
	duplicate.Abort()
	id := graphstore.SourceID{ContribID: item.ContribID}
	if _, present, err := rows.GetSource(view.Snapshot, view.Generation, key, id); err != nil || present {
		t.Fatalf("old read cut: present=%v err=%v", present, err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		entry, present, err := rows.GetSource(snap, gen, key, id)
		if err == nil && (!present || entry.Weight != 1 || entry.HLC != stamp(3)) {
			t.Fatalf("committed Source=%+v present=%v", entry, present)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	now = deadline
	tx = tryBatch(distinct)
	if tx == nil || !slices.Equal(tx.Result(), []EdgeAddOutcome{{Effective: 16, Accepted: true}, {Effective: 1 << 50, Accepted: true}}) {
		t.Fatal("batch reused a stale retained sum at its first Source deadline")
	}
	tx.Abort()
	newItem := item
	newItem.ContribID = ContribID{101}
	prepare(newItem, stamp(5), true, 1<<50, true).Abort()

	// A definite failure keeps a cold Source journal. Reads after the first
	// pending expiry must still combine the permanent pending Source exactly
	// once, including during the durable-commit-to-journal-release boundary.
	now = deadline.Add(-time.Minute)
	short, permanent := item, item
	short.ContribID, permanent.ContribID = ContribID{110}, ContribID{120}
	short.Weight, permanent.Weight = 4, 7
	short.Expiration = now.Add(time.Second)
	pending := tryBatch([]EdgeItem[string]{permanent, short})
	if pending == nil || !slices.Equal(pending.Result(), []EdgeAddOutcome{{Effective: 8, Accepted: true}, {Effective: 12, Accepted: true}}) {
		t.Fatal("could not stage the pending Sources")
	}
	if err := write(pending, rejected); !errors.Is(err, rejected) {
		t.Fatal(err)
	}
	if err := pending.RetainStoredEdgeAppend(true); err != nil {
		t.Fatal(err)
	}
	pending.Commit()
	pendingBucket := c.edges.bucket(key.Tail, key.Head)
	if !pendingBucket.cold || len(pendingBucket.values) != 0 || len(pendingBucket.changes) != 2 {
		t.Fatalf("pending Source journal is not bounded to the incoming Adds")
	}
	checkExpiry := func() {
		t.Helper()
		if weight, _, ok := pendingBucket.snapshotAt(short.Expiration, c.edges.edgeReader(key.Tail, key.Head).load); !ok || weight != 8 {
			t.Fatalf("weight at the pending Source deadline = %g, found %t", weight, ok)
		}
	}
	checkExpiry()
	checkMatch := func(want bool) {
		t.Helper()
		current, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		defer current.Close()
		if got, err := c.MatchesStorageGeneration(ctx, rows, current); err != nil || got != want {
			t.Fatalf("generation match = %t, %v; want %t", got, err, want)
		}
	}
	checkMatch(false)
	func() {
		target, err := db.BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		defer target.Abort()
		now = short.Expiration
		if err := c.WriteStorageGeneration(ctx, rows, target); err != nil {
			t.Fatal(err)
		}
		err = target.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
			entry := graphstore.EdgeEntry[string]{Key: key, Edge: graphstore.Edge{HLC: stamp(1)}}
			summary, err := rows.LiveSourceSummary(ctx, staged, entry, now.Add(-time.Nanosecond), true)
			if err == nil && (summary.Count != 5 || summary.Weight != 12) {
				t.Fatalf("hidden generation omitted retained pending Sources: %+v", summary)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}()
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return c.StoreRows(ctx, rows, snap, w, gen, keys)
	}); err != nil {
		t.Fatal(err)
	}
	checkExpiry()
	checkMatch(true)
	pendingID := graphstore.SourceID{ContribID: permanent.ContribID}
	expected := pendingBucket.changes[pendingID]
	wrong := expected
	wrong.source.Weight++
	pendingBucket.changes[pendingID] = wrong
	checkMatch(false)
	pendingBucket.changes[pendingID] = expected
	c.StoragePublished(keys)
	if _, pending := pendingBucket.reader.(*pendingStoredEdgeReader[string, string]); pending || len(pendingBucket.changes) != 0 {
		t.Fatal("committed repair retained the pending Sources in RAM")
	}
	checkExpiry()

	// Replace a retained expired identity at its original canonical rank and
	// drop the other expired row through append-only repair. Neither operation
	// needs a materialized prior bucket or a list of expired identities.
	now = deadline
	replacement := item
	replacement.ContribID, replacement.Weight = ContribID{50}, -(1 << 50)
	failed = prepare(replacement, stamp(3), true, 8, true)
	if err := write(failed, rejected); !errors.Is(err, rejected) {
		t.Fatal(err)
	}
	if err := failed.RetainStoredEdgeAppend(true); err != nil {
		t.Fatal(err)
	}
	failed.Commit()
	pendingBucket = c.edges.bucket(key.Tail, key.Head)
	if !pendingBucket.cold || len(pendingBucket.values) != 0 || len(pendingBucket.changes) != 1 {
		t.Fatal("expired-row WAL debt retained more than its replacement")
	}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return c.StoreRows(ctx, rows, snap, w, gen, keys)
	}); err != nil {
		t.Fatal(err)
	}
	c.StoragePublished(keys)
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		old, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{ContribID: replacement.ContribID})
		if err != nil || !found || old.Weight != replacement.Weight || !old.Expiration.IsZero() || old.HLC != stamp(3) {
			t.Fatalf("expired identity replacement = %+v, found %t, err %v", old, found, err)
		}
		if _, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{ContribID: short.ContribID}); err != nil || found {
			t.Fatalf("expired unrelated Source retained = %t, err %v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, _, found := c.edges.getDetailAt(key.Tail, key.Head, now); !found || got != 8 {
		t.Fatalf("repaired replacement weight = %g, found %t", got, found)
	}
}

func TestPendingStoredEdgeAddDuplicateLeavesOriginalOwnerCold(t *testing.T) {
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
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{key}}
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	now := time.Unix(100, 0)
	deadline := now.Add(time.Minute)
	const large = 1 << 30
	const suffix = 512
	reset := graphstore.Source{Weight: large, HLC: stamp(1)}
	opposite := graphstore.Source{Weight: -large, HLC: stamp(3)}
	oppositeID := graphstore.SourceID{ContribID: ContribID{1}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for i := range suffix {
			id := graphstore.SourceID{ContribID: ContribID{2, byte(i >> 8), byte(i)}}
			source := graphstore.Source{Weight: 1, HLC: stamp(4)}
			if i == 0 {
				source.Expiration = deadline
			}
			if err := rows.ReplaceSource(w, gen, key, id, nil, &source); err != nil {
				return err
			}
		}
		return errors.Join(
			putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp(1)}, reset),
			rows.ReplaceSource(w, gen, key, oppositeID, nil, &opposite),
			rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{}),
			rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	pin, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pin.Close() }()
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := c.RestoreStorage(ctx, rows, pin); err != nil {
		t.Fatal(err)
	}
	item := EdgeItem[string]{Tail: key.Tail, Head: key.Head, ContribID: ContribID{3}, Weight: 1}
	id := graphstore.SourceID{ContribID: item.ContribID}
	tx, err := c.TryStoredEdgeAppend(ctx, []EdgeItem[string]{item}, stamp(2), nil)
	if err != nil || tx == nil {
		t.Fatalf("prepare original Add = %v, %v", tx, err)
	}
	defer tx.Abort()
	wantOwner := EdgeAddOutcome{Accepted: true, Effective: suffix}
	if got := tx.Result()[0]; got != wantOwner {
		t.Fatalf("original owner outcome = %+v, want %+v", got, wantOwner)
	}
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject owner WAL")}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		if err := tx.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
			return err
		}
		return rejected
	}); !errors.Is(err, rejected) {
		t.Fatalf("original owner append = %v", err)
	}
	if err := tx.RetainStoredEdgeAppend(true); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	bucket := c.edges.bucket(key.Tail, key.Head)
	pending, ok := bucket.reader.(*pendingStoredEdgeReader[string, string])
	if !ok || !bucket.cold || len(bucket.values) != 0 {
		t.Fatal("failed initial Add did not leave a cold journal")
	}

	duplicate := item
	duplicate.Weight = 5
	duplicate.Expiration = deadline
	got, err := c.TryPendingStoredEdgeAddDuplicate(ctx, duplicate, stamp(5))
	if err != nil || got == nil || got.Outcome.Accepted || math.Float32bits(got.Outcome.Effective) != math.Float32bits(wantOwner.Effective) ||
		!got.Rows.WALOnly() {
		t.Fatalf("proven duplicate = %+v/%v, want rejected with %g", got, err, wantOwner.Effective)
	}
	if bucket.reader != pending || cap(bucket.values) != 0 || len(bucket.changes) != 1 || !bucket.cold {
		t.Fatal("duplicate changed the owner journal or loaded committed Sources")
	}
	assertAbsent := func(view *graphstore.ReadView) {
		t.Helper()
		if _, found, err := rows.GetSource(view.Snapshot, view.Generation, key, id); err != nil || found {
			t.Fatalf("owner Source escaped its publication: %t/%v", found, err)
		}
	}
	assertAbsent(pin)
	active, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	assertAbsent(active)
	if err := active.Close(); err != nil {
		t.Fatal(err)
	}

	other := duplicate
	other.ContribID = ContribID{4}
	if got, err := c.TryPendingStoredEdgeAddDuplicate(ctx, other, stamp(5)); got != nil || err != nil {
		t.Fatalf("distinct Add = %+v/%v, want fallback", got, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := c.TryPendingStoredEdgeAddDuplicate(canceled, duplicate, stamp(5)); got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled duplicate = %+v/%v", got, err)
	}
	beforeDeadline := now
	now = deadline
	if got, err := c.TryPendingStoredEdgeAddDuplicate(ctx, duplicate, stamp(5)); got != nil || err != nil {
		t.Fatalf("duplicate after a Source deadline = %+v/%v, want fallback", got, err)
	}
	now = beforeDeadline
	// The summary cannot certify the exact preimage if a different row
	// changed in the same generation. A service-only commit is sufficient
	// to invalidate that proof without changing the data under test.
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		w.Put(append(graphstore.ServicePrefix(gen), 0xfe), []byte("another revision"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := c.TryPendingStoredEdgeAddDuplicate(ctx, duplicate, stamp(5)); got != nil || err != nil {
		t.Fatalf("duplicate across revision = %+v/%v, want fallback", got, err)
	}
	now = deadline
	if got := c.AddEdgesWithExpirationContribHLC([]EdgeItem[string]{duplicate}, stamp(5)); !slices.Equal(got, EdgeAddOutcomes{{Effective: suffix - 1}}) {
		t.Fatalf("existing fallback after expiration = %+v", got)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return c.StoreRows(ctx, rows, snap, w, gen, keys)
	}); err != nil {
		t.Fatal(err)
	}
	c.StoragePublished(keys)
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		row, found, err := rows.GetSource(snap, gen, key, id)
		want := graphstore.Source{Weight: item.Weight, HLC: stamp(2)}
		if err != nil || !found || !row.Equal(want) {
			t.Fatalf("owner repair Source = %+v/%t/%v, want %+v", row, found, err, want)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertAbsent(pin)
}

func TestStoredNewEdgeAddsKeepAbsentHeaderAndPendingSourcesSeparate(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(100, 0)
	stamp := hlc.Timestamp{WallNs: 3}
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(rows.PutVertex(w, gen, "a", graphstore.Vertex[string]{}),
			rows.PutVertex(w, gen, "b", graphstore.Vertex[string]{}), rows.MarkSourceOrder(w, gen))
	}); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := c.RestoreStorage(ctx, rows, view); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	empty := graphstore.EdgeKey[string]{Tail: "b", Head: "a"}
	items := []EdgeItem[string]{
		{Tail: key.Tail, Head: key.Head, ContribID: ContribID{9}, Weight: 5, Expiration: now.Add(time.Second)},
		{Tail: empty.Tail, Head: empty.Head, ContribID: ContribID{8}, Weight: 1, Expiration: now},
		{Tail: key.Tail, Head: key.Head, ContribID: ContribID{7}, Weight: 2},
	}
	tx, err := c.TryStoredEdgeAppend(ctx, items, stamp, &WriteAdmission{RequireLiveEndpoints: true})
	if err != nil || tx == nil {
		t.Fatalf("stage new Edges = %v, %v", tx, err)
	}
	defer tx.Abort()
	if got := tx.Result(); !slices.Equal(got, []EdgeAddOutcome{
		{Effective: 5, Accepted: true}, {Accepted: true}, {Effective: 7, Accepted: true},
	}) {
		t.Fatalf("new Edge outcomes = %v", got)
	}
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{EdgeKey[string](key), EdgeKey[string](empty)}}
	rejected := errors.New("before new Edge publication")
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		if err := tx.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
			return err
		}
		return rejected
	}); !errors.Is(err, rejected) {
		t.Fatal(err)
	}
	if err := tx.RetainStoredEdgeAppend(true); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	for _, pendingKey := range []graphstore.EdgeKey[string]{key, empty} {
		bucket := c.edges.bucket(pendingKey.Tail, pendingKey.Head)
		pending := bucket.reader.(*pendingStoredEdgeReader[string, string])
		pending.generation = view.Generation + 100
	}
	now = items[0].Expiration
	if got, _, live := c.edges.bucket(key.Tail, key.Head).snapshotAt(now, c.edges.edgeReader(key.Tail, key.Head).load); got != 2 || !live {
		t.Fatalf("pending Edge at first Source deadline = %v, %t", got, live)
	}
	func() {
		target, err := db.BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		defer target.Abort()
		if err := c.WriteStorageGeneration(ctx, rows, target); err != nil {
			t.Fatal(err)
		}
		if err := target.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
			summary, err := rows.LiveSourceSummary(ctx, staged, graphstore.EdgeEntry[string]{Key: key}, now, true)
			if err == nil && (summary.Count != 1 || summary.Weight != 2) {
				t.Fatalf("hidden generation lost pending new Edge: %+v", summary)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}()
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return c.StoreRows(ctx, rows, snap, w, gen, keys)
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := c.edges.edgeReader(key.Tail, key.Head).load().summaryAt(now); err != nil || got.Count != 1 || got.Weight != 2 {
		t.Fatalf("committed new Edge still carrying its journal = %+v, %v", got, err)
	}
	c.StoragePublished(keys)
	if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, key); err != nil || found {
		t.Fatalf("old pinned view found repaired key = %t, %v", found, err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		if degree, err := rows.GetTopologyDegree(snap, gen, key.Tail); err != nil || degree.Out != 1 || degree.In != 1 {
			t.Fatalf("repaired new Edge topology = %+v, %v", degree, err)
		}
		if _, found, err := rows.GetEdge(snap, gen, empty); err != nil || !found {
			t.Fatalf("accepted-born-expired Edge header missing = %t, %v", found, err)
		}
		if _, found, err := rows.GetSource(snap, gen, empty, graphstore.SourceID{ContribID: items[1].ContribID}); err != nil || found {
			t.Fatalf("accepted-born-expired Source was retained = %t, %v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// BenchmarkStoredSingleAdd measures planning and staging against the same
// committed bucket. Abort leaves that cut intact for the next iteration.
func BenchmarkStoredSingleAdd(b *testing.B) {
	for _, count := range []int{8, 1024} {
		b.Run(fmt.Sprintf("existing=%d", count), func(b *testing.B) {
			ctx := b.Context()
			db, err := graphstore.Open(ctx, b.TempDir(), hlc.NodeID{1})
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				if err := db.Close(); err != nil {
					b.Error(err)
				}
			})
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				b.Fatal(err)
			}
			key := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
			stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				if err := putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp(1)}, graphstore.Source{Weight: 3, HLC: stamp(1)}); err != nil {
					return err
				}
				for i := range count {
					var id graphstore.SourceID
					binary.BigEndian.PutUint32(id.ContribID[20:], uint32(i+1))
					if err := rows.ReplaceSource(w, gen, key, id, nil, &graphstore.Source{Weight: 1, HLC: stamp(int64(i + 3))}); err != nil {
						return err
					}
				}
				return errors.Join(rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{}),
					rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{}), rows.MarkSourceOrder(w, gen))
			}); err != nil {
				b.Fatal(err)
			}
			view, err := db.Read()
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				if err := view.Close(); err != nil {
					b.Error(err)
				}
			})
			c := NewGraphCacheWithStaging[string, string](time.Hour)
			if err := c.RestoreStorage(ctx, rows, view); err != nil {
				b.Fatal(err)
			}
			item := []EdgeItem[string]{{Tail: key.Tail, Head: key.Head, Weight: 2, ContribID: ContribID{0x90}}}
			keys := StorageKeys[string]{Edges: []EdgeKey[string]{EdgeKey[string](key)}}
			stage := func(b *testing.B, tx *EdgeAddTransaction[string, string], err error) {
				b.Helper()
				if err != nil {
					b.Fatal(err)
				}
				var batch tarp.WriteBatch
				if err := tx.StoreRows(ctx, rows, view.Snapshot, &batch, view.Generation, keys); err != nil {
					b.Fatal(err)
				}
				tx.Abort()
			}
			for _, tc := range []struct {
				name string
				at   int64
			}{{"append", int64(count + 3)}, {"middle", int64(count/2 + 3)}} {
				b.Run(tc.name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						tx, err := c.BeginStoredEdgeAdd(ctx, item, stamp(tc.at), nil)
						stage(b, tx, err)
					}
				})
			}
			items := []EdgeItem[string]{item[0], item[0], item[0]}
			items[1].ContribID[0], items[2].ContribID[0] = 0x70, 0x80
			middle := stamp(int64(count/2 + 3))
			b.Run("interleaved/stream", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					tx, err := c.BeginStoredEdgeAdd(ctx, items, middle, nil)
					stage(b, tx, err)
				}
			})
			b.Run("interleaved/resident", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					tx, err := c.BeginReplicatedEdgeAdd(items, middle)
					stage(b, tx, err)
				}
			})
		})
	}
}

func TestStoredBornExpiredAppendRejectsEndpointPayloadDrift(t *testing.T) {
	existing := graphstore.EdgeKey[string]{Tail: "a", Head: "c"}
	newOnSharedHead := graphstore.EdgeKey[string]{Tail: "b", Head: "d"}
	for _, tc := range []struct {
		name                                   string
		second                                 graphstore.EdgeKey[string]
		liveFirst, receipt, declinesSharedHead bool
		sharedHeadTTL                          time.Duration
	}{
		{name: "one bucket"},
		{name: "endpoint only first", second: existing},
		{name: "live append first", second: existing, liveFirst: true},
		{name: "Receipt attachment only drift after live append", second: existing, liveFirst: true, receipt: true},
		{name: "new Edge uses permanent head", second: newOnSharedHead},
		{name: "Receipt new Edge first uses permanent head", second: newOnSharedHead, liveFirst: true, receipt: true},
		{name: "new Edge uses live finite head", second: newOnSharedHead, sharedHeadTTL: 2 * time.Minute},
		{name: "Receipt new Edge first uses live finite head", second: newOnSharedHead, liveFirst: true, receipt: true, sharedHeadTTL: 2 * time.Minute},
		{name: "new Source outlives finite head", second: newOnSharedHead, sharedHeadTTL: time.Second, declinesSharedHead: true},
		{name: "new Edge revives elapsed head", second: newOnSharedHead, sharedHeadTTL: -time.Second},
		{name: "Receipt new Edge first revives elapsed head", second: newOnSharedHead, liveFirst: true, receipt: true, sharedHeadTTL: -time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkStoredBornExpiredAppendPayloadDrift(t, tc.second, tc.liveFirst, tc.receipt, tc.sharedHeadTTL, tc.declinesSharedHead)
		})
	}
}

func checkStoredBornExpiredAppendPayloadDrift(t *testing.T, second graphstore.EdgeKey[string], liveFirst, receipt bool,
	sharedHeadTTL time.Duration, declinesSharedHead bool,
) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	deadline := now.Add(time.Hour)
	before := graphstore.Vertex[string]{Value: "original", HLC: hlc.Timestamp{WallNs: 1}, Expiration: deadline}
	shared := second != (graphstore.EdgeKey[string]{})
	newHeader := second.Tail == "b"
	headBefore := graphstore.Vertex[string]{Value: "retained", HLC: before.HLC}
	if sharedHeadTTL != 0 {
		headBefore.Expiration = deadline.Add(sharedHeadTTL)
	}
	_, db, rows := newStoredEdgeReadTestGraph(t, deadline, func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, key graphstore.EdgeKey[string]) error {
		if err := rows.PutVertex(w, gen, key.Tail, before); err != nil || !shared {
			return err
		}
		if newHeader {
			return rows.PutVertex(w, gen, key.Head, headBefore)
		}
		return errors.Join(rows.PutVertex(w, gen, second.Head, graphstore.Vertex[string]{}),
			putTestResetEdge(rows, w, gen, second, graphstore.Edge{HLC: before.HLC}, graphstore.Source{HLC: before.HLC, Weight: 2}))
	})
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.RetainDanglingEdgeHistory()
	graph.applicationClock = func() time.Time { return now }
	if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
		t.Fatal(err)
	}
	restore := graph.RestoreGraphOnlyStorageWithConnectedOmission
	if receipt {
		restore = graph.RestoreReceiptStorageWithConnectedOmission
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return restore(ctx, rows, view) }); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageContributionTombstones(ctx),
		graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	if !graph.UsesSettledUnprojectedEdgeHeaders() {
		t.Fatal("fixture did not certify the omitted topology")
	}
	now = deadline
	item := EdgeItem[string]{Tail: "a", Head: "b", ContribID: ContribID{1}, Weight: 1, Expiration: deadline}
	items := []EdgeItem[string]{item}
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{{Tail: item.Tail, Head: item.Head}}}
	stamp := hlc.Timestamp{WallNs: 2}
	if shared {
		items = append(items, EdgeItem[string]{Tail: second.Tail, Head: second.Head, ContribID: ContribID{2}, Weight: 3, Expiration: deadline.Add(time.Minute)})
		keys.Edges = append(keys.Edges, EdgeKey[string](second))
		if liveFirst {
			items[0], items[1] = items[1], items[0]
		}
		if !receipt {
			if tx, err := graph.TryStoredEdgeAppendBesidePending(ctx, items, stamp, nil); err != nil || tx != nil {
				if tx != nil {
					tx.Abort()
				}
				t.Fatalf("scoped cut borrowed clean batch admission: %v/%v", tx, err)
			}
		}
	}
	if declinesSharedHead {
		for range 2 {
			if tx, err := graph.TryStoredEdgeAppend(ctx, items, stamp, nil); err != nil || tx != nil {
				if tx != nil {
					tx.Abort()
				}
				t.Fatalf("new incidence borrowed a finite endpoint that cannot remain unchanged: %v/%v", tx, err)
			}
			slices.Reverse(items)
		}
		return
	}
	tx, err := graph.TryStoredEdgeAppend(ctx, items, stamp, nil)
	if err != nil || tx == nil {
		t.Fatalf("stage born-expired Source: %v/%v", tx, err)
	}
	defer tx.Abort()
	checkWriter := func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return tx.StoreRows(ctx, rows, snap, w, gen, keys)
	}
	changeKey, changeBefore := item.Tail, before
	if newHeader {
		changeKey, changeBefore = item.Head, headBefore
	}
	readHeader := func() graphstore.VertexHeader {
		t.Helper()
		var result graphstore.VertexHeader
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			header, present, err := rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, changeKey)
			if err != nil || !present {
				t.Fatalf("selected endpoint header = %+v/%t/%v", header, present, err)
			}
			result = header
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	var header graphstore.VertexHeader
	if receipt {
		header = readHeader()
	}
	if receipt || newHeader {
		want := EdgeAddOutcomes{{Accepted: true, Effective: 1 << 24}, {Accepted: true, Effective: 5}}
		if newHeader {
			want[1].Effective = 3
		}
		if liveFirst {
			slices.Reverse(want)
		}
		if got := tx.Result(); !slices.Equal(got, want) {
			t.Fatalf("mixed outcomes = %+v, want %+v", got, want)
		}
		withheld := errors.New("withhold validated batch")
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := checkWriter(gen, snap, w); err != nil {
				return err
			}
			return withheld
		}); !errors.Is(err, withheld) {
			t.Fatalf("valid shared endpoint did not reach the end of the row writer: %v", err)
		}
	}
	changed := changeBefore
	changed.Value = "modified"
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if receipt {
			return rows.PutVertex(&corruptVertexRowWriter{Writer: w, corruptAt: 1, sameWidth: true}, gen, changeKey, changeBefore)
		}
		return rows.PutVertex(w, gen, changeKey, changed)
	}); err != nil {
		t.Fatal(err)
	}
	if receipt && readHeader() != header {
		t.Fatal("attachment-only drift changed its header")
	}
	revision := db.CommittedRevision()
	err = db.UpdateRows(ctx, checkWriter)
	if !errors.Is(err, ErrStoredVertexWriterPreimage) || !errors.Is(err, graphstore.ErrInvalidRow) || db.CommittedRevision() != revision {
		t.Fatalf("payload-only drift authorized endpoint replacement: %v", err)
	}
}

func TestStoredEdgeAppendUsesSelectedImplicitEndpointPreimages(t *testing.T) {
	for _, mode := range []string{"revival", "no-create", "dirty", "changed-before-WAL"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			now := time.Unix(100, 0).UTC()
			deadline := now.Add(time.Second)
			stamp := hlc.Timestamp{WallNs: 3}
			original := graphstore.Vertex[string]{Value: "before", HLC: stamp, Expiration: deadline}
			originalZero := graphstore.Vertex[string]{Value: "clockless", Expiration: deadline}
			db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(rows.PutVertex(w, g, "a", original), rows.PutVertex(w, g, "b", originalZero), rows.MarkSourceOrder(w, g))
			}); err != nil {
				t.Fatal(err)
			}
			graph := NewGraphCacheWithStaging[string, string](0)
			graph.applicationClock = func() time.Time { return now }
			originalCut, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := originalCut.Close(); err != nil {
					t.Error(err)
				}
			}()
			if err := graph.RestoreStorageForServing(ctx, rows, originalCut); err != nil {
				t.Fatal(err)
			}
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			now = deadline
			firstTTL, secondTTL := now.Add(time.Minute), now.Add(2*time.Minute)
			add := EdgeItem[string]{Tail: "a", Head: "b", ContribID: ContribID{1}, Weight: 2, Expiration: firstTTL}
			second := EdgeItem[string]{Tail: "a", Head: "c", ContribID: ContribID{2}, Weight: 3, Expiration: secondTTL}
			loop := EdgeItem[string]{Tail: "c", Head: "c", ContribID: ContribID{3}, Weight: 5}
			items := []EdgeItem[string]{add, second, loop}
			keys := StorageKeys[string]{Edges: []EdgeKey[string]{{Tail: "a", Head: "b"}, {Tail: "a", Head: "c"}, {Tail: "c", Head: "c"}}}
			if tx, err := graph.TryStoredEdgeAppend(ctx, items, hlc.Timestamp{WallNs: 5}, &WriteAdmission{RequireLiveEndpoints: true}); !errors.Is(err, ErrEdgeEndpointNotLive) || tx != nil || graph.StorageError() != nil {
				t.Fatalf("protected liveness at the same expiry sample = %v/%v, storage %v", tx, err, graph.StorageError())
			}
			if mode == "dirty" {
				pendingStamp := hlc.Timestamp{WallNs: 4}
				if !graph.PutVertexWithExpirationHLC("a", "pending", secondTTL, pendingStamp) {
					t.Fatal("could not prepare an applied warm owner")
				}
				if got, err := graph.TryStoredEdgeAppend(ctx, items, hlc.Timestamp{WallNs: 5}, nil); err != nil || got != nil {
					t.Fatalf("clean planner crossed a warm owner: %v/%v", got, err)
				}
				if got, err := graph.BeginStoredEdgeAdd(ctx, items, hlc.Timestamp{WallNs: 5}, nil); !errors.Is(err, graphstore.ErrGenerationChanged) || got != nil {
					t.Fatalf("committed planner crossed a warm owner: %v/%v", got, err)
				}
				value, expiration, present, cold := graph.vertices.PeekResident("a")
				if !present || cold || value != "pending" || !expiration.Equal(secondTTL) ||
					graph.vertexHLC["a"] != pendingStamp || graph.EdgeCount() != 0 || graph.StorageError() != nil {
					t.Fatal("declining the clean attempt modified the warm owner or graph")
				}
				return
			}
			if mode == "no-create" {
				items = items[:1]
				items[0].NoEndpointCreation = true
				keys.Edges = keys.Edges[:1]
				keys.SkipImplicitVertices = true
			}
			tx, err := graph.TryStoredEdgeAppend(ctx, items, hlc.Timestamp{WallNs: 5}, nil)
			if err != nil || tx == nil {
				t.Fatalf("stage = %v/%v", tx, err)
			}
			defer tx.Abort()
			if got := tx.StorageApplicationTime(); !got.Equal(deadline) {
				t.Fatalf("application sample = %v, want %v", got, deadline)
			}
			if mode == "no-create" {
				if len(tx.stage.vertex.keys) != 0 {
					t.Fatalf("protected replication planned endpoint changes: %v", tx.stage.vertex.keys)
				}
			} else {
				if got := tx.stage.storedAppend.endpointPreimages["a"]; !got.present || got.meta.HLC != stamp || !got.meta.Expiration.Equal(deadline) {
					t.Fatalf("wrong selected endpoint preimage: %+v", got)
				}
				if graph.vertexHLC["a"] != stamp || len(graph.vertexHLC) != 1 || len(tx.stage.vertex.keys) != 3 {
					t.Fatalf("stage used wrong endpoint clocks or slots: %+v/%v", graph.vertexHLC, tx.stage.vertex.keys)
				}
			}
			changed := original
			if mode == "revival" {
				// An unrelated service commit can advance the revision
				// between planning and the ordinary graph WAL writer.
				if err := db.Update(func(g uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error {
					w.Put(append(graphstore.ServicePrefix(g), 'R'), []byte("unrelated"))
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "changed-before-WAL" {
				changed.HLC = hlc.Timestamp{WallNs: 4} // Same deadline, a different committed watermark.
				if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.PutVertex(w, g, "a", changed)
				}); err != nil {
					t.Fatal(err)
				}
			}
			err = db.UpdateRows(ctx, func(g uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				return tx.StoreRows(ctx, rows, snap, w, g, keys)
			})
			if mode == "changed-before-WAL" {
				if !errors.Is(err, graphstore.ErrInvalidRow) || !errors.Is(graph.StorageError(), graphstore.ErrInvalidRow) {
					t.Fatalf("stale endpoint preimage was not fenced: %v/%v", err, graph.StorageError())
				}
				tx.Abort()
			} else {
				if err != nil {
					t.Fatal(err)
				}
				tx.StorageVerticesPublished(keys)
				tx.Commit()
				if graph.VertexHLCCount() != 0 {
					t.Fatal("an exact Vertex commit did not release the restored watermark")
				}
			}
			checkVertex := func(view *graphstore.ReadView, key string, want graphstore.Vertex[string], exists bool) {
				t.Helper()
				got, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
				if err != nil || found != exists || got.Value != want.Value || got.HLC != want.HLC || !got.Expiration.Equal(want.Expiration) {
					t.Fatalf("%q = %+v/%t/%v, want %+v/%t", key, got, found, err, want, exists)
				}
			}
			checkVertex(originalCut, "a", original, true)
			checkVertex(originalCut, "b", originalZero, true)
			checkVertex(originalCut, "c", graphstore.Vertex[string]{}, false)
			if err := db.WithReadView(func(active *graphstore.ReadView) error {
				key := graphstore.EdgeKey[string](keys.Edges[0])
				_, edgeFound, err := rows.GetEdge(active.Snapshot, active.Generation, key)
				if err != nil || edgeFound != (mode != "changed-before-WAL") {
					t.Fatalf("Edge published on wrong cut: %t/%v", edgeFound, err)
				}
				source, sourceFound, err := rows.GetSource(active.Snapshot, active.Generation, key, graphstore.SourceID{ContribID: add.ContribID})
				wantSource := graphstore.Source{HLC: hlc.Timestamp{WallNs: 5}, Weight: add.Weight, Expiration: firstTTL}
				if err != nil || sourceFound != edgeFound || sourceFound && !source.Equal(wantSource) {
					t.Fatalf("Source published on wrong cut: %+v/%t/%v", source, sourceFound, err)
				}
				if mode == "revival" {
					checkVertex(active, "a", graphstore.Vertex[string]{HLC: stamp, Expiration: firstTTL}, true)
					checkVertex(active, "b", graphstore.Vertex[string]{Expiration: firstTTL}, true)
					checkVertex(active, "c", graphstore.Vertex[string]{Expiration: secondTTL}, true)
				} else {
					checkVertex(active, "a", changed, true)
					checkVertex(active, "b", originalZero, true)
					checkVertex(active, "c", graphstore.Vertex[string]{}, false)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStoredFirstEdgeCertifiesMissingEndpoint(t *testing.T) {
	for _, scope := range []string{"implicit", "protected"} {
		for _, state := range []string{"absent", "unprojected"} {
			t.Run(scope+"/"+state, func(t *testing.T) {
				ctx := t.Context()
				now := time.Unix(100, 0).UTC()
				deadline := now.Add(time.Hour)
				stamp := hlc.Timestamp{WallNs: 3}
				key := graphstore.EdgeKey[string]{Tail: "existing", Head: "other"}
				original := graphstore.Vertex[string]{Value: "original", HLC: stamp, Expiration: deadline}
				db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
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
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return errors.Join(rows.PutVertex(w, gen, key.Tail, original), rows.MarkSourceOrder(w, gen))
				}); err != nil {
					t.Fatal(err)
				}
				old, err := db.Read()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := old.Close(); err != nil {
						t.Error(err)
					}
				})
				c := NewGraphCacheWithStaging[string, string](time.Hour)
				c.RetainDanglingEdgeHistory()
				c.applicationClock = func() time.Time { return now }
				if err := c.RestoreStorageForServing(ctx, rows, old); err != nil {
					t.Fatal(err)
				}
				if err := c.CompleteStorageRecovery(ctx); err != nil {
					t.Fatal(err)
				}
				foreign := graphstore.Vertex[string]{Value: "unprojected", HLC: stamp, Expiration: deadline}
				if state == "unprojected" {
					if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
						return rows.PutVertex(w, gen, key.Head, foreign)
					}); err != nil {
						t.Fatal(err)
					}
				}
				protected := scope == "protected"
				add := EdgeItem[string]{Tail: key.Tail, Head: key.Head, ContribID: ContribID{1}, Weight: 2,
					Expiration: deadline.Add(time.Minute), NoEndpointCreation: protected}
				addStamp := hlc.Timestamp{WallNs: 4}
				tx, err := c.TryStoredEdgeAppend(ctx, []EdgeItem[string]{add}, addStamp, nil)
				if tx != nil {
					defer tx.Abort()
				}
				if state == "unprojected" {
					if tx != nil || !errors.Is(err, graphstore.ErrInvalidRow) || !errors.Is(c.StorageError(), graphstore.ErrInvalidRow) {
						t.Fatalf("first Edge did not refuse the unprojected Vertex: %v/%v (storage %v)", tx, err, c.StorageError())
					}
					if c.EdgeCount() != 0 || c.VertexCount() != 1 {
						t.Fatal("refusal changed the applied counts")
					}
				} else {
					if err != nil || tx == nil || tx.Result()[0] != (EdgeAddOutcome{Accepted: true, Effective: 2}) {
						t.Fatalf("first Edge with a truly missing endpoint: %v/%v", tx, err)
					}
					keys := StorageKeys[string]{Edges: []EdgeKey[string]{EdgeKey[string](key)}, SkipImplicitVertices: protected}
					if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
						return tx.StoreRows(ctx, rows, snap, w, gen, keys)
					}); err != nil {
						t.Fatal(err)
					}
					tx.StorageVerticesPublished(keys)
					tx.Commit()
				}
				check := func(view *graphstore.ReadView, endpoint graphstore.Vertex[string], exists, edge bool) {
					t.Helper()
					if got, found, err := rows.GetVertex(view.Snapshot, view.Generation, key.Tail); err != nil || !found || got != original {
						t.Fatalf("original endpoint = %+v/%t/%v", got, found, err)
					}
					if got, found, err := rows.GetVertex(view.Snapshot, view.Generation, key.Head); err != nil || found != exists || got != endpoint {
						t.Fatalf("touched endpoint = %+v/%t/%v, want %+v/%t", got, found, err, endpoint, exists)
					}
					id := graphstore.SourceID{ContribID: add.ContribID}
					if got, found, err := rows.GetSource(view.Snapshot, view.Generation, key, id); err != nil || found != edge || found &&
						!got.Equal(graphstore.Source{Weight: add.Weight, Expiration: add.Expiration, HLC: addStamp}) {
						t.Fatalf("Source = %+v/%t/%v, want present=%t", got, found, err, edge)
					}
				}
				check(old, graphstore.Vertex[string]{}, false, false)
				if err := db.WithReadView(func(active *graphstore.ReadView) error {
					switch {
					case state == "unprojected":
						check(active, foreign, true, false)
					case protected:
						check(active, graphstore.Vertex[string]{}, false, true)
					default:
						check(active, graphstore.Vertex[string]{Expiration: add.Expiration}, true, true)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestFirstEdgeResolvesOmittedFiniteEndpoint(t *testing.T) {
	for _, lane := range []string{"stored", "staged", "create", "direct-add", "direct-put"} {
		t.Run(lane, func(t *testing.T) {
			for _, scenario := range []string{"protected-live", "protected-elapsed", "implicit-live", "implicit-elapsed"} {
				implicit := scenario == "implicit-live" || scenario == "implicit-elapsed"
				elapsed := scenario == "protected-elapsed" || scenario == "implicit-elapsed"
				if lane == "create" && implicit {
					continue
				}
				t.Run(scenario, func(t *testing.T) {
					testFirstEdgeResolvesOmittedFiniteEndpoint(t, lane, implicit, elapsed)
				})
			}
		})
	}
}

func testFirstEdgeResolvesOmittedFiniteEndpoint(t *testing.T, lane string, implicit, elapsed bool) {
	t.Helper()
	ctx := t.Context()
	path := t.TempDir()
	db, err := graphstore.Open(ctx, path, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0).UTC()
	key := EdgeKey[string]{Tail: "finite", Head: "permanent"}
	original := graphstore.Vertex[string]{
		Value: "durable payload", HLC: hlc.Timestamp{WallNs: 8}, Expiration: now.Add(time.Minute),
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return errors.Join(rows.PutVertex(writer, gen, key.Tail, original),
			rows.PutVertex(writer, gen, key.Head, graphstore.Vertex[string]{Value: "other"}))
	}); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.RetainDanglingEdgeHistory()
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return graph.RestoreStorageForServing(ctx, rows, view) }); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	graph.storage.omitsPermanentIsolatedVertices = true
	graph.storage.omitsFiniteIsolatedVertices = true
	if !graph.vertices.Detach(key.Tail) {
		t.Fatal("finite descriptor was not resident during startup")
	}
	if elapsed {
		now = original.Expiration // Test the exact deadline.
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	item := EdgeItem[string]{
		Tail: key.Tail, Head: key.Head, Weight: 3, ContribID: ContribID{1},
		Expiration: now.Add(10 * time.Minute), NoEndpointCreation: !implicit,
	}
	stamp := hlc.Timestamp{WallNs: 20}
	requireLive := &WriteAdmission{RequireLiveEndpoints: true}
	var admission *WriteAdmission
	if !implicit && !elapsed {
		admission = requireLive
	}
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{key}, SkipImplicitVertices: !implicit}
	want := original
	if implicit && elapsed {
		want.Value = ""
		want.Expiration = item.Expiration
	}
	readVertex := func(view *graphstore.ReadView, expected graphstore.Vertex[string], wantEdge bool) {
		t.Helper()
		got, found, err := rows.GetVertex(view.Snapshot, view.Generation, key.Tail)
		if err != nil || !found || got != expected {
			t.Fatalf("persisted endpoint = %+v/%t/%v, want %+v", got, found, err, expected)
		}
		_, found, err = rows.GetEdge(view.Snapshot, view.Generation, graphstore.EdgeKey[string](key))
		if err != nil || found != wantEdge {
			t.Fatalf("persisted edge present = %t/%v, want %t", found, err, wantEdge)
		}
	}
	checkSlot := func() {
		t.Helper()
		value, ttl, present, cold := graph.vertices.PeekResident(key.Tail)
		wantCold := want == original
		if !present || cold != wantCold || !ttl.Equal(want.Expiration) || !wantCold && value != want.Value {
			t.Fatalf("endpoint descriptor = %q/%v/%t/%t, want TTL=%v/cold=%t", value, ttl, present, cold, want.Expiration, wantCold)
		}
		if graph.vertexCountLocked() != 2 || graph.vertexCausalIdentityCount != 1 {
			t.Fatal("first Edge changed existing Vertex count or causal identity")
		}
		if !wantCold && graph.vertexHLC[key.Tail] != original.HLC {
			t.Fatal("implicit revival lost the acknowledged HLC")
		}
	}
	switch lane {
	case "create":
		item.ContribID = ContribID{}
		stage, err := graph.BeginEdgeCreate(t.Context(), []EdgeItem[string]{item}, stamp, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer stage.Abort()
		if elapsed {
			if got := stage.Result(); !slices.Equal(got, []CreateOutcome{CreateOutcomeEndpointNotLive}) {
				t.Fatalf("Create at deadline = %v", got)
			}
			if _, _, present, _ := graph.vertices.PeekResident(key.Tail); present || graph.edges.bucket(key.Tail, key.Head) != nil {
				t.Fatal("expired Create promoted an endpoint or installed an Edge")
			}
			stage.Abort()
			readVertex(old, original, false)
			return
		}
		if got := stage.Result(); !slices.Equal(got, []CreateOutcome{CreateOutcomeCreatedAndLive}) {
			t.Fatalf("first Create = %v", got)
		}
		checkSlot()
		stage.Abort()
	case "stored", "staged":
		begin := func(admission *WriteAdmission) (*EdgeAddTransaction[string, string], error) {
			if lane == "stored" {
				return graph.TryStoredEdgeAppend(ctx, []EdgeItem[string]{item}, stamp, admission)
			}
			return graph.BeginEdgeAdd([]EdgeItem[string]{item}, stamp, admission)
		}
		if !implicit && elapsed {
			stage, err := begin(requireLive)
			if stage != nil {
				stage.Abort()
			}
			if stage != nil || !errors.Is(err, ErrEdgeEndpointNotLive) || graph.StorageError() != nil {
				t.Fatalf("expected live endpoint refusal at equality, got %v/%v", stage, err)
			}
		}
		stage, err := begin(admission)
		if err != nil || stage == nil {
			t.Fatalf("first Add: %v/%v", stage, err)
		}
		defer stage.Abort()
		if got := stage.Result(); !slices.Equal(got, EdgeAddOutcomes{{Accepted: true, Effective: 3}}) {
			t.Fatalf("first Add = %v", got)
		}
		checkSlot()
		refused := errors.New("abort selection")
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
			if err := stage.StoreRows(ctx, rows, snap, writer, gen, keys); err != nil {
				return err
			}
			return refused
		}); !errors.Is(err, refused) {
			t.Fatalf("selection did not reach injected refusal: %v", err)
		}
		stage.Abort()
		if _, _, present, _ := graph.vertices.PeekResident(key.Tail); present || graph.VertexCount() != 2 || graph.EdgeCount() != 0 || len(graph.vertexHLC) != 0 {
			t.Fatal("aborting the first Edge did not restore the finite omission")
		}
		stage, err = begin(admission)
		if err != nil || stage == nil {
			t.Fatalf("retry first Add: %v/%v", stage, err)
		}
		defer stage.Abort()
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
			return stage.StoreRows(ctx, rows, snap, writer, gen, keys)
		}); err != nil {
			t.Fatal(err)
		}
		stage.StorageVerticesPublished(keys)
		stage.Commit()
	default:
		var revivals EdgeEndpointRevivals[string]
		if lane == "direct-put" {
			result, effects, err := graph.PutEdgesCapturingStorageEffects(t.Context(), []EdgeItem[string]{item}, stamp, admission, false)
			if err != nil || !slices.Equal(result, []PutOutcome{PutOutcomeAppliedAndLive}) {
				t.Fatalf("direct Put = %v/%v", result, err)
			}
			revivals = effects.EndpointRevivals
		} else {
			result, effects, err := graph.AddEdgesCapturingStorageEffects(ctx, []EdgeItem[string]{item}, stamp, admission)
			if err != nil || !slices.Equal(result, EdgeAddOutcomes{{Accepted: true, Effective: 3}}) {
				t.Fatalf("direct Add = %v/%v", result, err)
			}
			revivals = effects.EndpointRevivals
			keys.EdgeRemovals = effects.Floors
		}
		if want != original && len(revivals) != 1 {
			t.Fatalf("implicit revival proof = %v", revivals)
		}
		checkSlot()
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
			return graph.StoreRows(ctx, rows, snap, writer, gen, keys)
		}); err != nil {
			t.Fatal(err)
		}
	}
	readVertex(old, original, false)
	if lane == "create" {
		if _, _, present, _ := graph.vertices.PeekResident(key.Tail); present || graph.VertexCount() != 2 || graph.EdgeCount() != 0 {
			t.Fatal("aborting Create left an extra descriptor or changed counts")
		}
		return
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := graphstore.OpenExisting(ctx, path, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if err := reopened.WithReadView(func(view *graphstore.ReadView) error {
		readVertex(view, want, true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
