package dataruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/decisiontrace"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A fixed-work diagnostic: 19 ordinary receipt RPCs per eight-item cycle,
// represented either by one mixed call or two homogeneous receipt calls.
// This serial microbenchmark does not qualify offered-load or HA latency SLOs.
func BenchmarkGraphMutationCoexistence(b *testing.B) {
	for _, hot := range []bool{false, true} {
		for _, mixed := range []bool{false, true} {
			b.Run(fmt.Sprintf("hot=%v/mixed=%v", hot, mixed), func(b *testing.B) {
				runtime, svc, _ := newActivatedReceiptServiceWithLimits(b, 8*b.N+8, uint64(8*b.N+8)*4096)
				calls := make([]func() error, b.N)
				ordinary := make([]int64, 0, b.N)
				mixedTimes := make([]int64, 0, b.N/20+1)
				issued := time.Now().Add(-time.Second)
				items := 0
				for i := range calls {
					prefix := fmt.Sprintf("cycle:%d:", i)
					if hot {
						prefix = "hot:"
					}
					vertices := make([]*pb.Vertex, 4)
					edges := make([]*pb.Edge, 4)
					ids := make([][]byte, 4)
					for j := range vertices {
						vertices[j] = &pb.Vertex{Key: fmt.Sprintf("%s%d", prefix, j), Value: &pb.Vertex_String_{String_: "bounded record"}}
						if err := runtime.graph.PutVertex(vertices[j].Key, vertices[j]); err != nil {
							b.Fatal(err)
						}
						edges[j] = &pb.Edge{Tail: vertices[j].Key, Head: fmt.Sprintf("%s%d", prefix, (j+1)%4), Weight: 1}
						ids[j] = make([]byte, 24)
						binary.BigEndian.PutUint64(ids[j][16:], uint64(4*i+j+1))
					}
					identity := receiptBenchmarkContext(b, runtime, issued, uint64(8*i))
					if i%20 != 19 {
						items++
						if i%2 == 0 {
							calls[i] = func() error {
								_, err := svc.PutVertex(b.Context(), &pb.PutVertexRequest{Vertex: vertices[0], ReceiptContext: identity})
								return err
							}
						} else {
							calls[i] = func() error {
								_, err := svc.AddEdge(b.Context(), &pb.AddEdgeRequest{Edge: edges[0], ContribId: ids[0], ReceiptContext: identity})
								return err
							}
						}
						continue
					}
					items += 8
					for j := 1; j < 8; j++ {
						identity.OperationIds = append(identity.OperationIds, receiptBenchmarkContext(b, runtime, issued, uint64(8*i+j)).OperationIds[0])
					}
					if mixed {
						request := &pb.MutateGraphRequest{ReceiptContext: identity}
						for _, v := range vertices {
							request.Items = append(request.Items, &pb.GraphMutationItem{Operation: &pb.GraphMutationItem_PutVertex{PutVertex: v}})
						}
						for j, e := range edges {
							request.Items = append(request.Items, &pb.GraphMutationItem{Operation: &pb.GraphMutationItem_AddEdge{AddEdge: &pb.GraphMutationEdgeAdd{Edge: e, ContribId: ids[j]}}})
						}
						calls[i] = func() error { _, err := svc.MutateGraph(b.Context(), request); return err }
					} else {
						putIdentity := proto.Clone(identity).(*pb.MutationReceiptContext)
						putIdentity.OperationIds = putIdentity.OperationIds[:4]
						addIdentity := proto.Clone(identity).(*pb.MutationReceiptContext)
						addIdentity.OperationIds = addIdentity.OperationIds[4:]
						addIdentity.LogicalCallId = receiptBenchmarkContext(b, runtime, issued, uint64(8*i+4)).LogicalCallId
						calls[i] = func() error {
							if _, err := svc.PutVertices(b.Context(), &pb.PutVerticesRequest{Vertices: vertices, ReceiptContext: putIdentity}); err != nil {
								return err
							}
							_, err := svc.AddEdges(b.Context(), &pb.AddEdgesRequest{Edges: edges, ContribIds: ids, ReceiptContext: addIdentity})
							return err
						}
					}
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i, call := range calls {
					start := time.Now()
					if err := call(); err != nil {
						b.Fatal(err)
					}
					elapsed := time.Since(start).Nanoseconds()
					if i%20 == 19 {
						mixedTimes = append(mixedTimes, elapsed)
					} else {
						ordinary = append(ordinary, elapsed)
					}
				}
				b.StopTimer()
				b.ReportMetric(float64(items)/b.Elapsed().Seconds(), "items/s")
				if len(ordinary) > 0 {
					slices.Sort(ordinary)
					b.ReportMetric(float64(ordinary[(len(ordinary)-1)*95/100]), "ordinary-p95-ns")
					b.ReportMetric(float64(ordinary[(len(ordinary)-1)*99/100]), "ordinary-p99-ns")
				}
				if len(mixedTimes) > 0 {
					slices.Sort(mixedTimes)
					b.ReportMetric(float64(mixedTimes[len(mixedTimes)/2]), "eight-item-p50-ns")
				}
			})
		}
	}
}

func graphMutationTestRequest(t testing.TB, runtime *ServingRuntime, seed byte) *pb.MutateGraphRequest {
	id := graphcache.ContribID{1}
	return &pb.MutateGraphRequest{ReceiptContext: publicReceiptContext(t, runtime, seed, 3), Items: []*pb.GraphMutationItem{
		{Operation: &pb.GraphMutationItem_PutVertex{PutVertex: &pb.Vertex{Key: "a", Value: &pb.Vertex_String_{String_: "first"}}}},
		{Operation: &pb.GraphMutationItem_PutVertex{PutVertex: &pb.Vertex{Key: "b", Value: &pb.Vertex_String_{String_: "second"}}}},
		{Operation: &pb.GraphMutationItem_AddEdge{AddEdge: &pb.GraphMutationEdgeAdd{Edge: &pb.Edge{Tail: "a", Head: "b", Weight: 2}, ContribId: id[:]}}},
	}}
}

func TestGraphMutationPublicOneDecision(t *testing.T) {
	// Fake elapsed time keeps the success-path assertions independent of host scheduling.
	synctest.Test(t, func(t *testing.T) {
		runtime, svc, _ := newActivatedReceiptService(t, 16)
		req := graphMutationTestRequest(t, runtime, 0x51)
		before := runtime.log.Len()
		response, err := svc.MutateGraph(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if len(response.GetResults()) != 3 || response.Results[0].GetPutVertex() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE || response.Results[2].GetAddEdgeEffectiveWeight() != 2 {
			t.Fatal(response)
		}
		if weight, ok := runtime.graph.GetWeight("a", "b"); !ok || weight != 2 {
			t.Fatal(weight, ok)
		}
		if runtime.log.Len() != before+1 || svc.LocalSeq(svc.clock.NodeID()) != 1 {
			t.Fatal("not one WAL/origin decision")
		}
		if err := runtime.graph.PutVertex("a", &pb.Vertex{Key: "a", Value: &pb.Vertex_String_{String_: "later"}}); err != nil {
			t.Fatal(err)
		}
		duplicate, err := svc.MutateGraph(t.Context(), proto.Clone(req).(*pb.MutateGraphRequest))
		if err != nil || !proto.Equal(response, duplicate) || runtime.log.Len() != before+1 {
			t.Fatal(duplicate, err)
		}
		statuses, err := svc.GetReceiptStatuses(t.Context(), &pb.GetReceiptStatusesRequest{OperationIds: req.ReceiptContext.OperationIds})
		if err != nil {
			t.Fatal(err)
		}
		for i, status := range statuses.GetStatuses() {
			r := status.GetReceipt()
			if r == nil || r.GetItemIndex() != uint32(i) || r.GetItemCount() != 3 {
				t.Fatal(status)
			}
		}
		changed := proto.Clone(req).(*pb.MutateGraphRequest)
		changed.Items[2].GetAddEdge().Edge.Weight = 3
		if _, err := svc.MutateGraph(t.Context(), changed); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatal(err)
		}
	})
}

func TestGraphMutationUsesOmittedLargeReceiptVertex(t *testing.T) {
	ctx := t.Context()
	cfg := durableRuntimeTestConfig(t.TempDir())
	cfg.NamespaceFormat = keyspace.Version
	cfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		graph.RetainDanglingEdgeHistory()
		graphcache.EnableStorageKeyPrefixIndex(graph)
		return nil
	}
	open := func(fresh bool) (*ServingRuntime, *Executor) {
		t.Helper()
		db, err := graphstore.Open(ctx, cfg.Path, cfg.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](cfg.DefaultTTL)
		if err := cfg.ConfigureGraph(graph); err != nil {
			t.Fatal(err)
		}
		stage, err := RestoreReceiptStorage(ctx, graph, db)
		if err != nil {
			t.Fatal(err)
		}
		rt, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, fresh)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		svc, replication := rt.Executor().WithTombstoneTTL(time.Hour), rt.Replication()
		if err := rt.CertifyInstallation(svc, replication); err != nil {
			t.Fatal(err)
		}
		if err := rt.CertifyReceiptBackup(svc, replication); err != nil {
			t.Fatal(err)
		}
		if err := rt.ActivatePublicReceipts(svc, replication); err != nil {
			t.Fatal(err)
		}
		return rt, svc
	}
	rt, svc := open(true)
	large := &pb.Vertex{Key: "large", Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{0x51}, graphcache.GraphMutationMaxScratchBytes+1)},
		Expiration: timestamppb.New(time.Now().Add(time.Hour))}
	if _, err := svc.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: large}); err != nil {
		t.Fatal(err)
	}
	if rt.graph.VertexCount() != 1 || len(rt.graph.SnapshotVertices()) != 0 {
		t.Fatal("ordinary Put retained a descriptor for the isolated large Vertex")
	}
	id := graphcache.ContribID{1}
	request := &pb.MutateGraphRequest{ReceiptContext: publicReceiptContext(t, rt, 0x59, 2), Items: []*pb.GraphMutationItem{
		{Operation: &pb.GraphMutationItem_PutVertex{PutVertex: &pb.Vertex{Key: "small", Value: &pb.Vertex_String_{String_: "new"}}}},
		{Operation: &pb.GraphMutationItem_AddEdge{AddEdge: &pb.GraphMutationEdgeAdd{Edge: &pb.Edge{Tail: "large", Head: "small", Weight: 7}, ContribId: id[:]}}},
	}}
	write := rt.tarp.stage
	rejectedByWriter := false
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := write(ctx, gen, snap, w, keys, writer); err != nil {
			return err
		}
		rejectedByWriter = true
		return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse mixed WAL")}
	}
	failed, publicationErr := svc.Public().MutateGraph(ctx, request)
	rt.tarp.stage = write
	if !rejectedByWriter || failed != nil || publicationErr == nil || svc.LocalSeq(cfg.NodeID) != 1 || rt.graph.VertexCount() != 1 ||
		rt.graph.EdgeCount() != 0 || len(rt.graph.SnapshotVertices()) != 0 {
		t.Fatalf("refused mixed write changed warm/cold projection: %v/%v, sequence %d", failed, publicationErr, svc.LocalSeq(cfg.NodeID))
	}
	result, err := svc.Public().MutateGraph(ctx, request)
	if err != nil || len(result.GetResults()) != 2 || result.Results[0].GetPutVertex() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE ||
		result.Results[1].GetAddEdgeEffectiveWeight() != 7 || svc.LocalSeq(cfg.NodeID) != 2 {
		t.Fatalf("mixed publication = %v/%v, sequence %d", result, err, svc.LocalSeq(cfg.NodeID))
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	_, reopened := open(false)
	duplicate, err := reopened.Public().MutateGraph(ctx, request)
	if err != nil || !proto.Equal(result, duplicate) || reopened.LocalSeq(cfg.NodeID) != 2 {
		t.Fatalf("mixed original receipt after reopen = %v/%v, sequence %d", duplicate, err, reopened.LocalSeq(cfg.NodeID))
	}
	vertex, err := reopened.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: large.Key})
	if err != nil || !proto.Equal(vertex.GetVertex(), large) {
		t.Fatalf("untouched large Vertex after replay: payload length %d, error %v", len(vertex.GetVertex().GetBytes()), err)
	}
}

func TestGraphMutationPreservesCertifiedTopology(t *testing.T) {
	// Exercise the real WAL refusal and repair with elapsed time independent
	// of host scheduling. The mixed pre-WAL deadlines have separate tests.
	synctest.Test(t, testGraphMutationPreservesCertifiedTopology)
}

func testGraphMutationPreservesCertifiedTopology(t *testing.T) {
	ctx := t.Context()
	cfg := durableRuntimeTestConfig(t.TempDir())
	cfg.DefaultTTL = 0
	cfg.NamespaceFormat = keyspace.Version
	cfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		graph.RetainDanglingEdgeHistory()
		graphcache.EnableStorageKeyPrefixIndex(graph)
		return nil
	}
	activate := func(rt *ServingRuntime) *Executor {
		t.Helper()
		t.Cleanup(func() { _ = rt.Close() })
		svc, replication := rt.Executor().WithTombstoneTTL(time.Hour), rt.Replication()
		if err := rt.CertifyInstallation(svc, replication); err != nil {
			t.Fatal(err)
		}
		if err := rt.CertifyReceiptBackup(svc, replication); err != nil {
			t.Fatal(err)
		}
		if err := rt.ActivatePublicReceipts(svc, replication); err != nil {
			t.Fatal(err)
		}
		return svc
	}
	seed, err := OpenReceiptDatabase(ctx, cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	svc := activate(seed)
	deadline := timestamppb.New(time.Now().Add(30 * time.Minute))
	large := &pb.Vertex{Key: "large", Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{0x37}, graphcache.GraphMutationMaxScratchBytes+1)}, Expiration: deadline}
	head := &pb.Vertex{Key: "head", Value: &pb.Vertex_String_{String_: "initial"}, Expiration: deadline}
	for _, vertex := range []*pb.Vertex{large, head, {Key: "isolated"}} {
		if _, err := svc.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex}); err != nil {
			t.Fatal(err)
		}
	}
	oldID := graphcache.ContribID{1}
	if _, err := svc.Public().AddEdge(ctx, &pb.AddEdgeRequest{
		Edge: &pb.Edge{Tail: large.Key, Head: head.Key, Weight: 3}, ContribId: oldID[:],
	}); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	open := func() (*ServingRuntime, *Executor) {
		t.Helper()
		db, err := graphstore.OpenExisting(ctx, cfg.Path, cfg.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](cfg.DefaultTTL)
		if err := cfg.ConfigureGraph(graph); err != nil {
			t.Fatal(err)
		}
		stage, err := RestoreNamespacedReceiptStorage(ctx, graph, db)
		if err != nil {
			t.Fatal(err)
		}
		rt, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		return rt, activate(rt)
	}
	rt, svc := open()
	if !rt.graph.UsesSettledUnprojectedEdgeHeaders() || rt.graph.VertexCount() != 3 || rt.graph.EdgeCount() != 1 || len(rt.graph.SnapshotVertices()) != 0 {
		t.Fatal("predecessor did not reopen with omitted finite connected topology")
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	old, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	put := func(key, value string) *pb.GraphMutationItem {
		return &pb.GraphMutationItem{Operation: &pb.GraphMutationItem_PutVertex{
			PutVertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}, Expiration: deadline},
		}}
	}
	add := func(tail, head string, weight float32, identity byte) *pb.GraphMutationItem {
		id := graphcache.ContribID{identity}
		return &pb.GraphMutationItem{Operation: &pb.GraphMutationItem_AddEdge{AddEdge: &pb.GraphMutationEdgeAdd{
			Edge: &pb.Edge{Tail: tail, Head: head, Weight: weight}, ContribId: id[:],
		}}}
	}
	request := &pb.MutateGraphRequest{ReceiptContext: publicReceiptContext(t, rt, 0x53, 5), Items: []*pb.GraphMutationItem{
		put(head.Key, "replacement"), put("new", "new"), add(large.Key, head.Key, 4, 2),
		add("isolated", "new", 5, 3), add(large.Key, "new", 6, 4),
	}}
	originalSeq := svc.LocalSeq(cfg.NodeID)
	write := rt.tarp.stage
	rejected := false
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := write(ctx, gen, snap, w, keys, writer); err != nil {
			return err
		}
		rejected = true
		return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse mixed WAL")}
	}
	failed, refusal := svc.Public().MutateGraph(ctx, request)
	rt.tarp.stage = write
	if !rejected || failed != nil || refusal == nil || svc.LocalSeq(cfg.NodeID) != originalSeq || rt.graph.VertexCount() != 3 ||
		rt.graph.EdgeCount() != 1 || len(rt.graph.SnapshotVertices()) != 0 || rt.graph.StorageError() != nil {
		t.Fatalf("definite refusal changed topology or reached the wrong writer: %v/%v", failed, refusal)
	}
	result, err := svc.Public().MutateGraph(ctx, request)
	if err != nil || len(result.GetResults()) != 5 || result.Results[0].GetPutVertex() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE ||
		result.Results[1].GetPutVertex() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE || result.Results[2].GetAddEdgeEffectiveWeight() != 7 ||
		result.Results[3].GetAddEdgeEffectiveWeight() != 5 || result.Results[4].GetAddEdgeEffectiveWeight() != 6 {
		t.Fatalf("mixed publication = %v/%v", result, err)
	}
	if !rt.graph.UsesSettledUnprojectedEdgeHeaders() || rt.graph.VertexCount() != 4 || rt.graph.EdgeCount() != 3 || len(rt.graph.SnapshotVertices()) != 0 {
		t.Fatal("mixed publication grew eligible finite Vertex descriptors or lost topology")
	}
	if observed, err := svc.CommittedOriginSequence(ctx, cfg.NodeID); err != nil || observed != originalSeq+1 {
		t.Fatalf("mixed Native Origin = %d/%v", observed, err)
	}
	if before, found, err := rows.GetVertex(old.Snapshot, old.Generation, keyspace.DataPrefix+head.Key); err != nil || !found || before.Value.GetString_() != "initial" {
		t.Fatalf("old pin lost the replaced Vertex: %+v/%t/%v", before, found, err)
	}
	oldEdge := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + large.Key, Head: keyspace.DataPrefix + head.Key}
	if _, found, err := rows.GetSource(old.Snapshot, old.Generation, oldEdge, graphstore.SourceID{ContribID: graphcache.ContribID{2}}); err != nil || found {
		t.Fatalf("old pin found the mixed Source: %t/%v", found, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, next := open()
	duplicate, err := next.Public().MutateGraph(ctx, request)
	if err != nil || !proto.Equal(duplicate, result) || next.LocalSeq(cfg.NodeID) != originalSeq+1 || !reopened.graph.UsesSettledUnprojectedEdgeHeaders() {
		t.Fatalf("original mixed Receipt after reopen = %v/%v", duplicate, err)
	}
	if vertex, err := next.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: large.Key}); err != nil || !proto.Equal(vertex.GetVertex(), large) {
		t.Fatalf("untouched large Vertex: bytes=%d, error=%v", len(vertex.GetVertex().GetBytes()), err)
	}
}

func TestGraphMutationMaximumItemsAndPreflightBytes(t *testing.T) {
	runtime, svc, _ := newActivatedReceiptService(t, 128)
	request := graphMutationTestRequest(t, runtime, 0x68)
	request.ReceiptContext = publicReceiptContext(t, runtime, 0x68, 64)
	for i := 1; i < 62; i++ {
		item := proto.Clone(request.Items[2]).(*pb.GraphMutationItem)
		item.GetAddEdge().ContribId[0] = byte(i + 1)
		request.Items = append(request.Items, item)
	}
	if vertices, err := validateGraphMutationItems(request.Items, "", nil); err != nil || vertices != 2 {
		t.Fatal("64-item shape rejected", vertices, err)
	}
	before := runtime.graph.SnapshotReplication()
	response, err := svc.MutateGraph(t.Context(), request)
	wantEntries, wantDecisions := 64, 1
	if err != nil {
		// The item limit is not a latency guarantee. Race/coverage overhead
		// may exhaust the unchanged pre-WAL budget; that must abort everything.
		if connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.Is(err, graphcache.ErrGraphMutationBudget) || response != nil {
			t.Fatal(response, err)
		}
		if !reflect.DeepEqual(before, runtime.graph.SnapshotReplication()) {
			t.Fatal("budget rejection published graph state")
		}
		wantEntries, wantDecisions = 0, 0
	} else if len(response.GetResults()) != 64 || response.Results[63].GetAddEdgeEffectiveWeight() != 124 {
		t.Fatal(response)
	}
	if runtime.log.Len() != wantDecisions || runtime.ReceiptStats().Entries != wantEntries || svc.LocalSeq(svc.clock.NodeID()) != uint64(wantDecisions) {
		t.Fatal("maximum-size call published an incomplete decision")
	}
	t.Logf("64-item call: decisions=%d receipts=%d", wantDecisions, wantEntries)
	extra := proto.Clone(request.Items[2]).(*pb.GraphMutationItem)
	extra.GetAddEdge().ContribId[0] = 64
	request.Items = append(request.Items, extra)
	request.ReceiptContext = publicReceiptContext(t, runtime, 0x69, 65)
	if _, err := validateGraphMutationItems(request.Items, "", nil); err == nil {
		t.Fatal("65-item shape accepted")
	}
	if _, err := svc.MutateGraph(t.Context(), request); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatal("65 items not rejected during preflight", err)
	}
	request = graphMutationTestRequest(t, runtime, 0x6a)
	request.Items[0].GetPutVertex().Value = &pb.Vertex_Bytes{Bytes: make([]byte, graphMutationMaxBytes)}
	if _, err := svc.MutateGraph(t.Context(), request); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatal("oversized request not rejected during preflight", err)
	}
	if runtime.log.Len() != wantDecisions || runtime.ReceiptStats().Entries != wantEntries {
		t.Fatal("preflight rejection published")
	}
}

func TestGraphMutationPublicRejectsBeforePublication(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*pb.MutateGraphRequest)
	}{
		{"missing receipt", func(r *pb.MutateGraphRequest) { r.ReceiptContext = nil }},
		{"missing endpoint", func(r *pb.MutateGraphRequest) { r.Items[2].GetAddEdge().Edge.Head = "missing" }},
		{"implicit contribution", func(r *pb.MutateGraphRequest) { r.Items[2].GetAddEdge().ContribId = nil }},
		{"duplicate vertex", func(r *pb.MutateGraphRequest) { r.Items[1].GetPutVertex().Key = "a" }},
		{"interleaved", func(r *pb.MutateGraphRequest) { r.Items[1], r.Items[2] = r.Items[2], r.Items[1] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime, svc, _ := newActivatedReceiptService(t, 16)
			r := graphMutationTestRequest(t, runtime, 0x52)
			tc.edit(r)
			if _, err := svc.MutateGraph(t.Context(), r); err == nil {
				t.Fatal("accepted")
			}
			if runtime.graph.VertexCount() != 0 || runtime.log.Len() != 0 || runtime.ReceiptStats().Entries != 0 {
				t.Fatal("rejection published state")
			}
		})
	}
}

func TestGraphMutationDefiniteAbort(t *testing.T) {
	capture := captureGraphMutationForTest(t)
	var attempts []mutationlog.Entry
	f := newReceiptEdgeDeleteFixture(t, receiptEdgeDeleteWALFunc(func(e mutationlog.Entry) error {
		attempts = append(attempts, e)
		return &mutationlog.DefiniteWALAbort{Cause: errors.New("injected")}
	}))
	runtime := bindPublicReceiptFixtureForConcurrencyTest(t, f)
	before := f.cache.SnapshotReplication()
	_, err := f.service.MutateGraph(t.Context(), graphMutationTestRequest(t, runtime, 0x53))
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatal(err)
	}
	after := f.cache.SnapshotReplication()
	if !reflect.DeepEqual(before, after) || f.coordinator.store.Stats().Entries != 0 || f.log.Len() != 0 {
		t.Fatal("abort leaked state")
	}
	if len(attempts) != 1 {
		t.Fatalf("attempts=%d", len(attempts))
	}
	if _, ok := attempts[0].Op.(*graphMutationEnvelope); !ok {
		t.Fatalf("WAL type %T", attempts[0].Op)
	}
	stages := graphMutationDiagnosticStages(t, capture)
	if stages["publication_enter"].Object == 0 || stages["publication_complete"].Object != 0 {
		t.Fatal("failed publication incorrectly reported as complete", stages)
	}
}

func TestGraphMutationCancellationDuringWALCannotAbortCommit(t *testing.T) {
	capture := captureGraphMutationForTest(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	walCalls := 0
	cancelledInWAL := false
	f := newReceiptEdgeDeleteFixture(t, receiptEdgeDeleteWALFunc(func(mutationlog.Entry) error {
		walCalls++
		if ctx.Err() != nil {
			t.Fatal("caller cancelled before WAL entry", ctx.Err())
		}
		cancel()
		cancelledInWAL = ctx.Err() == context.Canceled
		return nil
	}))
	runtime := bindPublicReceiptFixtureForConcurrencyTest(t, f)
	request := graphMutationTestRequest(t, runtime, 0x66)
	originalRequest := proto.Clone(request)
	beforeGraph := f.cache.SnapshotReplication()
	beforeLog := f.log.RetainedEntries()
	beforeEvicted := f.log.Evicted()
	beforeOrigins := f.service.origins.States()
	beforeReceipts, err := captureTestActiveReceipts(runtime)
	if err != nil {
		t.Fatal(err)
	}
	beforeStats := runtime.ReceiptStats()
	beforeFaultCh := f.service.publicationFaultCh
	lastHighWater := beforeStats.HighWaterMillis
	// Core admission can refuse this fixture before its WAL precondition is
	// reached. Only a publication-free refusal may acquire that precondition
	// again; the original request, caller context and production budgets stay
	// unchanged. Exhaustion must fail because cancellation was not exercised.
	assertPublicationFree := func() {
		t.Helper()
		if !f.service.graphMutationAdmission.TryLock() {
			t.Fatal("refusal retained mixed mutation admission")
		}
		f.service.graphMutationAdmission.Unlock()
		admission := runtime.receipt.operationAdmission
		if !admission.mu.TryLock() {
			t.Fatal("refusal retained receipt admission ownership")
		}
		readers, exclusive := admission.readers, admission.exclusive
		admission.mu.Unlock()
		if readers != 0 || exclusive {
			t.Fatal("refusal retained receipt admission", readers, exclusive)
		}
		if !f.service.replicationCutMu.TryRLock() {
			t.Fatal("refusal retained publication ownership")
		}
		defer f.service.replicationCutMu.RUnlock()
		certificate := f.service.replicationCutMu.readCertificate.Load()
		if !certificate.stable() || certificate.faulted || f.service.publicationFaultCount != 0 ||
			f.service.receiptCommitFaulted || f.service.snapshotInstallFaulted ||
			f.service.pendingLocalMutation != nil || len(f.service.pendingMutations) != 0 ||
			f.service.pendingCount != 0 || f.service.pendingBytes != 0 ||
			f.service.activeSnapshotInstall.Load() != nil || f.service.publicationFaultCh != beforeFaultCh {
			t.Fatal("refusal changed publication/fault state")
		}
		if !f.service.receiptOriginCutMu.TryRLock() {
			t.Fatal("refusal retained receipt origin ownership")
		}
		f.service.receiptOriginCutMu.RUnlock()
		// These existing reads reacquire the graph and staged visibility cuts.
		// Core Abort releases its search lock before those cuts; no new mutation
		// or clock reset is used to repair a rejected attempt.
		if _, live := f.cache.GetVertex("a"); live || !reflect.DeepEqual(beforeGraph, f.cache.SnapshotReplication()) {
			t.Fatal("refusal published graph state")
		}
		if !reflect.DeepEqual(beforeLog, f.log.RetainedEntries()) || f.log.Evicted() != beforeEvicted ||
			!reflect.DeepEqual(beforeOrigins, f.service.origins.States()) {
			t.Fatal("refusal published a log/origin decision")
		}
		receipts, snapshotErr := captureTestActiveReceipts(runtime)
		if snapshotErr != nil {
			t.Fatal("refusal left receipt state unavailable", snapshotErr)
		}
		stats := runtime.ReceiptStats()
		if receipts.Version != beforeReceipts.Version || receipts.Epoch != beforeReceipts.Epoch ||
			receipts.PolicyFingerprint != beforeReceipts.PolicyFingerprint ||
			!reflect.DeepEqual(receipts.Receipts, beforeReceipts.Receipts) ||
			stats.Entries != beforeStats.Entries || stats.Bytes != beforeStats.Bytes ||
			stats.OldestDeadlineMillis != beforeStats.OldestDeadlineMillis ||
			stats.LocalAdmissionRejects != beforeStats.LocalAdmissionRejects ||
			stats.ReplicationCapacityStalls != beforeStats.ReplicationCapacityStalls ||
			stats.NoLongerProvableLookups != beforeStats.NoLongerProvableLookups {
			t.Fatal("refusal changed committed receipts or accounting", stats)
		}
		// Begin/Abort retain legitimate monotonic clock observations. Compare
		// committed rows and deadlines above, rather than whole-Stats equality.
		if stats.HighWaterMillis < lastHighWater || receipts.ClockHighWaterMillis != stats.HighWaterMillis {
			t.Fatal("refusal moved receipt clock high-water backwards", stats.HighWaterMillis, lastHighWater)
		}
		lastHighWater = stats.HighWaterMillis
	}
	assertPublicationFree()
	var response *pb.MutateGraphResponse
	var stages map[string]decisiontrace.Event
	for attempt := 1; attempt <= 4; attempt++ {
		response, err = f.service.MutateGraph(ctx, request)
		// Drain each call separately: elapsed diagnostic counters restart at
		// admission, and operation_budget remains mandatory even on refusal.
		stages = graphMutationDiagnosticStages(t, capture)
		t.Logf("admission attempt=%d WAL calls=%d code=%v stages=%v", attempt, walCalls, connect.CodeOf(err), stages)
		if err == nil {
			break
		}
		budgetErr, exactBudget := err.(*connect.Error)
		if !exactBudget || budgetErr.Code() != connect.CodeResourceExhausted || budgetErr.Unwrap() != graphcache.ErrGraphMutationBudget ||
			response != nil || ctx.Err() != nil || walCalls != 0 ||
			stages["publication_enter"].Object != 0 || stages["publication_complete"].Object != 0 {
			t.Fatal("refusal was not a publication-free Core admission", response, err, ctx.Err(), walCalls, stages)
		}
		if !proto.Equal(request, originalRequest) {
			t.Fatal("admission changed the original request")
		}
		assertPublicationFree()
		if attempt == 4 {
			t.Fatal("Core admission exhausted before WAL cancellation invariant was exercised")
		}
	}
	if !proto.Equal(request, originalRequest) {
		t.Fatal("WAL admission changed the original request")
	}
	if walCalls != 1 || !cancelledInWAL || ctx.Err() != context.Canceled {
		t.Fatal("cancellation was not inside exactly one WAL write", walCalls, cancelledInWAL, ctx.Err())
	}
	if err != nil || len(response.GetResults()) != 3 || f.log.Len() != 1 || runtime.ReceiptStats().Entries != 3 {
		t.Fatal("successful WAL was rolled back after cancellation", response, err)
	}
	if f.service.LocalSeq(f.service.clock.NodeID()) != 1 || len(f.service.origins.States()) != 1 {
		t.Fatal("successful WAL did not publish exactly one origin decision", f.service.origins.States())
	}
	if weight, live := f.cache.GetWeight("a", "b"); !live || weight != 2 {
		t.Fatal("committed graph incomplete", weight, live)
	}
	if stages["publication_complete"].Object == 0 {
		t.Fatal("completed WAL misclassified after caller cancellation", stages)
	}
}

func TestGraphMutationExpiredCallerAbortObservation(t *testing.T) {
	capture := captureGraphMutationForTest(t)
	runtime, svc, _ := newActivatedReceiptService(t, 16)
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	response, err := svc.MutateGraph(ctx, graphMutationTestRequest(t, runtime, 0x75))
	if response != nil || connect.CodeOf(err) != connect.CodeDeadlineExceeded || runtime.graph.VertexCount() != 0 || runtime.log.Len() != 0 || runtime.ReceiptStats().Entries != 0 {
		t.Fatal("expired call changed state", response, err)
	}
	stages := graphMutationDiagnosticStages(t, capture)
	if !stages["admission"].HasDeadline || stages["admission"].DeadlineLeft >= 0 ||
		stages["receipt_begin"].Object == 0 || stages["graph_begin"].Object != 0 || stages["publication_enter"].Object != 0 {
		t.Fatal("expired call did not stop at Receipt admission before entering Graph", stages)
	}
}

func captureGraphMutationForTest(t *testing.T) *decisiontrace.Capture {
	t.Helper()
	capture := decisiontrace.Start(64)
	if capture == nil {
		t.Fatal("diagnostic capture already owned")
	}
	t.Cleanup(capture.Stop)
	return capture
}

func graphMutationDiagnosticStages(t *testing.T, capture *decisiontrace.Capture) map[string]decisiontrace.Event {
	t.Helper()
	events, dropped := capture.Drain()
	if dropped != 0 {
		t.Fatal("unexpected diagnostic loss", dropped)
	}
	stages := make(map[string]decisiontrace.Event)
	var prior int64
	for _, event := range events {
		if event.Kind != "graph_mutation" || event.Object == 0 || event.Elapsed < prior {
			t.Fatal("invalid bounded mutation diagnostic", event)
		}
		prior = event.Elapsed
		stages[event.Stage] = event
	}
	budget := stages["operation_budget"]
	if !budget.HasDeadline || budget.DeadlineLeft > int64(time.Second) {
		t.Fatal("operation budget changed", budget)
	}
	return stages
}

func TestGraphMutationReservesRowRunBytesBeforeSpill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		config := durableRuntimeTestConfig(t.TempDir())
		config.NamespaceFormat = keyspace.Version
		config.MixedRowRunScratchBytes = 1
		config.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
			graph.RetainDanglingEdgeHistory()
			graphcache.EnableStorageKeyPrefixIndex(graph)
			return nil
		}
		rt, service, _ := newActivatedReceiptServiceWithConfig(t, config)
		api := service.Public()
		seed := &pb.Vertex{Key: "a", Value: &pb.Vertex_String_{String_: "original"}}
		if _, err := api.PutVertex(ctx, &pb.PutVertexRequest{Vertex: seed}); err != nil {
			t.Fatal(err)
		}
		db := rt.GraphStore()
		old, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func(view *graphstore.ReadView) { _ = view.Close() }(old)
		before, err := rt.tarp.readCut(old.Snapshot, old.Generation)
		if err != nil {
			t.Fatal(err)
		}
		beforeSeq := service.LocalSeq(rt.NodeID())
		beforeLog := rt.log.Len()
		beforeReceipts := rt.ReceiptStats().Entries
		beforeRuns := db.StorageObservation()
		request := graphMutationTestRequest(t, rt, 0x91)
		undoStage := addMixedGraphScratchEdits(rt)
		response, err := api.MutateGraph(ctx, request)
		undoStage()
		if response != nil || connect.CodeOf(err) != connect.CodeResourceExhausted ||
			!errors.Is(err, graphstore.ErrRowRunScratchBudget) {
			t.Fatalf("staged mutation lease refusal = %v/%v", response, err)
		}
		if got := db.StorageObservation(); got.GraphRowRunOpenFiles != beforeRuns.GraphRowRunOpenFiles ||
			got.GraphRowRunPeakOpenFiles != beforeRuns.GraphRowRunPeakOpenFiles ||
			got.GraphRowRunPeakEncodedBytes != beforeRuns.GraphRowRunPeakEncodedBytes {
			t.Fatalf("denied staging opened a scratch file: before %+v, after %+v", beforeRuns, got)
		}
		if service.LocalSeq(rt.NodeID()) != beforeSeq || rt.log.Len() != beforeLog ||
			rt.ReceiptStats().Entries != beforeReceipts || rt.graph.VertexCount() != 1 || rt.graph.EdgeCount() != 0 ||
			service.publicationFaultCount != 0 || rt.graph.StorageError() != nil {
			t.Fatal("scratch refusal left an accepted Graph, Receipt, Origin or relay effect")
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			after, err := rt.tarp.readCut(view.Snapshot, view.Generation)
			if err != nil || after != before {
				t.Fatalf("scratch refusal changed selected relay/origin proof: %+v/%v", after, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if got, err := api.GetVertex(ctx, &pb.GetVertexRequest{Key: seed.Key}); err != nil || !proto.Equal(got.GetVertex(), seed) {
			t.Fatalf("scratch refusal changed the original vertex: %v/%v", got, err)
		}
		statuses, err := api.GetReceiptStatuses(ctx, &pb.GetReceiptStatusesRequest{OperationIds: request.GetReceiptContext().GetOperationIds()})
		if err != nil || len(statuses.GetStatuses()) != 3 {
			t.Fatalf("look up refused Receipt decisions: %v/%v", statuses, err)
		}
		for _, status := range statuses.GetStatuses() {
			if status.GetReceipt() != nil {
				t.Fatalf("refused scratch lease selected a receipt: %v", status)
			}
		}

		if err := errors.Join(old.Close(), rt.Close()); err != nil {
			t.Fatal(err)
		}
		const allowed = 16 << 20
		config.MixedRowRunScratchBytes = allowed
		rt, service = openTarpReceiptTestRuntime(t, config.Path, config, false)
		api, db = service.Public(), rt.GraphStore()
		old, err = db.Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func(view *graphstore.ReadView) { _ = view.Close() }(old)
		if retained, err := rt.tarp.readCut(old.Snapshot, old.Generation); err != nil || retained != before {
			t.Fatalf("reopen changed a definitely rejected decision: %+v/%v", retained, err)
		}
		undoStage = addMixedGraphScratchEdits(rt)
		response, err = api.MutateGraph(ctx, request)
		undoStage()
		if err != nil || len(response.GetResults()) != 3 ||
			response.Results[0].GetPutVertex() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE ||
			response.Results[1].GetPutVertex() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE ||
			response.Results[2].GetAddEdgeEffectiveWeight() != 2 {
			t.Fatalf("same request with scratch lease = %v/%v", response, err)
		}
		got := db.StorageObservation()
		if got.GraphRowRunOpenFiles != 0 || got.GraphRowRunEncodedBytes != 0 ||
			got.GraphRowRunPeakOpenFiles == 0 || got.GraphRowRunPeakEncodedBytes == 0 ||
			got.GraphRowRunPeakEncodedBytes > allowed {
			t.Fatalf("run bytes exceeded their reservation or leaked: peak %d, limit %d, live %d",
				got.GraphRowRunPeakEncodedBytes, allowed, got.GraphRowRunEncodedBytes)
		}
		t.Logf("logical scratch peak %d encoded bytes, limit %d", got.GraphRowRunPeakEncodedBytes, allowed)
		if requireCommittedOriginSequence(t, service, rt.NodeID()) != beforeSeq+1 ||
			rt.log.Len() != beforeLog+1 || rt.ReceiptStats().Entries != beforeReceipts+3 {
			t.Fatal("retry must publish exactly one relay and Origin decision and all receipts")
		}
		rows, err := diskRows()
		if err != nil {
			t.Fatal(err)
		}
		prior, found, err := rows.GetVertex(old.Snapshot, old.Generation, "data:a")
		if err != nil || !found || prior.Value.GetString_() != "original" {
			t.Fatalf("old pinned attachment changed: %+v/%t/%v", prior, found, err)
		}
		if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, "data:b"); err != nil || found {
			t.Fatalf("old pin acquired the retry's graph row: %t/%v", found, err)
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return view.Rows().VerifyGraphMetadata(ctx)
		}); err != nil {
			t.Fatal(err)
		}

		payloads := mustRetainedPayloads(t, rt.log)
		seedWire, err := subscribeMutationFrame(payloads[0].Op)
		if err != nil {
			t.Fatal(err)
		}
		original := payloads[beforeLog].Op.(*graphMutationEnvelope)
		wire, err := original.ReplicationMutation()
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(old.Close(), rt.Close()); err != nil {
			t.Fatal(err)
		}
		config.MixedRowRunScratchBytes = 1
		rt, service = openTarpReceiptTestRuntime(t, config.Path, config, false)
		if duplicate, err := service.Public().MutateGraph(ctx, request); err != nil ||
			!proto.Equal(response, duplicate) || service.LocalSeq(rt.NodeID()) != beforeSeq+1 || rt.log.Len() != beforeLog+1 {
			t.Fatalf("reopen returned a new decision for the accepted original: %v/%v", duplicate, err)
		}
		next := graphMutationTestRequest(t, rt, 0xa1)
		next.Items[2].GetAddEdge().ContribId[0] = 2
		undoStage = addMixedGraphScratchEdits(rt)
		nextResponse, err := service.Public().MutateGraph(ctx, next)
		undoStage()
		if nextResponse != nil || connect.CodeOf(err) != connect.CodeResourceExhausted ||
			!errors.Is(err, graphstore.ErrRowRunScratchBudget) || service.LocalSeq(rt.NodeID()) != beforeSeq+1 ||
			rt.GraphStore().StorageObservation().GraphRowRunPeakOpenFiles != 0 {
			t.Fatalf("reopen failed to enforce the configured budget for a new original: %v/%v", nextResponse, err)
		}

		config.NodeID[0]++
		receiver, peer := openTarpReceiptTestRuntime(t, t.TempDir(), config, true)
		if err := peer.ApplyMutation(ctx, seedWire.GetMutation()); err != nil {
			t.Fatal(err)
		}
		stage := receiver.tarp.stage
		rejected := errors.New("reject original once before publishing")
		receiver.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
			return &tarp.OpError{Operation: "test mixed write", Outcome: tarp.NotApplied, Err: rejected}
		}
		err = peer.ApplyMutation(ctx, wire)
		receiver.tarp.stage = stage
		if seq := requireCommittedOriginSequence(t, peer, rt.NodeID()); !errors.Is(err, rejected) || seq != beforeSeq {
			t.Fatalf("definitely rejected peer original changed Origin: seq=%d, err=%v", seq, err)
		}
		undoStage = addMixedGraphScratchEdits(receiver)
		err = peer.ApplyMutation(ctx, wire)
		undoStage()
		if seq := requireCommittedOriginSequence(t, peer, rt.NodeID()); err != nil || seq != beforeSeq+1 {
			t.Fatalf("local scratch limit interfered with accepted peer original: seq=%d, err=%v", seq, err)
		}
		if got := receiver.GraphStore().StorageObservation(); got.GraphRowRunPeakEncodedBytes == 0 || got.GraphRowRunEncodedBytes != 0 {
			t.Fatalf("accepted peer original did not exercise and release its sort runs: %+v", got)
		}
		repaired := mustRetainedPayloads(t, receiver.log)[beforeLog].Op.(*graphMutationEnvelope)
		if !sameGraphMutationIntent(original, repaired) {
			t.Fatal("peer repair replaced the accepted original")
		}
	})
}

// Missing service rows force real ordinary-count fallback and a run flush.
// The coalesced storage effect and original accepted graph envelope are unchanged.
func addMixedGraphScratchEdits(rt *ServingRuntime) func() {
	stage := rt.tarp.stage
	rt.tarp.stage = func(ctx context.Context, generation uint64, snap *tarp.Snapshot, out graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if err := stage(ctx, generation, snap, out, keys, writer); err != nil {
			return err
		}
		// Sequence zero with a suffix cannot be a retained relay entry.
		missing := append(tarpEntryKey(generation, 0), 0)
		for range tarp.MaxWriteBatchEntries {
			out.Delete(missing)
		}
		missing = append(missing, make([]byte, 2048)...)
		for i := range uint32(2200) {
			binary.BigEndian.PutUint32(missing[len(missing)-4:], i)
			out.Delete(missing)
		}
		return nil
	}
	return func() { rt.tarp.stage = stage }
}
