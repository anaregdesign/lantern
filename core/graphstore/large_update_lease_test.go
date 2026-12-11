package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowrun"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/scratch"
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
	options := tarp.Options{MaxRecordBytes: 256 << 10, TargetSegmentBytes: 1 << 20}
	raw, err := tarp.Open(dir, options)
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(ctx, raw, dir, hlc.NodeID{1}, options, true)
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
	options := tarp.Options{MaxRecordBytes: 256, TargetSegmentBytes: 400}
	raw, err := tarp.Open(dir, options)
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(ctx, raw, dir, hlc.NodeID{1}, options, true)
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
	options := tarp.Options{MaxRecordBytes: 4 << 10, TargetSegmentBytes: 64 << 10}
	raw, err := tarp.Open(dir, options)
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(ctx, raw, dir, hlc.NodeID{1}, options, true)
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

func TestRowRunVolumeLeaseRefusesBeforeGraphPublication(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	options := tarp.Options{MaxRecordBytes: 256 << 10, TargetSegmentBytes: 1 << 20}
	raw, err := tarp.Open(dir, options)
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(ctx, raw, dir, hlc.NodeID{1}, options, true)
	if err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	owner := scratch.NewVolumeBudget(20 << 20)
	if err := db.SetVolumeBudget(owner); err != nil {
		t.Fatal(err)
	}
	other, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	snapshotLease, err := owner.Reserve(ctx, other, 14<<20, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(snapshotLease.Release)

	value := bytes.Repeat([]byte("v"), 128<<10)
	prepare := func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		for i := range byte(36) {
			w.Put(append(ServicePrefix(gen), 100, i), value)
		}
		return nil
	}
	if _, err := db.UpdateRowsWithScratchBudget(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		w.Put(append(ServicePrefix(gen), 99), []byte("ordinary"))
		return nil
	}, nil, TombstoneWitnesses{}, 10<<20); err != nil {
		t.Fatalf("an ordinary batch required sort space: %v", err)
	}
	before := db.CommittedRevision()
	_, err = db.UpdateRowsWithScratchBudget(ctx, prepare, nil, TombstoneWitnesses{}, 10<<20)
	var outcome *tarp.OpError
	if !errors.Is(err, scratch.ErrVolumeBudget) || !errors.Is(err, ErrRowRunScratchBudget) ||
		!errors.As(err, &outcome) || outcome.Outcome != tarp.NotApplied || db.CommittedRevision() != before {
		t.Fatalf("same-volume refusal = %v at revision %d, want %d", err, db.CommittedRevision(), before)
	}
	if got := db.StorageObservation(); got.GraphRowRunOpenFiles != 0 || got.GraphRowRunPeakEncodedBytes != 0 {
		t.Fatalf("volume refusal retained scratch or wrote payload: %+v", got)
	}
	snapshotLease.Release()

	// The sort and one copy fit, but the input and candidate DATA must
	// be admitted together before calling the native writer.
	dataLease, err := owner.Reserve(ctx, other, 3<<20, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dataLease.Release)
	allocated, commits := db.head.allocated, raw.Stats().WriteCommits
	_, err = db.UpdateRowsWithScratchBudget(ctx, prepare, nil, TombstoneWitnesses{}, 10<<20)
	var workspaceFailure *tarp.OpError
	if !errors.Is(err, scratch.ErrVolumeBudget) || !errors.As(err, &outcome) || outcome.Outcome != tarp.NotApplied ||
		!errors.As(outcome.Err, &workspaceFailure) || workspaceFailure.Phase != "workspace" || raw.Stats().WriteCommits != commits ||
		db.CommittedRevision() != before || db.head.allocated != allocated || db.available() != nil {
		t.Fatalf("candidate DATA refusal = %v at revision %d, generation allocation %d", err, db.CommittedRevision(), db.head.allocated)
	}
	if got := db.StorageObservation(); got.GraphRowRunOpenFiles != 0 || got.GraphRowRunPeakEncodedBytes == 0 {
		t.Fatalf("workspace refusal did not overlap the sort runs or leaked a run: %+v", got)
	}
	dataLease.Release()

	if _, err := db.UpdateRowsWithScratchBudget(ctx, prepare, nil, TombstoneWitnesses{}, 10<<20); err != nil || db.CommittedRevision() != before+1 {
		t.Fatalf("retry after releasing the Snapshot reservation = %v at revision %d", err, db.CommittedRevision())
	}
	reacquired, err := owner.Reserve(ctx, other, 14<<20, 1)
	if err != nil {
		t.Fatalf("committed mutation did not release sort capacity: %v", err)
	}
	reacquired.Release()
}

func TestStagedWorkspaceReleasedAfterCancellingInput(t *testing.T) {
	db, err := Open(t.Context(), t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	owner := scratch.NewVolumeBudget(1 << 20)
	if err := db.SetVolumeBudget(owner); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	prefix := ServicePrefix(db.head.active)
	first, second := append(bytes.Clone(prefix), 100), append(bytes.Clone(prefix), 101)
	passes := 0
	stream := func(yield func(tarp.StagedMutation, error) bool) {
		passes++
		if !yield(tarp.StagedMutation{Key: first, Value: []byte("first")}, nil) {
			return
		}
		if passes == 2 {
			if owner.Observe().AccountedBytes == 0 {
				t.Error("engine began staging without the workspace charge")
			}
			cancel()
		}
		yield(tarp.StagedMutation{Key: second, Value: []byte("second")}, nil)
	}

	prior := db.raw.Stats().WriteCommits
	db.mu.Lock()
	err = db.applyStaged(ctx, stream)
	db.mu.Unlock()
	var outcome *tarp.OpError
	if !errors.Is(err, context.Canceled) || !errors.As(err, &outcome) || outcome.Outcome != tarp.NotApplied ||
		db.raw.Stats().WriteCommits != prior || db.available() != nil || owner.Observe().AccountedBytes != 0 {
		t.Fatalf("cancelled staged input changed the cut or retained workspace: %v, %+v", err, owner.Observe())
	}
	if _, err := db.raw.Get(first); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("cancelled staged input selected a partial row: %v", err)
	}
}

func TestStagedDataVolumeCustodyRequiresSameAuthenticatedReopen(t *testing.T) {
	t.Run("create-or-open existing graph", func(t *testing.T) {
		testStagedDataVolumeCustodyReopen(t, Open)
	})
	t.Run("require existing graph", func(t *testing.T) {
		testStagedDataVolumeCustodyReopen(t, OpenExisting)
	})
}

func testStagedDataVolumeCustodyReopen(t *testing.T, open func(context.Context, string, hlc.NodeID) (*DB, error)) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "graph")
	node := hlc.NodeID{17}
	owner := scratch.NewVolumeBudget(1 << 20)
	db, err := Open(ctx, path, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.SetVolumeBudget(owner); err != nil {
		t.Fatal(err)
	}
	finish, err := db.reserveStaged(ctx, 4096, 1)
	if err != nil {
		t.Fatal(err)
	}
	finish(errors.Join(&tarp.OpError{Operation: "apply staged", Phase: "prepare", Outcome: tarp.NotApplied, Err: tarp.ErrNoSpace},
		errors.New("candidate cleanup failed")))
	reserved := owner.Observe().AccountedBytes
	if reserved == 0 || !errors.Is(db.available(), tarp.ErrUnhealthy) {
		t.Fatalf("DATA recovery omitted custody or writer fence: %d, %v", reserved, db.available())
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	assertHeld := func() {
		t.Helper()
		if got := owner.Observe().AccountedBytes; got != reserved {
			t.Fatalf("accounted bytes = %d, want retained %d", got, reserved)
		}
	}
	assertHeld()
	files, err := filepath.Glob(filepath.Join(path, "DATA-*"))
	if err != nil || len(files) == 0 {
		t.Fatalf("locate DATA identity: %v, %v", files, err)
	}
	base := filepath.Base(files[0])
	prefix := base[:strings.LastIndexByte(base, '-')]
	writeCandidate := func() string {
		t.Helper()
		candidatePath := filepath.Join(path, prefix+"-1000000000000000")
		if err := os.WriteFile(candidatePath, []byte("unselected candidate"), 0600); err != nil {
			t.Fatal(err)
		}
		return candidatePath
	}
	writeCandidate()
	if _, err := OpenExisting(ctx, path, hlc.NodeID{18}); !errors.Is(err, ErrNodeMismatch) {
		t.Fatalf("foreign node reopened graph: %v", err)
	}
	assertHeld()
	differentPath := filepath.Join(t.TempDir(), "graph")
	other, err := Open(ctx, differentPath, node)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	other, err = OpenExisting(ctx, differentPath, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	if err := other.SetVolumeBudget(owner); err != nil {
		t.Fatal(err)
	}
	assertHeld()
	candidate := writeCandidate()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(path, alias); err != nil {
		t.Fatal(err)
	}
	reopened, err := open(ctx, alias, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if _, err := os.Stat(candidate); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("validated reopen retained candidate: %v", err)
	}
	assertHeld()
	if err := reopened.SetVolumeBudget(owner); err != nil {
		t.Fatal(err)
	}
	if got := owner.Observe().AccountedBytes; got != 0 {
		t.Fatalf("authenticated recovery failed to return %d bytes", got)
	}
}

func TestFreshGraphCannotReleaseStagedDataRecoveryCustody(t *testing.T) {
	ctx := t.Context()
	path := t.TempDir()
	node := hlc.NodeID{29}
	owner := scratch.NewVolumeBudget(1 << 20)
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	connection, err := file.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	finish, err := owner.ReserveRecoverableDirectory(ctx, connection, path, node, 4096, 1)
	if err != nil {
		t.Fatal(err)
	}
	finish(false)
	reserved := owner.Observe().AccountedBytes
	fresh, err := Open(ctx, path, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	if err := fresh.SetVolumeBudget(owner); err == nil {
		t.Fatal("fresh graph accepted a pending recovery lease as recovered")
	}
	if got := owner.Observe().AccountedBytes; reserved == 0 || got != reserved {
		t.Fatalf("fresh Open changed the retained charge from %d to %d", reserved, got)
	}
	if err := fresh.Close(); err != nil {
		t.Fatal(err)
	}
	recovered, err := OpenExisting(ctx, path, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = recovered.Close() })
	if err := recovered.SetVolumeBudget(owner); err != nil {
		t.Fatal(err)
	}
	if got := owner.Observe().AccountedBytes; got != 0 {
		t.Fatalf("recovery retained %d bytes", got)
	}
}
