package graphstore

import (
	"encoding/hex"
	"errors"
	"slices"
	"testing"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

type edgeBarrierHexKeyCodec struct{}

func (edgeBarrierHexKeyCodec) Encode(key string) ([]byte, error) {
	return []byte(hex.EncodeToString([]byte(key))), nil
}

func (edgeBarrierHexKeyCodec) Decode(encoded []byte) (string, error) {
	key, err := hex.DecodeString(string(encoded))
	return string(key), err
}

func TestVerifiedEdgeBarriersMergesExactPredecessorsInOrder(t *testing.T) {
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
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall} }
	key := func(head string) EdgeKey[string] { return EdgeKey[string]{Tail: "tail", Head: head} }
	floorKey := func(head string) FloorKey[string] {
		return FloorKey[string]{Kind: EdgeBarrier, Tail: "tail", Head: head}
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(
			rows.PutFloor(w, gen, floorKey("a\x00"), Floor{HLC: stamp(1)}),
			rows.PutFloor(w, gen, floorKey("aa"), Floor{HLC: stamp(2)}),
			rows.PutFloor(w, gen, floorKey("z"), Floor{HLC: stamp(3)}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	edits := map[EdgeKey[string]]EdgeBarrierEdit{
		key("a"): {After: stamp(4)}, key("aa"): {Before: stamp(2), After: stamp(5)},
		key("z"): {Before: stamp(3)}, key("zz"): {After: stamp(6)},
	}
	scan := func(cut GenerationRows, edits map[EdgeKey[string]]EdgeBarrierEdit) (heads []string, stamps []hlc.Timestamp, err error) {
		for row, err := range rows.VerifiedEdgeBarriers(ctx, cut, edits) {
			if err != nil {
				return nil, nil, err
			}
			heads, stamps = append(heads, row.Key.Head), append(stamps, row.Floor.HLC)
		}
		return heads, stamps, nil
	}
	if err := db.WithReadView(func(view *ReadView) error {
		if got, _, err := scan(view.Rows(), nil); err != nil || !slices.Equal(got, []string{"a\x00", "aa", "z"}) {
			t.Fatalf("unmarked primary walk = %q/%v", got, err)
		}
		if _, _, err := scan(view.Rows(), edits); !errors.Is(err, ErrGenerationChanged) {
			t.Fatalf("unmarked cut admitted applied edits: %v", err)
		}
		return nil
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
	wantHeads, wantStamps := []string{"a", "a\x00", "aa", "zz"}, []hlc.Timestamp{stamp(4), stamp(1), stamp(5), stamp(6)}
	checkOld := func() {
		t.Helper()
		gotHeads, gotStamps, err := scan(old.Rows(), edits)
		if err != nil || !slices.Equal(gotHeads, wantHeads) || !slices.Equal(gotStamps, wantStamps) {
			t.Fatalf("effective stream = %q/%v/%v", gotHeads, gotStamps, err)
		}
	}
	checkOld()
	for edge, edit := range map[EdgeKey[string]]EdgeBarrierEdit{
		key("a\x00"): {After: stamp(9)}, key("aa"): {Before: stamp(3)}, key("zz"): {Before: stamp(8)},
	} {
		if _, _, err := scan(old.Rows(), map[EdgeKey[string]]EdgeBarrierEdit{edge: edit}); !errors.Is(err, ErrInvalidRow) {
			t.Fatalf("wrong Edge barrier predecessor at %q survived: %v", edge.Head, err)
		}
	}

	physical, err := rows.floorKey(old.Generation, floorKey("a\x00"))
	if err != nil {
		t.Fatal(err)
	}
	// Delete a raw primary without advancing the certified count. Reads on
	// the old pin keep the covered rows. A complete current walk must fail.
	if err := db.raw.Delete(physical); err != nil {
		t.Fatal(err)
	}
	checkOld()
	if err := db.WithReadView(func(view *ReadView) error {
		if _, _, err := scan(view.Rows(), nil); !errors.Is(err, ErrInvalidRow) {
			t.Fatalf("missing certified Edge barrier survived: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestVerifiedEdgeBarriersRejectsNoncanonicalCodecAlias(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](edgeBarrierHexKeyCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	physical, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		floor := Floor{HLC: hlc.Timestamp{WallNs: 1}}
		return errors.Join(
			rows.PutFloor(w, gen, FloorKey[string]{Kind: EdgeBarrier, Tail: "tail", Head: "z"}, floor),
			physical.PutFloor(w, gen, FloorKey[string]{Kind: EdgeBarrier, Tail: "7461696c", Head: "7A"}, floor),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	err = db.WithReadView(func(view *ReadView) error {
		for _, err := range rows.VerifiedEdgeBarriers(ctx, view.Rows(), nil) {
			if err != nil {
				return err
			}
		}
		return nil
	})
	if !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("verified D3 accepted two physical encodings for one identity: %v", err)
	}
}
