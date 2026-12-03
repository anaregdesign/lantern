package graphcache

import (
	"errors"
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
		{name: "elapsed Source", request: true, normalize: "Source"},
		{name: "empty Edge", request: true, normalize: "Edge"},
		{name: "elapsed Vertex", request: true, normalize: "Vertex"},
		{name: "elapsed Edge D4", request: true, normalize: "Edge D4"},
		{name: "elapsed Vertex D4", request: true, normalize: "Vertex D4"},
		{name: "elapsed Contribution D4", request: true, normalize: "Contribution D4"},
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
			if reopened.CommittedRevision() != old.Revision || graph.storage.settledEdgeHeaderLineage != old.Lineage() ||
				graph.EdgeCount() != 2 || graph.VertexCount() != 3 || causal.EdgeEntries != 3 {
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
				if _, _, present, cold := graph.vertices.PeekResident(key); present != (key == finite) || present && !cold {
					t.Fatalf("startup descriptor %q = %t/%t", key, present, cold)
				}
				if value, found, err := graph.ReadVertex(key); err != nil || !found || value != key {
					t.Fatalf("durable Vertex %q = %q/%t/%v", key, value, found, err)
				}
			}
			if weight, found := graph.GetWeight(edge.Tail, edge.Head); !found || weight != 3 {
				t.Fatalf("durable Edge weight = %g/%t", weight, found)
			}
		})
	}
}
