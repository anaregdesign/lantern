package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestSelectedGraphOnlyStorageKeepsConnectedOmission(t *testing.T) {
	for _, tc := range []struct {
		name          string
		replay        bool
		wrongWitness  bool
		legacyWitness bool
		elapsedVertex bool
	}{
		{name: "replacement"},
		{name: "replay", replay: true},
		{name: "replacement_legacy", legacyWitness: true},
		{name: "replacement_wrong_edge_cut", wrongWitness: true},
		{name: "replacement_normalizes_expiry", elapsedVertex: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			node := hlc.NodeID{1}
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
			at := time.Now().UTC()
			pair := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			stamp := hlc.Timestamp{WallNs: 1, NodeID: node}
			original := graphstore.Vertex[string]{Value: "old", HLC: stamp}
			head := graphstore.Vertex[string]{Value: "head", HLC: stamp, Expiration: at.Add(time.Hour)}
			writeGraph := func(w graphstore.Writer, gen uint64, tail graphstore.Vertex[string]) error {
				return errors.Join(
					rows.PutVertex(w, gen, pair.Tail, tail),
					rows.PutVertex(w, gen, pair.Head, head),
					putTestResetEdge(rows, w, gen, pair, graphstore.Edge{HLC: stamp}, graphstore.Source{HLC: stamp, Weight: 3}),
					rows.MarkSourceOrder(w, gen),
					rows.MarkIncomingEdgeIndex(w, gen),
				)
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return writeGraph(w, gen, original)
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTopologyStats(ctx); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			graph := NewGraphCacheWithStaging[string, string](0)
			graph.applicationClock = func() time.Time { return at }
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := old.Close(); err != nil {
					t.Error(err)
				}
			})
			if err := graph.restoreGraphOnlyStorageForServing(ctx, rows, old, true); err != nil {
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
			if graph.vertices.Count() != 1 {
				t.Fatal("certified startup retained the permanent descriptor")
			}
			previous := graph.AppliedTombstoneWitnesses()
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			updated := graphstore.Vertex[string]{Value: "new", HLC: hlc.Timestamp{WallNs: 2, NodeID: node}}
			var begin func() (*SelectedStorageRebuild[string, string], error)
			if tc.replay {
				if err := graph.BeginStorageGraphSnapshotReplay(ctx); err != nil {
					t.Fatal(err)
				}
				replay, err := graph.BeginStoredSnapshotVertexReplay(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(replay.Put(pair.Tail, updated.Value, updated.Expiration, updated.HLC), replay.Close()); err != nil {
					t.Fatal(err)
				}
				cutoff, err := graph.WriteGraphOnlyReplayStorageGeneration(ctx, rows, target)
				if err != nil {
					t.Fatal(err)
				}
				if err := target.BuildTombstoneDeadlines(ctx); err != nil {
					t.Fatal(err)
				}
				projection, err := graph.PrepareGraphOnlyReplayVertexProjection(ctx, target, cutoff)
				if err != nil {
					t.Fatal(err)
				}
				begin = func() (*SelectedStorageRebuild[string, string], error) {
					return projection.Begin(graph, target)
				}
			} else {
				base, err := graph.CertifyColdVertexSnapshotBase(ctx, rows, old)
				if err != nil || base == nil {
					t.Fatalf("old connected projection is not qualified: %v", err)
				}
				if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
					if err := writeGraph(w, gen, updated); err != nil {
						return err
					}
					if tc.elapsedVertex {
						return rows.PutVertex(w, gen, "zz-elapsed", graphstore.Vertex[string]{Value: "expired", HLC: stamp, Expiration: at})
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := target.BuildTopologyStats(ctx); err != nil {
					t.Fatal(err)
				}
				if err := target.BuildTombstoneDeadlines(ctx); err != nil {
					t.Fatal(err)
				}
				if err := rows.SealStagedGraph(ctx, target, at); err != nil {
					t.Fatal(err)
				}
				begin = func() (*SelectedStorageRebuild[string, string], error) {
					return graph.BeginSelectedGraphOnlyStorageRebuild(base, target, at)
				}
			}
			before := graph.vertices
			stage, err := begin()
			if err != nil {
				t.Fatal(err)
			}
			refused := errors.New("refuse selected marker")
			view, _, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx,
				func(_, _ uint64, _ *tarp.Snapshot) error { return refused }, previous)
			stage.Abort()
			if view != nil || selected || !errors.Is(err, refused) || graph.vertices != before || graph.StorageError() != nil {
				t.Fatalf("refused selector altered projection: %v/%t/%v", view, selected, err)
			}
			stage, err = begin()
			if err != nil {
				t.Fatal(err)
			}
			defer stage.Abort()
			view, published, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx, nil, previous)
			if err != nil || !selected {
				t.Fatalf("select graph: %t/%v", selected, err)
			}
			// An unrelated service revision after selection must not replace
			// the immutable Graph cut used by this completion.
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				w.Put(append(graphstore.ServicePrefix(gen), 42), []byte("later"))
				return nil
			}); err != nil || db.CommittedRevision() <= view.Revision {
				t.Fatalf("advance service revision after selector: %v", err)
			}
			var selectedErr error
			switch {
			case tc.wrongWitness:
				published.Edge = previous.Edge
				selectedErr = stage.CompletePinnedWithTombstoneWitnesses(ctx, view, nil, previous, published)
			case tc.legacyWitness:
				selectedErr = stage.CompletePinned(ctx, view, nil)
			default:
				selectedErr = stage.CompletePinnedWithTombstoneWitnesses(ctx, view, nil, previous, published)
			}
			if vertex, found, err := rows.GetVertex(old.Snapshot, old.Generation, pair.Tail); err != nil || !found || vertex != original {
				t.Fatalf("old pinned cut = %+v/%t/%v", vertex, found, err)
			}
			if tc.wrongWitness {
				if !errors.Is(selectedErr, graphstore.ErrInvalidRow) || graph.StorageError() == nil || graph.vertices != before {
					t.Fatalf("contradictory selected Edge witness did not fence before rebuilding: %v/%v", selectedErr, graph.StorageError())
				}
				return
			}
			if selectedErr != nil {
				t.Fatal(selectedErr)
			}
			_, _, resident, _ := graph.vertices.PeekResident(pair.Tail)
			_, deadline, finite, cold := graph.vertices.PeekResident(pair.Head)
			if resident != (tc.legacyWitness || tc.elapsedVertex) || !finite || !cold || !deadline.Equal(head.Expiration) ||
				!graph.storage.omitsPermanentConnectedVertices || graph.VertexCount() != 2 || graph.EdgeCount() != 1 {
				t.Fatalf("selected projection: permanent resident=%t finite=%t/%t/%v vertices=%d edges=%d",
					resident, finite, cold, deadline, graph.VertexCount(), graph.EdgeCount())
			}
			if value, found, err := graph.ReadVertex(pair.Tail); err != nil || !found || value != updated.Value {
				t.Fatalf("selected Vertex = %q/%t/%v", value, found, err)
			}
			if weight, found := graph.GetWeight(pair.Tail, pair.Head); !found || weight != 3 {
				t.Fatalf("selected Edge = %v/%t", weight, found)
			}
			if !tc.legacyWitness && graph.AppliedTombstoneWitnesses() != published {
				t.Fatal("Graph locks released before acknowledging the selected witnesses")
			}
		})
	}
}
