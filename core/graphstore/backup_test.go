package graphstore

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestBackupBindsImageCutWhileGenerationChanges(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	node := hlc.NodeID{8}
	db, err := Open(ctx, filepath.Join(dir, "db"), node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key := func(id uint64) []byte { return append(ServicePrefix(id), 'v') }
	if err := db.Update(func(id uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
		batch.Put(key(id), []byte("before"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	image := filepath.Join(dir, "image")
	var digest [32]byte
	var sequence uint64
	info, err := db.Backup(ctx, image, func(gen, rev uint64, snapshot *tarp.Snapshot) error {
		if gen != 1 || rev != 1 {
			t.Fatalf("backup cut generation/revision %d/%d", gen, rev)
		}
		if _, err := os.Stat(image); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("backup became visible before binding: %v", err)
		}

		wrote := make(chan error, 1)
		go func() {
			staged, err := db.BeginGeneration()
			if err != nil {
				wrote <- err
				return
			}
			defer staged.Abort()
			err = staged.Apply(func(id uint64, w Writer) error {
				w.Put(key(id), []byte("after"))
				return nil
			})
			if err == nil {
				err = staged.Publish(ctx, nil)
			}
			if err == nil {
				err = db.Reclaim(ctx)
			}
			wrote <- err
		}()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-wrote:
			if err != nil {
				return err
			}
		}
		value, err := snapshot.Get(key(gen))
		if err != nil || string(value) != "before" {
			t.Fatalf("borrowed image lost its original row: %q, %v", value, err)
		}
		sequence = snapshot.Sequence()
		digest, err = StateDigest(ctx, gen, snapshot)
		return err
	})
	if err != nil || info.LastUserSequence != sequence {
		t.Fatalf("image sequence %d, captured %d: %v", info.LastUserSequence, sequence, err)
	}

	restoredPath := filepath.Join(dir, "restored")
	if err := Restore(ctx, image, restoredPath); err != nil {
		t.Fatal(err)
	}
	restored, err := OpenExisting(ctx, restoredPath, node)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	cut, err := restored.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer cut.Close()
	got, err := StateDigest(ctx, cut.Generation, cut.Snapshot)
	if err != nil || cut.Generation != 1 || cut.Revision != 1 || got != digest {
		t.Fatalf("restored cut generation/revision %d/%d, digest %x, error %v", cut.Generation, cut.Revision, got, err)
	}

	rejected := filepath.Join(dir, "rejected")
	invalid := errors.New("reject witness")
	if _, err := db.Backup(ctx, rejected, func(uint64, uint64, *tarp.Snapshot) error { return invalid }); !errors.Is(err, invalid) {
		t.Fatalf("backup did not propagate bind failure: %v", err)
	}
	if _, err := os.Stat(rejected); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("failed bind published a backup: %v", err)
	}
}
