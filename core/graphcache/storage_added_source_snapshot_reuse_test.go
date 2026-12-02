package graphcache

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
)

func TestSnapshotAddedSourceProofIsBoundedAndRejectsUnsupportedChanges(t *testing.T) {
	good := graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: [24]byte{1}}}
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	for _, tc := range []struct {
		name              string
		row               graphstore.SourceEntry
		originalProtected bool
	}{
		{name: "explicit permanent in existing protected bucket", originalProtected: true, row: good},
		{name: "implicit or new bucket", row: good},
		{name: "reset Source", originalProtected: true},
		{name: "finite Source", originalProtected: true,
			row: graphstore.SourceEntry{ID: good.ID, Source: graphstore.Source{Expiration: time.Unix(1, 0)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := VertexGraphSnapshot[string, string]{addedSources: &snapshotAddedSources[string]{}}
			s.recordAddedSource(key, tc.row, tc.originalProtected)
			want := tc.originalProtected && !tc.row.ID.IsReset() && tc.row.Source.Expiration.IsZero()
			if (s.addedSources != nil) != want {
				t.Fatalf("eligible = %t, want %t", s.addedSources != nil, want)
			}
			if want {
				s.recordAddedSource(key, graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: [24]byte{2}}}, true)
				if s.addedSources != nil {
					t.Fatal("second changed Source in the same bucket retained the sparse proof")
				}
			}
		})
	}
	s := VertexGraphSnapshot[string, string]{addedSources: &snapshotAddedSources[string]{}}
	for i := range maxSnapshotAddedBuckets {
		s.recordAddedSource(EdgeKey[string]{Tail: fmt.Sprint(i), Head: key.Head}, good, true)
	}
	if s.addedSources == nil || len(s.addedSources.rows) != maxSnapshotAddedBuckets {
		t.Fatal("bounded proof disabled below its entry limit")
	}
	s.recordAddedSource(key, good, true)
	if s.addedSources != nil {
		t.Fatal("proof remained eligible above its entry limit")
	}
	s.addedSources = &snapshotAddedSources[string]{}
	s.recordAddedSource(EdgeKey[string]{Tail: strings.Repeat("k", maxSnapshotAddedBytes), Head: key.Head}, good, true)
	if s.addedSources != nil {
		t.Fatal("proof remained eligible above its key byte limit")
	}
}
