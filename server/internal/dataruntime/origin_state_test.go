package dataruntime

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
)

func TestOriginStateTracker_ContiguousAndSnapshotAdvance(t *testing.T) {
	tracker := newOriginStateTracker()
	origin := hlc.NodeID{0x41}
	ts := hlc.Timestamp{WallNs: 1, NodeID: origin}
	if tracker.Record(origin, 3, ts) {
		t.Fatal("future seq advanced an empty origin")
	}
	if !tracker.Record(origin, 1, ts) {
		t.Fatal("first contiguous seq was rejected")
	}
	if tracker.Record(origin, 3, ts) || tracker.Record(origin, 1, ts) {
		t.Fatal("gap or duplicate advanced origin")
	}
	if got := tracker.LocalSeq(origin); got != 1 {
		t.Fatalf("origin cursor = %d, want 1", got)
	}
	if !tracker.AdvanceSnapshot(origin, 3, ts) {
		t.Fatal("verified snapshot cutoff did not advance")
	}
	if tracker.Record(origin, 5, ts) || !tracker.Record(origin, 4, ts) {
		t.Fatal("contiguous rule was lost after snapshot")
	}
	if got := tracker.LocalSeq(origin); got != 4 {
		t.Fatalf("origin cursor = %d, want 4", got)
	}
}

func TestOriginStateStageNewOriginAbortAndCommit(t *testing.T) {
	tracker := newOriginStateTracker()
	origin := hlc.NodeID{0x51}
	ts := hlc.Timestamp{WallNs: 7, NodeID: origin}
	stage, ok := tracker.stageNext(origin, 1, ts)
	if !ok {
		t.Fatal("new contiguous origin was rejected")
	}
	stage.Abort()
	stage.Abort() // A deferred panic guard after a handled abort is harmless.
	if got := tracker.OriginCount(); got != 0 {
		t.Fatalf("origin count after abort = %d, want 0", got)
	}
	if got := tracker.States(); len(got) != 0 {
		t.Fatalf("states after abort = %+v, want empty", got)
	}
	stage, ok = tracker.stageNext(origin, 1, ts)
	if !ok {
		t.Fatal("aborted new-origin seq was not reusable")
	}
	stage.Commit()
	stage.Abort() // A deferred guard after commit must not roll back.
	if got := tracker.States(); !reflect.DeepEqual(got, []OriginState{{Origin: origin, LastSeq: 1, LastHLC: ts}}) {
		t.Fatalf("states after commit = %+v, want exact committed row", got)
	}
}

func TestOriginStateStageExistingRowRestoresExactPriorHLC(t *testing.T) {
	tracker := newOriginStateTracker()
	origin := hlc.NodeID{0x61}
	oldTS := hlc.Timestamp{WallNs: 11, Logical: 3, NodeID: origin}
	newTS := hlc.Timestamp{WallNs: 12, Logical: 4, NodeID: origin}
	if !tracker.Record(origin, 1, oldTS) {
		t.Fatal("seed Record failed")
	}
	stage, ok := tracker.stageNext(origin, 2, newTS)
	if !ok {
		t.Fatal("next contiguous row was rejected")
	}
	stage.Abort()
	if got := tracker.States(); !reflect.DeepEqual(got, []OriginState{{Origin: origin, LastSeq: 1, LastHLC: oldTS}}) {
		t.Fatalf("states after abort = %+v, want exact old row", got)
	}
	stage, ok = tracker.stageNext(origin, 2, newTS)
	if !ok {
		t.Fatal("aborted seq was not reusable")
	}
	stage.Commit()
	if got := tracker.States(); !reflect.DeepEqual(got, []OriginState{{Origin: origin, LastSeq: 2, LastHLC: newTS}}) {
		t.Fatalf("states after commit = %+v, want exact new row", got)
	}
}

func TestOriginStateStageRejectsInvalidDuplicateAndGapWithoutLocking(t *testing.T) {
	tracker := newOriginStateTracker()
	origin := hlc.NodeID{0x71}
	ts := hlc.Timestamp{WallNs: 1, NodeID: origin}
	for _, tc := range []struct {
		name   string
		origin hlc.NodeID
		seq    uint64
	}{
		{name: "zero origin", seq: 1},
		{name: "zero seq", origin: origin, seq: 0},
		{name: "new origin gap", origin: origin, seq: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if stage, ok := tracker.stageNext(tc.origin, tc.seq, ts); ok || stage != nil {
				t.Fatalf("invalid row accepted: stage=%+v ok=%v", stage, ok)
			}
			if got := tracker.OriginCount(); got != 0 {
				t.Fatalf("invalid row left count %d, want 0", got)
			}
		})
	}
	if !tracker.Record(origin, 1, ts) {
		t.Fatal("seed Record failed")
	}
	for _, seq := range []uint64{0, 1, 3} {
		if stage, ok := tracker.stageNext(origin, seq, ts); ok || stage != nil {
			t.Fatalf("duplicate/gap seq %d accepted: stage=%+v ok=%v", seq, stage, ok)
		}
		if got := tracker.LocalSeq(origin); got != 1 {
			t.Fatalf("invalid seq %d changed cursor to %d", seq, got)
		}
	}
}

func TestOriginStateStageHidesTentativeRowFromReaders(t *testing.T) {
	tracker := newOriginStateTracker()
	origin := hlc.NodeID{0x81}
	ts := hlc.Timestamp{WallNs: 1, NodeID: origin}
	stage, ok := tracker.stageNext(origin, 1, ts)
	if !ok {
		t.Fatal("stage failed")
	}
	defer stage.Abort()
	started := make(chan struct{})
	read := make(chan uint64, 1)
	go func() {
		close(started)
		read <- tracker.LocalSeq(origin)
	}()
	<-started
	select {
	case got := <-read:
		t.Fatalf("tentative row became visible early: seq=%d", got)
	case <-time.After(25 * time.Millisecond):
	}
	stage.Commit()
	select {
	case got := <-read:
		if got != 1 {
			t.Fatalf("post-commit seq = %d, want 1", got)
		}
	case <-time.After(time.Second):
		t.Fatal("reader remained blocked after Commit")
	}
}

func TestOriginStateStageDeferredAbortAfterPanic(t *testing.T) {
	tracker := newOriginStateTracker()
	origin := hlc.NodeID{0x91}
	ts := hlc.Timestamp{WallNs: 1, NodeID: origin}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("simulated WAL panic did not propagate")
			}
		}()
		stage, ok := tracker.stageNext(origin, 1, ts)
		if !ok {
			t.Fatal("stage failed")
		}
		defer stage.Abort()
		panic("simulated WAL panic")
	}()
	if got := tracker.OriginCount(); got != 0 {
		t.Fatalf("deferred Abort left count %d, want 0", got)
	}
	if !tracker.Record(origin, 1, ts) {
		t.Fatal("tracker remained locked or rejected row after panic rollback")
	}
}

func TestOriginReceiptProjectionAndDominance(t *testing.T) {
	tracker := newOriginStateTracker()
	origin := hlc.NodeID{1}
	first := hlc.Timestamp{WallNs: 10, NodeID: origin}
	stable := OriginState{Origin: hlc.NodeID{2}, LastSeq: 1, LastHLC: hlc.Timestamp{WallNs: 11, NodeID: hlc.NodeID{2}}}
	if !tracker.Record(origin, 1, first) {
		t.Fatal("failed to seed origin")
	}
	if !tracker.Record(stable.Origin, stable.LastSeq, stable.LastHLC) {
		t.Fatal("failed to seed unchanged origin")
	}
	newer := hlc.Timestamp{WallNs: 20, NodeID: origin}
	added := OriginState{Origin: hlc.NodeID{3}, LastSeq: 17, LastHLC: hlc.Timestamp{WallNs: 21, NodeID: hlc.NodeID{3}}}
	source := []OriginState{{Origin: origin, LastSeq: 2, LastHLC: newer}, stable, added}
	validate := func(candidate []OriginState) error {
		return validateOriginStateDominance(candidate, func(visit func(OriginState) error) error {
			for _, row := range tracker.States() {
				if err := visit(row); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err := validate(source); err != nil {
		t.Fatal(err)
	}
	stage := tracker.stageReceiptOriginProjection(source)
	if len(stage.previous) != 2 {
		t.Fatalf("origin undo holds %d rows, want only the two changes", len(stage.previous))
	}
	stage.Abort()
	if got := tracker.States(); len(got) != 2 || got[0].LastSeq != 1 || got[0].LastHLC != first || got[1] != stable {
		t.Fatalf("abort origin state = %+v", got)
	}
	stage = tracker.stageReceiptOriginProjection(source)
	stage.Commit()
	if got := tracker.States(); len(got) != 3 || got[0].LastSeq != 2 || got[0].LastHLC != newer || got[1] != stable || got[2] != added {
		t.Fatalf("committed origin state = %+v", got)
	}
	if err := validate([]OriginState{{Origin: origin, LastSeq: 1, LastHLC: first}, stable, added}); err == nil {
		t.Fatal("regressing origin vector passed dominance")
	}
	if err := validate([]OriginState{{Origin: origin, LastSeq: 2, LastHLC: first}, stable, added}); err == nil {
		t.Fatal("equal sequence with mismatched HLC passed dominance")
	}
	if err := validate(source[:2]); err != errOriginStateRegresses {
		t.Fatalf("origin removal dominance = %v", err)
	}
}

func TestOriginGraphProjectionReservesWithoutReplacingPriorRows(t *testing.T) {
	tracker := newOriginStateTracker()
	first, second, added, dominated := hlc.NodeID{1}, hlc.NodeID{2}, hlc.NodeID{3}, hlc.NodeID{4}
	stamp := hlc.Timestamp{WallNs: 1, NodeID: first}
	old := originRow{seq: 1, hlc: stamp}
	stale := originRow{seq: 7, hlc: stamp}
	tracker.m[first], tracker.m[second], tracker.m[dominated] = old, stale, stale
	union := tarpGraphOriginUnion{cutoffs: []snapshotOriginCutoff{
		{origin: first, seq: 2}, {origin: second, seq: 3}, {origin: added, seq: 4}, {origin: dominated, seq: 5},
	}}
	for index := range 3 {
		union.advances.mark(index, len(union.cutoffs))
	}
	stage := tracker.stageGraphOriginProjection(union, stamp)
	defer stage.Abort()
	if value, exists := tracker.m[added]; !exists || value != (originRow{}) || len(stage.reserved) != 1 || !stage.reserved.has(2) {
		t.Fatalf("stage did not reserve the new map cell: %+v/%t, bits %v", value, exists, stage.reserved)
	}
	if tracker.m[first] != old || tracker.m[second] != stale || tracker.m[dominated] != stale {
		t.Fatal("pre-WAL stage replaced an existing recovery row")
	}
	stage.Abort()
	if _, exists := tracker.m[added]; exists || tracker.m[first] != old || tracker.m[second] != stale || tracker.m[dominated] != stale {
		t.Fatal("refusal changed the original recovery projection")
	}
	stage = tracker.stageGraphOriginProjection(union, stamp)
	defer stage.Abort()
	stage.Commit()
	for i, id := range []hlc.NodeID{first, second, added} {
		if got := tracker.m[id]; got != (originRow{seq: uint64(i + 2), hlc: stamp}) {
			t.Fatalf("published advance for %x = %+v", id, got)
		}
	}
	if tracker.m[dominated] != stale {
		t.Fatal("publication replaced a dominated origin")
	}
}

func BenchmarkOriginStateStageExistingRow(b *testing.B) {
	origin := hlc.NodeID{0xa1}
	ts := hlc.Timestamp{WallNs: 1, NodeID: origin}
	b.Run("Commit", func(b *testing.B) {
		tracker := newOriginStateTracker()
		if !tracker.Record(origin, 1, ts) {
			b.Fatal("seed Record failed")
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			stage, ok := tracker.stageNext(origin, uint64(i)+2, ts)
			if !ok {
				b.Fatal("stage failed")
			}
			stage.Commit()
		}
	})
	b.Run("Abort", func(b *testing.B) {
		tracker := newOriginStateTracker()
		if !tracker.Record(origin, 1, ts) {
			b.Fatal("seed Record failed")
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			stage, ok := tracker.stageNext(origin, 2, ts)
			if !ok {
				b.Fatal("stage failed")
			}
			stage.Abort()
		}
	})
}

func TestOriginResumeCursorChoosesFirstExhaustedOrigin(t *testing.T) {
	svc := NewExecutor(newFakeBackend())
	advance := func(id hlc.NodeID, seq uint64) {
		t.Helper()
		if !svc.origins.AdvanceSnapshot(id, seq, hlc.Timestamp{WallNs: 1, NodeID: id}) {
			t.Fatal("could not install test Origin")
		}
	}
	advance(hlc.NodeID{0x30}, math.MaxUint64)
	advance(hlc.NodeID{0x10}, 8)
	advance(hlc.NodeID{0x20}, math.MaxUint64)
	if cursor, err := svc.SubscribeResumeCursorContext(t.Context()); cursor != nil || connect.CodeOf(err) != connect.CodeResourceExhausted ||
		!strings.Contains(err.Error(), "subscribe cursor exhausted for origin 20000000000000000000000000000000") {
		t.Fatalf("exhausted cursor = %v, %v", cursor, err)
	}
}
