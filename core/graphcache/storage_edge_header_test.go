package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestSettledUnprojectedEdgeExpiryAndOriginalOwnerRepair(t *testing.T) {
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
	start := time.Unix(3000, 0).UTC()
	due := start.Add(time.Minute)
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	expiring := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	pending := graphstore.EdgeKey[string]{Tail: "p", Head: "q"}
	missing := EdgeKey[string]{Tail: "a", Head: "missing"}
	firstHeader := graphstore.Edge{HLC: stamp(3), LastOrdinal: 11}
	secondHeader := graphstore.Edge{HLC: stamp(4), LastOrdinal: 7}
	firstSource := graphstore.Source{HLC: firstHeader.HLC, Weight: 2, Expiration: due}
	secondSource := graphstore.Source{HLC: secondHeader.HLC, Weight: 4}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range []string{"a", "b", "p", "q"} {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key}); err != nil {
				return err
			}
		}
		return errors.Join(
			putTestResetEdge(rows, w, gen, expiring, firstHeader, firstSource),
			putTestResetEdge(rows, w, gen, pending, secondHeader, secondSource),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.applicationClock = func() time.Time { return start }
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
	prepareTestUnprojectedEdges(t, graph, old, EdgeKey[string](expiring))
	checkTestEdgeOccupancy(t, graph, 2, 2)
	outcomes, owner, err := graph.DeleteEdgesCapturingRemovals(ctx, []EdgeKey[string]{EdgeKey[string](pending)}, stamp(5), due.Add(time.Hour), true)
	if err != nil || len(outcomes) != 1 || !outcomes[0].Accepted || !outcomes[0].Existed ||
		!graph.storage.hasPendingEdgeFloor(EdgeKey[string](pending)) {
		t.Fatalf("graph-first pending Delete = %+v/%v", outcomes, err)
	}
	// Logical occupancy excludes the accepted pending deletion. The old
	// pin and the selected topology still retain its physical header.
	checkTestEdgeOccupancy(t, graph, 1, 1)

	rejected := errors.New("refuse Source publication after proving its writer cut")
	revision := db.CommittedRevision()
	func() {
		graph.mu.Lock()
		defer graph.mu.Unlock()
		var cursor graphstore.ExpiryCursor
		for {
			plan, err := rows.DiscoverExpiryChunk(ctx, db, due, cursor)
			if err != nil {
				t.Fatal(err)
			}
			if plan.Pending() {
				_, effects, _, err := rows.ReclaimExpiredChunkChecked(ctx, db, due, plan, graph.AppliedTombstoneWitnesses(),
					func(gen uint64, snap *tarp.Snapshot, effects graphstore.ExpiryEffects[string]) error {
						probe := graph.settledWriterEdgeHeaderLookupLocked(ctx, snap, gen)
						if probe == nil {
							t.Fatal("fixture did not bind a settled header proof")
						}
						if got, found, err := probe(EdgeKey[string](expiring)); err != nil || !found || got != firstHeader {
							t.Fatalf("intentionally unprojected Edge = %+v/%t/%v", got, found, err)
						}
						if _, found, err := probe(missing); err != nil || found {
							t.Fatalf("true absence = %t/%v", found, err)
						}
						if _, _, err := probe(EdgeKey[string](pending)); !errors.Is(err, errStoredEdgeAddNeedsOwner) {
							t.Fatalf("pending Edge passed as settled: %v", err)
						}
						proof, err := graph.checkOnlineExpiryEffectsLocked(ctx, snap, gen, effects, true)
						if err != nil || len(proof.sources.buckets) != 1 || !proof.sources.buckets[0].settledUnprojected {
							t.Fatalf("Source did not take the settled nonresident writer route: %+v/%v", proof.sources, err)
						}
						return rejected
					})
				if !errors.Is(err, rejected) || len(effects.Sources) != 0 || db.CommittedRevision() != revision {
					t.Fatalf("refused Source publication advanced the cut: %+v/%v", effects, err)
				}
				break
			}
			cursor = plan.Next()
			if cursor.Done() {
				t.Fatal("fixture found no expired Source")
			}
		}
	}()

	checkTestEdgeOccupancy(t, graph, 1, 1)
	gate := storageMaintenance{run: func(commit func() error) error { return commit() }, ownsSettledGraph: true}
	sourceExpired := false
	for turns := 0; turns < 8 && !sourceExpired; turns++ {
		result, err := graph.reclaimOnlineStorageTurn(ctx, gate, due, 1)
		if err != nil || !result.more {
			t.Fatalf("incremental Source expiry advanced past the header: %+v/%v", result, err)
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			_, found, err := rows.GetSource(view.Snapshot, view.Generation, expiring, graphstore.SourceID{})
			if err != nil {
				return err
			}
			sourceExpired = !found
			if sourceExpired {
				if header, retained, err := rows.GetEdge(view.Snapshot, view.Generation, expiring); err != nil || !retained || header != firstHeader {
					t.Fatalf("Source-only expiry removed its header: %+v/%t/%v", header, retained, err)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		checkTestEdgeOccupancy(t, graph, 1, 1)
	}
	if !sourceExpired {
		t.Fatal("fixture did not reach Source-only expiry")
	}
	if _, removed, _, err := graph.reclaimOnlineStorageWithOwner(ctx, gate, due); err != nil || removed != 1 ||
		graph.LastGCSweepStats().ExpiredContributions != 1 || graph.edges.bucket(expiring.Tail, expiring.Head) != nil {
		t.Fatalf("retry of nonresident Source and header expiry = %d/%v", removed, err)
	}
	checkTestEdgeOccupancy(t, graph, 0, 1)
	func() {
		graph.mu.Lock()
		defer graph.mu.Unlock()
		stale := graph.settledWriterEdgeHeaderLookupLocked(ctx, old.Snapshot, old.Generation)
		if _, _, err := stale(EdgeKey[string](expiring)); !errors.Is(err, graphstore.ErrGenerationChanged) {
			t.Fatalf("old read pin authorized a new writer: %v", err)
		}
	}()
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{EdgeKey[string](pending)}, EdgeRemovals: owner, SkipImplicitVertices: true}
	expected := graph.AppliedTombstoneWitnesses()
	selected, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return graph.StoreRows(ctx, rows, snap, w, gen, keys)
	}, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.StorageEdgeWritePublished(expected.Edge, selected.Edge, keys); err != nil {
		t.Fatal(err)
	}
	if graph.storage.hasPendingEdgeFloor(EdgeKey[string](pending)) {
		t.Fatal("pending owner did not acknowledge its original repair")
	}
	checkTestEdgeOccupancy(t, graph, 0, 1)
	if topology, ready, err := rows.GetTopologyStats(old.Snapshot, old.Generation); err != nil || !ready || topology.Edges != 2 {
		t.Fatalf("old pin lost original physical occupancy: %+v/%t/%v", topology, ready, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if got, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), expiring); err != nil || got.Barrier != firstHeader.HLC {
			t.Fatalf("nonresident terminal Edge did not retain its watermark: %+v/%v", got, err)
		}
		if got, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), pending); err != nil || got.Tombstone.HLC != stamp(5) {
			t.Fatalf("original repair did not retain its Delete: %+v/%v", got, err)
		}
		return errors.Join(
			rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, expiring),
			rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, pending),
		)
	}); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		key    graphstore.EdgeKey[string]
		header graphstore.Edge
		source graphstore.Source
	}{{expiring, firstHeader, firstSource}, {pending, secondHeader, secondSource}} {
		if got, found, err := rows.GetEdge(old.Snapshot, old.Generation, item.key); err != nil || !found || got != item.header {
			t.Fatalf("old pin header %v = %+v/%t/%v", item.key, got, found, err)
		}
		if got, found, err := rows.GetSource(old.Snapshot, old.Generation, item.key, graphstore.SourceID{}); err != nil || !found || !got.Equal(item.source) {
			t.Fatalf("old pin Source %v = %+v/%t/%v", item.key, got, found, err)
		}
	}
}

func TestSettledEdgeHeaderAbsenceRejectsOrphanSource(t *testing.T) {
	ctx := t.Context()
	graph, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, nil)
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		prepareTestUnprojectedEdges(t, graph, view)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "orphan"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return putTestResetEdge(rows, w, gen, key, graphstore.Edge{}, graphstore.Source{Weight: 1})
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(gen uint64, _ *tarp.Snapshot, b *tarp.WriteBatch) error {
		return rows.DeleteEdge(b, gen, key)
	}); err != nil {
		t.Fatal(err)
	}
	graph.mu.Lock()
	defer graph.mu.Unlock()
	err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, _ graphstore.Writer) error {
		lookup := graph.settledWriterEdgeHeaderLookupLocked(ctx, snap, gen)
		_, _, err := lookup(EdgeKey[string](key))
		return err
	})
	if !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("orphan Source passed complete Edge absence: %v", err)
	}
}

func TestStructuralRetirementDebitsUnprojectedEdgeOccupancy(t *testing.T) {
	ctx := t.Context()
	key := EdgeKey[string]{Tail: "a", Head: "b"}
	physical := graphstore.EdgeKey[string](key)
	sourceID := graphstore.SourceID{Ordinal: 1}
	source := graphstore.Source{Weight: -1 << 24}
	graph, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, edge graphstore.EdgeKey[string]) error {
		// Explicit contribution IDs must retain dedup evidence even at zero weight.
		return errors.Join(
			rows.PutEdge(w, gen, edge, graphstore.Edge{HLC: hlc.Timestamp{WallNs: 1}, LastOrdinal: 1}),
			rows.ReplaceSource(w, gen, edge, sourceID, nil, &source),
		)
	})
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	prepareTestUnprojectedEdges(t, graph, old, key)
	checkTestEdgeOccupancy(t, graph, 1, 1)
	gate := storageMaintenance{run: func(commit func() error) error { return commit() }, ownsSettledGraph: true}
	var stats GCSweepStats
	if zero, dangling, more, err := graph.reclaimStoredStructuralEdges(ctx, gate, time.Unix(100, 0), &stats); err != nil ||
		zero != 1 || dangling != 0 || more {
		t.Fatalf("terminal zero-weight Edge = %d/%d/%t/%v", zero, dangling, more, err)
	}
	checkTestEdgeOccupancy(t, graph, 0, 1)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if census, ready, err := rows.GetTopologyStats(view.Snapshot, view.Generation); err != nil || !ready || census.Edges != 0 {
			t.Fatalf("selected structural occupancy = %+v/%t/%v", census, ready, err)
		}
		return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, physical)
	}); err != nil {
		t.Fatal(err)
	}
	if census, ready, err := rows.GetTopologyStats(old.Snapshot, old.Generation); err != nil || !ready || census.Edges != 1 {
		t.Fatalf("old pin occupancy = %+v/%t/%v", census, ready, err)
	}
	if got, found, err := rows.GetSource(old.Snapshot, old.Generation, physical, sourceID); err != nil || !found || !got.Equal(source) {
		t.Fatalf("old pin Source = %+v/%t/%v", got, found, err)
	}
}
