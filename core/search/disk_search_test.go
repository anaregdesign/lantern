package search

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

func TestDiskSearchMatchesReopenedRAMOracle(t *testing.T) {
	ctx := t.Context()
	source := DiskSource{Store: "node1", Corpus: "test", Fingerprint: "analyzer+scorer/v1", Epoch: 3, Sequence: 7, Watermark: time.Unix(100, 0).UTC()}
	analyzer := NewScriptAwareAnalyzer()
	scorer := FieldWeighted{Base: ClassWeighted{GramWeight: DefaultGramWeight}, KeyWeight: DefaultKeyFieldWeight}
	inputs := []DiskDocument{
		{Key: "a/expired", Document: Text("lantern storage"), Expiration: source.Watermark},
		{Key: "a/near", Document: Fields{{FieldKey, "lantern graph"}, {FieldValue, "lantern storage engine lantern"}}},
		{Key: "b/far", Document: Fields{{FieldKey, "lantern"}, {FieldValue, "lantern durable portable storage"}}},
		{Key: "b/long", Document: Fields{{FieldValue, strings.Repeat("harbor ", 2050) + "storage"}}},
		{Key: "b/renewed", Document: Text("storage lantern"), Expiration: source.Watermark.Add(time.Minute)},
		{Key: "b/split", Document: Fields{{FieldValue, "lantern"}, {FieldValue, "storage"}}},
		{Key: "c/japanese", Document: Text("東京駅周辺の検索 東京駅"), Version: []byte{0, 1, 2}},
		{Key: "c/japanese2", Document: Text("東京の駅を検索")},
		{Key: "c/term", Document: Text("language storage harbour")},
	}
	for i := range 520 {
		inputs = append(inputs, DiskDocument{Key: fmt.Sprintf("bulk/%04d", i), Document: Text("lantern bulk storage engine graph")})
	}
	// Build input is an ordered key stream. Some document IDs deliberately do
	// not become postings or share a field instance with a matching term.
	sorted := append([]DiskDocument(nil), inputs[:6]...)
	sorted = append(sorted, inputs[9:]...)
	sorted = append(sorted, inputs[6:9]...)
	ram := NewInvertedIndex[string, Document](analyzer, scorer, strings.Compare, WithPositions(), WithIndexClock(func() time.Time { return source.Watermark }))
	for _, input := range sorted {
		prepared, _, err := ram.Prepare(input.Document)
		if err != nil {
			t.Fatal(err)
		}
		if expirationLiveAt(input.Expiration, source.Watermark) {
			if err := ram.IndexPreparedWithExpiration(input.Key, prepared, input.Expiration); err != nil {
				t.Fatal(err)
			}
		}
	}
	dir := t.TempDir()
	db, err := tarpstorage.OpenSearch(context.Background(), dir, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(sorted), analyzer, WithPositions()); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = tarpstorage.OpenSearch(context.Background(), dir, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	disk, err := OpenDiskIndex(ctx, db, 1, source, analyzer, scorer, WithPositions())
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		query  string
		mode   MatchOptions
		phrase bool
	}{
		{query: "lantern storage"},
		{query: "lantern storage nonce", mode: MatchOptions{Mode: MatchAll}},
		{query: "lantern storage", mode: MatchOptions{Mode: MatchAll}},
		{query: "lantern storage nonce", mode: MatchOptions{Mode: MatchMinShould, MinShouldMatch: 2}},
		{query: "lan storage", mode: MatchOptions{PrefixTerms: true}},
		{query: "lantarn storage", mode: MatchOptions{Fuzziness: 1}},
		{query: "lantaren storage", mode: MatchOptions{Fuzziness: 2, PrefixTerms: true}},
		{query: "lantern storage", phrase: true},
		{query: "harbor harbor", phrase: true},
		{query: "harbor storage", phrase: true},
		{query: "東京駅", phrase: true},
		{query: "東京駅", mode: MatchOptions{PrefixTerms: true, Fuzziness: 2}},
		{query: "ＡＲ ar", mode: MatchOptions{PrefixTerms: true}},
		{query: "ＡＲ ar"},
		{query: "unknown_word"},
	}
	filtered := func(key string) bool { return !strings.HasPrefix(key, "a/") && !strings.HasPrefix(key, "bulk/") }
	for i, tc := range cases {
		t.Run(fmt.Sprintf("%d-%s", i, tc.query), func(t *testing.T) {
			for _, accept := range []func(string) bool{nil, filtered} {
				var want []Result[string]
				var err error
				if tc.phrase {
					want, _, err = ram.SearchPhraseTopKContextAt(ctx, tc.query, 8, accept, Budget{}, source.Watermark)
				} else {
					want, _, err = ram.SearchMatchTopKContextAt(ctx, tc.query, 8, accept, tc.mode, Budget{}, source.Watermark)
				}
				if err != nil {
					t.Fatal(err)
				}
				got, stats, err := disk.Search(ctx, tc.query, 8, accept, tc.mode, tc.phrase, Budget{})
				if err != nil {
					t.Fatal(err)
				}
				if len(got) != len(want) || stats.DiskReadBytes == 0 {
					t.Fatalf("disk = %#v with %d bytes, RAM = %#v", got, stats.DiskReadBytes, want)
				}
				for j := range want {
					if got[j].ID != want[j].ID || math.Float64bits(got[j].Score) != math.Float64bits(want[j].Score) {
						t.Fatalf("disk rank = %#v, RAM = %#v", got, want)
					}
				}
				metered, actualWork, err := disk.SearchPrefixAtWithWorkspace(ctx, tc.query, "", 8, accept, tc.mode, tc.phrase, Budget{}, source.Watermark, nil, func(uint64) error { return nil })
				for _, work := range []*Stats{&stats, &actualWork} {
					work.AnalysisDuration, work.ExpansionDuration, work.SelectionDuration = 0, 0, 0
				}
				if err != nil || !slices.Equal(metered, got) || actualWork != stats {
					t.Fatalf("admitted disk rank = %v, work %+v, err %v; want %v, %+v", metered, actualWork, err, got, stats)
				}
			}
		})
	}
	if _, _, err = disk.SearchAt(ctx, "lantern", 5, nil, MatchOptions{}, false, Budget{}, source.Watermark.Add(-time.Nanosecond)); !errors.Is(err, ErrIndexIncomplete) {
		t.Fatalf("prior liveness instant must fence immutable base: %v", err)
	}
	got, _, err := disk.Search(ctx, "lantern", 5, nil, MatchOptions{}, false, Budget{MaxDiskReadBytes: 1})
	if !errors.Is(err, ErrBudgetExceeded) || got != nil {
		t.Fatalf("disk budget returned %v, %v", got, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if got, _, err := disk.Search(canceled, "lantern", 5, nil, MatchOptions{}, false, Budget{}); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("cancelled search = %v, %v", got, err)
	}
}

func TestDiskSearchWorkspaceRefusesBeforeRanking(t *testing.T) {
	ctx := t.Context()
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	source := diskTestSource()
	analyzer := NewScriptAwareAnalyzer()
	longTerm := strings.Repeat("z", 4096)
	docs := []DiskDocument{{Key: "document", Document: Text(longTerm)}}
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(docs), analyzer); err != nil {
		t.Fatal(err)
	}
	index, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil)
	if err != nil {
		t.Fatal(err)
	}
	const query = "x"
	refused := errors.New("shared search workspace is busy")
	limit := func(maximum uint64) func(uint64) error {
		return func(n uint64) error {
			if n > maximum {
				return refused
			}
			return nil
		}
	}
	rank := func(opts MatchOptions, phrase bool, budget Budget, reserve func(uint64) error) ([]Result[string], Stats, error) {
		return index.SearchPrefixAtWithWorkspace(ctx, query, "", 1, nil, opts, phrase, budget, source.Watermark, nil, reserve)
	}
	got, stats, err := rank(MatchOptions{}, false, Budget{}, limit(0))
	if got != nil || !errors.Is(err, refused) || stats.QueryTokens != 0 || stats.DiskReadBytes != 0 {
		t.Fatalf("analysis refusal returned %v, %+v, %v", got, stats, err)
	}
	got, _, err = index.SearchPrefixAtWithWorkspace(ctx, "xx", "", 1, nil, MatchOptions{}, false, Budget{MaxQueryBytes: 1}, source.Watermark, nil, limit(0))
	var exceeded *BudgetExceededError
	if got != nil || !errors.As(err, &exceeded) || exceeded.Kind != WorkQueryBytes {
		t.Fatalf("workspace masked the query byte limit: %v, %v", got, err)
	}
	var missPeak uint64
	got, miss, err := rank(MatchOptions{}, true, Budget{}, func(n uint64) error {
		missPeak = max(missPeak, n)
		return nil
	})
	if got != nil || err != nil || missPeak == 0 || miss.DiskReadBytes == 0 {
		t.Fatalf("missing phrase term returned %v, %+v, %v; peak = %d", got, miss, err, missPeak)
	}
	got, stats, err = rank(MatchOptions{}, true, Budget{}, limit(missPeak-1))
	if got != nil || !errors.Is(err, refused) || stats.DiskReadBytes != miss.DiskReadBytes || stats.CandidateVisits != 0 {
		t.Fatalf("term cache miss was not admitted after lookup: %v, %+v, %v", got, stats, err)
	}
	got, stats, err = rank(MatchOptions{Fuzziness: 1}, false, Budget{}, limit(uint64(len(longTerm))))
	if got != nil || !errors.Is(err, refused) || stats.DictionaryVisits != 0 {
		t.Fatalf("dictionary materialized the first key before refusal: %v, %+v, %v", got, stats, err)
	}
}

func TestDiskSearchWorkspaceRetiresTokenBackingBeforePositions(t *testing.T) {
	ctx := t.Context()
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	source := diskTestSource()
	analyzer := NewScriptAwareAnalyzer()
	docs := []DiskDocument{{Key: "standing", Document: Text(strings.Repeat("x y ", 2050))}}
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(docs), analyzer, WithPositions()); err != nil {
		t.Fatal(err)
	}
	index, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil, WithPositions())
	if err != nil {
		t.Fatal(err)
	}
	refused := errors.New("shared Search position capacity")
	type observation struct {
		overlay uint64
		scoring uint64
	}
	rank := func(query string, limit uint64) ([]Result[string], Stats, observation, error) {
		var observed observation
		var applying, scoring bool
		changes := func(yield func(DiskDocument, error) bool) {
			applying = true
			yield(DiskDocument{Key: "other", Document: Text("independent")}, nil)
			applying = false
		}
		results, stats, err := index.SearchPrefixAtWithWorkspace(ctx, query, "", 1, func(_ string) bool {
			scoring = true
			return true
		}, MatchOptions{}, false, Budget{}, source.Watermark, changes, func(n uint64) error {
			if applying {
				observed.overlay = max(observed.overlay, n)
			}
			if scoring {
				observed.scoring = max(observed.scoring, n)
			}
			if n > limit {
				return refused
			}
			return nil
		})
		return results, stats, observed, err
	}
	want, _, small, err := rank("x y", math.MaxUint64)
	if err != nil || len(want) != 1 || small.scoring <= small.overlay {
		t.Fatalf("baseline rank = %v, quotes %+v, err %v", want, small, err)
	}
	const repetitions = 512
	query := strings.Repeat("x ", repetitions) + "y"
	got, _, large, err := rank(query, math.MaxUint64)
	if err != nil || !slices.Equal(got, want) || large.overlay <= small.overlay+repetitions ||
		large.scoring <= small.scoring || large.scoring-small.scoring >= large.overlay-small.overlay {
		t.Fatalf("analysis backing must coexist with the overlay but only borrowed text should survive into positions: %v, quotes %+v vs %+v, err %v", got, large, small, err)
	}
	got, stats, limited, err := rank(query, small.scoring)
	if got != nil || !errors.Is(err, refused) || limited.overlay >= small.scoring || stats.PositionVisits == 0 {
		t.Fatalf("combined position pressure returned %v, %+v, quotes %+v, err %v", got, stats, limited, err)
	}
}

func TestDiskSearchMissingAndMalformedPosting(t *testing.T) {
	ctx := t.Context()
	for _, malformed := range []bool{false, true} {
		t.Run(fmt.Sprint(malformed), func(t *testing.T) {
			db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			source := diskTestSource()
			analyzer := NewScriptAwareAnalyzer()
			docs := []DiskDocument{{Key: "hit", Document: Text("plain")}}
			if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(docs), analyzer); err != nil {
				t.Fatal(err)
			}
			idx, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil)
			if err != nil {
				t.Fatal(err)
			}
			key := diskKey(1, diskPostingRow, uint8(ClassWord), "plain", uint64(1))
			if malformed {
				err = db.Put(key, []byte{1, 1, 1})
			} else {
				err = db.Delete(key)
			}
			if err != nil {
				t.Fatal(err)
			}
			got, _, err := idx.Search(ctx, "plain", 5, nil, MatchOptions{}, false, Budget{})
			if !errors.Is(err, ErrDiskIndex) || got != nil {
				t.Fatalf("damaged index returned %v, %v", got, err)
			}
		})
	}
}

func TestDiskSearchPrefixPreservesValidationAndWork(t *testing.T) {
	ctx := t.Context()
	source := diskTestSource()
	now := source.Watermark.Add(time.Minute)
	const prefix = "visible:\x00"
	docs := []DiskDocument{
		{Key: "hidden", Document: Text("lantern engine")},
		{Key: prefix + "/base", Document: Text("lantern engine")},
		{Key: prefix + "/due", Document: Text("lantern"), Expiration: now},
		{Key: prefix + "/policy", Document: Text("lantern")},
		{Key: "visible:\x01", Document: Text("lantern lantern engine")},
	}
	changes := []DiskDocument{{Key: prefix + "/overlay", Document: Text("lantern engine")}}
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	analyzer := NewScriptAwareAnalyzer()
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(docs), analyzer); err != nil {
		t.Fatal(err)
	}
	index, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil)
	if err != nil {
		t.Fatal(err)
	}
	allow := func(key string) bool { return key != prefix+"/policy" }
	legacy := func(key string) bool { return strings.HasPrefix(key, prefix) && allow(key) }
	base, baseStats, err := index.SearchAtWithChanges(ctx, "lantern", 10, legacy,
		MatchOptions{}, false, Budget{}, now, diskTestDocuments(changes))
	if err != nil || len(base) != 2 || base[0].ID != prefix+"/base" || base[1].ID != prefix+"/overlay" {
		t.Fatalf("baseline scores and ties = %v, %v", base, err)
	}
	run := func(budget Budget) ([]Result[string], Stats, error) {
		return index.SearchPrefixAtWithChanges(ctx, "lantern", prefix, 10, allow,
			MatchOptions{}, false, budget, now, diskTestDocuments(changes))
	}
	got, stats, err := run(Budget{})
	if err != nil || !slices.Equal(got, base) {
		t.Fatalf("prefix scores = %v, %v, want %v", got, err, base)
	}
	stripTimes := func(s Stats) Stats {
		s.AnalysisDuration, s.ExpansionDuration, s.SelectionDuration = 0, 0, 0
		return s
	}
	if stripTimes(stats) != stripTimes(baseStats) {
		t.Fatalf("prefix work = %+v, want %+v", stats, baseStats)
	}
	if got, _, err := run(Budget{MaxDiskReadBytes: stats.DiskReadBytes - 1}); got != nil || !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("prefix budget = %v, %v", got, err)
	}
	key := diskKey(1, diskDocIDRow, uint64(1))
	row, err := db.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	expired, err := decodeDiskDocWithinPrefix(row, "")
	if err != nil {
		t.Fatal(err)
	}
	expired.expiration = now
	for _, tc := range []struct {
		name string
		row  []byte
	}{
		{name: "missing"},
		{name: "malformed", row: []byte{255}},
		{name: "late expiry", row: appendDiskDoc(nil, expired)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.row == nil {
				err = db.Delete(key)
			} else {
				err = db.Put(key, tc.row)
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, _, err := run(Budget{}); got != nil || !errors.Is(err, ErrDiskIndex) {
				t.Fatalf("invalid excluded document = %v, %v", got, err)
			}
		})
	}
}

func diskTestSource() DiskSource {
	return DiskSource{Store: "node1", Corpus: "search", Fingerprint: "v1", Epoch: 1,
		Watermark: time.Unix(1000, 0).UTC()}
}

func diskTestDocuments(docs []DiskDocument) iter.Seq2[DiskDocument, error] {
	return func(yield func(DiskDocument, error) bool) {
		for _, doc := range docs {
			if !yield(doc, nil) {
				return
			}
		}
	}
}

func TestDiskSearchPositionWorkspaceFollowsAuthorizedCandidateAndExistingLimit(t *testing.T) {
	ctx := t.Context()
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	source := diskTestSource()
	analyzer := NewAnalyzer(nil, WhitespaceTokenizer{}, nil)
	const occurrences = 2050
	docs := []DiskDocument{
		{Key: "allowed", Document: Text(strings.Repeat("alpha beta ", occurrences))},
		{Key: "hidden", Document: Text(strings.Repeat("alpha beta ", 2*occurrences))},
	}
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(docs), analyzer, WithPositions()); err != nil {
		t.Fatal(err)
	}
	index, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil, WithPositions())
	if err != nil {
		t.Fatal(err)
	}
	accept := func(key string) bool { return key == "allowed" }
	var reservations []uint64
	exhausted := errors.New("temporary shared workspace refusal")
	for _, phrase := range []bool{false, true} {
		base, baseStats, err := index.Search(ctx, "alpha beta", 4, accept, MatchOptions{}, phrase, Budget{})
		if err != nil || len(base) != 1 || base[0].ID != "allowed" {
			t.Fatalf("unmetered rank = %v, %v", base, err)
		}
		reservations = nil
		metered, stats, err := index.SearchPrefixAtWithWorkspace(ctx, "alpha beta", "", 4, accept, MatchOptions{}, phrase, Budget{}, source.Watermark, nil, func(bytes uint64) error {
			reservations = append(reservations, bytes)
			return nil
		})
		if err != nil || !slices.Equal(base, metered) || stats.PositionVisits != baseStats.PositionVisits || stats.DiskReadBytes != baseStats.DiskReadBytes {
			t.Fatalf("metered rank, work = %v %v %v, want %v %v", metered, stats, err, base, baseStats)
		}
		var positionQuotes []uint64
		for _, quote := range reservations {
			if quote > 32*occurrences {
				positionQuotes = append(positionQuotes, quote)
			}
		}
		if len(positionQuotes) != 2 ||
			positionQuotes[1]-positionQuotes[0] < 32*occurrences-16 ||
			positionQuotes[1]-positionQuotes[0] > 32*occurrences+16 {
			t.Fatalf("did not admit the two coexisting permitted position lists: %v", reservations)
		}
		refusal := positionQuotes[1] - 1
		result, _, err := index.SearchPrefixAtWithWorkspace(ctx, "alpha beta", "", 4, accept, MatchOptions{}, phrase, Budget{}, source.Watermark, nil, func(bytes uint64) error {
			if bytes > refusal {
				return exhausted
			}
			return nil
		})
		if result != nil || !errors.Is(err, exhausted) {
			t.Fatalf("workspace refusal returned rank %v, %v", result, err)
		}
	}

	noPositions := func(bytes uint64) error {
		if bytes > 8*occurrences {
			t.Fatal("charged positions for a denied candidate or refused local position budget")
		}
		return nil
	}
	result, _, err := index.SearchPrefixAtWithWorkspace(ctx, "alpha beta", "", 4, func(string) bool { return false }, MatchOptions{}, true, Budget{}, source.Watermark, nil, noPositions)
	if err != nil || len(result) != 0 {
		t.Fatalf("denied candidate returned rank %v, %v", result, err)
	}
	result, _, err = index.SearchPrefixAtWithWorkspace(ctx, "alpha beta", "", 4, accept, MatchOptions{}, true, Budget{MaxPositionVisits: 1}, source.Watermark, nil, noPositions)
	var limit *BudgetExceededError
	if result != nil || !errors.As(err, &limit) || limit.Kind != WorkPositionVisits {
		t.Fatalf("existing position budget returned rank %v, %v", result, err)
	}

	oversized := diskKey(1, diskPositionRow, uint8(ClassWord), "alpha", uint64(1), uint8(FieldDefault), uint64(0))
	if _, err := db.Get(oversized); err != nil {
		t.Fatal("expected a selected position chunk to corrupt", err)
	}
	if err := db.Put(oversized, make([]byte, 10*diskPositionChunk+1)); err != nil {
		t.Fatal(err)
	}
	result, _, err = index.SearchPrefixAtWithWorkspace(ctx, "alpha beta", "", 4, accept, MatchOptions{}, true, Budget{}, source.Watermark, nil, func(uint64) error { return nil })
	if result != nil || !errors.Is(err, ErrDiskIndex) {
		t.Fatalf("oversized position chunk returned rank %v, %v", result, err)
	}
}

func TestDiskSearchWorkspaceComposesLiveBlocksAndOverlay(t *testing.T) {
	ctx := t.Context()
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	source := diskTestSource()
	now := source.Watermark.Add(time.Minute)
	analyzer := NewAnalyzer(nil, WhitespaceTokenizer{}, nil)
	docs := []DiskDocument{
		{Key: "changed", Document: Text("alpha beta old")},
		{Key: "due", Document: Text("alpha beta elapsed"), Expiration: now},
		{Key: "standing", Document: Text("alpha beta live")},
	}
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(docs), analyzer); err != nil {
		t.Fatal(err)
	}
	index, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil)
	if err != nil {
		t.Fatal(err)
	}
	changes := diskTestDocuments([]DiskDocument{{Key: "changed", Document: Text("alpha beta replacement")}})
	keyA := diskKey(1, diskPostingRow, uint8(ClassWord), "alpha", uint64(1))
	keyB := diskKey(1, diskPostingRow, uint8(ClassWord), "beta", uint64(1))
	first, err := db.Get(keyA)
	if err != nil {
		t.Fatal(err)
	}
	second, err := db.Get(keyB)
	if err != nil {
		t.Fatal(err)
	}

	plain, plainStats, err := index.SearchAtWithChanges(ctx, "alpha beta", 8, nil, MatchOptions{}, false, Budget{}, now, changes)
	if err != nil || len(plain) != 2 {
		t.Fatalf("unmetered changed cut = %v, %v", plain, err)
	}
	var quotes []uint64
	var firstCandidate int
	accept := func(string) bool {
		if firstCandidate == 0 {
			firstCandidate = len(quotes)
		}
		return true
	}
	ranked, stats, err := index.SearchPrefixAtWithWorkspace(ctx, "alpha beta", "", 8, accept, MatchOptions{}, false, Budget{}, now, changes, func(n uint64) error {
		quotes = append(quotes, n)
		return nil
	})
	if err != nil || !slices.Equal(ranked, plain) || plainStats.DiskReadBytes != stats.DiskReadBytes ||
		plainStats.ExpirationVisits != stats.ExpirationVisits || plainStats.ChangeVisits != stats.ChangeVisits {
		t.Fatalf("metered changed cut = %v / %v / %v, want %v / %v", ranked, stats, err, plain, plainStats)
	}
	// Each term fits in one block. The first candidate follows two
	// cursor shell/value pairs, the rank heap, and the document key/row
	// quotes, not the overlay phase, which can read similar widths.
	if firstCandidate < 7 {
		t.Fatalf("no metered cursor setup before ranking: %v", quotes)
	}
	setup := quotes[firstCandidate-7 : firstCandidate-2]
	firstWidth, secondWidth := 2*uint64(len(first)), 2*uint64(len(second))
	growth := [2]uint64{setup[1] - setup[0], setup[3] - setup[2]}
	if (growth != [2]uint64{firstWidth, secondWidth} && growth != [2]uint64{secondWidth, firstWidth}) ||
		setup[3] <= setup[1]+uint64(len(first)+len(second)) || setup[1] <= quotes[0]+uint64(len(first)+len(second)) {
		t.Fatalf("two cursor quotes did not compose with the overlay: %v", quotes)
	}
	largest := setup[3]
	refused := errors.New("shared search ranking workspace")
	res, _, err := index.SearchPrefixAtWithWorkspace(ctx, "alpha beta", "", 8, nil, MatchOptions{}, false, Budget{}, now, changes, func(n uint64) error {
		if n >= largest {
			return refused
		}
		return nil
	})
	if res != nil || !errors.Is(err, refused) {
		t.Fatalf("pressure returned a partial rank: %v, %v", res, err)
	}

	res, _, err = index.SearchPrefixAtWithWorkspace(ctx, " ", "", 8, nil, MatchOptions{}, false, Budget{}, now, changes, func(uint64) error {
		t.Fatal("empty ranking reserved a workspace")
		return nil
	})
	if err != nil || len(res) != 0 {
		t.Fatalf("empty ranking = %v, %v", res, err)
	}

	if err := db.Put(keyA, make([]byte, diskPostingBlockSize+1)); err != nil {
		t.Fatal(err)
	}
	res, _, err = index.SearchPrefixAtWithWorkspace(ctx, "alpha beta", "", 8, nil, MatchOptions{}, false, Budget{}, now, changes, func(n uint64) error {
		if n >= largest {
			return refused
		}
		return nil
	})
	if res != nil || !errors.Is(err, ErrDiskIndex) {
		t.Fatalf("pressure masked malformed posting width: %v, %v", res, err)
	}

}

func TestDiskSearchProximityWorkspaceAccountsHeldPositionsAndPriorField(t *testing.T) {
	const instance = uint64(1) << 32
	var terms []*diskQueryTerm
	for term, offset := range []uint64{0, 1} {
		posting := diskPosting{id: 1}
		posting.positions[FieldDefault] = 3
		posting.inline[FieldDefault] = packPositions([]uint64{offset, instance + offset, 2*instance + offset})
		posting.positions[FieldValue] = 2
		posting.inline[FieldValue] = packPositions([]uint64{offset, instance + offset})
		terms = append(terms, &diskQueryTerm{token: Token{Class: ClassWord, Term: fmt.Sprint(term)}, posting: posting})
	}
	run := func(reserve func(uint64) error) (float64, int64, error) {
		query := &diskQuery{
			cursorBytes: 400, work: newWorkTracker(t.Context(), Budget{MaxPositionVisits: 20}),
			reserveWorkspace: reserve,
		}
		score, err := query.proximity(terms, 1)
		return score, query.work.stats.PositionVisits, err
	}
	score, visits, err := run(nil)
	if err != nil || score != 1 || visits != 10 {
		t.Fatalf("unmetered proximity = %v, %v, %v", score, visits, err)
	}

	// First decode both position lists. Next quote the position view plus
	// each new scratch backing while the old backing is still owned.
	// The second field still owns 96 bytes of reusable scoring scratch.
	wantQuotes := []uint64{656, 752, 848, 500, 508, 520, 544, 552, 600, 592, 752, 816, 880}
	var quotes []uint64
	gotScore, gotVisits, err := run(func(bytes uint64) error {
		quotes = append(quotes, bytes)
		return nil
	})
	if err != nil || gotScore != score || gotVisits != visits || !slices.Equal(quotes, wantQuotes) {
		t.Fatalf("metered proximity = %v / %v / %v, quotes %v; want %v", gotScore, gotVisits, err, quotes, wantQuotes)
	}
	refusal := errors.New("shared scoring scratch is busy")
	quotes = quotes[:0]
	gotScore, gotVisits, err = run(func(bytes uint64) error {
		quotes = append(quotes, bytes)
		if len(quotes) == 4 {
			return refusal
		}
		return nil
	})
	if gotScore != 0 || gotVisits != 6 || !errors.Is(err, refusal) || !slices.Equal(quotes, wantQuotes[:4]) {
		t.Fatalf("scoring refusal returned partial state: %v / %v / %v, quotes %v", gotScore, gotVisits, err, quotes)
	}
}

func TestDiskSearchRankWorkspaceRefusesOnlyOwnedAdmittedKeys(t *testing.T) {
	ctx := t.Context()
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	source := diskTestSource()
	analyzer := NewAnalyzer(nil, WhitespaceTokenizer{}, nil)
	short := "a"
	const keyBytes = 64 << 10
	long := "b:" + strings.Repeat("k", keyBytes)
	last := "c:" + strings.Repeat("k", keyBytes)
	docs := []DiskDocument{
		{Key: short, Document: Text("needle")},
		{Key: long, Document: Text("needle")},
		{Key: last, Document: Text("needle")},
	}
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(docs), analyzer); err != nil {
		t.Fatal(err)
	}
	index, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil)
	if err != nil {
		t.Fatal(err)
	}

	refusal := errors.New("ranked key cannot fit in the shared search workspace")
	limit := func(bytes uint64) error {
		// Each row can be read in isolation, but not while keeping the
		// previous wide, winning key in the ranked window.
		if bytes > 5*keyBytes/2 {
			return refusal
		}
		return nil
	}
	ranked, _, err := index.SearchPrefixAtWithWorkspace(ctx, "needle", "", 3, nil, MatchOptions{}, false, Budget{}, source.Watermark, nil, limit)
	if ranked != nil || !errors.Is(err, refusal) {
		t.Fatalf("unadmitted ranked key returned partial results: %v, %v", ranked, err)
	}
	ranked, _, err = index.SearchPrefixAtWithWorkspace(ctx, "needle", "", 3, func(key string) bool { return key != long }, MatchOptions{}, false, Budget{}, source.Watermark, nil, limit)
	if err != nil || len(ranked) != 2 || ranked[0].ID != short || ranked[1].ID != last {
		t.Fatalf("hidden key consumed retained-rank capacity: %v, %v", ranked, err)
	}
	ranked, _, err = index.SearchPrefixAtWithWorkspace(ctx, "needle", "", 1, nil, MatchOptions{}, false, Budget{}, source.Watermark, nil, limit)
	if err != nil || len(ranked) != 1 || ranked[0].ID != short {
		t.Fatalf("non-winning key consumed retained-rank capacity: %v, %v", ranked, err)
	}
}

func TestDiskSearchWorkspaceAdmitsStoredCandidateBeforeDecode(t *testing.T) {
	ctx := t.Context()
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	source := diskTestSource()
	analyzer := NewScriptAwareAnalyzer()
	wide := "doc:a:" + strings.Repeat("k", 128<<10)
	documents := []DiskDocument{
		{Key: wide, Document: Text("alpha beta")},
		{Key: "doc:b", Document: Text("alpha beta")},
	}
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(documents), analyzer, WithPositions()); err != nil {
		t.Fatal(err)
	}
	index, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil, WithPositions())
	if err != nil {
		t.Fatal(err)
	}

	refusal := errors.New("shared workspace cannot read the stored rank candidate")
	query := func(reserve func(uint64) error) ([]Result[string], Stats, error) {
		return index.SearchPrefixAtWithWorkspace(ctx, "alpha beta", "doc:b", 2, nil, MatchOptions{}, true, Budget{}, source.Watermark, nil, reserve)
	}
	ranked, stats, err := query(func(bytes uint64) error {
		if bytes > 64<<10 {
			return refusal
		}
		return nil
	})
	if ranked != nil || !errors.Is(err, refusal) || stats.CandidateVisits != 1 || stats.DiskReadBytes >= int64(len(wide)) {
		t.Fatalf("rank candidate materialized outside its workspace: %v, %+v, %v", ranked, stats, err)
	}

	want, _, err := query(nil)
	if err != nil || len(want) != 1 || want[0].ID != "doc:b" {
		t.Fatalf("invalid phrase fixture: %v, %v", want, err)
	}
	ranked, _, err = query(func(uint64) error { return nil })
	if err != nil || !slices.Equal(ranked, want) {
		t.Fatalf("rank changed after candidate refusal: got %v, want %v, err %v", ranked, want, err)
	}
}
