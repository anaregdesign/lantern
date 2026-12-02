package graphcache

import (
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
)

func TestSnapshotAddReuseCandidateRequiresCompletePermanentExistingOwner(t *testing.T) {
	type owner = StoredEdgeAddOwner[string, string]
	type witness = StoredEdgeAddSnapshotSource[string, string]
	type owners = map[EdgeContributionKey[string]]witness
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	makeOwner := func() *owner {
		return &owner{buckets: []ownedStoredEdgeAppend[string]{{
			key: key,
			rows: []storedEdgeAppendSource{
				{SourceEntry: graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: [24]byte{1}}}},
				{SourceEntry: graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: [24]byte{2}}}},
			},
		}}}
	}
	addsFor := func(o *owner) owners {
		return owners{
			{Tail: key.Tail, Head: key.Head, ContribID: ContribID{1}}: {owner: o, rowIndex: 0},
			{Tail: key.Tail, Head: key.Head, ContribID: ContribID{2}}: {owner: o, rowIndex: 1},
		}
	}
	o := makeOwner()
	if candidate := snapshotAddReuseCandidate(addsFor(o)); candidate == nil || candidate.owner != o || candidate.key != key {
		t.Fatal("complete owner failed eligibility")
	}
	finite := makeOwner()
	finite.buckets[0].rows[1].Source.Expiration = time.Unix(100, 0)
	newBucket := makeOwner()
	newBucket.buckets[0].sharedHeader = true
	partial := addsFor(o)
	delete(partial, EdgeContributionKey[string]{Tail: key.Tail, Head: key.Head, ContribID: ContribID{2}})
	multiple := addsFor(o)
	multiple[EdgeContributionKey[string]{Tail: key.Tail, Head: key.Head, ContribID: ContribID{2}}] = witness{owner: makeOwner(), rowIndex: 1}
	for _, tc := range []struct {
		name string
		adds owners
	}{
		{"incomplete", partial},
		{"finite source", addsFor(finite)},
		{"new bucket", addsFor(newBucket)},
		{"different owners", multiple},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if snapshotAddReuseCandidate(tc.adds) != nil {
				t.Fatal("unsupported owner was eligible for descriptor reuse")
			}
		})
	}
}
