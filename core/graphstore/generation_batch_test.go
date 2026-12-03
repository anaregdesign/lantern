package graphstore

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"syscall"
	"testing"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestGenerationBatchAbortAndReopen(t *testing.T) {
	ctx := t.Context()
	node := hlc.NodeID{1}
	dir := t.TempDir()
	db, err := Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.UpdateRows(ctx, func(id uint64, _ *tarp.Snapshot, w Writer) error {
		w.Put(append(ServicePrefix(id), 1), []byte("old"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	batch := target.NewBatch(cancelCtx, 1, 512)
	key := append(ServicePrefix(target.ID()), 1)
	value := []byte("one")
	batch.Put(key, value)
	key[len(key)-1] = 2
	copy(value, "two")
	batch.Put(key, value)
	if err := target.Inspect(ctx, func(active, staged GenerationRows) error {
		for _, test := range []struct {
			view GenerationRows
			want string
		}{{active, "old"}, {staged, "one"}} {
			got, err := test.view.ServiceRecord(1)
			if err != nil {
				return err
			}
			if string(got) != test.want {
				t.Fatalf("generation %d value = %q, want %q", test.view.ID(), got, test.want)
			}
		}
		_, err := staged.ServiceRecord(2)
		if !errors.Is(err, tarp.ErrNotFound) {
			t.Fatalf("pending row visible: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := batch.Flush(); !errors.Is(err, context.Canceled) {
		t.Fatalf("flush error = %v", err)
	}
	target.Abort()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	db = reopened
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	if raw, err := view.Rows().ServiceRecord(1); err != nil || !bytes.Equal(raw, []byte("old")) {
		t.Fatalf("reopened active value = %q, err=%v", raw, err)
	}
	if _, err := view.Snapshot.Get(append(ServicePrefix(target.ID()), 1)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("aborted generation retained its first batch: %v", err)
	}
}

func TestGenerationBatchRejectsForeignAndClosedGeneration(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	batch := target.NewBatch(ctx, 2, 512)
	batch.Put(append(ServicePrefix(target.ID()), 1), []byte("pending"))
	batch.Put(append(ServicePrefix(target.ID()+1), 1), []byte("other"))
	if err := batch.Flush(); err == nil {
		t.Fatal("foreign key permitted")
	}
	if err := target.Inspect(ctx, func(_, staged GenerationRows) error {
		if _, err := staged.ServiceRecord(1); !errors.Is(err, tarp.ErrNotFound) {
			t.Fatalf("rejected batch visible: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	batch = target.NewBatch(ctx, 1, 512)
	batch.Put(append(ServicePrefix(target.ID()), 1), nil)
	target.Abort()
	if err := batch.Flush(); !errors.Is(err, ErrGenerationClosed) {
		t.Fatalf("flush after abort: %v", err)
	}
}

func TestGenerationBatchStopsAfterWriteFailure(t *testing.T) {
	var commits int
	writer := newGenerationBatch(t.Context(), 1, 1, 512, func(writer *generationWriter) error {
		commits++
		if writer.batch.Len() != 1 {
			t.Fatalf("submitted %d rows", writer.batch.Len())
		}
		if commits == 2 {
			return syscall.ENOSPC
		}
		return nil
	})
	for family := byte(1); family < 6; family++ {
		writer.Put(append(ServicePrefix(1), family), []byte{family})
	}
	if err := writer.Flush(); !errors.Is(err, syscall.ENOSPC) || commits != 2 {
		t.Fatalf("failed stream attempted %d commits, err=%v", commits, err)
	}
}

func TestGenerationBatchReleasesOversizeRowArena(t *testing.T) {
	var committed []uint64
	batch := newGenerationBatch(t.Context(), 1, 512, 512, func(writer *generationWriter) error {
		committed = append(committed, writer.bytes)
		return nil
	})
	key := append(ServicePrefix(1), 1)
	const large = 1024
	batch.Put(key, make([]byte, large))
	if err := batch.Flush(); err != nil {
		t.Fatal(err)
	}
	if !reflect.ValueOf(batch.rows.batch).IsZero() {
		t.Fatal("oversize row retained a backing arena after the chunk was written")
	}
	batch.Put(key, []byte{1})
	if err := batch.Flush(); err != nil {
		t.Fatal(err)
	}
	if len(committed) != 2 || committed[0] != uint64(large+len(key)+48) || committed[1] != uint64(1+len(key)+48) {
		t.Fatalf("wrong physical chunk sizes: %v", committed)
	}
}
