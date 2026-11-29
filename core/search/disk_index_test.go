package search

import (
	"strings"
	"testing"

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

func BenchmarkOpenDiskIndex(b *testing.B) {
	db, err := tarp.Open(b.TempDir(), tarp.Options{})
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
