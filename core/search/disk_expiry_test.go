package search

import (
	"bytes"
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

func TestDiskExpiryUpdatesStatsAndVocabularyAtQueryCut(t *testing.T) {
	ctx := t.Context()
	source := diskTestSource()
	deadline := source.Watermark.Add(time.Second)
	docs := []DiskDocument{
		{Key: "expired1", Document: Fields{{FieldKey, "lantern"}, {FieldValue, "lantern lantern storage soleexpiry unique"}}, Version: []byte{1}, Expiration: deadline},
		{Key: "expired2", Document: Fields{{FieldKey, "lantern"}, {FieldValue, "engine engine lantern"}}, Version: []byte{2}, Expiration: deadline},
		{Key: "live1", Document: Fields{{FieldKey, "lantern"}, {FieldValue, "lantern storage"}}},
		{Key: "live2", Document: Fields{{FieldKey, "lantern"}, {FieldValue, "lantern portable storage"}}},
		{Key: "live3", Document: Fields{{FieldValue, "soleexpansion"}}},
	}
	analyzer := NewScriptAwareAnalyzer()
	ram := NewInvertedIndex[string, Document](analyzer, nil, strings.Compare, WithPositions(), WithIndexClock(func() time.Time { return source.Watermark }))
	for _, doc := range docs {
		if err := ram.IndexWithExpiration(doc.Key, doc.Document, doc.Expiration); err != nil {
			t.Fatal(err)
		}
	}
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments(docs), analyzer, WithPositions()); err != nil {
		t.Fatal(err)
	}
	disk, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil, WithPositions())
	if err != nil {
		t.Fatal(err)
	}
	for _, now := range []time.Time{deadline.Add(-time.Nanosecond), deadline, deadline.Add(time.Second)} {
		for _, test := range []struct {
			query string
			opts  MatchOptions
		}{
			{"lantern storage", MatchOptions{}},
			{"soleexpiry", MatchOptions{}},
			{"soleexp", MatchOptions{PrefixTerms: true}},
			{"soleexpansio", MatchOptions{Fuzziness: 1}},
		} {
			want, _, err := ram.SearchMatchTopKContextAt(ctx, test.query, 10, nil, test.opts, Budget{}, now)
			if err != nil {
				t.Fatal(err)
			}
			got, stats, err := disk.SearchAt(ctx, test.query, 10, nil, test.opts, false, Budget{}, now)
			if err != nil || len(got) != len(want) || (!now.Before(deadline) && stats.ExpirationVisits != 2) {
				t.Fatalf("query %q at %s: disk = %v, %v, RAM = %v", test.query, now, got, err, want)
			}
			for i := range want {
				if got[i].ID != want[i].ID || math.Float64bits(got[i].Score) != math.Float64bits(want[i].Score) {
					t.Fatalf("query %q at %s: disk = %v, RAM = %v", test.query, now, got, want)
				}
			}
		}
	}
	// Querying at or after the deadline must leave the stored base and its
	// earlier read cuts untouched. The gauges distinguish that base from the
	// logical corpus at each sample.
	for _, sample := range []struct {
		at                time.Time
		live, expiredDocs int
	}{{deadline, 3, 2}, {source.Watermark, 5, 0}, {deadline, 3, 2}} {
		stats, err := disk.InspectAtWithChanges(ctx, sample.at, nil)
		if err != nil || stats.Documents != sample.live || stats.ExpiredDocuments != sample.expiredDocs ||
			stats.PhysicalDocuments != 5 || stats.ExpirationQueueEntries != 2 || stats.ExpirationPurged != 0 {
			t.Fatalf("index stats at %s = %+v, %v", sample.at, stats, err)
		}
	}
	for _, reserve := range []func(uint64) error{nil, func(uint64) error { return nil }} {
		got, stats, err := disk.SearchPrefixAtWithWorkspace(ctx, "lantern", "", 10, nil, MatchOptions{}, false,
			Budget{MaxExpirationVisits: 1}, deadline, nil, reserve)
		if got != nil || !errors.Is(err, ErrBudgetExceeded) || stats.ExpirationVisits != 2 {
			t.Fatalf("expiry cap returned %v, visits=%d, %v", got, stats.ExpirationVisits, err)
		}
	}
	key := diskKey(1, diskForwardRow, uint64(1), uint8(ClassWord), "lantern")
	if err := db.Delete(key); err != nil {
		t.Fatal(err)
	}
	for _, reserve := range []func(uint64) error{nil, func(uint64) error { return nil }} {
		got, _, err := disk.SearchPrefixAtWithWorkspace(ctx, "lantern", "", 10, nil, MatchOptions{}, false,
			Budget{}, deadline, nil, reserve)
		if got != nil || !errors.Is(err, ErrDiskIndex) {
			t.Fatalf("missing forward reference returned %v, %v", got, err)
		}
	}
}

func TestDiskExpiryOverlayAdmitsNestedInputs(t *testing.T) {
	ctx := t.Context()
	source, analyzer := diskTestSource(), NewScriptAwareAnalyzer()
	cutoff := source.Watermark.Add(time.Second)
	version := bytes.Repeat([]byte{1}, 1024)
	docs := []DiskDocument{
		{Key: "due", Document: Text("a b"), Version: version, Expiration: cutoff},
		{Key: "live", Document: Text("a b")},
		{Key: "replace", Document: Text("a d b"), Version: version, Expiration: cutoff},
	}
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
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
	docKey := func(id uint64) []byte { return diskKey(1, diskDocIDRow, id) }
	deadlineKey := diskKey(1, diskDeadlineRow, cutoff, uint64(1))
	doc, err := tarpstorage.SearchRecords.Verify(ctx, prior, docKey(1), func(int64) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	forwardKey := diskKey(1, diskForwardRow, uint64(1), uint8(ClassWord), "a")
	forward, err := tarpstorage.SearchRecords.Verify(ctx, prior, forwardKey, func(int64) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	limit := func(bytes uint64) func(uint64) error {
		return func(required uint64) error {
			if required > bytes {
				return ErrPreparationScratch
			}
			return nil
		}
	}
	query := func(t *testing.T, bytes uint64) *diskQuery {
		return &diskQuery{
			index: old, snap: prior, work: newWorkTracker(t.Context(), Budget{}),
			now: cutoff, stats: old.footer.Stats, capacity: old.footer.Capacity, reserveWorkspace: limit(bytes),
		}
	}
	for _, tc := range []struct {
		name        string
		limit       uint64
		bytes       int
		expirations int64
		terms       int
		exclude     func(*diskQuery) error
	}{
		{"Deadline DATA", 1024, 0, 0, 0, (*diskQuery).applyDueDeadlines},
		{"Document DATA", 2560, len(deadlineKey) + len(version) + len(docKey(1)), 1, 0, (*diskQuery).applyDueDeadlines},
		{"Nested overlay growth", 4992, len(deadlineKey) + len(version) + len(docKey(1)) + len(doc) + 2*(len(forwardKey)+len(forward)),
			1, 1, (*diskQuery).applyDueDeadlines},
		{"Replacement lookup", 1600, len(diskKey(1, diskDocKeyRow, docs[2].Key)) + 1 + len(docKey(3)), 0, 0,
			func(q *diskQuery) error { return q.excludeByKey(docs[2].Key) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := query(t, tc.limit)
			err := tc.exclude(q)
			if !errors.Is(err, ErrPreparationScratch) || q.work.stats.DiskReadBytes != int64(tc.bytes) ||
				q.work.stats.ExpirationVisits != tc.expirations || len(q.overlay.removedDF) != tc.terms {
				t.Fatalf("refusal boundary: DATA work=%d want=%d expirations=%d want=%d terms=%d err=%v",
					q.work.stats.DiskReadBytes, tc.bytes, q.work.stats.ExpirationVisits, tc.expirations, len(q.overlay.removedDF), err)
			}
			if q.overlayReadBytes != 0 {
				t.Fatalf("refused input retained %d bytes", q.overlayReadBytes)
			}
		})
	}

	changes := diskTestDocuments([]DiskDocument{{Key: "replace", Document: Text("a b a b"), Expiration: cutoff.Add(time.Hour)}})
	want, stats, err := old.SearchAtWithChanges(ctx, "a b", 4, nil, MatchOptions{}, true, Budget{}, cutoff, changes)
	if err != nil || len(want) != 2 || stats.ExpirationVisits != 2 {
		t.Fatalf("unmetered exact-cut phrase = %v, expirations=%d, %v", want, stats.ExpirationVisits, err)
	}
	sameScore := func(a, b Result[string]) bool {
		return a.ID == b.ID && math.Float64bits(a.Score) == math.Float64bits(b.Score)
	}
	got, metered, err := old.SearchPrefixAtWithWorkspace(ctx, "a b", "", 4, nil, MatchOptions{}, true, Budget{}, cutoff, changes, limit(64<<10))
	if err != nil || !slices.EqualFunc(got, want, sameScore) ||
		metered.DiskReadBytes != stats.DiskReadBytes || metered.ExpirationVisits != stats.ExpirationVisits || metered.PostingVisits != stats.PostingVisits {
		t.Fatalf("metered phrase/counts changed: %v, disk=%d expiry=%d posting=%d, %v; want %v, disk=%d expiry=%d posting=%d",
			got, metered.DiskReadBytes, metered.ExpirationVisits, metered.PostingVisits, err, want, stats.DiskReadBytes, stats.ExpirationVisits, stats.PostingVisits)
	}
	next := source
	next.Sequence++
	next.Digest[0]++
	next.Watermark = cutoff
	commits := db.Stats().WriteCommits
	if got, err := old.advanceDiskBase(ctx, next, changes, Budget{}, limit(4608)); got != nil ||
		!errors.Is(err, ErrPreparationScratch) || db.Stats().WriteCommits != commits {
		t.Fatalf("refusal published the cutoff: %v", err)
	}
	footerKey := diskKey(1, diskFooterRow)
	if seal, err := db.Get(footerKey); err != nil || !bytes.Equal(seal, old.seal) {
		t.Fatalf("refusal changed the live footer: %v", err)
	}
	current, err := old.AdvanceDiskBaseWithWorkspace(ctx, next, StaticDiskDocuments(changes), Budget{})
	if err != nil || current == nil || !sameDiskSource(current.Source(), next) || db.Stats().WriteCommits != commits+1 {
		t.Fatalf("same cutoff and suffix did not commit on retry: %v", err)
	}
	if seal, err := prior.Get(footerKey); err != nil || !bytes.Equal(seal, old.seal) {
		t.Fatalf("retry changed the pinned footer: %v", err)
	}
	if row, err := prior.Get(deadlineKey); err != nil || !bytes.Equal(row, version) {
		t.Fatalf("retry invalidated the pinned expiry: %v", err)
	}
	inspect, err := current.InspectAtWithChanges(ctx, cutoff, nil)
	if err != nil || inspect.Documents != 2 || inspect.ExpirationQueueEntries != 1 || inspect.ExpiredDocuments != 0 ||
		inspect.LiveTerms != 2 || inspect.Postings != 4 || inspect.PositionEntries != 6 || !current.NextDeadline().Equal(cutoff.Add(time.Hour)) {
		t.Fatalf("retry materialized wrong expiry/corpus stats: %+v, %v", inspect, err)
	}
	got, stats, err = current.Search(ctx, "a b", 4, nil, MatchOptions{}, true, Budget{})
	if err != nil || !slices.EqualFunc(got, want, sameScore) || stats.ExpirationVisits != 0 {
		t.Fatalf("retried phrase = %v, expirations=%d, %v; want %v", got, stats.ExpirationVisits, err, want)
	}
}
