package graphstore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestRetiredD4MonotoneAcrossExpirySelectionAndReopen(t *testing.T) {
	ctx, directory, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	db, err := Open(ctx, directory, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[uint16]FloorKey[string])
	var collision [2]FloorKey[string]
	for i := range (1 << 16) + 1 {
		key := FloorKey[string]{Kind: VertexTombstone, Key: fmt.Sprintf("vertex-%d", i)}
		cell, err := rows.d4RetirementBucket(key)
		if err != nil {
			t.Fatal(err)
		}
		if earlier, ok := seen[cell.Bucket]; ok {
			collision = [2]FloorKey[string]{earlier, key}
			break
		}
		seen[cell.Bucket] = key
	}
	at := time.Unix(1000, 0)
	older, newer := hlc.Timestamp{WallNs: 1}, hlc.Timestamp{WallNs: 2}
	keys := []FloorKey[string]{
		collision[0],
		{Kind: EdgeTombstone, Tail: "tail", Head: "head"},
		{Kind: ContributionTombstone, Tail: "tail", Head: "head", ContribID: [24]byte{1}},
	}
	put := func(stamp hlc.Timestamp, identities ...FloorKey[string]) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(generation uint64, _ *tarp.Snapshot, writer Writer) error {
			for _, key := range identities {
				if err := rows.PutFloor(writer, generation, key, Floor{HLC: stamp, Expiration: at}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	put(newer, keys...)
	original, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer original.Close()
	reclaim := func() {
		t.Helper()
		if err := rows.ReclaimExpired(ctx, db, at); err != nil {
			t.Fatal(err)
		}
	}
	reclaim()
	put(older, collision[1])
	reclaim()
	for _, key := range keys {
		_, found, err := rows.RetiredD4(ctx, original.Rows(), key)
		if err != nil || found {
			t.Fatalf("prior pinned cut contains retired evidence for %+v: %t/%v", key, found, err)
		}
	}
	keys = append(keys, collision[1])
	assert := func(db *DB) {
		t.Helper()
		if err := db.WithReadView(func(view *ReadView) error {
			for _, key := range keys {
				stamp, found, err := rows.RetiredD4(ctx, view.Rows(), key)
				if err != nil || !found || stamp != newer {
					t.Fatalf("retired %+v = %v/%t/%v, want %v", key, stamp, found, err, newer)
				}
				_, retained, err := rows.RetainedD4(ctx, view.Rows(), key)
				if err != nil || retained {
					t.Fatalf("timed primary still present for %+v: %t/%v", key, retained, err)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	assert(db)
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	assert(db)
	if err := original.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenExisting(ctx, directory, node)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	assert(reopened)
}

func TestRetiredD4CellBinary(t *testing.T) {
	cell := RetiredD4Cell{Family: ContributionTombstone, Bucket: 65432, HLC: hlc.Timestamp{
		WallNs: 1234, Logical: 42, NodeID: hlc.NodeID{0x12, 0x34},
	}}
	raw, err := cell.AppendBinary([]byte{0xff})
	if err != nil || len(raw) != RetiredD4CellSize+1 || raw[0] != 0xff ||
		raw[1] != byte(cell.Family) || binary.BigEndian.Uint16(raw[2:4]) != cell.Bucket {
		t.Fatalf("encoded retirement: %x/%v", raw, err)
	}
	decoded, err := ParseRetiredD4Cell(raw[1:])
	if err != nil || decoded != cell {
		t.Fatalf("decoded retirement = %+v/%v", decoded, err)
	}
	for _, malformed := range [][]byte{raw, raw[2:], make([]byte, RetiredD4CellSize)} {
		if _, err := ParseRetiredD4Cell(malformed); !errors.Is(err, ErrInvalidRow) {
			t.Fatalf("malformed retirement accepted: %x/%v", malformed, err)
		}
	}
}

func TestRetiredD4ImportSelectsOnlyCompleteMonotoneUnion(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	local := RetiredD4Cell{Family: VertexTombstone, Bucket: 1, HLC: hlc.Timestamp{WallNs: 400}}
	seed, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.MergeRetiredD4(ctx, retiredD4TestCells(local)); err != nil {
		t.Fatal(err)
	}
	if err := seed.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	prior, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer prior.Close()
	assert := func(cut GenerationRows, want []RetiredD4Cell) {
		t.Helper()
		var got []RetiredD4Cell
		for cell, err := range cut.RetiredD4Cells(ctx) {
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, cell)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("generation %d retirement cells = %v, want %v", cut.ID(), got, want)
		}
	}

	rejected, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	streamErr := errors.New("invalid counted retirement section")
	if err := rejected.MergeRetiredD4(ctx, func(yield func(RetiredD4Cell, error) bool) {
		// Fill and spill a real page before the far end of the stream fails.
		for bucket := range retiredD4PageRows + 1 {
			if !yield(RetiredD4Cell{Family: ContributionTombstone, Bucket: uint16(bucket), HLC: local.HLC}, nil) {
				return
			}
		}
		if err := rejected.Publish(ctx, nil); !errors.Is(err, ErrGenerationServiceUnverified) {
			t.Fatalf("selected a partial import: %v", err)
		}
		yield(RetiredD4Cell{}, streamErr)
	}); !errors.Is(err, streamErr) {
		t.Fatalf("bad import = %v", err)
	}
	if err := rejected.Publish(ctx, nil); !errors.Is(err, ErrGenerationServiceUnverified) {
		t.Fatalf("selected a failed import: %v", err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		assert(view.Rows(), []RetiredD4Cell{local})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rejected.Abort()

	candidate, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	batch := candidate.NewBatch(ctx, 2, 1<<20)
	if err := rows.PutVertex(batch, candidate.ID(), "staged", Vertex[string]{Value: "selected with retirement"}); err != nil {
		t.Fatal(err)
	}
	locallyOmitted := RetiredD4Cell{Family: ContributionTombstone, Bucket: 2, HLC: hlc.Timestamp{WallNs: 600}}
	if err := batch.MergeRetiredD4(locallyOmitted); err != nil {
		t.Fatal(err)
	}
	inheritedLower := local
	inheritedLower.HLC.WallNs--
	omittedLower := locallyOmitted
	omittedLower.HLC.WallNs--
	donorEdge := RetiredD4Cell{Family: EdgeTombstone, Bucket: 42, HLC: hlc.Timestamp{WallNs: 700}}
	if err := candidate.MergeRetiredD4(ctx, retiredD4TestCells(omittedLower, inheritedLower, donorEdge)); err != nil {
		t.Fatal(err)
	}
	if err := batch.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := candidate.InheritRetiredD4(ctx); err != nil {
		t.Fatal(err)
	}
	if err := candidate.InspectBase(ctx, func(active *ReadView, staged GenerationRows) error {
		assert(active.Rows(), []RetiredD4Cell{local})
		assert(staged, []RetiredD4Cell{local, donorEdge, locallyOmitted})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := candidate.PublishWithTombstoneWitnesses(ctx, nil, TombstoneWitnesses{}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		assert(view.Rows(), []RetiredD4Cell{local, donorEdge, locallyOmitted})
		vertex, found, err := rows.GetVertex(view.Snapshot, view.Generation, "staged")
		if err != nil || !found || vertex.Value != "selected with retirement" {
			t.Fatalf("selected retirement and Graph disagree: %+v/%t/%v", vertex, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assert(prior.Rows(), []RetiredD4Cell{local})
}

func retiredD4TestCells(cells ...RetiredD4Cell) iter.Seq2[RetiredD4Cell, error] {
	return func(yield func(RetiredD4Cell, error) bool) {
		for _, cell := range cells {
			if !yield(cell, nil) {
				return
			}
		}
	}
}
