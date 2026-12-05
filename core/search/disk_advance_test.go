package search

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/tarp"
)

func TestAdvanceDiskBasePublishesOneCompleteCut(t *testing.T) {
	ctx := t.Context()
	source := diskTestSource()
	deadline := source.Watermark.Add(time.Second)
	docs := []DiskDocument{
		{Key: "a", Document: Text("engine soleword"), Version: []byte{1}},
		{Key: "b", Document: Text(strings.Repeat("engine ", 1050) + "lantern"), Version: []byte{2}},
		{Key: "c", Document: Text("expiry engine"), Expiration: deadline},
	}
	for i := range 270 {
		docs = append(docs, DiskDocument{Key: fmt.Sprintf("shared/%04d", i), Document: Text("engine lantern")})
	}
	docs = append(docs, DiskDocument{Key: "unrelated", Document: Text("unrelated")})
	changes := []DiskDocument{
		{Key: "a"},
		{Key: "b", Document: Text("newword engine"), Version: []byte{3}},
		{Key: "shared/0253", Document: Text("restart engine"), Version: []byte{4}},
		{Key: "z", Document: Text(strings.Repeat("fresh ", 1050) + "engine"), Expiration: deadline.Add(time.Hour), Version: []byte{5}},
	}
	dir := t.TempDir()
	db, err := tarp.Open(dir, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	analyzer := NewScriptAwareAnalyzer()
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(docs), analyzer, WithPositions()); err != nil {
		t.Fatal(err)
	}
	old, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil, WithPositions())
	if err != nil {
		t.Fatal(err)
	}
	next := source
	next.Sequence++
	next.Digest[0] = 1
	next.Watermark = deadline
	cases := []struct {
		query  string
		opts   MatchOptions
		phrase bool
	}{
		{"engine lantern", MatchOptions{}, false},
		{"engine", MatchOptions{}, false},
		{"soleword expiry", MatchOptions{}, false},
		{"fresh engine", MatchOptions{}, true},
		{"eng", MatchOptions{PrefixTerms: true}, false},
		{"restarts", MatchOptions{Fuzziness: 1}, false},
	}
	want := make([][]Result[string], len(cases))
	for i, tc := range cases {
		want[i], _, err = old.SearchAtWithChanges(ctx, tc.query, 6, nil, tc.opts, tc.phrase, Budget{}, deadline, diskTestDocuments(changes))
		if err != nil {
			t.Fatal(err)
		}
	}
	beforeCommits := db.Stats().WriteCommits
	if _, err = old.AdvanceDiskBase(ctx, next, diskTestDocuments(changes), Budget{MaxChangeVisits: 1}); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("bounded advancement returned %v", err)
	}
	if db.Stats().WriteCommits != beforeCommits {
		t.Fatal("rejected advancement committed rows")
	}
	prior, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := old.AdvanceDiskBaseWithWorkspace(ctx, next, diskTestDocuments(changes), Budget{})
	if err != nil {
		t.Fatal(err)
	}
	if !sameDiskSource(sealed.Source(), next) || db.Stats().WriteCommits != beforeCommits+1 {
		t.Fatal("successful advancement must publish one matching commit")
	}
	if sealed.footer.Records+2 != db.Stats().LiveKeys {
		t.Fatalf("footer rows %d, live Tarp rows %d", sealed.footer.Records, db.Stats().LiveKeys)
	}
	oldVersion, err := prior.Get(diskKey(1, diskFooterRow))
	if err != nil || !bytes.Equal(oldVersion, old.seal) {
		t.Fatalf("old snapshot lost prior footer: %v", err)
	}
	if _, err := prior.Get(diskKey(1, diskDocIDRow, uint64(1))); err != nil {
		t.Fatalf("pinned old view lost removed Vertex: %v", err)
	}
	if err := prior.Close(); err != nil {
		t.Fatal(err)
	}
	key := diskKey(1, diskDocIDRow, uint64(1))
	if _, err := db.Get(key); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("removed Vertex remained visible: %v", err)
	}
	if _, _, err := old.Search(ctx, "engine", 4, nil, MatchOptions{}, false, Budget{}); !errors.Is(err, ErrDiskIndex) {
		t.Fatalf("superseded handle returned %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = tarp.Open(dir, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sealed, err = OpenDiskIndex(ctx, db, 1, next, analyzer, nil, WithPositions())
	if err != nil {
		t.Fatal(err)
	}
	for i, tc := range cases {
		got, stats, err := sealed.SearchAt(ctx, tc.query, 6, nil, tc.opts, tc.phrase, Budget{}, deadline)
		if err != nil || len(got) != len(want[i]) || stats.ChangeVisits != 0 || stats.ExpirationVisits != 0 {
			t.Fatalf("%q reopened materialization = %v, %v; want %v", tc.query, got, err, want[i])
		}
		for j := range got {
			if got[j].ID != want[i][j].ID || math.Float64bits(got[j].Score) != math.Float64bits(want[i][j].Score) {
				t.Fatalf("%q reopened materialization = %v; want %v", tc.query, got, want[i])
			}
		}
	}
	beforeCommits = db.Stats().WriteCommits
	unchanged, err := sealed.AdvanceDiskBaseWithWorkspace(ctx, next, diskTestDocuments(nil), Budget{})
	if err != nil || unchanged != sealed || db.Stats().WriteCommits != beforeCommits {
		t.Fatalf("unchanged source emitted a disk commit: %v", err)
	}
	reapedSource := next
	reapedSource.Watermark = deadline.Add(time.Hour)
	reaped, err := sealed.AdvanceDiskBaseWithWorkspace(ctx, reapedSource, nil, Budget{})
	if err != nil {
		t.Fatal(err)
	}
	if !reaped.NextDeadline().IsZero() || reaped.footer.Records+2 != db.Stats().LiveKeys {
		t.Fatal("TTL-only materialization must erase only the due document and its rows")
	}
	materialized, err := reaped.InspectAtWithChanges(ctx, reapedSource.Watermark, nil)
	if err != nil || materialized.ExpirationQueueEntries != 0 || materialized.ExpiredDocuments != 0 ||
		materialized.Documents != len(docs)-2 || materialized.PhysicalDocuments != materialized.Documents ||
		materialized.RetainedOrdinals != len(docs)+3 {
		t.Fatalf("index after TTL-only materialization = %+v, %v", materialized, err)
	}
	got, stats, err := reaped.Search(ctx, "fresh engine", 6, nil, MatchOptions{}, true, Budget{})
	if err != nil || len(got) != 0 || stats.ExpirationVisits != 0 {
		t.Fatalf("TTL-only materialized results = %v, statistics = %+v, error = %v", got, stats, err)
	}

}

func TestAdvanceDiskBaseWorkspaceChargesPlanAndBatchTogether(t *testing.T) {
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
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(nil), analyzer, WithPositions()); err != nil {
		t.Fatal(err)
	}
	old, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil, WithPositions())
	if err != nil {
		t.Fatal(err)
	}
	var docs []DiskDocument
	for i := range 32 {
		// Long keys dominate the plan and the copied batch without relying
		// on large analyzer or posting-block scratch to cause refusal.
		key := fmt.Sprintf("doc:%02d:%s", i, strings.Repeat("a", 1024))
		docs = append(docs, DiskDocument{Key: key, Document: Text("alpha beta")})
	}
	next := source
	next.Sequence++
	next.Digest[0]++
	commits := db.Stats().WriteCommits
	const low = 704 << 10
	refused := errors.New("advance workspace exhausted")
	var exhaustedAfterChanges bool
	changesVisited := false
	changes := func(yield func(DiskDocument, error) bool) {
		diskTestDocuments(docs)(yield)
		changesVisited = true
	}
	if _, err := old.advanceDiskBase(ctx, next, changes, Budget{}, func(bytes uint64) error {
		if bytes > low {
			exhaustedAfterChanges = changesVisited
			return refused
		}
		return nil
	}); !errors.Is(err, refused) || !exhaustedAfterChanges || db.Stats().WriteCommits != commits {
		t.Fatalf("shared refusal did not stop publication after preparation: after=%t, err=%v", exhaustedAfterChanges, err)
	}
	if _, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil, WithPositions()); err != nil {
		t.Fatalf("refusal changed the old footer: %v", err)
	}

	var last, peak uint64
	got, err := old.advanceDiskBase(ctx, next, diskTestDocuments(docs), Budget{}, func(bytes uint64) error {
		last, peak = bytes, max(peak, bytes)
		if bytes > 2*low {
			return refused
		}
		return nil
	})
	if err != nil || got == nil || db.Stats().WriteCommits != commits+1 || !sameDiskSource(got.Source(), next) {
		t.Fatalf("retry did not publish the same cut atomically: %v", err)
	}
	if last == 0 || last > low || peak <= low {
		t.Fatalf("batch alone should fit after releasing the plan: last=%d peak=%d limit=%d", last, peak, low)
	}
	hits, _, err := got.Search(ctx, "alpha beta", 2, nil, MatchOptions{}, true, Budget{})
	if err != nil || len(hits) != 2 || hits[0].ID != docs[0].Key || hits[1].ID != docs[1].Key {
		t.Fatalf("retried phrase ranking = %v, %v", hits, err)
	}
}

func TestAdvanceDiskBaseWorkspaceChargesPostingRewrite(t *testing.T) {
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
	thick := strings.Repeat("b ", 62)
	// "a" has room for one more document; "b" is already at its size split.
	// Single-rune words keep auxiliary grams from dominating the quote.
	const thickDocs = 227
	docs := make([]DiskDocument, diskPostingBlockDocs-1)
	for i := range docs {
		text := "a"
		if i < thickDocs {
			text = thick + text
		}
		docs[i] = DiskDocument{Key: fmt.Sprintf("doc%03d", i), Document: Text(text)}
	}
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(docs), analyzer, WithPositions()); err != nil {
		t.Fatal(err)
	}
	old, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil, WithPositions())
	if err != nil {
		t.Fatal(err)
	}
	prior, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := prior.Close(); err != nil {
			t.Error(err)
		}
	})
	next := source
	next.Sequence++
	next.Digest[0]++
	const anchors = diskPositionChunk + 3
	const wideFirstPosition = 128
	docs = []DiskDocument{
		{Key: "added:a", Document: Text(strings.Repeat("a ", anchors) + "m " + thick)},
		{Key: "added:b", Document: Text("a d m " + strings.Repeat("d ", wideFirstPosition-3) + strings.Repeat("b ", diskInlinePositions))},
	}
	want, _, err := old.SearchAtWithChanges(ctx, "a m", 2, nil, MatchOptions{}, true, Budget{}, next.Watermark, diskTestDocuments(docs))
	if err != nil || len(want) != 1 || want[0].ID != docs[0].Key {
		t.Fatalf("source overlay phrase = %v/%v", want, err)
	}

	advance := func(limit uint64) (*DiskIndex, uint64, error) {
		t.Helper()
		planning := false
		changes := func(yield func(DiskDocument, error) bool) {
			diskTestDocuments(docs)(yield)
			planning = true
		}
		var peak uint64
		idx, err := old.advanceDiskBase(ctx, next, changes, Budget{}, func(required uint64) error {
			if planning {
				peak = max(peak, required)
				if required > limit {
					return ErrPreparationScratch
				}
			}
			return nil
		})
		return idx, peak, err
	}
	const low = 192 << 10
	commits := db.Stats().WriteCommits
	if idx, peak, err := advance(low); idx != nil || !errors.Is(err, ErrPreparationScratch) || db.Stats().WriteCommits != commits {
		t.Fatalf("posting rewrite escaped the workspace: peak=%d err=%v commits=%d want=%d", peak, err, db.Stats().WriteCommits, commits)
	}
	footerKey := diskKey(1, diskFooterRow)
	if seal, err := db.Get(footerKey); err != nil || !bytes.Equal(seal, old.seal) {
		t.Fatalf("refusal changed the selected footer: %v", err)
	}
	idx, _, err := advance(2 * low)
	if err != nil || idx == nil || db.Stats().WriteCommits != commits+1 || !sameDiskSource(idx.Source(), next) {
		t.Fatalf("same suffix did not commit on retry: %v", err)
	}
	if seal, err := prior.Get(footerKey); err != nil || !bytes.Equal(seal, old.seal) {
		t.Fatalf("retry changed the pinned footer: %v", err)
	}
	hits, _, err := idx.Search(ctx, "a m", 2, nil, MatchOptions{}, true, Budget{})
	if err != nil || len(hits) != 1 || hits[0].ID != want[0].ID || math.Float64bits(hits[0].Score) != math.Float64bits(want[0].Score) {
		t.Fatalf("retried phrase ranking = %v/%v; want %v", hits, err, want)
	}

	snap, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := snap.Close(); err != nil {
			t.Error(err)
		}
	})
	const addedID = uint64(diskPostingBlockDocs)
	for offset := 0; offset < anchors; offset += diskPositionChunk {
		key := diskKey(1, diskPositionRow, uint8(ClassWord), "a", addedID, uint8(FieldDefault), uint64(offset/diskPositionChunk))
		value, err := snap.Get(key)
		want := appendDiskNumber(nil, uint64(offset))
		want = append(want, bytes.Repeat([]byte{1}, min(anchors-offset, diskPositionChunk)-1)...)
		if err != nil || !bytes.Equal(value, want) {
			t.Fatalf("position chunk at %d changed: %v", offset, err)
		}
	}
	// This count fits inline, but the first position needs two bytes.
	wide, err := snap.Get(diskKey(1, diskPositionRow, uint8(ClassWord), "b", addedID+1, uint8(FieldDefault), uint64(0)))
	packed := appendDiskNumber(nil, wideFirstPosition)
	packed = append(packed, bytes.Repeat([]byte{1}, diskInlinePositions-1)...)
	if err != nil || !bytes.Equal(wide, packed) {
		t.Fatalf("wide-gap position row changed: %v", err)
	}
	for _, tc := range []struct {
		term         string
		first, count uint64
	}{
		{"a", 1, diskPostingBlockDocs}, {"a", addedID + 1, 1},
		{"b", 1, thickDocs}, {"b", addedID, 2},
	} {
		row, err := snap.Get(diskKey(1, diskPostingRow, uint8(ClassWord), tc.term, tc.first))
		if err != nil {
			t.Fatal(err)
		}
		want := appendDiskNumber(nil, tc.count)
		var previous uint64
		for id := tc.first; id < tc.first+tc.count; id++ {
			value, err := snap.Get(diskKey(1, diskForwardRow, id, uint8(ClassWord), tc.term))
			if err != nil {
				t.Fatal(err)
			}
			want = append(appendDiskNumber(want, id-previous), value...)
			previous = id
		}
		if !bytes.Equal(row, want) {
			t.Fatalf("rewritten %q block at %d changed bytes or split point", tc.term, tc.first)
		}
	}
}

func TestAdvanceDiskBaseAdmitsExistingPostingAndForwardRows(t *testing.T) {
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
	docs := make([]DiskDocument, diskPostingBlockDocs+4)
	text := Text(strings.Repeat("b ", 62))
	for i := range docs {
		docs[i] = DiskDocument{Key: fmt.Sprintf("doc%03d", i), Document: text}
	}
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(docs), analyzer, WithPositions()); err != nil {
		t.Fatal(err)
	}
	old, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil, WithPositions())
	if err != nil {
		t.Fatal(err)
	}
	prior, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := prior.Close(); err != nil {
			t.Error(err)
		}
	})
	limit := func(bytes uint64) func(uint64) error {
		return func(required uint64) error {
			if required > bytes {
				return ErrPreparationScratch
			}
			return nil
		}
	}
	plan := func(t *testing.T, bytes uint64) *diskAdvancePlan {
		return &diskAdvancePlan{
			query:  &diskQuery{index: old, snap: prior, work: newWorkTracker(t.Context(), Budget{}), reserveWorkspace: limit(bytes)},
			footer: old.footer, rows: make(map[string]diskAdvanceRow), terms: make(map[Token]*diskTermRewrite),
		}
	}
	token := Token{Class: ClassWord, Term: "b"}
	t.Run("Predecessor", func(t *testing.T) {
		p := plan(t, 20<<10)
		block, err := p.rawBlock(token, p.term(token), 100)
		if block != nil || !errors.Is(err, ErrPreparationScratch) || p.query.work.stats.DiskReadBytes != 0 {
			t.Fatalf("predecessor reached the DATA read before refusal: work=%d err=%v", p.query.work.stats.DiskReadBytes, err)
		}
	})
	t.Run("Forward", func(t *testing.T) {
		p := plan(t, 512)
		if _, err := p.query.document(1, ""); err != nil {
			t.Fatal(err)
		}
		before := p.query.work.stats.DiskReadBytes
		err := p.removeDocument(1)
		if !errors.Is(err, ErrPreparationScratch) || len(p.rows) != 2 || p.query.work.stats.DiskReadBytes != 2*before {
			t.Fatalf("forward DATA materialized beyond the document lookup: work=%d want=%d err=%v",
				p.query.work.stats.DiskReadBytes, 2*before, err)
		}
	})

	next := source
	next.Sequence++
	next.Digest[0]++
	changes := diskTestDocuments([]DiskDocument{
		{Key: docs[0].Key, Document: Text("a m b")},
		{Key: "new", Document: Text("a d m")},
	})
	want, _, err := old.SearchAtWithChanges(ctx, "a m", 2, nil, MatchOptions{}, true, Budget{}, next.Watermark, changes)
	if err != nil || len(want) != 1 || want[0].ID != docs[0].Key {
		t.Fatalf("source overlay phrase = %v/%v", want, err)
	}
	postingKey := func(id uint64) []byte { return diskKey(1, diskPostingRow, uint8(token.Class), token.Term, id) }
	original, err := prior.Get(postingKey(1))
	if err != nil {
		t.Fatal(err)
	}
	commits := db.Stats().WriteCommits
	if got, err := old.advanceDiskBase(ctx, next, changes, Budget{}, limit(24<<10)); got != nil ||
		!errors.Is(err, ErrPreparationScratch) || db.Stats().WriteCommits != commits {
		t.Fatalf("refusal published the derived suffix: %v", err)
	}
	footerKey := diskKey(1, diskFooterRow)
	if seal, err := db.Get(footerKey); err != nil || !bytes.Equal(seal, old.seal) {
		t.Fatalf("refusal changed the live footer: %v", err)
	}
	idx, err := old.AdvanceDiskBaseWithWorkspace(ctx, next, changes, Budget{})
	if err != nil || idx == nil || !sameDiskSource(idx.Source(), next) || db.Stats().WriteCommits != commits+1 {
		t.Fatalf("retry did not publish the same suffix: %v", err)
	}
	if seal, err := prior.Get(footerKey); err != nil || !bytes.Equal(seal, old.seal) {
		t.Fatalf("retry changed the pinned footer: %v", err)
	}
	if row, err := prior.Get(postingKey(1)); err != nil || !bytes.Equal(row, original) {
		t.Fatalf("retry invalidated the pinned posting: %v", err)
	}
	if _, err := db.Get(diskKey(1, diskForwardRow, uint64(1), uint8(token.Class), token.Term)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("retired forward row remained after retry: %v", err)
	}
	// Removing the first ID changes only the count and the next absolute ID.
	d := diskDecoder{data: original}
	count := d.number()
	d.number()
	decodeDiskPosting(&d)
	d.number()
	remaining := appendDiskNumber(appendDiskNumber(nil, count-1), 2)
	remaining = append(remaining, d.data...)
	if row, err := db.Get(postingKey(2)); err != nil || !bytes.Equal(row, remaining) {
		t.Fatalf("retry changed the remaining posting/position bytes: %v", err)
	}
	got, _, err := idx.Search(ctx, "a m", 2, nil, MatchOptions{}, true, Budget{})
	if err != nil || len(got) != 1 || got[0].ID != want[0].ID || math.Float64bits(got[0].Score) != math.Float64bits(want[0].Score) {
		t.Fatalf("retried phrase ranking = %v/%v; want %v", got, err, want)
	}
}

func TestAdvanceDiskBaseBoundsSharedPostingBlockMemory(t *testing.T) {
	ctx := t.Context()
	db, err := tarp.Open(t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source := diskTestSource()
	analyzer := NewAnalyzer(nil, UnicodeTokenizer{}, nil)
	// Every term occupies one full block. Updating one document must fit the
	// bounded plan even when those unrelated blocks cannot all fit in memory.
	terms := make([]string, 96)
	for i := range terms {
		terms[i] = fmt.Sprintf("term%03d", i)
	}
	shared := strings.Join(terms, " ")
	docs := make([]DiskDocument, diskPostingBlockDocs)
	for i := range docs {
		docs[i] = DiskDocument{Key: fmt.Sprintf("doc%03d", i), Document: Text(shared)}
	}
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(docs), analyzer, WithPositions()); err != nil {
		t.Fatal(err)
	}
	idx, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil, WithPositions())
	if err != nil {
		t.Fatal(err)
	}
	next := source
	next.Sequence++
	next.Digest[0]++
	changes := []DiskDocument{{Key: docs[0].Key, Document: Text(shared + " changed")}}
	commits := db.Stats().WriteCommits
	updated, err := idx.AdvanceDiskBaseWithWorkspace(ctx, next, diskTestDocuments(changes), Budget{})
	if err != nil {
		t.Fatal(err)
	}
	if !sameDiskSource(updated.Source(), next) || updated.BaseID() != idx.BaseID() || db.Stats().WriteCommits != commits+1 {
		t.Fatal("shared postings did not advance in a single commit")
	}
	hits, _, err := updated.Search(ctx, "changed", 2, nil, MatchOptions{}, false, Budget{})
	if err != nil || len(hits) != 1 || hits[0].ID != docs[0].Key {
		t.Fatalf("search for changed document returned %v, %v", hits, err)
	}
}

func TestAdvanceDiskBaseStreamsForwardDeletes(t *testing.T) {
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
	source := diskTestSource()
	analyzer := NewAnalyzer(nil, WhitespaceTokenizer{}, nil)
	terms := make([]string, 56)
	for i := range terms {
		terms[i] = fmt.Sprintf("word%02d", i)
	}
	shared := strings.Join(terms, " ")
	docs := make([]DiskDocument, 420)
	changes := make([]DiskDocument, len(docs))
	for i := range docs {
		key := fmt.Sprintf("doc%03d", i)
		docs[i] = DiskDocument{Key: key, Document: Text(shared + " old")}
		changes[i] = DiskDocument{Key: key, Document: Text(shared + " new")}
	}
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(docs), analyzer); err != nil {
		t.Fatal(err)
	}
	idx, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil)
	if err != nil {
		t.Fatal(err)
	}
	next := source
	next.Sequence++
	next.Digest[0]++
	commits := db.Stats().WriteCommits
	advanced, err := idx.AdvanceDiskBase(ctx, next, diskTestDocuments(changes), Budget{})
	if err != nil {
		t.Fatal(err)
	}
	if advanced.BaseID() != idx.BaseID() || !sameDiskSource(advanced.Source(), next) || db.Stats().WriteCommits != commits+1 {
		t.Fatal("expected one atomic advancement of the selected base")
	}
	snap, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := snap.Close(); err != nil {
			t.Error(err)
		}
	})
	oldRows, newRows := 0, 0
	prefix := diskKey(idx.BaseID(), diskForwardRow)
	for row, err := range diskRange(ctx, snap, prefix) {
		if err != nil {
			t.Fatal(err)
		}
		id := binary.BigEndian.Uint64(row.Key[len(prefix):])
		if id <= uint64(len(docs)) {
			oldRows++
		} else {
			newRows++
		}
	}
	if oldRows != 0 || newRows != len(docs)*(len(terms)+1) {
		t.Fatalf("forward rows on the published cut: %d old, %d new", oldRows, newRows)
	}
}

func TestAdvanceNewForwardRowsOrderAndBudget(t *testing.T) {
	// Include all tuple components that can distinguish two forward rows.
	// The NUL extension comes immediately after its exact term.
	terms := map[Token]*diskOverlayTerm{
		{Term: "a", Class: ClassGram}:     {postings: []diskPosting{{id: 1}, {id: 257}}},
		{Term: "a\x00", Class: ClassWord}: {postings: []diskPosting{{id: 1}}},
		{Term: "a", Class: ClassWord}:     {postings: []diskPosting{{id: 1}, {id: 256}}},
	}
	p := diskAdvancePlan{query: &diskQuery{overlay: diskQueryOverlay{terms: terms}}, footer: diskFooter{Base: 7}}
	type row struct{ key, value []byte }
	var want []row
	for tok, term := range terms {
		for i := range term.postings {
			posting := &term.postings[i]
			posting.frequency[FieldValue] = 1
			posting.positions[FieldValue] = 1
			posting.inline[FieldValue] = []byte{byte(posting.id)}
			want = append(want, row{diskKey(7, diskForwardRow, posting.id, uint8(tok.Class), tok.Term), encodeDiskPosting(nil, *posting)})
		}
	}
	slices.SortFunc(want, func(a, b row) int { return bytes.Compare(a.key, b.key) })
	var i int
	for change, err := range p.newForwardRows() {
		if err != nil || i >= len(want) || change.remove || !bytes.Equal(change.key, want[i].key) || !bytes.Equal(change.value, want[i].value) {
			t.Fatalf("forward row %d = %+v, %v", i, change, err)
		}
		i++
	}
	if i != len(want) {
		t.Fatalf("emitted %d forward rows, want %d", i, len(want))
	}
	// The reference index fits exactly. Its first encoded row must also fit
	// before the publisher can use it in a batch.
	p.bytes = diskBuildBatchBytes - 32*len(want)
	for change, err := range p.newForwardRows() {
		if !errors.Is(err, ErrBudgetExceeded) || change.key != nil {
			t.Fatalf("expected working-row budget refusal, got %+v, %v", change, err)
		}
		return
	}
	t.Fatal("missing forward row budget refusal")
}
