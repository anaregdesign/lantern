package graphstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestSourceOrderKeyMatchesSemanticTies(t *testing.T) {
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "a\x00", Head: "b"}
	var previous []byte
	for _, row := range []struct {
		stamp hlc.Timestamp
		id    SourceID
	}{
		{hlc.Timestamp{WallNs: -1}, SourceID{ContribID: [24]byte{9}}},
		{hlc.Timestamp{}, SourceID{}},
		{hlc.Timestamp{}, SourceID{Ordinal: 1}},
		{hlc.Timestamp{}, SourceID{Ordinal: 4}},
		{hlc.Timestamp{}, SourceID{ContribID: [24]byte{1}}},
		{hlc.Timestamp{}, SourceID{ContribID: [24]byte{2}}},
		{hlc.Timestamp{NodeID: hlc.NodeID{1}}, SourceID{ContribID: [24]byte{3}}},
		{hlc.Timestamp{Logical: 1}, SourceID{ContribID: [24]byte{4}}},
	} {
		pair, err := rows.sourceTuple(1, rowcodec.SourceFamily, key, row.id)
		if err != nil {
			t.Fatal(err)
		}
		order, err := pair.OrderKey(row.stamp)
		if err != nil || bytes.Compare(previous, order) >= 0 {
			t.Fatalf("ordered key = %x, %v, previous %x", order, err, previous)
		}
		canonical, err := rows.sourceKey(1, rowcodec.SourceFamily, key, row.id)
		if err != nil || len(order) > len(canonical)+sourceSize {
			t.Fatalf("derived key %d bytes exceeds charged canonical row %d bytes: %v", len(order), len(canonical)+sourceSize, err)
		}
		previous = order
	}
}

func TestSourceAbsentAtOrderChecksBothPhysicalRows(t *testing.T) {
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
	key := EdgeKey[string]{Tail: "a\x00", Head: "b"}
	id := SourceID{ContribID: [24]byte{1}}
	stamp := hlc.Timestamp{WallNs: 7, NodeID: hlc.NodeID{2}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		return rows.PutEdge(b, gen, key, Edge{})
	}); err != nil {
		t.Fatal(err)
	}
	type state struct {
		primary, order bool
	}
	for _, tc := range []struct {
		name string
		state
	}{{"Absent", state{}}, {"PrimaryOnly", state{primary: true}}, {"OrderOnly", state{order: true}}, {"Both", state{true, true}}} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
				tuple, err := rows.sourceTupleForWriter(b, gen, key, id)
				if err != nil {
					return err
				}
				primary, err := tuple.PrimaryKey()
				if err != nil {
					return err
				}
				order, err := tuple.OrderKey(stamp)
				if err != nil {
					return err
				}
				b.Delete(primary)
				b.Delete(order)
				if tc.primary {
					if err := rows.ReplaceSource(b, gen, key, id, nil, &Source{HLC: stamp, Weight: 1}); err != nil {
						return err
					}
					if !tc.order {
						b.Delete(order)
					}
				} else if tc.order {
					b.Put(order, nil)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			cut, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer cut.Close()
			want := !tc.primary && !tc.order
			if absent, err := rows.SourceAbsentAtOrder(ctx, cut.Snapshot, cut.Generation, key, id, stamp); err != nil || absent != want {
				t.Fatalf("absent=%t err=%v, want %t", absent, err, want)
			}
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			if absent, err := rows.SourceAbsentAtOrder(canceled, cut.Snapshot, cut.Generation, key, id, stamp); absent || !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled absence check = %t/%v", absent, err)
			}
		})
	}
}

func TestSourceAbsentAtOrderAdmitsFixedValues(t *testing.T) {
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
	edge := EdgeKey[string]{Tail: "t\x00", Head: "h"}
	id := SourceID{ContribID: [24]byte{1}}
	stamp := hlc.Timestamp{WallNs: 7}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return rows.PutEdge(w, gen, edge, Edge{HLC: stamp})
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	selected, err := rows.edgeSourceScopeOnCut(ctx, old.Snapshot, old.Generation, edge)
	if err != nil || !selected.found {
		t.Fatalf("missing original Edge: %v", err)
	}
	header, err := rowcodec.EncodeEdgeKey(selected.pair)
	if err != nil {
		t.Fatal(err)
	}
	valid, err := old.Snapshot.Get(header)
	if err != nil {
		t.Fatal(err)
	}
	tuple, err := selected.sourceTuple(id)
	if err != nil {
		t.Fatal(err)
	}
	primary, err := tuple.PrimaryKey()
	if err != nil {
		t.Fatal(err)
	}
	order, err := tuple.OrderKey(stamp)
	if err != nil {
		t.Fatal(err)
	}
	checkAbsent := func(view *ReadView) error {
		if absent, err := rows.SourceAbsentAtOrder(ctx, view.Snapshot, view.Generation, edge, id, stamp); err != nil || !absent {
			return fmt.Errorf("expected exact Source absence: %t/%v", absent, err)
		}
		return nil
	}
	for _, tc := range []struct {
		name string
		key  []byte
		want uint64
		fix  func() error
	}{
		{"Edge owner", header, 1, func() error { return db.raw.Put(header, valid) }},
		{"Source primary", primary, 2, func() error { return db.raw.Delete(primary) }},
		{"Source order", order, 2, func() error { return db.raw.Delete(order) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.raw.Put(tc.key, make([]byte, 64<<10)); err != nil {
				t.Fatal(err)
			}
			if err := db.WithReadView(func(view *ReadView) error {
				before := db.raw.Stats().ValueCache
				absent, err := rows.SourceAbsentAtOrder(ctx, view.Snapshot, view.Generation, edge, id, stamp)
				after := db.raw.Stats().ValueCache
				if reads := after.Hits - before.Hits + after.Misses - before.Misses; absent || !errors.Is(err, ErrInvalidRow) || reads != tc.want {
					t.Errorf("wrong-width absence = %t/%v after %d DATA lookups, want invalid row after %d", absent, err, reads, tc.want)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := checkAbsent(old); err != nil {
				t.Fatal(err)
			}
			if err := tc.fix(); err != nil {
				t.Fatal(err)
			}
			if err := db.WithReadView(checkAbsent); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestEdgeSourcesReclaimableStopsAtVerifiedLiveExplicitSource(t *testing.T) {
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
	now := time.Unix(100, 0)
	explicit := SourceID{ContribID: [24]byte{1}}
	ordinal := SourceID{Ordinal: 1}
	trailing := SourceID{ContribID: [24]byte{2}}
	cases := []struct {
		name          string
		first         SourceID
		expiration    time.Time
		missingBefore bool
		earlyProof    bool
	}{
		{name: "live explicit", first: explicit, earlyProof: true},
		{name: "expires at observation", first: explicit, expiration: now},
		{name: "live zero-ID ordinal", first: ordinal},
		{name: "live reset zero-ID", first: SourceID{}},
		{name: "unverified row before live explicit", first: explicit, missingBefore: true},
	}
	header := Edge{LastOrdinal: 1}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		for _, tc := range cases {
			key := EdgeKey[string]{Tail: "tail", Head: tc.name}
			if err := errors.Join(
				rows.PutEdge(w, gen, key, header),
				rows.ReplaceSource(w, gen, key, tc.first, nil, &Source{HLC: hlc.Timestamp{WallNs: 2}, Expiration: tc.expiration}),
				rows.ReplaceSource(w, gen, key, trailing, nil, &Source{HLC: hlc.Timestamp{WallNs: 3}}),
			); err != nil {
				return err
			}
			if tc.missingBefore {
				if err := rows.ReplaceSource(w, gen, key, ordinal, nil, &Source{HLC: hlc.Timestamp{WallNs: 1}}); err != nil {
					return err
				}
			}
		}
		return rows.MarkSourceOrder(w, gen)
	}); err != nil {
		t.Fatal(err)
	}
	// A missing primary is an oracle for whether the iterator looked beyond
	// a positive proof. Its order row remains present on the marked cut.
	if err := db.Update(func(gen uint64, snap *tarp.Snapshot, w *tarp.WriteBatch) error {
		for _, tc := range cases {
			key := EdgeKey[string]{Tail: "tail", Head: tc.name}
			broken := trailing
			if tc.missingBefore {
				broken = ordinal
			}
			selected, err := rows.edgeSourceScopeOnCut(ctx, snap, gen, key)
			if err != nil {
				return err
			}
			tuple, err := selected.sourceTuple(broken)
			if err != nil {
				return err
			}
			physical, err := tuple.PrimaryKey()
			if err != nil {
				return err
			}
			w.Delete(physical)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(cut *ReadView) error {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				key := EdgeKey[string]{Tail: "tail", Head: tc.name}
				edge := EdgeEntry[string]{Key: key, Edge: header}
				got, err := rows.EdgeSourcesReclaimable(ctx, cut.Snapshot, cut.Generation, edge, now, true)
				if got || tc.earlyProof && err != nil || !tc.earlyProof && !errors.Is(err, ErrInvalidRow) {
					t.Fatalf("early retain proof = %t/%v, proof present %t", got, err, tc.earlyProof)
				}
				if got, err := rows.EdgeSourcesReclaimable(ctx, cut.Snapshot, cut.Generation, edge, now, false); got || !errors.Is(err, ErrInvalidRow) {
					t.Fatalf("full scan skipped a Source = %t/%v", got, err)
				}
			})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEdgeSourcesReclaimableRejectsUnindexedPrimaryAfterBoundedProbe(t *testing.T) {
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
	now := time.Unix(100, 0)
	entry := EdgeEntry[string]{Key: EdgeKey[string]{Tail: "tail", Head: "head"}, Edge: Edge{LastOrdinal: 2 * expiryChunkRows}}
	hiddenID := SourceID{ContribID: [24]byte{1}}
	hiddenSource := Source{Weight: 3, HLC: hlc.Timestamp{WallNs: 2}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		if err := rows.PutEdge(w, gen, entry.Key, entry.Edge); err != nil {
			return err
		}
		for i := uint64(1); i <= entry.Edge.LastOrdinal; i++ {
			id := SourceID{Ordinal: i}
			source := Source{Weight: 2*float32(i%2) - 1}
			if err := rows.ReplaceSource(w, gen, entry.Key, id, nil, &source); err != nil {
				return err
			}
		}
		// The omitted explicit Source must keep the bucket live. The ready
		// marker still exists, so retirement needs positive coverage.
		return errors.Join(rows.PutSource(w, gen, entry.Key, hiddenID, hiddenSource), rows.MarkSourceOrder(w, gen))
	}); err != nil {
		t.Fatal(err)
	}
	before := db.CommittedRevision()
	err = db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w Writer) error {
		reclaim, deferred, err := rows.CheckBoundedEdgeSourceRetirement(ctx, snap, gen, entry, now, w, nil)
		if err != nil || reclaim || !deferred {
			t.Fatalf("bounded retirement = %t/%t/%v, want deferred", reclaim, deferred, err)
		}
		reclaim, err = rows.EdgeSourcesReclaimable(ctx, snap, gen, entry, now, true)
		if err != nil || !reclaim {
			return err
		}
		return rows.DeleteSources(ctx, snap, w, gen, entry.Key)
	})
	if !errors.Is(err, ErrInvalidRow) || db.CommittedRevision() != before {
		t.Fatalf("incomplete fold allowed retirement: %v at revision %d, want %d", err, db.CommittedRevision(), before)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		got, found, err := rows.GetSource(view.Snapshot, view.Generation, entry.Key, hiddenID)
		if err != nil || !found || !got.Equal(hiddenSource) {
			t.Fatalf("unindexed Source was lost: %+v/%t/%v", got, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBoundedEdgeSourceRetirementChecksOnlyAdmittedRows(t *testing.T) {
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
	now := time.Unix(100, 0)
	const orphanedLocalOrder = "orphaned local order"
	cases := []struct {
		head                string
		count               int
		liveFirst, reclaim  bool
		breakLast, deferred bool
		missingOrder        bool
		lastOrdinal         uint64
		localLast           bool
	}{
		{head: "at limit", count: expiryChunkRows, reclaim: true, lastOrdinal: 42},
		{head: "over limit", count: expiryChunkRows + 1, breakLast: true, deferred: true, lastOrdinal: 42},
		{head: "leading live explicit", count: 2, liveFirst: true, breakLast: true},
		{head: "primary missing from order", count: 2, missingOrder: true},
		{head: "local ordinal", count: 2, lastOrdinal: 1, localLast: true, reclaim: true},
		{head: "local primary missing from order", count: 2, lastOrdinal: 1, localLast: true, missingOrder: true},
		{head: orphanedLocalOrder, count: 2, lastOrdinal: 1, localLast: true, breakLast: true},
	}
	idFor := func(i int, local bool) SourceID {
		if local {
			return SourceID{Ordinal: 1}
		}
		return SourceID{ContribID: [24]byte{byte(i >> 8), byte(i)}}
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		for _, tc := range cases {
			key := EdgeKey[string]{Tail: "tail", Head: tc.head}
			if err := rows.PutEdge(w, gen, key, Edge{LastOrdinal: tc.lastOrdinal}); err != nil {
				return err
			}
			for i := 1; i <= tc.count; i++ {
				source := Source{HLC: hlc.Timestamp{WallNs: int64(i)}, Expiration: now}
				if tc.liveFirst && i == 1 || tc.localLast && i == tc.count {
					source.Expiration = time.Time{}
				}
				id := idFor(i, tc.localLast && i == tc.count)
				if tc.missingOrder && i == tc.count {
					if err := rows.PutSource(w, gen, key, id, source); err != nil {
						return err
					}
					continue
				}
				if err := rows.ReplaceSource(w, gen, key, id, nil, &source); err != nil {
					return err
				}
			}
		}
		return rows.MarkSourceOrder(w, gen)
	}); err != nil {
		t.Fatal(err)
	}
	// Missing primaries show that the bound and the positive proof do not
	// decode the trailing Source rows. Each order key remains present.
	if err := db.Update(func(gen uint64, snap *tarp.Snapshot, w *tarp.WriteBatch) error {
		for _, tc := range cases {
			if tc.breakLast {
				key := EdgeKey[string]{Tail: "tail", Head: tc.head}
				selected, err := rows.edgeSourceScopeOnCut(ctx, snap, gen, key)
				if err != nil {
					return err
				}
				tuple, err := selected.sourceTuple(idFor(tc.count, tc.localLast))
				if err != nil {
					return err
				}
				physical, err := tuple.PrimaryKey()
				if err != nil {
					return err
				}
				w.Delete(physical)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.head, func(t *testing.T) {
			key := EdgeKey[string]{Tail: "tail", Head: tc.head}
			before := db.CommittedRevision()
			err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w Writer) error {
				if local, err := rows.HasLocalEdgeSources(ctx, snap, gen, key, nil); err != nil || local != (tc.localLast && !tc.breakLast) {
					return fmt.Errorf("local Source prefix = %t/%v, want %t", local, err, tc.localLast && !tc.breakLast)
				}
				edge := EdgeEntry[string]{Key: key, Edge: Edge{LastOrdinal: tc.lastOrdinal}}
				reclaim, deferred, err := rows.CheckBoundedEdgeSourceRetirement(ctx, snap, gen, edge, now, w, nil)
				if err == nil && (reclaim != tc.reclaim || deferred != tc.deferred) {
					return fmt.Errorf("retirement = %t/%t, want %t/%t", reclaim, deferred, tc.reclaim, tc.deferred)
				}
				return err
			})
			wantInvalid := tc.missingOrder || tc.localLast && tc.breakLast
			if wantInvalid && !errors.Is(err, ErrInvalidRow) || !wantInvalid && err != nil {
				t.Fatalf("retirement error = %v, want ErrInvalidRow = %t", err, wantInvalid)
			}
			if advanced := db.CommittedRevision() > before; advanced != tc.reclaim {
				t.Fatalf("revision advanced = %t, reclaimable = %t", advanced, tc.reclaim)
			}
		})
	}
	t.Run("turn refusal precedes canonical lookup", func(t *testing.T) {
		entry := EdgeEntry[string]{Key: EdgeKey[string]{Tail: "tail", Head: orphanedLocalOrder}, Edge: Edge{LastOrdinal: 1}}
		if err := db.WithReadView(func(view *ReadView) error {
			snap, gen := view.Snapshot, view.Generation
			selected, err := rows.SelectedEdgeSources(ctx, view, entry.Key)
			if err != nil {
				return err
			}
			header, err := rows.edgeKey(gen, rowcodec.EdgeFamily, entry.Key)
			if err != nil {
				return err
			}
			prefix, err := selected.prefix(rowcodec.SourceOrderFamily)
			if err != nil {
				return err
			}
			// Leave room for setup, one pair and the next order key, but
			// not its canonical key and DATA. That primary is missing.
			remaining := len(header) + scopedEdgeValueBytes + 2*(len(prefix)+1) +
				sourceRetirementPairBytes(len(prefix)) + len(prefix) + sourceRetirementOrderSuffix
			pause := errors.New("discovery turn full")
			admit := func(width int) error {
				if width > remaining {
					return pause
				}
				remaining -= width
				return nil
			}
			if reclaim, deferred, err := rows.CheckBoundedDanglingEdgeSourceRetirement(ctx, snap, gen, entry, now, nil, admit); !errors.Is(err, pause) || reclaim || deferred {
				t.Fatalf("turn refusal = %t/%t/%v, want an unclassified Edge", reclaim, deferred, err)
			}
			if _, _, err := rows.CheckBoundedDanglingEdgeSourceRetirement(ctx, snap, gen, entry, now, nil, nil); !errors.Is(err, ErrInvalidRow) {
				t.Fatalf("admitted fold did not detect the missing primary: %v", err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSummarizeEdgeSourcesOmitsOnlyRequestedRows(t *testing.T) {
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
	key := EdgeKey[string]{Tail: "dangling\x00tail", Head: "head"}
	neighbor := EdgeKey[string]{Tail: key.Tail, Head: key.Head + "\x00"}
	now := time.Unix(100, 0).UTC()
	soon, later := now.Add(time.Minute), now.Add(time.Hour)
	edge := Edge{LastOrdinal: 1}
	reset := SourceEntry{Source: Source{Weight: 1 << 50, Expiration: soon}}
	removed := SourceEntry{ID: SourceID{ContribID: [24]byte{1}}, Source: Source{Weight: 4}}
	live := SourceEntry{ID: SourceID{ContribID: [24]byte{2}}, Source: Source{Weight: 9, Expiration: later}}
	expired := SourceEntry{ID: SourceID{ContribID: [24]byte{3}}, Source: Source{Weight: 100, Expiration: now}}
	ordinal := SourceEntry{ID: SourceID{Ordinal: 1}, Source: Source{Weight: -(1 << 50)}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		if err := rows.PutEdge(b, gen, key, edge); err != nil {
			return err
		}
		for _, entry := range []SourceEntry{expired, live, removed, ordinal, reset} {
			if err := rows.ReplaceSource(b, gen, key, entry.ID, nil, &entry.Source); err != nil {
				return err
			}
		}
		if err := rows.PutEdge(b, gen, neighbor, Edge{}); err != nil {
			return err
		}
		return rows.ReplaceSource(b, gen, neighbor, removed.ID, nil, &removed.Source)
	}); err != nil {
		t.Fatal(err)
	}
	read := func() *ReadView {
		t.Helper()
		view, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = view.Close() })
		return view
	}
	legacy := read()
	for _, limit := range []int{0, 2, 7} {
		if got, err := rows.CountEdgeSourcesUpTo(ctx, legacy.Rows(), key, limit); err != nil || got != min(5, limit) {
			t.Fatalf("retained Source count at limit %d = %d/%v", limit, got, err)
		}
	}
	if _, err := rows.SourceFollowsBucket(ctx, legacy, key, removed.ID, removed.Source.HLC); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("unverified append ordering: %v", err)
	}
	inserted := SourceEntry{ID: SourceID{ContribID: [24]byte{2, 1}}, Source: Source{Weight: 5, Expiration: later}}
	if _, err := rows.SummarizeEdgeWithAdd(ctx, legacy, key, edge, inserted, now); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("unverified Add ordering: %v", err)
	}
	if _, err := rows.SummarizeEdgeSources(ctx, legacy.Snapshot, legacy.Generation, key, edge, now, nil); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("unverified source order: %v", err)
	}
	if _, err := rows.LiveSourceSummary(ctx, legacy.Rows(), EdgeEntry[string]{key, edge}, now, true); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("missing certified source order: %v", err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		return rows.MarkSourceOrder(b, gen)
	}); err != nil {
		t.Fatal(err)
	}
	pinned := read()
	for _, tc := range []struct {
		wall int64
		want int
	}{{-1, 5}, {0, 0}, {math.MaxInt64, 0}} {
		count := 0
		err := rows.VisitOrderedEdgeSourcesAfter(ctx, pinned, key, edge, hlc.Timestamp{WallNs: tc.wall, Logical: math.MaxUint16}, func(SourceID, Source) error {
			count++
			return nil
		})
		if err != nil || count != tc.want {
			t.Fatalf("strict order seek after %d visited %d Sources, err %v", tc.wall, count, err)
		}
	}
	withAdd, err := rows.SummarizeEdgeWithAdd(ctx, pinned, key, edge, inserted, now)
	if err != nil || withAdd.Count != 5 || withAdd.Weight != 18 || !withAdd.Permanent ||
		!withAdd.Explicit || !withAdd.Earliest.Equal(soon) || !withAdd.Latest.Equal(later) {
		t.Fatalf("ordered Add summary: %+v, %v", withAdd, err)
	}
	excluding := func(ids ...SourceID) func(SourceID, Source) bool {
		return func(id SourceID, _ Source) bool { return !slices.Contains(ids, id) }
	}
	planned, err := rows.SummarizeEdgeSources(ctx, pinned.Snapshot, pinned.Generation, key, edge, now, excluding(removed.ID))
	if err != nil {
		t.Fatal(err)
	}
	if planned.Key != key || planned.Edge != edge || planned.Weight != 9 || planned.Count != 3 ||
		!planned.Explicit || !planned.Permanent || !planned.Expiration().IsZero() || !planned.Expired || !planned.Earliest.Equal(soon) || !planned.Latest.Equal(later) {
		t.Fatalf("live summary: %+v", planned)
	}
	if retained := planned.Retained; retained.Weight != 109 || retained.Count != 4 ||
		!retained.Explicit || !retained.Earliest.Equal(now) || !retained.Latest.Equal(later) {
		t.Fatalf("retained summary: %+v", retained)
	}
	if got, err := rows.EdgeAt(ctx, pinned.Rows(), key, now); err != nil || got.Found {
		t.Fatalf("dangling edge exposed through public lookup: %+v, %v", got, err)
	}
	zero, err := rows.SummarizeEdgeSources(ctx, pinned.Snapshot, pinned.Generation, key, edge, now,
		excluding(removed.ID, live.ID, expired.ID))
	if err != nil || zero.Reclaimable() || zero.Weight != 0 || zero.Count != 2 || zero.Retained.Count != 2 || zero.Expired || zero.Explicit {
		t.Fatalf("surviving zero-weight bucket: %+v, %v", zero, err)
	}
	dead, err := rows.SummarizeEdgeSources(ctx, pinned.Snapshot, pinned.Generation, key, edge, later,
		excluding(removed.ID, ordinal.ID))
	if err != nil || dead.Count != 0 || dead.Retained.Count != 3 || !dead.Expired || !dead.Retained.Explicit {
		t.Fatalf("expired rows must remain represented: %+v, %v", dead, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := rows.SummarizeEdgeSources(canceled, pinned.Snapshot, pinned.Generation, key, edge, now, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled summary: %v", err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		return rows.ReplaceSource(b, gen, key, removed.ID, &removed.Source, nil)
	}); err != nil {
		t.Fatal(err)
	}
	current := read()
	if got, err := rows.CountEdgeSourcesUpTo(ctx, current.Rows(), key, 7); err != nil || got != 4 {
		t.Fatalf("selected cut retained Source count = %d/%v", got, err)
	}
	if got, err := rows.CountEdgeSourcesUpTo(ctx, pinned.Rows(), key, 7); err != nil || got != 5 {
		t.Fatalf("old pin retained Source count = %d/%v", got, err)
	}
	if got, err := rows.SummarizeEdgeSources(ctx, current.Snapshot, current.Generation, key, edge, now, nil); err != nil || got != planned {
		t.Fatalf("committed summary: %+v, %v, want %+v", got, err, planned)
	}
	if _, found, err := rows.GetSource(pinned.Snapshot, pinned.Generation, key, removed.ID); err != nil || !found {
		t.Fatalf("pinned cut lost the removed source: found=%t, err=%v", found, err)
	}
}

func TestSourceOrderFoldMatchesCanonicalFloat32AndReadBudget(t *testing.T) {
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
	key := EdgeKey[string]{Tail: "a\x00", Head: "b"}
	nonfinite := EdgeKey[string]{Tail: "a\x00", Head: "infinite"}
	now := time.Unix(100, 0).UTC()
	later := now.Add(time.Hour)
	const count = 1536
	base := Source{Weight: 1 << 50}
	id := SourceID{ContribID: [24]byte{1}}
	before := Source{Weight: 7, HLC: hlc.Timestamp{WallNs: 1}, Expiration: later}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		return errors.Join(
			rows.PutVertex(b, gen, key.Tail, Vertex[string]{}),
			rows.PutVertex(b, gen, key.Head, Vertex[string]{}),
			rows.PutVertex(b, gen, nonfinite.Head, Vertex[string]{}),
			putResetForTest(rows, b, gen, key, Edge{LastOrdinal: count}, base),
			putResetForTest(rows, b, gen, nonfinite, Edge{LastOrdinal: 1}, Source{Weight: float32(math.Inf(1))}),
			rows.PutSource(b, gen, nonfinite, SourceID{Ordinal: 1}, Source{Weight: float32(math.Inf(-1))}),
			rows.PutSource(b, gen, key, SourceID{Ordinal: 1}, Source{Weight: -(1 << 50)}),
			rows.PutSource(b, gen, key, SourceID{Ordinal: 2}, Source{Weight: 9}),
			rows.PutSource(b, gen, key, SourceID{Ordinal: 3}, Source{Weight: 999, Expiration: now}),
			rows.PutSource(b, gen, key, SourceID{ContribID: [24]byte{2}}, Source{Weight: 3, HLC: hlc.Timestamp{WallNs: -1}}),
			rows.PutSource(b, gen, key, id, before),
		)
	}); err != nil {
		t.Fatal(err)
	}
	for first := uint64(4); first <= count; first += 256 {
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
			for i := min(count, first+255); i >= first; i-- {
				if err := rows.PutSource(b, gen, key, SourceID{Ordinal: i}, Source{}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	read := func() *ReadView {
		t.Helper()
		cut, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cut.Close() })
		return cut
	}
	fold := func(cut *ReadView, k EdgeKey[string]) (EdgeDetail, int, int) {
		t.Helper()
		var calls, bytes int
		detail, err := rows.EdgeAtWithReadCharge(ctx, cut.Rows(), k, now, func(n int) error {
			calls++
			bytes += n
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return detail, calls, bytes
	}
	legacy := read()
	if err := rows.EnsureSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	ordered := read()
	if ordered.Generation != legacy.Generation || ordered.Revision != legacy.Revision {
		t.Fatal("building Source order changed the graph cut")
	}
	for _, k := range []EdgeKey[string]{key, nonfinite} {
		want, wantCalls, wantBytes := fold(legacy, k)
		got, gotCalls, gotBytes := fold(ordered, k)
		if got.Found != want.Found || math.Float32bits(got.Weight) != math.Float32bits(want.Weight) || got.Expiration != want.Expiration || gotCalls != wantCalls || gotBytes != wantBytes {
			t.Fatalf("%+v: ordered %v/%d/%d, legacy %v/%d/%d", k, got, gotCalls, gotBytes, want, wantCalls, wantBytes)
		}
	}
	if got, _, _ := fold(ordered, key); got.Weight != 16 || !got.Expiration.IsZero() {
		t.Fatalf("canonical order = %+v", got)
	}
	for _, prefix := range []string{"", key.Tail} {
		count := 0
		for edge, err := range rows.OrderedFoldedEdges(ctx, ordered.Rows(), prefix, now) {
			if err != nil {
				t.Fatal(err)
			}
			want, _, _ := fold(legacy, edge.Key)
			if math.Float32bits(edge.Detail.Weight) != math.Float32bits(want.Weight) {
				t.Fatalf("wide fold = %+v, want %+v", edge, want)
			}
			count++
		}
		if count != 2 {
			t.Fatalf("prefix %q returned %d Edges", prefix, count)
		}
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		after := Source{Weight: 20, HLC: hlc.Timestamp{WallNs: -2}}
		return rows.ReplaceSource(b, gen, key, id, &before, &after)
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.EnsureSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := fold(read(), key); got.Weight != 9 || !got.Expiration.IsZero() {
		t.Fatalf("replacement retained stale order = %+v", got)
	}
	if got, _, _ := fold(ordered, key); got.Weight != 16 {
		t.Fatalf("pinned order changed = %+v", got)
	}
}

func TestSourceInsertionsForEdgesBindBothRowsToCompositeIdentity(t *testing.T) {
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	const generation = 7
	a, b := EdgeKey[string]{Tail: "tail", Head: "head"}, EdgeKey[string]{Tail: "head", Head: "tail"}
	id := SourceID{ContribID: [24]byte{1}}
	values := map[EdgeKey[string]]Source{
		a: {HLC: hlc.Timestamp{WallNs: 11}, Weight: 1},
		b: {HLC: hlc.Timestamp{WallNs: 22}, Weight: 2},
	}
	lookup := func(key EdgeKey[string], contribution [24]byte) (Source, bool) {
		value, found := values[key]
		return value, found && contribution == id.ContribID
	}
	inserts, err := rows.SourceInsertionsForEdges(generation, []EdgeKey[string]{a, b}, 2, lookup)
	if err != nil || inserts.count != 4 {
		t.Fatalf("two-bucket Source proof = %+v/%v", inserts, err)
	}
	bucketRows := func(gen uint64, key EdgeKey[string], source Source) (primary, order tarp.Entry) {
		t.Helper()
		tuple, err := rows.sourceTuple(gen, rowcodec.SourceFamily, key, id)
		if err != nil {
			t.Fatal(err)
		}
		primary.Key, err = rowcodec.SourceTupleCodec.Encode(tuple)
		if err != nil {
			t.Fatal(err)
		}
		primary.Value = encodeSource(source)
		order.Key, err = tuple.OrderKey(source.HLC)
		if err != nil {
			t.Fatal(err)
		}
		return primary, order
	}
	for _, tc := range []struct {
		name string
		gen  uint64
		key  EdgeKey[string]
		row  Source
		want bool
	}{
		{"first bucket", generation, a, values[a], true},
		{"second bucket with same ID", generation, b, values[b], true},
		{"source moved to another bucket", generation, b, values[a], false},
		{"unknown bucket", generation, EdgeKey[string]{Tail: a.Tail, Head: "other"}, values[a], false},
		{"different generation", generation + 1, a, values[a], false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary, order := bucketRows(tc.gen, tc.key, tc.row)
			if got, gotOrder := inserts.matches(primary), inserts.matches(order); got != tc.want || gotOrder != tc.want {
				t.Fatalf("matched primary=%t order=%t, want %t", got, gotOrder, tc.want)
			}
		})
	}
	if _, err := rows.SourceInsertionsForEdges(generation, []EdgeKey[string]{a, a}, 2, lookup); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("duplicate affected bucket = %v", err)
	}
}

func TestCompareGraphSourceAppendsRequiresExactBoundedPairs(t *testing.T) {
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
	first := EdgeKey[string]{Tail: "a\x00", Head: "b"}
	second := EdgeKey[string]{Tail: first.Head, Head: first.Tail}
	wide := EdgeKey[string]{Tail: strings.Repeat("long", 4096), Head: first.Head}
	oldID := SourceID{ContribID: [24]byte{1}}
	newID := SourceID{ContribID: [24]byte{2}}
	old := Source{HLC: hlc.Timestamp{WallNs: 1}, Weight: 3}
	add := Source{HLC: hlc.Timestamp{WallNs: 2}, Weight: 5}
	at := time.Unix(3, 0)
	seed := func(gen uint64, b Writer) error {
		for _, key := range []EdgeKey[string]{first, second, wide} {
			if err := rows.PutEdge(b, gen, key, Edge{}); err != nil {
				return err
			}
			if err := rows.ReplaceSource(b, gen, key, oldID, nil, &old); err != nil {
				return err
			}
		}
		return nil
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		return seed(gen, b)
	}); err != nil {
		t.Fatal(err)
	}
	type writeRows func(uint64, Writer) error
	for _, tc := range []struct {
		name  string
		write writeRows
		match bool
		count int
	}{
		{name: "equal", match: true},
		{name: "same explicit ID on different buckets", match: true, count: 1, write: func(gen uint64, b Writer) error {
			for _, key := range []EdgeKey[string]{first, second} {
				if err := rows.ReplaceSource(b, gen, key, newID, nil, &add); err != nil {
					return err
				}
			}
			return nil
		}},
		{name: "primary without order", write: func(gen uint64, b Writer) error {
			return rows.PutSource(b, gen, first, newID, add)
		}},
		{name: "order without primary", write: func(gen uint64, b Writer) error {
			tuple, err := rows.sourceTupleForWriter(b, gen, first, newID)
			if err != nil {
				return err
			}
			key, err := tuple.OrderKey(add.HLC)
			if err != nil {
				return err
			}
			b.Put(key, nil)
			return nil
		}},
		{name: "wrong order stamp", write: func(gen uint64, b Writer) error {
			if err := rows.PutSource(b, gen, first, newID, add); err != nil {
				return err
			}
			tuple, err := rows.sourceTupleForWriter(b, gen, first, newID)
			if err != nil {
				return err
			}
			key, err := tuple.OrderKey(old.HLC)
			if err != nil {
				return err
			}
			b.Put(key, nil)
			return nil
		}},
		{name: "live finite Sources", match: true, count: 1, write: func(gen uint64, b Writer) error {
			finite := add
			finite.Expiration = at.Add(time.Nanosecond)
			for _, key := range []EdgeKey[string]{first, second} {
				if err := rows.ReplaceSource(b, gen, key, newID, nil, &finite); err != nil {
					return err
				}
			}
			return nil
		}},
		{name: "Source at its deadline", write: func(gen uint64, b Writer) error {
			finite := add
			finite.Expiration = at
			return rows.ReplaceSource(b, gen, first, newID, nil, &finite)
		}},
		{name: "replaced Source", write: func(gen uint64, b Writer) error {
			return rows.ReplaceSource(b, gen, first, oldID, &old, &add)
		}},
		{name: "removed Source", write: func(gen uint64, b Writer) error {
			return rows.ReplaceSource(b, gen, first, oldID, &old, nil)
		}},
		{name: "changed header", write: func(gen uint64, b Writer) error {
			return rows.PutEdge(b, gen, first, Edge{HLC: old.HLC})
		}},
		{name: "more than the key byte budget", write: func(gen uint64, b Writer) error {
			for i := range 128 {
				id := SourceID{ContribID: [24]byte{0xfd, byte(i)}}
				if err := rows.ReplaceSource(b, gen, wide, id, nil, &add); err != nil {
					return err
				}
			}
			return nil
		}},
		{name: "more than the maximum number", write: func(gen uint64, b Writer) error {
			for i := 0; i <= MaxSnapshotSourceAppends; i++ {
				id := SourceID{ContribID: [24]byte{0xfe, byte(i >> 8), byte(i)}}
				if err := rows.ReplaceSource(b, gen, first, id, nil, &add); err != nil {
					return err
				}
			}
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			if err := target.Apply(seed); err != nil {
				t.Fatal(err)
			}
			if tc.write != nil {
				if err := target.Apply(tc.write); err != nil {
					t.Fatal(err)
				}
			}
			if err := target.Inspect(ctx, func(active, staged GenerationRows) error {
				counts, matched, err := rows.CompareGraphSourceAppends(ctx, staged, active, at)
				if err != nil || matched != tc.match || counts[first] != tc.count || counts[second] != tc.count ||
					(tc.count == 0 && counts != nil) || (tc.count > 0 && len(counts) != 2) {
					t.Fatalf("append comparison = %v/%t/%v, want count %d in each Edge, match %t", counts, matched, err, tc.count, tc.match)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
