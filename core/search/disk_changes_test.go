package search

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

func TestDiskChangedPostingCapacityOnly(t *testing.T) {
	term := preparedTerm{term: "receipt"}
	term.fields[FieldKey] = preparedFieldTerm{frequency: 2, positions: []uint64{0, 3}}
	term.fields[FieldValue] = preparedFieldTerm{frequency: 1, positions: []uint64{5}}
	token := Token{Class: ClassWord, Term: term.term}
	const positions = 3
	charge := 256 + 64 + len(term.term) + 8*positions
	for _, tc := range []struct {
		name   string
		start  int
		budget Budget
		want   WorkKind
	}{
		{name: "at byte limit", start: diskQueryOverlayBytes - charge},
		{name: "position bytes exceed limit", start: diskQueryOverlayBytes - charge + 1, want: WorkDiskReadBytes},
		{name: "posting visits exceed limit", budget: Budget{MaxPostingVisits: 1}, want: WorkPostingVisits},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, capacityOnly := range []bool{false, true} {
				q := diskQuery{capacityOnly: capacityOnly, work: newWorkTracker(t.Context(), tc.budget)}
				q.overlay = diskQueryOverlay{terms: make(map[Token]*diskOverlayTerm), bytes: tc.start}
				err := q.addChangedPosting(1, ClassWord, term)
				if tc.want != "" {
					var exceeded *BudgetExceededError
					if !errors.As(err, &exceeded) || exceeded.Kind != tc.want {
						t.Fatalf("capacityOnly=%t: got %v, want budget %s", capacityOnly, err, tc.want)
					}
					continue
				}
				entry := q.overlay.terms[token]
				if err != nil || q.overlay.bytes != diskQueryOverlayBytes || q.capacity.Postings != 2 || q.capacity.Positions != positions ||
					q.work.stats.PostingVisits != 2 || entry.df[FieldKey] != 1 || entry.df[FieldValue] != 1 ||
					(len(entry.postings) == 0) != capacityOnly {
					t.Fatalf("capacityOnly=%t: capacity=%+v, bytes=%d, entry=%+v, err=%v", capacityOnly, q.capacity, q.overlay.bytes, entry, err)
				}
			}
		})
	}
}

func BenchmarkDiskChangedDocumentOverlay(b *testing.B) {
	const key = "bench:receipt:0123456789abcdef:steady:4324"
	doc := DiskDocument{Key: key, Document: Fields{{FieldKey, key}, {FieldValue, "receipt-bench"}}}
	idx := NewInvertedIndex[string, Document](NewScriptAwareAnalyzer(), nil, strings.Compare, WithPositions())
	prepared, _, err := idx.Prepare(doc.Document)
	if err != nil {
		b.Fatal(err)
	}
	for _, name := range []string{"postings", "capacity"} {
		b.Run(name, func(b *testing.B) {
			ctx := b.Context()
			b.ReportAllocs()
			for b.Loop() {
				q := diskQuery{capacityOnly: name == "capacity", work: newWorkTracker(ctx, Budget{})}
				if err := q.addChangedDocument(1, doc, prepared); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestDiskSearchChangedPostimagesMatchDirectIndex(t *testing.T) {
	ctx := t.Context()
	source := diskTestSource()
	now := source.Watermark.Add(time.Second)
	base := []DiskDocument{
		{Key: "a/drop", Document: Fields{{FieldKey, "engine"}, {FieldValue, "wrong language"}}},
		{Key: "a/expiry", Document: Text("danger expired engine"), Expiration: now},
		{Key: "a/rename", Document: Text("lantern dangerous"), Version: []byte{4}},
		{Key: "a/renew", Document: Text("lantern engine"), Expiration: now},
		{Key: "b/base", Document: Fields{{FieldValue, "lantern engine engine"}, {FieldValue, "Tokyo"}}},
		{Key: "b/ttl", Document: Text("lantern nuisance"), Expiration: now},
	}
	changes := []DiskDocument{
		{Key: "a/drop"},
		{Key: "a/expiry", Document: Text("still born expired engine"), Expiration: now},
		{Key: "a/rename", Document: Fields{{FieldKey, "lantern search"}, {FieldValue, "stable engine lantern"}}, Version: []byte{5}},
		{Key: "a/renew", Document: Text("lantern engine"), Expiration: now.Add(time.Hour)},
		{Key: "c/new", Document: Fields{{FieldValue, "lantern engineering 東京駅"}, {FieldValue, "lantern engine"}}},
		{Key: "c/sole", Document: Text("unique newful"), Expiration: now.Add(time.Hour)},
	}
	current := []DiskDocument{changes[2], changes[3], base[4], changes[4], changes[5]}
	analyzer := NewScriptAwareAnalyzer()
	options := []IndexOption{WithPositions(), WithIndexClock(func() time.Time { return now })}
	ram := NewInvertedIndex[string, Document](analyzer, nil, strings.Compare, options...)
	for _, doc := range current {
		if err := ram.IndexWithExpiration(doc.Key, doc.Document, doc.Expiration); err != nil {
			t.Fatal(err)
		}
	}
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(base), analyzer, options...); err != nil {
		t.Fatal(err)
	}
	index, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil, options...)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query  string
		opts   MatchOptions
		phrase bool
	}{
		{query: "lantern engine"},
		{query: "lantern engine", opts: MatchOptions{Mode: MatchAll}},
		{query: "lantern engine", phrase: true},
		{query: "engin", opts: MatchOptions{PrefixTerms: true}},
		{query: "enginer", opts: MatchOptions{Fuzziness: 1}},
		{query: "engine newful", opts: MatchOptions{Mode: MatchMinShould, MinShouldMatch: 1}},
		{query: "newful"},
		{query: "東京駅", phrase: true},
		{query: "dang", opts: MatchOptions{PrefixTerms: true}},
	} {
		for _, accept := range []func(string) bool{nil, func(key string) bool { return !strings.HasPrefix(key, "a/") }} {
			var want []Result[string]
			if tc.phrase {
				want, _, err = ram.SearchPhraseTopKContextAt(ctx, tc.query, 4, accept, Budget{}, now)
			} else {
				want, _, err = ram.SearchMatchTopKContextAt(ctx, tc.query, 4, accept, tc.opts, Budget{}, now)
			}
			if err != nil {
				t.Fatal(err)
			}
			got, stats, err := index.SearchPrefixAtWithWorkspace(ctx, tc.query, "", 4, accept, tc.opts, tc.phrase, Budget{}, now, diskTestDocuments(changes), func(uint64) error { return nil })
			if err != nil || len(got) != len(want) || stats.ChangeVisits != int64(len(changes)) {
				t.Fatalf("query %q: got %v, %v, changed %d; want %v", tc.query, got, err, stats.ChangeVisits, want)
			}
			for i := range want {
				if got[i].ID != want[i].ID || math.Float64bits(got[i].Score) != math.Float64bits(want[i].Score) {
					t.Fatalf("query %q: got %v, want %v", tc.query, got, want)
				}
			}
		}
	}
	got, _, err := index.SearchAtWithChanges(ctx, "engine", 4, nil, MatchOptions{}, false, Budget{MaxChangeVisits: 1}, now, diskTestDocuments(changes))
	if got != nil || !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("change budget returned %v, %v", got, err)
	}
	duplicated := []DiskDocument{changes[0], changes[0]}
	got, _, err = index.SearchAtWithChanges(ctx, "engine", 4, nil, MatchOptions{}, false, Budget{}, now, diskTestDocuments(duplicated))
	if got != nil || !errors.Is(err, ErrDiskIndex) {
		t.Fatalf("duplicated change returned %v, %v", got, err)
	}
}

func TestDiskChangedPositionBackingTransfersIntoOverlay(t *testing.T) {
	ctx := t.Context()
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	source := diskTestSource()
	analyzer := NewScriptAwareAnalyzer()
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(nil), analyzer, WithPositions()); err != nil {
		t.Fatal(err)
	}
	index, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil, WithPositions())
	if err != nil {
		t.Fatal(err)
	}
	snap, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = snap.Close() })
	q := diskQuery{index: index, snap: snap, work: newWorkTracker(ctx, Budget{}), now: source.Watermark}
	var beforePositions, atTransfer, afterPreparation uint64
	q.reserveWorkspace = func(n uint64) error {
		switch {
		case q.overlay.bytes != 0 && q.preparedBytes == 0:
			afterPreparation = n
		case q.overlay.bytes != 0 && q.overlay.positionBytes == 0:
			beforePositions = n
		case q.overlay.positionBytes != 0 && atTransfer == 0:
			atTransfer = n
		}
		return nil
	}
	const count = 4096
	if err := q.applyChanges(diskTestDocuments([]DiskDocument{{Key: "changed", Document: Text(strings.Repeat("a ", count))}})); err != nil {
		t.Fatal(err)
	}
	entry := q.overlay.terms[Token{Class: ClassWord, Term: "a"}]
	if entry == nil || len(entry.postings) != 1 || entry.postings[0].overlay == nil || len(entry.postings[0].overlay[FieldDefault]) != count {
		t.Fatal("prepared positions did not reach the overlay")
	}
	if err := q.admitWorkspace(0); err != nil {
		t.Fatal(err)
	}
	if atTransfer == 0 || atTransfer != beforePositions || afterPreparation == 0 || afterPreparation >= atTransfer {
		t.Fatalf("position ownership was duplicated or preparation outlived its use: before=%d transfer=%d after=%d",
			beforePositions, atTransfer, afterPreparation)
	}
}
