package graphcache

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
	"github.com/anaregdesign/tarp"
)

func TestStagedGraphSealSharesRestoreValidation(t *testing.T) {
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
	writeRows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := graphstore.NewValidatedRows[string, string](tarp.StringCodec{}, tarp.StringCodec{}, func(key, value string, _ time.Time) error {
		if key != value {
			return fmt.Errorf("%w: payload does not match its Vertex key", graphstore.ErrInvalidRow)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(100, 5).UTC()
	edge := graphstore.EdgeKey[string]{Tail: "expired", Head: "present"}
	stamp := hlc.Timestamp{WallNs: 10, NodeID: hlc.NodeID{1}}
	for _, tc := range []struct {
		name, value string
		wantErr     error
	}{
		{name: "valid physical elapsed payload and empty Edge", value: edge.Tail},
		{name: "bad elapsed payload must still be validated", value: "wrong", wantErr: graphstore.ErrInvalidRow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
				return errors.Join(
					writeRows.PutVertex(w, gen, edge.Tail, graphstore.Vertex[string]{Value: tc.value, HLC: stamp, Expiration: at}),
					writeRows.PutVertex(w, gen, edge.Head, graphstore.Vertex[string]{Value: edge.Head}),
					writeRows.PutEdge(w, gen, edge, graphstore.Edge{HLC: stamp}),
					writeRows.MarkIncomingEdgeIndex(w, gen), writeRows.MarkSourceOrder(w, gen),
				)
			}); err != nil {
				t.Fatal(err)
			}
			if err := target.BuildTopologyStats(ctx); err != nil {
				t.Fatal(err)
			}
			receipt := NewGraphCacheWithStaging[string, string](0)
			receiptErr := receipt.restoreStagedTestGraph(ctx, rows, target, at)
			graphOnly := NewGraphCacheWithStaging[string, string](0)
			_, searchErr, graphOnlyErr := graphOnly.PrepareGraphOnlyStorageSnapshotCandidate(ctx, rows, target, at)
			verifyErr := rows.SealStagedGraph(ctx, target, at)
			if !errors.Is(verifyErr, tc.wantErr) || !errors.Is(receiptErr, tc.wantErr) || !errors.Is(graphOnlyErr, tc.wantErr) || searchErr != nil {
				t.Fatalf("seal/Receipt/GraphOnly/Search validation = %v/%v/%v/%v, want %v", verifyErr, receiptErr, graphOnlyErr, searchErr, tc.wantErr)
			}
		})
	}
}

func TestServingRestoreInstallsOnlyCommittedVertexExpiryFloors(t *testing.T) {
	for _, certified := range []bool{false, true} {
		t.Run(fmt.Sprintf("certified=%t", certified), func(t *testing.T) {
			testServingRestoreInstallsOnlyCommittedVertexExpiryFloors(t, certified)
		})
	}
}

func testServingRestoreInstallsOnlyCommittedVertexExpiryFloors(t *testing.T, certified bool) {
	t.Helper()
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
	const wave = 257 // More than two bounded Vertex expiry chunks.
	at := time.Unix(1000, 0).UTC()
	stamp, low, high := hlc.Timestamp{WallNs: 2}, hlc.Timestamp{WallNs: 1}, hlc.Timestamp{WallNs: 4}
	key := func(i int) string { return fmt.Sprintf("elapsed:%03d", i) }
	barrier := func(k string) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: k}
	}
	tombstone := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key(2)}
	expiredTombstone := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key(3)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for i := range wave {
			if err := rows.PutVertex(w, gen, key(i), graphstore.Vertex[string]{Value: "elapsed", Expiration: at, HLC: stamp}); err != nil {
				return err
			}
		}
		return errors.Join(
			rows.PutVertex(w, gen, "live", graphstore.Vertex[string]{Value: "kept", HLC: stamp}),
			rows.PutVertex(w, gen, "clockless", graphstore.Vertex[string]{Expiration: at}),
			rows.PutFloor(w, gen, barrier(key(0)), graphstore.Floor{HLC: low}),
			rows.PutFloor(w, gen, barrier(key(1)), graphstore.Floor{HLC: high}),
			rows.PutFloor(w, gen, tombstone, graphstore.Floor{HLC: stamp, Expiration: at.Add(time.Hour)}),
			rows.PutFloor(w, gen, expiredTombstone, graphstore.Floor{HLC: stamp, Expiration: at}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if certified {
		if err := db.EnsureVertexTombstoneDeadlines(ctx); err != nil {
			t.Fatal(err)
		}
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
	now := at
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.applicationClock = func() time.Time { return now }
	if err := graph.RestoreStorageForServing(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	checkPending := func() {
		t.Helper()
		if count, _ := graph.CausalBarrierCounts(); count != 2 || graph.VertexCount() != 1 ||
			graph.CausalMetadataStats().VertexEntries != 4 || !graph.storage.recoveryVertexFloorsPending {
			t.Fatalf("validation retained synthetic floors: barriers=%d, stats=%+v", count, graph.CausalMetadataStats())
		}
		if certified && (!graph.durableVertexTombstones.active || graph.durableVertexTombstones.count != 1 ||
			graph.vertexTombstoneDeadlines.entries != nil || graph.vertexTombstoneDeadlines.positions != nil ||
			graph.storage.recoveryVertexTombstones != nil) {
			t.Fatal("certified private startup built a D4 heap or retained its borrowed cut")
		}
	}
	checkPending()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := graph.CompleteStorageRecovery(canceled); !errors.Is(err, context.Canceled) || graph.StorageError() != nil {
		t.Fatalf("canceled completion = %v, fault = %v", err, graph.StorageError())
	}
	checkPending()
	now = at.Add(-time.Second)
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if count, _ := graph.CausalBarrierCounts(); count != wave || graph.storage.recoveryExpired || graph.storage.recoveryVertexFloorsPending ||
		graph.CausalMetadataStats().VertexEntries != wave+1 || graph.VertexCount() != 1 || graph.VertexHLCCount() != 0 {
		t.Fatalf("completion installed wrong Vertex state: barriers=%d, stats=%+v", count, graph.CausalMetadataStats())
	}
	if graph.vertexCausalBarriers != nil || graph.vertexBarrierEdits != nil {
		t.Fatal("startup retained settled floors in the applied maps")
	}
	if certified {
		if err := graph.CertifyStorageVertexTombstones(ctx); err != nil {
			t.Fatal(err)
		}
		if !graph.AppliedVertexTombstoneWitness().Certified() || graph.vertexTombstoneDeadlines.Len() != 0 {
			t.Fatal("owned startup reinstated per-row D4 state")
		}
	}
	if floor, found, err := rows.GetFloor(old.Snapshot, old.Generation, expiredTombstone); err != nil || !found || !floor.Expiration.Equal(at) {
		t.Fatalf("startup reclamation changed the old D4 pin: %+v/%t/%v", floor, found, err)
	}
	if err := db.WithReadView(func(active *graphstore.ReadView) error {
		if _, found, err := rows.GetFloor(active.Snapshot, active.Generation, expiredTombstone); err != nil || found {
			t.Fatalf("startup preserved the elapsed physical D4: %t/%v", found, err)
		}
		for i := range wave {
			want := stamp
			if i == 1 {
				want = high
			}
			floor, found, err := rows.GetFloor(active.Snapshot, active.Generation, barrier(key(i)))
			if err != nil || !found || floor.HLC != want {
				t.Fatalf("settled D3 %q = %+v/%t/%v, want %v", key(i), floor, found, err, want)
			}
			if _, found, err := rows.GetVertexMetadata(active.Snapshot, active.Generation, key(i)); err != nil || found {
				t.Fatalf("elapsed Vertex remains %q: %t/%v", key(i), found, err)
			}
		}
		if mark, err := graphstore.VertexExpiryWatermark(ctx, active.Snapshot, active.Generation); err != nil || !mark.Equal(at) {
			t.Fatalf("expiry watermark = %v/%v", mark, err)
		}
		reopened := NewGraphCacheWithStaging[string, string](time.Hour)
		reopened.applicationClock = func() time.Time { return now }
		if err := reopened.RestoreStorageForServing(ctx, rows, active); err != nil {
			return err
		}
		if reopened.storage.recoveryVertexFloorsPending || reopened.VertexCount() != 1 || reopened.vertexCausalBarriers != nil || reopened.CausalMetadataStats() != graph.CausalMetadataStats() {
			t.Fatal("reopen before the original deadline resurrected expired state or changed causal usage")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if v, found, err := rows.GetVertex(old.Snapshot, old.Generation, key(0)); err != nil || !found || v.HLC != stamp {
		t.Fatalf("pre-recovery pin lost its Vertex: %+v/%t/%v", v, found, err)
	}
}

func TestGraphOnlyStorageCandidatePreservesEmptyPhysicalBucket(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	node := hlc.NodeID{1}
	db, err := graphstore.Open(ctx, dir, node)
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
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	}()
	now := time.Unix(100, 0)
	live := NewGraphCacheWithStaging[string, string](0)
	live.applicationClock = func() time.Time { return now }
	if err := live.RestoreStorage(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	header := graphstore.Edge{HLC: hlc.Timestamp{WallNs: 5, NodeID: node}, LastOrdinal: 9}
	floor := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
	prepare := func() (*graphstore.Generation, *GraphCache[string, string]) {
		t.Helper()
		target, err := db.BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(target.Abort)
		if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
			return errors.Join(rows.PutEdge(w, gen, key, header), rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen))
		}); err != nil {
			t.Fatal(err)
		}
		if err := target.BuildTopologyStats(ctx); err != nil {
			t.Fatal(err)
		}
		candidate := live.NewStorageSnapshotCandidate()
		if searchErr, err := candidate.restoreStagedGraphOnlyStorage(ctx, rows, target, now, restoreStorageGraphOnlySnapshot); searchErr != nil || err != nil {
			t.Fatalf("empty descriptor staging = %v/%v", searchErr, err)
		}
		bucket := candidate.edges.bucket(key.Tail, key.Head)
		if bucket == nil || !bucket.cold || bucket.lastHLC != header.HLC || bucket.lastOrdinal != header.LastOrdinal || bucket.fold.Count != 0 ||
			len(candidate.edgeCausalBarriers) != 0 {
			t.Fatalf("candidate changed empty physical bucket: %+v", bucket)
		}
		head, found := candidate.dict.lookup(key.Head)
		if !found || candidate.edges.docFreq(head) != 1 || candidate.edges.df != nil {
			t.Fatal("the empty physical Edge must count toward structural DF")
		}
		return target, candidate
	}
	target, candidate := prepare()
	rejected, err := live.BeginWholeStateInstall(candidate)
	if err != nil {
		t.Fatal(err)
	}
	defer rejected.Abort()
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := target.Publish(cancelled, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled selection = %v", err)
	}
	rejected.Abort()
	target.Abort()
	if live.edges.bucket(key.Tail, key.Head) != nil || len(live.edgeCausalBarriers) != 0 {
		t.Fatal("canceled selection installed the empty descriptor")
	}
	target, candidate = prepare()
	installed, err := live.BeginWholeStateInstall(candidate)
	if err != nil {
		t.Fatal(err)
	}
	defer installed.Abort()
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	installed.CommitStorageGeneration()
	if _, found, err := rows.GetEdge(old.Snapshot, old.Generation, key); err != nil || found {
		t.Fatalf("pinned old cut saw empty bucket: %t/%v", found, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	active, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	matches, compareErr := live.MatchesCleanStorageGeneration(ctx, rows, active)
	if err := errors.Join(compareErr, active.Close()); !matches || err != nil {
		t.Fatalf("selected empty descriptor does not match storage: %t/%v", matches, err)
	}
	if !live.ApplyEdgeCausalBarrierHLC(key.Tail, key.Head, header.HLC) || live.edges.bucket(key.Tail, key.Head) != nil ||
		live.edgeCausalBarriers[key] != header.HLC {
		t.Fatal("equal reset did not retire the selected empty bucket")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := graphstore.Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := restarted.Close(); err != nil {
			t.Error(err)
		}
	}()
	active, err = restarted.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := active.Close(); err != nil {
			t.Error(err)
		}
	}()
	got, found, err := rows.GetEdge(active.Snapshot, active.Generation, key)
	if err != nil || !found || got != header {
		t.Fatalf("reopened physical header = %+v/%t/%v", got, found, err)
	}
	if _, found, err := rows.GetFloor(active.Snapshot, active.Generation, floor); err != nil || found {
		t.Fatalf("reopening changed the physical floor: %t/%v", found, err)
	}
	reopened := NewGraphCacheWithStaging[string, string](0)
	if err := reopened.RestoreStorage(ctx, rows, active); err != nil {
		t.Fatal(err)
	}
	if reopened.edges.bucket(key.Tail, key.Head) != nil || reopened.edgeCausalBarriers[key] != header.HLC || !reopened.storage.recoveryExpired {
		t.Fatal("startup did not retain its existing empty bucket reclamation behavior")
	}
}

func TestGraphOnlyStorageCandidateKeepsGraphAfterSearchLimit(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(100, 0)
	live := NewGraphCacheWithStaging[string, string](3 * time.Hour)
	EnablePrefixIndex(live)
	live.RetainDanglingEdgeHistory()
	limits := CausalMetadataLimits{MaxVertexEntries: 20, MaxEdgeEntries: 30}
	live.SetCausalMetadataLimits(limits)
	live.SetGCEdgeBudget(23)
	live.EnableSearchIndex(textExtract, compareStringID, WithoutSearchPositions(),
		WithSearchAnalysisLimits(search.SearchAnalysisLimits{MaxDocumentBytes: 8}))
	if !live.PutVertexWithExpirationHLC("prior", "old", time.Time{}, hlc.Timestamp{}) {
		t.Fatal("live oracle setup")
	}
	candidate := live.NewStorageSnapshotCandidate()
	if candidate.defaultTTL != live.defaultTTL || candidate.causalLimits != limits || candidate.gcEdgeBudget != 23 ||
		!candidate.retainDanglingEdgeHistory || candidate.prefixKeys == nil || !candidate.SupportsMutationStaging() {
		t.Fatal("candidate lost receiver policy")
	}
	if candidate.storage != nil || candidate.vertices.Count() != 0 || candidate.searchIndex == live.searchIndex {
		t.Fatal("candidate retained shared serving state")
	}
	if _, docs := candidate.SearchIndexStats(); docs != 0 {
		t.Fatalf("candidate already has %d Search documents", docs)
	}
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	stage, eligible, err := BeginInitialGraphSnapshot(ctx, rows, target, now)
	if err != nil || !eligible {
		t.Fatalf("initial staging eligible=%t %v", eligible, err)
	}
	tooLarge := strings.Repeat("a", 9)
	for _, vertex := range []SnapshotVertex[string, string]{
		{Key: "a", Value: tooLarge},
		{Key: "b", Value: "later"},
	} {
		if err := stage.Vertex(vertex); err != nil {
			t.Fatal(err)
		}
	}
	if err := stage.Finish(); err != nil {
		t.Fatal(err)
	}
	var limit *search.AnalysisLimitError
	searchErr, err := candidate.restoreStagedGraphOnlyStorage(ctx, rows, target, now, restoreStorageGraphOnlySnapshot)
	if err != nil || !errors.As(searchErr, &limit) || limit.Kind != search.LimitDocumentBytes {
		t.Fatalf("graph-only recovery graph=%v Search=%v", err, searchErr)
	}
	if candidate.vertices.Count() != 2 || candidate.SearchIndexMemoryStats().Health != search.IndexIncomplete {
		t.Fatal("Search failure discarded graph rows or advertised partial postings")
	}
	strict := live.NewStorageSnapshotCandidate()
	if err := strict.restoreStagedTestGraph(ctx, rows, target, now); !errors.As(err, &limit) {
		t.Fatalf("strict staged recovery accepted oversized Search input: %v", err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"a": tooLarge, "b": "later"} {
		value, found, err := candidate.ReadVertex(key)
		if err != nil || !found || value != want {
			t.Fatalf("published Vertex %q = %q/%t/%v", key, value, found, err)
		}
	}
	if _, docs := live.SearchIndexStats(); docs != 1 {
		t.Fatal("the detached projection changed the live Search")
	}
}

func TestRestoreStorageUsesEdgeOwnedDictionary(t *testing.T) {
	ctx := t.Context()
	node := hlc.NodeID{1}
	db, err := graphstore.Open(ctx, t.TempDir(), node)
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
	const isolated = 1024
	vertexKey := func(i int) string { return "isolated:" + strconv.Itoa(i) }
	pair := EdgeKey[string]{Tail: "tail:" + strings.Repeat("t", 256), Head: "head:" + strings.Repeat("h", 256)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for i := range isolated {
			if err := rows.PutVertex(w, gen, vertexKey(i), graphstore.Vertex[string]{Value: "isolated"}); err != nil {
				return err
			}
		}
		if err := rows.PutEdge(w, gen, pair, graphstore.Edge{}); err != nil {
			return err
		}
		return errors.Join(
			rows.PutVertex(w, gen, pair.Tail, graphstore.Vertex[string]{Value: "tail"}),
			rows.PutVertex(w, gen, pair.Head, graphstore.Vertex[string]{Value: "head"}),
			rows.ReplaceSource(w, gen, pair, graphstore.SourceID{}, nil, &graphstore.Source{Weight: 3}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](0)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return c.RestoreStorage(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	checkSize := func(want int) {
		t.Helper()
		if got := c.dict.len(); got != want {
			t.Fatalf("dictionary has %d keys, want %d", got, want)
		}
	}
	checkSize(2)
	if len(c.dict.reverse) != 2 || c.vertices.Count() != isolated+2 {
		t.Fatalf("reverse dictionary slots / Vertex descriptors = %d/%d", len(c.dict.reverse), c.vertices.Count())
	}
	sharedKeys := 0
	c.vertices.RangeAt(time.Now(), func(key, _ string, _ time.Time) bool {
		if key == pair.Tail || key == pair.Head {
			if unsafe.StringData(key) != unsafe.StringData(c.dict.canonicalKey(key)) {
				t.Fatalf("connected Vertex %q retained a separate copy of its key", key[:5])
			}
			sharedKeys++
		}
		return true
	})
	if sharedKeys != 2 {
		t.Fatalf("shared endpoint keys = %d/2", sharedKeys)
	}
	if weight, ok := c.GetWeight(pair.Tail, pair.Head); !ok || weight != 3 {
		t.Fatalf("restored Edge = %v/%t", weight, ok)
	}

	stamp := hlc.Timestamp{WallNs: time.Now().UnixNano(), NodeID: node}
	tx, err := c.BeginVertexDelete([]string{pair.Tail, vertexKey(0)}, stamp, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	checkSize(2)
	tx.Abort()
	if weight, ok := c.GetWeight(pair.Tail, pair.Head); !ok || weight != 3 {
		t.Fatalf("Edge after staged Vertex rollback = %v/%t", weight, ok)
	}
	if value, ok := c.GetVertex(vertexKey(0)); !ok || value != "isolated" {
		t.Fatalf("isolated Vertex after staged rollback = %q/%t", value, ok)
	}
	if !c.DeleteEdge(pair.Tail, pair.Head) {
		t.Fatal("delete final bucket")
	}
	checkSize(0)
	if value, ok := c.GetVertex(pair.Tail); !ok || value != "tail" {
		t.Fatalf("Edge removal affected its Vertex = %q/%t", value, ok)
	}
	c.AddEdgeWithExpiration(vertexKey(0), vertexKey(0), 7, time.Time{})
	checkSize(1)
	if weight, ok := c.GetWeight(vertexKey(0), vertexKey(0)); !ok || weight != 7 {
		t.Fatalf("self-loop on formerly isolated Vertex = %v/%t", weight, ok)
	}
	if !c.DeleteEdge(vertexKey(0), vertexKey(0)) {
		t.Fatal("delete self-loop")
	}
	checkSize(0)
}

func TestRestoreStorageDerivesIncomingDegreeFromEndpoints(t *testing.T) {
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
	vertices := []string{"root", "peer", "shared", "other", "pending", "old-tail", "old-head", "new-tail", "new-head"}
	edges := []struct {
		tail, head string
		weight     float32
	}{
		{"root", "shared", 7},
		{"peer", "shared", 3},
		{"shared", "shared", 2},
		{"shared", "other", 3},
		{"root", "other", 6},
		{"old-tail", "old-head", 1},
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range vertices {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key}); err != nil {
				return err
			}
		}
		for _, edge := range edges {
			key := graphstore.EdgeKey[string]{Tail: edge.tail, Head: edge.head}
			if err := putTestResetEdge(rows, w, gen, key, graphstore.Edge{}, graphstore.Source{Weight: edge.weight}); err != nil {
				return err
			}
		}
		return rows.MarkSourceOrder(w, gen)
	}); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](0)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return c.RestoreStorage(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	ram := NewGraphCache[string, string](0)
	for _, key := range vertices {
		if err := ram.PutVertexWithExpiration(key, key, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, edge := range edges {
		ram.PutEdgeWithExpiration(edge.tail, edge.head, edge.weight, time.Time{})
	}
	checkDegree := func(key string, expected int) vertexID {
		t.Helper()
		id, found := c.dict.lookup(key)
		if !found {
			t.Fatalf("expected an endpoint ID for %q", key)
		}
		if got := c.edges.docFreq(id); got != expected {
			t.Fatalf("DF for %q = %d, want %d", key, got, expected)
		}
		return id
	}
	checkScoring := func() {
		t.Helper()
		for _, weighting := range []EdgeWeighting{WeightingTFIDF, WeightingBM25} {
			got, err := c.NeighborContext(ctx, "root", 2, 10, weighting, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			want, err := ram.NeighborContext(ctx, "root", 2, 10, weighting, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("weighting %v: got %+v, want %+v", weighting, got, want)
			}
		}
	}
	checkDegree("root", 0)
	checkDegree("shared", 3)
	checkDegree("other", 2)
	checkScoring()

	now := time.Now()
	stamp := hlc.Timestamp{WallNs: now.UnixNano(), NodeID: hlc.NodeID{1}}
	remove := EdgeKey[string]{Tail: "shared", Head: "shared"}
	deletion, err := c.BeginEdgeDelete([]EdgeKey[string]{remove}, stamp, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer deletion.Abort()
	if got := deletion.Result()[0]; got != (DeleteOutcome{Accepted: true, Existed: true}) {
		t.Fatalf("staged Delete = %+v", got)
	}
	checkDegree("shared", 2)
	deletion.Abort()
	checkDegree("shared", 3)

	// A staged Add owns references as soon as it creates its bucket. Abort
	// removes them. A retained pending WAL effect remains in the Core view
	// even though its Edge is absent from committed topology.
	items := []EdgeItem[string]{{Tail: "pending", Head: "shared", Weight: 4, ContribID: ContribID{7}}}
	stageAdd := func() *EdgeAddTransaction[string, string] {
		t.Helper()
		stage, err := c.TryStoredEdgeAppend(ctx, items, stamp, &WriteAdmission{RequireLiveEndpoints: true})
		if err != nil || stage == nil {
			t.Fatalf("stage new Edge = %v, %v", stage, err)
		}
		return stage
	}
	add := stageAdd()
	defer add.Abort()
	checkDegree("shared", 4)
	add.Abort()
	checkDegree("shared", 3)
	if _, found := c.dict.lookup("pending"); found {
		t.Fatal("aborted Add retained an endpoint reference")
	}

	add = stageAdd()
	defer add.Abort()
	if err := add.RetainStoredEdgeAppend(true); err != nil {
		t.Fatal(err)
	}
	add.Commit()
	ram.AddEdgeWithExpiration("pending", "shared", 4, time.Time{})
	checkDegree("shared", 4)
	checkScoring()
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, "shared")
		if err != nil {
			return err
		}
		if degree.In != 3 {
			t.Fatalf("committed incoming degree = %d, want 3", degree.In)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Direct point reads and the existing Edge fast Add leave DF intact.
	for _, g := range []*GraphCache[string, string]{c, ram} {
		g.AddEdgeWithExpiration("root", "other", 1, time.Time{})
		if weight, ok := g.GetWeight("root", "other"); !ok || weight != 7 {
			t.Fatalf("point read after existing Add = %g/%t", weight, ok)
		}
	}
	checkDegree("other", 2)

	oldTail := checkDegree("old-tail", 0)
	oldHead := checkDegree("old-head", 1)
	for _, g := range []*GraphCache[string, string]{c, ram} {
		if !g.DeleteEdge("old-tail", "old-head") {
			t.Fatal("delete original Edge")
		}
		g.AddEdgeWithExpiration("new-tail", "new-head", 5, time.Time{})
	}
	if tail, head := checkDegree("new-tail", 0), checkDegree("new-head", 1); tail != oldHead || head != oldTail {
		t.Fatalf("endpoint IDs were not recycled: (%d, %d) -> (%d, %d)", oldTail, oldHead, tail, head)
	}
	if _, found := c.GetWeight("old-tail", "old-head"); found {
		t.Fatal("point read resolved recycled endpoint IDs under an old key")
	}
	checkScoring()
	if c.edges.df != nil || ram.edges.df == nil {
		t.Fatal("durable restore must omit DF and standalone RAM must own it")
	}

	results := make(chan bool, 1)
	go func() {
		for range 64 {
			old, haveOld := c.GetWeight("old-tail", "old-head")
			next, haveNext := c.GetWeight("new-tail", "new-head")
			if (haveOld && old != 1) || (haveNext && next != 5) {
				results <- false
				return
			}
		}
		results <- true
	}()
	for range 64 {
		c.DeleteEdge("new-tail", "new-head")
		c.AddEdgeWithExpiration("old-tail", "old-head", 1, time.Time{})
		c.DeleteEdge("old-tail", "old-head")
		c.AddEdgeWithExpiration("new-tail", "new-head", 5, time.Time{})
	}
	if !<-results {
		t.Fatal("concurrent point read resolved a bucket under the wrong key")
	}
	checkDegree("new-head", 1)
}

func TestRestoreStorageRejectsUnownedSources(t *testing.T) {
	for _, tail := range []string{"a", "m", "z"} {
		t.Run(tail, func(t *testing.T) {
			db, err := graphstore.Open(t.Context(), t.TempDir(), hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			key := graphstore.EdgeKey[string]{Tail: "m", Head: "h"}
			sourceKey := graphstore.EdgeKey[string]{Tail: tail, Head: "h"}
			if err := db.UpdateRows(t.Context(), func(g uint64, _ *tarp.Snapshot, b graphstore.Writer) error {
				if err := rows.PutEdge(b, g, key, graphstore.Edge{LastOrdinal: 1}); err != nil {
					return err
				}
				if sourceKey != key {
					if err := rows.PutEdge(b, g, sourceKey, graphstore.Edge{LastOrdinal: 2}); err != nil {
						return err
					}
				}
				// For m, the expired Add still exceeds its Edge's ordinal.
				return rows.PutSource(b, g, sourceKey, graphstore.SourceID{Ordinal: 2}, graphstore.Source{Expiration: time.Unix(1, 0)})
			}); err != nil {
				t.Fatal(err)
			}
			if sourceKey != key {
				// For a/z, leave a scoped Source whose Edge is absent.
				if err := db.Update(func(g uint64, _ *tarp.Snapshot, b *tarp.WriteBatch) error {
					return rows.DeleteEdge(b, g, sourceKey)
				}); err != nil {
					t.Fatal(err)
				}
			}
			view, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer view.Close()
			c := NewGraphCacheWithStaging[string, string](time.Hour)
			if err := c.RestoreStorage(t.Context(), rows, view); !errors.Is(err, graphstore.ErrInvalidRow) {
				t.Fatalf("restore = %v, want invalid row", err)
			}
		})
	}
}

func TestRestoreStorageStreamingRetainsColdSummaries(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0).UTC()
	soon, later := now.Add(time.Hour), now.Add(2*time.Hour)
	zero := graphstore.EdgeKey[string]{Tail: "tail", Head: "zero"}
	nan := graphstore.EdgeKey[string]{Tail: "tail", Head: "nan"}
	dead := graphstore.EdgeKey[string]{Tail: "tail", Head: "dead"}
	floor := hlc.Timestamp{WallNs: 14, NodeID: hlc.NodeID{2}}
	const largeOrdinal = 700
	id := graphstore.SourceID{ContribID: [24]byte{2}}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, b graphstore.Writer) error {
		for _, vertex := range []string{"tail", "zero", "nan", "dead"} {
			if err := rows.PutVertex(b, g, vertex, graphstore.Vertex[string]{Value: vertex}); err != nil {
				return err
			}
		}
		return errors.Join(
			putTestResetEdge(rows, b, g, zero, graphstore.Edge{HLC: floor, LastOrdinal: largeOrdinal}, graphstore.Source{Weight: 99, Expiration: now, HLC: floor}),
			rows.PutSource(b, g, zero, id, graphstore.Source{Weight: 5, Expiration: later, HLC: hlc.Timestamp{WallNs: 17}}),
			rows.PutSource(b, g, zero, graphstore.SourceID{Ordinal: 1}, graphstore.Source{Weight: -5, Expiration: soon}),
			putTestResetEdge(rows, b, g, nan, graphstore.Edge{}, graphstore.Source{Weight: math.Float32frombits(0x7fc12345)}),
			putTestResetEdge(rows, b, g, dead, graphstore.Edge{HLC: floor, LastOrdinal: 1}, graphstore.Source{Weight: 1, Expiration: now, HLC: floor}),
			rows.PutSource(b, g, dead, graphstore.SourceID{Ordinal: 1}, graphstore.Source{Weight: 1, Expiration: now}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	for first := uint64(2); first <= largeOrdinal; first += 128 {
		if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, b graphstore.Writer) error {
			for ordinal := first; ordinal <= min(largeOrdinal, first+127); ordinal++ {
				if err := rows.PutSource(b, g, zero, graphstore.SourceID{Ordinal: ordinal}, graphstore.Source{}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	legacyView, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer legacyView.Close()
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	orderedView, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer orderedView.Close()
	if orderedView.Generation != legacyView.Generation || orderedView.Revision != legacyView.Revision {
		t.Fatal("backfill advanced the application cut")
	}
	restore := func(v *graphstore.ReadView) *GraphCache[string, string] {
		t.Helper()
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		c.applicationClock = func() time.Time { return now }
		if err := c.RestoreStorage(ctx, rows, v); err != nil {
			t.Fatal(err)
		}
		return c
	}
	legacy, ordered := restore(legacyView), restore(orderedView)
	if legacy.storage.sourceOrderVerified.Load() || !ordered.storage.sourceOrderVerified.Load() || !ordered.storage.recoveryExpired {
		t.Fatal("legacy and ordered recovery selected the wrong path or missed expiry")
	}
	for _, k := range []graphstore.EdgeKey[string]{zero, nan} {
		want, got := legacy.edges.bucket(k.Tail, k.Head), ordered.edges.bucket(k.Tail, k.Head)
		if want == nil || got == nil || !got.cold || got.values != nil || got.reader != nil || want.reader != nil ||
			got.fold.Count != want.fold.Count || got.fold.Explicit != want.fold.Explicit || got.fold.Permanent != want.fold.Permanent ||
			got.fold.Earliest != want.fold.Earliest || got.fold.Latest != want.fold.Latest || got.lastOrdinal != want.lastOrdinal ||
			got.lastHLC != want.lastHLC || math.Float32bits(got.fold.Weight) != math.Float32bits(want.fold.Weight) {
			t.Fatalf("%+v: streaming summary %+v, legacy %+v", k, got, want)
		}
		for _, cache := range []*GraphCache[string, string]{legacy, ordered} {
			tailID, headID, ok := cache.edges.lookupIDs(k.Tail, k.Head)
			if !ok {
				t.Fatalf("missing recovered endpoints for %+v", k)
			}
			tail, _ := cache.dict.resolve(tailID)
			head, _ := cache.dict.resolve(headID)
			stored := cache.edges.edgeReader(tail, head).load().(*storedEdgeReader[string, string])
			if stored.key != k || stored.store != cache.storage {
				t.Fatalf("borrowed reader bound key %+v to the wrong storage: %+v", k, stored.key)
			}
		}
	}
	mixed := ordered.edges.bucket(zero.Tail, zero.Head)
	if !mixed.fold.Permanent || mixed.fold.Weight != 0 || !mixed.fold.Explicit || mixed.fold.Count != largeOrdinal+1 || mixed.fold.Earliest != soon || mixed.fold.Latest != later {
		t.Fatalf("mixed summary %+v", mixed)
	}
	if got := ordered.edges.bucket(nan.Tail, nan.Head); math.Float32bits(got.fold.Weight) != 0x7fc12345 {
		t.Fatalf("NaN payload changed: %08x", math.Float32bits(got.fold.Weight))
	}
	if ordered.edges.bucket(dead.Tail, dead.Head) != nil || ordered.edgeCausalBarriers[dead] != floor {
		t.Fatal("expired bucket did not become a causal barrier")
	}
	if err := ordered.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := rows.EnsureSourceOrder(ctx, db); err != nil {
		t.Fatalf("expiry invalidated the Source projection: %v", err)
	}
	load := ordered.edges.edgeReader(zero.Tail, zero.Head).load
	if sum, expiration, found := mixed.snapshotAt(soon, func() weightReader { return summaryOnlyReader{load(), t} }); !found || sum != 5 || !expiration.IsZero() {
		t.Fatalf("cold loader TTL transition = %v, %v", sum, found)
	}
}

func TestRestoreStorageProjectionFromHiddenCut(t *testing.T) {
	for _, profile := range []string{"unmarked", "certified", "elapsed"} {
		t.Run(profile, func(t *testing.T) {
			testRestoreStorageProjectionFromHiddenCut(t, profile)
		})
	}
}

func testRestoreStorageProjectionFromHiddenCut(t *testing.T, profile string) {
	t.Helper()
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
	edge := graphstore.EdgeKey[string]{Tail: "same", Head: "absent"}
	expired := time.Unix(1, 0).UTC()
	floor := hlc.Timestamp{WallNs: 1, NodeID: hlc.NodeID{1}}
	write := func(gen uint64, w graphstore.Writer, text string, weight float32) error {
		if err := rows.PutVertex(w, gen, "same", graphstore.Vertex[string]{Value: text, HLC: floor}); err != nil {
			return err
		}
		if err := rows.PutVertex(w, gen, "expired", graphstore.Vertex[string]{Value: "elapsed", Expiration: expired, HLC: floor}); err != nil {
			return err
		}
		if err := rows.PutEdge(w, gen, edge, graphstore.Edge{LastOrdinal: 1}); err != nil {
			return err
		}
		if err := rows.ReplaceSource(w, gen, edge, graphstore.SourceID{Ordinal: 1}, nil, &graphstore.Source{Weight: weight}); err != nil {
			return err
		}
		if err := rows.MarkIncomingEdgeIndex(w, gen); err != nil {
			return err
		}
		return rows.MarkSourceOrder(w, gen)
	}
	if err := db.UpdateRows(ctx, func(id uint64, _ *tarp.Snapshot, w graphstore.Writer) error { return write(id, w, "active", 2) }); err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(id uint64, w graphstore.Writer) error { return write(id, w, "hidden", 7) }); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	if profile != "unmarked" {
		if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
			key := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "same"}
			if err := rows.PutFloor(w, gen, key, graphstore.Floor{HLC: floor, Expiration: at.Add(time.Hour)}); err != nil {
				return err
			}
			if profile == "elapsed" {
				key.Key = "elapsed-floor"
				return rows.PutFloor(w, gen, key, graphstore.Floor{HLC: floor, Expiration: at})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := target.BuildVertexTombstoneDeadlines(ctx); err != nil {
			t.Fatal(err)
		}
	}
	candidate := NewGraphCacheWithStaging[string, string](time.Hour)
	candidate.EnableSearchIndex(textExtract, compareStringID)
	if err := candidate.restoreStagedTestGraph(ctx, rows, target, at); err != nil {
		t.Fatal(err)
	}
	switch profile {
	case "certified":
		if !candidate.durableVertexTombstones.active || candidate.durableVertexTombstones.count != 1 ||
			candidate.vertexTombstoneDeadlines.entries != nil || candidate.vertexTombstoneDeadlines.positions != nil ||
			!candidate.CausalMetadataStats().OldestVertexRetentionDeadline.Equal(at.Add(time.Hour)) {
			t.Fatal("normalized hidden restore built resident D4 entries")
		}
	case "elapsed":
		if candidate.durableVertexTombstones.active || !candidate.storage.materializedVertexFloors.tombstones ||
			candidate.vertexTombstoneDeadlines.Len() != 1 || len(candidate.vertexTombstones) != 1 {
			t.Fatal("elapsed hidden D4 did not retain the private normalized image")
		}
	}
	if results := candidate.SearchVertices("hidden", 3, ""); len(results) != 1 || results[0].ID != "same" {
		t.Fatalf("hidden Search results = %+v", results)
	}
	if results := candidate.SearchVertices("active", 3, ""); len(results) != 0 {
		t.Fatalf("active text entered hidden Search: %+v", results)
	}
	if _, _, present, cold := candidate.vertices.PeekResident("same"); !present || !cold {
		t.Fatalf("hidden Vertex descriptor present=%t cold=%t", present, cold)
	}
	if candidate.VertexHLCCount() != 0 || candidate.CausalMetadataStats().VertexEntries != 2 {
		t.Fatal("hidden recovery retained a cold clock or missed its causal identity")
	}
	if _, _, present, _ := candidate.vertices.PeekResident("expired"); present || candidate.vertexCausalBarriers["expired"] != floor || !candidate.storage.recoveryExpired {
		t.Fatal("hidden expiry floor was lost")
	}
	bucket := candidate.edges.bucket(edge.Tail, edge.Head)
	if bucket == nil || !bucket.cold || bucket.reader != nil || len(bucket.values) != 0 || bucket.fold.Weight != 7 || bucket.fold.Count != 1 {
		t.Fatalf("hidden Edge descriptor = %+v", bucket)
	}
	if value, found, err := candidate.ReadVertex("same"); !errors.Is(err, graphstore.ErrGenerationChanged) || found || value != "" {
		t.Fatalf("private staged reader used the active generation: %q, %t, %v", value, found, err)
	}
	if _, err := candidate.edges.edgeReader(edge.Tail, edge.Head).load().values(); !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("private staged Edge reader used the active generation: %v", err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	// Reading the staged expiry floor must not reclaim the active payload.
	v, found, err := rows.GetVertex(view.Snapshot, view.Generation, "expired")
	if err != nil || !found || v.HLC != floor {
		t.Fatalf("active expired row changed: %+v, %t, %v", v, found, err)
	}
}

func TestRestoreStorageCountsColdVertexIdentityUnion(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	node := hlc.NodeID{1}
	db, err := graphstore.Open(ctx, dir, node)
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
	sample := time.Unix(1000, 0).UTC()
	future := sample.Add(time.Hour)
	old, newer := hlc.Timestamp{WallNs: 10, NodeID: node}, hlc.Timestamp{WallNs: 20, NodeID: node}
	barrier := func(key string) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key}
	}
	d4 := func(key string) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key}
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, "both", graphstore.Vertex[string]{Value: "stored", HLC: newer}),
			rows.PutVertex(w, gen, "clock-only", graphstore.Vertex[string]{HLC: newer}),
			rows.PutVertex(w, gen, "elapsed-d4", graphstore.Vertex[string]{HLC: newer}),
			rows.PutVertex(w, gen, "clockless", graphstore.Vertex[string]{}),
			rows.PutVertex(w, gen, "raise", graphstore.Vertex[string]{HLC: newer, Expiration: sample}),
			rows.PutVertex(w, gen, "keep", graphstore.Vertex[string]{HLC: old, Expiration: sample}),
			rows.PutFloor(w, gen, barrier("both"), graphstore.Floor{HLC: old}),
			rows.PutFloor(w, gen, d4("both"), graphstore.Floor{HLC: old, Expiration: future}),
			rows.PutFloor(w, gen, d4("floor-only"), graphstore.Floor{HLC: old, Expiration: future}),
			rows.PutFloor(w, gen, d4("elapsed-d4"), graphstore.Floor{HLC: old, Expiration: sample}),
			rows.PutFloor(w, gen, d4("forgotten"), graphstore.Floor{HLC: old, Expiration: sample}),
			rows.PutFloor(w, gen, barrier("raise"), graphstore.Floor{HLC: old}),
			rows.PutFloor(w, gen, barrier("keep"), graphstore.Floor{HLC: newer}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	now := sample
	restore := func(db *graphstore.DB) *GraphCache[string, string] {
		t.Helper()
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		c.applicationClock = func() time.Time { return now }
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return c.RestoreStorage(ctx, rows, view)
		}); err != nil {
			t.Fatal(err)
		}
		return c
	}
	check := func(c *GraphCache[string, string], pendingExpiry bool) CausalMetadataStats {
		t.Helper()
		stats := c.CausalMetadataStats()
		if c.vertexHLC != nil || c.VertexHLCHighWater() != 0 || c.VertexCount() != 4 || stats.VertexEntries != 6 ||
			c.storage.recoveryExpired != pendingExpiry || !stats.OldestVertexRetentionDeadline.Equal(future) {
			t.Fatalf("restored counts/scalars: HLC map %v, high-water %d, Vertex count %d, stats %+v, pending expiry %t",
				c.vertexHLC, c.VertexHLCHighWater(), c.VertexCount(), stats, c.storage.recoveryExpired)
		}
		if c.vertexCausalBarriers["both"] != old || c.vertexCausalBarriers["raise"] != newer || c.vertexCausalBarriers["keep"] != newer {
			t.Fatalf("barrier order changed: %+v", c.vertexCausalBarriers)
		}
		if c.vertexTombstones["both"].ts != old || c.vertexTombstones["floor-only"].ts != old || len(c.vertexTombstones) != 2 {
			t.Fatalf("retained D4 changed: %+v", c.vertexTombstones)
		}
		if _, _, present, cold := c.vertices.PeekResident("both"); !present || !cold {
			t.Fatal("retained Vertex was not cold")
		}
		return stats
	}
	c := restore(db)
	before := check(c, true)
	now = sample.Add(-time.Second)
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if got := check(c, false); got != before {
		t.Fatalf("physical recovery changed causal stats: %+v → %+v", before, got)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		if meta, found, err := rows.GetVertexMetadata(snap, gen, "both"); err != nil || !found || meta.HLC != newer {
			t.Fatalf("cold retained clock = %+v/%t/%v", meta, found, err)
		}
		if _, found, err := rows.GetFloor(snap, gen, d4("elapsed-d4")); err != nil || found {
			t.Fatalf("elapsed D4 survived clock rollback: %t/%v", found, err)
		}
		for _, key := range []string{"raise", "keep"} {
			if _, found, err := rows.GetVertexMetadata(snap, gen, key); err != nil || found {
				t.Fatalf("elapsed Vertex %q survived clock rollback: %t/%v", key, found, err)
			}
			if floor, found, err := rows.GetFloor(snap, gen, barrier(key)); err != nil || !found || floor.HLC != newer {
				t.Fatalf("reclaimed floor for %q = %+v/%t/%v", key, floor, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := graphstore.OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	})
	if got := check(restore(reopened), false); got.VertexEntries != before.VertexEntries ||
		got.VertexEstimatedBytes != before.VertexEstimatedBytes {
		t.Fatalf("reopen changed selected causal usage: %+v → %+v", before, got)
	}
}

func TestRestoreSparseStorageStartup(t *testing.T) {
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	open := func() *graphstore.DB {
		t.Helper()
		db, err := graphstore.Open(ctx, dir, node)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := db.Close(); err != nil {
				t.Error(err)
			}
		})
		return db
	}
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Second)
	prior, stamp := hlc.Timestamp{WallNs: 2, NodeID: node}, hlc.Timestamp{WallNs: 4, NodeID: node}
	deadline := at.Add(time.Hour)
	seed := map[string]graphstore.Vertex[string]{
		"isolated-clock": {Value: "exact", HLC: stamp},
		"isolated-zero":  {Value: "no clock"},
		"isolated-floor": {Value: "live over retained D3/D4", HLC: stamp},
		"finite":         {Value: "scheduled", Expiration: deadline, HLC: stamp},
		"tail":           {Value: "outgoing", Expiration: deadline, HLC: stamp},
		"head":           {Value: "incoming"},
		"self":           {Value: "loop"},
		"former-tail":    {Value: "no live bucket", HLC: stamp},
		"former-head":    {Value: "no live bucket"},
		"elapsed":        {Value: "exactly elapsed", Expiration: at, HLC: stamp},
	}
	db := open()
	live := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	loop := graphstore.EdgeKey[string]{Tail: "self", Head: "self"}
	former := graphstore.EdgeKey[string]{Tail: "former-tail", Head: "former-head"}
	d3 := func(key string) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key}
	}
	d4 := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "isolated-floor"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for key, vertex := range seed {
			if err := rows.PutVertex(w, gen, key, vertex); err != nil {
				return err
			}
		}
		for _, edge := range []graphstore.EdgeKey[string]{live, loop, former} {
			source := graphstore.Source{Weight: 7, HLC: stamp}
			if edge == former {
				source.Expiration = at
			}
			if err := errors.Join(rows.PutEdge(w, gen, edge, graphstore.Edge{HLC: stamp}),
				rows.ReplaceSource(w, gen, edge, graphstore.SourceID{}, nil, &source)); err != nil {
				return err
			}
		}
		return errors.Join(rows.PutFloor(w, gen, d3("isolated-floor"), graphstore.Floor{HLC: prior}),
			rows.PutFloor(w, gen, d4, graphstore.Floor{HLC: prior, Expiration: deadline}))
	}); err != nil {
		t.Fatal(err)
	}
	restore := func(db *graphstore.DB, sparse bool) *GraphCache[string, string] {
		t.Helper()
		if err := rows.BuildSourceOrder(ctx, db); err != nil {
			t.Fatal(err)
		}
		graph := NewGraphCacheWithStaging[string, string](0)
		graph.applicationClock = func() time.Time { return at }
		EnableStorageKeyPrefixIndex(graph)
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			if sparse {
				return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
			}
			return graph.RestoreStorageForServing(ctx, rows, view)
		}); err != nil {
			t.Fatal(err)
		}
		if err := graph.CompleteStorageRecovery(ctx); err != nil {
			t.Fatal(err)
		}
		return graph
	}
	check := func(db *graphstore.DB, graph *GraphCache[string, string]) {
		t.Helper()
		if !graph.OmitsPermanentIsolatedVertices() || graph.VertexCount() != len(seed)-1 || graph.vertices.Count() != 3 ||
			graph.dict.len() != 3 || graph.EdgeCount() != 2 || graph.VertexHLCCount() != 0 || graph.prefixIndex != nil {
			t.Fatalf("unexpected restored membership: applied=%d resident=%d dictionary=%d edges=%d clocks=%d",
				graph.VertexCount(), graph.vertices.Count(), graph.dict.len(), graph.EdgeCount(), graph.VertexHLCCount())
		}
		for key, want := range seed {
			_, expiration, resident, cold := graph.vertices.PeekResident(key)
			keep := key == "tail" || key == "head" || key == "self"
			if resident != keep || keep && (!cold || !expiration.Equal(want.Expiration)) {
				t.Fatalf("%q has wrong retained descriptor: %t/%t/%v", key, resident, cold, expiration)
			}
			value, found, err := graph.ReadVertex(key)
			if err != nil || found != (key != "elapsed") || found && value != want.Value {
				t.Fatalf("point read %q = %q/%t/%v", key, value, found, err)
			}
		}
		if got, found := graph.GetWeight(live.Tail, live.Head); !found || got != 7 {
			t.Fatalf("restored incident Edge = %v/%t", got, found)
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			for key, want := range seed {
				got, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
				if err != nil || found != (key != "elapsed") || found && got != want {
					t.Fatalf("physical Vertex %q = %+v/%t/%v, want %+v", key, got, found, err, want)
				}
			}
			for _, floor := range []struct {
				key  graphstore.FloorKey[string]
				want graphstore.Floor
			}{{d3("isolated-floor"), graphstore.Floor{HLC: prior}}, {d3("elapsed"), graphstore.Floor{HLC: stamp}},
				{d4, graphstore.Floor{HLC: prior, Expiration: deadline}}} {
				got, found, err := rows.GetFloor(view.Snapshot, view.Generation, floor.key)
				if err != nil || !found || got != floor.want {
					t.Fatalf("physical floor %v = %+v/%t/%v, want %+v", floor.key, got, found, err, floor.want)
				}
			}
			return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, former)
		}); err != nil {
			t.Fatal(err)
		}
	}
	sparse := restore(db, true)
	check(db, sparse)
	dense := restore(db, false)
	if dense.OmitsPermanentIsolatedVertices() || dense.vertices.Count() != dense.VertexCount() ||
		dense.CausalMetadataStats() != sparse.CausalMetadataStats() || dense.VertexCount() != sparse.VertexCount() {
		t.Fatalf("legacy projectors or causal union changed: dense=%+v sparse=%+v", dense.CausalMetadataStats(), sparse.CausalMetadataStats())
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := open()
	check(reopened, restore(reopened, true))
}

func TestRestoreSparseStorageStartupRefusesUnpairedVertex(t *testing.T) {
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
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutVertex(&missingStartupVertexProjection{Writer: w}, gen, "isolated", graphstore.Vertex[string]{Value: "unpaired"})
	}); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	err = db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.restoreActiveStorage(ctx, rows, view, restoreStorageSparseStartup)
	})
	if !errors.Is(err, graphstore.ErrInvalidRow) || graph.OmitsPermanentIsolatedVertices() {
		t.Fatalf("unverified primary was adopted: %v", err)
	}
}

type missingStartupVertexProjection struct {
	graphstore.Writer
	wrotePrimary bool
}

func (w *missingStartupVertexProjection) Put(key, value []byte) {
	if !w.wrotePrimary {
		w.Writer.Put(key, value)
		w.wrotePrimary = true
	}
}

func TestRestoreGraphOnlyStartupConnectedVertexOmission(t *testing.T) {
	for _, tc := range []struct {
		name       string
		enable     bool
		certified  bool
		normalized bool
		stale      bool
	}{
		{name: "default", certified: true},
		{name: "certified", enable: true, certified: true},
		{name: "missing_topology", enable: true},
		{name: "normalized_header", enable: true, certified: true, normalized: true},
		{name: "stale_revision", enable: true, certified: true, stale: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			now := time.Now().UTC()
			stamp := hlc.Timestamp{WallNs: 2, NodeID: db.NodeID()}
			live := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			loop := graphstore.EdgeKey[string]{Tail: "loop", Head: "loop"}
			finite := graphstore.EdgeKey[string]{Tail: "finite", Head: "head"}
			expired := graphstore.EdgeKey[string]{Tail: "tail", Head: "loop"}
			keys := []string{"tail", "head", "loop", "finite", "isolated"}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				for _, key := range keys {
					v := graphstore.Vertex[string]{Value: key, HLC: stamp}
					if key == finite.Tail {
						v.Expiration = now.Add(time.Hour)
					}
					if err := rows.PutVertex(w, gen, key, v); err != nil {
						return err
					}
				}
				for _, edge := range []graphstore.EdgeKey[string]{live, loop, finite} {
					if err := putTestResetEdge(rows, w, gen, edge, graphstore.Edge{HLC: stamp},
						graphstore.Source{Weight: 3, HLC: stamp}); err != nil {
						return err
					}
				}
				if tc.normalized {
					if err := putTestResetEdge(rows, w, gen, expired, graphstore.Edge{HLC: stamp},
						graphstore.Source{Weight: 5, HLC: stamp, Expiration: now}); err != nil {
						return err
					}
				}
				return rows.MarkSourceOrder(w, gen)
			}); err != nil {
				t.Fatal(err)
			}
			if err := rows.EnsureIncomingEdgeIndex(ctx, db); err != nil {
				t.Fatal(err)
			}
			if tc.certified {
				if err := db.EnsureTopologyStats(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			graph := NewGraphCacheWithStaging[string, string](0)
			graph.applicationClock = func() time.Time { return now }
			EnableStorageKeyPrefixIndex(graph)
			before := db.CommittedRevision()
			err = db.WithReadView(func(view *graphstore.ReadView) error {
				if tc.stale {
					if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
						return rows.PutVertex(w, gen, "late", graphstore.Vertex[string]{Value: "new revision", HLC: stamp})
					}); err != nil {
						t.Fatal(err)
					}
				}
				if tc.enable {
					return graph.restoreGraphOnlyStorageForServing(ctx, rows, view, true)
				}
				return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
			})
			if tc.stale {
				if !errors.Is(err, graphstore.ErrGenerationChanged) || graph.StorageBoundTo(db) {
					t.Fatalf("stale startup revision was admitted: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			wantOmit := tc.enable && tc.certified && !tc.normalized
			wantDescriptors := 4
			if wantOmit {
				wantDescriptors = 1
			}
			if graph.storage.omitsPermanentConnectedVertices != tc.enable ||
				graph.storage.vertexOmissionPolicy()&restoreStorageOmitConnectedStartup != 0 {
				t.Fatal("private startup policy was lost or propagated to detached projection")
			}
			if before == 0 || db.CommittedRevision() != before || graph.vertices.Count() != wantDescriptors ||
				graph.VertexCount() != len(keys) || graph.EdgeCount() != 3 || graph.CausalMetadataStats().VertexEntries != len(keys) {
				t.Fatalf("private graph: revision=%d/%d descriptors=%d vertices=%d edges=%d causal=%d",
					before, db.CommittedRevision(), graph.vertices.Count(), graph.VertexCount(), graph.EdgeCount(), graph.CausalMetadataStats().VertexEntries)
			}
			for _, key := range keys {
				_, _, present, cold := graph.vertices.PeekResident(key)
				want := key == finite.Tail || key != "isolated" && !wantOmit
				if present != want || present && !cold {
					t.Fatalf("private descriptor %q = present:%t cold:%t, want:%t", key, present, cold, want)
				}
			}
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if err := graph.CertifyStorageVertexTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			for _, key := range keys {
				value, found, err := graph.ReadVertex(key)
				if err != nil || !found || value != key {
					t.Fatalf("settled Vertex %q = %q/%t/%v", key, value, found, err)
				}
			}
			for _, edge := range []graphstore.EdgeKey[string]{live, loop, finite} {
				if value, found := graph.GetWeight(edge.Tail, edge.Head); !found || value != 3 {
					t.Fatalf("settled Edge %+v = %v/%t", edge, value, found)
				}
			}
			if wantOmit {
				// Preserve physical rows and private global totals. An
				// extra private reference must still fail per-key proof.
				graph.mu.Lock()
				id := graph.dict.intern(live.Head)
				err := db.WithReadView(func(view *graphstore.ReadView) error {
					return graph.checkRestoredConnectedIncidence(ctx, view, live.Head)
				})
				graph.dict.release(id)
				graph.mu.Unlock()
				if !errors.Is(err, errStoredEndpointIncidenceMismatch) {
					t.Fatalf("private incoming degree mismatch was accepted: %v", err)
				}
			}
		})
	}
}

func TestRestoreGraphOnlyStartupConnectedVertexRefusesContradictoryRows(t *testing.T) {
	for _, family := range []string{"primary", "metadata", "incoming"} {
		t.Run(family, func(t *testing.T) {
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
			stamp := hlc.Timestamp{WallNs: 1, NodeID: db.NodeID()}
			pair := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			var vertexKeys, edgeKeys [][]byte
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				vertex := graphstore.Vertex[string]{Value: "original", HLC: stamp}
				edge := graphstore.Edge{HLC: stamp}
				// Capture unchanged keys separately so the stored header uses the typed writer.
				captureEdge := captureStartupRowKeys{Writer: new(tarp.WriteBatch), keys: &edgeKeys}
				return errors.Join(
					rows.PutVertex(&captureStartupRowKeys{Writer: w, keys: &vertexKeys}, gen, pair.Head, vertex),
					rows.PutVertex(w, gen, pair.Tail, vertex),
					rows.PutEdge(&captureEdge, gen, pair, edge),
					putTestResetEdge(rows, w, gen, pair, edge, graphstore.Source{Weight: 1, HLC: stamp}),
					rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen),
				)
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTopologyStats(ctx); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			missing := map[string][]byte{"primary": vertexKeys[0], "metadata": vertexKeys[1], "incoming": edgeKeys[1]}[family]
			if err := db.Update(func(_ uint64, _ *tarp.Snapshot, b *tarp.WriteBatch) error {
				b.Delete(missing)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			graph := NewGraphCacheWithStaging[string, string](0)
			err = db.WithReadView(func(view *graphstore.ReadView) error {
				return graph.restoreGraphOnlyStorageForServing(ctx, rows, view, true)
			})
			if !errors.Is(err, graphstore.ErrInvalidRow) || graph.OmitsPermanentIsolatedVertices() {
				t.Fatalf("contradictory %s row certified startup: %v", family, err)
			}
		})
	}
}

type captureStartupRowKeys struct {
	graphstore.Writer
	keys *[][]byte
}

func (w *captureStartupRowKeys) Put(key, value []byte) {
	*w.keys = append(*w.keys, append([]byte(nil), key...))
	w.Writer.Put(key, value)
}

func TestRestoreStoppedSnapshotSeedPreservesExactExpiredCut(t *testing.T) {
	for _, receipt := range []bool{false, true} {
		name := "GraphOnly"
		if receipt {
			name = "Receipt"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			node := hlc.NodeID{1}
			db, err := graphstore.Open(ctx, t.TempDir(), node)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			expired := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
			stamp := hlc.Timestamp{NodeID: node, WallNs: 5}
			edge := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
				return errors.Join(
					rows.PutVertex(writer, gen, edge.Tail, graphstore.Vertex[string]{Value: "tail", Expiration: expired, HLC: stamp}),
					rows.PutVertex(writer, gen, edge.Head, graphstore.Vertex[string]{Value: "head", HLC: stamp}),
					putTestResetEdge(rows, writer, gen, edge, graphstore.Edge{HLC: stamp}, graphstore.Source{Weight: 2, HLC: stamp, Expiration: expired}),
					rows.MarkSourceOrder(writer, gen),
				)
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTombstoneDeadlines(ctx), db.EnsureTopologyStats(ctx)); err != nil {
				t.Fatal(err)
			}
			var revision, sequence uint64
			var digest [32]byte
			graph := NewGraphCacheWithStaging[string, string](0)
			graph.RetainDanglingEdgeHistory()
			graph.applicationClock = func() time.Time {
				t.Fatal("stopped seed preparation sampled the serving clock")
				return time.Time{}
			}
			if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
				t.Fatal(err)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				revision, sequence = view.Revision, view.Snapshot.Sequence()
				var err error
				digest, err = graphstore.StateDigest(ctx, view.Generation, view.Snapshot)
				if err != nil {
					return err
				}
				return graph.RestoreStoppedSnapshotSeed(ctx, rows, view, receipt)
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(graph.CertifyStoppedSnapshotSeed(ctx), graph.CertifyStorageVertexTombstones(ctx),
				graph.CertifyStorageContributionTombstones(ctx), graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
				t.Fatal(err)
			}
			if !graph.UsesSettledUnprojectedEdgeHeaders() || graph.edges.count() != 0 ||
				graph.storage.unprojectedEdgeCount != 1 || graph.storage.vertexCount != 2 {
				t.Fatal("stopped seed omitted physical state or allocated settled Edge descriptors")
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				after, err := graphstore.StateDigest(ctx, view.Generation, view.Snapshot)
				if err != nil || after != digest || view.Revision != revision || view.Snapshot.Sequence() != sequence {
					t.Fatalf("stopped seed changed its selected native cut: digest %x -> %x, revision %d -> %d, sequence %d -> %d; %v",
						digest, after, revision, view.Revision, sequence, view.Snapshot.Sequence(), err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
