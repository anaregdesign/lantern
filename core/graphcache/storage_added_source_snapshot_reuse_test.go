package graphcache

import (
	"encoding/binary"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
)

func TestSnapshotAddedSourceProofIsBoundedAndRejectsUnsupportedChanges(t *testing.T) {
	good := graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: [24]byte{1}}}
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	at := time.Unix(1, 0)
	for _, tc := range []struct {
		name              string
		row               graphstore.SourceEntry
		originalProtected bool
		want              bool
	}{
		{name: "explicit permanent in existing protected bucket", originalProtected: true, row: good, want: true},
		{name: "implicit or new bucket", row: good},
		{name: "reset Source", originalProtected: true},
		{name: "live finite Source", originalProtected: true, want: true,
			row: graphstore.SourceEntry{ID: good.ID, Source: graphstore.Source{Expiration: at.Add(time.Nanosecond)}}},
		{name: "Source elapsed at equality", originalProtected: true,
			row: graphstore.SourceEntry{ID: good.ID, Source: graphstore.Source{Expiration: at}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := VertexGraphSnapshot[string, string]{addedSources: &snapshotAddedSources[string]{}, now: at}
			s.recordAddedSource(key, tc.row, tc.originalProtected, true)
			if (s.addedSources != nil) != tc.want {
				t.Fatalf("eligible = %t, want %t", s.addedSources != nil, tc.want)
			}
		})
	}
	t.Run("identities are unique per bucket", func(t *testing.T) {
		s := VertexGraphSnapshot[string, string]{addedSources: &snapshotAddedSources[string]{}}
		other := EdgeKey[string]{Tail: "other", Head: key.Head}
		s.recordAddedSource(key, good, true, true)
		s.recordAddedSource(other, good, true, true)
		s.recordAddedSource(key, graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: [24]byte{2}}}, true, true)
		if s.addedSources == nil || len(s.addedSources.sources) != 3 ||
			s.addedSources.counts[key] != 2 || s.addedSources.counts[other] != 1 {
			t.Fatal("proof did not retain three distinct Edge and Source combinations")
		}
		s.recordAddedSource(key, good, true, true)
		if s.addedSources != nil {
			t.Fatal("duplicate Source identity within the same bucket retained the proof")
		}
	})
	t.Run("Source limit includes a single bucket", func(t *testing.T) {
		s := VertexGraphSnapshot[string, string]{addedSources: &snapshotAddedSources[string]{}}
		for i := range maxSnapshotAddedSources {
			var id [24]byte
			binary.BigEndian.PutUint64(id[:8], uint64(i+1))
			s.recordAddedSource(key, graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: id}}, true, true)
		}
		if s.addedSources == nil || s.addedSources.counts[key] != maxSnapshotAddedSources {
			t.Fatal("bounded proof disabled below its Source limit")
		}
		s.recordAddedSource(EdgeKey[string]{Tail: "other", Head: key.Head}, good, true, true)
		if s.addedSources != nil {
			t.Fatal("proof remained eligible above its total Source limit")
		}
	})
	t.Run("endpoint byte limit includes every Source", func(t *testing.T) {
		key := EdgeKey[string]{Tail: strings.Repeat("k", maxSnapshotAddedBytes/2-1), Head: "h"}
		s := VertexGraphSnapshot[string, string]{addedSources: &snapshotAddedSources[string]{}}
		for i := byte(1); i <= 2; i++ {
			s.recordAddedSource(key, graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: [24]byte{i}}}, true, true)
		}
		if s.addedSources == nil || s.addedSources.bytes != maxSnapshotAddedBytes {
			t.Fatal("proof did not use the exact byte budget")
		}
		s.recordAddedSource(key, graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: [24]byte{3}}}, true, true)
		if s.addedSources != nil {
			t.Fatal("proof remained eligible above its key byte limit")
		}
	})
}
