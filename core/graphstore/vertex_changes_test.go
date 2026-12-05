package graphstore

import (
	"errors"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestTrackVertexWritesComparesThePinnedPreimage(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	old := Vertex[string]{Value: "old"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		return rows.PutVertex(writer, gen, "a", old)
	}); err != nil {
		t.Fatal(err)
	}
	type effect struct {
		key     string
		changed bool
		value   string
	}
	var got []effect
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer Writer) error {
		tracker := rows.TrackVertexWrites(ctx, snap, writer, func(key string, changed bool, payload []byte) error {
			e := effect{key: key, changed: changed}
			if payload != nil {
				p, err := rows.DecodeVertexPostimage(key, payload)
				if err != nil {
					return err
				}
				e.value = p.Value
			}
			got = append(got, e)
			return nil
		})
		if err := rows.PutVertex(tracker, gen, "a", Vertex[string]{Value: "new"}); err != nil {
			return err
		}
		if err := rows.PutVertex(tracker, gen, "a", old); err != nil {
			return err
		}
		if err := rows.DeleteVertex(tracker, gen, "a"); err != nil {
			return err
		}
		if err := rows.DeleteVertex(tracker, gen, "missing"); err != nil {
			return err
		}
		// An opaque stager can also hand the adapter a raw physical row.
		key, err := rows.vertexKey(gen, rowcodec.VertexFamily, "raw")
		if err != nil {
			return err
		}
		data, err := rows.encodeVertex("raw", old)
		if err != nil {
			return err
		}
		tracker.Put(key, data)
		tracker.Delete(key)
		return tracker.Err()
	}); err != nil {
		t.Fatal(err)
	}
	want := []effect{
		{key: "a", changed: true, value: "new"},
		{key: "a", changed: false, value: "old"},
		{key: "a", changed: true},
		{key: "missing", changed: false},
		{key: "raw", changed: true, value: "old"},
		{key: "raw", changed: false},
	}
	if len(got) != len(want) {
		t.Fatalf("saw effects %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("saw effects %+v, want %+v", got, want)
		}
	}

	rejection := errors.New("proposal rejected")
	err = db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer Writer) error {
		tracker := rows.TrackVertexWrites(ctx, snap, writer, func(string, bool, []byte) error { return rejection })
		return rows.PutVertex(tracker, gen, "failed", old)
	})
	if !errors.Is(err, rejection) {
		t.Fatalf("typed postimage rejection = %v", err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	if _, found, err := rows.GetVertex(view.Snapshot, view.Generation, "failed"); err != nil || found {
		t.Fatalf("rejected row: found=%v err=%v", found, err)
	}
}

func TestTrackVertexWritesPreservesEdgeSourceOwnership(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "a", Head: "b"}
	header := Edge{HLC: hlc.Timestamp{WallNs: 1}}
	source := Source{HLC: header.HLC, Weight: 3}
	track := func(snap *tarp.Snapshot, writer Writer) *VertexWriteTracker[string, string] {
		return rows.TrackVertexWrites(ctx, snap, writer, func(key string, _ bool, _ []byte) error {
			t.Fatalf("Edge bucket edit observed a Vertex write for %q", key)
			return nil
		})
	}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer Writer) error {
		tracker := track(snap, writer)
		if err := rows.PutEdge(tracker, gen, key, header); err != nil {
			return err
		}
		return rows.ReplaceSource(tracker, gen, key, SourceID{}, nil, &source)
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	checkSource := func(view *ReadView, want Source) {
		t.Helper()
		actual, found, err := rows.GetSelectedSource(ctx, view, key, SourceID{})
		if err != nil || !found || !actual.Equal(want) {
			t.Fatalf("selected Source = %+v/%t/%v, want %+v", actual, found, err, want)
		}
	}
	checkSource(old, source)
	selection, err := rows.SelectedEdgeSources(ctx, old, key)
	if err != nil {
		t.Fatal(err)
	}
	next := Source{HLC: header.HLC, Weight: 7}
	if err := db.UpdateRows(ctx, func(_ uint64, snap *tarp.Snapshot, writer Writer) error {
		tracker := track(snap, track(snap, writer))
		return rows.StageEdgeSources(ctx, tracker, key, &selection, &header, func(edits *EdgeSourceEdits) error {
			return edits.Replace(SourceID{}, &source, &next)
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		checkSource(view, next)
		current, err := rows.SelectedEdgeSources(ctx, view, key)
		if err == nil && (current.header.incarnation != selection.header.incarnation || current.header.revision <= selection.header.revision) {
			t.Fatalf("tracked writer changed the incarnation or failed to advance the revision: before %+v, after %+v", selection.header, current.header)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	checkSource(old, source)
}
