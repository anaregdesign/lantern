package graphstore

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestEnsureSourceOrderChecksWidthBeforeDATA(t *testing.T) {
	for _, marked := range []bool{false, true} {
		name := "primary during build"
		if marked {
			name = "locator during verification"
		}
		t.Run(name, func(t *testing.T) {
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
			key := EdgeKey[string]{Tail: "tail", Head: "head"}
			source := Source{HLC: hlc.Timestamp{WallNs: 19}, Weight: 3}
			var primary, order []byte
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
				if err := putResetForTest(rows, w, gen, key, Edge{HLC: source.HLC}, source); err != nil {
					return err
				}
				tuple, err := rows.sourceTupleForWriter(w, gen, key, SourceID{})
				if err != nil {
					return err
				}
				primary, err = tuple.PrimaryKey()
				if err != nil {
					return err
				}
				order, err = tuple.OrderKey(source.HLC)
				if err != nil {
					return err
				}
				if marked {
					return rows.MarkSourceOrder(w, gen)
				}
				w.Delete(order)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			target, repaired := primary, encodeSource(source)
			if marked {
				target, repaired = order, nil
			}
			invalid := bytes.Repeat([]byte{0x91, 0xce, 0x4a}, 24<<10)
			if err := db.raw.Put(target, invalid); err != nil {
				t.Fatal(err)
			}
			restore := corruptDATAValue(t, dir, invalid)
			before := db.raw.Stats().ValueCache
			if err := rows.EnsureSourceOrder(ctx, db); !errors.Is(err, ErrInvalidRow) {
				t.Fatalf("wrong width reached DATA: %v", err)
			}
			if marked {
				after := db.raw.Stats().ValueCache
				if reads := after.Hits - before.Hits + after.Misses - before.Misses; reads != 1 {
					t.Errorf("verification queried %d cached values, want the marker only", reads)
				}
			}
			restore()
			checkMarker := func(cut *ReadView, want bool) {
				t.Helper()
				ready, err := hasSourceOrder(cut.Snapshot, cut.Generation)
				if err != nil || ready != want || cut.Revision != old.Revision {
					t.Fatalf("marker = %v/%v at revision %d, want %v at %d", ready, err, cut.Revision, want, old.Revision)
				}
			}
			if err := db.WithReadView(func(cut *ReadView) error {
				checkMarker(cut, marked)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.raw.Put(target, repaired); err != nil {
				t.Fatal(err)
			}
			if err := rows.EnsureSourceOrder(ctx, db); err != nil {
				t.Fatal(err)
			}
			checkMarker(old, marked)
			if value, err := old.Snapshot.Get(primary); err != nil || !bytes.Equal(value, encodeSource(source)) {
				t.Fatalf("unrelated pin lost its original Source: %x/%v", value, err)
			}
			if err := db.WithReadView(func(cut *ReadView) error {
				checkMarker(cut, true)
				if value, err := cut.Snapshot.Get(order); err != nil || len(value) != 0 {
					t.Fatalf("retry did not establish the exact locator: %x/%v", value, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestEnsureSourceOrderRetriesAndRejectsDivergence(t *testing.T) {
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
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	source := Source{Weight: 2, Expiration: time.Unix(101, 0), HLC: hlc.Timestamp{WallNs: 2}}
	id := SourceID{ContribID: [24]byte{3}}
	var order []byte
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		pair, err := rows.sourceTupleForWriter(b, gen, key, id)
		if err != nil {
			return err
		}
		order, err = pair.OrderKey(source.HLC)
		if err != nil {
			return err
		}
		// Simulate a committed working row before the interrupted build's marker.
		b.Put(order, nil)
		return errors.Join(rows.PutEdge(b, gen, key, Edge{LastOrdinal: 1}), rows.PutSource(b, gen, key, id, source),
			rows.PutSource(b, gen, key, SourceID{Ordinal: 1}, Source{Weight: 4}))
	}); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := rows.EnsureSourceOrder(cancelled, db); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled build: %v", err)
	}
	checkReady := func(want bool) {
		t.Helper()
		cut, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		defer cut.Close()
		got, err := hasSourceOrder(cut.Snapshot, cut.Generation)
		if err != nil || got != want {
			t.Fatalf("marker = %v, %v, want %v", got, err, want)
		}
	}
	checkReady(false)
	if err := rows.EnsureSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	checkReady(true)
	if err := rows.ReclaimExpired(ctx, db, source.Expiration); err != nil {
		t.Fatal(err)
	}
	if err := rows.EnsureSourceOrder(ctx, db); err != nil {
		t.Fatalf("expiry did not co-delete ordering key: %v", err)
	}
	if err := db.UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, b Writer) error {
		b.Put(order, nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.EnsureSourceOrder(ctx, db); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("orphan ordering key verified: %v", err)
	}
}
