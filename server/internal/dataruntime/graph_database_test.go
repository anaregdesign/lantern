package dataruntime

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestRestoreGraphStorageBuildsSourceOrderBeforeRestoringLegacyCut(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, b graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(b, g, key.Tail, graphstore.Vertex[*pb.Vertex]{Value: &pb.Vertex{Key: key.Tail}}),
			rows.PutVertex(b, g, key.Head, graphstore.Vertex[*pb.Vertex]{Value: &pb.Vertex{Key: key.Head}}),
			rows.PutEdge(b, g, key, graphstore.Edge{LastOrdinal: 1}),
			rows.PutSource(b, g, key, graphstore.SourceID{Ordinal: 1}, graphstore.Source{Weight: 7}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	legacy, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	var saw int
	graph.EnableSearchIndex(func(_ string, _ *pb.Vertex) search.Document {
		cur, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		defer cur.Close()
		ready, err := rows.HasSourceOrder(cur.Snapshot, cur.Generation)
		if err != nil || !ready || cur.Revision != legacy.Revision || cur.Generation != legacy.Generation {
			t.Fatalf("Source order during restore: %v, %v, cut %d/%d", ready, err, cur.Generation, cur.Revision)
		}
		saw++
		return search.Text("")
	}, strings.Compare)
	if _, err := RestoreGraphStorage(ctx, graph, db); err != nil {
		t.Fatal(err)
	}
	if saw != 2 {
		t.Fatalf("restored Vertex count = %d", saw)
	}
	if ready, err := rows.HasSourceOrder(legacy.Snapshot, legacy.Generation); err != nil || ready {
		t.Fatalf("old cut observed Source migration: %v, %v", ready, err)
	}
	if weight, found := graph.GetWeight(key.Tail, key.Head); !found || weight != 7 {
		t.Fatalf("restored Edge = %v, %v", weight, found)
	}
}

func TestNamespacedRestoreBuildsTopologyBeforeOpeningGraph(t *testing.T) {
	for _, test := range []struct {
		name      string
		restore   func(context.Context, *graphcache.GraphCache[string, *pb.Vertex], *graphstore.DB) (TarpGraphStager, error)
		floorOnly bool
	}{
		{name: "GraphOnly", restore: RestoreNamespacedGraphOnlyStorage},
		{name: "Receipt", restore: RestoreNamespacedReceiptStorage},
		{name: "GraphOnly floor-only", restore: RestoreNamespacedGraphOnlyStorage, floorOnly: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			dir, node := t.TempDir(), hlc.NodeID{1}
			db, err := graphstore.Open(ctx, dir, node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			live := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:live"}
			elapsed := graphstore.EdgeKey[string]{Tail: live.Tail, Head: "data:elapsed"}
			stamp := hlc.Timestamp{WallNs: 2, NodeID: node}
			deadline := time.Now().Add(-time.Minute).UTC()
			floorKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: elapsed.Tail, Head: elapsed.Head}
			var startingEdges, expectedEdges int
			if !test.floorOnly {
				startingEdges, expectedEdges = 2, 1
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				for _, key := range []string{live.Tail, live.Head, elapsed.Head} {
					vertex := graphstore.Vertex[*pb.Vertex]{Value: &pb.Vertex{Key: key}, HLC: stamp}
					if key == live.Tail {
						vertex.Expiration = deadline.Add(time.Hour)
						vertex.Value.Expiration = timestamppb.New(vertex.Expiration)
					}
					if err := rows.PutVertex(w, gen, key, vertex); err != nil {
						return err
					}
				}
				if test.floorOnly {
					return rows.PutFloor(w, gen, floorKey, graphstore.Floor{HLC: stamp})
				}
				for _, edge := range []graphstore.EdgeKey[string]{live, elapsed} {
					source := graphstore.Source{HLC: stamp, Weight: 7}
					if edge == elapsed {
						source.Expiration = deadline
					}
					if err := errors.Join(
						rows.PutEdge(w, gen, edge, graphstore.Edge{HLC: stamp}),
						rows.PutSource(w, gen, edge, graphstore.SourceID{}, source),
					); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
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
			if ready, err := rows.HasTopologyStats(old.Snapshot, old.Generation); err != nil || ready {
				t.Fatalf("fixture already has certified topology: %t/%v", ready, err)
			}
			graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
			graph.RetainDanglingEdgeHistory()
			graphcache.EnableStorageKeyPrefixIndex(graph)
			if _, err := test.restore(ctx, graph, reopened); err != nil {
				t.Fatal(err)
			}
			if graph.VertexCount() != 3 || len(graph.SnapshotVertices()) != 0 || graph.UsesSettledUnprojectedEdgeHeaders() {
				t.Fatal("private restore allocated settled Vertex descriptors or started serving before certification")
			}
			if err := reopened.WithReadView(func(view *graphstore.ReadView) error {
				stats, err := view.Rows().VerifyTopology(ctx)
				if err != nil || stats.Edges != uint64(startingEdges) || view.Generation != old.Generation || view.Revision != old.Revision {
					t.Fatalf("derived build changed the application cut or lost an Edge: %+v/%v", stats, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for _, certify := range []func(context.Context) error{
				graph.CompleteStorageRecovery,
				graph.CertifyStorageVertexTombstones,
				graph.CertifyStorageContributionTombstones,
				graph.CertifyStorageEdgeTombstones,
			} {
				if err := certify(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if !graph.UsesSettledUnprojectedEdgeHeaders() || graph.EdgeCount() != expectedEdges ||
				(!test.floorOnly && !graph.UsesUnprojectedEdgePrefixCandidates([]graphcache.EdgeKey[string]{graphcache.EdgeKey[string](live)})) {
				t.Fatal("certified reopen retained the compatibility Edge projection or failed to normalize expiry")
			}
			if err := reopened.WithReadView(func(view *graphstore.ReadView) error {
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, floorKey)
				if err != nil || !found || floor.HLC != stamp {
					t.Fatalf("normalized Edge floor = %+v/%t/%v", floor, found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !test.floorOnly {
				if weight, found := graph.GetWeight(live.Tail, live.Head); !found || weight != 7 {
					t.Fatalf("cold Edge read = %v/%t", weight, found)
				}
				if source, found, err := rows.GetSource(old.Snapshot, old.Generation, elapsed, graphstore.SourceID{}); err != nil || !found || !source.Expiration.Equal(deadline) {
					t.Fatalf("reopen changed the borrowed old Source = %+v/%t/%v", source, found, err)
				}
			}
		})
	}
}

func TestRestoreGraphStorageCommitsExpiryAfterRuntimeIdentityCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		dir := t.TempDir()
		const key = "expired"
		deadline := time.Now().Add(time.Second)
		rt, executor := newStagedGraphFirstVertexRuntime(t, dir)
		if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key, Expiration: timestamppb.New(deadline)}}); err != nil {
			t.Fatal(err)
		}
		if err := rt.Close(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Until(deadline))

		db, err := graphstore.OpenExisting(ctx, dir, hlc.NodeID{1})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		rows, err := graphstorage.Rows()
		if err != nil {
			t.Fatal(err)
		}
		old, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := old.Close(); err != nil {
				t.Error(err)
			}
		}()
		original, found, err := rows.GetVertexMetadata(old.Snapshot, old.Generation, key)
		if err != nil || !found || original.HLC == (hlc.Timestamp{}) || !original.Expiration.Equal(deadline) {
			t.Fatalf("expected the elapsed stamped Vertex before certification: %+v/%t/%v", original, found, err)
		}
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
		stage, err := RestoreGraphStorage(ctx, graph, db)
		if err != nil {
			t.Fatal(err)
		}
		if count, _ := graph.CausalBarrierCounts(); count != 0 {
			t.Fatalf("startup validation exposed %d synthetic D3 floors", count)
		}
		log := mutationlog.Options{Capacity: 16}
		if _, err := NewTarpGraphServingRuntime(ctx, graph, db, log, stage, keyspace.Version); err == nil {
			t.Fatal("startup accepted a mismatched namespace")
		}
		if revision := db.CommittedRevision(); revision != old.Revision {
			t.Fatalf("rejected startup reclaimed the Vertex: revision %d -> %d", old.Revision, revision)
		}
		ready, err := NewTarpGraphServingRuntime(ctx, graph, db, log, stage, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ready.Close() })
		if count, _ := graph.CausalBarrierCounts(); graph.VertexCount() != 0 || count != 1 || graph.CausalMetadataStats().VertexEntries != 1 || ready.Executor().LocalSeq(hlc.NodeID{1}) != 1 {
			t.Fatal("certified runtime did not restore the causal floor and relay position")
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key})
			if err != nil || !found || floor.HLC != original.HLC {
				t.Fatalf("committed startup D3 = %+v/%t/%v", floor, found, err)
			}
			if _, found, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, key); err != nil || found {
				t.Fatalf("expired Vertex remains after certification: %t/%v", found, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, found, err := rows.GetVertexMetadata(old.Snapshot, old.Generation, key); err != nil || !found {
			t.Fatalf("startup invalidated the old pin: %t/%v", found, err)
		}
	})
}

func TestOpenReceiptDatabasePreservesNamespacedCutOnRefusal(t *testing.T) {
	cfg := durableRuntimeTestConfig(filepath.Join(t.TempDir(), "data"))
	cfg.NamespaceFormat = keyspace.Version
	rt, err := OpenReceiptDatabase(t.Context(), cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	executor := rt.Executor().WithTombstoneTTL(time.Hour)
	peer := rt.Replication()
	if err := rt.CertifyInstallation(executor, peer); err != nil {
		t.Fatal(err)
	}
	const key = "data:sys:client"
	if _, err := executor.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}); err != nil {
		t.Fatal(err)
	}
	cut := func(runtime *ServingRuntime) (uint64, TarpBackupWitness) {
		t.Helper()
		view, err := runtime.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		defer view.Close()
		witness, err := runtime.TarpBackupWitness(view.Snapshot, view.Generation)
		if err != nil {
			t.Fatal(err)
		}
		return view.Revision, witness
	}
	revision, witness := cut(rt)
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	wrong := cfg
	wrong.NamespaceFormat = ""
	wrong.Now = cfg.Now.Add(time.Minute)
	wrong.Receipt.ClockHighWater = wrong.Now
	if reopened, err := OpenReceiptDatabase(t.Context(), wrong, false); err == nil {
		_ = reopened.Close()
		t.Fatal("unclassified restart accepted the namespaced database")
	}
	reopened, err := OpenReceiptDatabase(t.Context(), cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if gotRev, gotWitness := cut(reopened); gotRev != revision || gotWitness != witness {
		t.Fatalf("rejected restart changed the durable cut: revision %d -> %d, witness %+v -> %+v", revision, gotRev, witness, gotWitness)
	}
	if value, ok := reopened.graph.GetVertex(key); !ok || value.GetKey() != key || reopened.DataNamespaceFormat() != keyspace.Version {
		t.Fatal("classified graph identity did not survive restart")
	}
}
