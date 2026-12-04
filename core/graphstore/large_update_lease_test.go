package graphstore

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowrun"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestRowRunChargeRejectsArithmeticOverflow(t *testing.T) {
	for _, trial := range []struct {
		name  string
		edits uint64
		key   uint64
	}{
		{name: "encoded record", edits: 1, key: math.MaxUint64},
		{name: "repeated record", edits: 4, key: math.MaxUint64 / 3},
		{name: "merge overlap", edits: 1, key: math.MaxUint64 / 2},
	} {
		t.Run(trial.name, func(t *testing.T) {
			var charge rowRunCharge
			charge.add(trial.edits, trial.key, 0)
			charge.finish()
			if !charge.overflow {
				t.Fatal("overflowing plan received an allowance")
			}
		})
	}
}

func TestRowRunLeaseCoversDeadlineAndTopologyCoalescence(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	raw, err := tarp.Open(dir, tarp.Options{MaxRecordBytes: 256 << 10, TargetSegmentBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(ctx, raw, dir, hlc.NodeID{1}, 0, true)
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
	oldEdge := EdgeKey[string]{Tail: "old\x00tail", Head: "end"}
	newEdge := EdgeKey[string]{Tail: "new", Head: "end"}
	floorKey := FloorKey[string]{Kind: EdgeTombstone, Tail: oldEdge.Tail, Head: oldEdge.Head}
	oldFloor := Floor{HLC: hlc.Timestamp{WallNs: 1}, Expiration: time.Unix(2, 0)}
	newFloor := Floor{HLC: hlc.Timestamp{WallNs: 3}, Expiration: time.Unix(4, 0)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(
			rows.PutEdge(w, gen, oldEdge, Edge{}),
			rows.MarkIncomingEdgeIndex(w, gen),
			rows.MarkSourceOrder(w, gen),
			rows.PutFloor(w, gen, floorKey, oldFloor),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(db.EnsureTopologyStats(ctx), db.EnsureTombstoneDeadlines(ctx)); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	})

	value := bytes.Repeat([]byte("a"), 128<<10)
	var attempts int
	prepare := func(gen uint64, snapshot *tarp.Snapshot, w Writer) error {
		attempts++
		if snapshot.Sequence() != old.Snapshot.Sequence() || gen != old.Generation {
			t.Fatal("lease and write observed different base cuts")
		}
		for i := range byte(36) {
			w.Put(append(ServicePrefix(gen), 101, i), value)
		}
		return errors.Join(rows.PutFloor(w, gen, floorKey, newFloor), rows.DeleteEdge(w, gen, oldEdge), rows.PutEdge(w, gen, newEdge, Edge{}))
	}
	if _, err := db.UpdateRowsWithScratchBudget(ctx, prepare, nil, TombstoneWitnesses{}, 1); !errors.Is(err, ErrRowRunScratchBudget) ||
		attempts != 2 || db.StorageObservation().GraphRowRunPeakOpenFiles != 0 ||
		db.CommittedRevision() != old.Revision {
		t.Fatalf("pre-spill lease refusal: attempts=%d, err=%v", attempts, err)
	}
	const budget = 10 << 20
	if _, err := db.UpdateRowsWithScratchBudget(ctx, prepare, nil, TombstoneWitnesses{}, budget); err != nil || attempts != 4 {
		t.Fatalf("lease changed the pinned retry: attempts=%d, err=%v", attempts, err)
	}
	observation := db.StorageObservation()
	if observation.GraphRowRunPeakOpenFiles < 2 || observation.GraphRowRunPeakEncodedBytes == 0 ||
		observation.GraphRowRunPeakEncodedBytes > budget || observation.GraphRowRunEncodedBytes != 0 || observation.GraphRowRunOpenFiles != 0 {
		t.Fatalf("overlapping run byte ownership = %+v, budget = %d", observation, budget)
	}
	if floor, found, err := rows.GetFloor(old.Snapshot, old.Generation, floorKey); err != nil || !found || floor.HLC != oldFloor.HLC || !floor.Expiration.Equal(oldFloor.Expiration) {
		t.Fatalf("old pin floor = %+v/%t/%v", floor, found, err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, floorKey)
		if err != nil || !found || floor.HLC != newFloor.HLC || !floor.Expiration.Equal(newFloor.Expiration) {
			t.Fatalf("selected floor = %+v/%t/%v", floor, found, err)
		}
		degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, newEdge.Tail)
		if err != nil || degree.Out != 1 || degree.In != 0 {
			t.Fatalf("selected degree = %+v/%v", degree, err)
		}
		return view.Rows().VerifyGraphMetadata(ctx)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRowRunLeaseRejectsGrowthOnSecondPrepare(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	raw, err := tarp.Open(dir, tarp.Options{MaxRecordBytes: 256, TargetSegmentBytes: 400})
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(ctx, raw, dir, hlc.NodeID{1}, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	before := db.CommittedRevision()
	var attempts int
	prepare := func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		attempts++
		n, value := byte(8), []byte{1}
		if attempts == 2 {
			n, value = 80, make([]byte, 64<<10)
		}
		for i := range n {
			writer.Put(append(ServicePrefix(gen), 74, i), value)
		}
		return nil
	}
	if _, err := db.UpdateRowsWithScratchBudget(ctx, prepare, nil, TombstoneWitnesses{}, 4096); !errors.Is(err, rowrun.ErrByteLeaseExceeded) ||
		attempts != 2 || db.CommittedRevision() != before {
		t.Fatalf("non-reproducible prepare escaped its exact reservation: attempts=%d, err=%v", attempts, err)
	}
	if observation := db.StorageObservation(); observation.GraphRowRunPeakOpenFiles != 1 || observation.GraphRowRunPeakEncodedBytes != 0 ||
		observation.GraphRowRunOpenFiles != 0 || observation.GraphRowRunEncodedBytes != 0 {
		t.Fatalf("failed second prepare wrote past or leaked the lease: %+v", observation)
	}
}

func TestRowRunLeaseSerializesConcurrentPlans(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	raw, err := tarp.Open(dir, tarp.Options{MaxRecordBytes: 4 << 10, TargetSegmentBytes: 64 << 10})
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(ctx, raw, dir, hlc.NodeID{1}, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})

	spilled := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	const budget = 10 << 20
	run := func(family byte, pause bool) error {
		attempts := 0
		_, err := db.UpdateRowsWithScratchBudget(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
			attempts++
			key := append(append(ServicePrefix(gen), family), make([]byte, 2048)...)
			for i := range uint32(2200) {
				binary.BigEndian.PutUint32(key[len(key)-4:], i)
				w.Delete(key)
			}
			if pause && attempts == 2 {
				close(spilled)
				<-resume
			}
			return nil
		}, nil, TombstoneWitnesses{}, budget)
		return err
	}
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- run(41, true) }()
	select {
	case <-spilled:
	case err := <-first:
		t.Fatalf("first plan never held a run: %v", err)
	}
	if active := db.StorageObservation(); active.GraphRowRunOpenFiles == 0 || active.GraphRowRunEncodedBytes == 0 {
		t.Fatalf("paused writer has no active lease: %+v", active)
	}
	if db.mu.TryLock() {
		db.mu.Unlock()
		t.Fatal("paused scratch plan lost the exclusive writer gate")
	}
	started := make(chan struct{})
	go func() {
		close(started)
		second <- run(42, false)
	}()
	<-started
	release()
	if err := errors.Join(<-first, <-second); err != nil {
		t.Fatal(err)
	}
	if active := db.StorageObservation(); active.GraphRowRunOpenFiles != 0 || active.GraphRowRunEncodedBytes != 0 ||
		active.GraphRowRunPeakEncodedBytes > budget || db.CommittedRevision() != 2 {
		t.Fatalf("concurrent plans exceeded one writer's allowance or failed publication: %+v", active)
	}
}
