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
	legacy, err := live.BeginWholeStateInstall(input)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Abort()
	if !live.hasVertexDictionaryRefs() || live.dict.len() != 1 || live.edges.df == nil {
		t.Fatal("standalone candidate lost its dictionary ownership during selection")
	}
	legacy.Abort()
	if live.hasVertexDictionaryRefs() || live.dict.len() != 0 || live.edges.df != nil {
		t.Fatal("aborted selection did not restore the edge-owned dictionary")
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
