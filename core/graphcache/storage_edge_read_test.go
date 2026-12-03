package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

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
	if !c.vertices.Detach(key.Head) || !c.vertices.Detach(key.Tail) {
		t.Fatal("fixture did not detach both connected descriptors")
	}
	assertStoredEdgeReadDetails(t, c, key, EdgeDetail{})
	if err := c.CertifyStorageVertexTombstones(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertStoredEdgeReadDetails(t, c, key, want)
	if c.vertices.Count() != 0 {
		t.Fatalf("read installed %d connected descriptors", c.vertices.Count())
	}

	c.mu.RLock()
	defer c.mu.RUnlock()
	bucket := c.edges.bucket(key.Tail, key.Head)
	cut, omitted := c.pinOmittedEdgeEndpointsLocked([]edgeReadBucket[string]{{key: key, weight: bucket}})
	if cut == nil {
		t.Fatal("omitted endpoints did not borrow a certified cut")
	}
	defer func() {
		if err := cut.Close(); err != nil {
			t.Error(err)
		}
	}()
	if !c.edgeEndpointLiveLocked(key.Tail, omitted, sourceDeadline) ||
		c.edgeEndpointLiveLocked(key.Tail, omitted, endpointDeadline) {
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
	if got := c.edgeDetailOnOmittedCutLocked(cut, key, bucket, sourceDeadline); got != (EdgeDetail{Weight: 8, Found: true}) {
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
				assertStoredEdgeReadDetails(t, c, old, EdgeDetail{})
				assertStoredEdgeReadDetails(t, c, pending, EdgeDetail{})
			} else {
				assertStoredEdgeReadDetails(t, c, pending, resident)
			}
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

func newStoredEdgeReadTestGraph(t *testing.T, tailDeadline time.Time, extend func(*graphstore.Rows[string, string], uint64, graphstore.Writer, graphstore.EdgeKey[string]) error) (*GraphCache[string, string], *graphstore.DB, *graphstore.Rows[string, string]) {
	t.Helper()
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
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	stamp := hlc.Timestamp{WallNs: 1}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := errors.Join(
			rows.PutVertex(w, gen, "a", graphstore.Vertex[string]{Expiration: tailDeadline}),
			rows.PutVertex(w, gen, "b", graphstore.Vertex[string]{}),
			putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp}, graphstore.Source{HLC: stamp, Weight: 1 << 24}),
		); err != nil || extend == nil {
			return err
		}
		return extend(rows, gen, w, key)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return c.RestoreGraphOnlyStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	return c, db, rows
}

func assertStoredEdgeReadDetails(t *testing.T, c *GraphCache[string, string], key EdgeKey[string], want EdgeDetail) {
	t.Helper()
	w, exp, found := c.GetEdgeDetail(key.Tail, key.Head)
	if got := (EdgeDetail{Weight: w, Expiration: exp, Found: found}); got != want {
		t.Errorf("point Edge %v = %+v, want %+v", key, got, want)
	}
	missing := EdgeKey[string]{Tail: key.Tail, Head: "missing"}
	if got := c.GetEdgeDetails([]EdgeKey[string]{key, missing, key}); got[0] != want || got[1] != (EdgeDetail{}) || got[2] != want {
		t.Errorf("plural Edge %v = %+v, want %+v in both request positions", key, got, want)
	}
	if err := c.StorageError(); err != nil {
		t.Fatalf("raw Edge read fenced healthy storage: %v", err)
	}
}
