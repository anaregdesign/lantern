package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStorageEdgeEndpointRevivalRequiresExactPostimage(t *testing.T) {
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
	stamp := hlc.Timestamp{WallNs: 1}
	start := time.Now()
	elapsed, deadline := start.Add(-time.Second), start.Add(time.Hour)
	writeVertex := func(row graphstore.Vertex[string]) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.PutVertex(w, gen, "revived", row)
		}); err != nil {
			t.Fatal(err)
		}
	}
	writeVertex(graphstore.Vertex[string]{Value: "before", HLC: stamp, Expiration: elapsed})
	graph := NewGraphCacheWithStaging[string, string](0)
	now := elapsed.Add(-time.Second)
	graph.applicationClock = func() time.Time { return now }
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(graph.RestoreStorage(ctx, rows, old), old.Close()); err != nil {
		t.Fatal(err)
	}
	now = start
	edge := EdgeItem[string]{Tail: "revived", Head: "new", ContribID: ContribID{1}, Weight: 3, Expiration: deadline}
	result, effects, err := graph.AddEdgesCapturingStorageEffects(ctx, []EdgeItem[string]{edge}, hlc.Timestamp{WallNs: 2}, nil)
	captured := effects.EndpointRevivals
	if err != nil || len(result) != 1 || !result[0].Accepted || len(captured) != 1 {
		t.Fatalf("applied Add = %+v with revival %+v, err=%v", result, captured, err)
	}
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{{Tail: edge.Tail, Head: edge.Head}}, EdgeRemovals: effects.Floors}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutVertex(w, gen, edge.Head, graphstore.Vertex[string]{Expiration: deadline})
	}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []graphstore.Vertex[string]{
		{Expiration: deadline.Add(time.Second), HLC: stamp},
		{Expiration: deadline, HLC: hlc.Timestamp{WallNs: 3}},
		{Expiration: deadline, HLC: stamp, Value: "different"},
	} {
		writeVertex(bad)
		graph.StorageEdgeEndpointRevivalsPublished(keys, captured)
		if value, expiry, present, cold := graph.vertices.PeekResident(edge.Tail); value != "" || !expiry.Equal(deadline) || !present || cold || graph.vertexHLC[edge.Tail] != stamp {
			t.Fatalf("mismatched durable row %+v released the applied Vertex: %q/%v/%t/%t", bad, value, expiry, present, cold)
		}
	}
	if err := db.UpdateRows(ctx, func(gen uint64, snapshot *tarp.Snapshot, w graphstore.Writer) error {
		return graph.StoreRows(ctx, rows, snapshot, w, gen, keys)
	}); err != nil {
		t.Fatal(err)
	}
	graph.StorageEdgeEndpointRevivalsPublished(keys, captured)
	if _, expiry, present, cold := graph.vertices.PeekResident(edge.Tail); !expiry.Equal(deadline) || !present || !cold || graph.VertexHLCCount() != 0 {
		t.Fatalf("matched durable row failed to release the Vertex: %v/%t/%t", expiry, present, cold)
	}
}

func TestGraphFirstAddPreservesOmittedPermanentEndpoint(t *testing.T) {
	ctx := t.Context()
	for _, protected := range []bool{true, false} {
		name := "implicit"
		if protected {
			name = "protected"
		}
		t.Run(name, func(t *testing.T) {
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
			before := graphstore.Vertex[string]{Value: "preserve original", HLC: hlc.Timestamp{WallNs: 8}}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(rows.PutVertex(w, gen, tail, before), rows.PutVertex(w, gen, head, before))
			}); err != nil {
				t.Fatal(err)
			}
			graph := NewGraphCacheWithStaging[string, string](0)
			graph.RetainDanglingEdgeHistory()
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				return graph.restoreActiveStorage(ctx, rows, view, restoreStorageSparseStartup)
			}); err != nil {
				t.Fatal(err)
			}
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if graph.vertices.Count() != 0 || graph.VertexCount() != 2 {
				t.Fatal("startup did not omit two permanent isolated descriptors")
			}
			item := EdgeItem[string]{Tail: tail, Head: head, Weight: 3, ContribID: ContribID{1},
				Expiration: time.Now().Add(time.Hour), NoEndpointCreation: protected}
			var admission *WriteAdmission
			if protected {
				admission = &WriteAdmission{RequireLiveEndpoints: true}
				missing := item
				missing.Head = "absent"
				if _, _, err := graph.AddEdgesCapturingStorageEffects(ctx, []EdgeItem[string]{item, missing}, hlc.Timestamp{WallNs: 10}, admission); !errors.Is(err, ErrEdgeEndpointNotLive) {
					t.Fatalf("mixed invalid Add = %v", err)
				}
				if graph.vertices.Count() != 0 || graph.EdgeCount() != 0 {
					t.Fatal("refused batch materialized an unapplied endpoint")
				}
			}
			got, effects, err := graph.AddEdgesCapturingStorageEffects(ctx, []EdgeItem[string]{item, item}, hlc.Timestamp{WallNs: 10}, admission)
			revivals := effects.EndpointRevivals
			if err != nil || len(got) != 2 || !got[0].Accepted || got[1].Accepted || got[0].Effective != 3 || got[1].Effective != 3 || len(revivals) != 0 {
				t.Fatalf("original and duplicate Add = %+v, revivals %+v, %v", got, revivals, err)
			}
			if graph.vertices.Count() != 2 || graph.VertexCount() != 2 || graph.EdgeCount() != 1 {
				t.Fatal("applied Add changed the Vertex count or missed required retention")
			}
			key := EdgeKey[string]{Tail: tail, Head: head}
			if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				return graph.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Edges: []EdgeKey[string]{key}, SkipImplicitVertices: protected, EdgeRemovals: effects.Floors})
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				for _, endpoint := range []string{tail, head} {
					got, found, err := rows.GetVertex(view.Snapshot, view.Generation, endpoint)
					if err != nil || !found || got != before {
						t.Fatalf("original %q = %+v/%v/%v", endpoint, got, found, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
