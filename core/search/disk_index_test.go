package search

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

func TestDiskSearchConfigLimits(t *testing.T) {
	analyzer := NewScriptAwareAnalyzer()
	configured := SearchAnalysisLimits{MaxDocumentBytes: -1, MaxDocumentTokens: 7, MaxLiveTerms: 10}
	for _, test := range []struct {
		name        string
		input, disk SearchAnalysisLimits
	}{
		{
			name: "defaults",
			disk: SearchAnalysisLimits{MaxDocumentBytes: diskMaxKeyBytes, MaxDocumentTokens: 250_000, MaxDocumentTerms: 100_000},
		},
		{
			name:  "partial override",
			input: configured,
			disk:  SearchAnalysisLimits{MaxDocumentBytes: diskMaxKeyBytes, MaxDocumentTokens: 7, MaxDocumentTerms: 100_000, MaxLiveTerms: 10},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			opts := []IndexOption{WithAnalysisLimits(test.input)}
			disk := diskSearchConfig(analyzer, nil, opts)
			ram := NewInvertedIndex[string, Text](analyzer, nil, strings.Compare, opts...)
			if disk.limits != test.disk || ram.limits != test.input {
				t.Fatalf("disk limits = %+v, want %+v; RAM limits = %+v, want %+v", disk.limits, test.disk, ram.limits, test.input)
			}
		})
	}
}

func TestOpenDiskIndexAdmitsOnlyFooterAndStats(t *testing.T) {
	ctx := t.Context()
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{ValueCacheBudgetBytes: 128 << 10})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	source, analyzer := diskTestSource(), NewScriptAwareAnalyzer()
	const base = uint64(1)
	if err := BuildDiskBase(ctx, db, base, source, diskTestDocuments(nil), analyzer); err != nil {
		t.Fatal(err)
	}
	footerKey := diskKey(base, diskFooterRow)
	footer, err := db.GetContext(ctx, footerKey)
	if err != nil {
		t.Fatal(err)
	}
	footer = append(footer, bytes.Repeat([]byte{' '}, diskMaxFooterBytes-len(footer))...)
	statsKey := diskKey(base, diskStatsRow, uint8(0), uint8(0))
	write := func(key, value []byte) {
		t.Helper()
		if err := db.Put(key, value); err != nil {
			t.Fatal(err)
		}
	}
	reads := func() uint64 {
		cache := db.Stats().ValueCache
		return cache.Hits + cache.Misses
	}
	for _, tc := range []struct {
		name        string
		footer      []byte
		stats       []byte
		wantLookups uint64
	}{
		{"oversized footer", append(bytes.Clone(footer), ' '), []byte{0, 0}, 1},
		{"oversized stats", footer, make([]byte, 64<<10), 2},
		{"short stats", footer, []byte{0}, 2},
		{"malformed stats", footer, []byte{0, 0, 0}, 2},
		{"missing stats", footer, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(footerKey, tc.footer)
			if tc.stats == nil {
				if err := db.Delete(statsKey); err != nil {
					t.Fatal(err)
				}
			} else {
				write(statsKey, tc.stats)
			}
			before := reads()
			if _, err := OpenDiskIndex(ctx, db, base, source, analyzer, nil); !errors.Is(err, ErrDiskIndex) {
				t.Fatalf("invalid open classified as %v", err)
			}
			if lookups := reads() - before; lookups != tc.wantLookups {
				t.Fatalf("value lookups=%d, want %d", lookups, tc.wantLookups)
			}
		})
	}

	// Each zero can still use the full ten-byte uint64 varint. Open has
	// never certified document rows or required a canonical encoding.
	zero := append(bytes.Repeat([]byte{0x80}, 9), 0)
	write(statsKey, append(bytes.Clone(zero), zero...))
	write(diskKey(base, diskDocIDRow, uint64(1)), []byte("not a document row"))
	if index, err := OpenDiskIndex(ctx, db, base, source, analyzer, nil); err != nil || !bytes.Equal(index.seal, footer) {
		t.Fatalf("compatible footer/stats did not open: %v", err)
	}
}

func TestDiskIndexConsumersVerifyBoundedSeal(t *testing.T) {
	ctx := t.Context()
	db, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{ValueCacheBudgetBytes: 128 << 10})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	source, analyzer := diskTestSource(), NewScriptAwareAnalyzer()
	if err := BuildDiskBase(ctx, db, 1, source, diskTestDocuments([]DiskDocument{
		{Key: "docs:phrase", Document: Text("alpha beta")},
	}), analyzer, WithPositions()); err != nil {
		t.Fatal(err)
	}
	key := diskKey(1, diskFooterRow)
	seal, err := db.GetContext(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	seal = append(seal, bytes.Repeat([]byte{' '}, diskMaxFooterBytes-len(seal))...)
	if err := db.Put(key, seal); err != nil {
		t.Fatal(err)
	}
	index, err := OpenDiskIndex(ctx, db, 1, source, analyzer, nil, WithPositions())
	if err != nil {
		t.Fatal(err)
	}
	old, err := index.PinAdmission(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })

	reads := func() uint64 {
		cache := db.Stats().ValueCache
		return cache.Hits + cache.Misses
	}
	for _, tc := range []struct {
		name      string
		value     []byte
		valueWork int
	}{
		{"oversized", append(bytes.Clone(seal), ' '), 0},
		{"same width but different seal", append(bytes.Clone(seal[:len(seal)-1]), '\n'), len(seal)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.Put(key, tc.value); err != nil {
				t.Fatal(err)
			}
			before := reads()
			pin, err := index.PinAdmission(ctx)
			if pin != nil {
				_ = pin.Close()
			}
			if pin != nil || !errors.Is(err, ErrIndexIncomplete) || errors.Is(err, ErrDiskIndex) || reads()-before != 1 {
				t.Errorf("pin admitted an invalid seal or changed its classification: reads=%d err=%v", reads()-before, err)
			}
			before = reads()
			result, stats, err := index.Search(ctx, "alpha beta", 1, nil, MatchOptions{}, true, Budget{})
			if result != nil || !errors.Is(err, ErrDiskIndex) || reads()-before != 1 ||
				stats.DiskReadBytes != int64(len(key)+tc.valueWork) {
				t.Errorf("fresh phrase read the wrong seal: reads=%d work=%d err=%v", reads()-before, stats.DiskReadBytes, err)
			}
			if pinned, err := old.snapshot.GetContext(ctx, key); err != nil || !bytes.Equal(pinned, seal) {
				t.Fatalf("rejected seal changed the old pin: %v", err)
			}
		})
	}
	if err := db.Put(key, seal); err != nil {
		t.Fatal(err)
	}
	result, _, err := index.Search(ctx, "alpha beta", 1, nil, MatchOptions{}, true, Budget{})
	if err != nil || len(result) != 1 || result[0].ID != "docs:phrase" {
		t.Fatalf("same-seal retry lost the phrase: %v, %v", result, err)
	}
}

func BenchmarkOpenDiskIndex(b *testing.B) {
	db, err := tarpstorage.OpenSearch(context.Background(), b.TempDir(), tarp.Options{})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := db.Close(); err != nil {
			b.Error(err)
		}
	})
	source := diskTestSource()
	analyzer := NewScriptAwareAnalyzer()
	docs := []DiskDocument{{Key: "one", Document: Fields{{FieldKey, "one"}, {FieldValue, "lantern graph"}}}}
	if err := BuildDiskBase(b.Context(), db, 1, source, diskTestDocuments(docs), analyzer, WithPositions()); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := OpenDiskIndex(b.Context(), db, 1, source, analyzer, nil, WithPositions()); err != nil {
			b.Fatal(err)
		}
	}
}
