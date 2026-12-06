package graphstore

import (
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/topology"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestCompareSnapshotEdgeRemoval(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(100, 0).UTC()
	removed := EdgeKey[string]{Tail: "a", Head: "b\x00"}
	untouched := EdgeKey[string]{Tail: "c", Head: removed.Head}
	floorKey := FloorKey[string]{Kind: EdgeTombstone, Tail: removed.Tail, Head: removed.Head}
	header := Edge{HLC: hlc.Timestamp{WallNs: 2}}
	tombstone := Floor{HLC: hlc.Timestamp{WallNs: 4}, Expiration: at.Add(time.Hour)}
	source := Source{Weight: 1, HLC: hlc.Timestamp{WallNs: 3}}
	// This bucket exceeds the positive Source witness limit. Its removal
	// uses a streaming proof and must not retain a query-sized Source map.
	const count = MaxSnapshotSourceAppends + 1
	seed := func(gen uint64, w Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, removed.Tail, Vertex[string]{Value: "a"}),
			rows.PutVertex(w, gen, removed.Head, Vertex[string]{Value: "b"}),
			rows.PutVertex(w, gen, untouched.Tail, Vertex[string]{Value: "c"}),
			rows.PutEdge(w, gen, untouched, Edge{}),
			rows.ReplaceSource(w, gen, untouched, SourceID{ContribID: [24]byte{1}}, nil, &source),
			rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen),
		)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		reset := Source{Weight: 2, HLC: header.HLC}
		if err := errors.Join(seed(gen, w), rows.PutEdge(w, gen, removed, header),
			rows.ReplaceSource(w, gen, removed, SourceID{}, nil, &reset)); err != nil {
			return err
		}
		for n := range count - 1 {
			var id [24]byte
			binary.BigEndian.PutUint64(id[16:], uint64(n+1))
			if err := rows.ReplaceSource(w, gen, removed, SourceID{ContribID: id}, nil, &source); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	deadlineRow := func(gen uint64, deadline time.Time) []byte {
		t.Helper()
		primary, err := rows.floorKey(gen, floorKey)
		if err != nil {
			t.Fatal(err)
		}
		return requireTombstoneDeadlineKey(t, edgeDeadlineIndex, gen, primary, deadline)
	}
	for _, tc := range []struct {
		name             string
		floor            Floor
		change           func(uint64, Writer) error
		want             bool
		invalid          bool
		tamperCut        func(uint64, Writer) error
		wantPublishError error
	}{
		{name: "no Delete floor"},
		{name: "deadline equality", floor: Floor{HLC: tombstone.HLC, Expiration: at}},
		{name: "surviving newer Source", floor: Floor{HLC: hlc.Timestamp{WallNs: 2, Logical: 1}, Expiration: at.Add(time.Hour)}},
		{name: "unrelated raw change", floor: tombstone, change: func(gen uint64, w Writer) error {
			return rows.PutVertex(w, gen, untouched.Tail, Vertex[string]{Value: "changed"})
		}},
		{name: "wrong degree", floor: tombstone, change: func(gen uint64, w Writer) error {
			key, err := rows.vertexKey(gen, rowcodec.TopologyFamily, removed.Head)
			if err == nil {
				w.Put(key, topology.EncodeCounts(2, 0))
			}
			return err
		}},
		{name: "orphan staged Source", floor: tombstone, invalid: true, change: func(gen uint64, w Writer) error {
			return rows.ReplaceSource(w, gen, removed, SourceID{ContribID: [24]byte{9}}, nil, &source)
		}},
		{name: "missing deadline companion", floor: tombstone, change: func(gen uint64, w Writer) error {
			w.Delete(deadlineRow(gen, tombstone.Expiration))
			return nil
		}},
		{name: "extra projected deadline", floor: tombstone, change: func(gen uint64, w Writer) error {
			w.Put(deadlineRow(gen, tombstone.Expiration.Add(time.Nanosecond)), nil)
			return nil
		}},
		{name: "selector changed floor", floor: tombstone, want: true, wantPublishError: ErrGenerationChanged, tamperCut: func(gen uint64, w Writer) error {
			changed := tombstone
			changed.HLC.Logical++
			return rows.PutFloor(w, gen, floorKey, changed)
		}},
		{name: "selector changed companion", floor: tombstone, want: true, wantPublishError: ErrInvalidRow, tamperCut: func(gen uint64, w Writer) error {
			w.Put(deadlineRow(gen, tombstone.Expiration), []byte{1})
			return nil
		}},
		{name: "terminal Delete", floor: tombstone, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			if err := target.Apply(func(gen uint64, w Writer) error {
				if err := seed(gen, w); err != nil || tc.floor == (Floor{}) {
					return err
				}
				return rows.PutFloor(w, gen, floorKey, tc.floor)
			}); err != nil {
				t.Fatal(err)
			}
			if err := target.BuildTopologyStats(ctx); err != nil {
				t.Fatal(err)
			}
			if err := target.BuildTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.change != nil {
				if err := target.Apply(tc.change); err != nil {
					t.Fatal(err)
				}
			}
			var plan *SnapshotEdgeRemoval[string]
			err = target.InspectBase(ctx, func(active *ReadView, staged GenerationRows) error {
				edits, err := rows.CompareSnapshotGraphEdits(ctx, active.Rows(), staged, at)
				if err != nil || edits == nil {
					return err
				}
				plan = edits.Removal
				return nil
			})
			if tc.invalid {
				if !errors.Is(err, ErrInvalidRow) || plan != nil {
					t.Fatalf("invalid cut was accepted: %v, %v", plan, err)
				}
				return
			}
			if err != nil || (plan != nil) != tc.want {
				t.Fatalf("removal = %v, %v, want plan %t", plan, err, tc.want)
			}
			if plan == nil {
				return
			}
			if key, before, sources, floor := plan.Bucket(); key != removed || before != header || sources != count || floor != tombstone {
				t.Fatalf("unexpected exact removal proof: %v, %v, %d, %v", key, before, sources, floor)
			}
			if tc.tamperCut != nil {
				if err := target.Apply(tc.tamperCut); err != nil {
					t.Fatal(err)
				}
				err := target.InspectBase(ctx, func(_ *ReadView, staged GenerationRows) error {
					return rows.VerifySnapshotEdgeRemoval(ctx, staged.snapshot, staged.generation, plan)
				})
				if !errors.Is(err, tc.wantPublishError) {
					t.Fatalf("exact postimage verification = %v, want %v", err, tc.wantPublishError)
				}
			}
			err = target.Publish(ctx, func(_, staged uint64, snap *tarp.Snapshot) error {
				return rows.VerifySnapshotEdgeRemoval(ctx, snap, staged, plan)
			})
			if !errors.Is(err, tc.wantPublishError) {
				t.Fatalf("selector verification = %v, want %v", err, tc.wantPublishError)
			}
		})
	}
}
