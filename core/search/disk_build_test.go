package search

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"strings"
	"testing"

	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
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
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{MaxRecordBytes: 4 << 10, TargetSegmentBytes: 8 << 10})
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
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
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
	const limit = 128 << 10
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

func TestDiskBuildWorkspaceAdmitsWideRowsThroughSeal(t *testing.T) {
	ctx := t.Context()
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	const width = 256 << 10
	source, analyzer := diskTestSource(), NewScriptAwareAnalyzer()
	docs := []DiskDocument{
		{Key: "rank:a", Document: Text("alpha distant beta")},
		{Key: "rank:b" + strings.Repeat("\x00", 4<<10), Version: bytes.Repeat([]byte{0x5a}, width),
			Document: Text(strings.Repeat("willow ", 70) + "alpha beta")},
	}
	opts := []IndexOption{WithPositions()}
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(docs), analyzer, opts...); err != nil {
		t.Fatal(err)
	}
	pinned, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := pinned.Close(); err != nil {
			t.Error(err)
		}
	}()
	old, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil, opts...)
	if err != nil {
		t.Fatal(err)
	}

	refused := errors.New("rebuild workspace exhausted")
	for i, phase := range []string{"assembly", "verification"} {
		t.Run(phase, func(t *testing.T) {
			id := uint64(i + 2)
			var held uint64
			walking := true
			input := StaticDiskDocuments(func(yield func(DiskDocument, error) bool) {
				defer func() { walking = false }()
				diskTestDocuments(docs)(yield)
			})
			err := BuildDiskBaseWithWorkspace(ctx, db, id, source, input, analyzer, func(required uint64) error {
				if phase == "assembly" && walking && required > 7*width/2 {
					// The copied batch fits, but not while the wide doc row is encoded.
					return refused
				}
				if phase == "verification" && !walking && required > 64<<10 {
					// Limit only the phase after all rows, including stats, are flushed.
					_, err := db.GetContext(ctx, diskKey(id, diskStatsRow, uint8(0), uint8(0)))
					if err == nil {
						return refused
					}
					if !errors.Is(err, tarp.ErrNotFound) {
						t.Fatal(err)
					}
				}
				held = required
				return nil
			}, opts...)
			if !errors.Is(err, refused) || held != 0 {
				t.Fatalf("refusal or workspace release at %s: held=%d err=%v", phase, held, err)
			}
			if _, err := OpenDiskIndex(ctx, db, id, source, analyzer, nil, opts...); !errors.Is(err, ErrDiskIndex) {
				t.Fatalf("refused base opened: %v", err)
			}
			if err := RetireDiskBase(ctx, db, id); err != nil {
				t.Fatal(err)
			}
		})
	}
	if err := BuildDiskBase(ctx, db, 3, source, diskTestDocuments(docs), analyzer, opts...); !errors.Is(err, ErrDiskIndex) {
		t.Fatalf("retired refused ID was reused: %v", err)
	}
	if raw, err := pinned.GetContext(ctx, diskKey(1, diskFooterRow)); err != nil || !bytes.Equal(raw, old.seal) {
		t.Fatalf("old pin lost its seal: %v", err)
	}
	var held uint64
	if err := BuildDiskBaseWithWorkspace(ctx, db, 4, source, StaticDiskDocuments(diskTestDocuments(docs)), analyzer, func(required uint64) error {
		if required > 8*width {
			return refused
		}
		held = required
		return nil
	}, opts...); err != nil || held != 0 {
		t.Fatalf("same-cut retry did not settle: held=%d err=%v", held, err)
	}
	retry, err := OpenDiskIndex(ctx, db, 4, source, analyzer, nil, opts...)
	if err != nil {
		t.Fatal(err)
	}
	for _, index := range []*DiskIndex{old, retry} {
		hits, _, err := index.Search(ctx, "alpha beta", 2, nil, MatchOptions{}, true, Budget{})
		if err != nil || len(hits) != 1 || hits[0].ID != docs[1].Key {
			t.Fatalf("base %d: unexpected phrase results (%d), error %v", index.base, len(hits), err)
		}
	}
}

func TestDiskBuildSealsOnlyCompleteFreshBases(t *testing.T) {
	ctx := t.Context()
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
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
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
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

type diskRetirementCancelContext struct {
	context.Context
	db      *tarpstorage.SearchDB
	commits uint64
	cancel  context.CancelFunc
}

func (c diskRetirementCancelContext) Err() error {
	if c.db.Stats().WriteCommits >= c.commits {
		c.cancel()
	}
	return c.Context.Err()
}

func TestDiskBuildRetirementResumesAfterCommittedPage(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	options := tarp.Options{
		IndexMode: tarp.IndexBTree, OpenValidation: tarp.Indexed,
		MaxRecordBytes: 2 << 10, TargetSegmentBytes: 4 << 10,
	}
	db, err := tarpstorage.OpenSearch(context.Background(), dir, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	source, analyzer := diskTestSource(), NewScriptAwareAnalyzer()
	kept := diskTestDocuments([]DiskDocument{{Key: "kept", Document: Text("alpha beta")}})
	if err := BuildDiskBase(ctx, db, 1, source, kept, analyzer, WithPositions()); err != nil {
		t.Fatal(err)
	}
	selectedRows := db.Stats().LiveKeys
	seal, err := db.Get(diskKey(1, diskFooterRow))
	if err != nil {
		t.Fatal(err)
	}
	suffix := strings.Repeat("x", 1800)
	docs := make([]DiskDocument, 24)
	for i := range docs {
		docs[i] = DiskDocument{Key: fmt.Sprintf("%02d%s", i, suffix), Document: Text("alpha beta")}
	}
	if err := BuildDiskBase(ctx, db, 2, source, diskTestDocuments(docs), analyzer, WithPositions()); err != nil {
		t.Fatal(err)
	}
	old, err := OpenDiskIndex(ctx, db, 2, source, analyzer, nil, WithPositions())
	if err != nil {
		t.Fatal(err)
	}
	pin, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pin.Close() })
	before := db.Stats()
	cancellable, cancel := context.WithCancel(ctx)
	defer cancel()
	// Withdraw the footer and commit one delete page, then interrupt at the
	// next context check instead of racing the writer.
	stop := diskRetirementCancelContext{cancellable, db, before.WriteCommits + 2, cancel}
	if err := RetireDiskBase(stop, db, 2); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted retirement = %v", err)
	}
	if after := db.Stats(); after.WriteCommits != stop.commits ||
		after.LiveKeys <= selectedRows+1 || after.LiveKeys >= before.LiveKeys {
		t.Fatalf("interruption did not leave a partial base: before=%+v after=%+v", before, after)
	}
	if _, err := OpenDiskIndex(ctx, db, 2, source, analyzer, nil, WithPositions()); !errors.Is(err, ErrDiskIndex) {
		t.Fatalf("interrupted base still opens: %v", err)
	}
	if marker, err := db.Get(diskKey(2, diskMarker)); err != nil || len(marker) != 0 {
		t.Fatalf("interrupted base lost its marker: %x/%v", marker, err)
	}
	if floor, err := readDiskRetiredBaseFloor(ctx, db); floor != 0 || err != nil {
		t.Fatalf("interruption advanced the floor: %d/%v", floor, err)
	}
	if raw, err := pin.Get(diskKey(2, diskFooterRow)); err != nil || !bytes.Equal(raw, old.seal) {
		t.Fatalf("independent pin lost its footer: %v", err)
	}
	raw, err := pin.Get(diskKey(2, diskDocIDRow, uint64(1)))
	if err != nil {
		t.Fatal(err)
	}
	if _, key, err := decodeDiskDoc(raw); err != nil || string(key) != docs[0].Key {
		t.Fatalf("independent pin lost its document: %v", err)
	}
	if err := errors.Join(pin.Close(), db.Close()); err != nil {
		t.Fatal(err)
	}
	options.OpenValidation = tarp.Full
	reopened, err := tarpstorage.OpenExistingSearch(ctx, dir, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if last, err := SweepDiskBase(ctx, reopened, 2, 1); last != 2 || err != nil {
		t.Fatalf("startup could not finish the interrupted base: %d/%v", last, err)
	}
	if got := reopened.Stats(); got.LiveKeys != selectedRows+1 || got.WriteCommits < 3 {
		t.Fatalf("restarted sweep did not finish multiple pages: %+v", got)
	}
	if next, err := NextDiskBase(ctx, reopened, 1); next != 0 || err != nil {
		t.Fatalf("restart left retired rows: %d/%v", next, err)
	}
	if err := BuildDiskBase(ctx, reopened, 2, source, kept, analyzer, WithPositions()); !errors.Is(err, ErrDiskIndex) {
		t.Fatalf("retired ID was reused: %v", err)
	}
	if err := BuildDiskBase(ctx, reopened, 3, source, kept, analyzer, WithPositions()); err != nil {
		t.Fatal(err)
	}
	for _, base := range []uint64{1, 3} {
		index, err := OpenDiskIndex(ctx, reopened, base, source, analyzer, nil, WithPositions())
		if err != nil {
			t.Fatal(err)
		}
		if base == 1 && !bytes.Equal(index.seal, seal) {
			t.Fatal("retirement changed the selected base's seal")
		}
		hits, _, err := index.Search(ctx, "alpha beta", 1, nil, MatchOptions{}, true, Budget{})
		if err != nil || len(hits) != 1 || hits[0].ID != "kept" {
			t.Fatalf("base %d lost its phrase hit: %v/%v", base, hits, err)
		}
	}
}

func TestDiskBuildBoundsAllocationRows(t *testing.T) {
	ctx := t.Context()
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{ValueCacheBudgetBytes: 128 << 10})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	source, analyzer := diskTestSource(), NewScriptAwareAnalyzer()
	build := func(id uint64) error {
		return BuildDiskBase(ctx, db, id, source, diskTestDocuments(nil), analyzer)
	}
	put := func(key, value []byte) {
		t.Helper()
		if err := db.Put(key, value); err != nil {
			t.Fatal(err)
		}
	}
	checkRefusal := func(wantReads uint64, attempt func() error) {
		t.Helper()
		before := db.Stats()
		err := attempt()
		after := db.Stats()
		reads := after.ValueCache.Hits + after.ValueCache.Misses - before.ValueCache.Hits - before.ValueCache.Misses
		if !errors.Is(err, ErrDiskIndex) || reads != wantReads || after.WriteCommits != before.WriteCommits {
			t.Errorf("invalid allocator row: read %d values, wrote %d commits, returned %v", reads, after.WriteCommits-before.WriteCommits, err)
		}
	}
	oversized := make([]byte, 64<<10)
	put(diskRetiredBaseFloorKey, oversized)
	checkRefusal(1, func() error { return build(2) })
	put(diskRetiredBaseFloorKey, binary.BigEndian.AppendUint64(nil, 1))
	checkRefusal(1, func() error { return build(1) })
	if err := build(2); err != nil {
		t.Fatalf("corrected floor did not allow the same allocation: %v", err)
	}

	marker := diskKey(2, diskMarker)
	put(marker, oversized)
	checkRefusal(2, func() error { return build(2) }) // Only the floor and marker are read.
	checkRefusal(1, func() error { return RetireDiskBase(ctx, db, 2) })
	if _, err := OpenDiskIndex(ctx, db, 2, source, analyzer, nil); err != nil {
		t.Fatalf("refused retirement withdrew a sealed base: %v", err)
	}
	put(marker, nil)
	if err := RetireDiskBase(ctx, db, 2); err != nil {
		t.Fatalf("same-ID retirement after a marker repair: %v", err)
	}
	// Older completed retirements left just a one-byte marker.
	put(diskKey(3, diskMarker), []byte{1})
	if err := RetireDiskBase(ctx, db, 3); err != nil {
		t.Fatalf("could not retire an old terminal marker: %v", err)
	}
	checkRefusal(1, func() error { return build(3) })
}

func TestDiskBuildRetirementKeepsOneReservationAcrossReplacements(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	options := tarp.Options{IndexMode: tarp.IndexBTree, OpenValidation: tarp.Indexed}
	db, err := tarpstorage.OpenSearch(context.Background(), dir, options)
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
	reopened, err := tarpstorage.OpenExistingSearch(ctx, dir, options)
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
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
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
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{MaxRecordBytes: 256, TargetSegmentBytes: 512})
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

func TestDiskBuildBoundsPostingOperationsBeforeSeal(t *testing.T) {
	ctx, directory := t.Context(), t.TempDir()
	db, err := tarpstorage.OpenSearch(ctx, directory, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func(initial *tarpstorage.SearchDB) { _ = initial.Close() }(db)
	source, analyzer := diskTestSource(), NewScriptAwareAnalyzer()
	const count = 2 * diskBuildBatchOperations
	selectedKey := fmt.Sprintf("row:%04d", diskBuildBatchOperations)
	var documentCommits uint64
	documents := StaticDiskDocuments(func(yield func(DiskDocument, error) bool) {
		previous := db.Stats()
		for i := range count {
			key := fmt.Sprintf("row:%04d", i)
			text := Text("alder pine")
			if key == selectedKey {
				text = Text("alder foxtail")
			}
			if !yield(DiskDocument{Key: key, Document: text}, nil) {
				return
			}
			current := db.Stats()
			commits := current.WriteCommits - previous.WriteCommits
			records := current.WrittenRecords - previous.WrittenRecords
			if commits == 0 {
				continue
			}
			if records > commits*diskBuildBatchOperations {
				t.Fatalf("native rebuild flushed %d operations across %d commits", records, commits)
			}
			if documentCommits == 0 {
				if _, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil); !errors.Is(err, ErrDiskIndex) {
					t.Fatalf("partially flushed base opened before seal: %v", err)
				}
			}
			documentCommits += commits
			previous = current
		}
	})
	if err := BuildDiskBaseWithWorkspace(ctx, db, 1, source, documents, analyzer, nil); err != nil {
		t.Fatal(err)
	}
	if documentCommits < 2 {
		t.Fatalf("small postings accumulated without bounded flushes: %d commits", documentCommits)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := tarpstorage.OpenExistingSearch(ctx, directory, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	index, err := OpenDiskIndex(ctx, reopened, 1, source, analyzer, nil)
	if err != nil {
		t.Fatal(err)
	}
	if index.footer.LiveDocuments != count {
		t.Fatalf("reopened base contains %d documents, want %d", index.footer.LiveDocuments, count)
	}
	hits, _, err := index.Search(ctx, "foxtail", 2, nil, MatchOptions{}, false, Budget{})
	if err != nil || len(hits) != 1 || hits[0].ID != selectedKey {
		t.Fatalf("reopened base returned changed postings: %v, %v", hits, err)
	}
}

func TestDiskBuildIsolatesLargeRowBeforeFlush(t *testing.T) {
	ctx := t.Context()
	db, err := tarpstorage.OpenSearch(ctx, t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	batch := &diskBuildBatch{db: db, sizer: db.WriteBatchSizer()}
	smaller := bytes.Repeat([]byte{0x17}, 128<<10)
	if err := batch.put(ctx, []byte("before"), smaller, false); err != nil {
		t.Fatal(err)
	}
	large := bytes.Repeat([]byte{0x83}, diskBuildBatchBytes-(64<<10))
	if err := batch.put(ctx, []byte("large"), large, false); err != nil {
		t.Fatal(err)
	}
	if db.Stats().WrittenRecords != 1 || batch.batch.Len() != 1 {
		t.Fatal("large row was not isolated from the preceding batch")
	}
	if err := batch.put(ctx, []byte("after"), smaller, false); err != nil {
		t.Fatal(err)
	}
	if db.Stats().WrittenRecords != 2 || batch.batch.Len() != 1 {
		t.Fatal("the following row reused the oversized batch")
	}
	if err := batch.flush(); err != nil {
		t.Fatal(err)
	}
	loaded, err := db.GetContext(ctx, []byte("large"))
	if err != nil || !bytes.Equal(loaded, large) {
		t.Fatalf("isolated row did not survive flush: %v", err)
	}
}
