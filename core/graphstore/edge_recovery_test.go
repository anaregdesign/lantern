package graphstore

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestEdgeRecoverySummariesRejectsDivergentProjection(t *testing.T) {
	for _, defect := range []string{"missing Source", "extra Source", "orphan Source", "ordinal high-water", "nonempty locator"} {
		t.Run(defect, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			db, err := Open(ctx, dir, hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			key := EdgeKey[string]{Tail: "a", Head: "b"}
			id := SourceID{Ordinal: 1}
			source := Source{Weight: 7}
			invalidLocator := bytes.Repeat([]byte{0xb5, 0xa1, 0xe9}, 24<<10)
			seed := func(gen uint64, b Writer) error {
				if defect == "orphan Source" {
					// Bypass typed writes to exercise recovery of an invalid cut.
					pair, err := rows.edgeTuple(gen, rowcodec.EdgeFamily, key)
					if err != nil {
						return err
					}
					tuple, err := scopedSourceTuple(pair, 1, id)
					if err != nil {
						return err
					}
					primary, err := tuple.PrimaryKey()
					if err != nil {
						return err
					}
					order, err := tuple.OrderKey(source.HLC)
					if err != nil {
						return err
					}
					b.Put(primary, encodeSource(source))
					b.Put(order, nil)
					return rows.MarkSourceOrder(b, gen)
				}
				var edge Edge
				if defect != "ordinal high-water" {
					edge.LastOrdinal = 1
				}
				if err := rows.PutEdge(b, gen, key, edge); err != nil {
					return err
				}
				if defect != "extra Source" {
					if err := rows.PutSource(b, gen, key, id, source); err != nil {
						return err
					}
				}
				if defect != "missing Source" {
					pair, err := rows.sourceTuple(gen, rowcodec.SourceFamily, key, id)
					if err != nil {
						return err
					}
					order, err := pair.OrderKey(source.HLC)
					if err != nil {
						return err
					}
					var value []byte
					if defect == "nonempty locator" {
						value = invalidLocator
					}
					b.Put(order, value)
				}
				return rows.MarkSourceOrder(b, gen)
			}
			if defect == "orphan Source" {
				err = db.Update(func(gen uint64, _ *tarp.Snapshot, b *tarp.WriteBatch) error {
					return seed(gen, b)
				})
			} else {
				err = db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
					return seed(gen, b)
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			if defect == "nonempty locator" {
				defer corruptDATAValue(t, dir, invalidLocator)()
			}
			view, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer view.Close()
			var got error
			for _, err := range rows.EdgeRecoverySummaries(ctx, view.Snapshot, view.Generation, time.Unix(100, 0)) {
				if err != nil {
					got = err
				}
			}
			if !errors.Is(got, ErrInvalidRow) {
				t.Fatalf("recovery accepted %s: %v", defect, got)
			}
		})
	}
}

func TestEdgeRecoveryRejectsUnscopedHeaderInNewManifest(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db, err := Open(ctx, dir, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "a", Head: "b"}
	logical := encodeEdge(Edge{HLC: hlc.Timestamp{WallNs: 92_016, NodeID: hlc.NodeID{0xcf, 0x87}}, LastOrdinal: 724})
	if err := db.Update(func(gen uint64, _ *tarp.Snapshot, writer *tarp.WriteBatch) error {
		// Inject historical Edge bytes into a current graph. A valid order
		// marker is not certification of that header shape.
		physical, err := rows.edgeKey(gen, rowcodec.EdgeFamily, key)
		if err != nil {
			return err
		}
		writer.Put(physical, logical)
		return rows.MarkSourceOrder(writer, gen)
	}); err != nil {
		t.Fatal(err)
	}
	defer corruptDATAValue(t, dir, logical)()
	if err := db.WithReadView(func(view *ReadView) error {
		for entry, err := range rows.EdgeRecoverySummaries(ctx, view.Snapshot, view.Generation, time.Time{}) {
			if !errors.Is(err, ErrInvalidRow) {
				t.Fatalf("scoped recovery accepted an unscoped header: %+v/%v", entry, err)
			}
			return nil
		}
		t.Fatal("certified recovery produced no corruption error")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEdgeRecoveryRejectsIncorrectSelectedSourceCount(t *testing.T) {
	ctx := t.Context()
	db, rows := openGraphSealTestStore(t)
	key := EdgeKey[string]{Tail: "a", Head: "b"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		if err := rows.StageEdgeSources(ctx, writer, key, nil, &Edge{}, func(edits *EdgeSourceEdits) error {
			return edits.Replace(SourceID{}, nil, &Source{Weight: 3})
		}); err != nil {
			return err
		}
		return rows.MarkSourceOrder(writer, gen)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(gen uint64, snap *tarp.Snapshot, writer *tarp.WriteBatch) error {
		physical, err := rows.edgeKey(gen, rowcodec.EdgeFamily, key)
		if err != nil {
			return err
		}
		value, err := snap.Get(physical)
		if err != nil {
			return err
		}
		header, err := decodeScopedEdge(value)
		if err != nil {
			return err
		}
		if header.sourcePairs != 1 {
			t.Fatalf("fixture selected %d Source pairs", header.sourcePairs)
		}
		header.sourcePairs = 2
		writer.Put(physical, encodeScopedEdge(header))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		for _, err := range rows.EdgeRecoverySummaries(ctx, view.Snapshot, view.Generation, time.Time{}) {
			if !errors.Is(err, ErrInvalidRow) {
				t.Fatalf("selected Source count mismatch returned %v", err)
			}
			return nil
		}
		t.Fatal("selected Source count mismatch escaped recovery")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
