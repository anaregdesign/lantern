package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredEdgeDetailsReadUnprojectedHeaderOnTheSamePin(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	key := EdgeKey[string]{Tail: "a", Head: "b"}
	reverse := EdgeKey[string]{Tail: "b", Head: "a"}
	c, db, rows := newStoredEdgeReadTestGraph(t, now.Add(time.Hour), func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, _ graphstore.EdgeKey[string]) error {
		return putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string](reverse), graphstore.Edge{}, graphstore.Source{Weight: 3})
	})
	if err := errors.Join(c.CertifyStorageVertexTombstones(ctx), c.CertifyStorageEdgeTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		prepareTestUnprojectedEdges(t, c, view, key)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := EdgeDetail{Weight: 1 << 24, Found: true}
	assertStoredEdgeReadDetails(t, c, key, want)
	got := c.GetEdgeDetails([]EdgeKey[string]{reverse, key, reverse, key})
	if got[0] != (EdgeDetail{Weight: 3, Found: true}) || got[1] != want || got[2] != got[0] || got[3] != want {
		t.Fatalf("mixed projected and durable-only Edge results = %+v", got)
	}
	if !c.vertices.Detach(key.Head) {
		t.Fatal("fixture did not remove the connected Vertex descriptor")
	}
	got = c.GetEdgeDetails([]EdgeKey[string]{reverse, key})
	if got[0] != (EdgeDetail{Weight: 3, Found: true}) || got[1] != want {
		t.Fatalf("full durable endpoint degree did not cover both Edge projections: %+v", got)
	}
	entries := []edgeReadBucket[string]{{key: key}}
	c.mu.RLock()
	read := c.pinOmittedEdgeEndpointsLocked(entries)
	c.mu.RUnlock()
	defer func() {
		if err := read.close(); err != nil {
			t.Error(err)
		}
	}()
	if read.view == nil || !entries[0].hasStoredHeader {
		t.Fatal("durable-only request did not capture its original header")
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{Expiration: now})
	}); err != nil {
		t.Fatal(err)
	}
	assertStoredEdgeReadDetails(t, c, key, EdgeDetail{})
	if detail := c.settledEdgeDetailOnCutLocked(read.view, key, entries[0].storedHeader, now); detail != want {
		t.Fatalf("old pin took the later endpoint expiration: %+v", detail)
	}
	if c.edges.bucket(key.Tail, key.Head) != nil || c.EdgeCount() != 2 {
		t.Fatal("reading the settled header changed residency or occupancy")
	}
}

func TestStoredEdgeDetailsUseOneCertifiedOmittedEndpointCut(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	sourceDeadline := now.Add(time.Hour)
	endpointDeadline := now.Add(2 * time.Hour)
	c, db, rows := newStoredEdgeReadTestGraph(t, endpointDeadline, func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, key graphstore.EdgeKey[string]) error {
		for _, item := range []struct {
			id         byte
			stamp      int64
			weight     float32
			expiration time.Time
		}{
			{3, 2, 1, time.Time{}},
			{2, 3, -(1 << 24), time.Time{}},
			{1, 4, 3, sourceDeadline},
			{4, 5, 8, time.Time{}},
		} {
			id := graphstore.SourceID{ContribID: ContribID{item.id}}
			source := graphstore.Source{Weight: item.weight, Expiration: item.expiration, HLC: hlc.Timestamp{WallNs: item.stamp}}
			if err := rows.ReplaceSource(w, gen, key, id, nil, &source); err != nil {
				return err
			}
		}
		return nil
	})
	key := EdgeKey[string]{Tail: "a", Head: "b"}
	want := EdgeDetail{Weight: 11, Found: true}
	assertStoredEdgeReadDetails(t, c, key, want)
	if !c.vertices.Detach(key.Head) {
		t.Fatal("fixture did not detach the permanent connected descriptor")
	}
	assertStoredEdgeReadDetails(t, c, key, EdgeDetail{})
	if err := c.CertifyStorageVertexTombstones(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertStoredEdgeReadDetails(t, c, key, want)
	if c.vertices.Count() != 1 {
		t.Fatalf("expected only the finite descriptor to remain, got %d", c.vertices.Count())
	}

	c.mu.RLock()
	defer c.mu.RUnlock()
	bucket := c.edges.bucket(key.Tail, key.Head)
	read := c.pinOmittedEdgeEndpointsLocked([]edgeReadBucket[string]{{key: key, weight: bucket}})
	defer func() {
		if err := read.close(); err != nil {
			t.Error(err)
		}
	}()
	if read.view == nil {
		t.Fatal("omitted endpoints did not borrow a certified cut")
	}
	if !c.edgeEndpointLiveLocked(key.Tail, read.endpoints, sourceDeadline) ||
		c.edgeEndpointLiveLocked(key.Tail, read.endpoints, endpointDeadline) {
		t.Fatal("endpoint did not use the certified expiration at the observation boundary")
	}
	// A later physical source must not enter a fold for these endpoint proofs.
	if err := db.UpdateRows(t.Context(), func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		id := graphstore.SourceID{ContribID: ContribID{5}}
		source := graphstore.Source{Weight: 5, HLC: hlc.Timestamp{WallNs: 6}}
		return rows.ReplaceSource(w, gen, graphstore.EdgeKey[string](key), id, nil, &source)
	}); err != nil {
		t.Fatal(err)
	}
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	if !bucket.cold {
		t.Fatal("combined read hydrated the cold bucket")
	}
	if got := c.edgeDetailOnOmittedCutLocked(read.view, key, bucket, sourceDeadline); got != (EdgeDetail{Weight: 8, Found: true}) {
		t.Fatalf("same-pin fold with an expired source = %+v, want weight 8", got)
	}
}

func TestStoredEdgeDetailsRespectPendingGraphFirstOwnership(t *testing.T) {
	for _, structural := range []bool{false, true} {
		name := "existing bucket"
		if structural {
			name = "unpublished incident bucket"
		}
		t.Run(name, func(t *testing.T) {
			c, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, nil)
			if err := c.CertifyStorageVertexTombstones(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := c.CertifyStorageEdgeTombstones(t.Context()); err != nil {
				t.Fatal(err)
			}
			old := EdgeKey[string]{Tail: "a", Head: "b"}
			item := EdgeItem[string]{Tail: old.Tail, Head: old.Head, Weight: 3, ContribID: ContribID{1}, NoEndpointCreation: true}
			if structural {
				item.Tail, item.Head = item.Head, item.Tail
			}
			pending := EdgeKey[string]{Tail: item.Tail, Head: item.Head}
			keys := StorageKeys[string]{Edges: []EdgeKey[string]{pending}}
			stage, err := c.TryStoredEdgeBatchAppendOverPending(t.Context(), []EdgeItem[string]{item}, hlc.Timestamp{WallNs: 2})
			if err != nil || stage == nil {
				t.Fatalf("stage = %v/%v", stage, err)
			}
			defer stage.Abort()
			// A definite WAL refusal leaves the accepted graph-first Source in
			// its exact journal until repair can publish it.
			failure := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject GraphFirst WAL")}
			if err := db.UpdateRows(t.Context(), func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				if err := stage.StoreRows(t.Context(), rows, snap, w, gen, keys); err != nil {
					return err
				}
				return failure
			}); !errors.Is(err, failure) {
				t.Fatalf("WAL refusal = %v", err)
			}
			if err := stage.RetainStoredEdgeAppend(true); err != nil {
				t.Fatal(err)
			}
			owner := stage.StoredEdgeAddOwner()
			if owner == nil {
				t.Fatal("fixture has no retained GraphFirst journal owner")
			}
			stage.Commit()
			resident := EdgeDetail{Weight: (1 << 24) + 4, Found: true}
			if structural {
				resident.Weight = 3
			}
			assertStoredEdgeReadDetails(t, c, pending, resident)
			if !c.vertices.Detach(old.Tail) {
				t.Fatal("fixture did not detach the shared connected endpoint")
			}
			if structural {
				assertStoredEdgeReadDetails(t, c, old, EdgeDetail{Weight: 1 << 24, Found: true})
			}
			assertStoredEdgeReadDetails(t, c, pending, resident)
			if err := db.UpdateRows(t.Context(), func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				return owner.StoreRows(t.Context(), rows, snap, w, gen, keys)
			}); err != nil {
				t.Fatal(err)
			}
			owner.StoragePublished()
			assertStoredEdgeReadDetails(t, c, pending, resident)
			if structural {
				assertStoredEdgeReadDetails(t, c, old, EdgeDetail{Weight: 1 << 24, Found: true})
			}
		})
	}
}
