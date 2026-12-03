package tarpstorage

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/anaregdesign/tarp"
)

func TestObserveTarpHandleAccounting(t *testing.T) {
	if got := Observe(nil, 0); got != (Observation{}) {
		t.Fatalf("unavailable observation = %+v", got)
	}
	options, err := (Budgets{ValueCacheBytes: 6 << 20}).SearchOptions()
	if err != nil {
		t.Fatal(err)
	}
	db, err := tarp.OpenContext(t.Context(), filepath.Join(t.TempDir(), "index"), options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Put([]byte("a"), []byte("b")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Get([]byte("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Get([]byte("missing")); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatal(err)
	}
	got := Observe(db, options.BTreeMemoryBudgetBytes)
	if !got.Open || got.BTreeMemoryBudgetBytes != 128<<20 || got.PinnedRetiredDataBytes != 0 {
		t.Fatalf("Tarp observation = %+v", got)
	}
	s := got.Engine
	if s.ValueCache.LimitBytes != 6<<20 || s.ValueCache.UsedBytes != 130 || s.ValueCache.Hits != 1 ||
		s.ValueCache.Misses != 0 || s.MissingKeyLookups != 1 || s.WriteCommits != 1 || s.WrittenRecords != 1 ||
		s.LiveKeys != 1 || s.LiveRecordBytes != 50 || s.SelectedSegments != 1 || s.SelectedDataBytes != 114 {
		t.Fatalf("unexpected Tarp accounting: %+v", s)
	}
	if err := db.Put([]byte("a"), []byte("cc")); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete([]byte("a")); err != nil {
		t.Fatal(err)
	}
	got = Observe(db, options.BTreeMemoryBudgetBytes)
	s = got.Engine
	// This small active log retains two obsolete Puts and one physical
	// Delete. The cleaner has no obsolete-heavy sealed segment to consider.
	if s.ObsoletePutBytes != 101 || s.TombstoneBytes != 49 || s.LiveKeys != 0 ||
		s.LiveRecordBytes != 0 || s.SelectedDataBytes != 214 ||
		got.PendingReclaimDataBytes != 0 || got.PinnedReclaimDataBytes != 0 {
		t.Fatalf("unexpected DATA retirement accounting: %+v", got)
	}
}
