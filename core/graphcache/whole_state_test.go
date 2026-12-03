package graphcache

import (
	"errors"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
	"github.com/anaregdesign/tarp"
)

func wholeStateTestCache() *GraphCache[string, string] {
	cache := NewGraphCacheWithStaging[string, string](time.Hour)
	EnablePrefixIndex(cache)
	cache.EnableSearchIndex(
		func(key, value string) search.Document { return search.Text(key + " " + value) },
		strings.Compare,
	)
	return cache
}

func TestWholeStateInstallCommitAbortAndSearchRebuild(t *testing.T) {
	live := wholeStateTestCache()
	if err := live.PutVertex("old", "old document"); err != nil {
		t.Fatal(err)
	}
	candidate := wholeStateTestCache()
	stamp := hlc.Timestamp{WallNs: time.Now().UnixNano(), NodeID: hlc.NodeID{1}}
	if !candidate.PutVertexWithExpirationHLC("new", "searchable candidate", time.Now().Add(time.Hour), stamp) {
		t.Fatal("candidate vertex rejected")
	}
	if !candidate.PutEdgeWithExpirationHLC("new", "head", 2, time.Now().Add(time.Hour), stamp) {
		t.Fatal("candidate edge rejected")
	}
	if err := candidate.CompleteSearchIndexRecovery(); err != nil {
		t.Fatal(err)
	}

	stage, err := live.BeginWholeStateInstall(candidate)
	if err != nil {
		t.Fatal(err)
	}
	stage.Abort()
	if value, ok := live.GetVertex("old"); !ok || value != "old document" {
		t.Fatalf("abort lost live vertex: %q, %t", value, ok)
	}
	if _, ok := live.GetVertex("new"); ok {
		t.Fatal("abort retained candidate vertex")
	}

	stage, err = live.BeginWholeStateInstall(candidate)
	if err != nil {
		t.Fatal(err)
	}
	stage.Commit()
	if live.VertexHLCCount() != 1 {
		t.Fatal("in-memory replacement lost its resident Vertex clock")
	}
	if _, ok := live.GetVertex("old"); ok {
		t.Fatal("commit retained replaced vertex")
	}
	if value, ok := live.GetVertex("new"); !ok || value != "searchable candidate" {
		t.Fatalf("commit lost candidate vertex: %q, %t", value, ok)
	}
	if weight, _, ok := live.GetEdgeDetail("new", "head"); !ok || weight != 2 {
		t.Fatalf("commit lost candidate edge: %v, %t", weight, ok)
	}
	if got := live.CountByPrefix("n"); got != 1 {
		t.Fatalf("prefix index = %d, want 1", got)
	}
	hits := live.SearchVertices("searchable", 10, "")
	if len(hits) == 0 || hits[0].ID != "new" {
		t.Fatalf("search index = %+v", hits)
	}
	if snapshot := live.SnapshotReplication(); len(snapshot.Graph.Vertices) != 2 {
		t.Fatalf("installed graph snapshot = %+v", snapshot.Graph.Vertices)
	}

	t.Run("preserves receiver observability counters", func(t *testing.T) {
		live := NewGraphCacheWithStaging[string, string](time.Hour)
		candidate := NewGraphCacheWithStaging[string, string](time.Hour)
		limits := CausalMetadataLimits{MaxVertexEntries: 1, MaxEdgeEntries: 1}
		live.SetCausalMetadataLimits(limits)
		candidate.SetCausalMetadataLimits(limits)
		expiration := time.Now().Add(time.Hour)
		if _, err := live.PutVerticesWithExpirationHLCOutcomesChecked(
			[]VertexItem[string, string]{{Key: "old", Value: "old", Expiration: expiration}},
			stamp,
			nil,
		); err != nil {
			t.Fatal(err)
		}
		newer := stamp
		newer.WallNs++
		if _, err := live.PutVerticesWithExpirationHLCOutcomesChecked(
			[]VertexItem[string, string]{{Key: "rejected", Value: "rejected", Expiration: expiration}},
			newer,
			nil,
		); err == nil {
			t.Fatal("receiver fixture did not reject causal capacity")
		} else {
			var capacity *CausalMetadataCapacityError
			if !errors.As(err, &capacity) {
				t.Fatalf("receiver capacity error = %v", err)
			}
		}
		if _, err := candidate.PutVerticesWithExpirationHLCOutcomesChecked(
			[]VertexItem[string, string]{{Key: "new", Value: "new", Expiration: expiration}},
			stamp,
			nil,
		); err != nil {
			t.Fatal(err)
		}
		before := live.CausalMetadataStats()
		stage, err := live.BeginWholeStateInstall(candidate)
		if err != nil {
			t.Fatal(err)
		}
		stage.Commit()
		after := live.CausalMetadataStats()
		if after.VertexRejected != before.VertexRejected ||
			after.VertexEntriesHighWater < before.VertexEntriesHighWater ||
			after.VertexEstimatedBytesHighWater < before.VertexEstimatedBytesHighWater {
			t.Fatalf("whole-state install regressed receiver metrics: before=%+v after=%+v", before, after)
		}
	})
}

func TestWholeStateInstallKeepsIncrementalGCUntilCommit(t *testing.T) {
	live := NewGraphCacheWithStaging[string, string](time.Hour)
	live.SetGCEdgeBudget(1)
	now := time.Now()
	expiration := now.Add(time.Hour)
	stamp := hlc.Timestamp{WallNs: now.UnixNano(), NodeID: hlc.NodeID{1}}
	for _, tail := range []string{"first", "second", "third"} {
		if !live.PutVertexWithExpirationHLC(tail, tail, expiration, stamp) ||
			!live.PutEdgeWithExpirationHLC(tail, "head", 1, expiration, stamp) {
			t.Fatalf("could not install tail %q", tail)
		}
	}
	live.flushAt(now)
	plan, position := slices.Clone(live.gcSweepPlan), live.gcSweepPos
	if len(plan) != 3 || position != 1 || live.VertexHLCHighWater() != 3 {
		t.Fatalf("unexpected fixture sweep: plan=%v position=%d high water=%d",
			plan, position, live.VertexHLCHighWater())
	}

	candidate := NewGraphCacheWithStaging[string, string](time.Hour)
	stage, err := live.BeginWholeStateInstall(candidate)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	stage.Abort()
	if !slices.Equal(live.gcSweepPlan, plan) || live.gcSweepPos != position {
		t.Fatalf("abort changed sweep: plan=%v position=%d, want %v at %d",
			live.gcSweepPlan, live.gcSweepPos, plan, position)
	}
	live.flushAt(now)
	if !slices.Equal(live.gcSweepPlan, plan) || live.gcSweepPos != position+1 {
		t.Fatalf("sweep did not resume: plan=%v position=%d", live.gcSweepPlan, live.gcSweepPos)
	}

	stage, err = live.BeginWholeStateInstall(candidate)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	stage.Commit()
	if live.gcSweepPlan != nil || live.gcSweepPos != 0 {
		t.Fatalf("commit retained sweep for the previous graph: plan=%v position=%d",
			live.gcSweepPlan, live.gcSweepPos)
	}
	if got := live.VertexHLCHighWater(); got != 3 {
		t.Fatalf("commit Vertex HLC high water = %d, want 3", got)
	}
}

func TestWholeStateInstallRequiresMatchingRetainedEdgePolicy(t *testing.T) {
	live, candidate := wholeStateTestCache(), wholeStateTestCache()
	candidate.RetainDanglingEdgeHistory()
	if stage, err := live.BeginWholeStateInstall(candidate); err == nil {
		stage.Abort()
		t.Fatal("different retained-history policy installed")
	}
	live.RetainDanglingEdgeHistory()
	stage, err := live.BeginWholeStateInstall(candidate)
	if err != nil {
		t.Fatal(err)
	}
	stage.Commit()
}

func TestWholeStateInstallBindsColdReadsBeforeRelease(t *testing.T) {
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
	if err := db.UpdateRows(ctx, func(id uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutVertex(w, id, "v", graphstore.Vertex[string]{Value: "old"})
	}); err != nil {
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
	live := NewGraphCacheWithStaging[string, string](time.Hour)
	if err := live.RestoreStorage(ctx, rows, old); err != nil {
		t.Fatal(err)
	}

	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	input := NewGraphCacheWithStaging[string, string](time.Hour)
	expiry := time.Now().UTC().Add(time.Hour)
	stamp := hlc.Timestamp{WallNs: 123, NodeID: hlc.NodeID{1}}
	if !input.PutEdgeWithExpirationHLC("v", "v", 7, expiry, stamp) || !input.PutVertexWithExpirationHLC("v", "new", expiry, stamp) {
		t.Fatal("input not installed")
	}
	if !input.PutVertexWithExpirationHLC("isolated", "new separate Vertex", expiry, stamp) {
		t.Fatal("isolated input not installed")
	}
	legacy, err := live.BeginWholeStateInstall(input)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Abort()
	if !live.hasVertexDictionaryRefs() || live.dict.len() != 2 || live.edges.df == nil || live.vertexCountLocked() != 2 {
		t.Fatal("standalone candidate lost its dictionary ownership during selection")
	}
	legacy.Abort()
	if live.hasVertexDictionaryRefs() || live.dict.len() != 0 || live.edges.df != nil {
		t.Fatal("aborted selection did not restore the edge-owned dictionary")
	}
	if got := live.VertexCount(); got != 1 {
		t.Fatalf("aborted candidate count = %d, want 1", got)
	}
	if err := input.WriteStorageGeneration(ctx, rows, target); err != nil {
		t.Fatal(err)
	}
	candidate := NewGraphCacheWithStaging[string, string](time.Hour)
	if err := candidate.RestoreStagedStorage(ctx, rows, target, time.Now()); err != nil {
		t.Fatal(err)
	}
	candidate.vertices.SetValueLoader(func(string, time.Time) (string, error) {
		return "", errors.New("detached Vertex loader invoked")
	})

	stage, err := live.BeginWholeStateInstall(candidate)
	if err != nil {
		t.Fatal(err)
	}
	stage.Abort()
	stage.CommitStorageGeneration()
	if got := live.VertexCount(); got != 1 {
		t.Fatalf("aborted durable candidate count = %d, want 1", got)
	}
	if value, ok, err := live.ReadVertex("v"); err != nil || !ok || value != "old" {
		t.Fatalf("aborted install = %q, %t, %v", value, ok, err)
	}
	stage, err = live.BeginWholeStateInstall(candidate)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}

	// Pause the generation sweep at the cold bucket. A direct point read
	// must still be excluded even though the durable selector has changed.
	bucket := live.edges.bucket("v", "v")
	if bucket == nil || !bucket.cold {
		t.Fatal("staged Edge is missing its cold descriptor")
	}
	bucket.mu.Lock()
	done := make(chan struct{})
	go func() {
		stage.CommitStorageGeneration()
		close(done)
	}()
	for live.edges.mu.TryLock() {
		live.edges.mu.Unlock()
		select {
		case <-done:
			bucket.mu.Unlock()
			t.Fatal("install committed without visiting the cold bucket")
		default:
			runtime.Gosched()
		}
	}
	readerAdmitted := live.publicationGate.TryRLock()
	if readerAdmitted {
		live.publicationGate.RUnlock()
	}
	bucket.mu.Unlock()
	<-done
	if readerAdmitted {
		t.Fatal("direct reader admitted before loader rebinding finished")
	}
	if live.hasVertexDictionaryRefs() || live.dict.len() != 1 || live.edges.df != nil {
		t.Fatal("selected storage candidate changed dictionary ownership")
	}
	if got := live.VertexCount(); got != 2 {
		t.Fatalf("selected candidate count = %d, want 2", got)
	}
	id, found := live.dict.lookup("v")
	if !found || live.edges.docFreq(id) != 1 {
		t.Fatal("selected storage candidate lost its self-loop incoming degree")
	}
	if value, ok, err := live.ReadVertex("v"); err != nil || !ok || value != "new" {
		t.Fatalf("published Vertex = %q, %t, %v", value, ok, err)
	}
	edges := live.SnapshotReplication().Graph.Edges
	if len(edges) != 1 || edges[0].HLC != stamp || len(edges[0].Contributions) != 1 {
		t.Fatalf("published Edge = %+v", edges)
	}
	if row := edges[0].Contributions[0]; row.Weight != 7 || !row.Expiration.Equal(expiry) || row.HLC != stamp {
		t.Fatalf("published source = %+v", row)
	}
	if v, found, err := rows.GetVertex(old.Snapshot, old.Generation, "v"); err != nil || !found || v.Value != "old" {
		t.Fatalf("pre-install read view = %+v, %t, %v", v, found, err)
	}
	if bucket.reader != nil || !live.storage.ownsEdgeReaders(live.edges) {
		t.Fatal("selected Edge kept a private reader binding")
	}

	// A subsequent equivalent generation must still allow Source reads.
	// A retained detached reader would refuse the new generation.
	next, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer next.Abort()
	if err := live.WriteStorageGeneration(ctx, rows, next); err != nil {
		t.Fatal(err)
	}
	if err := next.Inspect(ctx, func(active, staged graphstore.GenerationRows) error {
		equal, err := staged.EqualGraph(ctx, active)
		if err != nil || !equal {
			t.Fatalf("equivalent generation requires exact raw Graph equality: %t/%v", equal, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	base, err := next.PinBase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	certified, err := live.CertifyColdVertexSnapshotBase(ctx, rows, base)
	if err = errors.Join(err, base.Close()); err != nil {
		t.Fatal(err)
	}
	configured := NewGraphCacheWithStaging[string, string](time.Hour)
	live.gcSweepPlan = []vertexID{id}
	equivalent, err := live.BeginEquivalentStorageGenerationInstall(configured, certified)
	if err != nil {
		t.Fatal(err)
	}
	defer equivalent.Abort()
	refused := errors.New("test: reject equivalent selector")
	err = next.Publish(ctx, func(_, _ uint64, _ *tarp.Snapshot) error { return refused })
	equivalent.Abort()
	if !errors.Is(err, refused) || len(live.gcSweepPlan) != 1 || live.gcSweepPlan[0] != id {
		t.Fatalf("refused equivalent generation changed maintenance state: %v/%v", err, live.gcSweepPlan)
	}
	equivalent, err = live.BeginEquivalentStorageGenerationInstall(configured, certified)
	if err != nil {
		t.Fatal(err)
	}
	defer equivalent.Abort()
	if err := next.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	equivalent.CommitStorageGeneration()
	if live.gcSweepPlan != nil || live.edges.bucket("v", "v") != bucket {
		t.Fatal("equivalent selection retained prior maintenance or replaced the existing bucket")
	}
	edges = live.SnapshotReplication().Graph.Edges
	if len(edges) != 1 || len(edges[0].Contributions) != 1 {
		t.Fatalf("equivalent generation lost cold Source authority: edges=%+v error=%v", edges, live.StorageError())
	}
	if row := edges[0].Contributions[0]; row.Weight != 7 || !row.Expiration.Equal(expiry) || row.HLC != stamp {
		t.Fatalf("equivalent generation Source = %+v", row)
	}
}

func TestWholeStateInstallSourceAppendsFollowDurableSelection(t *testing.T) {
	t.Run("Source append", func(t *testing.T) { testWholeStateInstallSourceAppendsFollowDurableSelection(t, false, false) })
	t.Run("Source append and Vertex replacement", func(t *testing.T) { testWholeStateInstallSourceAppendsFollowDurableSelection(t, true, false) })
	t.Run("finite Source append", func(t *testing.T) { testWholeStateInstallSourceAppendsFollowDurableSelection(t, false, true) })
}

func testWholeStateInstallSourceAppendsFollowDurableSelection(t *testing.T, replaceVertex, finite bool) {
	t.Helper()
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
	key := graphstore.EdgeKey[string]{Tail: "v", Head: "v"}
	oldID, newID := graphstore.SourceID{ContribID: [24]byte{1}}, graphstore.SourceID{ContribID: [24]byte{2}}
	oldSource := graphstore.Source{HLC: hlc.Timestamp{WallNs: 1}, Weight: 3}
	newSource := graphstore.Source{HLC: hlc.Timestamp{WallNs: 2}, Weight: 7}
	at := time.Now()
	if finite {
		newSource.Expiration = at.Add(time.Hour)
	}
	oldVertex := graphstore.Vertex[string]{Value: "kept", HLC: hlc.Timestamp{WallNs: 3}}
	newVertex := oldVertex
	if replaceVertex {
		newVertex.Value, newVertex.HLC = "replaced", hlc.Timestamp{WallNs: 4}
	}
	seed := func(gen uint64, w graphstore.Writer, vertex graphstore.Vertex[string]) error {
		if err := rows.PutVertex(w, gen, "v", vertex); err != nil {
			return err
		}
		if err := rows.PutEdge(w, gen, key, graphstore.Edge{}); err != nil {
			return err
		}
		if err := rows.ReplaceSource(w, gen, key, oldID, nil, &oldSource); err != nil {
			return err
		}
		if err := rows.MarkIncomingEdgeIndex(w, gen); err != nil {
			return err
		}
		return rows.MarkSourceOrder(w, gen)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return seed(gen, w, oldVertex)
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
	live := NewGraphCacheWithStaging[string, string](time.Hour)
	if err := live.RestoreStorage(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	configured := live.NewStorageSnapshotCandidate()
	base, err := live.CertifyColdVertexSnapshotBase(ctx, rows, old)
	if err != nil || !base.CanReuseDescriptors(old) ||
		replaceVertex && !base.CanReuseVertexReplacementDescriptors(old) {
		t.Fatalf("could not certify old Graph: %v/%v", base, err)
	}
	bucket := live.edges.bucket("v", "v")
	id, found := live.dict.lookup("v")
	if bucket == nil || !found {
		t.Fatal("old descriptor missing")
	}
	live.gcSweepPlan = []vertexID{id}

	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
		if err := seed(gen, w, newVertex); err != nil {
			return err
		}
		return rows.ReplaceSource(w, gen, key, newID, nil, &newSource)
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	var appended *SnapshotAddedSourceReuse[string, string]
	var replacement *graphstore.GraphVertexReplacement[string]
	if err := target.InspectBase(ctx, func(base *graphstore.ReadView, staged graphstore.GenerationRows) error {
		var counts map[graphstore.EdgeKey[string]]int
		var exact bool
		var err error
		if replaceVertex {
			counts, replacement, err = rows.CompareGraphVertexReplacementWithSourceAppends(ctx, base.Rows(), staged, at)
			exact = replacement != nil
		} else {
			counts, exact, err = rows.CompareGraphSourceAppends(ctx, staged, base.Rows(), at)
		}
		if err != nil || !exact || counts[key] != 1 {
			t.Fatalf("raw append proof = %v/%t/%v", counts, exact, err)
		}
		appended, err = live.PrepareSnapshotAddedSourceReuse(ctx, db, rows.Recovery(staged), counts, at)
		return err
	}); err != nil || appended == nil {
		t.Fatalf("Source fold proof = %v/%v", appended, err)
	}

	start := func() *WholeStateInstall[string, string] {
		t.Helper()
		var stage *WholeStateInstall[string, string]
		var err error
		if replaceVertex {
			stage, err = live.BeginVertexReplacementStorageGenerationInstall(configured, base, replacement, appended)
		} else {
			stage, err = live.BeginStorageGenerationInstallWithSourceAppends(configured, base, appended)
		}
		if err != nil {
			t.Fatal(err)
		}
		return stage
	}
	check := func(want float32, selected bool) {
		t.Helper()
		if got, live := live.GetWeight("v", "v"); !live || got != want {
			t.Fatalf("serving Edge fold = %v/%t, want %v/true", got, live, want)
		}
		if live.edges.bucket("v", "v") != bucket || (live.gcSweepPlan == nil) != selected {
			t.Fatal("Source append replaced the old descriptor or reset GC at the wrong cut")
		}
		wantVertex := oldVertex
		if selected {
			wantVertex = newVertex
		}
		if got, found, err := live.ReadVertex("v"); got != wantVertex.Value || !found || err != nil {
			t.Fatalf("serving Vertex = %q/%t/%v, want %q", got, found, err, wantVertex.Value)
		}
		if got, found, err := rows.GetVertex(old.Snapshot, old.Generation, "v"); !found || err != nil || got != oldVertex {
			t.Fatalf("old pinned Vertex = %+v/%t/%v", got, found, err)
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			got, found, err := rows.GetSource(view.Snapshot, view.Generation, key, newID)
			if err != nil || found != selected || found && !got.Equal(newSource) {
				t.Fatalf("selected raw Source = %+v/%t/%v, expected selection %t", got, found, err, selected)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, found, err := rows.GetSource(old.Snapshot, old.Generation, key, newID); found || err != nil {
			t.Fatalf("old pin observed the new Source: %t/%v", found, err)
		}
	}

	stage := start()
	defer stage.Abort()
	stage.Commit()
	check(3, false)

	refused := errors.New("test: reject Source append selector")
	stage = start()
	defer stage.Abort()
	err = target.Publish(ctx, func(_, _ uint64, _ *tarp.Snapshot) error { return refused })
	stage.Abort()
	if !errors.Is(err, refused) {
		t.Fatalf("expected definite selector refusal, got %v", err)
	}
	check(3, false)

	stage = start()
	defer stage.Abort()
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	stage.CommitStorageGeneration()
	check(10, true)
	if finite {
		deadline := newSource.Expiration
		if got, _, found := live.edges.getDetailAt(key.Tail, key.Head, deadline.Add(-time.Nanosecond)); !found || got != 10 {
			t.Fatalf("cold fold before deadline = %v/%t, want 10", got, found)
		}
		if got, _, found := live.edges.getDetailAt(key.Tail, key.Head, deadline); !found || got != 3 {
			t.Fatalf("cold fold at deadline = %v/%t, want 3", got, found)
		}
	}
}

func TestWholeStateInstallElidesWarmClocksOnlyAfterDurableSelection(t *testing.T) {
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
	now := time.Now().UTC()
	deadline := now.Add(time.Hour)
	oldStamp, newStamp := hlc.Timestamp{WallNs: 10}, hlc.Timestamp{WallNs: 20}
	newCache := func() *GraphCache[string, string] {
		c := NewGraphCacheWithStaging[string, string](0)
		c.applicationClock = func() time.Time { return now }
		return c
	}
	live := newCache()
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return live.RestoreStorage(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	oldKeys := StorageKeys[string]{Vertices: []string{"old-1", "old-2", "old-3"}}
	for _, key := range oldKeys.Vertices {
		if !live.PutVertexWithExpirationHLC(key, key, deadline, oldStamp) {
			t.Fatalf("failed to prepare old Vertex %q", key)
		}
	}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return live.StoreRows(ctx, rows, snap, w, gen, oldKeys)
	}); err != nil {
		t.Fatal(err)
	}
	pin, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := pin.Close(); err != nil {
			t.Error(err)
		}
	})
	oldStats := live.CausalMetadataStats()
	candidate := newCache()
	for _, key := range []string{"incoming", "control"} {
		if !candidate.PutVertexWithExpirationHLC(key, key, deadline, newStamp) {
			t.Fatalf("failed to prepare incoming Vertex %q", key)
		}
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := candidate.WriteStorageGeneration(ctx, rows, target); err != nil {
		t.Fatal(err)
	}

	begin := func() *WholeStateInstall[string, string] {
		t.Helper()
		stage, err := live.BeginWholeStateInstall(candidate)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stage.Abort)
		if value, expires, found, cold := live.vertices.PeekResident("incoming"); !found || cold ||
			value != "incoming" || !expires.Equal(deadline) || live.vertexHLC["incoming"] != newStamp {
			t.Fatal("prepared selection changed the warm candidate before durability")
		}
		return stage
	}
	stage := begin()
	refused := errors.New("test: refuse Vertex selection")
	err = target.Publish(ctx, func(_, _ uint64, _ *tarp.Snapshot) error { return refused })
	stage.Abort()
	if !errors.Is(err, refused) || live.VertexHLCCount() != 3 || live.VertexHLCHighWater() != 0 ||
		live.CausalMetadataStats() != oldStats || candidate.VertexHLCCount() != 2 {
		t.Fatalf("refused generation changed clocks, high-water, or causal usage: %v", err)
	}
	if value, _, found, cold := live.vertices.PeekResident("old-1"); !found || cold || value != "old-1" {
		t.Fatal("refused generation changed the previous warm authority")
	}
	stage = begin()
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	stage.CommitStorageGeneration()

	if _, expires, found, cold := live.vertices.PeekResident("incoming"); !found || !cold || !expires.Equal(deadline) {
		t.Fatal("selected Vertex did not become cold with its original TTL")
	}
	if live.vertexHLC != nil || live.VertexHLCHighWater() != 3 || live.CausalMetadataStats().VertexEntries != 2 {
		t.Fatalf("selected map/high-water/usage = %v/%d/%+v", live.vertexHLC, live.VertexHLCHighWater(), live.CausalMetadataStats())
	}
	if value, found, err := live.ReadVertex("incoming"); err != nil || !found || value != "incoming" {
		t.Fatalf("selected cold payload = %q/%t/%v", value, found, err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		v, found, err := rows.GetVertexMetadata(snap, gen, "incoming")
		if err != nil || !found || v.HLC != newStamp || !v.Expiration.Equal(deadline) {
			t.Fatalf("selected cold Vertex metadata = %+v/%t/%v", v, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if v, found, err := rows.GetVertex(pin.Snapshot, pin.Generation, "old-1"); err != nil || !found ||
		v.Value != "old-1" || v.HLC != oldStamp {
		t.Fatalf("old pin moved with Vertex elision: %+v/%t/%v", v, found, err)
	}
}

func TestWholeStateInstallReusesOnlyColdVertexReplacementDescriptors(t *testing.T) {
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
	at := time.Now().UTC()
	deadline := at.Add(time.Hour)
	old := graphstore.Vertex[string]{Value: "old", Expiration: deadline, HLC: hlc.Timestamp{WallNs: 1}}
	replacement := graphstore.Vertex[string]{Value: "new", Expiration: deadline.Add(time.Hour), HLC: hlc.Timestamp{WallNs: 2}}
	write := func(gen uint64, w graphstore.Writer, row graphstore.Vertex[string]) error {
		return errors.Join(rows.PutVertex(w, gen, "stamped", row),
			rows.PutVertex(w, gen, "zero", graphstore.Vertex[string]{Value: "implicit"}),
			rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen))
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(write(gen, w, old),
			rows.PutVertex(w, gen, "removed", graphstore.Vertex[string]{
				Value: "old isolated", Expiration: deadline, HLC: hlc.Timestamp{WallNs: 1},
			}))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := view.Close(); err != nil {
			t.Error(err)
		}
	}()
	graph := NewGraphCacheWithStaging[string, string](0)
	if err := graph.RestoreStorage(ctx, rows, view); err != nil {
		t.Fatal(err)
	}
	limits := CausalMetadataLimits{MaxVertexEntries: 1}
	graph.SetCausalMetadataLimits(limits)
	certify := func(replacement bool) *ColdVertexSnapshotBase {
		t.Helper()
		base, err := graph.CertifyColdVertexSnapshotBase(ctx, rows, view)
		if err != nil || !base.CanReuseDescriptors(view) || base.CanReuseVertexReplacementDescriptors(view) != replacement {
			t.Fatalf("descriptor certificate = %+v, %v; want replacement = %t", base, err, replacement)
		}
		return base
	}
	config := graph.NewStorageSnapshotCandidate()
	descriptors := graph.vertices
	// An identical warm zero-HLC value can prove exact equality, but could mask
	// an adopted payload change even with no resident watermark.
	graph.vertices.UpsertWithExpiration("zero", "implicit", time.Time{})
	shape := new(graphstore.GraphVertexReplacement[string])
	if stage, err := graph.BeginVertexReplacementStorageGenerationInstall(config, certify(false), shape, nil); stage != nil || err == nil {
		t.Fatalf("warm replacement stage = %v/%v", stage, err)
	}
	graph.vertices.ReleaseValue("zero")
	base := certify(true)
	if !base.CanReuseVertexMembershipDescriptors(view) {
		t.Fatal("edge-only projection must allow isolated Vertex membership changes")
	}
	// A whole-state install from a materialized graph can retain dictionary
	// ownership for standalone Vertices. Updating its existing descriptors
	// does not require the ownership proof needed for new keys.
	graph.dict.edgeOnly = false
	if materialized := certify(true); materialized.CanReuseVertexMembershipDescriptors(view) {
		t.Fatal("materialized projection must fall back for isolated Vertex membership changes")
	}
	graph.dict.edgeOnly = true
	graph.vertexHLC = map[string]hlc.Timestamp{"stamped": old.HLC}
	certify(false)
	if stage, err := graph.BeginVertexReplacementStorageGenerationInstall(config, base, shape, nil); stage != nil || !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("drifted replacement stage = %v/%v", stage, err)
	}
	graph.vertexHLC = nil
	base = certify(true)
	oldCausalUsage := graph.CausalMetadataStats()

	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	inserted := graphstore.Vertex[string]{Value: "inserted", Expiration: deadline, HLC: hlc.Timestamp{WallNs: 3}}
	if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
		return errors.Join(write(gen, w, replacement),
			rows.PutVertex(w, gen, "inserted", inserted),
			rows.PutVertex(w, gen, "unclocked", graphstore.Vertex[string]{Value: "inserted no clock"}))
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	if err := target.InspectBase(ctx, func(active *graphstore.ReadView, staged graphstore.GenerationRows) error {
		var err error
		shape, err = rows.CompareGraphVertexReplacementShape(ctx, active.Rows(), staged, at)
		if shape == nil || shape.ExpirationChanges() == nil || shape.VertexInsertions() == nil ||
			shape.VertexRemovals() == nil || !base.CanReuseVertexReplacementDescriptors(active) {
			t.Fatalf("staged replacement proof = %v/%v", shape, err)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	driftedDeadline := deadline.Add(time.Nanosecond)
	descriptors.UpsertWithExpiration("stamped", old.Value, driftedDeadline)
	descriptors.ReleaseValue("stamped")
	if stage, err := graph.BeginVertexReplacementStorageGenerationInstall(config, base, shape, nil); stage != nil || !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("drifted deadline stage = %v/%v", stage, err)
	}
	descriptors.UpsertWithExpiration("stamped", old.Value, deadline)
	descriptors.ReleaseValue("stamped")
	graph.dict.intern("inserted")
	if stage, err := graph.BeginVertexReplacementStorageGenerationInstall(config, base, shape, nil); stage != nil || !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("referenced insertion descriptor stage = %v/%v", stage, err)
	}
	graph.dict.releaseKeys([]string{"inserted"})
	begin := func() *WholeStateInstall[string, string] {
		t.Helper()
		stage, err := graph.BeginVertexReplacementStorageGenerationInstall(config, base, shape, nil)
		if err != nil {
			t.Fatal(err)
		}
		return stage
	}
	checkUnselected := func() {
		t.Helper()
		if _, expiry, found, cold := descriptors.PeekResident("stamped"); !found || !cold || !expiry.Equal(deadline) {
			t.Fatalf("unselected resident deadline = %v/%t/%t", expiry, found, cold)
		}
		if _, _, present, _ := descriptors.PeekResident("inserted"); present {
			t.Fatal("unselected Vertex had a resident descriptor")
		}
		if _, expiry, present, cold := descriptors.PeekResident("removed"); !present || !cold || !expiry.Equal(deadline) {
			t.Fatalf("unselected removal changed the old Vertex: expiration=%v present=%t cold=%t", expiry, present, cold)
		}
	}
	stage := begin()
	defer stage.Abort()
	stage.Commit()
	checkUnselected()

	stage = begin()
	defer stage.Abort()
	refused := errors.New("test: reject Vertex deadline selector")
	err = target.Publish(ctx, func(_, _ uint64, _ *tarp.Snapshot) error {
		checkUnselected()
		return refused
	})
	stage.Abort()
	if !errors.Is(err, refused) {
		t.Fatalf("selector refusal = %v", err)
	}
	checkUnselected()
	if graph.CausalMetadataStats() != oldCausalUsage {
		t.Fatal("selector refusal changed causal usage")
	}
	if err := db.WithReadView(func(current *graphstore.ReadView) error {
		if current.Generation != view.Generation || current.Revision != view.Revision {
			t.Fatal("selector refusal advanced the active cut")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stage = begin()
	defer stage.Abort()
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	stage.CommitStorageGeneration()
	if got, found, err := graph.ReadVertex("stamped"); got != replacement.Value || !found || err != nil || graph.vertices != descriptors {
		t.Fatalf("selected cold value and descriptor identity = %q/%t/%v/%t", got, found, err, graph.vertices == descriptors)
	}
	if value, live, err := descriptors.GetAtChecked("stamped", deadline); err != nil || !live || value != replacement.Value {
		t.Fatalf("renewed Vertex at its previous deadline = %q/%t/%v", value, live, err)
	}
	if descriptors.HasAt("stamped", replacement.Expiration) {
		t.Fatal("renewed Vertex survived its replacement deadline")
	}
	if value, live, err := descriptors.GetAtChecked("inserted", deadline.Add(-time.Nanosecond)); err != nil || !live || value != inserted.Value ||
		descriptors.HasAt("inserted", deadline) {
		t.Fatalf("isolated Vertex value/deadline = %q/%t/%v", value, live, err)
	}
	if _, present, err := graph.ReadVertex("removed"); err != nil || present {
		t.Fatalf("selected removal still reads as present: %t/%v", present, err)
	}
	if row, present, err := rows.GetVertex(view.Snapshot, view.Generation, "removed"); err != nil || !present || row.Value != "old isolated" {
		t.Fatalf("old pinned View lost the removed Vertex: %+v/%t/%v", row, present, err)
	}
	if graph.VertexHLCCount() != 0 || graph.VertexCount() != 4 {
		t.Fatalf("selected Vertex descriptor count = %d; resident clocks = %d", graph.VertexCount(), graph.VertexHLCCount())
	}
	if got := graph.CausalMetadataStats(); got.VertexEntries != oldCausalUsage.VertexEntries || !got.VertexOverLimit ||
		got.VertexEstimatedBytes != oldCausalUsage.VertexEstimatedBytes+causalKeyPayloadBytes("inserted")-causalKeyPayloadBytes("removed") {
		t.Fatalf("isolated Vertex causal usage = %+v, previous %+v", got, oldCausalUsage)
	}
	oracle := NewGraphCacheWithStaging[string, string](0)
	oracle.SetCausalMetadataLimits(limits)
	if err := db.WithReadView(func(active *graphstore.ReadView) error {
		return oracle.RestoreStorage(ctx, rows, active)
	}); err != nil {
		t.Fatal(err)
	}
	if oracle.CausalMetadataStats() != graph.CausalMetadataStats() || oracle.VertexCount() != graph.VertexCount() {
		t.Fatalf("incremental units differ from fresh restore: %+v/%+v", graph.CausalMetadataStats(), oracle.CausalMetadataStats())
	}
	if graph.PutVertexWithExpirationHLC("stamped", "stale", deadline, old.HLC) {
		t.Fatal("a following write compared against the old cold watermark")
	}
	if got, found, err := rows.GetVertex(view.Snapshot, view.Generation, "stamped"); got != old || !found || err != nil {
		t.Fatalf("old pinned value = %+v/%t/%v", got, found, err)
	}
	if _, found, err := rows.GetVertex(view.Snapshot, view.Generation, "inserted"); err != nil || found {
		t.Fatalf("old pin contained isolated Vertex = %t/%v", found, err)
	}
}

func TestServingWholeStateKeepsDerivedBarrierUntilNormalizedSelection(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := graphstore.Open(ctx, dir, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	live := NewGraphCacheWithStaging[string, string](0)
	if err := db.WithReadView(func(v *graphstore.ReadView) error {
		return live.RestoreStorageForServing(ctx, rows, v)
	}); err != nil {
		t.Fatal(err)
	}
	if err := live.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}

	old := hlc.Timestamp{WallNs: 1}
	newer := hlc.Timestamp{WallNs: 2}
	expired := time.Unix(1, 0).UTC()
	elapsedD4 := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "elapsed-delete"}
	liveD4 := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "retained-delete"}
	retention := time.Now().Add(time.Hour).UTC()
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, "elapsed", graphstore.Vertex[string]{HLC: newer, Expiration: expired}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "elapsed"}, graphstore.Floor{HLC: old}),
			rows.PutFloor(w, gen, elapsedD4, graphstore.Floor{HLC: old, Expiration: expired}),
			rows.PutFloor(w, gen, liveD4, graphstore.Floor{HLC: newer, Expiration: retention}),
			rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	candidate := NewGraphCacheWithStaging[string, string](0)
	if err := candidate.RestoreStagedStorage(ctx, rows, target, expired.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	selectGeneration := func(g *graphstore.Generation, candidate *GraphCache[string, string]) {
		t.Helper()
		tx, err := live.BeginWholeStateInstall(candidate)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Abort()
		if err := g.Publish(ctx, nil); err != nil {
			t.Fatal(err)
		}
		tx.CommitStorageGeneration()
	}
	selectGeneration(target, candidate)
	if live.storage.readsSettledVertexBarriers() || live.readsSettledVertexTombstones() ||
		live.vertexCausalBarriers["elapsed"] != newer ||
		live.PutVertexWithExpirationHLC("elapsed", "delayed", time.Time{}, old) {
		t.Fatal("the detached derived barrier was replaced by its weaker raw preimage")
	}

	if !live.PutVertexWithExpirationHLC(elapsedD4.Key, "revived", time.Time{}, newer) {
		t.Fatal("the materialized view resurrected an elapsed D4")
	}
	keys := StorageKeys[string]{Vertices: []string{elapsedD4.Key}}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return live.StoreRows(ctx, rows, snap, w, gen, keys)
	}); err != nil {
		t.Fatal(err)
	}
	live.StorageVertexRowsPublished(keys.Vertices)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		_, found, err := rows.GetFloor(view.Snapshot, view.Generation, elapsedD4)
		if err == nil && found {
			t.Fatal("the materialized write left an obsolete physical D4")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}

	normalized, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer normalized.Abort()
	if err := live.WriteStorageGeneration(ctx, rows, normalized); err != nil {
		t.Fatal(err)
	}
	recovered := NewGraphCacheWithStaging[string, string](0)
	if err := recovered.RestoreStagedStorage(ctx, rows, normalized, expired.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	deadline, _ := recovered.vertexTombstoneDeadlineLocked(liveD4.Key)
	if recovered.vertexTombstones != nil || !deadline.Equal(retention) {
		t.Fatal("normal hidden recovery retained a committed D4 stamp before publication")
	}
	selectGeneration(normalized, recovered)
	if !live.storage.readsSettledVertexBarriers() || !live.readsSettledVertexTombstones() ||
		live.vertexCausalBarriers != nil || live.vertexBarrierCount != 1 ||
		live.PutVertexWithExpirationHLC("elapsed", "delayed", time.Time{}, old) {
		t.Fatal("exact new selection did not retire the derived floor's mirror")
	}
	checkTombstone := func(g *GraphCache[string, string]) {
		t.Helper()
		if g.vertexTombstones != nil || g.vertexTombstoneEdits != nil || !g.CausalMetadataStats().OldestVertexRetentionDeadline.Equal(retention) {
			t.Fatal("selected D4 must retain only deadline membership")
		}
		before, err := g.appliedVertexPreimagesLocked(ctx, []string{liveD4.Key})
		if err != nil || before[liveD4.Key].tombstone.HLC != newer || !before[liveD4.Key].tombstone.Expiration.Equal(retention) {
			t.Fatalf("selected D4 preimage = %+v/%v", before[liveD4.Key], err)
		}
	}
	checkTombstone(live)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := graphstore.OpenExisting(ctx, dir, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	}()
	restored := NewGraphCacheWithStaging[string, string](0)
	if err := reopened.WithReadView(func(view *graphstore.ReadView) error {
		return restored.RestoreStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := restored.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	checkTombstone(restored)
}

func TestWholeStateInstallPublishesSnapshotEdgeInsertionOnce(t *testing.T) {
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
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	id := graphstore.SourceID{ContribID: [24]byte{1}}
	source := graphstore.Source{Weight: 7, HLC: hlc.Timestamp{WallNs: 1}}
	seed := func(gen uint64, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{Value: "tail"}),
			rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{Value: "head"}),
			rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen),
		)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error { return seed(gen, w) }); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	}()
	live := NewGraphCacheWithStaging[string, string](0)
	if err := live.RestoreStorage(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	descriptors := live.edges
	stats := live.CausalMetadataStats()
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
		return errors.Join(seed(gen, w), rows.PutEdge(w, gen, key, graphstore.Edge{}),
			rows.ReplaceSource(w, gen, key, id, nil, &source))
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	var insertion *graphstore.SnapshotEdgeInsertions[string]
	var base *ColdVertexSnapshotBase
	if err := target.InspectBase(ctx, func(active *graphstore.ReadView, staged graphstore.GenerationRows) error {
		var err error
		insertion, err = rows.CompareSnapshotEdgeInsertions(ctx, active.Rows(), staged, time.Now())
		if err != nil || insertion == nil {
			t.Fatalf("sealed Edge insertion = %v/%v", insertion, err)
		}
		base, err = live.CertifyColdVertexSnapshotBase(ctx, rows, active)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	config := live.NewStorageSnapshotCandidate()
	begin := func() *WholeStateInstall[string, string] {
		t.Helper()
		stage, err := live.BeginSnapshotEdgeInsertionsStorageGenerationInstall(config, base, insertion, nil)
		if err != nil {
			t.Fatal(err)
		}
		return stage
	}
	unselected := func() {
		t.Helper()
		if live.edges.bucket(key.Tail, key.Head) != nil {
			t.Fatal("unselected Edge owns a bucket")
		}
		for _, endpoint := range []string{key.Tail, key.Head} {
			if _, found := live.dict.lookup(endpoint); found {
				t.Fatal("unselected Edge owns a dictionary ID")
			}
		}
	}
	stage := begin()
	defer stage.Abort()
	stage.Commit()
	unselected()
	stage = begin()
	defer stage.Abort()
	denied := errors.New("test: deny Edge insertion selector")
	err = target.Publish(ctx, func(_, _ uint64, _ *tarp.Snapshot) error {
		unselected()
		return denied
	})
	stage.Abort()
	if !errors.Is(err, denied) {
		t.Fatalf("selector refusal = %v", err)
	}
	unselected()
	if err := db.WithReadView(func(active *graphstore.ReadView) error {
		if active.Generation != old.Generation || active.Revision != old.Revision {
			t.Fatal("selector refusal advanced the predecessor")
		}
		return rows.VerifyNoEdgeRows(ctx, active.Snapshot, active.Generation, key)
	}); err != nil {
		t.Fatal(err)
	}
	stage = begin()
	defer stage.Abort()
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	stage.CommitStorageGeneration()
	stage.CommitStorageGeneration()
	if live.edges != descriptors || live.EdgeCount() != 1 || live.CausalMetadataStats() != stats {
		t.Fatalf("selected Edge counters = %d/%+v; old causal stats %+v", live.EdgeCount(), live.CausalMetadataStats(), stats)
	}
	if weight, visible := live.GetWeight(key.Tail, key.Head); !visible || weight != source.Weight {
		t.Fatalf("selected Edge = %v/%t", weight, visible)
	}
	if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, key); err != nil {
		t.Fatal(err)
	}
	oracle := NewGraphCacheWithStaging[string, string](0)
	if err := db.WithReadView(func(active *graphstore.ReadView) error {
		tail, err := rows.GetTopologyDegree(active.Snapshot, active.Generation, key.Tail)
		if err != nil || tail != (graphstore.TopologyDegree{Out: 1}) {
			t.Fatalf("selected outgoing degree = %+v/%v", tail, err)
		}
		head, err := rows.GetTopologyDegree(active.Snapshot, active.Generation, key.Head)
		if err != nil || head != (graphstore.TopologyDegree{In: 1}) {
			t.Fatalf("selected incoming degree = %+v/%v", head, err)
		}
		return oracle.RestoreStorage(ctx, rows, active)
	}); err != nil {
		t.Fatal(err)
	}
	if weight, visible := oracle.GetWeight(key.Tail, key.Head); !visible || weight != source.Weight || oracle.EdgeCount() != live.EdgeCount() {
		t.Fatalf("detached restore does not match the installed Edge: %v/%t", weight, visible)
	}
}

func TestDetachedStorageGenerationAdoptsItsMaterializedEdgeDeadlines(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(100, 0).UTC()
	key := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: "tail", Head: "head"}
	before := graphstore.Floor{HLC: hlc.Timestamp{WallNs: 1}, Expiration: at.Add(time.Hour)}
	after := graphstore.Floor{HLC: hlc.Timestamp{WallNs: 2}, Expiration: at.Add(2 * time.Hour)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(rows.MarkSourceOrder(w, gen), rows.PutFloor(w, gen, key, before))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	live := NewGraphCacheWithStaging[string, string](0)
	live.applicationClock = func() time.Time { return at }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return live.restoreActiveStorage(ctx, rows, view, restoreStorageStartup|restoreStorageOmitEdgeDeadlinesStartup)
	}); err != nil {
		t.Fatal(err)
	}
	if err := live.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := live.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
		return errors.Join(rows.MarkSourceOrder(w, gen), rows.MarkIncomingEdgeIndex(w, gen), rows.PutFloor(w, gen, key, after))
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	candidate := live.NewStorageSnapshotCandidate()
	if err := candidate.RestoreStagedStorage(ctx, rows, target, at); err != nil {
		t.Fatal(err)
	}
	stage, err := live.BeginRestoredStorageGenerationInstall(candidate, target)
	if err != nil {
		t.Fatal(err)
	}
	stage.Abort()
	if !live.storage.omitsSettledEdgeTombstoneDeadlines || live.edgeTombstoneDeadlines.Len() != 0 {
		t.Fatal("aborted selection changed the original D4 residency")
	}
	stage, err = live.BeginRestoredStorageGenerationInstall(candidate, target)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	expected := live.AppliedTombstoneWitnesses()
	published, err := target.PublishWithTombstoneWitnesses(ctx, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	stage.CommitStorageGeneration()
	if err := live.StorageEdgeTombstonesPublished(expected.Edge, published.Edge); err != nil {
		t.Fatal(err)
	}
	entry, ok := live.edgeTombstoneLocked(EdgeKey[string]{Tail: key.Tail, Head: key.Head})
	if live.storage.omitsSettledEdgeTombstoneDeadlines || !ok || !entry.matchesFloor(after) ||
		!live.CausalMetadataStats().OldestEdgeRetentionDeadline.Equal(after.Expiration) {
		t.Fatal("selected detached generation did not adopt its materialized D4")
	}
	if floor, found, err := rows.GetFloor(old.Snapshot, old.Generation, key); err != nil || !found || floor.HLC != before.HLC || !floor.Expiration.Equal(before.Expiration) {
		t.Fatalf("old durable Edge floor = %+v/%t/%v", floor, found, err)
	}
}

func TestGraphOnlyStorageGenerationInstallRetainsSparseProjection(t *testing.T) {
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	db, err := graphstore.Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Second)
	deadline := at.Add(time.Hour)
	older, newer := hlc.Timestamp{WallNs: at.UnixNano() - 2, NodeID: node}, hlc.Timestamp{WallNs: at.UnixNano() - 1, NodeID: node}
	tail, head := "old-tail", "old-head"
	seed := map[string]graphstore.Vertex[string]{
		tail: {Value: "tail payload", Expiration: deadline, HLC: older}, head: {Value: "head payload", HLC: older},
		"keep": {Value: "old payload", HLC: older}, "delete": {Value: "old removed payload", HLC: older},
		"finite": {Value: "finite", Expiration: deadline, HLC: older},
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for key, vertex := range seed {
			if err := rows.PutVertex(w, gen, key, vertex); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	restore := func(db *graphstore.DB) *GraphCache[string, string] {
		t.Helper()
		graph := NewGraphCacheWithStaging[string, string](0)
		graph.applicationClock = func() time.Time { return at }
		EnableStorageKeyPrefixIndex(graph)
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
		}); err != nil {
			t.Fatal(err)
		}
		if err := graph.CompleteStorageRecovery(ctx); err != nil {
			t.Fatal(err)
		}
		return graph
	}
	live := restore(db)
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	base, err := live.CertifyColdVertexSnapshotBase(ctx, rows, old)
	if err != nil || !base.CanReuseDescriptors(old) {
		t.Fatalf("sparse seed could not certify exact prior cut: %v/%v", base, err)
	}
	key := graphstore.EdgeKey[string]{Tail: tail, Head: head}
	prepare := func() (*graphstore.Generation, *GraphCache[string, string]) {
		t.Helper()
		target, err := db.BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(target.Abort)
		replay, eligible, err := BeginVertexGraphSnapshot(ctx, rows, target, at, base)
		if err != nil || !eligible {
			t.Fatalf("seeded hidden replay = %t/%v", eligible, err)
		}
		defer func() { _ = replay.Close() }()
		if err := replay.Seed(live); err != nil {
			t.Fatal(err)
		}
		if err := replay.VertexTombstone(SnapshotVertexTombstone[string]{Key: "delete", HLC: newer, Expiration: deadline}); err != nil {
			t.Fatal(err)
		}
		for _, vertex := range []SnapshotVertex[string, string]{{Key: "keep", Value: "new payload", HLC: newer}, {Key: "new", Value: "isolated", HLC: newer}} {
			if err := replay.Vertex(vertex); err != nil {
				t.Fatal(err)
			}
		}
		if err := replay.Edge(key, true, func(yield func(SnapshotContribution) error) error {
			return yield(SnapshotContribution{Weight: 3, HLC: newer, ContribID: ContribID{1}})
		}); err != nil {
			t.Fatal(err)
		}
		if err := replay.Finish(); err != nil {
			t.Fatal(err)
		}
		candidate, searchErr, err := live.PrepareGraphOnlyStorageSnapshotCandidate(ctx, rows, target, at)
		if err != nil || searchErr != nil {
			t.Fatalf("prepare detached GraphOnly cut: %v/%v", err, searchErr)
		}
		if !candidate.OmitsPermanentIsolatedVertices() || candidate.VertexCount() != 5 || candidate.vertices.Count() != 2 || candidate.prefixIndex != nil {
			t.Fatalf("staging materialized wrong descriptors: applied=%d resident=%d", candidate.VertexCount(), candidate.vertices.Count())
		}
		return target, candidate
	}
	first, abandoned := prepare()
	first.Abort()
	target, candidate := prepare()
	dense := live.NewStorageSnapshotCandidate()
	if searchErr, err := dense.restoreStagedGraphOnlyStorage(ctx, rows, target, at, restoreStorageGraphOnlySnapshot); searchErr != nil || err != nil {
		t.Fatalf("prepare dense comparison candidate: %v/%v", searchErr, err)
	}
	if stage, err := live.BeginRestoredStorageGenerationInstall(dense, target); !errors.Is(err, graphstore.ErrGenerationChanged) {
		stage.Abort()
		t.Fatalf("sparse receiver admitted dense replacement: %v", err)
	}
	permanentOnly := live.NewStorageSnapshotCandidate()
	if searchErr, err := permanentOnly.restoreStagedGraphOnlyStorage(ctx, rows, target, at, restoreStorageSparseGraphOnlySnapshot); searchErr != nil || err != nil {
		t.Fatalf("prepare permanent-only comparison candidate: %v/%v", searchErr, err)
	}
	if stage, err := live.BeginRestoredStorageGenerationInstall(permanentOnly, target); !errors.Is(err, graphstore.ErrGenerationChanged) {
		stage.Abort()
		t.Fatalf("finite sparse receiver admitted mismatched omission policy: %v", err)
	}
	if stage, err := live.BeginRestoredStorageGenerationInstall(abandoned, target); !errors.Is(err, graphstore.ErrGenerationChanged) {
		stage.Abort()
		t.Fatalf("abandoned GraphOnly cut met a later selector: %v", err)
	}
	if stage, err := live.BeginWholeStateInstall(candidate); !errors.Is(err, graphstore.ErrGenerationChanged) {
		stage.Abort()
		t.Fatalf("sparse projection staged without durable selector: %v", err)
	}
	begin := func() *WholeStateInstall[string, string] {
		t.Helper()
		stage, err := live.BeginRestoredStorageGenerationInstall(candidate, target)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stage.Abort)
		return stage
	}
	assertBefore := func() {
		t.Helper()
		if value, found, err := live.ReadVertex("keep"); err != nil || !found || value != "old payload" || live.vertices.Count() != 0 {
			t.Fatalf("rejected Snapshot changed old sparse projection: %q/%t/%v resident=%d", value, found, err, live.vertices.Count())
		}
	}
	begin().Commit() // A memory-only Commit must roll back this stage.
	assertBefore()
	denied := errors.New("test: refuse durable selector")
	stage := begin()
	if err := target.Publish(ctx, func(_, _ uint64, _ *tarp.Snapshot) error { return denied }); !errors.Is(err, denied) {
		t.Fatalf("selector refusal = %v", err)
	}
	stage.Abort()
	assertBefore()
	stage = begin()
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	stage.CommitStorageGeneration()
	checkSelected := func(graph *GraphCache[string, string]) {
		t.Helper()
		if !graph.OmitsPermanentIsolatedVertices() || graph.VertexCount() != 5 || graph.vertices.Count() != 2 || graph.VertexHLCCount() != 0 {
			t.Fatalf("selected sparse membership: applied=%d resident=%d clocks=%d", graph.VertexCount(), graph.vertices.Count(), graph.VertexHLCCount())
		}
		for key, want := range map[string]string{"keep": "new payload", "new": "isolated", tail: "tail payload", head: "head payload", "finite": "finite"} {
			if got, found, err := graph.ReadVertex(key); err != nil || !found || got != want {
				t.Fatalf("rebound point read %q = %q/%t/%v", key, got, found, err)
			}
		}
		if _, found, err := graph.ReadVertex("delete"); err != nil || found {
			t.Fatalf("selected Delete leaked its old row: %t/%v", found, err)
		}
		if weight, found := graph.GetWeight(tail, head); !found || weight != 3 {
			t.Fatalf("selected protected Edge = %g/%t", weight, found)
		}
	}
	checkSelected(live)
	if before, found, err := rows.GetVertex(old.Snapshot, old.Generation, "keep"); err != nil || !found || before != seed["keep"] {
		t.Fatalf("old pin did not retain original payload and HLC: %+v/%t/%v", before, found, err)
	}
	if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, key); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		meta, found, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, "keep")
		if err != nil || !found || meta.HLC != newer || view.Generation != target.ID() {
			t.Fatalf("selected durable HLC/cut = %+v/%t/%v generation=%d", meta, found, err, view.Generation)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := graphstore.OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	checkSelected(restore(reopened))
}

func TestReceiptStorageSnapshotKeepsSparseProjection(t *testing.T) {
	for _, method := range []string{"detached", "selected rebuild", "materialized archive"} {
		t.Run(method, func(t *testing.T) {
			ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
			db, err := graphstore.Open(ctx, dir, node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, sizedReceiptVertexCodec{})
			if err != nil {
				t.Fatal(err)
			}
			// A second wall-clock sample would reject the finite archived row.
			at := time.Unix(200_000_000, 0).UTC()
			deadline := at.Add(time.Hour)
			large := strings.Repeat("r", maxOmittedReceiptVertexPayload+1)
			stamp := hlc.Timestamp{WallNs: at.UnixNano(), NodeID: node}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(rows.MarkSourceOrder(w, gen), rows.PutVertex(w, gen, "old", graphstore.Vertex[string]{Value: large, HLC: stamp}))
			}); err != nil {
				t.Fatal(err)
			}
			restore := func() *GraphCache[string, string] {
				t.Helper()
				graph := NewGraphCacheWithStaging[string, string](0)
				graph.applicationClock = func() time.Time { return at }
				EnableStorageKeyPrefixIndex(graph)
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					return graph.RestoreReceiptStorageForServing(ctx, rows, view)
				}); err != nil {
					t.Fatal(err)
				}
				if err := graph.CompleteStorageRecovery(ctx); err != nil {
					t.Fatal(err)
				}
				return graph
			}
			live := restore()
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			base, err := live.CertifyColdVertexSnapshotBase(ctx, rows, old)
			if err != nil || !base.CanReuseDescriptors(old) {
				t.Fatalf("certify old sparse Receipt Graph: %v", err)
			}
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			candidate := live.NewStorageSnapshotCandidate()
			if method == "materialized archive" {
				archive := live.NewStorageSnapshotCandidate()
				archive.applicationClock = func() time.Time { return at }
				if !archive.PutVertexWithExpirationHLC("large", large, time.Time{}, stamp) ||
					!archive.PutVertexWithExpirationHLC("small", "finite", deadline, stamp) {
					t.Fatal("archive replay refused its original Vertices")
				}
				samples := 0
				archive.applicationClock = func() time.Time {
					samples++
					return at.Add(time.Duration(samples-1) * time.Hour)
				}
				candidate, err = live.PrepareReceiptStorageSnapshotCandidate(ctx, archive, rows, target, time.Time{})
				if err != nil || candidate == archive || archive.storage != nil || archive.vertices.Count() != 2 || samples != 1 {
					t.Fatalf("archive export samples=%d original possible to retry=%t error=%v", samples, archive.storage == nil, err)
				}
			} else if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
				edge := graphstore.EdgeKey[string]{Tail: "large", Head: "small"}
				return errors.Join(
					rows.PutVertex(w, gen, "large", graphstore.Vertex[string]{Value: large, HLC: stamp}),
					rows.PutVertex(w, gen, "small", graphstore.Vertex[string]{Value: "finite", Expiration: deadline, HLC: stamp}),
					rows.PutEdge(w, gen, edge, graphstore.Edge{HLC: stamp}),
					rows.MarkSourceOrder(w, gen), rows.MarkIncomingEdgeIndex(w, gen),
				)
			}); err != nil {
				t.Fatal(err)
			}
			if err := target.BuildTopologyStats(ctx); err != nil {
				t.Fatal(err)
			}
			var begin func() (func(), func() error)
			if method == "selected rebuild" {
				if err := rows.SealStagedGraph(ctx, target, at); err != nil {
					t.Fatal(err)
				}
				begin = func() (func(), func() error) {
					t.Helper()
					stage, err := live.BeginSelectedReceiptStorageRebuild(candidate, base, target, at)
					if err != nil {
						t.Fatal(err)
					}
					return stage.Abort, func() error { return stage.Complete(ctx) }
				}
			} else {
				if method == "detached" {
					candidate, err = live.PrepareReceiptStorageSnapshotCandidate(ctx, candidate, rows, target, at)
					if err != nil {
						t.Fatal(err)
					}
				}
				begin = func() (func(), func() error) {
					t.Helper()
					stage, err := live.BeginRestoredStorageGenerationInstall(candidate, target)
					if err != nil {
						t.Fatal(err)
					}
					return stage.Abort, func() error {
						stage.CommitStorageGeneration()
						return nil
					}
				}
			}
			abort, _ := begin()
			denied := errors.New("test: Receipt selector refused")
			err = target.Publish(ctx, func(_, _ uint64, _ *tarp.Snapshot) error { return denied })
			abort()
			if _, found := live.storage.largeVertexDescriptors["old"]; !errors.Is(err, denied) || !found || len(live.storage.largeVertexDescriptors) != 1 {
				t.Fatalf("rejected selector changed old oversized slot: %v / %v", err, live.storage.largeVertexDescriptors)
			}
			abort, commit := begin()
			defer abort()
			if err := target.Publish(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if err := commit(); err != nil {
				t.Fatal(err)
			}
			check := func(graph *GraphCache[string, string]) {
				t.Helper()
				_, retained := graph.storage.largeVertexDescriptors["large"]
				if graph.VertexCount() != 2 || graph.vertices.Count() != 1 || graph.EdgeCount() != 0 ||
					!retained || len(graph.storage.largeVertexDescriptors) != 1 || graph.VertexHLCCount() != 0 {
					t.Fatalf("Receipt projection counts: applied=%d resident=%d edges=%d retained=%v clocks=%d", graph.VertexCount(), graph.vertices.Count(), graph.EdgeCount(), graph.storage.largeVertexDescriptors, graph.VertexHLCCount())
				}
				values := make(map[string]string)
				graph.mu.RLock()
				err := graph.visitStoredVerticesLocked(ctx, []string{"large", "small"}, at, func(key, value string, found bool) {
					if found {
						values[key] = value
					}
				})
				graph.mu.RUnlock()
				if err != nil || values["large"] != large || values["small"] != "finite" {
					t.Fatalf("selected payload size = %d/%d, err=%v", len(values["large"]), len(values["small"]), err)
				}
			}
			check(live)
			if vertex, found, err := rows.GetVertex(old.Snapshot, old.Generation, "old"); err != nil || !found || vertex.Value != large || vertex.HLC != stamp {
				t.Fatalf("old pin changed: len=%d, present=%t, %v", len(vertex.Value), found, err)
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, err = graphstore.OpenExisting(ctx, dir, node)
			if err != nil {
				t.Fatal(err)
			}
			check(restore())
		})
	}
}
