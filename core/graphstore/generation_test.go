package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/anaregdesign/lantern/core/hlc"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

func TestGenerationChunkByteLimit(t *testing.T) {
	key := append(ServicePrefix(1), 1)
	writer := generationWriter{id: 1, bytes: maxGenerationChunkBytes - uint64(48+len(key))}
	writer.Delete(key)
	if writer.err != nil || writer.bytes != maxGenerationChunkBytes || writer.batch.Len() != 1 {
		t.Fatalf("last record in chunk: bytes=%d entries=%d err=%v", writer.bytes, writer.batch.Len(), writer.err)
	}
	writer.Delete(key)
	if !errors.Is(writer.err, tarp.ErrTooLarge) || writer.batch.Len() != 1 {
		t.Fatalf("overfull chunk: entries=%d err=%v", writer.batch.Len(), writer.err)
	}
}

func TestGenerationPublishAndReclaim(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "store")
	db, err := Open(ctx, dir, hlc.NodeID{42})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { db.Close() }()
	key := func(id uint64) []byte { return append(ServicePrefix(id), 1) }
	if err = db.Update(func(id uint64, _ *tarp.Snapshot, b *tarp.WriteBatch) error { b.Put(key(id), []byte("old")); return nil }); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	g, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginGeneration(); !errors.Is(err, ErrGenerationBusy) {
		t.Fatal(err)
	}
	if err = g.Apply(func(id uint64, w Writer) error {
		w.Put(key(id), []byte("new"))
		w.Delete(key(old.Generation))
		return nil
	}); err == nil {
		t.Fatal("accepted foreign key")
	}
	if err = g.Apply(func(id uint64, w Writer) error { w.Put(key(id), []byte("new")); return nil }); err != nil {
		t.Fatal(err)
	}
	reject := errors.New("footer invalid")
	if err = g.Publish(ctx, func(uint64, uint64, *tarp.Snapshot) error { return reject }); err != reject {
		t.Fatal(err)
	}
	if err = g.Publish(ctx, func(active, staged uint64, s *tarp.Snapshot) error {
		if active != old.Generation || staged != g.ID() {
			t.Fatal("incorrect verification cut")
		}
		for id, want := range map[uint64]string{active: "old", staged: "new"} {
			b, err := s.Get(key(id))
			if err != nil || string(b) != want {
				t.Fatalf("verify id %d=%q, %v", id, b, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = g.Apply(func(uint64, Writer) error { return nil }); !errors.Is(err, ErrGenerationClosed) {
		t.Fatal(err)
	}
	if err = db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := db.raw.Get(key(old.Generation)); err != nil || string(got) != "old" {
		t.Fatalf("reclaimed pinned generation: %q %v", got, err)
	}
	if err = old.Close(); err != nil {
		t.Fatal(err)
	}
	if err = db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = db.raw.Get(key(old.Generation)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = OpenExisting(ctx, dir, hlc.NodeID{42})
	if err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	got, err := view.Snapshot.Get(key(view.Generation))
	if err != nil || string(got) != "new" || view.Revision != 2 || view.Generation != g.ID() {
		t.Fatalf("reopened %+v %q %v", view, got, err)
	}
}

func TestGenerationReclaimPagesKeepSelectedAndPinnedRows(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	serviceRow := func(id uint64) []byte { return append(ServicePrefix(id), 1) }
	if err := db.Update(func(id uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error {
		w.Put(serviceRow(id), []byte("old"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	stage := func(value string) *Generation {
		t.Helper()
		g, err := db.BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		if value != "" {
			if err := g.Apply(func(id uint64, w Writer) error {
				w.Put(serviceRow(id), []byte(value))
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		return g
	}
	active := stage("active")
	if err := active.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	abandoned := make([]uint64, 0, reclaimMarkerPageSize+1)
	for i := 0; i < cap(abandoned); i++ {
		value := ""
		if i == 0 || i == cap(abandoned)-1 {
			value = "abandoned"
		}
		g := stage(value)
		abandoned = append(abandoned, g.ID())
		g.Abort()
	}
	upper, err := db.reclaimMarkerEnd(ctx)
	if err != nil {
		t.Fatal(err)
	}
	late := stage("later pass")
	late.Abort()
	staging := stage("still staged")
	defer staging.Abort()

	checkRow := func(id uint64, want string) {
		t.Helper()
		got, err := db.raw.Get(serviceRow(id))
		if want == "" {
			if !errors.Is(err, tarp.ErrNotFound) {
				t.Fatalf("generation %d still owns row %q/%v", id, got, err)
			}
		} else if err != nil || string(got) != want {
			t.Fatalf("generation %d row = %q/%v, want %q", id, got, err, want)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := db.Reclaim(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled reclaim = %v", err)
	}
	checkRow(abandoned[0], "abandoned")
	if err := db.reclaimMarkedGenerations(ctx, upper); err != nil {
		t.Fatal(err)
	}
	for _, id := range abandoned {
		if _, err := db.raw.Get(generationMarker(id)); !errors.Is(err, tarp.ErrNotFound) {
			t.Fatalf("abandoned marker %d was skipped: %v", id, err)
		}
		checkRow(id, "")
	}
	checkRow(late.ID(), "later pass")
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	checkRow(late.ID(), "")
	checkRow(old.Generation, "old")
	checkRow(active.ID(), "active")
	checkRow(staging.ID(), "still staged")
	if got, err := old.Snapshot.Get(serviceRow(old.Generation)); err != nil || string(got) != "old" {
		t.Fatalf("original old pin row = %q/%v", got, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	checkRow(old.Generation, "")
}

func TestGenerationReclaimKeepsMarkerAtChunkBoundary(t *testing.T) {
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	db, err := Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	const tail = 512
	key := func(gen uint64, index uint32) []byte {
		return binary.BigEndian.AppendUint32(append(ServicePrefix(gen), 1), index)
	}
	if err := target.Apply(func(gen uint64, writer Writer) error {
		for i := uint32(1); i <= tail; i++ {
			writer.Put(key(gen, i), []byte("hidden"))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	target.Abort()
	db.mu.Lock()
	done, err := db.reclaimChunk(ctx, target.ID())
	db.mu.Unlock()
	if err != nil || done {
		t.Fatalf("first reclaim chunk = %t, %v", done, err)
	}
	if _, err := db.raw.Get(key(target.ID(), 256)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatal("first chunk left its last row", err)
	}
	if value, err := db.raw.Get(key(target.ID(), 257)); err != nil || string(value) != "hidden" {
		t.Fatalf("look-ahead row was deleted: %q, %v", value, err)
	}
	if _, err := db.raw.Get(generationMarker(target.ID())); err != nil {
		t.Fatal("partial cleanup lost its marker", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	db = reopened
	db.mu.Lock()
	done, err = db.reclaimChunk(ctx, target.ID())
	db.mu.Unlock()
	if err != nil || !done {
		t.Fatalf("exactly full final chunk = %t, %v", done, err)
	}
	if _, err := db.raw.Get(key(target.ID(), tail)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatal("reopened cleanup did not delete its final row", err)
	}
	if _, err := db.raw.Get(generationMarker(target.ID())); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatal("reopened cleanup left the completed marker", err)
	}
}

func TestGenerationReclaimAdmitsWideKeyBeforeReconstruction(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	oldKey := append(ServicePrefix(1), 1)
	if err := db.UpdateServiceRows(ctx, func(_ uint64, _ *tarp.Snapshot, w Writer) error {
		w.Put(oldKey, []byte("old"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })

	abandoned, err := db.BeginSnapshotGenerationContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id := abandoned.ID()
	wide := make([]byte, (1<<20)+1)
	copy(wide, append(ServicePrefix(id), 1))
	last := append(ServicePrefix(id), 2)
	rows, err := NewRows(tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := abandoned.Apply(func(gen uint64, w Writer) error {
		w.Put(wide, []byte("wide"))
		w.Put(last, []byte("last"))
		return rows.PutVertex(w, gen, "narrow", Vertex[string]{Value: "hidden"})
	}); err != nil {
		t.Fatal(err)
	}
	abandoned.Abort()
	selected, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	if err := selected.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}

	snapshot, err := db.raw.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var batch tarp.WriteBatch
	var offered, accepted int
	probe := func(ctx context.Context, lower, upper []byte, admit func(int) error) iter.Seq2[[]byte, error] {
		return func(yield func([]byte, error) bool) {
			for key, err := range tarpstorage.GraphRecords.Keys(ctx, snapshot, lower, upper, func(width int) error {
				if width == len(wide) {
					offered++
				}
				return admit(width)
			}) {
				if len(key) == len(wide) {
					accepted++
				}
				if !yield(key, err) {
					return
				}
			}
		}
	}
	complete, err := collectGenerationReclaimChunk(ctx, id, &batch, probe)
	if err := errors.Join(err, snapshot.Close()); err != nil {
		t.Fatal(err)
	}
	if complete || batch.Len() != 2 || offered != 1 || accepted != 0 {
		t.Fatalf("first page complete=%t deletes=%d wide offered=%d accepted=%d", complete, batch.Len(), offered, accepted)
	}

	checkRow := func(label string, key []byte, want string) {
		t.Helper()
		got, err := db.raw.Get(key)
		if want == "" && !errors.Is(err, tarp.ErrNotFound) || want != "" && (err != nil || string(got) != want) {
			t.Fatalf("%s = %q, %v; want %q", label, got, err, want)
		}
	}
	marker := generationMarker(id)
	reclaimPartial := func() {
		t.Helper()
		if err := db.PrepareSnapshotGeneration(ctx); !errors.Is(err, ErrSnapshotReclaimPending) {
			t.Fatalf("partial reclaim = %v", err)
		}
		checkRow("marker", marker, snapshotGenerationMarker)
	}
	reclaimPartial()
	graphPrefix := binary.BigEndian.AppendUint64([]byte{'G'}, id)
	for _, err := range db.raw.KeysPrefix(ctx, graphPrefix) {
		t.Fatalf("first page left a Graph row or error: %v", err)
	}
	checkRow("wide service row", wide, "wide")
	reclaimPartial()
	checkRow("wide service row", wide, "")
	checkRow("last service row", last, "last")
	if err := db.PrepareSnapshotGeneration(ctx); err != nil {
		t.Fatal(err)
	}
	checkRow("last service row", last, "")
	checkRow("marker", marker, "")
	if got, err := old.Snapshot.Get(oldKey); err != nil || string(got) != "old" || db.head.active != selected.ID() {
		t.Fatalf("reclaim changed the old pin or selection: %q, %v; active=%d", got, err, db.head.active)
	}
}

func TestGenerationReclaimRejectsInvalidMarkers(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	g, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	g.Abort()
	for _, key := range [][]byte{append(generationMarker(1), 0), generationMarker(g.ID() + 1)} {
		if err := db.raw.Put(key, nil); err != nil {
			t.Fatal(err)
		}
		if err := db.Reclaim(ctx); !errors.Is(err, ErrInvalidManifest) {
			t.Fatalf("malformed marker %x: %v", key, err)
		}
		if err := db.raw.Delete(key); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGenerationReclaimRejectsBareRangeKey(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	g, err := db.BeginSnapshotGenerationContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	prefix := ServicePrefix(g.ID())
	if err := db.raw.Put(prefix, nil); err != nil {
		t.Fatal(err)
	}
	g.Abort()
	if err := db.PrepareSnapshotGeneration(ctx); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("reclaimed a malformed service key: %v", err)
	}
	if marker, err := db.raw.Get(generationMarker(g.ID())); err != nil || string(marker) != snapshotGenerationMarker {
		t.Fatalf("malformed range lost its marker: %q, %v", marker, err)
	}
}

func TestManagedSnapshotGenerationReclaimsBeforeReplacingReservation(t *testing.T) {
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	db, err := Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	checkReservation := func(want uint64) {
		t.Helper()
		if got := db.StorageObservation().GraphSnapshotGenerationReservations; got != want {
			t.Fatalf("managed Snapshot reservations = %d, want %d", got, want)
		}
	}
	checkReservation(0)
	key := func(id uint64, n uint32) []byte {
		return binary.BigEndian.AppendUint32(append(ServicePrefix(id), 1), n)
	}
	if err := db.Update(func(id uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error {
		w.Put(key(id, 1), []byte("original"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	original, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = original.Close() })
	abandoned, err := db.BeginSnapshotGenerationContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	checkReservation(1)
	const tail = 513
	if err := abandoned.Apply(func(id uint64, w Writer) error {
		for i := uint32(1); i <= tail; i++ {
			w.Put(key(id, i), []byte("abandoned"))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if target, err := db.BeginSnapshotGenerationContext(ctx); target != nil || !errors.Is(err, ErrGenerationBusy) {
		t.Fatalf("concurrent managed generation = %v, %v", target, err)
	}
	abandoned.Abort()
	checkReservation(1)
	// The ordinary selector may advance past an abandoned Snapshot. Its
	// marker still owns that debt, independent of the selected generation.
	foreground, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	if err := foreground.Apply(func(id uint64, w Writer) error {
		w.Put(key(id, 1), []byte("selected"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := foreground.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	checkRow := func(get func([]byte) ([]byte, error), id uint64, n uint32, want string) {
		t.Helper()
		got, err := get(key(id, n))
		if want == "" && !errors.Is(err, tarp.ErrNotFound) || want != "" && (err != nil || string(got) != want) {
			t.Fatalf("generation %d row %d = %q, %v, want %q", id, n, got, err, want)
		}
	}
	checkDeferred := func(deleted, remaining uint32) {
		t.Helper()
		if target, err := db.BeginSnapshotGenerationContext(ctx); target != nil || !errors.Is(err, ErrSnapshotReclaimPending) {
			t.Fatalf("replacement reservation = %v, %v", target, err)
		}
		if db.head.allocated != foreground.ID() || db.head.active != foreground.ID() || db.CommittedRevision() != original.Revision+1 {
			t.Fatalf("reclaim changed reserved or selected state: %+v", db.head)
		}
		checkReservation(1)
		checkRow(db.raw.Get, abandoned.ID(), deleted, "")
		checkRow(db.raw.Get, abandoned.ID(), remaining, "abandoned")
	}
	checkDeferred(256, 257)
	checkRow(original.Snapshot.Get, original.Generation, 1, "original")
	if err := original.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	db = reopened
	checkReservation(1)
	checkDeferred(512, 513)
	current, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close()
	target, err := db.BeginSnapshotGenerationContext(ctx)
	if err != nil || target.ID() != foreground.ID()+1 {
		t.Fatalf("reservation after debt cleared = %v, %v", target, err)
	}
	checkReservation(1)
	checkRow(db.raw.Get, abandoned.ID(), tail, "")
	if _, err := db.raw.Get(generationMarker(abandoned.ID())); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("completed reclaim still has a marker: %v", err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if marker, err := db.raw.Get(generationMarker(target.ID())); err != nil || len(marker) != 0 {
		t.Fatalf("selected generation marker = %x, %v; want empty", marker, err)
	}
	checkReservation(1)
	if next, err := db.BeginSnapshotGenerationContext(ctx); next != nil || !errors.Is(err, ErrSnapshotReclaimPending) {
		t.Fatalf("replacement while the predecessor is pinned = %v, %v", next, err)
	}
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	checkReservation(1)
	checkRow(current.Snapshot.Get, current.Generation, 1, "selected")
	checkRow(db.raw.Get, current.Generation, 1, "selected")
	if err := current.Close(); err != nil {
		t.Fatal(err)
	}
	last, err := db.BeginSnapshotGenerationContext(ctx)
	if err != nil || last.ID() != target.ID()+1 {
		t.Fatalf("replacement after predecessor release = %v, %v", last, err)
	}
	checkRow(db.raw.Get, current.Generation, 1, "")
	last.Abort()
	checkReservation(1)
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.raw.Get(generationMarker(last.ID())); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("completed reclaim still has a marker: %v", err)
	}
	checkReservation(0)
}

func TestManagedSnapshotGenerationRestoresFirstPredecessorDebt(t *testing.T) {
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	db, err := Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	oldKey := func(i uint32) []byte {
		return binary.BigEndian.AppendUint32(append(ServicePrefix(1), 1), i)
	}
	const last = 257
	if err := db.UpdateServiceRows(ctx, func(_ uint64, _ *tarp.Snapshot, w Writer) error {
		for i := uint32(1); i <= last; i++ {
			w.Put(oldKey(i), []byte("prior"))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	replacement, err := db.BeginSnapshotGenerationContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	newKey := append(ServicePrefix(replacement.ID()), 1)
	if err := replacement.Apply(func(_ uint64, w Writer) error {
		w.Put(newKey, []byte("selected"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := replacement.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	revision := db.CommittedRevision()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	if next, err := db.BeginSnapshotGenerationContext(ctx); next != nil || !errors.Is(err, ErrSnapshotReclaimPending) {
		t.Fatalf("replacement before bounded reclaim of generation 1 = %v, %v", next, err)
	}
	if _, err := db.raw.Get(oldKey(256)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("first reclaim page did not remove row 256: %v", err)
	}
	if got, err := db.raw.Get(oldKey(last)); err != nil || string(got) != "prior" {
		t.Fatalf("reclaim exceeded one page: %q, %v", got, err)
	}
	if got, err := db.raw.Get(newKey); err != nil || string(got) != "selected" ||
		db.head.active != replacement.ID() || db.CommittedRevision() != revision {
		t.Fatalf("reclaim changed the selected cut: %q, %v, %+v", got, err, db.head)
	}
	next, err := db.BeginSnapshotGenerationContext(ctx)
	if err != nil || next.ID() != replacement.ID()+1 {
		t.Fatalf("replacement after completing reclaim = %v, %v", next, err)
	}
	next.Abort()
	if _, err := db.raw.Get(oldKey(last)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("bounded reclaim left the final inactive row: %v", err)
	}
}

func TestManagedSnapshotGenerationRejectsCorruptReservationOnOpen(t *testing.T) {
	for _, name := range []string{"duplicate", "unknown value", "future ID", "malformed ID", "selected"} {
		t.Run(name, func(t *testing.T) {
			ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
			db, err := Open(ctx, dir, node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			ordinary, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			ordinary.Abort()
			snapshot, err := db.BeginSnapshotGenerationContext(ctx)
			if err != nil {
				t.Fatal(err)
			}
			key, value := generationMarker(snapshot.ID()), []byte(snapshotGenerationMarker)
			switch name {
			case "duplicate":
				key = generationMarker(ordinary.ID())
			case "unknown value":
				value = []byte("unknown")
			case "future ID":
				key = generationMarker(snapshot.ID() + 1)
			case "malformed ID":
				key = append(key, 0)
			case "selected":
				key = generationMarker(db.head.active)
			}
			if err := db.raw.Put(key, value); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if reopened, err := OpenExisting(ctx, dir, node); !errors.Is(err, ErrInvalidManifest) {
				if reopened != nil {
					_ = reopened.Close()
				}
				t.Fatalf("corrupt managed reservation reopened as %v, %v", reopened, err)
			}
		})
	}
}

func TestGenerationMarkersAdmitValueWidths(t *testing.T) {
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	db, err := Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	managed, err := db.BeginSnapshotGenerationContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	old, err := db.raw.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	checkReservation := func(t *testing.T, snap *tarp.Snapshot) {
		t.Helper()
		if id, err := readSnapshotGeneration(ctx, snap, db.head); err != nil || id != managed.ID() {
			t.Fatalf("managed generation = %d/%v, want %d", id, err, managed.ID())
		}
	}
	for _, marker := range []struct {
		name string
		id   uint64
	}{{"selected", db.head.active}, {"managed", managed.ID()}} {
		t.Run(marker.name, func(t *testing.T) {
			key := generationMarker(marker.id)
			valid, err := old.Get(key)
			if err != nil {
				t.Fatal(err)
			}
			invalid := bytes.Repeat([]byte{byte(marker.id), 0xff, 0x91}, 24<<10)
			if err := db.raw.Put(key, invalid); err != nil {
				t.Fatal(err)
			}
			// Keep the engine open to isolate GraphStore's checks from Tarp's
			// own full verification at reopen.
			if marker.id == db.head.active {
				before := db.raw.Stats().ValueCache
				_, err := openDB(ctx, db.raw, dir, node, tarp.Options{}, false)
				after := db.raw.Stats().ValueCache
				if reads := after.Hits - before.Hits + after.Misses - before.Misses; !errors.Is(err, ErrInvalidManifest) || reads != 2 {
					t.Errorf("wrong-width selected marker returned %v after %d DATA lookups, want invalid manifest after H and marker", err, reads)
				}
			} else {
				if _, err := openDB(ctx, db.raw, dir, node, tarp.Options{}, false); !errors.Is(err, ErrInvalidManifest) {
					t.Fatalf("wrong-width managed marker returned %v, want invalid manifest", err)
				}
			}
			checkReservation(t, old)
			if err := db.raw.Put(key, valid); err != nil {
				t.Fatal(err)
			}
			current, err := db.raw.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = current.Close() })
			checkReservation(t, current)
		})
	}
}

func TestGenerationInterruptedAndStale(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	ctx := t.Context()
	db, err := Open(ctx, dir, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	stage, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	if err = stage.Apply(func(id uint64, w Writer) error { w.Put(append(ServicePrefix(id), 1), []byte("partial")); return nil }); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = OpenExisting(ctx, dir, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	fresh, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	if fresh.ID() <= stage.ID() {
		t.Fatal("reused incomplete generation")
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if view.Generation != 1 || view.Revision != 0 {
		t.Fatalf("partial published %+v", view)
	}
	view.Close()
	if err = db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = db.raw.Get(append(ServicePrefix(stage.ID()), 1)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatal(err)
	}
	if err = db.Update(func(id uint64, _ *tarp.Snapshot, b *tarp.WriteBatch) error {
		b.Put(append(ServicePrefix(id), 2), []byte("accepted"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = fresh.Publish(ctx, nil); !errors.Is(err, ErrGenerationChanged) {
		t.Fatal(err)
	}
	fresh.Abort()
	if err = fresh.Publish(ctx, nil); !errors.Is(err, ErrGenerationClosed) {
		t.Fatal(err)
	}
	v, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	if v.Generation != 1 || v.Revision != 1 {
		t.Fatal("stale generation published")
	}
}

func TestGenerationCrashCutover(t *testing.T) {
	const childDir = "LANTERN_TEST_CRASH_GENERATION_DIRECTORY"
	const childPhase = "LANTERN_TEST_CRASH_GENERATION_PHASE"
	if dir := os.Getenv(childDir); dir != "" {
		db, err := OpenExisting(t.Context(), dir, hlc.NodeID{9})
		if err != nil {
			t.Fatal(err)
		}
		g, err := db.BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		for _, part := range []byte{'v', 'f'} {
			if err = g.Apply(func(id uint64, w Writer) error { w.Put(append(ServicePrefix(id), part), []byte("new")); return nil }); err != nil {
				t.Fatal(err)
			}
		}
		if os.Getenv(childPhase) == "after" {
			if err = g.Publish(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
		}
		os.Exit(83) // Lose all process memory. Deliberately bypass DB.Close.
	}
	for _, phase := range []string{"before", "after"} {
		t.Run(phase, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "graph")
			db, err := Open(t.Context(), dir, hlc.NodeID{9})
			if err != nil {
				t.Fatal(err)
			}
			if err = db.Update(func(id uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error {
				for _, part := range []byte{'v', 'f'} {
					w.Put(append(ServicePrefix(id), part), []byte("old"))
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err = db.Close(); err != nil {
				t.Fatal(err)
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestGenerationCrashCutover$")
			cmd.Env = append(os.Environ(), childDir+"="+dir, childPhase+"="+phase)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 83 {
				t.Fatalf("unexpected child result: %s %v", out, err)
			}
			db, err = OpenExisting(t.Context(), dir, hlc.NodeID{9})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			view, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer view.Close()
			want := "old"
			if phase == "after" {
				want = "new"
			}
			for _, part := range []byte{'v', 'f'} {
				got, err := view.Snapshot.Get(append(ServicePrefix(view.Generation), part))
				if err != nil || string(got) != want {
					t.Fatalf("cut %s = %q, %v", phase, got, err)
				}
			}
		})
	}
}

func TestGenerationStagingStopsBeforeCancelledOrStaleWork(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key := func(id uint64, family byte) []byte {
		return append(ServicePrefix(id), family)
	}
	writeActive := func(value string) {
		t.Helper()
		if err := db.Update(func(id uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
			batch.Put(key(id, 1), []byte(value))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	writeActive("old")
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if target, err := db.BeginGenerationContext(canceled); target != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled reservation = %v, %v", target, err)
	}
	target, err := db.BeginGenerationContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if target.ID() != old.Generation+1 {
		t.Fatal("canceled reservation allocated a generation")
	}

	if err := target.ApplyContext(canceled, func(uint64, Writer) error {
		t.Fatal("canceled write entered preparation")
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled apply = %v", err)
	}
	preparing, stop := context.WithCancel(ctx)
	defer stop()
	if err := target.ApplyContext(preparing, func(id uint64, writer Writer) error {
		writer.Put(key(id, 1), []byte("discard"))
		stop()
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled prepared chunk = %v", err)
	}
	if _, err := db.raw.Get(key(target.ID(), 1)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("canceled chunk reached Tarp: %v", err)
	}

	if err := target.ApplyContext(ctx, func(id uint64, writer Writer) error {
		writer.Put(key(id, 1), []byte("before drift"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	batch := target.NewBatch(ctx, 4, 1024)
	batch.Put(key(target.ID(), 2), []byte("buffered before drift"))
	if err := target.InspectBase(ctx, func(active *ReadView, _ GenerationRows) error {
		writeActive("changed")
		if raw, err := active.Rows().ServiceRecord(1); err != nil || string(raw) != "old" {
			t.Fatalf("inspection lost the borrowed cut: %q, %v", raw, err)
		}
		return nil
	}); !errors.Is(err, ErrGenerationChanged) {
		t.Fatalf("inspection accepted drift after capture = %v", err)
	}
	if err := batch.Flush(); !errors.Is(err, ErrGenerationChanged) {
		t.Fatalf("flush after drift = %v", err)
	}
	if _, err := db.raw.Get(key(target.ID(), 2)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("stale buffered chunk reached Tarp: %v", err)
	}
	if err := target.ApplyContext(ctx, func(uint64, Writer) error {
		t.Fatal("stale chunk entered preparation")
		return nil
	}); !errors.Is(err, ErrGenerationChanged) {
		t.Fatalf("apply after drift = %v", err)
	}
	if err := target.InspectBase(ctx, func(*ReadView, GenerationRows) error {
		t.Fatal("stale generation entered inspection")
		return nil
	}); !errors.Is(err, ErrGenerationChanged) {
		t.Fatalf("inspect after drift = %v", err)
	}
	if err := target.BuildTopologyStats(ctx); !errors.Is(err, ErrGenerationChanged) {
		t.Fatalf("topology build after drift = %v", err)
	}
	if err := target.Publish(ctx, nil); !errors.Is(err, ErrGenerationChanged) {
		t.Fatalf("publish after drift = %v", err)
	}
	if _, err := db.BeginGenerationContext(ctx); !errors.Is(err, ErrGenerationBusy) {
		t.Fatalf("stale target relinquished its slot before abort: %v", err)
	}
	target.Abort()
	next, err := db.BeginGenerationContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Abort()
	if err := next.ApplyContext(ctx, func(id uint64, writer Writer) error {
		writer.Put(key(id, 1), []byte("selected"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := next.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.raw.Get(generationMarker(target.ID())); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("aborted marker still owns a range: %v", err)
	}
	if _, err := db.raw.Get(key(target.ID(), 1)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("aborted range still has rows: %v", err)
	}
	if raw, err := old.Rows().ServiceRecord(1); err != nil || string(raw) != "old" {
		t.Fatalf("old pin lost original state: %q, %v", raw, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.raw.Get(generationMarker(old.Generation)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("old marker survived its final pin: %v", err)
	}
	if raw, err := db.raw.Get(key(next.ID(), 1)); err != nil || string(raw) != "selected" {
		t.Fatalf("reclaim changed selected state: %q, %v", raw, err)
	}
}
