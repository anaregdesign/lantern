package graphstore

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestLayoutScheduleUsesMaterialChangeAndQuiet(t *testing.T) {
	now := time.Unix(100, 0)
	base := layoutSample{generation: 2, revision: 9, records: 100, liveBytes: 150, graphInput: 24}
	for _, tc := range []struct {
		name string
		cut  layoutSample
		want bool
	}{
		{"reopened existing store", base, false},
		{"small replacement", layoutSample{3, 10, 101, 60, 24}, false},
		{"aborted staging without a commit", layoutSample{2, 9, 180, 150, 24}, false},
		{"metadata-only commits", layoutSample{2, 30, 500, 250, 24}, false},
		{"small graph delta", layoutSample{2, 10, 105, 150, 30}, false},
		{"bootstrap graph input", layoutSample{2, 10, 106, 150, 40}, true},
		{"published generation", layoutSample{4, 10, 101, 110, 24}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newLayoutSchedule(base, now, 2*time.Minute, 100)
			if s.due(now.Add(time.Minute), tc.cut) || s.due(now.Add(2*time.Minute), tc.cut) {
				t.Fatal("maintenance was admitted during the quiet window")
			}
			if got := s.due(now.Add(3*time.Minute), tc.cut); got != tc.want {
				t.Fatalf("idle admission %t, want %t", got, tc.want)
			}
			s.retryAfter = now.Add(6 * time.Minute)
			if s.due(now.Add(4*time.Minute), tc.cut) {
				t.Fatal("retry ignored backoff")
			}
		})
	}
}

func TestLayoutScheduleAmortizesFollowupWork(t *testing.T) {
	now := time.Unix(100, 0)
	const manifestSegment = 128 << 20
	initial := layoutSample{generation: 1, records: 100, liveBytes: 2 * manifestSegment}
	s := newLayoutSchedule(initial, now, 2*time.Minute, manifestSegment)
	cut := initial
	cut.graphInput, cut.records = 16<<20, 110
	if s.due(now, cut) || !s.due(now.Add(2*time.Minute), cut) {
		t.Fatal("incorrect bootstrap boundary")
	}
	finished := now.Add(3 * time.Minute)
	s.completed(cut, finished, time.Second, tarp.CompactResult{UnlinkedBytes: 64 << 20})
	cut.graphInput += 4 << 20
	cut.records++
	if s.due(finished, cut) || !s.due(finished.Add(time.Minute), cut) {
		t.Fatal("a cheap follow-up delta should use a shorter quiet window and smaller batch")
	}
	finished = finished.Add(2 * time.Minute)
	s.completed(cut, finished, 5*time.Second, tarp.CompactResult{UnlinkedBytes: 3 * manifestSegment, PinnedRetiredDataBytes: manifestSegment})
	if s.nextInput != 32<<20 {
		t.Fatalf("missing amortization for spread changes: next batch %d", s.nextInput)
	}
	cut.graphInput += 4 << 20
	cut.records++
	if s.due(finished, cut) || s.due(finished.Add(4*time.Minute), cut) {
		t.Fatal("small delta triggered another expensive pass")
	}
	if !s.due(finished.Add(time.Hour), cut) {
		t.Fatal("quiet graph delta was never compacted")
	}
	s.completed(cut, finished.Add(time.Hour), time.Second, tarp.CompactResult{})
	cut.revision++
	cut.records++
	if s.due(finished.Add(2*time.Hour), cut) || s.due(finished.Add(4*time.Hour), cut) {
		t.Fatal("clock- or relay-only changes scheduled a pass")
	}
}

func TestLayoutScheduleBoundsBootstrapAndChargesInitialSort(t *testing.T) {
	now := time.Unix(100, 0)
	initial := layoutSample{generation: 1, liveBytes: 196 << 20, graphInput: math.MaxUint64 - (1 << 20)}
	s := newLayoutSchedule(initial, now, 2*time.Minute, 128<<20)
	cut := initial
	cut.records++
	cut.graphInput++ // A trivial mutation after a long process idle.
	if s.due(now.Add(24*time.Hour), cut) || s.due(now.Add(26*time.Hour), cut) {
		t.Fatal("a single tiny mutation bootstrapped an unknown large layout")
	}
	cut.records++
	cut.graphInput += 1 << 20 // Cross the process-lifetime counter boundary.
	if s.due(now.Add(27*time.Hour), cut) || !s.due(now.Add(28*time.Hour), cut) {
		t.Fatal("aged 1 MiB bootstrap graph input was lost at counter rollover")
	}
	finished := now.Add(29 * time.Hour)
	s.completed(cut, finished, time.Second, tarp.CompactResult{UnlinkedBytes: 231 << 20})
	if s.nextInput < 14<<20 {
		t.Fatalf("initial full sort did not raise the next batch size: %d", s.nextInput)
	}
	cut.graphInput += 4 << 20
	cut.records++
	if s.due(finished.Add(24*time.Hour), cut) || s.due(finished.Add(24*time.Hour+time.Minute), cut) {
		t.Fatal("activity after a long idle inherited the age of the previous sort")
	}
	if !s.due(finished.Add(25*time.Hour), cut) {
		t.Fatal("genuinely aged graph work did not get a follow-up pass")
	}
	s.completed(cut, finished, time.Duration(math.MaxInt64), tarp.CompactResult{
		UnlinkedBytes: math.MaxInt64, PinnedRetiredDataBytes: math.MaxInt64,
	})
	if s.nextInput != (uint64(math.MaxUint64)-1)/16 || s.retryAfter != finished.Add(time.Duration(math.MaxInt64)) {
		t.Fatal("large observed duration or lengths overflowed the maintenance budget")
	}
}

func TestLayoutDebtCountsCommittedGraphRows(t *testing.T) {
	db, err := Open(t.Context(), t.TempDir(), hlc.NodeID{7})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	put := func(domain byte, abort bool) error {
		return db.UpdateRows(t.Context(), func(gen uint64, _ *tarp.Snapshot, w Writer) error {
			key := append(ServicePrefix(gen), 'v')
			key[0] = domain
			w.Put(key, []byte("value"))
			if abort {
				return context.Canceled
			}
			return nil
		})
	}
	if err := put('S', false); err != nil {
		t.Fatal(err)
	}
	if err := put('G', true); !errors.Is(err, context.Canceled) || db.layoutSample().graphInput != 0 {
		t.Fatalf("metadata or aborted graph mutation accrued work: %v", err)
	}
	if err := put('G', false); err != nil || db.layoutSample().graphInput != 10+5+48 {
		t.Fatalf("graph input %d: %v", db.layoutSample().graphInput, err)
	}
}

func TestOrderedMaintenanceDefersForViewsAndReclaimsReplacedGeneration(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := Open(ctx, dir, hlc.NodeID{7})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Unix(100, 0)
	s := newLayoutSchedule(db.layoutSample(), now, time.Minute, 1)
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	g, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CompactByKey(ctx); !errors.Is(err, tarp.ErrBusy) {
		t.Fatalf("admitted while staging: %v", err)
	}
	if err := g.Apply(func(gen uint64, w Writer) error {
		for _, key := range []byte{'z', 'a', 'm'} {
			w.Put(append(ServicePrefix(gen), key), []byte{key})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := g.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	committed := db.layoutSample()
	db.maintainKeyOrder(ctx, now, &s)
	db.maintainKeyOrder(ctx, now.Add(time.Minute), &s)
	if s.base.generation == g.ID() {
		t.Fatal("ordered while replaced generation was pinned")
	}
	if _, err := db.CompactByKey(ctx); !errors.Is(err, tarp.ErrBusy) {
		t.Fatalf("pinned generation: %v", err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	db.maintainKeyOrder(ctx, now.Add(2*time.Minute), &s)
	if s.base.generation == g.ID() {
		t.Fatal("ordered before the replaced generation was reclaimed")
	}
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	db.maintainKeyOrder(ctx, now.Add(3*time.Minute), &s)
	db.maintainKeyOrder(ctx, now.Add(4*time.Minute), &s)
	if s.base.generation != g.ID() || s.base.revision != committed.revision {
		t.Fatal("idle ordered pass did not cover the published generation")
	}
	if s.due(now.Add(5*time.Minute), db.layoutSample()) {
		t.Fatal("unchanged store scheduled another ordered checkpoint")
	}
	// Inspect the digest around an explicit pass on this small database.
	digest := func(db *DB) [32]byte {
		t.Helper()
		v, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		defer v.Close()
		hash, err := StateDigest(ctx, v.Generation, v.Snapshot)
		if err != nil || v.Generation != committed.generation || v.Revision != committed.revision {
			t.Fatalf("invalid compacted view: %v, %v", v, err)
		}
		return hash
	}
	before := digest(db)
	if _, err := db.CompactByKey(ctx); err != nil {
		t.Fatal(err)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := db.CompactByKey(stopped); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled compaction: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenExisting(ctx, dir, hlc.NodeID{7})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got := digest(reopened); got != before {
		t.Fatal("ordered checkpoint changed the graph or service rows on reopen")
	}
}

func TestOrdinaryWriteRetainsDataUntilNativeReadFinishes(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db, err := Open(ctx, dir, hlc.NodeID{7})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(rows.PutVertex(w, gen, "a", Vertex[string]{Value: "old-a"}),
			rows.PutVertex(w, gen, "b", Vertex[string]{Value: "old-b"}))
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	}()
	prefix, err := rowcodec.FamilyPrefix(old.Generation, rowcodec.VertexFamily)
	if err != nil {
		t.Fatal(err)
	}
	next, stop := iter.Pull2(old.Snapshot.ScanPrefix(ctx, prefix))
	defer stop()
	checkNext := func(key, value string) {
		t.Helper()
		entry, err, ok := next()
		wantKey, keyErr := rows.vertexKey(old.Generation, rowcodec.VertexFamily, key)
		wantValue, valueErr := rows.encodeVertex(key, Vertex[string]{Value: value})
		if !ok || errors.Join(err, keyErr, valueErr) != nil || !bytes.Equal(entry.Key, wantKey) || !bytes.Equal(entry.Value, wantValue) {
			t.Fatalf("native scan of %q = %+v/%t/%v", key, entry, ok, errors.Join(err, keyErr, valueErr))
		}
	}
	checkNext("a", "old-a")
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(rows.PutVertex(w, gen, "a", Vertex[string]{Value: "new-a"}),
			rows.DeleteVertex(w, gen, "b"), rows.PutVertex(w, gen, "c", Vertex[string]{Value: "new-c"}))
	}); err != nil {
		t.Fatal(err)
	}
	before := db.StorageObservation()
	if before.GraphReadViews != 1 || before.GraphPinnedGenerations != 1 || before.GraphRetiredReadViews != 0 ||
		before.PinnedRetiredDataBytes != 0 || before.Engine.SelectedSegments != 1 || before.Engine.ObsoletePutBytes == 0 || before.Engine.TombstoneBytes == 0 {
		t.Fatalf("ordinary overwrite did not leave the expected old cut: %+v", before)
	}
	var oldData string
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasPrefix(file.Name(), "DATA-") {
			if oldData != "" {
				t.Fatal("fixture has more than one DATA segment before compaction")
			}
			oldData = filepath.Join(dir, file.Name())
		}
	}
	info, err := os.Stat(oldData)
	if err != nil {
		t.Fatal(err)
	}
	if uint64(info.Size()) != before.Engine.SelectedDataBytes {
		t.Fatalf("selected DATA length = %d, file = %d", before.Engine.SelectedDataBytes, info.Size())
	}
	if _, err := db.CompactByKey(ctx); !errors.Is(err, tarp.ErrBusy) {
		t.Fatalf("public key-order compaction admitted an open GraphStore view: %v", err)
	}
	// Use the raw checkpoint to test retirement independently of the GraphStore
	// key-order gate. The selected application revision must remain unchanged.
	result, err := db.raw.Compact(ctx)
	if err != nil || result.PinnedRetiredDataBytes < info.Size() {
		t.Fatalf("raw checkpoint lost the captured DATA: %+v/%v", result, err)
	}
	compacted := db.StorageObservation()
	if compacted.Engine.LiveKeys != before.Engine.LiveKeys || compacted.Engine.LiveRecordBytes != before.Engine.LiveRecordBytes ||
		compacted.Engine.ObsoletePutBytes != 0 || compacted.Engine.TombstoneBytes != 0 || compacted.Engine.SelectedDataBytes >= before.Engine.SelectedDataBytes {
		t.Fatalf("selected DATA after raw checkpoint = %+v, before %+v", compacted.Engine, before.Engine)
	}
	if v, ok, err := rows.GetVertex(old.Snapshot, old.Generation, "a"); err != nil || !ok || v.Value != "old-a" {
		t.Fatalf("old GraphStore view after checkpoint = %+v/%t/%v", v, ok, err)
	}
	checkNext("b", "old-b")
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Snapshot.Get(prefix); !errors.Is(err, tarp.ErrClosed) {
		t.Fatalf("closed snapshot accepted a new read: %v", err)
	}
	if got := db.StorageObservation(); got.GraphReadViews != 0 || got.GraphPinnedGenerations != 0 ||
		got.GraphRetiredReadViews != 0 || got.GraphRetiredPinnedGenerations != 0 {
		t.Fatalf("closed GraphStore view retained wrapper pins: %+v", got)
	}
	if result, err := db.raw.Compact(ctx); err != nil || result.PinnedRetiredDataBytes < info.Size() {
		t.Fatalf("in-flight iterator no longer protects DATA: %+v/%v", result, err)
	}
	if _, err := os.Stat(oldData); err != nil {
		t.Fatalf("old DATA disappeared while the iterator was paused: %v", err)
	}
	// Manual Compact gives a synchronous result. The production gauge samples
	// the cleaner's own completed sweep, which is notified by Compact and by
	// release of the last older native reader. Wait for each observation.
	waitPinned := func(want bool) {
		t.Helper()
		deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		poll := time.NewTicker(5 * time.Millisecond)
		defer poll.Stop()
		for {
			got := db.StorageObservation().PinnedRetiredDataBytes
			if want && got >= uint64(info.Size()) || !want && got == 0 {
				return
			}
			select {
			case <-deadline.Done():
				t.Fatalf("retirement sweep did not observe pinned=%t: got %d, cleaner %+v", want, got, db.raw.AutoCompactionStatus())
			case <-poll.C:
			}
		}
	}
	waitPinned(true)
	if _, err, ok := next(); !ok || !errors.Is(err, tarp.ErrClosed) {
		t.Fatalf("paused scan did not unwind after Close: %t/%v", ok, err)
	}
	stop()
	if result, err := db.raw.Compact(ctx); err != nil || result.PinnedRetiredDataBytes != 0 {
		t.Fatalf("released retired DATA remains pinned: %+v/%v", result, err)
	}
	if _, err := os.Stat(oldData); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired DATA was not unlinked: %v", err)
	}
	waitPinned(false)
	if err := db.WithReadView(func(view *ReadView) error {
		if view.Generation != old.Generation || view.Lineage() != old.Lineage() || view.Revision != old.Revision+1 {
			t.Fatal("native DATA retirement changed the selected graph cut")
		}
		for _, item := range []struct{ key, value string }{{"a", "new-a"}, {"b", ""}, {"c", "new-c"}} {
			if v, ok, err := rows.GetVertex(view.Snapshot, view.Generation, item.key); err != nil || ok != (item.value != "") || v.Value != item.value {
				t.Fatalf("selected Vertex %q after retirement = %+v/%t/%v", item.key, v, ok, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestKeyOrderRejectsMissingActiveMarker(t *testing.T) {
	db, err := Open(t.Context(), t.TempDir(), hlc.NodeID{7})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.raw.Delete(generationMarker(db.head.active)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CompactByKey(t.Context()); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("compaction accepted an invalid graph manifest: %v", err)
	}
}

func TestServingMaintenanceInterruptsAnOrderedPass(t *testing.T) {
	for _, operation := range []string{"backup", "generation", "close"} {
		t.Run(operation, func(t *testing.T) {
			db, err := Open(t.Context(), t.TempDir(), hlc.NodeID{7})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			task := &layoutTask{cancel: cancel, done: make(chan struct{})}
			db.ordering = task
			closed := make(chan error, 1)
			switch operation {
			case "backup":
				_, err = db.Backup(t.Context(), filepath.Join(t.TempDir(), "image"), nil, func(uint64, uint64, *tarp.Snapshot) error { return nil })
			case "generation":
				var g *Generation
				g, err = db.BeginGeneration()
				if err == nil {
					g.Abort()
				}
			case "close":
				go func() { closed <- db.Close() }()
			}
			if err != nil {
				t.Error(err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
				t.Error("maintenance did not yield to " + operation)
			}
			db.mu.Lock()
			db.ordering = nil
			close(task.done)
			db.mu.Unlock()
			cancel()
			if operation == "close" {
				if err = <-closed; err != nil {
					t.Fatal(err)
				}
			} else if err = db.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
