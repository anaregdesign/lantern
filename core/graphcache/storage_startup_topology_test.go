package graphcache

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestGraphOnlyStartupQualifiesDurableEdgeTopology(t *testing.T) {
	for _, tc := range []struct {
		name               string
		request, want      bool
		withoutTopology    bool
		withoutSourceOrder bool
		withoutDeadlines   bool
		normalize          string
		drift              string
	}{
		{name: "provider default"},
		{name: "already normalized", request: true, want: true},
		{name: "topology not built", request: true, withoutTopology: true},
		{name: "Source order not built", request: true, withoutSourceOrder: true},
		{name: "deadlines not built", request: true, withoutDeadlines: true},
		{name: "elapsed Source", request: true, want: true, normalize: "Source"},
		{name: "empty Edge", request: true, want: true, normalize: "Edge"},
		{name: "elapsed Vertex", request: true, want: true, normalize: "Vertex"},
		{name: "elapsed Edge D4", request: true, want: true, normalize: "Edge D4"},
		{name: "elapsed Vertex D4", request: true, want: true, normalize: "Vertex D4"},
		{name: "elapsed Contribution D4", request: true, want: true, normalize: "Contribution D4"},
		{name: "changed cut before expiry", request: true, want: true, normalize: "Source", drift: "expiry"},
		{name: "changed cut before certification", request: true, want: true, drift: "application"},
		{name: "changed Tarp sequence at the same revision", request: true, want: true, drift: "sequence"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, node := t.TempDir(), hlc.NodeID{1}
			at := time.Now().UTC()
			later := at.Add(time.Hour)
			stamp := hlc.Timestamp{WallNs: 5, NodeID: node}
			floorStamp := hlc.Timestamp{WallNs: 2, NodeID: node}
			const finite, permanent, isolated = "finite", "permanent", "isolated"
			edge := graphstore.EdgeKey[string]{Tail: finite, Head: permanent}
			loop := graphstore.EdgeKey[string]{Tail: permanent, Head: permanent}
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			db, err := graphstore.Open(ctx, dir, node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			deadline := func(family string) time.Time {
				if tc.normalize == family {
					return at
				}
				return later
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				if err := errors.Join(
					rows.PutVertex(w, gen, finite, graphstore.Vertex[string]{Value: finite, HLC: stamp, Expiration: deadline("Vertex")}),
					rows.PutVertex(w, gen, permanent, graphstore.Vertex[string]{Value: permanent, HLC: stamp}),
					rows.PutVertex(w, gen, isolated, graphstore.Vertex[string]{Value: isolated, HLC: stamp, Expiration: later}),
					putTestResetEdge(rows, w, gen, edge, graphstore.Edge{HLC: stamp}, graphstore.Source{Weight: 3, HLC: stamp}),
					putTestResetEdge(rows, w, gen, loop, graphstore.Edge{HLC: stamp}, graphstore.Source{Weight: 2, HLC: stamp}),
					rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: edge.Tail, Head: edge.Head}, graphstore.Floor{HLC: floorStamp}),
					rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: edge.Tail, Head: edge.Head}, graphstore.Floor{HLC: floorStamp, Expiration: deadline("Edge D4")}),
					rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "deleted"}, graphstore.Floor{HLC: floorStamp, Expiration: deadline("Vertex D4")}),
					rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.ContributionTombstone, Tail: edge.Tail, Head: edge.Head, ContribID: ContribID{3}}, graphstore.Floor{HLC: floorStamp, Expiration: deadline("Contribution D4")}),
				); err != nil {
					return err
				}
				switch tc.normalize {
				case "Edge":
					if err := rows.PutEdge(w, gen, graphstore.EdgeKey[string]{Tail: isolated, Head: permanent}, graphstore.Edge{HLC: stamp}); err != nil {
						return err
					}
				case "Source":
					id := graphstore.SourceID{ContribID: ContribID{4}}
					if err := rows.ReplaceSource(w, gen, edge, id, nil, &graphstore.Source{Weight: 7, HLC: stamp, Expiration: at}); err != nil {
						return err
					}
				}
				if tc.withoutSourceOrder {
					return nil
				}
				return rows.MarkSourceOrder(w, gen)
			}); err != nil {
				t.Fatal(err)
			}
			if err := rows.EnsureIncomingEdgeIndex(ctx, db); err != nil {
				t.Fatal(err)
			}
			if !tc.withoutDeadlines {
				if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.withoutTopology {
				if err := db.EnsureTopologyStats(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := graphstore.OpenExisting(ctx, dir, node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			old, err := reopened.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			graph := NewGraphCacheWithStaging[string, string](0)
			graph.applicationClock = func() time.Time { return at }
			EnableStorageKeyPrefixIndex(graph)
			if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
				t.Fatal(err)
			}
			if err := graph.restoreGraphOnlyConnectedStorage(ctx, rows, old, tc.request); err != nil {
				t.Fatal(err)
			}
			if graph.UsesSettledUnprojectedEdgeHeaders() || graph.storage.settledEdgeHeaderLineage != 0 {
				t.Fatal("private startup cut enabled serving before certification")
			}
			if tc.want {
				if graph.edges.count() != 0 || graph.storage.unprojectedEdgeCount != 2 || graph.storage.startupEdgeFloors.topology == nil {
					t.Fatal("qualified startup retained compatibility Edge buckets or lost its census")
				}
			} else if graph.storage.unprojectedEdgeCount != 0 || graph.edges.count() == 0 {
				t.Fatal("unqualified startup did not retain the compatibility buckets")
			}
			if tc.drift == "expiry" {
				if err := reopened.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					w.Put(append(graphstore.ServicePrefix(gen), 1), []byte("changed predecessor"))
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := graph.CompleteStorageRecovery(ctx); !errors.Is(err, graphstore.ErrInvalidRow) || graph.UsesSettledUnprojectedEdgeHeaders() {
					t.Fatalf("expiry accepted an intervening publication: %v", err)
				}
				id := graphstore.SourceID{ContribID: ContribID{4}}
				if err := reopened.WithReadView(func(current *graphstore.ReadView) error {
					if _, found, err := rows.GetSource(current.Snapshot, current.Generation, edge, id); err != nil || !found {
						t.Fatalf("refused startup removed an elapsed Source: %t/%v", found, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				return
			}
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if err := reopened.EnsureTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.want {
				if err := graph.CertifyStorageEdgeTombstones(ctx); !errors.Is(err, graphstore.ErrGenerationChanged) {
					t.Fatalf("accepted before remaining floor witnesses: %v", err)
				}
			}
			if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageContributionTombstones(ctx)); err != nil {
				t.Fatal(err)
			}
			if tc.drift == "application" {
				if err := reopened.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.PutVertex(w, gen, "late", graphstore.Vertex[string]{HLC: stamp})
				}); err != nil {
					t.Fatal(err)
				}
				if err := graph.CertifyStorageEdgeTombstones(ctx); !errors.Is(err, graphstore.ErrInvalidRow) ||
					graph.UsesSettledUnprojectedEdgeHeaders() {
					t.Fatalf("accepted a different selected cut at startup: %v", err)
				}
				return
			}
			if tc.drift == "sequence" {
				hidden, err := reopened.BeginGeneration()
				if err != nil {
					t.Fatal(err)
				}
				defer hidden.Abort()
				if err := hidden.Apply(func(gen uint64, w graphstore.Writer) error {
					return rows.PutVertex(w, gen, "hidden", graphstore.Vertex[string]{HLC: stamp})
				}); err != nil {
					t.Fatal(err)
				}
				if err := reopened.WithReadView(func(current *graphstore.ReadView) error {
					if current.Revision != old.Revision || current.Snapshot.Sequence() == old.Snapshot.Sequence() {
						t.Fatal("fixture did not change only the backing Tarp sequence")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := graph.CertifyStorageEdgeTombstones(ctx); !errors.Is(err, graphstore.ErrGenerationChanged) ||
					graph.UsesSettledUnprojectedEdgeHeaders() {
					t.Fatalf("accepted a different backing sequence at startup: %v", err)
				}
				return
			}
			if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			if got := graph.UsesSettledUnprojectedEdgeHeaders(); got != tc.want {
				t.Fatalf("certified durable topology = %t, want %t", got, tc.want)
			}
			if !tc.want {
				return
			}
			causal := graph.CausalMetadataStats()
			wantVertices, wantCausalEdges := 3, 3
			switch tc.normalize {
			case "Vertex":
				wantVertices--
			case "Edge":
				wantCausalEdges++
			case "Contribution D4":
				wantCausalEdges--
			}
			rewritten := reopened.CommittedRevision() > old.Revision
			if rewritten != (tc.normalize != "") || graph.storage.settledEdgeHeaderLineage != old.Lineage() ||
				graph.EdgeCount() != 2 || graph.VertexCount() != wantVertices || causal.EdgeEntries != wantCausalEdges {
				t.Fatalf("certified revision %d/%d, lineage %d/%d, edges %d, vertices %d, causal edges %d",
					reopened.CommittedRevision(), old.Revision, graph.storage.settledEdgeHeaderLineage, old.Lineage(),
					graph.EdgeCount(), graph.VertexCount(), causal.EdgeEntries)
			}
			if !graph.isolatedVertexLocked(finite) || !graph.isolatedVertexLocked(permanent) {
				t.Fatal("startup retained an Edge dictionary reference")
			}
			if graph.edgeCausalBarriers != nil || graph.edgeTombstoneDeadlines.entries != nil {
				t.Fatal("startup rehydrated settled Edge causal rows")
			}
			for _, key := range []string{finite, permanent, isolated} {
				live := key != finite || tc.normalize != "Vertex"
				if _, _, present, cold := graph.vertices.PeekResident(key); present != (key == finite && live) || present && !cold {
					t.Fatalf("startup descriptor %q = %t/%t", key, present, cold)
				}
				if value, found, err := graph.ReadVertex(key); err != nil || found != live || live && value != key {
					t.Fatalf("durable Vertex %q = %q/%t/%v", key, value, found, err)
				}
			}
			if weight, found := graph.GetWeight(edge.Tail, edge.Head); found != (tc.normalize != "Vertex") || found && weight != 3 {
				t.Fatalf("durable Edge weight = %g/%t", weight, found)
			}
		})
	}
}

func TestStartupExpiryTransfersDurableTopologyAcrossChunks(t *testing.T) {
	ctx := t.Context()
	dir, node := t.TempDir(), hlc.NodeID{1}
	db, err := graphstore.Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	stamp := hlc.Timestamp{WallNs: 9, NodeID: node}
	const count = 129
	const finite = "finite"
	terminal := func(i int) graphstore.EdgeKey[string] {
		return graphstore.EdgeKey[string]{Tail: finite, Head: fmt.Sprintf("expired:%03d", i)}
	}
	live := graphstore.EdgeKey[string]{Tail: "live", Head: "keep"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range []string{live.Tail, live.Head} {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key}); err != nil {
				return err
			}
		}
		if err := rows.PutVertex(w, gen, finite, graphstore.Vertex[string]{Value: finite, Expiration: at.Add(time.Hour)}); err != nil {
			return err
		}
		for i := range count {
			if err := putTestResetEdge(rows, w, gen, terminal(i), graphstore.Edge{HLC: stamp}, graphstore.Source{HLC: stamp, Weight: 1, Expiration: at}); err != nil {
				return err
			}
		}
		return errors.Join(putTestResetEdge(rows, w, gen, live, graphstore.Edge{}, graphstore.Source{Weight: 8}), rows.MarkSourceOrder(w, gen))
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx), db.EnsureTombstoneDeadlines(ctx)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := graphstore.OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	old, err := reopened.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.RetainDanglingEdgeHistory()
	graph.applicationClock = func() time.Time { return at }
	if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
		t.Fatal(err)
	}
	if err := graph.restoreGraphOnlyConnectedStorage(ctx, rows, old, true); err != nil {
		t.Fatal(err)
	}
	if graph.edges.count() != 0 || graph.storage.unprojectedEdgeCount != 1 || graph.storage.startupEdgeFloors.omittedHeaders != count {
		t.Fatal("startup constructed a compatibility topology or lost its normalized header count")
	}
	if _, _, resident, cold := graph.vertices.PeekResident(finite); !resident || !cold {
		t.Fatal("finite endpoint with selected incidence should retain a cold descriptor")
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if graph.storage.startupEdgeFloors.omittedHeaders != 0 || reopened.CommittedRevision() < old.Revision+4 {
		t.Fatal("startup did not finish both bounded Source and terminal Edge passes")
	}
	if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageContributionTombstones(ctx), graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	if !graph.UsesSettledUnprojectedEdgeHeaders() || graph.edges.count() != 0 || graph.EdgeCount() != 1 ||
		graph.storage.settledEdgeHeaderLineage != old.Lineage() || graph.CausalMetadataStats().EdgeEntries != count {
		t.Fatal("normalized topology or transferred causal floors did not activate")
	}
	if _, _, resident, _ := graph.vertices.PeekResident(finite); resident {
		t.Fatal("final terminal chunk left the now-isolated finite descriptor resident")
	}
	if value, found, err := graph.ReadVertex(finite); err != nil || !found || value != finite {
		t.Fatalf("released finite Vertex could not be read: %q/%t/%v", value, found, err)
	}
	if weight, found := graph.GetWeight(live.Tail, live.Head); !found || weight != 8 {
		t.Fatalf("live Edge = %g/%t", weight, found)
	}
	for _, i := range []int{0, 128} {
		key := terminal(i)
		if _, found, err := rows.GetEdge(old.Snapshot, old.Generation, key); err != nil || !found {
			t.Fatalf("old pin lost an expired Edge %v: %t/%v", key, found, err)
		}
	}
	if err := reopened.WithReadView(func(view *graphstore.ReadView) error {
		for i := range count {
			key := terminal(i)
			if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key); err != nil {
				return err
			}
			floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head})
			if err != nil || !found || floor.HLC != stamp {
				t.Fatalf("retired Edge %v barrier = %+v/%t/%v", key, floor, found, err)
			}
		}
		if stats, err := view.Rows().VerifyTopology(ctx); err != nil || stats != (graphstore.TopologyStats{Edges: 1, NonemptyTails: 1}) {
			t.Fatalf("selected topology = %+v/%v", stats, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGraphOnlyStartupCertifiesFreshDurableEdgeTopology(t *testing.T) {
	for _, tc := range []struct {
		name            string
		request         bool
		nonempty        bool
		anotherRevision bool
	}{
		{name: "native bootstrap", request: true},
		{name: "provider default"},
		{name: "graph data in first revision", request: true, nonempty: true},
		{name: "unexpected subsequent revision", request: true, anotherRevision: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, node := t.TempDir(), hlc.NodeID{1}
			db, err := graphstore.Open(ctx, dir, node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			at := time.Now()
			restore := func(db *graphstore.DB) *GraphCache[string, string] {
				t.Helper()
				graph := NewGraphCacheWithStaging[string, string](0)
				graph.applicationClock = func() time.Time { return at }
				EnableStorageKeyPrefixIndex(graph)
				if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
					t.Fatal(err)
				}
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					return graph.restoreGraphOnlyConnectedStorage(ctx, rows, view, tc.request)
				}); err != nil {
					t.Fatal(err)
				}
				return graph
			}
			complete := func(graph *GraphCache[string, string], db *graphstore.DB) {
				t.Helper()
				if err := graph.CompleteStorageRecovery(ctx); err != nil {
					t.Fatal(err)
				}
				if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageContributionTombstones(ctx)); err != nil {
					t.Fatal(err)
				}
			}
			graph := restore(db)
			if db.CommittedRevision() != 0 || graph.UsesSettledUnprojectedEdgeHeaders() {
				t.Fatal("private restore initialized or activated revision-zero storage")
			}
			if err := graph.CertifyStorageEdgeTombstones(ctx); !errors.Is(err, graphstore.ErrGenerationChanged) {
				t.Fatalf("uncertified revision-zero graph = %v", err)
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				// The runtime's normal initializer only writes service state.
				w.Put(append(graphstore.ServicePrefix(gen), 0x55), []byte("bootstrap"))
				if tc.nonempty {
					return rows.PutVertex(w, gen, "unexpected", graphstore.Vertex[string]{Value: "unowned"})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if tc.anotherRevision {
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					w.Put(append(graphstore.ServicePrefix(gen), 0x56), []byte("later revision"))
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			complete(graph, db)
			err = graph.CertifyStorageEdgeTombstones(ctx)
			switch {
			case tc.nonempty:
				if !errors.Is(err, graphstore.ErrInvalidRow) || graph.UsesSettledUnprojectedEdgeHeaders() {
					t.Fatalf("certified graph data introduced during bootstrap: %v", err)
				}
				return
			case tc.anotherRevision:
				if !errors.Is(err, graphstore.ErrGenerationChanged) || graph.UsesSettledUnprojectedEdgeHeaders() {
					t.Fatalf("certified a later application revision as bootstrap: %v", err)
				}
				return
			case err != nil:
				t.Fatal(err)
			}
			if db.CommittedRevision() != 1 || graph.UsesSettledUnprojectedEdgeHeaders() != tc.request {
				t.Fatalf("bootstrap revision=%d topology=%t requested=%t", db.CommittedRevision(), graph.UsesSettledUnprojectedEdgeHeaders(), tc.request)
			}
			if !tc.request {
				return
			}

			loop := EdgeKey[string]{Tail: "second", Head: "second"}
			deadline := at.Add(time.Hour)
			for i, key := range []EdgeKey[string]{{Tail: "first", Head: "second"}, {Tail: "second", Head: "third"}, loop} {
				stamp := hlc.Timestamp{WallNs: int64(i + 1), NodeID: node}
				item := EdgeItem[string]{Tail: key.Tail, Head: key.Head, ContribID: ContribID{byte(i + 1)}, Weight: 3}
				if key == loop {
					item.Expiration = deadline
				}
				tx, err := graph.TryStoredEdgeAppend(ctx, []EdgeItem[string]{item}, stamp, nil)
				if err != nil || tx == nil {
					t.Fatalf("Edge transaction %v = %v/%v", key, tx, err)
				}
				t.Cleanup(tx.Abort)
				keys := StorageKeys[string]{Edges: []EdgeKey[string]{key}}
				expected := graph.AppliedTombstoneWitnesses()
				published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					return tx.StoreRows(ctx, rows, snap, w, gen, keys)
				}, nil, expected)
				if err != nil {
					t.Fatal(err)
				}
				tx.StorageVerticesPublished(keys)
				keys.SkipImplicitVertices = true
				graph.StoragePublished(keys)
				if err := graph.StorageEdgeWritePublished(expected.Edge, published.Edge, keys); err != nil {
					t.Fatal(err)
				}
				if err := tx.StorageNewEdgesSettled(ctx); err != nil {
					t.Fatal(err)
				}
				tx.Commit()
				if graph.edges.count() != 0 || graph.storage.unprojectedEdgeCount != i+1 || graph.EdgeCount() != i+1 {
					t.Fatalf("published Edge left resident buckets or lost occupancy after %d writes", i+1)
				}
			}
			before := db.CommittedRevision()
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := graphstore.OpenExisting(ctx, dir, node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			recovered := restore(reopened)
			complete(recovered, reopened)
			if err := recovered.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			if !recovered.UsesSettledUnprojectedEdgeHeaders() || recovered.edges.count() != 0 ||
				recovered.EdgeCount() != 3 || recovered.VertexCount() != 3 || reopened.CommittedRevision() != before {
				t.Fatal("ordinary reopen changed write occupancy or rehydrated Edge buckets")
			}
			if weight, found := recovered.GetWeight("second", "third"); !found || weight != 3 {
				t.Fatalf("reopened Edge = %g/%t", weight, found)
			}
			if err := reopened.WithReadView(func(view *graphstore.ReadView) error {
				degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, loop.Tail)
				if err != nil || degree != (graphstore.TopologyDegree{In: 2, Out: 2}) {
					t.Fatalf("reopened shared endpoint incidence = %+v/%v", degree, err)
				}
				endpoint, present, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, loop.Tail)
				if err != nil || !present || !endpoint.Expiration.IsZero() {
					t.Fatalf("self-loop changed its permanent endpoint: %+v/%t/%v", endpoint, present, err)
				}
				source, present, err := rows.GetSource(view.Snapshot, view.Generation, graphstore.EdgeKey[string](loop), graphstore.SourceID{ContribID: ContribID{3}})
				if err != nil || !present || !source.Expiration.Equal(deadline) {
					t.Fatalf("self-loop changed its finite Source: %+v/%t/%v", source, present, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
