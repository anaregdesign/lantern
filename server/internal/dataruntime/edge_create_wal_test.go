package dataruntime

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestEdgeCreateTarpRestoresOriginalDecisionsWithoutResurrection(t *testing.T) {
	dir := t.TempDir()
	cfg := durableRuntimeTestConfig("")
	runtime, service := openTarpReceiptTestRuntime(t, dir, cfg, true)
	future := timestamppb.New(time.Now().Add(time.Hour))
	if _, err := service.PutVertices(t.Context(), &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "a", Expiration: future}, {Key: "b", Expiration: future}, {Key: "c", Expiration: future}}}); err != nil {
		t.Fatal(err)
	}
	req := &pb.CreateEdgesRequest{Edges: []*pb.Edge{{Tail: "a", Head: "b", Weight: 2}, {Tail: "a", Head: "b", Weight: 9}, {Tail: "a", Head: "missing", Weight: 2}, {Tail: "a", Head: "c", Weight: 3}}, ReceiptContext: publicReceiptContext(t, runtime, 0x51, 4)}
	stage := runtime.tarp.stage
	var staged bool
	runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		staged = true
		want := graphcache.StorageKeys[string]{Edges: []graphcache.EdgeKey[string]{{Tail: "a", Head: "b"}, {Tail: "a", Head: "c"}}, SkipImplicitVertices: true}
		if !reflect.DeepEqual(keys, want) {
			t.Errorf("native Create writer scope = %+v, want %+v", keys, want)
		}
		return stage(ctx, gen, snap, batch, keys, writer)
	}
	first, err := service.CreateEdges(t.Context(), req)
	runtime.tarp.stage = stage
	if err != nil {
		t.Fatal(err)
	}
	if !staged {
		t.Fatal("Create did not reach the native graph writer")
	}
	if _, err := service.DeleteEdge(t.Context(), &pb.DeleteEdgeRequest{Tail: "a", Head: "b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "missing", Expiration: future}}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	candidate, _ := openTarpReceiptTestRuntime(t, dir, cfg, false)
	if _, live := candidate.graph.GetWeight("a", "b"); live {
		t.Fatal("restore resurrected later-deleted Create")
	}
	if _, live := candidate.graph.GetWeight("a", "missing"); live {
		t.Fatal("restore re-evaluated an originally rejected item")
	}
	if weight, live := candidate.graph.GetWeight("a", "c"); !live || weight != 3 {
		t.Fatal("accepted live Create lost", weight, live)
	}
	ids := make([]mutationreceipt.ID, len(req.ReceiptContext.OperationIds))
	for i, raw := range req.ReceiptContext.OperationIds {
		ids[i], err = mutationreceipt.DecodeID(raw)
		if err != nil {
			t.Fatal(err)
		}
	}
	observations, err := observeTestActiveReceipts(candidate, ids, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for i, observation := range observations {
		if observation.Status != mutationreceipt.Confirmed || observation.Receipt.Kind != mutationreceipt.CreateEdge || len(observation.Receipt.Result) != 1 || pb.CreateEdgeOutcome(observation.Receipt.Result[0]) != first.GetOutcomes()[i] {
			t.Fatal(i, observation)
		}
	}
}

func TestEdgeCreateWALRejectsMalformedOrDowngradedEvidence(t *testing.T) {
	f := newReceiptEdgeDeleteFixture(t, nil)
	runtime := bindPublicReceiptFixtureForConcurrencyTest(t, f)
	for _, key := range []string{"a", "b"} {
		if err := f.cache.PutVertex(key, &pb.Vertex{Key: key}); err != nil {
			t.Fatal(err)
		}
	}
	req := &pb.CreateEdgesRequest{Edges: []*pb.Edge{{Tail: "a", Head: "b", Weight: 2}}, ReceiptContext: publicReceiptContext(t, runtime, 0x61, 1)}
	if _, err := f.service.CreateEdges(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	entries := f.log.RetainedEntries()
	if len(entries) != 1 {
		t.Fatal(entries)
	}
	e, ok := entries[0].Op.(*edgeCreateEnvelope)
	if !ok {
		t.Fatalf("unexpected payload %T", entries[0].Op)
	}
	raw, err := encodeReceiptWALUnion(e)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeReceiptWALUnion(raw)
	if err != nil {
		t.Fatal(err)
	}
	copy := decoded.(*edgeCreateEnvelope)
	if !proto.Equal(e.GraphMutation(), copy.GraphMutation()) || !reflect.DeepEqual(e.Receipts, copy.Receipts) {
		t.Fatal("Create evidence roundtrip drift")
	}
	if _, err := encodeReceiptWALUnion(e.GraphMutation()); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatal("raw graph downgraded Create", err)
	}
	bad := append([]byte(nil), raw...)
	bad[8] = walwire.KindGraph
	if _, err := decodeReceiptWALUnion(bad); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatal("graph decoder accepted Create arm", err)
	}
	for name, mutate := range map[string]func(*pb.Mutation){
		"unspecified": func(m *pb.Mutation) { m.GetOp().GetEdgeCreateEffect().Items[0].Outcome = 0 },
		"result drift": func(m *pb.Mutation) {
			m.GetOp().GetEdgeCreateEffect().Items[0].Receipt.OriginalResult = &pb.ReceiptResult{Result: &pb.ReceiptResult_CreateEdgeOutcome{CreateEdgeOutcome: pb.CreateEdgeOutcome_CREATE_EDGE_OUTCOME_EDGE_EXISTS}}
		},
		"partial receipt": func(m *pb.Mutation) { m.GetOp().GetEdgeCreateEffect().PolicyFingerprint = nil },
		"invalid source":  func(m *pb.Mutation) { m.GetOp().GetEdgeCreateEffect().Items[0].Original.Weight = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			m := proto.Clone(e.GraphMutation()).(*pb.Mutation)
			mutate(m)
			if _, err := decodeEdgeCreateMutation(m); err == nil {
				t.Fatal("invalid Create WAL accepted")
			}
		})
	}
	before := f.service.origins.States()
	if err := f.service.ApplyMutation(t.Context(), proto.Clone(e.GraphMutation()).(*pb.Mutation)); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatal("peer accepted local absence proof", err)
	}
	if !reflect.DeepEqual(before, f.service.origins.States()) {
		t.Fatal("rejected HA apply advanced origin")
	}
}
