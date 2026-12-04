package graphstore

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestDBOwnershipAndManifest(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "graph")
	if _, err := OpenExisting(ctx, dir, hlc.NodeID{}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	db, err := Open(ctx, dir, hlc.NodeID{})
	if err != nil {
		t.Fatal(err)
	}
	id := db.NodeID()
	if id == (hlc.NodeID{}) {
		t.Fatal("empty node ID")
	}
	if _, err := Open(ctx, dir, id); !errors.Is(err, tarp.ErrLocked) {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	wrong := id
	wrong[0] ^= 1
	if _, err := OpenExisting(ctx, dir, wrong); !errors.Is(err, ErrNodeMismatch) {
		t.Fatal(err)
	}
	db, err = OpenExisting(ctx, dir, hlc.NodeID{})
	if err != nil {
		t.Fatal(err)
	}
	if db.NodeID() != id {
		t.Fatal("node changed on restart")
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name   string
		mutate func(*tarp.DB) error
	}{
		{"missing head", func(db *tarp.DB) error { return db.Delete([]byte(manifestKey)) }},
		{"bad manifest", func(db *tarp.DB) error { return db.Put([]byte(manifestKey), []byte("other")) }},
		{"missing generation", func(db *tarp.DB) error { return db.Delete(generationMarker(1)) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "store")
			db, err := Open(ctx, dir, id)
			if err != nil {
				t.Fatal(err)
			}
			if err = db.Close(); err != nil {
				t.Fatal(err)
			}
			raw, err := tarp.OpenExisting(ctx, dir, tarp.Options{MaxRecordBytes: maxRecordBytes})
			if err != nil {
				t.Fatal(err)
			}
			if err = test.mutate(raw); err != nil {
				t.Fatal(err)
			}
			if err = raw.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err = Open(ctx, dir, id); !errors.Is(err, ErrInvalidManifest) {
				t.Fatalf("Open = %v", err)
			}
		})
	}
}

func TestDBRejectsEarlierGraphFormatBeforeWriting(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	raw, err := tarp.Open(dir, tarp.Options{MaxRecordBytes: maxRecordBytes})
	if err != nil {
		t.Fatal(err)
	}
	m := manifest{node: hlc.NodeID{3}, active: 1, allocated: 1}
	old := m.encode()
	copy(old[:4], "LGS3")
	var batch tarp.WriteBatch
	batch.Put([]byte(manifestKey), old)
	batch.Put(generationMarker(1), nil)
	if err := raw.Apply(&batch); err != nil {
		t.Fatal(err)
	}
	cut, err := raw.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	originalSequence := cut.Sequence()
	if err := errors.Join(cut.Close(), raw.Close()); err != nil {
		t.Fatal(err)
	}
	for _, open := range []func(context.Context, string, hlc.NodeID) (*DB, error){Open, OpenExisting} {
		if _, err := open(ctx, dir, m.node); !errors.Is(err, ErrInvalidManifest) {
			t.Fatalf("opened LGS3 format: %v", err)
		}
	}
	raw, err = tarp.OpenExisting(ctx, dir, tarp.Options{MaxRecordBytes: maxRecordBytes})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	cut, err = raw.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cut.Close() }()
	data, err := cut.Get([]byte(manifestKey))
	if err != nil || !bytes.Equal(old, data) || cut.Sequence() != originalSequence {
		t.Fatalf("changed rejected database: sequence %d, manifest %x, error %v", cut.Sequence(), data, err)
	}
}

func TestDBUpdateSerializesReadModifyWrite(t *testing.T) {
	db, err := Open(t.Context(), filepath.Join(t.TempDir(), "store"), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	outcome := errors.New("declined")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Go(func() {
			err := db.Update(func(id uint64, s *tarp.Snapshot, b *tarp.WriteBatch) error {
				key := append(ServicePrefix(id), 'c')
				prev, err := s.Get(key)
				var n byte
				if err == nil {
					n = prev[0]
				} else if !errors.Is(err, tarp.ErrNotFound) {
					return err
				}
				b.Put(key, []byte{n + 1})
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := db.Update(func(id uint64, s *tarp.Snapshot, b *tarp.WriteBatch) error {
		b.Put(append(ServicePrefix(id), 'c'), []byte{0})
		return outcome
	}); err != outcome {
		t.Fatal(err)
	}
	v, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	result, err := v.Snapshot.Get(append(ServicePrefix(v.Generation), 'c'))
	if err != nil || v.Revision != 8 || len(result) != 1 || result[0] != 8 {
		t.Fatalf("revision %d counter %x error %v", v.Revision, result, err)
	}
}

func TestDBApplyErrorAdmission(t *testing.T) {
	db, err := Open(context.Background(), filepath.Join(t.TempDir(), "store"), hlc.NodeID{4})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	err = db.Update(func(_ uint64, _ *tarp.Snapshot, b *tarp.WriteBatch) error { b.Put(nil, nil); return nil })
	if !errors.Is(err, tarp.ErrEmptyKey) {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	if view.Revision != 0 {
		t.Fatal("failed batch advanced revision")
	}
}

func TestDBWriteOutcomes(t *testing.T) {
	for _, test := range []struct {
		outcome tarp.Outcome
		blocked bool
	}{{tarp.NotApplied, false}, {tarp.Committed, true}, {tarp.Unknown, true}} {
		t.Run(string(test.outcome), func(t *testing.T) {
			db := new(DB)
			failure := &tarp.OpError{Operation: "apply", Phase: "publication", Outcome: test.outcome, Err: errors.New("I/O")}
			if err := db.observeWrite(failure); err != failure {
				t.Fatalf("original outcome lost: %v", err)
			}
			err := db.available()
			if errors.Is(err, tarp.ErrUnhealthy) != test.blocked {
				t.Fatal(err)
			}
			var op *tarp.OpError
			if errors.As(err, &op) {
				t.Fatal("previous operation's outcome attributed to a later write")
			}
		})
	}
}

func TestReadCutDuringWritePreparation(t *testing.T) {
	db, err := Open(t.Context(), filepath.Join(t.TempDir(), "store"), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	err = db.Update(func(id uint64, _ *tarp.Snapshot, b *tarp.WriteBatch) error {
		key := append(ServicePrefix(id), 7)
		b.Put(key, []byte("pending"))
		return db.WithCommittedSnapshot(func(gen uint64, s *tarp.Snapshot) error {
			if gen != id {
				t.Error("unexpected generation")
			}
			_, err := s.Get(key)
			if !errors.Is(err, tarp.ErrNotFound) {
				t.Fatalf("observed pending data: %v", err)
			}
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestStorageObservationReadsSnapshotReservationWhileWriterHeld(t *testing.T) {
	db, err := Open(t.Context(), t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	generation, err := db.BeginSnapshotGenerationContext(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer generation.Abort()

	db.mu.Lock()
	defer db.mu.Unlock()
	reserved := make(chan uint64, 1)
	go func() {
		reserved <- db.StorageObservation().GraphSnapshotGenerationReservations
	}()
	select {
	case got := <-reserved:
		if got != 1 {
			t.Fatalf("managed Snapshot reservations = %d, want 1", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("storage observation waited for the GraphStore writer gate")
	}
}

func TestStorageObservationCountsOpenReadViewsAcrossSelection(t *testing.T) {
	db, err := Open(t.Context(), t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	read := func(open func() (*ReadView, error)) *ReadView {
		t.Helper()
		view, err := open()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = view.Close() })
		return view
	}
	check := func(views, generations, retiredViews, retiredGenerations, queries, retiredQueries uint64) time.Duration {
		t.Helper()
		got := db.StorageObservation()
		if got.GraphReadViews != views || got.GraphPinnedGenerations != generations {
			t.Fatalf("open Graph views and generations = %d, %d, want %d, %d",
				got.GraphReadViews, got.GraphPinnedGenerations, views, generations)
		}
		if got.GraphRetiredReadViews != retiredViews || got.GraphRetiredPinnedGenerations != retiredGenerations {
			t.Fatalf("retired Graph views and generations = %d, %d, want %d, %d",
				got.GraphRetiredReadViews, got.GraphRetiredPinnedGenerations, retiredViews, retiredGenerations)
		}
		if got.GraphQueryReadViews != queries || got.GraphRetiredQueryReadViews != retiredQueries {
			t.Fatalf("open query views and retired query views = %d, %d, want %d, %d",
				got.GraphQueryReadViews, got.GraphRetiredQueryReadViews, queries, retiredQueries)
		}
		if retiredViews == 0 && got.GraphOldestRetiredPinAge != 0 || retiredViews != 0 && got.GraphOldestRetiredPinAge != got.GraphOldestPinnedGenerationAge {
			t.Fatalf("retired Graph pin age = %v, all views age %v", got.GraphOldestRetiredPinAge, got.GraphOldestPinnedGenerationAge)
		}
		return got.GraphOldestPinnedGenerationAge
	}
	if age := check(0, 0, 0, 0, 0, 0); age != 0 {
		t.Fatalf("empty graph read pin age = %v", age)
	}
	oldFirst := read(db.ReadForQuery)
	// Age this generation without sleeping, then verify that overlapping
	// views and selection preserve its original continuous pin.
	db.pinMu.Lock()
	pin := db.pins[oldFirst.Generation]
	if pin.since.IsZero() {
		db.pinMu.Unlock()
		t.Fatal("first view did not start the generation's pin age")
	}
	pin.since = time.Now().Add(-2 * time.Hour)
	db.pins[oldFirst.Generation] = pin
	db.pinMu.Unlock()
	oldSecond := read(db.Read)
	if age := check(2, 1, 0, 0, 1, 0); age < 2*time.Hour {
		t.Fatalf("overlapping view reset oldest pin age: %v", age)
	}
	image, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer image.Abort()
	refusal := errors.New("refused staged generation")
	if err := image.Publish(t.Context(), func(uint64, uint64, *tarp.Snapshot) error { return refusal }); !errors.Is(err, refusal) {
		t.Fatal(err)
	}
	check(2, 1, 0, 0, 1, 0)
	canceled, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := image.Publish(canceled, func(uint64, uint64, *tarp.Snapshot) error {
		cancel()
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	check(2, 1, 0, 0, 1, 0)
	if err := image.Publish(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	current := read(db.ReadForQuery)
	if current.Generation == oldFirst.Generation {
		t.Fatal("generation was not selected")
	}
	if age := check(3, 2, 2, 1, 2, 1); age < 2*time.Hour {
		t.Fatalf("selection reset oldest pin age: %v", age)
	}
	if err := oldFirst.Close(); err != nil {
		t.Fatal(err)
	}
	if age := check(2, 2, 1, 1, 1, 0); age < 2*time.Hour {
		t.Fatalf("closing the oldest view reset its generation's still-live pin: %v", age)
	}
	if err := oldSecond.Close(); err != nil {
		t.Fatal(err)
	}
	if age := check(1, 1, 0, 0, 1, 0); age <= 0 || age >= time.Hour {
		t.Fatalf("new generation did not become oldest: %v", age)
	}
	if err := current.Close(); err != nil {
		t.Fatal(err)
	}
	if age := check(0, 0, 0, 0, 0, 0); age != 0 {
		t.Fatalf("unpin left a stale age: %v", age)
	}
	reopened := read(db.Read)
	if reopened.Generation != current.Generation {
		t.Fatal("read after an unpinned interval did not keep the same physical generation")
	}
	if age := check(1, 1, 0, 0, 0, 0); age <= 0 || age >= time.Hour {
		t.Fatalf("new pin age after an unpinned interval = %v", age)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestStorageObservationKeepsAcknowledgedSelectionOnUncertainCommit(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	key := func(gen uint64) []byte { return append(ServicePrefix(gen), 1) }
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		w.Put(key(gen), []byte("original"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	original, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = original.Close() }()
	staged, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer staged.Abort()
	if err := staged.Apply(func(gen uint64, w Writer) error {
		w.Put(key(gen), []byte("candidate"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Model a selector already visible to Tarp readers before GraphStore
	// learns the outcome. No GraphStore acknowledgment has run.
	if err := func() error {
		db.mu.Lock()
		defer db.mu.Unlock()
		next := db.head
		next.active = staged.ID()
		if err := next.advance(); err != nil {
			return err
		}
		var batch tarp.WriteBatch
		batch.Put([]byte(manifestKey), next.encode())
		return db.raw.Apply(&batch)
	}(); err != nil {
		t.Fatal(err)
	}
	candidate, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = candidate.Close() }()
	if candidate.Generation != staged.ID() || candidate.Revision != original.Revision+1 {
		t.Fatal("reader did not pin the visible candidate")
	}
	check := func() {
		t.Helper()
		got := db.StorageObservation()
		if got.GraphReadViews != 2 || got.GraphPinnedGenerations != 2 || got.GraphRetiredReadViews != 0 ||
			got.GraphRetiredPinnedGenerations != 0 || got.GraphOldestRetiredPinAge != 0 || db.CommittedRevision() != original.Revision {
			t.Fatalf("observation moved before acknowledgment: %+v, revision %d", got, db.CommittedRevision())
		}
	}
	check()
	uncertain := &tarp.OpError{Operation: "apply", Phase: "publication", Outcome: tarp.Unknown, Err: tarp.ErrCommitUncertain}
	if err := db.observeWrite(uncertain); err != uncertain {
		t.Fatal("original commit outcome lost", err)
	}
	check()
	if view, err := db.Read(); !errors.Is(err, tarp.ErrUnhealthy) {
		if view != nil {
			_ = view.Close()
		}
		t.Fatal("uncertain selector allowed a new pin", err)
	}
	if value, err := original.Snapshot.Get(key(original.Generation)); err != nil || string(value) != "original" {
		t.Fatalf("uncertain selector altered the original pin: %q, %v", value, err)
	}
}
