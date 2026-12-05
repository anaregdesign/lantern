package graphstore

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestUpdateServiceRowsKeepsTheSourceProof(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "store"), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()

	var key []byte
	if err := db.UpdateServiceRowsWithLineage(ctx, func(gen, lineage uint64, _ *tarp.Snapshot, writer Writer) error {
		if lineage != db.lineage {
			t.Fatalf("lineage = %d, want %d", lineage, db.lineage)
		}
		key = append(ServicePrefix(gen), 1)
		writer.Put(key, []byte("selected"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	revision := db.CommittedRevision()
	if revision == 0 || db.lastRawRevision.Load() != 0 {
		t.Fatalf("service selection invalidated the Source proof: revision=%d raw=%d", revision, db.lastRawRevision.Load())
	}

	active := db.head.active
	graphKey := append(ServicePrefix(active), 1)
	graphKey[0] = 'G'
	for _, bad := range [][]byte{
		graphKey, append(ServicePrefix(active+1), 1),
		append(ServicePrefix(active), startupExpiryCutoffFamily), ServicePrefix(active),
	} {
		if err := db.UpdateServiceRows(ctx, func(_ uint64, _ *tarp.Snapshot, writer Writer) error {
			writer.Delete(key)
			writer.Put(bad, []byte("rejected"))
			return nil
		}); !errors.Is(err, ErrInvalidRow) {
			t.Fatalf("service update accepted key %x: %v", bad, err)
		}
	}

	canceled, cancel := context.WithCancel(ctx)
	if err := db.UpdateServiceRows(canceled, func(_ uint64, _ *tarp.Snapshot, writer Writer) error {
		writer.Delete(key)
		cancel()
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled service update = %v", err)
	}
	if db.CommittedRevision() != revision || db.lastRawRevision.Load() != 0 {
		t.Fatal("rejected or canceled service update advanced a committed cut")
	}
	err = db.WithReadView(func(view *ReadView) error {
		got, err := view.Snapshot.Get(key)
		if err != nil || !bytes.Equal(got, []byte("selected")) {
			t.Fatalf("selected service row after refusals = %s, %v", got, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
