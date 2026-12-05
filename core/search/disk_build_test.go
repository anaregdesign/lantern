package search

import (
	"errors"
	"iter"
	"testing"

	"github.com/anaregdesign/tarp"
)

func TestDiskBuildSealsOnlyCompleteFreshBases(t *testing.T) {
	ctx := t.Context()
	db, err := tarp.Open(t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source := diskTestSource()
	analyzer := NewScriptAwareAnalyzer()
	readErr := errors.New("source stream failed")
	broken := iter.Seq2[DiskDocument, error](func(yield func(DiskDocument, error) bool) {
		if yield(DiskDocument{Key: "a\x00b", Document: Text("indexed")}, nil) {
			yield(DiskDocument{}, readErr)
		}
	})
	if err := BuildDiskBase(ctx, db, 1, source, broken, analyzer); !errors.Is(err, readErr) {
		t.Fatalf("failed input = %v", err)
	}
	if _, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil); !errors.Is(err, ErrDiskIndex) {
		t.Fatalf("unsealed input = %v", err)
	}
	docs := []DiskDocument{{Key: "a\x00b", Document: Text("indexed")}}
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(docs), analyzer); !errors.Is(err, ErrDiskIndex) {
		t.Fatalf("reused ID = %v", err)
	}
	var analysisLimit *AnalysisLimitError
	if err := BuildDiskBase(ctx, db, 2, source, diskTestDocuments(docs), analyzer, WithAnalysisLimits(SearchAnalysisLimits{MaxDocumentBytes: 1})); !errors.As(err, &analysisLimit) {
		t.Fatalf("over-limit document = %v", err)
	}
	if err := BuildDiskBase(ctx, db, 3, source, diskTestDocuments(docs), analyzer); err != nil {
		t.Fatal(err)
	}
	wrong := source
	wrong.Digest[0] = 1
	if _, err := OpenDiskIndex(ctx, db, 3, wrong, analyzer, nil); !errors.Is(err, ErrDiskIndex) {
		t.Fatalf("incorrect source cut = %v", err)
	}
	if _, err := OpenDiskIndex(ctx, db, 3, source, analyzer, nil, WithPositions()); !errors.Is(err, ErrDiskIndex) {
		t.Fatalf("incorrect index configuration = %v", err)
	}
}

func TestDiskBuildRetiresRowsWithoutReusingAnID(t *testing.T) {
	ctx := t.Context()
	db, err := tarp.Open(t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source := diskTestSource()
	analyzer := NewScriptAwareAnalyzer()
	docs := diskTestDocuments([]DiskDocument{{Key: "k", Document: Text("lantern")}})
	if err := BuildDiskBase(ctx, db, 1, source, docs, analyzer); err != nil {
		t.Fatal(err)
	}
	snap, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	// A stopped retirement has withdrawn its footer but still owns the
	// discoverable marker and any remaining rows.
	if err := db.Delete(diskKey(1, diskFooterRow)); err != nil {
		t.Fatal(err)
	}
	if id, err := NextDiskBase(ctx, db, 0); err != nil || id != 1 {
		t.Fatalf("interrupted retirement is not discoverable: %d/%v", id, err)
	}
	if err := RetireDiskBase(ctx, db, 1); err != nil {
		t.Fatal(err)
	}
	if err := RetireDiskBase(ctx, db, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := snap.Get(diskKey(1, diskDocIDRow, uint64(1))); err != nil {
		t.Fatalf("retirement invalidated a pinned reader: %v", err)
	}
	if _, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil); !errors.Is(err, ErrDiskIndex) {
		t.Fatalf("retired base still opens: %v", err)
	}
	if err := BuildDiskBase(ctx, db, 1, source, docs, analyzer); !errors.Is(err, ErrDiskIndex) {
		t.Fatalf("retirement allowed reuse of an old ID: %v", err)
	}
	if stats := db.Stats(); stats.LiveKeys != 1 {
		t.Fatalf("retirement kept %d live rows; want only the ID reservation", stats.LiveKeys)
	}
}

func TestDiskBuildRetirementKeepsOneReservationAcrossReplacements(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	options := tarp.Options{IndexMode: tarp.IndexBTree, OpenValidation: tarp.Indexed}
	db, err := tarp.Open(dir, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	source := diskTestSource()
	analyzer := NewScriptAwareAnalyzer()
	docs := diskTestDocuments([]DiskDocument{{Key: "item", Document: Text("lantern")}})
	const replacements = 5
	for base := uint64(1); base <= replacements+1; base++ {
		if err := BuildDiskBase(ctx, db, base, source, docs, analyzer); err != nil {
			t.Fatal(err)
		}
		if base > 1 {
			if err := RetireDiskBase(ctx, db, base-1); err != nil {
				t.Fatal(err)
			}
			if first, err := NextDiskBase(ctx, db, 0); err != nil || first != base {
				t.Fatalf("enumerated %d/%v after replacing %d, want %d", first, err, base-1, base)
			}
		}
	}
	if err := RetireDiskBase(ctx, db, replacements+1); err != nil {
		t.Fatal(err)
	}
	if got := db.Stats().LiveKeys; got != 1 {
		t.Fatalf("replacements left %d live reservation rows, want one", got)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := tarp.OpenExisting(ctx, dir, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if first, err := NextDiskBase(ctx, reopened, 0); err != nil || first != 0 {
		t.Fatalf("reopened sidecar still enumerates a retired base: %d/%v", first, err)
	}
	for _, retired := range []uint64{1, replacements + 1} {
		if err := BuildDiskBase(ctx, reopened, retired, source, docs, analyzer); !errors.Is(err, ErrDiskIndex) {
			t.Fatalf("reopened sidecar reused retired base %d: %v", retired, err)
		}
	}
	if err := BuildDiskBase(ctx, reopened, replacements+2, source, docs, analyzer); err != nil {
		t.Fatalf("new base after restart: %v", err)
	}
}
