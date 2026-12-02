package graphcache

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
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

func TestCoveredSnapshotAddReuseWaitsForDurableSelection(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	keys := []EdgeKey[string]{{Tail: "a", Head: "b"}, {Tail: "b", Head: "a"}}
	reset := hlc.Timestamp{WallNs: 1}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := errors.Join(
			rows.PutVertex(w, gen, "a", graphstore.Vertex[string]{}),
			rows.PutVertex(w, gen, "b", graphstore.Vertex[string]{}),
			rows.MarkSourceOrder(w, gen),
			rows.MarkIncomingEdgeIndex(w, gen),
		); err != nil {
			return err
		}
		for _, key := range keys {
			if err := putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: reset}, graphstore.Source{HLC: reset, Weight: 10}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	})
	graph := NewGraphCacheWithStaging[string, string](0)
	now := time.Unix(100, 0)
	graph.applicationClock = func() time.Time { return now }
	if err := graph.RestoreStorage(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	deadline := now.Add(time.Second)
	adds := make(map[EdgeContributionKey[string]]StoredEdgeAddSnapshotSource[string, string])
	retain := func(key EdgeKey[string], stamp hlc.Timestamp, expiration time.Time) {
		t.Helper()
		item := EdgeItem[string]{Tail: key.Tail, Head: key.Head, ContribID: ContribID{1},
			Weight: 7, NoEndpointCreation: true, Expiration: expiration}
		tx, err := graph.TryStoredEdgeAppend(ctx, []EdgeItem[string]{item}, stamp, nil)
		if err != nil || tx == nil {
			t.Fatalf("stage Add at %+v = %v/%v", key, tx, err)
		}
		defer tx.Abort()
		rejected := errors.New("reject test WAL")
		err = db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := tx.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Edges: []EdgeKey[string]{key}}); err != nil {
				return err
			}
			return rejected
		})
		if !errors.Is(err, rejected) {
			t.Fatal(err)
		}
		if err := tx.RetainStoredEdgeAppend(true); err != nil {
			t.Fatal(err)
		}
		owner := tx.StoredEdgeAddOwner()
		tx.Commit()
		if owner == nil || !owner.WalkSnapshotSources(func(proof StoredEdgeAddSnapshotSource[string, string]) bool {
			key, row, _ := proof.Source()
			adds[EdgeContributionKey[string]{Tail: key.Tail, Head: key.Head, ContribID: row.ID.ContribID}] = proof
			return true
		}) {
			t.Fatalf("retained operation at %+v did not supply its original Source", key)
		}
	}
	retain(keys[1], hlc.Timestamp{WallNs: 2}, deadline)
	retain(keys[0], hlc.Timestamp{WallNs: 3}, time.Time{})
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if candidate := snapshotAddReuseCandidate(adds); candidate == nil {
		t.Fatal("disjoint pending owners were ineligible")
	} else if ok, err := candidate.permanentEndpoints(canceled, rows, old); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("endpoint proof after cancellation = %t/%v", ok, err)
	}
	base, err := graph.CertifyColdVertexSnapshotBaseOverAdds(ctx, rows, old, adds)
	if err != nil || base == nil {
		t.Fatalf("certify pending owners = %v/%v", base, err)
	}
	reuse := base.CoveredAddReuse(old, now)
	if reuse.OwnerCount() != 2 || base.CoveredAddReuse(old, deadline) != nil {
		t.Fatal("proof did not preserve both owners and their earliest deadline")
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	stage, eligible, err := BeginVertexGraphSnapshot(ctx, rows, target, now, base)
	if err != nil || !eligible {
		t.Fatalf("stage hidden generation = %t/%v", eligible, err)
	}
	defer func() {
		if err := stage.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := stage.Seed(graph); err != nil {
		t.Fatal(err)
	}
	if err := stage.Finish(); err != nil {
		t.Fatal(err)
	}
	insertions, err := reuse.SourceInsertions(target.ID())
	if err != nil {
		t.Fatal(err)
	}
	if err := target.Inspect(ctx, func(active, staged graphstore.GenerationRows) error {
		equal, err := staged.VisitRecordsComparingGraphWithSourceInsertions(ctx, active, insertions, func(tarp.Entry) {})
		if err != nil || !equal {
			t.Fatalf("staged Graph is not the exact owner delta: %t/%v", equal, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	finish, err := reuse.Begin()
	if err != nil {
		t.Fatal(err)
	}
	refused := errors.New("reject selector")
	err = target.Publish(ctx, func(_, _ uint64, _ *tarp.Snapshot) error { return refused })
	finish(false)
	finish(true)
	if !errors.Is(err, refused) {
		t.Fatalf("selector error = %v", err)
	}

	bucket := graph.edges.bucket(keys[0].Tail, keys[0].Head)
	id := graphstore.SourceID{ContribID: ContribID{1}}
	before, found := bucket.changes[id]
	if bucket.reader == nil || !found {
		t.Fatal("selector refusal retired a pending Source")
	}
	changed := before
	changed.source.Weight++
	bucket.changes[id] = changed
	stale, err := reuse.Begin()
	if stale != nil {
		stale(false)
	}
	bucket.changes[id] = before
	if stale != nil || !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("begin with changed Source bytes = %v", err)
	}

	finish, err = reuse.Begin()
	if err != nil {
		t.Fatal(err)
	}
	err = target.Publish(ctx, nil)
	finish(err == nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(active *graphstore.ReadView) error {
		if active.Generation != target.ID() || active.Generation == old.Generation {
			t.Fatal("selector did not switch to the proved generation")
		}
		for identity, proof := range adds {
			key, want, _ := proof.Source()
			if _, found, err := rows.GetSource(old.Snapshot, old.Generation, key, want.ID); err != nil || found {
				t.Fatalf("old pin sees pending Source %+v: %t/%v", identity, found, err)
			}
			got, found, err := rows.GetSource(active.Snapshot, active.Generation, key, want.ID)
			if err != nil || !found || !got.Equal(want.Source) {
				t.Fatalf("selected Source %+v = %+v/%t/%v, want %+v", identity, got, found, err, want.Source)
			}
			selected := graph.edges.bucket(key.Tail, key.Head)
			if selected.reader != nil || len(selected.changes) != 0 {
				t.Fatalf("selected bucket %+v still reads through pending ownership", key)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if fold, _, live := graph.edges.getDetailAt(key.Tail, key.Head, now); !live || fold != 17 {
			t.Fatalf("selected fold at %+v = %g/%t", key, fold, live)
		}
	}
	if fold, _, live := graph.edges.getDetailAt(keys[1].Tail, keys[1].Head, deadline); !live || fold != 10 {
		t.Fatalf("finite selected Source at deadline = %g/%t", fold, live)
	}
}
