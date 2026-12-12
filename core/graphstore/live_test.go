package graphstore

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestEdgeAtCanonicalCausalOrderAndExpiration(t *testing.T) {
	db, err := tarp.Open(t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	k := EdgeKey[string]{Tail: "v", Head: "v"}
	now := time.Unix(0, 0).UTC()
	later := now.Add(time.Hour)
	var b tarp.WriteBatch
	if err := rows.PutVertex(&b, 1, "v", Vertex[string]{Expiration: later}); err != nil {
		t.Fatal(err)
	}
	if err := rows.PutEdge(&b, 1, k, Edge{}); err != nil {
		t.Fatal(err)
	}
	// ID ordering gives ((1<<50)+9)-(1<<50) == 0, but causal order
	// gives ((1<<50)-(1<<50))+9 == 9.
	for _, row := range []struct {
		id     byte
		ts     int64
		weight float32
		expiry time.Time
	}{
		{1, 1, 1 << 50, time.Time{}}, {2, 3, 9, later}, {3, 2, -(1 << 50), time.Time{}}, {4, 4, 8, now},
	} {
		id := SourceID{ContribID: [24]byte{row.id}}
		source := Source{Weight: row.weight, HLC: hlc.Timestamp{WallNs: row.ts}, Expiration: row.expiry}
		if err := rows.ReplaceSource(&b, 1, k, id, nil, &source); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Apply(&b); err != nil {
		t.Fatal(err)
	}
	snap, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	view := GenerationRows{&generationCut{snapshot: snap, generation: 1}}
	d, err := rows.EdgeAt(t.Context(), view, k, now)
	if err != nil || !d.Found || math.Float32bits(d.Weight) != math.Float32bits(9) || !d.Expiration.IsZero() {
		t.Fatalf("edge=%+v err=%v", d, err)
	}
	d, err = rows.EdgeAt(t.Context(), view, k, later)
	if err != nil || d.Found {
		t.Fatalf("expired vertex exposed edge=%+v err=%v", d, err)
	}
	var seal tarp.WriteBatch
	if err := rows.MarkSourceOrder(&seal, 1); err != nil {
		t.Fatal(err)
	}
	if err := db.Apply(&seal); err != nil {
		t.Fatal(err)
	}
	var charges []int
	charge := func(width int) error { charges = append(charges, width); return nil }
	if d, err := rows.OrderedEdgeAtWithReadCharge(t.Context(), view, k, now, charge); !errors.Is(err, ErrInvalidRow) || d.Found || len(charges) != 2 {
		t.Fatalf("old unmarked cut = %+v with %v charges, %v", d, charges, err)
	}
	ordered, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ordered.Close() })
	orderedView := GenerationRows{&generationCut{snapshot: ordered, generation: 1}}
	primary, err := rows.sourceKey(1, rowcodec.SourceFamily, k, SourceID{ContribID: [24]byte{1}})
	if err != nil {
		t.Fatal(err)
	}
	var damage tarp.WriteBatch
	damage.Put(primary, []byte{1})
	if err := db.Apply(&damage); err != nil {
		t.Fatal(err)
	}
	charges = nil
	got, err := rows.OrderedEdgeAtWithReadCharge(t.Context(), orderedView, k, now, charge)
	if err != nil || !got.Found || got.Weight != 9 || !got.Expiration.IsZero() || len(charges) != 6 ||
		!slices.Equal(charges[2:], []int{len(primary) + sourceSize, len(primary) + sourceSize, len(primary) + sourceSize, len(primary) + sourceSize}) {
		t.Fatalf("old certified cut = %+v with %v charges, %v", got, charges, err)
	}
	corrupted, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = corrupted.Close() })
	corruptedView := GenerationRows{&generationCut{snapshot: corrupted, generation: 1}}
	refused := errors.New("Source workspace unavailable")
	charges = nil
	got, err = rows.OrderedEdgeAtWithReadCharge(t.Context(), corruptedView, k, now, func(width int) error {
		charges = append(charges, width)
		if len(charges) == 3 {
			return refused
		}
		return nil
	})
	if err != refused || got.Found || len(charges) != 3 || charges[2] != len(primary)+1 {
		t.Fatalf("Source refusal = %+v with %v charges, %v", got, charges, err)
	}
	if _, err := rows.OrderedEdgeAtWithReadCharge(t.Context(), corruptedView, k, now, charge); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("otherwise admitted malformed Source = %v", err)
	}
}

func TestEdgeFoldsShareOnlySuccessfulPinnedSourceOrder(t *testing.T) {
	ctx := t.Context()
	db, err := tarp.Open(t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	const count = 16
	const gen = 1
	var batch tarp.WriteBatch
	batch.Put([]byte(manifestKey), (manifest{node: hlc.NodeID{1}, active: gen, allocated: gen}).encode())
	for i := range count {
		head := fmt.Sprintf("neighbor-%02d", i)
		if err := rows.PutVertex(&batch, gen, head, Vertex[string]{}); err != nil {
			t.Fatal(err)
		}
		if err := putResetForTest(rows, &batch, gen, EdgeKey[string]{Tail: "tail", Head: head}, Edge{}, Source{Weight: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if err := rows.MarkSourceOrder(&batch, gen); err != nil {
		t.Fatal(err)
	}
	if err := db.Apply(&batch); err != nil {
		t.Fatal(err)
	}
	snap, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = snap.Close() })
	cut := GenerationRows{&generationCut{snapshot: snap, generation: gen}}
	gets := func() uint64 {
		s := db.Stats()
		return s.ValueCache.Hits + s.ValueCache.Misses + s.MissingKeyLookups
	}
	before := gets()
	start := make(chan struct{})
	var workers sync.WaitGroup
	for i := range count {
		workers.Go(func() {
			<-start
			pair := EdgeKey[string]{Tail: "tail", Head: fmt.Sprintf("neighbor-%02d", i)}
			charged := 0
			d, err := rows.EdgeAtFromLiveEndpoint(ctx, cut, pair, pair.Tail, time.Time{}, func(_ int) error { charged++; return nil })
			if err != nil || !d.Found || d.Weight != 1 || charged != 3 {
				t.Errorf("Edge %v = %+v, %d charged reads, %v", pair, d, charged, err)
			}
		})
	}
	close(start)
	workers.Wait()
	// Each Edge probes the other endpoint, header and canonical Source.
	// The one additional Tarp Get reads the marker, outside logical charges.
	if got := gets() - before; got != 3*count+1 {
		t.Fatalf("%d pinned Edges made %d Tarp point reads, want %d", count, got, 3*count+1)
	}
	before = gets()
	folded := 0
	for edge, err := range rows.OrderedFoldedEdges(ctx, cut, "", time.Time{}) {
		if err != nil || edge.Detail.Weight != 1 {
			t.Fatalf("range fold returned %+v, %v", edge, err)
		}
		folded++
	}
	// The range reads the retirement locator once, then merges headers and
	// ordered keys, probing each selected canonical Source.
	if got := gets() - before; folded != count || got != count+1 {
		t.Fatalf("range fold returned %d Edges with %d Tarp point reads, want %d/%d", folded, got, count, count+1)
	}
	if err := snap.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := rows.LiveSourceSummary(ctx, cut, EdgeEntry[string]{Key: EdgeKey[string]{Tail: "tail", Head: "neighbor-00"}}, time.Time{}, true); !errors.Is(err, tarp.ErrClosed) {
		t.Fatalf("cached marker bypassed the closed source scan: %v", err)
	}
}

func TestEdgeSourceOrderCutTransitions(t *testing.T) {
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
	read := func() *ReadView {
		t.Helper()
		v, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = v.Close() })
		return v
	}
	empty := read()
	unused := EdgeKey[string]{Tail: "absent", Head: "absent"}
	check := func(cut GenerationRows, wantReady bool, wantErr error) {
		t.Helper()
		ready, err := cut.hasSourceOrder()
		if ready != wantReady || !errors.Is(err, wantErr) || cut.orderVerified.Load() != wantReady {
			t.Fatalf("generation %d order = %v, cached=%t, err=%v", cut.ID(), ready, cut.orderVerified.Load(), err)
		}
	}
	if d, err := rows.EdgeAt(ctx, empty.Rows(), unused, time.Time{}); err != nil || d.Found || empty.rows.orderVerified.Load() {
		t.Fatalf("empty generation folded an absent edge: %+v, %v", d, err)
	}
	check(empty.Rows(), false, nil)
	if err := db.UpdateRows(ctx, func(id uint64, _ *tarp.Snapshot, w Writer) error {
		return rows.MarkSourceOrder(w, id)
	}); err != nil {
		t.Fatal(err)
	}
	certified := read()
	check(certified.Rows(), true, nil)
	check(empty.Rows(), false, nil)
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(id uint64, w Writer) error {
		key, err := rowcodec.FamilyPrefix(id, rowcodec.SourceOrderFamily)
		if err == nil {
			w.Put(key, []byte("invalid"))
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.Inspect(ctx, func(active, staged GenerationRows) error {
		check(active, true, nil)
		check(staged, false, ErrInvalidRow)
		check(staged, false, ErrInvalidRow)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A generation may deliberately have no projection. Publishing it must
	// not carry positive evidence from the previous active generation.
	if err := target.Apply(func(id uint64, w Writer) error {
		key, err := rowcodec.FamilyPrefix(id, rowcodec.SourceOrderFamily)
		if err == nil {
			w.Delete(key)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	replacement := read()
	check(replacement.Rows(), false, nil)
	check(certified.Rows(), true, nil)
	if _, err := rows.LiveSourceSummary(ctx, replacement.Rows(), EdgeEntry[string]{Key: unused}, time.Time{}, true); !errors.Is(err, ErrInvalidRow) {
		t.Fatalf("required order accepted missing marker: %v", err)
	}
}

func TestVertexLivenessChargesPinnedMetadata(t *testing.T) {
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
	const key = "vertex"
	now := time.Unix(1, 0)
	if err := db.UpdateRows(ctx, func(id uint64, _ *tarp.Snapshot, w Writer) error {
		return rows.PutVertex(w, id, key, Vertex[string]{Value: "live payload"})
	}); err != nil {
		t.Fatal(err)
	}
	next, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer next.Abort()
	if err := next.Apply(func(id uint64, w Writer) error {
		return rows.PutVertex(w, id, key, Vertex[string]{Value: "expired payload", Expiration: now})
	}); err != nil {
		t.Fatal(err)
	}
	if err := next.Inspect(ctx, func(active, staged GenerationRows) error {
		for _, tc := range []struct {
			cut  GenerationRows
			key  string
			size int
			live bool
		}{
			{active, key, vertexHeaderSize, true},
			{staged, key, vertexHeaderSize, false},
			{active, "missing", 0, false},
		} {
			physical, err := rows.vertexKey(tc.cut.ID(), rowcodec.VertexMetadataFamily, tc.key)
			if err != nil {
				return err
			}
			var charges []int
			live, err := rows.HasVertexAtWithReadCharge(tc.cut, tc.key, now, func(bytes int) error {
				charges = append(charges, bytes)
				return nil
			})
			if err != nil || live != tc.live || len(charges) != 1 || charges[0] != len(physical)+tc.size {
				t.Fatalf("generation %d key %q: live=%v charges=%v err=%v", tc.cut.ID(), tc.key, live, charges, err)
			}
		}
		refused := errors.New("row charge refused")
		live, err := rows.HasVertexAtWithReadCharge(active, key, now, func(int) error { return refused })
		if live || !errors.Is(err, refused) {
			t.Fatalf("refused charge: live=%v err=%v", live, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestVertexProjectionChargesAttachmentBeforeFetching(t *testing.T) {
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
	payload := strings.Repeat("vertex attachment", 1024)
	now := time.Unix(1, 0)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		attachment := rowcodec.AppendMetadata(nil, time.Time{}, hlc.Timestamp{})
		attachment = append(attachment, payload...)
		header, err := encodeVertexHeader(attachment)
		if err != nil {
			return err
		}
		mismatched := append([]byte(nil), attachment...)
		mismatched[len(mismatched)-1] ^= 1
		for _, item := range []struct {
			key    string
			family byte
			data   []byte
		}{
			{"orphan", rowcodec.VertexFamily, attachment},
			{"unpaired", rowcodec.VertexMetadataFamily, header},
			{"bad-digest", rowcodec.VertexMetadataFamily, header},
			{"bad-digest", rowcodec.VertexFamily, mismatched},
		} {
			key, err := rows.vertexKey(gen, item.family, item.key)
			if err != nil {
				return err
			}
			w.Put(key, item.data)
		}
		return rows.PutVertex(w, gen, "live", Vertex[string]{Value: payload})
	}); err != nil {
		t.Fatal(err)
	}
	refused := errors.New("attachment allowance exhausted")
	if err := db.WithReadView(func(view *ReadView) error {
		key, err := rows.vertexKey(view.Generation, rowcodec.VertexFamily, "live")
		if err != nil {
			return err
		}
		remaining := len(key) + rowcodec.MetadataSize + len(payload)
		calls := 0
		charge := func(cost int) error {
			calls++
			if cost > remaining {
				return refused
			}
			remaining -= cost
			return nil
		}
		if value, found, err := rows.VertexAtWithReadCharge(view.Rows(), "live", now, charge); err != nil ||
			!found || value != payload || remaining != 0 || calls != 1 {
			t.Fatalf("exact allowance: found=%v, remaining=%d, calls=%d, err=%v", found, remaining, calls, err)
		}
		remaining = len(key) + rowcodec.MetadataSize + len(payload) - 1
		if value, found, err := rows.VertexAtWithReadCharge(view.Rows(), "live", now, charge); !errors.Is(err, refused) || value != "" || found {
			t.Fatalf("one byte short: found=%v, err=%v", found, err)
		}
		for _, key := range []string{"orphan", "unpaired"} {
			if _, _, err := rows.VertexAtWithReadCharge(view.Rows(), key, now, func(int) error { return refused }); !errors.Is(err, ErrInvalidRow) {
				t.Fatalf("refused allowance accepted an unpaired %q: %v", key, err)
			}
		}
		if _, _, err := rows.VertexAtWithReadCharge(view.Rows(), "bad-digest", now, func(int) error { return nil }); !errors.Is(err, ErrInvalidRow) {
			t.Fatalf("admitted payload bypassed the header digest: %v", err)
		}
		missing, err := rows.vertexKey(view.Generation, rowcodec.VertexFamily, "missing")
		if err != nil {
			return err
		}
		remaining, calls = len(missing), 0
		if _, found, err := rows.VertexAtWithReadCharge(view.Rows(), "missing", now, charge); err != nil || found || remaining != 0 || calls != 1 {
			t.Fatalf("missing attachment probe: found=%v, remaining=%d, calls=%d, err=%v", found, remaining, calls, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		// If the attachment had already been fetched before the charge, the
		// owned Tarp copy could still be decoded after the pin closes.
		if _, found, err := rows.VertexAtWithReadCharge(view.Rows(), "live", now, func(int) error { return view.Close() }); found ||
			!errors.Is(err, tarp.ErrClosed) {
			t.Fatalf("attachment was fetched before its allowance: found=%v, err=%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
