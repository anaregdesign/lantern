package graphcache

import (
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
)

func TestSnapshotAddReuseCandidateRequiresCompleteExistingOwners(t *testing.T) {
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
	if candidate := snapshotAddReuseCandidate(addsFor(o)); candidate == nil || candidate.ownerCount != 1 || candidate.buckets[0].owner != o || len(candidate.buckets) != 1 {
		t.Fatal("complete owner failed eligibility")
	}

	second := graphstore.EdgeKey[string]{Tail: "another", Head: "edge"}
	multi := makeOwner()
	multi.buckets = append(multi.buckets, ownedStoredEdgeAppend[string]{key: second, rows: []storedEdgeAppendSource{
		{SourceEntry: graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: [24]byte{1}}}},
	}})
	complete := addsFor(multi)
	secondIdentity := EdgeContributionKey[string]{Tail: second.Tail, Head: second.Head, ContribID: ContribID{1}}
	complete[secondIdentity] = witness{owner: multi, bucketIndex: 1}
	if candidate := snapshotAddReuseCandidate(complete); candidate == nil || candidate.ownerCount != 1 || len(candidate.buckets) != 2 {
		t.Fatal("complete multi-bucket owner failed eligibility")
	}
	// A second owner can share a Contribution ID when its Edge is disjoint.
	disjoint := addsFor(o)
	other := &owner{buckets: []ownedStoredEdgeAppend[string]{{key: second, rows: multi.buckets[1].rows}}}
	disjoint[secondIdentity] = witness{owner: other}
	if candidate := snapshotAddReuseCandidate(disjoint); candidate == nil || candidate.ownerCount != 2 || len(candidate.buckets) != 2 {
		t.Fatal("disjoint complete owners failed eligibility")
	}
	overlap := addsFor(o)
	thirdID := ContribID{3}
	foreign := &owner{buckets: []ownedStoredEdgeAppend[string]{{key: key, rows: []storedEdgeAppendSource{
		{SourceEntry: graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: thirdID}}},
	}}}}
	overlap[EdgeContributionKey[string]{Tail: key.Tail, Head: key.Head, ContribID: thirdID}] = witness{owner: foreign}
	omitted := addsFor(multi)
	swapped := addsFor(multi)
	swapped[secondIdentity] = witness{owner: multi, bucketIndex: 0}
	finite := makeOwner()
	deadline := time.Unix(100, 0)
	finite.buckets[0].rows[0].Source.Expiration = deadline.Add(time.Second)
	finite.buckets[0].rows[1].Source.Expiration = deadline
	finiteProof := snapshotAddReuseCandidate(addsFor(finite))
	if finiteProof == nil || !finiteProof.earliest.Equal(deadline) {
		t.Fatal("finite owner did not preserve its earliest deadline")
	}
	window := &CoveredSnapshotAddReuse{earliest: finiteProof.earliest}
	if !window.liveAt(deadline.Add(-time.Nanosecond)) || window.liveAt(deadline) ||
		window.liveAt(deadline.Add(time.Nanosecond)) || window.liveAt(time.Time{}) {
		t.Fatal("finite proof admitted an elapsed or missing frozen cut")
	}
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
		{"missing later bucket", omitted},
		{"wrong bucket witness", swapped},
		{"new bucket", addsFor(newBucket)},
		{"incomplete owners sharing one bucket", multiple},
		{"complete owners sharing one bucket", overlap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if snapshotAddReuseCandidate(tc.adds) != nil {
				t.Fatal("unsupported owner was eligible for descriptor reuse")
			}
		})
	}
}
