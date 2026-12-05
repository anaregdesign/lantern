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

func TestCertifiedReceiptOrdinaryEdgePutUsesOmittedFiniteEndpoint(t *testing.T) {
	t.Run("live", func(t *testing.T) { testCertifiedReceiptOrdinaryEdgePutUsesOmittedFiniteEndpoint(t, false) })
	t.Run("elapsed", func(t *testing.T) { testCertifiedReceiptOrdinaryEdgePutUsesOmittedFiniteEndpoint(t, true) })
}

func testCertifiedReceiptOrdinaryEdgePutUsesOmittedFiniteEndpoint(t *testing.T, elapsed bool) {
	t.Helper()
	ctx, now := t.Context(), time.Now().UTC()
	deadline := now.Add(time.Hour)
	prior := graphstore.Vertex[string]{Value: "previous", Expiration: deadline, HLC: hlc.Timestamp{WallNs: 1, NodeID: hlc.NodeID{1}}}
	_, db, rows := newStoredEdgeReadTestGraph(t, deadline, func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, key graphstore.EdgeKey[string]) error {
		return rows.PutVertex(w, gen, key.Tail, prior)
	})
	if err := errors.Join(rows.EnsureSourceOrder(ctx, db), rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
		t.Fatal(err)
	}
	applicationTime := now
	graph := recoverTestReceiptTopology(t, db, rows, func() time.Time { return applicationTime })
	if _, _, resident, _ := graph.vertices.PeekResident("a"); resident {
		t.Fatal("certified Receipt restore retained the finite connected descriptor")
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	item := EdgeItem[string]{Tail: "b", Head: "a", Weight: 7}
	key := EdgeKey[string]{Tail: item.Tail, Head: item.Head}
	stamp := hlc.Timestamp{WallNs: 2}
	wantDeadline, wantRevivals := deadline, 0
	if elapsed {
		applicationTime = deadline
		item.Expiration = deadline.Add(time.Hour)
		wantDeadline, wantRevivals = item.Expiration, 1
	}
	outcomes, effects, err := graph.PutEdgesCapturingStorageEffectsOnCleanCut(ctx, []EdgeItem[string]{item}, stamp, nil, true)
	if err != nil || !slices.Equal(outcomes, []PutOutcome{PutOutcomeAppliedAndLive}) || len(effects.EndpointRevivals) != wantRevivals {
		t.Fatalf("ordinary Receipt Edge Put = %v/%v, revivals %v", outcomes, err, effects.EndpointRevivals)
	}
	scope := StorageKeys[string]{Edges: []EdgeKey[string]{key}, EdgeRemovals: effects.Removals}
	expected := graph.AppliedTombstoneWitnesses()
	publish := func(refusal error) (graphstore.TombstoneWitnesses, error) {
		return db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
			if err := graph.StoreRows(ctx, rows, snap, writer, gen, scope); err != nil {
				return err
			}
			return refusal
		}, nil, expected)
	}
	refused := errors.New("ordinary Receipt Put WAL refused")
	if _, err := publish(refused); !errors.Is(err, refused) || db.CommittedRevision() != old.Revision {
		t.Fatalf("original Put refusal = %v, revision %d/%d", err, db.CommittedRevision(), old.Revision)
	}
	writeEndpoint := func(row graphstore.Vertex[string]) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.PutVertex(w, gen, "a", row)
		}); err != nil {
			t.Fatal(err)
		}
	}
	changed := prior
	changed.Value = "another payload"
	writeEndpoint(changed)
	if _, err := publish(nil); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("original Put accepted a different endpoint attachment: %v", err)
	}
	writeEndpoint(prior)
	published, err := publish(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.StorageEdgeWritePublished(expected.Edge, published.Edge, scope); err != nil {
		t.Fatal(err)
	}
	if elapsed {
		graph.StorageEdgeEndpointRevivalsPublished(scope, effects.EndpointRevivals)
	} else {
		graph.StoragePublished(scope)
	}
	if _, found, err := rows.GetEdge(old.Snapshot, old.Generation, graphstore.EdgeKey[string](key)); err != nil || found {
		t.Fatalf("prior pin acquired the new Edge: %t/%v", found, err)
	}
	if row, found, err := rows.GetVertex(old.Snapshot, old.Generation, "a"); err != nil || !found || row != prior {
		t.Fatalf("prior pin's finite endpoint = %+v/%t/%v", row, found, err)
	}
	wantVertex := prior
	if elapsed {
		wantVertex.Value, wantVertex.Expiration = "", wantDeadline
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		row, found, err := rows.GetVertex(view.Snapshot, view.Generation, "a")
		if err != nil || !found || row != wantVertex {
			t.Fatalf("selected finite endpoint = %+v/%t/%v", row, found, err)
		}
		source, found, err := rows.GetSource(view.Snapshot, view.Generation, graphstore.EdgeKey[string](key), graphstore.SourceID{})
		if err != nil || !found || source.HLC != stamp || source.Weight != item.Weight {
			t.Fatalf("selected original Reset Source = %+v/%t/%v", source, found, err)
		}
		return view.Rows().VerifyGraphMetadata(ctx)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCertifiedProtectedEdgePutUsesLogicalEndpoints(t *testing.T) {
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
	initial := hlc.Timestamp{WallNs: 1}
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	dangling := EdgeKey[string]{Tail: key.Head, Head: "missing"}
	tail := graphstore.Vertex[string]{Value: "tail value", HLC: initial}
	head := graphstore.Vertex[string]{Value: "head value", HLC: initial, Expiration: now.Add(time.Hour)}
	physical := graphstore.EdgeKey[string](key)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, key.Tail, tail),
			rows.PutVertex(w, gen, key.Head, head),
			putTestResetEdge(rows, w, gen, physical, graphstore.Edge{HLC: initial}, graphstore.Source{HLC: initial, Weight: 1}),
			putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string]{Tail: key.Tail, Head: key.Tail}, graphstore.Edge{HLC: initial}, graphstore.Source{HLC: initial, Weight: 2}),
			putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string]{Tail: key.Head, Head: key.Head}, graphstore.Edge{HLC: initial}, graphstore.Source{HLC: initial, Weight: 3}),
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
	if !graph.vertices.Detach(key.Tail) || !graph.vertices.Detach(key.Head) {
		t.Fatal("expected both connected Vertex slots to be present before the test omission")
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	checkNoSlots := func() {
		t.Helper()
		for _, endpoint := range []string{key.Tail, key.Head, dangling.Head} {
			if _, _, resident, _ := graph.vertices.PeekResident(endpoint); resident {
				t.Fatalf("protected Put installed a descriptor for %q", endpoint)
			}
		}
		if graph.vertexCountLocked() != 2 {
			t.Fatal("protected Put changed Vertex membership")
		}
	}
	live := EdgeItem[string]{Tail: key.Tail, Head: key.Head, Weight: 4, NoEndpointCreation: true}
	expired := live
	expired.Expiration = now
	last := live
	last.Weight = 7
	late := EdgeItem[string]{Tail: dangling.Tail, Head: dangling.Head, Weight: 9, NoEndpointCreation: true}
	stamp := hlc.Timestamp{WallNs: 2}
	requireLive := &WriteAdmission{RequireLiveEndpoints: true}
	if _, _, err := graph.PutEdgesCapturingStorageEffectsOnCleanCut(ctx, []EdgeItem[string]{live, late}, stamp, requireLive, true); !errors.Is(err, ErrEdgeEndpointNotLive) ||
		graph.StorageError() != nil {
		t.Fatalf("local batch used the missing endpoint or fenced storage: %v", err)
	}
	checkNoSlots()
	result, effects, err := graph.PutEdgesCapturingStorageEffectsOnCleanCut(ctx, []EdgeItem[string]{live, expired, last}, stamp, requireLive, true)
	if err != nil || !slices.Equal(result, []PutOutcome{PutOutcomeAppliedAndLive, PutOutcomeExpired, PutOutcomeAppliedAndLive}) ||
		len(effects.Removals.protectedEndpoints) != 2 || len(effects.EndpointRevivals) != 0 {
		t.Fatalf("ordered protected Puts = %v/%v, effects %+v", result, err, effects)
	}
	checkNoSlots()
	publish := func(edge EdgeKey[string], effects EdgePutStorageEffects[string], refuse error) error {
		t.Helper()
		scope := StorageKeys[string]{Edges: []EdgeKey[string]{edge}, SkipImplicitVertices: true, EdgeRemovals: effects.Removals}
		expected := graph.AppliedTombstoneWitnesses()
		published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
			if err := graph.StoreRows(ctx, rows, snap, writer, gen, scope); err != nil {
				return err
			}
			return refuse
		}, nil, expected)
		if err != nil {
			return err
		}
		if err := graph.StorageEdgeWritePublished(expected.Edge, published.Edge, scope); err != nil {
			return err
		}
		graph.StoragePublished(scope)
		return nil
	}
	readSource := func(view *graphstore.ReadView, edge EdgeKey[string], stamp hlc.Timestamp, weight float32) {
		t.Helper()
		source, found, err := rows.GetSource(view.Snapshot, view.Generation, graphstore.EdgeKey[string](edge), graphstore.SourceID{})
		if err != nil || !found || source.HLC != stamp || source.Weight != weight {
			t.Fatalf("Reset Source for %+v = %+v/%t/%v, want HLC %v weight %v", edge, source, found, err, stamp, weight)
		}
	}
	refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("selector refused Put")}
	if err := publish(key, effects, refused); !errors.Is(err, refused) {
		t.Fatalf("selection did not reach definite refusal: %v", err)
	}
	putHead := func(value graphstore.Vertex[string]) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.PutVertex(w, g, key.Head, value)
		}); err != nil {
			t.Fatal(err)
		}
	}
	changed := head
	changed.Expiration = head.Expiration.Add(time.Hour)
	putHead(changed)
	var opErr *tarp.OpError
	if err := publish(key, effects, nil); !errors.Is(err, graphstore.ErrGenerationChanged) ||
		!errors.As(err, &opErr) || opErr.Outcome != tarp.NotApplied || graph.StorageError() != nil {
		t.Fatalf("stale endpoint proof selected rows or fenced storage: %v", err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		readSource(view, key, initial, 1)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	putHead(head)
	now = head.Expiration
	if err := publish(key, effects, nil); err != nil {
		t.Fatal(err)
	}
	checkNoSlots()
	if _, _, err := graph.PutEdgesCapturingStorageEffectsOnCleanCut(ctx, []EdgeItem[string]{live}, hlc.Timestamp{WallNs: 3}, requireLive, true); !errors.Is(err, ErrEdgeEndpointNotLive) {
		t.Fatalf("local Put treated the endpoint as live at its deadline: %v", err)
	}
	lateStamp := hlc.Timestamp{WallNs: 3}
	result, effects, err = graph.PutEdgesCapturingStorageEffectsOnCleanCut(ctx, []EdgeItem[string]{late}, lateStamp, nil, false)
	if err != nil || !slices.Equal(result, []PutOutcome{PutOutcomeAppliedAndLive}) || len(effects.EndpointRevivals) != 0 {
		t.Fatalf("accepted late protected peer Put = %v/%v, effects %+v", result, err, effects)
	}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutVertex(w, g, dangling.Head, tail)
	}); err != nil {
		t.Fatal(err)
	}
	if err := publish(dangling, effects, nil); !errors.Is(err, graphstore.ErrGenerationChanged) ||
		!errors.As(err, &opErr) || opErr.Outcome != tarp.NotApplied {
		t.Fatalf("protected peer Put reused obsolete endpoint absence: %v", err)
	}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.DeleteVertex(w, g, dangling.Head)
	}); err != nil {
		t.Fatal(err)
	}
	if err := publish(dangling, effects, nil); err != nil {
		t.Fatal(err)
	}
	checkNoSlots()
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		readSource(view, key, stamp, last.Weight)
		readSource(view, dangling, lateStamp, late.Weight)
		for name, want := range map[string]graphstore.Vertex[string]{key.Tail: tail, key.Head: head} {
			if got, present, err := rows.GetVertex(view.Snapshot, view.Generation, name); err != nil || !present || got != want {
				t.Fatalf("protected Put changed %q = %+v/%t/%v", name, got, present, err)
			}
		}
		if _, present, err := rows.GetVertex(view.Snapshot, view.Generation, dangling.Head); err != nil || present {
			t.Fatalf("protected peer Put created the missing endpoint = %t/%v", present, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	readSource(old, key, initial, 1)
	if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, graphstore.EdgeKey[string](dangling)); err != nil {
		t.Fatalf("old pin observed the late peer Put: %v", err)
	}
	graph.storage.vertexD4.Store(nil)
	if _, _, err := graph.PutEdgesCapturingStorageEffectsOnCleanCut(ctx, []EdgeItem[string]{late}, hlc.Timestamp{WallNs: 4}, nil, false); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("protected Put applied without a certified Vertex cut: %v", err)
	}
}

func TestStoredEdgePutsOwnMixedDistinctBatch(t *testing.T) {
	t.Run("local", func(t *testing.T) { testStoredMixedEdgePuts(t, true) })
	t.Run("peer", func(t *testing.T) { testStoredMixedEdgePuts(t, false) })
}

func testStoredMixedEdgePuts(t *testing.T, local bool) {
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
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	now := time.Unix(300, 0).UTC()
	vertex := graphstore.Vertex[string]{Value: "endpoint", HLC: stamp(11), Expiration: now.Add(time.Hour)}
	keys := []graphstore.EdgeKey[string]{
		{Tail: "tail", Head: "unprojected"},
		{Tail: "tail", Head: "superseded"},
		{Tail: "tail", Head: "projected"},
		{Tail: "tail", Head: "expired"},
	}
	headers := []graphstore.Edge{{LastOrdinal: 17}, {HLC: stamp(8), LastOrdinal: 21}, {LastOrdinal: 25}, {HLC: stamp(2), LastOrdinal: 31}}
	pending := []EdgeItem[string]{
		{Tail: keys[0].Tail, Head: keys[0].Head, Weight: 10, NoEndpointCreation: true},
		{Tail: keys[1].Tail, Head: keys[1].Head, Weight: 20, NoEndpointCreation: true},
		{Tail: keys[2].Tail, Head: keys[2].Head, Weight: 30, NoEndpointCreation: true},
		{Tail: keys[3].Tail, Head: keys[3].Head, Weight: 40, NoEndpointCreation: true, Expiration: now},
	}
	projectedHead := vertex
	if !local {
		// The peer gets the accepted barrier and retains a separate live
		// Source without reviving its expired protected endpoint.
		pending[3].CausalBarrier, pending[3].Expiration = true, time.Time{}
		projectedHead.Expiration = now.Add(time.Minute)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := rows.PutVertex(w, gen, "tail", vertex); err != nil {
			return err
		}
		for i, key := range keys {
			head := vertex
			if i == 2 {
				head = projectedHead
			}
			if err := errors.Join(
				rows.PutVertex(w, gen, key.Head, head),
				putTestResetEdge(rows, w, gen, key, headers[i], graphstore.Source{HLC: headers[i].HLC, Weight: float32(i + 1)}),
			); err != nil {
				return err
			}
		}
		return rows.MarkSourceOrder(w, gen)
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
	prepareTestUnprojectedEdges(t, graph, old, EdgeKey[string](keys[0]), EdgeKey[string](keys[1]))
	if !local {
		now = projectedHead.Expiration
	}

	admit := func(items []EdgeItem[string], admission *WriteAdmission) (StoredEdgeResetBatch[string, string], []PutOutcome, error) {
		var tx *EdgeResetTransaction[string, string]
		var err error
		if local {
			tx, err = graph.BeginStoredLocalEdgePuts(ctx, items, stamp(5), admission)
		} else {
			tx, err = graph.BeginStoredPeerEdgePuts(ctx, items, stamp(5))
		}
		if err != nil || tx == nil {
			return nil, nil, err
		}
		defer tx.Abort()
		owners, outcomes := tx.RetainForRepair(), tx.Result()
		tx.Commit()
		return owners, outcomes, nil
	}
	allowed := &WriteAdmission{RequireLiveEndpoints: true}
	checkUnchanged := func() {
		t.Helper()
		if graph.edges.bucket(keys[0].Tail, keys[0].Head) != nil || graph.edges.bucket(keys[1].Tail, keys[1].Head) != nil ||
			graph.edges.bucket(keys[2].Tail, keys[2].Head) == nil || graph.edges.bucket(keys[3].Tail, keys[3].Head) == nil {
			t.Fatal("refused batch changed the settled Edge custody")
		}
		if got := graph.CausalMetadataStats().EdgeEntries; got != 2 {
			t.Fatalf("refused batch changed causal usage to %d", got)
		}
	}
	var capErr *CausalMetadataCapacityError
	if local {
		denied := &WriteAdmission{RequireLiveEndpoints: true}
		denied.DenyReduction(3, len(pending))
		if owners, outcomes, err := admit(pending, denied); !errors.Is(err, ErrLifecycleEffectDenied) || owners != nil || outcomes != nil {
			t.Fatalf("denied final lifecycle effect = %v/%v/%v", owners, outcomes, err)
		}
		graph.SetCausalMetadataLimits(CausalMetadataLimits{MaxEdgeEntries: 3})
		owners, outcomes, err := admit(pending, allowed)
		if !errors.As(err, &capErr) || capErr.Current != 2 || capErr.Requested != 2 || owners != nil || outcomes != nil {
			t.Fatalf("aggregate causal admission = %v/%v/%v", owners, outcomes, err)
		}
		graph.SetCausalMetadataLimits(CausalMetadataLimits{MaxEdgeEntries: 4})
	} else {
		// A local budget must not change the outcome of an accepted peer WAL.
		graph.SetCausalMetadataLimits(CausalMetadataLimits{MaxEdgeEntries: 1})
		tx, err := graph.BeginStoredPeerEdgePuts(ctx, pending, headers[1].HLC)
		if err != nil || tx == nil {
			t.Fatalf("equal-HLC peer Put failed to stage: %v/%v", tx, err)
		}
		outcomes := tx.Result()
		tx.Abort()
		if want := []PutOutcome{PutOutcomeAppliedAndLive, PutOutcomeAppliedAndLive, PutOutcomeAppliedAndLive, PutOutcomeExpired}; !slices.Equal(outcomes, want) {
			t.Fatalf("equal-HLC peer Put outcomes = %v, want %v", outcomes, want)
		}
	}
	checkUnchanged()

	owners, outcomes, err := admit(pending, allowed)
	want := []PutOutcome{PutOutcomeAppliedAndLive, PutOutcomeSuperseded, PutOutcomeAppliedAndLive, PutOutcomeExpired}
	if err != nil || !slices.Equal(outcomes, want) || len(owners) != 3 ||
		owners[0].key != keys[0] || !owners[0].unprojected ||
		owners[1].key != keys[2] || owners[1].unprojected ||
		owners[2].key != keys[3] || !owners[2].effect.removeHeader {
		t.Fatalf("mixed Put = %v/%v/%v", owners, outcomes, err)
	}

	write := func(refuse error) error {
		expected := graph.AppliedTombstoneWitnesses()
		published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := owners.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{}); err != nil {
				return err
			}
			return refuse
		}, nil, expected)
		if err != nil {
			return err
		}
		return graph.StorageRetainedEdgeResetsPublished(expected.Edge, published.Edge, owners)
	}
	check := func(view *graphstore.ReadView, selected bool) error {
		t.Helper()
		for i, key := range keys {
			wantHeader, wantWeight, present := headers[i], float32(i+1), true
			if selected {
				switch i {
				case 0, 2:
					wantHeader.HLC, wantWeight = stamp(5), pending[i].Weight
				case 3:
					present = false
				}
			}
			header, exists, err := rows.GetEdge(view.Snapshot, view.Generation, key)
			if err != nil || exists != present || exists && header != wantHeader {
				t.Fatalf("Edge %v = %+v/%t/%v, want %+v/%t", key, header, exists, err, wantHeader, present)
			}
			source, exists, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{})
			if err != nil || exists != present || exists && (source.HLC != wantHeader.HLC || source.Weight != wantWeight) {
				t.Fatalf("Reset Source %v = %+v/%t/%v", key, source, exists, err)
			}
			if err := checkStoredEdgeTopology(ctx, rows, view, key, present); err != nil {
				return err
			}
		}
		degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, "tail")
		wantOut := uint64(len(keys))
		if selected {
			wantOut--
		}
		if err != nil || degree.Out != wantOut || degree.In != 0 {
			t.Fatalf("tail degree = %+v/%v, want %d outgoing Edges", degree, err, wantOut)
		}
		floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), keys[3])
		if err != nil || (floors.Barrier == stamp(5)) != selected {
			t.Fatalf("terminal floor = %+v/%v, selected=%t", floors, err, selected)
		}
		return nil
	}
	checkCurrent := func(selected bool) {
		t.Helper()
		if err := db.WithReadView(func(view *graphstore.ReadView) error { return check(view, selected) }); err != nil {
			t.Fatal(err)
		}
	}
	refused := errors.New("definite mixed reset WAL refusal")
	if err := write(refused); !errors.Is(err, refused) {
		t.Fatalf("original mixed Put = %v", err)
	}
	checkCurrent(false)

	setEndpoint := func(v graphstore.Vertex[string]) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.PutVertex(w, gen, keys[2].Head, v)
		}); err != nil {
			t.Fatal(err)
		}
	}
	changed := projectedHead
	changed.HLC = stamp(12)
	setEndpoint(changed)
	beforeRetry := db.CommittedRevision()
	if err := write(nil); !errors.Is(err, graphstore.ErrGenerationChanged) || db.CommittedRevision() != beforeRetry {
		t.Fatalf("later endpoint drift partially selected mixed Put: %v", err)
	}
	checkCurrent(false)
	setEndpoint(projectedHead)
	if err := write(nil); err != nil {
		t.Fatalf("original mixed Put repair: %v", err)
	}
	if graph.edges.bucket(keys[0].Tail, keys[0].Head) != nil || graph.edges.bucket(keys[1].Tail, keys[1].Head) != nil ||
		graph.edges.bucket(keys[2].Tail, keys[2].Head) == nil || graph.edges.bucket(keys[3].Tail, keys[3].Head) != nil {
		t.Fatal("exact ack did not retire only the intended Edge projections")
	}
	checkCurrent(true)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		got, present, err := rows.GetVertex(view.Snapshot, view.Generation, keys[2].Head)
		if err != nil || !present || got.Value != projectedHead.Value || got.HLC != projectedHead.HLC ||
			!got.Expiration.Equal(projectedHead.Expiration) {
			t.Fatalf("Put changed the projected Edge's endpoint: %+v/%t/%v", got, present, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := check(old, false); err != nil {
		t.Fatal(err)
	}
}

func TestStoredEdgePutPreflightKeepsSelectedState(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	initial, stamp := hlc.Timestamp{WallNs: 1}, hlc.Timestamp{WallNs: 2}
	physical := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	namedID := graphstore.SourceID{ContribID: ContribID{1}}
	named := graphstore.Source{HLC: hlc.Timestamp{WallNs: 3}, Weight: 2}
	uncertified, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, func(
		rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, key graphstore.EdgeKey[string],
	) error {
		return rows.ReplaceSource(w, gen, key, namedID, nil, &named)
	})
	if err := errors.Join(rows.EnsureSourceOrder(ctx, db), rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
		t.Fatal(err)
	}
	uncertified.applicationClock = func() time.Time { return now }
	newProjected := func(t *testing.T) *GraphCache[string, string] {
		t.Helper()
		graph := NewGraphCacheWithStaging[string, string](time.Hour)
		graph.applicationClock = func() time.Time { return now }
		if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
			t.Fatal(err)
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return graph.RestoreReceiptStorageForServing(ctx, rows, view)
		}); err != nil {
			t.Fatal(err)
		}
		if err := graph.CompleteStorageRecovery(ctx); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageEdgeTombstones(ctx),
			graph.CertifyStorageContributionTombstones(ctx)); err != nil {
			t.Fatal(err)
		}
		return graph
	}
	live := EdgeItem[string]{Tail: physical.Tail, Head: physical.Head, Weight: 9}
	missing := EdgeItem[string]{Tail: physical.Tail, Head: "missing", Weight: 10}
	beginLocal := func(graph *GraphCache[string, string], request ...EdgeItem[string]) (*EdgeResetTransaction[string, string], error) {
		return graph.BeginStoredLocalEdgePuts(ctx, request, stamp, nil)
	}
	requireRefusal := func(t *testing.T, graph *GraphCache[string, string], want error, begin func() (*EdgeResetTransaction[string, string], error)) {
		t.Helper()
		revision, edges, vertices := db.CommittedRevision(), graph.EdgeCount(), graph.VertexCount()
		tx, err := begin()
		tx.Abort()
		if tx != nil || !errors.Is(err, want) || db.CommittedRevision() != revision ||
			graph.EdgeCount() != edges || graph.VertexCount() != vertices || graph.StorageError() != nil {
			t.Fatalf("Put refusal = %v/%v, graph storage fault = %v, want %v", tx, err, graph.StorageError(), want)
		}
	}

	t.Run("unsupported requests and bindings", func(t *testing.T) {
		for _, graph := range []*GraphCache[string, string]{
			NewGraphCache[string, string](time.Hour), NewGraphCacheWithStaging[string, string](time.Hour), uncertified,
		} {
			requireRefusal(t, graph, nil, func() (*EdgeResetTransaction[string, string], error) { return beginLocal(graph, live) })
		}
		graph := newProjected(t)
		requireRefusal(t, graph, nil, func() (*EdgeResetTransaction[string, string], error) { return beginLocal(graph) })
		aggregate := live
		aggregate.DerivedAggregate = true
		requireRefusal(t, graph, nil, func() (*EdgeResetTransaction[string, string], error) { return beginLocal(graph, live, aggregate) })
	})

	t.Run("invalid lifecycle alignment", func(t *testing.T) {
		graph := newProjected(t)
		requireRefusal(t, graph, nil, func() (*EdgeResetTransaction[string, string], error) {
			tx, err := graph.BeginStoredLocalEdgePuts(ctx, []EdgeItem[string]{live, missing}, stamp,
				&WriteAdmission{DenyLifecycleReduction: []bool{true}})
			if err == nil || err.Error() != "graphcache: lifecycle admission is not input-aligned" {
				tx.Abort()
				t.Fatalf("malformed admission = %v/%v", tx, err)
			}
			return tx, nil
		})
	})

	t.Run("endpoint required for local and nondangling peer", func(t *testing.T) {
		graph := newProjected(t)
		protected := missing
		protected.NoEndpointCreation = true
		requireRefusal(t, graph, ErrEdgeEndpointNotLive, func() (*EdgeResetTransaction[string, string], error) {
			return graph.BeginStoredLocalEdgePuts(ctx, []EdgeItem[string]{live, protected}, stamp, &WriteAdmission{RequireLiveEndpoints: true})
		})
		requireRefusal(t, graph, nil, func() (*EdgeResetTransaction[string, string], error) {
			return graph.BeginStoredPeerEdgePuts(ctx, []EdgeItem[string]{live, protected}, stamp)
		})
	})

	t.Run("projected Edge header disappears from selected cut", func(t *testing.T) {
		graph := newProjected(t)
		before := graph.edges.bucket(live.Tail, live.Head)
		if before == nil {
			t.Fatal("fixture did not project the existing Edge")
		}
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := rows.DeleteSources(ctx, snap, w, gen, physical); err != nil {
				return err
			}
			return rows.DeleteEdge(w, gen, physical)
		}); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(
					putTestResetEdge(rows, w, gen, physical, graphstore.Edge{HLC: initial}, graphstore.Source{HLC: initial, Weight: 1 << 24}),
					rows.ReplaceSource(w, gen, physical, namedID, nil, &named),
				)
			}); err != nil {
				t.Error(err)
			}
		}()
		revision := db.CommittedRevision()
		tx, err := beginLocal(graph, live)
		tx.Abort()
		if tx != nil || !errors.Is(err, graphstore.ErrInvalidRow) || !errors.Is(graph.StorageError(), graphstore.ErrInvalidRow) ||
			db.CommittedRevision() != revision || graph.edges.bucket(live.Tail, live.Head) != before {
			t.Fatalf("missing selected header = %v/%v, storage fault %v", tx, err, graph.StorageError())
		}
	})

	t.Run("projected protected self loop shares one endpoint proof", func(t *testing.T) {
		graph := newProjected(t)
		item := live
		item.Head, item.NoEndpointCreation = item.Tail, true
		tx, err := graph.BeginStoredPeerEdgePuts(ctx, []EdgeItem[string]{item}, stamp)
		if err != nil || tx == nil {
			t.Fatalf("projected self-loop Put = %v/%v", tx, err)
		}
		defer tx.Abort()
		proof := tx.owners[0].protectedEndpoints
		if proof == nil || proof[0].receiptHeader == nil || proof[0].receiptHeader != proof[1].receiptHeader {
			t.Fatalf("self loop did not bind one selected endpoint proof: %+v", proof)
		}
		if graph.edges.bucket(item.Tail, item.Head) != nil || tx.owners[0].after.header.HLC != stamp {
			t.Fatal("self-loop preparation changed the projected graph")
		}
	})

	t.Run("cancellation releases admission", func(t *testing.T) {
		graph := newProjected(t)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		requireRefusal(t, graph, context.Canceled, func() (*EdgeResetTransaction[string, string], error) {
			return graph.BeginStoredPeerEdgePuts(cancelled, []EdgeItem[string]{live}, stamp)
		})
		tx, err := beginLocal(graph, live)
		defer tx.Abort()
		if err != nil || tx == nil {
			t.Fatalf("canceled preparation blocked a fresh Put: %v/%v", tx, err)
		}
	})

	t.Run("pending Add keeps projection", func(t *testing.T) {
		graph := newProjected(t)
		item := live
		item.ContribID, item.NoEndpointCreation = ContribID{2}, true
		add, err := graph.TryStoredEdgeAppend(ctx, []EdgeItem[string]{item}, stamp, nil)
		if err != nil || add == nil {
			t.Fatalf("original Add stage = %v/%v", add, err)
		}
		defer add.Abort()
		if err := add.RetainStoredEdgeAppend(true); err != nil {
			t.Fatal(err)
		}
		owner := add.StoredEdgeAddOwner()
		add.Commit()
		if owner == nil {
			t.Fatal("Add did not retain its exact owner")
		}
		bucket := graph.edges.bucket(live.Tail, live.Head)
		original := bucket.reader
		requireRefusal(t, graph, nil, func() (*EdgeResetTransaction[string, string], error) { return beginLocal(graph, live) })
		if bucket.reader != original || graph.edges.bucket(live.Tail, live.Head) != bucket {
			t.Fatal("clean Put displaced a pending Add")
		}
	})

	for _, tc := range []struct {
		name      string
		id        graphstore.SourceID
		source    graphstore.Source
		barrier   bool
		lifecycle bool
	}{
		{name: "malformed committed reset", source: graphstore.Source{HLC: initial, Weight: 1 << 24}},
		{name: "malformed retained Source on terminal planning", id: namedID, source: named, barrier: true},
		{name: "malformed retained Source on lifecycle planning", id: namedID, source: named, lifecycle: true},
		{name: "malformed retained Source on live fold", id: namedID, source: named},
	} {
		t.Run(tc.name, func(t *testing.T) {
			graph := newProjected(t)
			var row tarp.Entry
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				row = testPhysicalSourceRow(t, view, rows, physical, tc.id, tc.source)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			write := func(value []byte) {
				t.Helper()
				if err := db.UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					w.Put(row.Key, value)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			write(nil)
			defer write(row.Value)
			revision, before := db.CommittedRevision(), graph.edges.bucket(live.Tail, live.Head)
			item := live
			item.CausalBarrier = tc.barrier
			var admission *WriteAdmission
			if tc.lifecycle {
				admission = &WriteAdmission{DenyLifecycleReduction: []bool{true}}
			}
			tx, err := graph.BeginStoredLocalEdgePuts(ctx, []EdgeItem[string]{item}, stamp, admission)
			tx.Abort()
			if tx != nil || !errors.Is(err, graphstore.ErrInvalidRow) || !errors.Is(graph.StorageError(), graphstore.ErrInvalidRow) ||
				db.CommittedRevision() != revision || graph.edges.bucket(live.Tail, live.Head) != before || before.lastHLC != initial {
				t.Fatalf("invalid selected Source = %v/%v, storage fault %v", tx, err, graph.StorageError())
			}
		})
	}
}
