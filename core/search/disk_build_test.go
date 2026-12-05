package search

import (
	"bytes"
	"errors"
	"fmt"
	"iter"
	"strings"
	"testing"

	"github.com/anaregdesign/tarp"
)

const buildProjectionBytes = 64 << 10

type diskBuildProjectionProbe struct {
	Text
	projected *bool
}

func (d diskBuildProjectionProbe) PreparationSizeHint() (int, int) { return len(d.Text), 1 }

func (d diskBuildProjectionProbe) SearchFields() []DocumentField {
	*d.projected = true
	return []DocumentField{{Text: string(d.Text)}}
}

func (d diskBuildProjectionProbe) SearchFieldsWithWorkspace(reserve func(uint64) error) ([]DocumentField, uint64, error) {
	if err := reserve(buildProjectionBytes); err != nil {
		return nil, 0, err
	}
	fields := d.SearchFields()
	return fields, diskSliceBytes(fields), nil
}

func TestDiskBuildWorkspaceCountsStagedRows(t *testing.T) {
	ctx := t.Context()
	db, err := tarp.Open(t.TempDir(), tarp.Options{MaxRecordBytes: 4 << 10, TargetSegmentBytes: 8 << 10})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	source, analyzer := diskTestSource(), NewScriptAwareAnalyzer()
	projected := false
	docs := []DiskDocument{
		{Key: "rank:a", Document: Text("alpha distant distant beta")},
		{Key: "rank:b", Document: diskBuildProjectionProbe{Text: "alpha beta", projected: &projected}},
	}
	for i := range 128 {
		docs = append(docs, DiskDocument{Key: fmt.Sprintf("stream:%04d", i), Document: Text("willow beacon lantern")})
	}
	refused := errors.New("build workspace exhausted")
	build := func(id, limit uint64, documents []DiskDocument) error {
		t.Helper()
		var held uint64
		err := BuildDiskBaseWithWorkspace(ctx, db, id, source, StaticDiskDocuments(diskTestDocuments(documents)), analyzer, func(bytes uint64) error {
			if bytes > limit {
				return refused
			}
			held = bytes
			return nil
		}, WithPositions())
		if held != 0 {
			t.Fatalf("base %d kept %d bytes after returning: %v", id, held, err)
		}
		return err
	}
	if err := build(1, buildProjectionBytes, docs[1:2]); err != nil || !projected {
		t.Fatalf("projection alone should fit: %t/%v", projected, err)
	}
	projected = false
	if err := build(2, buildProjectionBytes, docs); !errors.Is(err, refused) || projected {
		t.Fatalf("pending rows did not prevent projection before allocation: %t/%v", projected, err)
	}
	if _, err := OpenDiskIndex(ctx, db, 2, source, analyzer, nil, WithPositions()); !errors.Is(err, ErrDiskIndex) {
		t.Fatalf("refused build was sealed: %v", err)
	}
	if err := RetireDiskBase(ctx, db, 2); err != nil {
		t.Fatal(err)
	}
	if err := build(3, 2*buildProjectionBytes, docs); err != nil {
		t.Fatal(err)
	}
	index, err := OpenDiskIndex(ctx, db, 3, source, analyzer, nil, WithPositions())
	if err != nil {
		t.Fatal(err)
	}
	if index.footer.LiveDocuments != uint64(len(docs)) {
		t.Fatalf("streaming rebuild retained %d of %d documents", index.footer.LiveDocuments, len(docs))
	}
	for _, step := range []struct {
		phrase bool
		count  int
	}{{false, 2}, {true, 1}} {
		hits, _, err := index.SearchPrefixAtWithChanges(ctx, "alpha beta", "rank:", 4, nil, MatchOptions{}, step.phrase, Budget{}, source.Watermark, nil)
		if err != nil || len(hits) != step.count || hits[0].ID != "rank:b" {
			t.Fatalf("phrase=%t: ranked hits %v, %v", step.phrase, hits, err)
		}
	}
}

func TestDiskBuildWorkspaceCountsPostingAssembly(t *testing.T) {
	ctx := t.Context()
	db, err := tarp.Open(t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	source, analyzer := diskTestSource(), NewScriptAwareAnalyzer()
	thick := strings.Repeat("thick ", 62)
	docs := make([]DiskDocument, diskPostingBlockDocs+4)
	for i := range docs {
		phrase := "alpha beta"
		if i == 0 {
			phrase = "alpha distant beta"
		}
		docs[i] = DiskDocument{Key: fmt.Sprintf("doc%03d", i), Document: Text(thick + phrase)}
	}
	refused := errors.New("posting assembly workspace exhausted")
	build := func(id, limit uint64) (uint64, error) {
		t.Helper()
		var held, peak uint64
		postings := false
		input := func(yield func(DiskDocument, error) bool) {
			diskTestDocuments(docs)(yield)
			postings = true
		}
		err := BuildDiskBaseWithWorkspace(ctx, db, id, source, StaticDiskDocuments(input), analyzer, func(required uint64) error {
			if postings {
				peak = max(peak, required)
				if required > limit {
					return refused
				}
			}
			held = required
			return nil
		}, WithPositions())
		if held != 0 {
			t.Fatalf("base %d kept %d workspace bytes after return: %v", id, held, err)
		}
		return peak, err
	}
	const limit = 896 << 10
	if peak, err := build(1, limit); !errors.Is(err, refused) {
		t.Fatalf("posting assembly escaped the queued-write budget: peak=%d err=%v", peak, err)
	}
	if _, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil, WithPositions()); !errors.Is(err, ErrDiskIndex) {
		t.Fatalf("refused candidate was sealed: %v", err)
	}
	if err := RetireDiskBase(ctx, db, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := build(2, 2*limit); err != nil {
		t.Fatal(err)
	}
	index, err := OpenDiskIndex(ctx, db, 2, source, analyzer, nil, WithPositions())
	if err != nil {
		t.Fatal(err)
	}
	hits, _, err := index.Search(ctx, "alpha beta", 1, nil, MatchOptions{}, true, Budget{})
	if err != nil || len(hits) != 1 || hits[0].ID != docs[1].Key {
		t.Fatalf("retried phrase ranking = %v/%v", hits, err)
	}
	snap, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := snap.Close(); err != nil {
			t.Error(err)
		}
	}()
	for _, term := range []string{"alpha", "thick"} {
		prefix := diskKey(2, diskPostingRow, uint8(ClassWord), term)
		next, blocks := uint64(1), 0
		for row, err := range diskRange(ctx, snap, prefix) {
			if err != nil {
				t.Fatal(err)
			}
			start, err := diskNumberKey(row.Key, prefix)
			d := diskDecoder{data: row.Value}
			count := d.number()
			if err != nil || start != next || count == 0 || count > diskPostingBlockDocs ||
				len(row.Value) > diskPostingBlockSize || next+count-1 > uint64(len(docs)) {
				t.Fatalf("invalid %q block at %d: start=%d count=%d size=%d err=%v", term, next, start, count, len(row.Value), err)
			}
			if blocks == 0 && ((term == "alpha") != (count == diskPostingBlockDocs)) {
				t.Fatalf("wrong first block boundary for %q: count=%d size=%d", term, count, len(row.Value))
			}
			want := appendDiskNumber(nil, count)
			header := len(want)
			var previous uint64
			for id := next; id < next+count; id++ {
				forward, err := snap.GetContext(ctx, diskKey(2, diskForwardRow, id, uint8(ClassWord), term))
				if err != nil {
					t.Fatal(err)
				}
				want = append(appendDiskNumber(want, id-previous), forward...)
				previous = id
			}
			if !bytes.Equal(row.Value, want) {
				t.Fatalf("%q block at %d changed the encoded posting/position bytes", term, start)
			}
			next += count
			if count < diskPostingBlockDocs && next <= uint64(len(docs)) {
				forward, err := snap.GetContext(ctx, diskKey(2, diskForwardRow, next, uint8(ClassWord), term))
				if err != nil {
					t.Fatal(err)
				}
				// The next ID is consecutive and the split rule reserves two count bytes.
				if len(row.Value)-header+2+1+len(forward) <= diskPostingBlockSize {
					t.Fatalf("%q block at %d split before exhausting the size limit", term, start)
				}
			}
			blocks++
		}
		if next != uint64(len(docs)+1) || blocks < 2 {
			t.Fatalf("%q posting stream stopped at document %d after %d blocks", term, next, blocks)
		}
	}
}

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
	if last, err := SweepDiskBase(ctx, db, 1); err != nil || last != 1 {
		t.Fatalf("interrupted retirement did not finish: %d/%v", last, err)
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

func TestDiskBuildSweepStopsAtProtectedMarker(t *testing.T) {
	ctx := t.Context()
	db, err := tarp.Open(t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var batch tarp.WriteBatch
	for base := uint64(1); base <= 3; base++ {
		batch.Put(diskKey(base, diskMarker), nil)
	}
	if err := db.Apply(&batch); err != nil {
		t.Fatal(err)
	}
	if last, err := SweepDiskBase(ctx, db, 1, 2); err != nil || last != 1 {
		t.Fatalf("sweep reached past the protected reservation: %d/%v", last, err)
	}
	for _, step := range []struct{ after, want uint64 }{{0, 2}, {2, 3}} {
		if got, err := NextDiskBase(ctx, db, step.after); err != nil || got != step.want {
			t.Fatalf("expected remaining base %d: %d/%v", step.want, got, err)
		}
	}
}

func TestDiskBuildSweepFitsTarpBatch(t *testing.T) {
	ctx := t.Context()
	db, err := tarp.Open(t.TempDir(), tarp.Options{MaxRecordBytes: 256, TargetSegmentBytes: 512})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	const last = 12
	for base := uint64(1); base <= last; base++ {
		if err := db.Put(diskKey(base, diskMarker), nil); err != nil {
			t.Fatal(err)
		}
	}
	for base := uint64(1); base <= last; {
		after, err := SweepDiskBase(ctx, db, base)
		if err != nil || after < base || after > last || (base == 1 && after == last) {
			t.Fatalf("sweep from %d did not make bounded progress: %d/%v", base, after, err)
		}
		base = after + 1
	}
	if got, err := NextDiskBase(ctx, db, 0); err != nil || got != 0 {
		t.Fatalf("sweep left base %d: %v", got, err)
	}
}
