package graphstore

import (
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestEdgeFloorCensusTracksIndependentD3AndD4Writers(t *testing.T) {
	for _, name := range []string{"bounded", "spooled"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			options := tarp.Options{MaxRecordBytes: 1024, TargetSegmentBytes: 1024}
			raw, err := tarp.Open(dir, options)
			if err != nil {
				t.Fatal(err)
			}
			db, err := openDB(ctx, raw, dir, hlc.NodeID{1}, options.BTreeMemoryBudgetBytes, true)
			if err != nil {
				_ = raw.Close()
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
			at := time.Unix(123, 123).UTC()
			later := at.Add(time.Minute)
			d3 := FloorKey[string]{Kind: EdgeBarrier, Tail: "t", Head: "3"}
			d4 := FloorKey[string]{Kind: EdgeTombstone, Tail: "t", Head: "4"}
			newD4 := FloorKey[string]{Kind: EdgeTombstone, Tail: "t", Head: "next"}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
				return errors.Join(
					rows.PutFloor(w, gen, d3, Floor{HLC: stamp(1)}),
					rows.PutFloor(w, gen, d4, Floor{HLC: stamp(2), Expiration: at}),
				)
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			witnesses := func(view *ReadView) TombstoneWitnesses {
				t.Helper()
				vertex, ve := view.VertexTombstoneWitness(ctx)
				contribution, co := view.ContributionTombstoneWitness(ctx)
				edge, ed := view.EdgeTombstoneWitness(ctx)
				if err := errors.Join(ve, co, ed); err != nil {
					t.Fatal(err)
				}
				return TombstoneWitnesses{Vertex: vertex, Contribution: contribution, Edge: edge}
			}
			first := witnesses(old)
			putD3 := func(gen uint64, _ *tarp.Snapshot, w Writer) error {
				return rows.PutFloor(w, gen, d3, Floor{HLC: stamp(3)})
			}
			selected, err := db.UpdateRowsWithTombstoneWitnesses(ctx, putD3, nil, first)
			if err != nil || selected.Edge == first.Edge || selected.Vertex != first.Vertex || selected.Contribution != first.Contribution {
				t.Fatalf("D3-only writer advanced the wrong witness: %+v/%v", selected, err)
			}
			if next, err := db.UpdateRowsWithTombstoneWitnesses(ctx, putD3, nil, selected); err != nil || next != selected {
				t.Fatalf("same D3 advanced the witness: %+v/%v", next, err)
			}
			reached := false
			if _, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(uint64, *tarp.Snapshot, Writer) error {
				reached = true
				return nil
			}, nil, first); !errors.Is(err, ErrInvalidRow) || reached {
				t.Fatalf("stale D3 predecessor entered the writer: reached=%t/%v", reached, err)
			}
			attempts := 0
			published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
				attempts++
				if name == "spooled" {
					for i := range uint32(16) {
						key := binary.BigEndian.AppendUint32(append(ServicePrefix(gen), 88), i)
						w.Put(key, make([]byte, 256))
					}
				}
				return errors.Join(
					rows.DeleteFloor(w, gen, d3),
					rows.DeleteFloor(w, gen, d4),
					rows.PutFloor(w, gen, newD4, Floor{HLC: stamp(4), Expiration: later}),
				)
			}, nil, selected)
			if err != nil || published.Edge == selected.Edge || (attempts > 1) != (name == "spooled") {
				t.Fatalf("floor publication = %+v, attempts %d, err %v", published, attempts, err)
			}
			if err := db.WithReadView(func(view *ReadView) error {
				got, err := view.EdgeFloorCensus(ctx)
				want := EdgeFloorCensus{Tombstones: 1, OldestDeadline: later}
				if err != nil || got != want || witnesses(view) != published {
					t.Fatalf("selected census = %+v, want %+v, err %v", got, want, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if got, err := old.EdgeFloorCensus(ctx); err != nil || got != (EdgeFloorCensus{Barriers: 1, Tombstones: 1, OldestDeadline: at}) {
				t.Fatalf("old read pin lost its census: %+v/%v", got, err)
			}
		})
	}
}

func TestCertifiedEdgeFloorCensusRefusesMissingOrCorruptRow(t *testing.T) {
	for _, name := range []string{"missing", "invalid width", "invalid revision", "invalid count", "changed barrier count"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			edge, err := old.EdgeTombstoneWitness(ctx)
			if err != nil || !edge.Certified() {
				t.Fatalf("initial Edge witness = %+v/%v", edge, err)
			}
			key := edgeFloorCensusKey(old.Generation)
			switch name {
			case "missing":
				err = db.raw.Delete(key)
			case "invalid width":
				err = db.raw.Put(key, make([]byte, 64<<10))
			case "invalid revision":
				err = db.raw.Put(key, make([]byte, 24))
			case "invalid count":
				value := binary.BigEndian.AppendUint64(nil, edge.revision)
				value = binary.BigEndian.AppendUint64(value, 0)
				err = db.raw.Put(key, binary.BigEndian.AppendUint64(value, 1))
			case "changed barrier count":
				value := binary.BigEndian.AppendUint64(nil, edge.revision)
				value = binary.BigEndian.AppendUint64(value, 1)
				err = db.raw.Put(key, binary.BigEndian.AppendUint64(value, 0))
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := db.WithReadView(func(view *ReadView) error {
				if name == "invalid width" {
					before := db.raw.Stats().ValueCache
					_, err := readEdgeFloorCensus(ctx, view.Snapshot, view.Generation, edge.revision)
					after := db.raw.Stats().ValueCache
					if !errors.Is(err, ErrInvalidRow) || after.Hits != before.Hits || after.Misses != before.Misses {
						t.Errorf("wrong-width census reached DATA: before=%+v after=%+v err=%v", before, after, err)
					}
				}
				if name == "changed barrier count" {
					if found, err := view.EdgeTombstoneWitness(ctx); err != nil || found == edge {
						t.Fatalf("changed census still matches the admitted witness: %+v/%v", found, err)
					}
				} else if _, err := view.EdgeFloorCensus(ctx); !errors.Is(err, ErrInvalidRow) {
					t.Fatalf("census read accepted malformed state: %v", err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			reached := false
			if _, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(uint64, *tarp.Snapshot, Writer) error {
				reached = true
				return nil
			}, nil, TombstoneWitnesses{Edge: edge}); !errors.Is(err, ErrInvalidRow) || reached {
				t.Fatalf("corrupt floor census reached admitted writer: reached=%t/%v", reached, err)
			}
			if err := db.EnsureTombstoneDeadlines(ctx); !errors.Is(err, ErrInvalidRow) {
				t.Fatalf("existing certified census was silently rebuilt: %v", err)
			}
			if got, err := old.EdgeFloorCensus(ctx); err != nil || got != (EdgeFloorCensus{}) {
				t.Fatalf("old cut lost its census: %+v/%v", got, err)
			}
		})
	}
}

func TestEdgeFloorCensusHandsOffToSelectedGeneration(t *testing.T) {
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
	d3 := FloorKey[string]{Kind: EdgeBarrier, Tail: "t", Head: "old"}
	d4 := FloorKey[string]{Kind: EdgeTombstone, Tail: "t", Head: "new"}
	stamp := hlc.Timestamp{WallNs: 1}
	deadline := time.Unix(200, 0).UTC()
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return rows.PutFloor(w, gen, d3, Floor{HLC: stamp})
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	expected, err := old.EdgeTombstoneWitness(ctx)
	if err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(gen uint64, w Writer) error {
		return rows.PutFloor(w, gen, d4, Floor{HLC: stamp, Expiration: deadline})
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	selected, err := target.PublishWithTombstoneWitnesses(ctx, nil, TombstoneWitnesses{Edge: expected})
	if err != nil || !selected.Edge.Certified() || selected.Edge == expected {
		t.Fatalf("selection witness = %+v/%v", selected, err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		census, err := view.EdgeFloorCensus(ctx)
		if err != nil || census != (EdgeFloorCensus{Tombstones: 1, OldestDeadline: deadline}) {
			t.Fatalf("selected generation census = %+v/%v", census, err)
		}
		if witness, err := view.EdgeTombstoneWitness(ctx); err != nil || witness != selected.Edge {
			t.Fatalf("selected generation witness = %+v/%v", witness, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if census, err := old.EdgeFloorCensus(ctx); err != nil || census != (EdgeFloorCensus{Barriers: 1}) {
		t.Fatalf("old pinned census = %+v/%v", census, err)
	}
}
