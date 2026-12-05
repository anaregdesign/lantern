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

func TestGraphFirstPutPromotesOnlyItsCertifiedEdges(t *testing.T) {
	testStoredPutOwnsOnlyItsCertifiedEdges(t, false)
}

func TestStagedPutPublishesOnlyItsCertifiedEdges(t *testing.T) {
	testStoredPutOwnsOnlyItsCertifiedEdges(t, true)
}

func testStoredPutOwnsOnlyItsCertifiedEdges(t *testing.T, staged bool) {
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
	at := time.Unix(600, 0).UTC()
	now := at
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	retained := EdgeKey[string]{Tail: "tail", Head: "retained"}
	terminal := EdgeKey[string]{Tail: "tail", Head: "terminal"}
	recreated := EdgeKey[string]{Tail: "tail", Head: "recreated"}
	superseded := EdgeKey[string]{Tail: "tail", Head: "superseded"}
	untouched := EdgeKey[string]{Tail: "tail", Head: "untouched"}
	created := EdgeKey[string]{Tail: "tail", Head: "created"}
	bornExpired := EdgeKey[string]{Tail: "tail", Head: "born-expired"}
	oldHeader := graphstore.Edge{HLC: stamp(2), LastOrdinal: 9}
	newer := graphstore.Source{HLC: stamp(9), Weight: 13}
	newerID := graphstore.SourceID{ContribID: ContribID{1}}
	endpoint := graphstore.Vertex[string]{Value: "old endpoint value", HLC: stamp(10), Expiration: at.Add(time.Minute)}
	physical := func(key EdgeKey[string]) graphstore.EdgeKey[string] { return graphstore.EdgeKey[string](key) }
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		for _, key := range []string{"tail", terminal.Head, recreated.Head, superseded.Head, untouched.Head, created.Head, bornExpired.Head} {
			if err := rows.PutVertex(writer, gen, key, graphstore.Vertex[string]{Value: key}); err != nil {
				return err
			}
		}
		for _, key := range []EdgeKey[string]{retained, terminal, recreated, superseded, untouched} {
			header := oldHeader
			if key == superseded {
				header.HLC = stamp(12)
			}
			if err := putTestResetEdge(rows, writer, gen, physical(key), header, graphstore.Source{HLC: header.HLC, Weight: 3}); err != nil {
				return err
			}
		}
		return errors.Join(
			rows.PutVertex(writer, gen, retained.Head, endpoint),
			rows.ReplaceSource(writer, gen, physical(retained), newerID, nil, &newer),
			rows.MarkSourceOrder(writer, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.RetainDanglingEdgeHistory()
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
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
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	prepareTestUnprojectedEdges(t, graph, old, retained, terminal, recreated, superseded, untouched)

	if staged {
		t.Run("absent barrier scope declines a live slot or selected pair", func(t *testing.T) {
			absent := EdgeItem[string]{Tail: bornExpired.Tail, Head: bornExpired.Head, CausalBarrier: true, NoEndpointCreation: true}
			for _, second := range []EdgeItem[string]{
				{Tail: terminal.Tail, Head: terminal.Head, CausalBarrier: true, NoEndpointCreation: true},
				{Tail: created.Tail, Head: created.Head, Weight: 17, NoEndpointCreation: true},
			} {
				tx, err := graph.BeginStoredPeerEdgeBarriersOnAbsentPairs(t.Context(), []EdgeItem[string]{absent, second}, stamp(11))
				tx.Abort()
				if err != nil || tx != nil {
					t.Fatalf("barrier-only stage accepted a mixed batch: %v/%v", tx, err)
				}
			}
			if db.CommittedRevision() != old.Revision || graph.StorageError() != nil {
				t.Fatal("scope refusal changed or fenced the selected cut")
			}
		})
	}

	item := func(key EdgeKey[string], weight float32, expiration time.Time) EdgeItem[string] {
		return EdgeItem[string]{Tail: key.Tail, Head: key.Head, Weight: weight, Expiration: expiration}
	}
	items := []EdgeItem[string]{
		item(retained, 0, at), item(created, 17, time.Time{}), item(superseded, 20, time.Time{}),
		item(retained, 7, time.Time{}), item(terminal, 0, at),
		item(recreated, 0, at), item(recreated, 27, time.Time{}), item(bornExpired, 0, at),
	}
	protected := slices.Clone(items)
	for i := range protected {
		protected[i].NoEndpointCreation = true
	}
	denied := &WriteAdmission{RequireLiveEndpoints: true}
	denied.DenyReduction(4, len(items))
	if staged {
		tx, err := graph.BeginStoredLocalEdgePuts(ctx, protected, stamp(5), denied)
		tx.Abort()
		if !errors.Is(err, ErrLifecycleEffectDenied) {
			t.Fatalf("protected lifecycle refusal = %v", err)
		}
	} else if _, _, err := graph.PutEdgesCapturingStorageEffectsOnCleanCut(ctx, protected, stamp(5), denied, true); !errors.Is(err, ErrLifecycleEffectDenied) {
		t.Fatalf("protected lifecycle refusal = %v", err)
	}
	if graph.EdgeCount() != 5 || graph.storage.unprojectedEdgeCount != 5 ||
		graph.edges.bucket(retained.Tail, retained.Head) != nil || graph.edges.bucket(created.Tail, created.Head) != nil ||
		graph.StorageError() != nil {
		t.Fatal("a refused Put changed the original occupancy or fault state")
	}

	now = endpoint.Expiration
	var tx *EdgeResetTransaction[string, string]
	var outcomes []PutOutcome
	var effects EdgePutStorageEffects[string]
	checkPrepared := func() {
		t.Helper()
		if graph.edges.count() != 0 || graph.storage.unprojectedEdgeCount != 5 ||
			graph.vertexHLC[retained.Head] != (hlc.Timestamp{}) || graph.vertices.HasAt(retained.Head, now) {
			t.Fatal("preparing the Put changed Edge occupancy or revived the endpoint before selection")
		}
	}
	if staged {
		tx, err = graph.BeginStoredLocalEdgePuts(ctx, items, stamp(5), nil)
		if err != nil || tx == nil {
			t.Fatalf("prepare ordered Put = %v/%v", tx, err)
		}
		defer tx.Abort()
		outcomes = tx.Result()
		if len(tx.owners) != 5 {
			t.Fatalf("prepared Put had %d owners, want 5 distinct accepted Edges", len(tx.owners))
		}
		checkPrepared()
	} else {
		outcomes, effects, err = graph.PutEdgesCapturingStorageEffectsOnCleanCut(ctx, items, stamp(5), nil, true)
		if err != nil {
			t.Fatal(err)
		}
		if graph.EdgeCount() != 5 || graph.storage.unprojectedEdgeCount != 2 ||
			graph.edges.bucket(retained.Tail, retained.Head) == nil || graph.edges.bucket(created.Tail, created.Head) == nil ||
			graph.edges.bucket(terminal.Tail, terminal.Head) != nil || graph.edges.bucket(superseded.Tail, superseded.Head) != nil ||
			graph.edges.bucket(untouched.Tail, untouched.Head) != nil || graph.edges.bucket(recreated.Tail, recreated.Head) == nil {
			t.Fatal("the pending Put did not move only its accepted Edge occupancy")
		}
		revived := effects.EndpointRevivals[retained.Head]
		if revived.stamp != endpoint.HLC || !revived.expiration.IsZero() {
			t.Fatalf("implicit revival lost the original endpoint clock: %+v", revived)
		}
	}
	want := []PutOutcome{
		PutOutcomeExpired, PutOutcomeAppliedAndLive, PutOutcomeSuperseded, PutOutcomeAppliedAndLive, PutOutcomeExpired,
		PutOutcomeExpired, PutOutcomeAppliedAndLive, PutOutcomeExpired,
	}
	if !slices.Equal(outcomes, want) {
		t.Fatalf("ordered Put = %v, want %v", outcomes, want)
	}
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{retained, created, terminal, recreated, bornExpired}, EdgeRemovals: effects.Removals}
	var writer StorageRowWriter[string, string] = graph
	if staged {
		writer = tx
	}
	write := func(refuse error) error {
		expected := graph.AppliedTombstoneWitnesses()
		published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := writer.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
				return err
			}
			return refuse
		}, nil, expected)
		if staged {
			checkPrepared()
		}
		if err != nil {
			return err
		}
		if staged {
			if err := tx.StorageEdgeResetsPublished(expected.Edge, published.Edge); err != nil {
				return err
			}
			tx.Commit()
			return nil
		}
		graph.StorageEdgeEndpointRevivalsPublished(keys, effects.EndpointRevivals)
		return graph.StorageEdgeWritePublished(expected.Edge, published.Edge, keys)
	}
	check := func(view *graphstore.ReadView, selected bool) error {
		t.Helper()
		header, found, err := rows.GetEdge(view.Snapshot, view.Generation, physical(retained))
		wantHeader, wantWeight := oldHeader, float32(3)
		if selected {
			wantHeader.HLC, wantWeight = stamp(5), 7
		}
		if err != nil || !found || header != wantHeader {
			t.Fatalf("retained header = %+v/%t/%v, want %+v", header, found, err, wantHeader)
		}
		reset, found, err := rows.GetSource(view.Snapshot, view.Generation, physical(retained), graphstore.SourceID{})
		if err != nil || !found || reset.Weight != wantWeight {
			t.Fatalf("retained Reset Source = %+v/%t/%v", reset, found, err)
		}
		source, found, err := rows.GetSource(view.Snapshot, view.Generation, physical(retained), newerID)
		if err != nil || !found || !source.Equal(newer) {
			t.Fatalf("retained newer Source = %+v/%t/%v", source, found, err)
		}
		recreatedHeader, found, err := rows.GetEdge(view.Snapshot, view.Generation, physical(recreated))
		wantRecreated := oldHeader
		if selected {
			wantRecreated = graphstore.Edge{HLC: stamp(5)}
		}
		if err != nil || !found || recreatedHeader != wantRecreated {
			t.Fatalf("recreated Edge = %+v/%t/%v, want %+v", recreatedHeader, found, err, wantRecreated)
		}
		for _, slot := range []struct {
			key     EdgeKey[string]
			present bool
		}{
			{terminal, !selected}, {created, selected}, {superseded, true}, {untouched, true}, {bornExpired, false},
		} {
			if err := checkStoredEdgeTopology(ctx, rows, view, physical(slot.key), slot.present); err != nil {
				return err
			}
		}
		floor, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), physical(bornExpired))
		if err != nil || (floor.Barrier == stamp(5)) != selected {
			t.Fatalf("new born-expired Edge floor = %+v/%v, selected=%t", floor, err, selected)
		}
		v, found, err := rows.GetVertex(view.Snapshot, view.Generation, retained.Head)
		wantVertex := endpoint
		if selected {
			wantVertex.Value, wantVertex.Expiration = "", time.Time{}
		}
		if err != nil || !found || v.Value != wantVertex.Value || v.HLC != wantVertex.HLC || !v.Expiration.Equal(wantVertex.Expiration) {
			t.Fatalf("endpoint = %+v/%t/%v, want %+v", v, found, err, wantVertex)
		}
		return nil
	}
	checkCurrent := func(selected bool) {
		t.Helper()
		if err := db.WithReadView(func(view *graphstore.ReadView) error { return check(view, selected) }); err != nil {
			t.Fatal(err)
		}
	}
	refused := errors.New("definite refusal of original mixed Put WAL")
	if err := write(refused); !errors.Is(err, refused) {
		t.Fatalf("original Put = %v", err)
	}
	checkCurrent(false)
	changeHeader := func(header graphstore.Edge) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.UpdateEdge(w, gen, physical(retained), header)
		}); err != nil {
			t.Fatal(err)
		}
	}
	drifted := oldHeader
	drifted.LastOrdinal++
	changeHeader(drifted)
	before := db.CommittedRevision()
	if err := write(nil); !errors.Is(err, graphstore.ErrInvalidRow) || db.CommittedRevision() != before {
		t.Fatalf("changed promoted predecessor selected an effect: %v", err)
	}
	changeHeader(oldHeader)
	if err := write(nil); err != nil {
		t.Fatalf("repair of original Put = %v", err)
	}
	if graph.EdgeCount() != 5 || graph.storage.unprojectedEdgeCount != 5 ||
		graph.edges.bucket(retained.Tail, retained.Head) != nil || graph.edges.bucket(created.Tail, created.Head) != nil ||
		graph.edges.bucket(recreated.Tail, recreated.Head) != nil || graph.edges.bucket(bornExpired.Tail, bornExpired.Head) != nil {
		t.Fatal("exact acknowledgement did not settle the retained Edges in durable custody")
	}
	checkCurrent(true)
	if err := check(old, false); err != nil {
		t.Fatal(err)
	}
}
