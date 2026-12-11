package graphcache

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestDisjointEdgeEndpointChecksAbsentPredecessorBeforeAttachment(t *testing.T) {
	ctx := t.Context()
	const absent, settled = "future", "a"
	graph, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, nil)
	if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	preimages := make(map[string]storedVertexPhysicalRow)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		for _, key := range []string{absent, settled} {
			row, err := graph.storage.checkedVertexRow(ctx, view, key)
			if err != nil {
				return err
			}
			preimages[key] = row
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check := func(key string) error {
		t.Helper()
		return db.WithReadView(func(view *graphstore.ReadView) error {
			return graph.checkStoredDisjointEdgeEndpoints(ctx, view, map[EdgeKey[string]]struct{}{{Tail: key, Head: key}: {}}, preimages)
		})
	}
	if err := check(absent); err != nil {
		t.Fatalf("the original absence did not match: %v", err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range []string{absent, settled} {
			if err := rows.PutVertex(&corruptVertexRowWriter{Writer: w, corruptAt: 1}, gen, key, graphstore.Vertex[string]{}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := check(absent); !errors.Is(err, graphstore.ErrInvalidRow) || !strings.Contains(err.Error(), "Vertex preimage changed") {
		t.Fatalf("a newly selected pair should refuse through its header, before checking its malformed attachment: %v", err)
	}
	if err := check(settled); !errors.Is(err, graphstore.ErrInvalidRow) || strings.Contains(err.Error(), "Vertex preimage changed") {
		t.Fatalf("a matched header with a corrupted attachment should still fail full verification: %v", err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutVertex(&dropMixedVertexAttachment{Writer: w}, gen, absent, graphstore.Vertex[string]{})
	}); err != nil {
		t.Fatal(err)
	}
	if err := check(absent); !errors.Is(err, graphstore.ErrInvalidRow) || !strings.Contains(err.Error(), "unpaired Vertex header and attachment") {
		t.Fatalf("absence accepted a corrupted pair: %v", err)
	}
}

func TestEdgeEndpointConstraints(t *testing.T) {
	now := time.Now()
	c := NewGraphCache[string, string](time.Hour)
	c.RetainDanglingEdgeHistory()
	c.applicationClock = func() time.Time { return now }
	if err := c.PutVertexWithExpiration("tail", "tail value", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := c.PutVertexWithExpiration("head", "head value", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, required := range []bool{false, true} {
		for _, head := range []string{"head", "missing"} {
			c.mu.Lock()
			err := c.validateEdgeEndpointsLocked([]EdgeItem[string]{{Tail: "tail", Head: head}}, now, &WriteAdmission{RequireLiveEndpoints: required})
			c.mu.Unlock()
			wantMissing := required && head == "missing"
			if errors.Is(err, ErrEdgeEndpointNotLive) != wantMissing {
				t.Fatalf("required=%v/head=%s: %v", required, head, err)
			}
		}
	}
	c.mu.Lock()
	err := c.validateEdgeEndpointsLocked([]EdgeItem[string]{{Tail: "tail", Head: "head"}}, now.Add(time.Minute), &WriteAdmission{RequireLiveEndpoints: true})
	c.mu.Unlock()
	if !errors.Is(err, ErrEdgeEndpointNotLive) {
		t.Fatalf("expired endpoints: %v", err)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("storage mode changed after writes")
		}
	}()
	c.RetainDanglingEdgeHistory()
}

func TestRetainedEdgeHistoryPolicyInspection(t *testing.T) {
	c := NewGraphCache[string, string](time.Hour)
	if c.RetainsDanglingEdgeHistory() {
		t.Fatal("retained history enabled by default")
	}
	c.RetainDanglingEdgeHistory()
	if !c.RetainsDanglingEdgeHistory() {
		t.Fatal("retained history policy not observable at composition")
	}
}

func TestImplicitEdgeWritesPreserveConnectedOmittedEndpoints(t *testing.T) {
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
	stamp := hlc.Timestamp{WallNs: 8}
	vertex := graphstore.Vertex[string]{Value: "permanent endpoint", HLC: stamp}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(rows.PutVertex(w, gen, key.Tail, vertex), rows.PutVertex(w, gen, key.Head, vertex),
			putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp}, graphstore.Source{Weight: 1, HLC: stamp}),
			rows.MarkSourceOrder(w, gen))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.RetainDanglingEdgeHistory()
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(graph.CompleteStorageRecovery(ctx), graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	if !graph.vertices.Detach(key.Tail) || !graph.vertices.Detach(key.Head) {
		t.Fatal("fixture requires two omitted connected endpoints")
	}
	persist := func(floors AppliedEdgeRemovals[string], wantWeight float32) {
		t.Helper()
		keys := StorageKeys[string]{Edges: []EdgeKey[string]{EdgeKey[string](key)}, EdgeRemovals: floors}
		previous := graph.AppliedTombstoneWitnesses()
		published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return graph.StoreRows(ctx, rows, snap, w, gen, keys)
		}, nil, previous)
		if err != nil {
			t.Fatal(err)
		}
		if err := graph.StorageEdgeWritePublished(previous.Edge, published.Edge, keys); err != nil {
			t.Fatal(err)
		}
		graph.StoragePublished(keys)
		if graph.vertices.Count() != 0 || graph.VertexCount() != 2 {
			t.Fatalf("implicit write installed a resident Vertex or changed count: slots=%d count=%d", graph.vertices.Count(), graph.VertexCount())
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			for _, endpoint := range []string{key.Tail, key.Head} {
				got, exists, err := rows.GetVertex(view.Snapshot, view.Generation, endpoint)
				if err != nil || !exists || got != vertex {
					t.Fatalf("changed implicit Vertex %q: %+v/%t/%v", endpoint, got, exists, err)
				}
			}
			edge, err := rows.OrderedEdgeAt(ctx, view.Rows(), key, time.Now())
			if err != nil || !edge.Found || edge.Weight != wantWeight {
				t.Fatalf("Edge after implicit write: %+v/%v", edge, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	item := EdgeItem[string]{Tail: key.Tail, Head: key.Head, Weight: 2, ContribID: ContribID{1}, Expiration: time.Now().Add(time.Hour)}
	added, add, err := graph.AddEdgesCapturingStorageEffects(ctx, []EdgeItem[string]{item}, hlc.Timestamp{WallNs: 9}, nil)
	if err != nil || len(added) != 1 || !added[0].Accepted || len(add.EndpointRevivals) != 0 {
		t.Fatalf("implicit Add = %+v/%v", added, err)
	}
	persist(add.Floors, 3)
	item.ContribID, item.Weight = ContribID{}, 4
	put, reset, err := graph.PutEdgesCapturingStorageEffects(ctx, []EdgeItem[string]{item}, hlc.Timestamp{WallNs: 10}, nil, true)
	if err != nil || len(put) != 1 || put[0] != PutOutcomeAppliedAndLive {
		t.Fatalf("implicit Put = %+v/%v", put, err)
	}
	persist(reset.Removals, 4)

	item.Tail, item.Head, item.ContribID = key.Head, key.Tail, ContribID{2}
	reverse := EdgeKey[string]{Tail: item.Tail, Head: item.Head}
	tx, err := graph.BeginStoredEdgeAdd(ctx, []EdgeItem[string]{item}, hlc.Timestamp{WallNs: 11}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if got := tx.Result(); len(got) != 1 || !got[0].Accepted || got[0].Effective != 4 {
		t.Fatalf("implicit staged Add = %+v", got)
	}
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{reverse}}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return tx.StoreRows(ctx, rows, snap, w, gen, keys)
	}); err != nil {
		t.Fatal(err)
	}
	graph.StoragePublished(keys)
	tx.Commit()
	if graph.VertexCount() != 2 || graph.EdgeCount() != 2 {
		t.Fatalf("staged Add counts: Vertices=%d, Edges=%d", graph.VertexCount(), graph.EdgeCount())
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		for _, endpoint := range []string{key.Tail, key.Head} {
			got, exists, err := rows.GetVertex(view.Snapshot, view.Generation, endpoint)
			if err != nil || !exists || got != vertex {
				t.Fatalf("changed staged-Add Endpoint %q: %+v/%t/%v", endpoint, got, exists, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
