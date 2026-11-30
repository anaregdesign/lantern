package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/prototime"
)

type archiveEdgeKey struct{ tail, head string }

func TestReceiptWholeStateArchiveStageKeepsDetachedReceiptAndCut(t *testing.T) {
	archive := wholeStateArchiveFixture(t)
	raw := encodedWholeStateArchive(t, archive)
	stage, err := stageReceiptWholeStateArchive(context.Background(), bytes.NewReader(raw), archive.Policy, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	if stage.policy != archive.Policy || stage.cutoffLocalSeq != archive.Graph[0].GetHeader().GetCutoffLocalSeq() ||
		!reflect.DeepEqual(stage.origins, archive.Origins) || stage.cutoffHLC != archive.Origins[0].LastHLC {
		t.Fatalf("staged cut drift: %+v", stage)
	}
	gotReceipts, err := stage.receipts.Snapshot()
	if err != nil || !reflect.DeepEqual(gotReceipts, archive.Receipts) {
		t.Fatalf("staged receipts = %+v, %v", gotReceipts, err)
	}
	if got, _, ok := stage.graph.GetEdgeDetail("tail", "head"); !ok || got != 1.5 {
		t.Fatalf("staged Add contribution = %v, %t", got, ok)
	}
	stagedGraph := stage.graph.SnapshotReplication()
	if len(stagedGraph.Graph.Edges) != 1 ||
		len(stagedGraph.Graph.Edges[0].Contributions) != 1 ||
		!stagedGraph.Graph.Edges[0].Contributions[0].Expiration.IsZero() {
		t.Fatalf("permanent Add contribution gained an expiration: %+v", stagedGraph.Graph.Edges)
	}
	if got := stage.graph.CountByPrefix(""); got != 2 {
		t.Fatalf("staged prefix index count = %d, want 2", got)
	}
	// Decoder, Store, and graph own their data after staging. The archived
	// bytes and decoded frame pointers cannot be used to change the result.
	raw[0] ^= 1
	archive.Receipts.Receipts[0].Result[0] ^= 1
	archive.Graph[1].GetVertex().Vertex.Key = "changed"
	archive.Origins[0].LastSeq++
	again, err := stage.receipts.Snapshot()
	if err != nil || !reflect.DeepEqual(again, gotReceipts) || stage.origins[0].LastSeq != 7 {
		t.Fatalf("staged receipt/origin alias: %+v, %v", again, err)
	}
	if _, ok := stage.graph.GetVertex("tail"); !ok {
		t.Fatal("staged graph aliased input frame")
	}
}

func TestReceiptWholeStateArchiveStageRetainsFiniteSourcesWithInfiniteSum(t *testing.T) {
	archive := wholeStateArchiveFixture(t)
	result := []byte{0x7f, 0xc0, 0, 1}
	archive.Receipts.Receipts[0].Result = append([]byte(nil), result...)
	contributions := archive.Graph[3].GetEdge().Contributions
	contributions[0].Weight = math.MaxFloat32
	next := proto.Clone(contributions[0]).(*pb.SnapshotEdgeContribution)
	next.ContribId[0]++
	archive.Graph[3].GetEdge().Contributions = append(contributions, next)
	raw := encodedWholeStateArchive(t, archive)
	stage, err := stageReceiptWholeStateArchive(
		context.Background(), bytes.NewReader(raw), archive.Policy, time.Hour, nil,
	)
	if err != nil {
		t.Fatalf("stage finite source contributions: %v", err)
	}
	if got, live := stage.graph.GetWeight("tail", "head"); !live || !math.IsInf(float64(got), 1) {
		t.Fatalf("staged finite contributions yielded %v, live=%t, want +Inf", got, live)
	}
	edges := stage.graph.SnapshotEdges()
	if len(edges) != 1 || len(edges[0].Contributions) != 2 ||
		edges[0].Contributions[0].Weight != math.MaxFloat32 ||
		edges[0].Contributions[1].Weight != math.MaxFloat32 {
		t.Fatalf("staging changed source contributions: %+v", edges)
	}
	receipts, err := stage.receipts.Snapshot()
	if err != nil || len(receipts.Receipts) != 1 || !bytes.Equal(receipts.Receipts[0].Result, result) {
		t.Fatalf("staging changed original RESULT bits: %+v, %v", receipts.Receipts, err)
	}
}

func TestReceiptWholeStateArchiveStageRestoresContributionTombstone(t *testing.T) {
	archive := wholeStateArchiveFixtureAt(t, time.Now().UTC().Truncate(time.Millisecond))
	deadline := time.Now().Add(2 * time.Hour).UTC()
	dataExpiration := deadline.Add(-time.Hour)
	archive.Graph[3].GetEdge().Contributions[0].Expiration = timestamppb.New(dataExpiration)
	deletedID := graphcache.ContribID{8}
	addContributionTombstoneToArchive(&archive, deletedID, deadline)
	raw := encodedWholeStateArchive(t, archive)
	stage, err := stageReceiptWholeStateArchive(
		t.Context(), bytes.NewReader(raw), archive.Policy, time.Hour, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := stage.graph.SnapshotReplication()
	if len(snapshot.Tombstones.EdgeContributions) != 1 ||
		snapshot.Tombstones.EdgeContributions[0].EdgeContributionKey !=
			(graphcache.EdgeContributionKey[string]{Tail: "tail", Head: "head", ContribID: deletedID}) ||
		!snapshot.Tombstones.EdgeContributions[0].Expiration.Equal(deadline) {
		t.Fatalf("staged per-ID D4 floor differs from archive: %+v", snapshot.Tombstones.EdgeContributions)
	}
	if weight, expiration, ok := stage.graph.GetEdgeDetail("tail", "head"); !ok ||
		weight != 1.5 || !expiration.Equal(dataExpiration) || expiration.Equal(deadline) {
		t.Fatalf("staged Add data TTL changed to tombstone D4: %v, %v, %t", weight, expiration, ok)
	}
	newer := hlc.Timestamp{
		WallNs: archive.Graph[0].GetHeader().GetCutoffHlc().GetWallNs() + 1,
		NodeID: archive.Origins[0].Origin,
	}
	if stage.graph.AddEdgeWithExpirationContribHLC(
		"tail", "head", 100, dataExpiration, deletedID, newer,
	) {
		t.Fatal("staged D4 floor allowed a newer replay of the removed ID")
	}
	if weight, _, _ := stage.graph.GetEdgeDetail("tail", "head"); weight != 1.5 {
		t.Fatalf("staged edge changed on removed ID replay: %v", weight)
	}
	if !stage.graph.AddEdgeWithExpirationContribHLC(
		"tail", "head", 2, dataExpiration, graphcache.ContribID{9}, newer,
	) {
		t.Fatal("staged floor blocked a different Add identity")
	}
	if weight, _, _ := stage.graph.GetEdgeDetail("tail", "head"); weight != 3.5 {
		t.Fatalf("surviving and new Add weights = %v, want 3.5", weight)
	}
}

func TestReceiptWholeStateArchiveStageRejectsDerivedAggregate(t *testing.T) {
	archive := wholeStateArchiveFixture(t)
	edge := archive.Graph[3].GetEdge()
	edge.Contributions = nil
	edge.DerivedAggregate = &pb.SnapshotEdgeDerivedAggregate{Weight: float32(math.Inf(1))}
	raw := uncheckedArchiveWithGraph(t, archive)
	stage, err := stageReceiptWholeStateArchive(
		context.Background(), bytes.NewReader(raw), archive.Policy, time.Hour, nil,
	)
	if stage != nil || !errors.Is(err, errWholeStateArchive) ||
		!strings.Contains(err.Error(), "receipt Snapshot cannot contain a derived edge aggregate") {
		t.Fatalf("receipt archive admitted graph-only aggregate: stage=%p, err=%v", stage, err)
	}
}

func TestReceiptWholeStateArchiveStageReconstructsCausalGraphAndIndexes(t *testing.T) {
	policy := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{0x71}, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20}
	store, err := mutationreceipt.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	cache := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	log := mutationlog.New(mutationlog.Options{Capacity: 32})
	defer func() { _ = log.Close() }()
	svc := dataruntime.NewExecutor(cache).WithReplication(log, hlc.New(hlc.NodeID{0x72}, hlc.Options{}), nil).WithTombstoneTTL(time.Hour)
	if err := svc.BindReceiptStore(store); err != nil {
		t.Fatal(err)
	}
	source, err := svc.ReceiptWholeStateSource()
	if err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Hour)
	past := time.Now().Add(-time.Hour)
	base := time.Now().Add(-time.Minute).UnixNano()
	origin := hlc.NodeID{0x92}
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: base + n, NodeID: origin} }
	frontier := stamp(10)
	if err := svc.ApplyMutation(context.Background(), &pb.Mutation{
		Seq: 1, Origin: origin[:], Hlc: &pb.HLCTimestamp{
			WallNs: frontier.WallNs, Logical: frontier.Logical, NodeId: frontier.NodeID[:],
		},
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: &pb.Vertex{
				Key:        "frontier",
				Value:      &pb.Vertex_Nil{Nil: true},
				Expiration: timestamppb.New(future),
			},
		}}},
	}); err != nil {
		t.Fatalf("seed origin frontier: %v", err)
	}
	if !cache.PutVertexWithExpirationHLC("barrier-endpoint", &pb.Vertex{Key: "barrier-endpoint"}, past, stamp(1)) {
		t.Fatal("failed to seed vertex barrier")
	}
	if !cache.AddEdgeWithExpirationContribHLC("barrier-endpoint", "other", 1, future, graphcache.ContribID{1}, stamp(2)) {
		t.Fatal("failed to revive endpoint above barrier")
	}
	cache.DeleteEdgeHLC("barrier-endpoint", "other", stamp(3), future)
	cache.DeleteVertexHLC("tombstone-endpoint", stamp(4), future)
	if !cache.AddEdgeWithExpirationContribHLC("tombstone-endpoint", "other", 1, future, graphcache.ContribID{2}, stamp(5)) {
		t.Fatal("failed to revive endpoint after Vertex Delete")
	}
	cache.DeleteEdgeHLC("tombstone-endpoint", "other", stamp(6), future)
	if !cache.PutEdgeWithExpirationHLC("tail", "head", 1, past, stamp(7)) ||
		!cache.AddEdgeWithExpirationContribHLC("tail", "head", 2, future, graphcache.ContribID{3}, stamp(8)) {
		t.Fatal("failed to seed edge barrier and newer Add")
	}
	if !cache.PutEdgeWithExpirationHLC("put-tail", "put-head", 4, future, stamp(9)) ||
		!cache.AddEdgeWithExpirationContribHLC("put-tail", "put-head", 5, future, graphcache.ContribID{4}, stamp(10)) {
		t.Fatal("failed to seed live Put plus newer Add")
	}
	capture, err := source.Capture(t.Context(), policy)
	if err != nil {
		t.Fatal(err)
	}
	before := wholeStateArchive{Graph: capture.Graph, Receipts: capture.Receipts, Policy: capture.Policy, Origins: capture.Origins}
	var raw bytes.Buffer
	if err := encodeWholeStateArchive(&raw, before); err != nil {
		t.Fatal(err)
	}
	configure := func(c *graphcache.GraphCache[string, *pb.Vertex]) error {
		c.EnableSearchIndex(func(key string, _ *pb.Vertex) search.Document { return search.Text(key) }, strings.Compare)
		return nil
	}
	stage, err := stageReceiptWholeStateArchive(context.Background(), bytes.NewReader(raw.Bytes()), policy, time.Hour, configure)
	if err != nil {
		t.Fatal(err)
	}
	if stage.cutoffLocalSeq != before.Graph[0].GetHeader().GetCutoffLocalSeq() || len(stage.origins) != len(before.Origins) {
		t.Fatalf("staged cutoff/origins drift: %+v", stage)
	}
	graph := stage.graph.SnapshotReplication()
	assertStagedLiveGraphMatchesArchive(t, graph, before.Graph)
	if len(graph.Barriers.Vertices) != 1 || len(graph.Tombstones.Vertices) != 1 ||
		len(graph.Barriers.Edges) != 2 || len(graph.Tombstones.Edges) != 2 {
		t.Fatalf("staged causal floors drift: %+v", graph)
	}
	for _, marker := range graph.Tombstones.Vertices {
		if !marker.Expiration.Equal(future) {
			t.Fatalf("Vertex D4 deadline changed: %v, want %v", marker.Expiration, future)
		}
	}
	for _, marker := range graph.Tombstones.Edges {
		if !marker.Expiration.Equal(future) {
			t.Fatalf("Edge D4 deadline changed: %v, want %v", marker.Expiration, future)
		}
	}
	if got := stage.graph.CountByPrefix("barrier-endpoint"); got != 1 {
		t.Fatalf("barrier endpoint prefix count = %d", got)
	}
	if got := stage.graph.CountByPrefix("tombstone-endpoint"); got != 1 {
		t.Fatalf("tombstone endpoint prefix count = %d", got)
	}
	if got := stage.graph.SearchIndexMemoryStats(); got.Health != search.IndexHealthy || got.Documents == 0 {
		t.Fatalf("staged search index = %+v", got)
	}
	if stage.graph.PutVertexWithExpirationHLC("barrier-endpoint", &pb.Vertex{Key: "barrier-endpoint"}, future, stamp(0)) {
		t.Fatal("staged vertex barrier did not reject older Put")
	}
	if stage.graph.PutVertexWithExpirationHLC("tombstone-endpoint", &pb.Vertex{Key: "tombstone-endpoint"}, future, stamp(0)) {
		t.Fatal("staged vertex tombstone did not reject older Put")
	}
	if stage.graph.PutEdgeWithExpirationHLC("tail", "head", 9, future, stamp(0)) {
		t.Fatal("staged edge barrier did not reject older Put")
	}
	if weight, _, ok := stage.graph.GetEdgeDetail("tail", "head"); !ok || weight != 2 {
		t.Fatalf("staged Add after barrier = %v, %t", weight, ok)
	}
	if weight, _, ok := stage.graph.GetEdgeDetail("put-tail", "put-head"); !ok || weight != 9 {
		t.Fatalf("staged Put plus Add = %v, %t", weight, ok)
	}
	// The installed Add identity is still effective: replaying it must not
	// accumulate a second contribution.
	if stage.graph.AddEdgeWithExpirationContribHLC("tail", "head", 2, future, graphcache.ContribID{3}, stamp(8)) {
		t.Fatal("staged Add ContribID was lost")
	}
	if weight, _, ok := stage.graph.GetEdgeDetail("tail", "head"); !ok || weight != 2 {
		t.Fatalf("staged edge changed after duplicate Add: %v, %t", weight, ok)
	}
}

func assertStagedLiveGraphMatchesArchive(t *testing.T, staged graphcache.ReplicationSnapshot[string, *pb.Vertex], frames []*pb.SnapshotResponse) {
	t.Helper()
	vertices := make(map[string]*pb.SnapshotVertex)
	edges := make(map[archiveEdgeKey]*pb.SnapshotEdge)
	for _, frame := range frames[1 : len(frames)-1] {
		if item := frame.GetVertex(); item != nil {
			vertices[item.GetVertex().GetKey()] = item
		}
		if item := frame.GetEdge(); item != nil {
			edges[archiveEdgeKey{item.GetTail(), item.GetHead()}] = item
		}
	}
	if len(staged.Graph.Vertices) != len(vertices) || len(staged.Graph.Edges) != len(edges) {
		t.Fatalf("staged live graph count = %d/%d, archive = %d/%d",
			len(staged.Graph.Vertices), len(staged.Graph.Edges), len(vertices), len(edges))
	}
	for _, got := range staged.Graph.Vertices {
		want, ok := vertices[got.Key]
		wantHLC, _ := archiveHLC(want.GetHlc())
		if !ok || !proto.Equal(got.Value, want.GetVertex()) || got.HLC != wantHLC ||
			!got.Expiration.Equal(prototime.Expiration(want.GetVertex().GetExpiration())) {
			t.Fatalf("staged vertex %q differs from archive: %+v versus %+v", got.Key, got, want)
		}
	}
	for _, got := range staged.Graph.Edges {
		want, ok := edges[archiveEdgeKey{got.Tail, got.Head}]
		wantHLC, _ := archiveHLC(want.GetHlc())
		if !ok || got.HLC != wantHLC || len(got.Contributions) != len(want.GetContributions()) {
			t.Fatalf("staged edge %q→%q differs from archive: %+v versus %+v", got.Tail, got.Head, got, want)
		}
		contributions := make(map[graphcache.ContribID]*pb.SnapshotEdgeContribution, len(want.GetContributions()))
		for _, item := range want.GetContributions() {
			var id graphcache.ContribID
			copy(id[:], item.GetContribId())
			contributions[id] = item
		}
		for _, item := range got.Contributions {
			wantContribution, ok := contributions[item.ContribID]
			wantContributionHLC, _ := archiveHLC(wantContribution.GetHlc())
			if !ok || item.Weight != wantContribution.GetWeight() || item.HLC != wantContributionHLC ||
				!item.Expiration.Equal(prototime.Expiration(wantContribution.GetExpiration())) {
				t.Fatalf("staged contribution %q→%q (%x) differs from archive: %+v versus %+v",
					got.Tail, got.Head, item.ContribID, item, wantContribution)
			}
		}
	}
}

func TestReceiptWholeStateArchiveStageFailsWithoutCandidate(t *testing.T) {
	archive := wholeStateArchiveFixture(t)
	raw := encodedWholeStateArchive(t, archive)
	badPolicy := archive.Policy
	badPolicy.MaxEntries++
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name      string
		ctx       context.Context
		raw       []byte
		policy    mutationreceipt.Config
		configure func(*graphcache.GraphCache[string, *pb.Vertex]) error
	}{
		{"truncated late footer", context.Background(), raw[:len(raw)-1], archive.Policy, nil},
		{"wrong policy", context.Background(), raw, badPolicy, nil},
		{"canceled", canceled, raw, archive.Policy, nil},
		{"configurator populated graph", context.Background(), raw, archive.Policy, func(c *graphcache.GraphCache[string, *pb.Vertex]) error {
			return c.PutVertexWithExpiration("extra", &pb.Vertex{Key: "extra"}, time.Now().Add(time.Hour))
		}},
		{"configurator hid dangling edge", context.Background(), raw, archive.Policy, func(c *graphcache.GraphCache[string, *pb.Vertex]) error {
			// The archive has tail/head vertices and a 1.5-weight Add. A
			// hidden 99-weight bucket would become visible during their replay.
			c.PutEdgeWithExpiration("tail", "head", 99, time.Now().Add(time.Hour))
			c.DeleteVertices([]string{"tail", "head"})
			if visible := c.SnapshotGraph(); len(visible.Vertices) != 0 || len(visible.Edges) != 0 || c.EdgeCount() != 1 {
				t.Errorf("dangling-edge fixture: visible vertices=%d, edges=%d, physical edges=%d",
					len(visible.Vertices), len(visible.Edges), c.EdgeCount())
			}
			return nil
		}},
		{"search budget", context.Background(), raw, archive.Policy, func(c *graphcache.GraphCache[string, *pb.Vertex]) error {
			c.EnableSearchIndex(func(key string, _ *pb.Vertex) search.Document { return search.Text(key) }, strings.Compare,
				graphcache.WithSearchAnalysisLimits(search.SearchAnalysisLimits{MaxDocumentBytes: 1}))
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate, err := stageReceiptWholeStateArchive(tc.ctx, bytes.NewReader(tc.raw), tc.policy, time.Hour, tc.configure)
			if err == nil || candidate != nil {
				t.Fatalf("failed staging returned candidate=%p, err=%v", candidate, err)
			}
		})
	}
	if candidate, err := stageReceiptWholeStateArchive(context.Background(), nil, archive.Policy, time.Hour, nil); candidate != nil || !errors.Is(err, errWholeStateArchive) {
		t.Fatalf("nil reader returned candidate=%p, err=%v", candidate, err)
	}
	// A failed attempt cannot mutate the encoded archive or any prior
	// detached candidate; the entire staging graph is private to that call.
	valid, err := stageReceiptWholeStateArchive(context.Background(), bytes.NewReader(raw), archive.Policy, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, _, ok := valid.graph.GetEdgeDetail("tail", "head"); !ok || got != 1.5 {
		t.Fatalf("valid prior candidate changed: %v, %t", got, ok)
	}
	if !proto.Equal(archive.Graph[3], wholeStateArchiveFixture(t).Graph[3]) {
		t.Fatal("archive frame changed during failed staging")
	}
}

func TestReceiptWholeStateArchiveStageRejectsInconsistentFloors(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*wholeStateArchive)
	}{
		{"live vertex newer than barrier", func(a *wholeStateArchive) {
			stamp := proto.Clone(a.Graph[0].GetHeader().GetCutoffHlc()).(*pb.HLCTimestamp)
			stamp.WallNs--
			a.Graph = append(a.Graph[:1], append([]*pb.SnapshotResponse{{Entry: &pb.SnapshotResponse_VertexCausalBarrier{
				VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: "tail", Hlc: stamp},
			}}}, a.Graph[1:]...)...)
			a.Graph[len(a.Graph)-1].GetFooter().VertexCausalBarrierCount++
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := wholeStateArchiveFixture(t)
			tc.edit(&archive)
			var raw bytes.Buffer
			// Preserve the invalid graph inside a correctly checksummed container.
			if _, err := writeValidatedWholeStateArchive(t.Context(), &raw, archive); err != nil {
				t.Fatal(err)
			}
			candidate, err := stageReceiptWholeStateArchive(t.Context(), &raw, archive.Policy, time.Hour, nil)
			if !errors.Is(err, errWholeStateArchive) || candidate != nil {
				t.Fatalf("inconsistent archive yielded candidate=%p, err=%v", candidate, err)
			}
		})
	}
}

func TestReceiptWholeStateArchiveStageRejectsDuplicateTombstones(t *testing.T) {
	archive := wholeStateArchiveFixture(t)
	stamp := archive.Graph[0].GetHeader().GetCutoffHlc()
	deadline := timestamppb.New(time.Now().Add(time.Hour))
	id := [24]byte{1}
	tests := []struct {
		name  string
		frame *pb.SnapshotResponse
		count func(*pb.SnapshotFooter) *uint64
	}{
		{"vertex", &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexTombstone{
			VertexTombstone: &pb.SnapshotVertexTombstone{Key: "deleted", Hlc: stamp, Expiration: deadline},
		}}, func(f *pb.SnapshotFooter) *uint64 { return &f.VertexTombstoneCount }},
		{"edge", &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeTombstone{
			EdgeTombstone: &pb.SnapshotEdgeTombstone{Tail: "deleted", Head: "head", Hlc: stamp, Expiration: deadline},
		}}, func(f *pb.SnapshotFooter) *uint64 { return &f.EdgeTombstoneCount }},
		{"contribution", &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeContributionTombstone{
			EdgeContributionTombstone: &pb.SnapshotEdgeContributionTombstone{
				Tail: "deleted", Head: "head", ContribId: id[:], Hlc: stamp, Expiration: deadline,
			},
		}}, func(f *pb.SnapshotFooter) *uint64 { return &f.EdgeContributionTombstoneCount }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			candidate := archive
			footer := proto.CloneOf(archive.Graph[len(archive.Graph)-1])
			*tt.count(footer.GetFooter()) = 2
			candidate.Graph = append([]*pb.SnapshotResponse{archive.Graph[0], tt.frame, tt.frame}, archive.Graph[1:len(archive.Graph)-1]...)
			candidate.Graph = append(candidate.Graph, footer)
			var raw bytes.Buffer
			// Write a correct container so receive-side identity validation
			// handles the repeated record.
			if _, err := writeValidatedWholeStateArchive(t.Context(), &raw, candidate); err != nil {
				t.Fatal(err)
			}
			got, err := stageReceiptWholeStateArchive(t.Context(), &raw, archive.Policy, time.Hour, nil)
			if got != nil || !errors.Is(err, errWholeStateArchive) || !strings.Contains(err.Error(), "duplicate") {
				t.Fatalf("duplicate marker produced (%v, %v)", got, err)
			}
		})
	}
}

func TestReceiptWholeStateArchiveStageReapsNaturallyExpiredTombstones(t *testing.T) {
	archive := wholeStateArchiveFixture(t)
	expired := timestamppb.New(time.Now().Add(-time.Minute))
	archive.Graph = append(archive.Graph[:1], append([]*pb.SnapshotResponse{
		{Entry: &pb.SnapshotResponse_VertexTombstone{
			VertexTombstone: &pb.SnapshotVertexTombstone{
				Key: "old", Hlc: archive.Graph[0].GetHeader().GetCutoffHlc(), Expiration: expired,
			},
		}},
		{Entry: &pb.SnapshotResponse_EdgeTombstone{
			EdgeTombstone: &pb.SnapshotEdgeTombstone{
				Tail: "old-tail", Head: "old-head",
				Hlc: archive.Graph[0].GetHeader().GetCutoffHlc(), Expiration: expired,
			},
		}},
		{Entry: &pb.SnapshotResponse_EdgeContributionTombstone{
			EdgeContributionTombstone: &pb.SnapshotEdgeContributionTombstone{
				Tail: "old-tail", Head: "old-head",
				ContribId: append([]byte{8}, make([]byte, 23)...),
				Hlc:       archive.Graph[0].GetHeader().GetCutoffHlc(), Expiration: expired,
			},
		}},
	}, archive.Graph[1:]...)...)
	footer := archive.Graph[len(archive.Graph)-1].GetFooter()
	footer.VertexTombstoneCount++
	footer.EdgeTombstoneCount++
	footer.EdgeContributionTombstoneCount++
	raw := encodedWholeStateArchive(t, archive)

	candidate, err := stageReceiptWholeStateArchive(
		context.Background(), bytes.NewReader(raw), archive.Policy, time.Hour, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	tombstones := candidate.graph.SnapshotReplication().Tombstones
	if len(tombstones.Vertices) != 0 || len(tombstones.Edges) != 0 ||
		len(tombstones.EdgeContributions) != 0 {
		t.Fatalf("expired tombstones were resurrected: %+v", tombstones)
	}
}

func TestReceiptArchiveRetainsEdgeOnlyHistoryWithMissingHead(t *testing.T) {
	archive := wholeStateArchiveFixture(t)
	archive.Graph[3].GetEdge().NoEndpointCreation = true
	archive.Graph = append(archive.Graph[:2], archive.Graph[3:]...)
	archive.Graph[len(archive.Graph)-1].GetFooter().VertexCount = 1
	raw := encodedWholeStateArchive(t, archive)
	stage, err := stageReceiptWholeStateArchive(t.Context(), bytes.NewReader(raw), archive.Policy, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := stage.graph.GetVertex("head"); ok {
		t.Fatal("archive fabricated missing head")
	}
	if len(stage.graph.SnapshotEdges()) != 0 {
		t.Fatal("archive exposed dangling Edge")
	}
	if rows := stage.graph.SnapshotReplication().Graph.Edges; len(rows) != 1 || len(rows[0].Contributions) != 1 {
		t.Fatal("archive erased accepted Add", rows)
	}
	if err := stage.graph.PutVertex("head", &pb.Vertex{Key: "head"}); err != nil {
		t.Fatal(err)
	}
	if weight, ok := stage.graph.GetWeight("tail", "head"); !ok || weight != 1.5 {
		t.Fatal("archive history changed", weight, ok)
	}
	archive.Graph[2].GetEdge().NoEndpointCreation = false
	var invalid bytes.Buffer
	if err := encodeWholeStateArchive(&invalid, archive); err == nil {
		t.Fatal("unflagged dangling history accepted")
	}
}

func TestReceiptArchiveInheritedVertexExpiresInTransit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		archive := wholeStateArchiveFixtureAt(t, time.Now())
		v := archive.Graph[1].GetVertex()
		key := v.GetVertex().GetKey()
		v.Vertex.Expiration = timestamppb.New(time.Now().Add(time.Minute))
		barrier := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexCausalBarrier{
			VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: key, Hlc: v.Hlc},
		}}
		footer := archive.Graph[len(archive.Graph)-1]
		footer.GetFooter().VertexCausalBarrierCount = 1
		footer.GetFooter().EdgeCount = 0
		archive.Graph = []*pb.SnapshotResponse{archive.Graph[0], barrier, archive.Graph[1], archive.Graph[2], footer}
		raw := encodedWholeStateArchive(t, archive)
		time.Sleep(time.Minute)
		stage, err := stageReceiptWholeStateArchive(t.Context(), bytes.NewReader(raw), archive.Policy, time.Hour, nil)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := archiveHLC(v.Hlc)
		floors := stage.graph.SnapshotCausalBarriers().Vertices
		if _, found := stage.graph.GetVertex(key); found || len(floors) != 1 || floors[0].Key != key || floors[0].HLC != want {
			t.Fatalf("at the deadline: live=%t, floors=%v, want %v", found, floors, want)
		}
	})
}

func TestArchiveVertexFloorCutAllowsUnorderedInput(t *testing.T) {
	barrier := func(key string) *pb.SnapshotResponse {
		return &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexCausalBarrier{
			VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: key},
		}}
	}
	first, last := barrier("a"), barrier("z")
	for _, floors := range [][]*pb.SnapshotResponse{{first, last}, {last, first}} {
		var cursor archiveVertexFloorCursor
		for i := range floors {
			cursor.observe(floors[i:])
		}
		for _, query := range []struct {
			key  string
			want *pb.SnapshotResponse
		}{{"b", nil}, {"z", last}, {"a", first}, {"zz", nil}, {"z", last}, {"0", nil}} {
			if got := cursor.get(query.key); got != query.want {
				t.Fatalf("lookup %q = %v, want %v", query.key, got, query.want)
			}
		}
	}
}

func BenchmarkReceiptArchiveVertexFloorLookup(b *testing.B) {
	const count = 4096
	frames := []*pb.SnapshotResponse{{Entry: &pb.SnapshotResponse_Header{Header: &pb.SnapshotHeader{}}}}
	var deletes []*pb.SnapshotResponse
	keys := make([]string, count)
	for i := range count {
		key := fmt.Sprintf("data:%05d", i)
		keys[i] = key
		if i%2 == 0 {
			frames = append(frames, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexCausalBarrier{
				VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: key},
			}})
		} else {
			deletes = append(deletes, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexTombstone{
				VertexTombstone: &pb.SnapshotVertexTombstone{Key: key},
			}})
		}
	}
	frames = append(frames, deletes...)
	frames = append(frames, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Footer{Footer: &pb.SnapshotFooter{
		VertexCausalBarrierCount: count / 2, VertexTombstoneCount: count / 2,
	}}})
	b.ReportAllocs()
	for b.Loop() {
		var barriers, tombstones archiveVertexFloorCursor
		for i := 1; i < len(frames)-1; i++ {
			if frames[i].GetVertexCausalBarrier() != nil {
				barriers.observe(frames[i:])
			} else {
				tombstones.observe(frames[i:])
			}
		}
		for _, key := range keys {
			if barriers.get(key) == nil && tombstones.get(key) == nil {
				b.Fatal(key)
			}
		}
	}
}
