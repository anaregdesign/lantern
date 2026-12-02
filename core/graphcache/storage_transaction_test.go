package graphcache

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStorageVertexAcknowledgementDistinguishesCommitAndWAL(t *testing.T) {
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
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(c.RestoreStorage(ctx, rows, view), view.Close()); err != nil {
		t.Fatal(err)
	}
	publish := func(stage StorageRowWriter[string, string], keys StorageKeys[string], reject error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := stage.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
				return err
			}
			return reject
		})
	}

	stamp := hlc.Timestamp{WallNs: 2, NodeID: hlc.NodeID{1}}
	tx, err := c.BeginVertexPut([]VertexItem[string, string]{{Key: "item", Value: "pending"}}, stamp, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	keys := StorageKeys[string]{Vertices: []string{"item"}}
	reject := errors.New("definite pre-publication rejection")
	if err := publish(tx, keys, reject); !errors.Is(err, reject) {
		t.Fatalf("rejected WAL = %v", err)
	}
	tx.Commit()
	if value, _, present, cold := c.vertices.PeekResident("item"); !present || cold || value != "pending" || c.vertexHLC["item"] != stamp {
		t.Fatal("ordinary Commit dropped an applied uncommitted payload or its HLC")
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		if _, found, err := rows.GetVertex(snap, gen, "item"); err != nil || found {
			t.Fatalf("rejected payload reached disk: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	add, err := c.BeginEdgeAdd([]EdgeItem[string]{{Tail: "other", Head: "implicit", Weight: 3, ContribID: ContribID{1}}}, stamp, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer add.Abort()
	keys = StorageKeys[string]{Vertices: []string{"item"}, Edges: []EdgeKey[string]{{Tail: "other", Head: "implicit"}}}
	// The actual authorized key scope contains only the Edge and its two
	// implicit endpoints. A conservative acknowledgement may also name item.
	if err := publish(add, StorageKeys[string]{Edges: keys.Edges}, nil); err != nil {
		t.Fatal(err)
	}
	add.StorageVerticesPublished(keys)
	add.Commit()
	if value, _, present, cold := c.vertices.PeekResident("item"); !present || cold || value != "pending" || c.vertexHLC["item"] != stamp {
		t.Fatal("unrelated Edge publication acknowledged the rejected Vertex")
	}
	for _, key := range []string{"other", "implicit"} {
		if _, _, present, cold := c.vertices.PeekResident(key); !present || !cold {
			t.Fatalf("published implicit endpoint %q present=%t cold=%t", key, present, cold)
		}
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		for _, key := range []string{"other", "implicit"} {
			v, found, err := rows.GetVertex(snap, gen, key)
			if err != nil || !found || v.HLC != (hlc.Timestamp{}) {
				t.Fatalf("implicit endpoint %q = %+v/%t/%v", key, v, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	put, err := c.BeginVertexPut([]VertexItem[string, string]{
		{Key: "other", Value: "skipped"},
		{Key: "new", Value: "selected"},
		{Key: "new", Value: "duplicate"},
	}, stamp, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer put.Abort()
	if got := put.Result().Outcomes; !slices.Equal(got, []PutOutcome{PutOutcomeConditionNotMet, PutOutcomeAppliedAndLive, PutOutcomeConditionNotMet}) {
		t.Fatalf("duplicate Put outcomes = %v", got)
	}
	keys = StorageKeys[string]{Vertices: []string{"other", "new", "new"}}
	if err := publish(put, keys, nil); err != nil {
		t.Fatal(err)
	}
	put.StorageVerticesPublished(keys)
	put.Commit()
	if _, _, present, cold := c.vertices.PeekResident("new"); !present || !cold || c.vertexHLC["new"] != (hlc.Timestamp{}) {
		t.Fatal("confirmed Put failed to release the exact accepted Vertex payload and clock")
	}
	if !c.PutVertexWithExpirationHLC("ordinary", "stored directly", time.Time{}, stamp) {
		t.Fatal("ordinary Put was not applied")
	}
	keys = StorageKeys[string]{Vertices: []string{"ordinary"}}
	if err := publish(c, keys, nil); err != nil {
		t.Fatal(err)
	}
	c.StorageVertexRowsPublished(keys.Vertices)
	captured := vertexByKey(c.SnapshotVertices())
	if captured["new"].HLC != stamp || captured["ordinary"].HLC != stamp ||
		captured["item"].HLC != stamp || c.VertexHLCCount() != 1 ||
		c.CausalMetadataStats().VertexEntries != 3 {
		t.Fatalf("acknowledgements changed exact clocks or accounting: %+v, resident=%d", captured, c.VertexHLCCount())
	}
}
