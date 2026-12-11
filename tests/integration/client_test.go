package integration_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	client "github.com/anaregdesign/lantern/sdks/go"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/service"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestLantern_DefaultH2CTransport verifies the SDK's own default transport
// over the real Connect/h2c handler, including a missing-key edge case.
func TestLantern_DefaultH2CTransport(t *testing.T) {
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Minute)
	srv := newConnectTestServer(t, service.NewLanternService(cache), nil)
	l, err := client.NewLantern(srv.url)
	if err != nil {
		t.Fatalf("NewLantern: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := l.PutVertex(ctx, "default-h2c", "value", time.Minute); err != nil {
		t.Fatalf("PutVertex: %v", err)
	}
	if _, err := l.GetVertex(ctx, "default-h2c"); err != nil {
		t.Fatalf("GetVertex: %v", err)
	}
	if _, err := l.GetVertex(ctx, "absent"); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("GetVertex(absent) = %v, want ErrNotFound", err)
	}
}

func TestLantern_PutGetDeleteVertex(t *testing.T) {
	l, cleanup := newInProcessClient(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := l.PutVertex(ctx, "k", "v", time.Minute); err != nil {
		t.Fatalf("PutVertex: %v", err)
	}

	v, err := l.GetVertex(ctx, "k")
	if err != nil {
		t.Fatalf("GetVertex: %v", err)
	}
	got, err := client.StringValue(v)
	if err != nil {
		t.Fatalf("StringValue: %v", err)
	}
	if got != "v" {
		t.Errorf("StringValue = %q, want \"v\"", got)
	}

	if _, err := l.DeleteVertex(ctx, "k"); err != nil {
		t.Fatalf("DeleteVertex: %v", err)
	}
	if _, err := l.GetVertex(ctx, "k"); err == nil {
		t.Error("expected error after DeleteVertex, got nil")
	}
}

type cancelWireMutationBatch struct {
	provider.ExecutorObservations
	armed <-chan context.CancelFunc
}

func (m cancelWireMutationBatch) OnBatch(op string, size int) {
	switch op {
	case "AddEdges", "PutVertices", "DeleteVertices":
		select {
		case cancel := <-m.armed:
			cancel()
		default:
		}
	}
	m.ExecutorObservations.OnBatch(op, size)
}

func TestGraphOnlyMutationCancellationOverRealConnect(t *testing.T) {
	t.Setenv("LANTERN_AUTH_MODE", "off")
	t.Setenv("LANTERN_RECEIPT_MODE", "graph-only")
	t.Setenv("LANTERN_DATA_DIR", filepath.Join(t.TempDir(), "graph"))
	cfg, err := provider.NewConfig(os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Search.Enabled = false
	rt, closeRT, err := provider.NewServingRuntime(cfg.Receipts, cfg.Cache, cfg.Search, cfg.MutationLog, cfg.Replication, cfg.Backup, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeRT)
	if !rt.GraphCache().UsesSettledUnprojectedEdgeHeaders() {
		t.Fatal("fixture must use the certified durable Edge writer")
	}

	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	armed := make(chan context.CancelFunc, 1)
	executor := rt.Executor().WithTombstoneTTL(time.Hour).WithHotPathMetrics(cancelWireMutationBatch{
		ExecutorObservations: provider.ExecutorObservations{DomainMetrics: provider.NewDomainMetrics(prometheus.NewRegistry(), cfg.Observability)},
		armed:                armed,
	})
	peer := rt.Replication()
	if _, err := provider.NewRuntimeCertified(rt, executor, peer, cfg.Net); err != nil {
		t.Fatal(err)
	}
	capture := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if req.Header().Get("X-Test-Cancel-Mutation") != "1" {
				return next(ctx, req)
			}
			requestCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			armed <- cancel
			return next(requestCtx, req)
		}
	})
	server := newConnectTestServer(t, executor, nil, capture)
	rpc := graphv1connect.NewLanternServiceClient(h2cClient(), server.url)
	add := &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 7}}
	before := executor.LocalSeq(rt.NodeID())
	request := connect.NewRequest(add)
	request.Header().Set("X-Test-Cancel-Mutation", "1")
	if _, err := rpc.AddEdge(ctx, request); connect.CodeOf(err) != connect.CodeCanceled || executor.LocalSeq(rt.NodeID()) != before {
		t.Fatalf("canceled Add = %v; local seq %d -> %d", err, before, executor.LocalSeq(rt.NodeID()))
	}
	key := connect.NewRequest(&pb.GetEdgeRequest{Tail: "tail", Head: "head"})
	if _, err := rpc.GetEdge(ctx, key); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("canceled Add left an Edge: %v", err)
	}
	got, err := rpc.AddEdge(ctx, connect.NewRequest(add))
	if err != nil || got.Msg.GetEffectiveWeight() != 7 || executor.LocalSeq(rt.NodeID()) != before+1 {
		t.Fatalf("Add retry = %v/%v, want one committed Source", got, err)
	}
	t.Run("empty Add", func(t *testing.T) {
		before := executor.LocalSeq(rt.NodeID())
		request := connect.NewRequest(&pb.AddEdgesRequest{})
		request.Header().Set("X-Test-Cancel-Mutation", "1")
		if _, err := rpc.AddEdges(ctx, request); connect.CodeOf(err) != connect.CodeCanceled || executor.LocalSeq(rt.NodeID()) != before {
			t.Fatalf("canceled empty Add = %v; local seq %d -> %d", err, before, executor.LocalSeq(rt.NodeID()))
		}
		got, err := rpc.AddEdges(ctx, connect.NewRequest(&pb.AddEdgesRequest{}))
		if err != nil || got.Msg.GetWritten() != 0 || len(got.Msg.GetEffectiveWeights()) != 0 ||
			executor.LocalSeq(rt.NodeID()) != before+1 {
			t.Fatalf("empty Add retry = %v/%v, want one committed relay entry and no writes", got, err)
		}
	})
	t.Run("conditional Put", func(t *testing.T) {
		put := &pb.PutVerticesRequest{IfAbsent: true, Vertices: []*pb.Vertex{{Key: "new"}}}
		before := executor.LocalSeq(rt.NodeID())
		request := connect.NewRequest(put)
		request.Header().Set("X-Test-Cancel-Mutation", "1")
		if _, err := rpc.PutVertices(ctx, request); connect.CodeOf(err) != connect.CodeCanceled || executor.LocalSeq(rt.NodeID()) != before {
			t.Fatalf("canceled Put = %v; local seq %d -> %d", err, before, executor.LocalSeq(rt.NodeID()))
		}
		if _, err := rpc.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: "new"})); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("canceled Put left a Vertex: %v", err)
		}
		got, err := rpc.PutVertices(ctx, connect.NewRequest(put))
		if err != nil || !slices.Equal(got.Msg.GetOutcomes(), []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE}) ||
			executor.LocalSeq(rt.NodeID()) != before+1 {
			t.Fatalf("Put retry = %v/%v, want one committed Vertex", got, err)
		}
	})
	t.Run("causal Delete", func(t *testing.T) {
		del := &pb.DeleteVerticesRequest{Keys: []string{"tail", "tail"}}
		before := executor.LocalSeq(rt.NodeID())
		request := connect.NewRequest(del)
		request.Header().Set("X-Test-Cancel-Mutation", "1")
		if _, err := rpc.DeleteVertices(ctx, request); connect.CodeOf(err) != connect.CodeCanceled || executor.LocalSeq(rt.NodeID()) != before {
			t.Fatalf("canceled Delete = %v; local seq %d -> %d", err, before, executor.LocalSeq(rt.NodeID()))
		}
		if _, err := rpc.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: "tail"})); err != nil {
			t.Fatalf("canceled Delete changed a Vertex: %v", err)
		}
		got, err := rpc.DeleteVertices(ctx, connect.NewRequest(del))
		if err != nil || got.Msg.GetDeleted() != 1 || !slices.Equal(got.Msg.GetExisted(), []bool{true, false}) ||
			executor.LocalSeq(rt.NodeID()) != before+1 {
			t.Fatalf("Delete retry = %v/%v, want one committed Delete", got, err)
		}
	})
}

func graphOnlyWireConfig(t *testing.T) *provider.Config {
	t.Helper()
	t.Setenv("LANTERN_AUTH_MODE", "off")
	t.Setenv("LANTERN_RECEIPT_MODE", "graph-only")
	t.Setenv("LANTERN_DATA_DIR", filepath.Join(t.TempDir(), "graph"))
	cfg, err := provider.NewConfig(os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Search.Enabled = false
	return cfg
}

func openGraphOnlyWireServer(t *testing.T, cfg *provider.Config) (string, func()) {
	t.Helper()
	rt, closeRT, err := provider.NewServingRuntime(cfg.Receipts, cfg.Cache, cfg.Search, cfg.MutationLog, cfg.Replication, cfg.Backup, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeRT)
	if !rt.GraphCache().OmitsPermanentIsolatedVertices() {
		t.Fatal("GraphOnly provider selected the resident Vertex projection")
	}
	executor, replication := rt.Executor().WithTombstoneTTL(time.Hour), rt.Replication()
	if _, err := provider.NewRuntimeCertified(rt, executor, replication, cfg.Net); err != nil {
		t.Fatal(err)
	}
	server := newConnectTestServer(t, executor, nil)
	return server.url, func() {
		server.srv.Close()
		closeRT()
	}
}

func TestGraphOnlyVertexWireValues(t *testing.T) {
	cfg := graphOnlyWireConfig(t)
	url, closeServer := openGraphOnlyWireServer(t, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	transport := h2cClient()
	t.Cleanup(transport.CloseIdleConnections)
	marshal := proto.MarshalOptions{Deterministic: true}
	checkValues := func(t *testing.T, client graphv1connect.LanternServiceClient, expected []*pb.Vertex) {
		t.Helper()
		for _, want := range expected {
			result, err := client.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: want.GetKey()}))
			if err != nil {
				t.Fatalf("GetVertex(%q): %v", want.GetKey(), err)
			}
			gotWire, err := marshal.Marshal(result.Msg.GetVertex())
			if err != nil {
				t.Fatal(err)
			}
			wantWire, err := marshal.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(gotWire, wantWire) {
				t.Fatalf("GetVertex(%q) protobuf = %x, want %x", want.GetKey(), gotWire, wantWire)
			}
		}
	}

	var reopenExpected []*pb.Vertex
	for _, protocol := range []struct {
		name    string
		options []connect.ClientOption
	}{
		{name: "connect"},
		{name: "grpc", options: []connect.ClientOption{connect.WithGRPC()}},
		{name: "grpc-web", options: []connect.ClientOption{connect.WithGRPCWeb()}},
	} {
		t.Run(protocol.name, func(t *testing.T) {
			client := graphv1connect.NewLanternServiceClient(transport, url, protocol.options...)
			vertices := []*pb.Vertex{
				{Key: "float32", Value: &pb.Vertex_Float32{Float32: math.Float32frombits(0x80000000)}},
				{Key: "float64", Value: &pb.Vertex_Float64{Float64: math.Float64frombits(0x7ff8000000000042)}},
				{Key: "int32", Value: &pb.Vertex_Int32{Int32: math.MinInt32}},
				{Key: "int64", Value: &pb.Vertex_Int64{Int64: math.MinInt64}},
				{Key: "uint32", Value: &pb.Vertex_Uint32{Uint32: math.MaxUint32}},
				{Key: "uint64", Value: &pb.Vertex_Uint64{Uint64: math.MaxUint64}},
				{Key: "bool", Value: &pb.Vertex_Bool{Bool: false}},
				{Key: "string", Value: &pb.Vertex_String_{String_: ""}},
				{Key: "bytes", Value: &pb.Vertex_Bytes{Bytes: []byte{0xa0, 0x06, 0x01, 0x00, 0xff, 0x80}}},
				{Key: "timestamp", Value: &pb.Vertex_Timestamp{Timestamp: &timestamppb.Timestamp{Seconds: -2, Nanos: 3}}},
				{Key: "duration", Value: &pb.Vertex_Duration{Duration: &durationpb.Duration{Seconds: -2, Nanos: -3}}},
				{Key: "explicit-nil", Value: &pb.Vertex_Nil{Nil: true}},
				{Key: "unset"},
				{Key: "empty-bytes", Value: &pb.Vertex_Bytes{}},
			}
			for _, vertex := range vertices {
				vertex.Key = protocol.name + "/" + vertex.Key
			}
			response, err := client.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: vertices}))
			if err != nil {
				t.Fatal(err)
			}
			outcomes := response.Msg.GetOutcomes()
			if len(outcomes) != len(vertices) {
				t.Fatalf("PutVertices returned %d outcomes for %d items", len(outcomes), len(vertices))
			}
			for i, outcome := range outcomes {
				if outcome != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
					t.Fatalf("PutVertices item %d: %s", i, outcome)
				}
			}
			checkValues(t, client, vertices)
			unknown := &pb.Vertex{Key: "unknown-field"}
			unknown.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
			for _, invalid := range []*pb.Vertex{
				{Key: "false-nil", Value: &pb.Vertex_Nil{Nil: false}},
				{Key: "invalid-timestamp", Value: &pb.Vertex_Timestamp{Timestamp: &timestamppb.Timestamp{Nanos: -1}}},
				{Key: "invalid-duration", Value: &pb.Vertex_Duration{Duration: &durationpb.Duration{Seconds: 2, Nanos: -1}}},
				unknown,
			} {
				t.Run(invalid.GetKey(), func(t *testing.T) {
					invalid.Key = protocol.name + "/" + invalid.Key
					if _, err := client.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: invalid})); connect.CodeOf(err) != connect.CodeInvalidArgument {
						t.Errorf("PutVertex(%q) = %v, want InvalidArgument", invalid.GetKey(), err)
					}
					first := &pb.Vertex{Key: vertices[0].GetKey(), Value: &pb.Vertex_String_{String_: "must not replace"}}
					last := &pb.Vertex{Key: invalid.GetKey() + "-new"}
					request := &pb.PutVerticesRequest{Vertices: []*pb.Vertex{first, invalid, last}}
					if _, err := client.PutVertices(ctx, connect.NewRequest(request)); connect.CodeOf(err) != connect.CodeInvalidArgument {
						t.Errorf("PutVertices(%q) = %v, want InvalidArgument", invalid.GetKey(), err)
					}
					checkValues(t, client, vertices[:1])
					for _, key := range []string{invalid.GetKey(), last.GetKey()} {
						if _, err := client.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: key})); connect.CodeOf(err) != connect.CodeNotFound {
							t.Errorf("GetVertex(%q) = %v, want NotFound", key, err)
						}
					}
				})
			}
			reopenExpected = append(reopenExpected, vertices...)
		})
	}
	closeServer()
	coldURL, _ := openGraphOnlyWireServer(t, cfg)
	checkValues(t, graphv1connect.NewLanternServiceClient(transport, coldURL), reopenExpected)
}

func TestGraphOnlySparseVertexLifecycleOverRealConnect(t *testing.T) {
	cfg := graphOnlyWireConfig(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	open := func() (graphv1connect.LanternServiceClient, func()) {
		url, closeServer := openGraphOnlyWireServer(t, cfg)
		return graphv1connect.NewLanternServiceClient(h2cClient(), url), closeServer
	}
	deadline := timestamppb.New(time.Now().UTC().Add(time.Hour))
	vertex := func(key, value string) *pb.Vertex {
		v := &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
		if key == "sparse:a" || key == "sparse:b" {
			v.Expiration = deadline
		}
		return v
	}
	checkIsolated := func(rpc graphv1connect.LanternServiceClient) {
		t.Helper()
		point, err := rpc.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: "sparse:b"}))
		if err != nil || point.Msg.GetVertex().GetString_() != "original b" || !point.Msg.GetVertex().GetExpiration().AsTime().Equal(deadline.AsTime()) {
			t.Fatalf("isolated GetVertex = %v/%v", point, err)
		}
		batch, err := rpc.GetVertices(ctx, connect.NewRequest(&pb.GetVerticesRequest{Keys: []string{"sparse:b", "missing", "sparse:a", "sparse:b"}}))
		if err != nil || !slices.Equal(batch.Msg.GetMissing(), []string{"missing"}) || len(batch.Msg.GetVertices()) != 3 {
			t.Fatalf("isolated GetVertices = %v/%v", batch, err)
		}
		payloads := make(map[string][]string)
		for _, v := range batch.Msg.GetVertices() {
			payloads[v.GetKey()] = append(payloads[v.GetKey()], v.GetString_())
		}
		if !slices.Equal(payloads["sparse:a"], []string{"original a"}) || !slices.Equal(payloads["sparse:b"], []string{"original b", "original b"}) {
			t.Fatalf("batch detached payloads = %v", payloads)
		}
		scan := &pb.ScanVerticesRequest{Prefix: "sparse:", Limit: 2}
		page, err := rpc.ScanVertices(ctx, connect.NewRequest(scan))
		if err != nil || len(page.Msg.GetVertices()) != 2 || page.Msg.GetVertices()[0].GetKey() != "sparse:a" ||
			page.Msg.GetVertices()[1].GetKey() != "sparse:b" || len(page.Msg.GetNextCursor()) == 0 {
			t.Fatalf("ascending prefix page = %v/%v", page, err)
		}
		scan.Cursor = page.Msg.GetNextCursor()
		last, err := rpc.ScanVertices(ctx, connect.NewRequest(scan))
		if err != nil || len(last.Msg.GetVertices()) != 1 || last.Msg.GetVertices()[0].GetKey() != "sparse:c" || len(last.Msg.GetNextCursor()) != 0 {
			t.Fatalf("ascending prefix continuation = %v/%v", last, err)
		}
		desc, err := rpc.ScanVertexKeys(ctx, connect.NewRequest(&pb.ScanVertexKeysRequest{Prefix: "sparse:", Order: pb.ScanOrder_SCAN_ORDER_DESC}))
		if err != nil || !slices.Equal(desc.Msg.GetKeys(), []string{"sparse:c", "sparse:b", "sparse:a"}) {
			t.Fatalf("descending isolated keys = %v/%v", desc, err)
		}
		count, err := rpc.CountVerticesByPrefix(ctx, connect.NewRequest(&pb.CountVerticesByPrefixRequest{Prefix: "sparse:"}))
		if err != nil || count.Msg.GetCount() != 3 {
			t.Fatalf("isolated prefix count = %v/%v", count, err)
		}
		walk, err := rpc.Illuminate(ctx, connect.NewRequest(&pb.IlluminateRequest{
			Seed: "sparse:b", Params: &pb.IlluminateRequest_Bfs{Bfs: &pb.BfsParams{Step: 1, FanOut: 1}},
		}))
		if err != nil || len(walk.Msg.GetGraph().GetEdges()) != 0 || len(walk.Msg.GetGraph().GetVertices()) != 1 ||
			walk.Msg.GetGraph().GetVertices()[0].GetString_() != "original b" {
			t.Fatalf("Illuminate isolated seed = %v/%v", walk, err)
		}
	}
	first, closeFirst := open()
	put, err := first.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		vertex("sparse:c", "original c"), vertex("sparse:a", "original a"), vertex("sparse:b", "original b"), vertex("head", "edge endpoint"),
	}}))
	live := pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE
	if err != nil || !slices.Equal(put.Msg.GetOutcomes(), []pb.PutOutcome{live, live, live, live}) {
		t.Fatalf("seed live Vertices = %v/%v", put, err)
	}
	checkIsolated(first)
	closeFirst()

	second, closeSecond := open()
	checkIsolated(second)
	conditional, err := second.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{
		IfAbsent: true, Vertices: []*pb.Vertex{vertex("sparse:b", "must not overwrite"), vertex("sparse:new", "conditional insert")},
	}))
	if err != nil || !slices.Equal(conditional.Msg.GetOutcomes(), []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET, live}) {
		t.Fatalf("conditional Put on omitted resident slot = %v/%v", conditional, err)
	}
	edge := &pb.Edge{Tail: "sparse:b", Head: "head", Weight: 1.25}
	if _, err := second.AddEdge(ctx, connect.NewRequest(&pb.AddEdgeRequest{Edge: edge})); err != nil {
		t.Fatal(err)
	}
	got, err := second.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: edge.Tail, Head: edge.Head}))
	if err != nil || got.Msg.GetEdge().GetWeight() != edge.Weight || got.Msg.GetEdge().GetExpiration() != nil {
		t.Fatalf("first retained Edge on isolated endpoints = %v/%v", got, err)
	}
	contributionID := graphcache.ContribID{7}
	adjacent := &pb.Edge{Tail: edge.Tail, Head: "side", Weight: 3}
	if _, err := second.AddEdge(ctx, connect.NewRequest(&pb.AddEdgeRequest{Edge: adjacent, ContribId: contributionID[:]})); err != nil {
		t.Fatal(err)
	}
	key := wireContributionKey(adjacent.Tail, adjacent.Head, contributionID[:])
	deleted, err := second.DeleteEdgeContributions(ctx, connect.NewRequest(&pb.DeleteEdgeContributionsRequest{
		Contributions: []*pb.EdgeContributionKey{key, key, wireContributionKey(adjacent.Tail, "absent", contributionID[:])},
	}))
	if err != nil || deleted.Msg.GetDeleted() != 1 || !slices.Equal(deleted.Msg.GetExisted(), []bool{true, false, false}) {
		t.Fatalf("terminal C2 beside a live Edge = %v/%v", deleted, err)
	}
	closeSecond()

	third, closeThird := open()
	if got, err := third.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: adjacent.Tail, Head: adjacent.Head})); got != nil || connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("C2 victim reopened = %v/%v", got, err)
	}
	got, err = third.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: edge.Tail, Head: edge.Head}))
	if err != nil || got.Msg.GetEdge().GetWeight() != edge.Weight {
		t.Fatalf("Edge with a reopened permanent endpoint = %v/%v", got, err)
	}
	pinned, err := third.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: vertex(edge.Head, "original rejected"), IfAbsent: true}))
	if err != nil || pinned.Msg.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET {
		t.Fatalf("conditional Put on reopened connected Vertex = %v/%v", pinned, err)
	}
	replaced, err := third.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: vertex(edge.Head, "updated endpoint")}))
	if err != nil || replaced.Msg.GetOutcome() != live {
		t.Fatalf("replacement of reopened connected Vertex = %v/%v", replaced, err)
	}
	point, err := third.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: edge.Head}))
	if err != nil || point.Msg.GetVertex().GetString_() != "updated endpoint" {
		t.Fatalf("connected Put read-back = %v/%v", point, err)
	}
	removed, err := third.DeleteEdge(ctx, connect.NewRequest(&pb.DeleteEdgeRequest{Tail: edge.Tail, Head: edge.Head}))
	if err != nil || !removed.Msg.GetExisted() {
		t.Fatalf("last retained Edge removal = %v/%v", removed, err)
	}
	victim, err := third.DeleteVertices(ctx, connect.NewRequest(&pb.DeleteVerticesRequest{Keys: []string{"sparse:b", "sparse:b", "missing"}}))
	if err != nil || victim.Msg.GetDeleted() != 1 || !slices.Equal(victim.Msg.GetExisted(), []bool{true, false, false}) {
		t.Fatalf("delete formerly incident Vertex = %v/%v", victim, err)
	}
	prefixEdge := &pb.Edge{Tail: "sparse:a", Head: "head", Weight: 2}
	if _, err := third.AddEdge(ctx, connect.NewRequest(&pb.AddEdgeRequest{Edge: prefixEdge})); err != nil {
		t.Fatal(err)
	}
	prefixEdgeKey := &pb.GetEdgeRequest{Tail: prefixEdge.Tail, Head: prefixEdge.Head}
	if got, err := third.GetEdge(ctx, connect.NewRequest(prefixEdgeKey)); err != nil || got.Msg.GetEdge().GetWeight() != prefixEdge.Weight {
		t.Fatalf("connected prefix victim Edge before Delete = %v/%v", got, err)
	}
	prefix, err := third.DeleteVerticesByPrefix(ctx, connect.NewRequest(&pb.DeleteVerticesByPrefixRequest{Prefix: "sparse:", Limit: 1}))
	if err != nil || prefix.Msg.GetDeleted() != 1 {
		t.Fatalf("ordered prefix Delete = %v/%v", prefix, err)
	}
	if got, err := third.GetEdge(ctx, connect.NewRequest(prefixEdgeKey)); got != nil || connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("prefix Delete disclosed an Edge with an absent endpoint: %v/%v", got, err)
	}
	closeThird()

	fourth, _ := open()
	for _, key := range []string{"sparse:a", "sparse:b"} {
		if _, err := fourth.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: key})); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("selected removal %q after reopen = %v", key, err)
		}
	}
	keys, err := fourth.ScanVertexKeys(ctx, connect.NewRequest(&pb.ScanVertexKeysRequest{Prefix: "sparse:"}))
	if err != nil || !slices.Equal(keys.Msg.GetKeys(), []string{"sparse:c", "sparse:new"}) {
		t.Fatalf("reopened ordered survivors = %v/%v", keys, err)
	}
}

func TestGraphOnlyVertexPrefixDeleteFrameAdmissionOverRealConnect(t *testing.T) {
	t.Setenv("LANTERN_AUTH_MODE", "off")
	t.Setenv("LANTERN_RECEIPT_MODE", "graph-only")
	t.Setenv("LANTERN_DATA_DIR", filepath.Join(t.TempDir(), "graph"))
	t.Setenv("LANTERN_MAX_SEND_MSG_BYTES", "512")
	cfg, err := provider.NewConfig(os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Search.Enabled = false
	rt, closeRT, err := provider.NewServingRuntime(cfg.Receipts, cfg.Cache, cfg.Search, cfg.MutationLog, cfg.Replication, cfg.Backup, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeRT)
	if !rt.GraphCache().UsesSettledUnprojectedEdgeHeaders() {
		t.Fatal("provider did not select native GraphOnly staging")
	}
	executor := rt.Executor().WithTombstoneTTL(time.Hour)
	if _, err := provider.NewRuntimeCertified(rt, executor, rt.Replication(), cfg.Net); err != nil {
		t.Fatal(err)
	}
	server := newConnectTestServerWithOptions(t, executor, nil, connect.WithSendMaxBytes(cfg.Net.MaxSendMsgBytes))
	rpc := graphv1connect.NewLanternServiceClient(h2cClient(), server.url)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	keys := []string{
		"bounded:a" + strings.Repeat("a", 160),
		"bounded:b" + strings.Repeat("b", 160),
		"bounded:c" + strings.Repeat("c", 160),
		"bounded:d" + strings.Repeat("d", 160),
	}
	for _, key := range keys {
		put, err := rpc.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}))
		if err != nil || put.Msg.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("PutVertex %q = %v/%v", key, put, err)
		}
	}
	before := executor.LocalSeq(rt.NodeID())
	request := &pb.DeleteVerticesByPrefixRequest{Prefix: "bounded:", Limit: uint32(len(keys))}
	if reply, err := rpc.DeleteVerticesByPrefix(ctx, connect.NewRequest(request)); reply != nil || connect.CodeOf(err) != connect.CodeResourceExhausted ||
		executor.LocalSeq(rt.NodeID()) != before {
		t.Fatalf("oversized prefix changed the committed origin: %v/%v", reply, err)
	}
	for _, key := range keys {
		if _, err := rpc.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: key})); err != nil {
			t.Fatalf("oversized prefix changed %q: %v", key, err)
		}
	}
	request.Limit = 2
	if reply, err := rpc.DeleteVerticesByPrefix(ctx, connect.NewRequest(request)); err != nil ||
		reply.Msg.GetDeleted() != 2 || executor.LocalSeq(rt.NodeID()) != before+1 {
		t.Fatalf("bounded retry did not commit one exact Delete: %v/%v", reply, err)
	}
	remaining, err := rpc.ScanVertexKeys(ctx, connect.NewRequest(&pb.ScanVertexKeysRequest{Prefix: request.GetPrefix()}))
	if err != nil || !slices.Equal(remaining.Msg.GetKeys(), keys[2:]) {
		t.Fatalf("ordered survivors = %v/%v", remaining, err)
	}
}

// TestRawConnect_PermanentExpiration exercises the absent-Timestamp wire
// contract over real Connect/h2c and exact index-aligned Put outcomes.
func TestRawConnect_PermanentExpiration(t *testing.T) {
	c, _ := newRawConnectClient(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	past := timestamppb.New(time.Now().Add(-time.Minute))
	put, err := c.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{
			{Key: "permanent", Value: &pb.Vertex_String_{String_: "live"}},
			{Key: "edge-head", Value: &pb.Vertex_Nil{Nil: true}},
			{Key: "born-expired", Value: &pb.Vertex_String_{String_: "dead"}, Expiration: past},
		},
	}))
	if err != nil {
		t.Fatalf("PutVertices: %v", err)
	}
	wantOutcomes := []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE, pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE, pb.PutOutcome_PUT_OUTCOME_EXPIRED}
	if got := put.Msg.GetOutcomes(); !slices.Equal(got, wantOutcomes) {
		t.Fatalf("PutVertices.Outcomes = %v, want %v", got, wantOutcomes)
	}

	gotVertices, err := c.GetVertices(ctx, connect.NewRequest(&pb.GetVerticesRequest{
		Keys: []string{"permanent", "born-expired"},
	}))
	if err != nil {
		t.Fatalf("GetVertices: %v", err)
	}
	if len(gotVertices.Msg.GetVertices()) != 1 || gotVertices.Msg.GetVertices()[0].GetKey() != "permanent" {
		t.Fatalf("GetVertices.Vertices = %v, want permanent only", gotVertices.Msg.GetVertices())
	}
	if gotVertices.Msg.GetVertices()[0].GetExpiration() != nil {
		t.Fatal("permanent vertex unexpectedly gained an expiration")
	}
	if got := gotVertices.Msg.GetMissing(); len(got) != 1 || got[0] != "born-expired" {
		t.Fatalf("GetVertices.Missing = %v, want [born-expired]", got)
	}

	putEdge, err := c.PutEdge(ctx, connect.NewRequest(&pb.PutEdgeRequest{Edge: &pb.Edge{
		Tail: "permanent", Head: "edge-head", Weight: 1,
	}}))
	if err != nil {
		t.Fatalf("PutEdge: %v", err)
	}
	if got := putEdge.Msg.GetOutcome(); got != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("PutEdge.Outcome = %v, want APPLIED_AND_LIVE", got)
	}
	gotEdge, err := c.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{
		Tail: "permanent", Head: "edge-head",
	}))
	if err != nil {
		t.Fatalf("GetEdge: %v", err)
	}
	if gotEdge.Msg.GetEdge().GetExpiration() != nil {
		t.Fatal("permanent edge unexpectedly gained an expiration")
	}

	// Absolute timestamps come from the caller's clock. A device behind the
	// server can submit an already-expired deadline; the server, not that
	// device, decides EXPIRED. The mixed response stays index aligned and the
	// expired overwrite removes the prior live edge.
	future := timestamppb.New(time.Now().Add(time.Minute))
	mixedEdges, err := c.PutEdges(ctx, connect.NewRequest(&pb.PutEdgesRequest{
		Edges: []*pb.Edge{
			{Tail: "permanent", Head: "edge-head", Weight: 2, Expiration: past},
			{Tail: "clock-ahead", Head: "live-edge", Weight: 3, Expiration: future},
		},
	}))
	if err != nil {
		t.Fatalf("PutEdges(mixed clock): %v", err)
	}
	wantEdgeOutcomes := []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_EXPIRED, pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE}
	if got := mixedEdges.Msg.GetOutcomes(); !slices.Equal(got, wantEdgeOutcomes) {
		t.Fatalf("PutEdges.Outcomes = %v, want %v", got, wantEdgeOutcomes)
	}
	gotEdges, err := c.GetEdges(ctx, connect.NewRequest(&pb.GetEdgesRequest{Edges: []*pb.EdgeKey{
		{Tail: "permanent", Head: "edge-head"},
		{Tail: "clock-ahead", Head: "live-edge"},
	}}))
	if err != nil {
		t.Fatalf("GetEdges: %v", err)
	}
	if len(gotEdges.Msg.GetEdges()) != 1 || gotEdges.Msg.GetEdges()[0].GetTail() != "clock-ahead" {
		t.Fatalf("GetEdges.Edges = %v, want clock-ahead edge only", gotEdges.Msg.GetEdges())
	}
	if got := gotEdges.Msg.GetMissing(); len(got) != 1 || got[0].GetTail() != "permanent" || got[0].GetHead() != "edge-head" {
		t.Fatalf("GetEdges.Missing = %v, want permanent->edge-head", got)
	}
}

// TestLantern_PutVertexIfAbsent exercises the SET NX surface (#896) end to end
// through the SDK with typed, server-authoritative outcomes.
func TestLantern_PutVertexIfAbsent(t *testing.T) {
	l, cleanup := newInProcessClient(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	outcome, err := l.PutVertexIfAbsent(ctx, "k", "one", time.Minute)
	if err != nil {
		t.Fatalf("PutVertexIfAbsent: %v", err)
	}
	if outcome != client.PutOutcomeAppliedAndLive {
		t.Fatalf("first outcome = %v, want applied", outcome)
	}

	outcome, err = l.PutVertexIfAbsent(ctx, "k", "two", time.Minute)
	if err != nil {
		t.Fatalf("PutVertexIfAbsent(repeat): %v", err)
	}
	if outcome != client.PutOutcomeConditionNotMet {
		t.Fatalf("second outcome = %v, want condition-not-met", outcome)
	}

	v, err := l.GetVertex(ctx, "k")
	if err != nil {
		t.Fatalf("GetVertex: %v", err)
	}
	if got, _ := client.StringValue(v); got != "one" {
		t.Errorf("value = %q, want \"one\" (skipped write must not overwrite)", got)
	}

	// Plural: "k" is live (skipped), "fresh" is new (written).
	results, err := l.PutVerticesIfAbsent(ctx, []client.VertexInput{
		{Key: "fresh", Value: "a", Expiration: time.Now().Add(time.Minute)},
		{Key: "k", Value: "b", Expiration: time.Now().Add(time.Minute)},
	})
	if err != nil {
		t.Fatalf("PutVerticesIfAbsent: %v", err)
	}
	want := []client.VertexPutResult{{Key: "fresh", Outcome: client.PutOutcomeAppliedAndLive}, {Key: "k", Outcome: client.PutOutcomeConditionNotMet}}
	if !slices.Equal(results, want) {
		t.Errorf("PutVerticesIfAbsent results = %v, want %v", results, want)
	}
}

func TestLantern_AddPutDeleteEdge(t *testing.T) {
	l, cleanup := newInProcessClient(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	effective, err := l.AddEdge(ctx, "a", "b", 1.5, time.Minute)
	if err != nil {
		t.Fatalf("AddEdge: %v", err)
	}
	if effective != 1.5 {
		t.Errorf("AddEdge effective weight = %v, want 1.5", effective)
	}
	e, err := l.GetEdge(ctx, "a", "b")
	if err != nil {
		t.Fatalf("GetEdge: %v", err)
	}
	if e.Weight != 1.5 {
		t.Errorf("weight = %v, want 1.5", e.Weight)
	}

	// PutEdge replaces.
	if _, err := l.PutEdge(ctx, "a", "b", 9, time.Minute); err != nil {
		t.Fatalf("PutEdge: %v", err)
	}
	e, err = l.GetEdge(ctx, "a", "b")
	if err != nil {
		t.Fatalf("GetEdge: %v", err)
	}
	if e.Weight != 9 {
		t.Errorf("weight after PutEdge = %v, want 9", e.Weight)
	}

	if _, err := l.DeleteEdge(ctx, "a", "b"); err != nil {
		t.Fatalf("DeleteEdge: %v", err)
	}
	if _, err := l.GetEdge(ctx, "a", "b"); err == nil {
		t.Error("expected error after DeleteEdge, got nil")
	}
}

func TestLantern_PutEdgesResetsDenseStoredContributions(t *testing.T) {
	ctx := t.Context()
	l := newCertifiedPumpNode(t, hlc.NodeID{0x69}, 2<<20, 0).sdk
	deadline := time.Now().UTC().Add(time.Minute)
	edge := client.EdgeInput{Tail: "tail", Head: "head", Weight: 1, Expiration: deadline}
	adds := make([]client.EdgeAddInput, 128)
	for i := range adds {
		adds[i] = client.EdgeAddInput{Edge: edge, ContribID: client.ContribID{1, byte(i)}}
	}
	if _, err := l.AddEdgesWithIDs(ctx, adds); err != nil {
		t.Fatal(err)
	}
	edge.Weight = 7
	outcomes, err := l.PutEdges(ctx, []client.EdgeInput{edge, {
		Tail: "expired", Head: "absent", Weight: 3, Expiration: deadline.Add(-time.Hour),
	}})
	want := []client.EdgePutResult{{Tail: edge.Tail, Head: edge.Head, Outcome: client.PutOutcomeAppliedAndLive},
		{Tail: "expired", Head: "absent", Outcome: client.PutOutcomeExpired}}
	if err != nil || !slices.Equal(outcomes, want) {
		t.Fatalf("PutEdges = %v, %v", outcomes, err)
	}
	if existed, err := l.DeleteEdgeContribution(ctx, edge.Tail, edge.Head, adds[0].ContribID); err != nil || existed {
		t.Fatalf("Delete of superseded Add = %t, %v", existed, err)
	}
	got, err := l.GetEdge(ctx, edge.Tail, edge.Head)
	if err != nil || got.GetWeight() != edge.Weight || !got.GetExpiration().AsTime().Equal(deadline) {
		t.Fatalf("GetEdge = %v, %v", got, err)
	}
	if _, err := l.GetVertex(ctx, "expired"); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("born-expired endpoint = %v", err)
	}
}

func TestLantern_Illuminate(t *testing.T) {
	l, cleanup := newInProcessClient(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, k := range []string{"a", "b", "c"} {
		if _, err := l.PutVertex(ctx, k, k, time.Minute); err != nil {
			t.Fatalf("PutVertex %s: %v", k, err)
		}
	}
	if _, err := l.PutEdge(ctx, "a", "b", 1, time.Minute); err != nil {
		t.Fatalf("PutEdge a->b: %v", err)
	}
	if _, err := l.PutEdge(ctx, "b", "c", 1, time.Minute); err != nil {
		t.Fatalf("PutEdge b->c: %v", err)
	}

	g, err := l.Illuminate(ctx, "a", client.WithBFS(client.BFSOpts{Step: 3, FanOut: 10}))
	if err != nil {
		t.Fatalf("Illuminate: %v", err)
	}
	for _, want := range []string{"a", "b", "c"} {
		if _, ok := g.Vertices[want]; !ok {
			t.Errorf("Illuminate result missing vertex %q (got %v)", want, g.Vertices)
		}
	}
	if _, ok := g.Edges["a"]["b"]; !ok {
		t.Errorf("Illuminate missing edge a->b (got %v)", g.Edges)
	}
}

// TestLantern_Illuminate_EqualScoresUseAscendingKeys exercises the public
// Connect/h2c path for #1000. Both BFS and PPR cap four exactly-tied heads to
// two, so the stable ascending-key membership is observable to SDK callers.
func TestLantern_Illuminate_EqualScoresUseAscendingKeys(t *testing.T) {
	l, cleanup := newInProcessClient(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, key := range []string{"seed", "alpha", "bravo", "charlie", "delta"} {
		if _, err := l.PutVertex(ctx, key, key, time.Minute); err != nil {
			t.Fatalf("PutVertex %q: %v", key, err)
		}
	}
	for _, key := range []string{"delta", "bravo", "alpha", "charlie"} {
		if _, err := l.PutEdge(ctx, "seed", key, 1, time.Minute); err != nil {
			t.Fatalf("PutEdge seed->%s: %v", key, err)
		}
	}

	want := map[string]bool{"alpha": true, "bravo": true}
	for _, test := range []struct {
		name string
		opts []client.IlluminateOption
	}{
		{
			name: "bfs",
			opts: []client.IlluminateOption{
				client.WithBFS(client.BFSOpts{Step: 1, FanOut: 2}),
			},
		},
		{
			name: "pagerank",
			opts: []client.IlluminateOption{
				client.WithPPR(client.PPROpts{TopN: 2, RestartProb: 0.15, Epsilon: 1e-7}),
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			for run := 0; run < 20; run++ {
				g, err := l.Illuminate(ctx, "seed", test.opts...)
				if err != nil {
					t.Fatalf("Illuminate run %d: %v", run, err)
				}
				got := map[string]bool{}
				for key := range g.Edges["seed"] {
					got[key] = true
				}
				if !mapsEqual(got, want) {
					t.Fatalf("run %d retained %v, want %v", run, got, want)
				}
			}
		})
	}
}

func mapsEqual(got, want map[string]bool) bool {
	if len(got) != len(want) {
		return false
	}
	for key := range want {
		if !got[key] {
			return false
		}
	}
	return true
}

func TestLantern_GetVertices_BatchPartialMiss(t *testing.T) {
	l, cleanup := newInProcessClient(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := l.PutVertex(ctx, "a", int64(1), time.Minute); err != nil {
		t.Fatalf("PutVertex a: %v", err)
	}
	if _, err := l.PutVertex(ctx, "b", "two", time.Minute); err != nil {
		t.Fatalf("PutVertex b: %v", err)
	}

	found, missing, err := l.GetVertices(ctx, []string{"a", "b", "missing"})
	if err != nil {
		t.Fatalf("GetVertices: %v", err)
	}
	if len(found) != 2 {
		t.Fatalf("found = %d, want 2", len(found))
	}
	if len(missing) != 1 || missing[0] != "missing" {
		t.Errorf("missing = %v, want [missing]", missing)
	}
}

func TestLantern_GetEdges_BatchPartialMiss(t *testing.T) {
	l, cleanup := newInProcessClient(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := l.AddEdge(ctx, "a", "b", 1.5, time.Minute); err != nil {
		t.Fatalf("AddEdge: %v", err)
	}

	found, missing, err := l.GetEdges(ctx, []client.EdgeRef{
		{Tail: "a", Head: "b"},
		{Tail: "x", Head: "y"},
	})
	if err != nil {
		t.Fatalf("GetEdges: %v", err)
	}
	if len(found) != 1 || found[0].Tail != "a" || found[0].Head != "b" {
		t.Fatalf("found = %v, want one a->b", found)
	}
	if len(missing) != 1 || missing[0] != (client.EdgeRef{Tail: "x", Head: "y"}) {
		t.Errorf("missing = %v, want [{x y}]", missing)
	}
}

// A plural GetEdges RPC must report one graph cut, including when an Add
// takes the existing-edge fast path outside GraphCache's aggregate lock.
func TestRawConnect_GetEdgesAtomicReadCut(t *testing.T) {
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	srv := newConnectTestServer(t, service.NewLanternService(cache), nil)
	c := graphv1connect.NewLanternServiceClient(h2cClient(), srv.url)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	keys := make([]*pb.EdgeKey, 0, 130)
	for i := 0; i < 64; i++ {
		keys = append(keys, &pb.EdgeKey{Tail: "tail", Head: "a"}, &pb.EdgeKey{Tail: "tail", Head: "b"})
	}
	keys = append(keys, &pb.EdgeKey{Tail: "absent", Head: "head"}, &pb.EdgeKey{Tail: "absent", Head: "head"})
	read := func() *pb.GetEdgesResponse {
		t.Helper()
		resp, err := c.GetEdges(ctx, connect.NewRequest(&pb.GetEdgesRequest{Edges: keys}))
		if err != nil {
			t.Fatalf("GetEdges: %v", err)
		}
		if len(resp.Msg.GetEdges()) != 128 || len(resp.Msg.GetMissing()) != 2 {
			t.Fatalf("GetEdges found/missing = %d/%d, want 128/2", len(resp.Msg.GetEdges()), len(resp.Msg.GetMissing()))
		}
		return resp.Msg
	}
	put := func(weight float32) {
		cache.PutEdgesWithExpiration([]graphcache.EdgeItem[string]{
			{Tail: "tail", Head: "a", Weight: weight},
			{Tail: "tail", Head: "b", Weight: weight},
		})
	}
	put(1)

	t.Run("atomic plural Put versus plural read", func(t *testing.T) {
		stop := make(chan struct{})
		done := make(chan struct{})
		var writes atomic.Int64
		go func() {
			defer close(done)
			for {
				select {
				case <-stop:
					return
				default:
				}
				put(2)
				put(1)
				writes.Add(1)
				runtime.Gosched()
			}
		}()
		defer func() { close(stop); <-done }()
		for i := 0; i < 30; i++ {
			edges := read().GetEdges()
			want := edges[0].GetWeight()
			if want != 1 && want != 2 {
				t.Fatalf("unexpected weight %v", want)
			}
			for j, edge := range edges {
				if edge.GetWeight() != want || edge.GetTail() != "tail" {
					t.Fatalf("mixed plural read %d at item %d: weight %v, want %v", i, j, edge.GetWeight(), want)
				}
			}
		}
		if writes.Load() == 0 {
			t.Fatal("concurrent Put writer made no progress")
		}
	})

	t.Run("existing-edge Add fast path versus duplicate reads", func(t *testing.T) {
		stop := make(chan struct{})
		done := make(chan struct{})
		var writes atomic.Int64
		go func() {
			defer close(done)
			for {
				select {
				case <-stop:
					return
				default:
				}
				cache.AddEdgeWithExpiration("tail", "a", 1, time.Time{})
				writes.Add(1)
				runtime.Gosched()
			}
		}()
		defer func() { close(stop); <-done }()
		for i := 0; i < 30; i++ {
			edges := read().GetEdges()
			wantA, wantB := edges[0].GetWeight(), edges[1].GetWeight()
			for j, edge := range edges {
				want := wantA
				if j%2 == 1 {
					want = wantB
				}
				if edge.GetWeight() != want {
					t.Fatalf("duplicate edge changed within one read %d at item %d: weight %v, want %v", i, j, edge.GetWeight(), want)
				}
			}
		}
		if writes.Load() == 0 {
			t.Fatal("concurrent Add writer made no progress")
		}
	})
}

func TestLantern_ErrorSentinels(t *testing.T) {
	l, cleanup := newInProcessClient(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// NotFound: GetVertex on missing key.
	if _, err := l.GetVertex(ctx, "absent"); err == nil {
		t.Fatal("expected error for missing key")
	} else if !errors.Is(err, client.ErrNotFound) {
		t.Errorf("want errors.Is(err, ErrNotFound); got %v", err)
	}
	// InvalidArgument: empty key trips ValidationInterceptor (checkKey).
	_, err := l.PutVertex(ctx, "", "v", time.Minute)
	if err == nil {
		t.Fatal("expected error for empty key")
	}
	if !errors.Is(err, client.ErrInvalidArgument) {
		t.Errorf("want errors.Is(err, ErrInvalidArgument); got %v", err)
	}
}
