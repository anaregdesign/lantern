package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestGraphMutationDefiniteAbortThenOtherOrigin(t *testing.T) {
	// Keep live commit/recovery semantics independent of elapsed budget checks.
	synctest.Test(t, func(t *testing.T) {
		_, _, origin := graphMutationCommittedFixture(t)
		originTime := hlcFromProto(origin.GraphMutation().GetHlc())
		receiverID := originTime.NodeID
		receiverID[0] ^= 0x80
		attempts := 0
		receiver := newReceiptEdgeDeleteFixtureWithLimits(t, receiptEdgeDeleteWALFunc(func(mutationlog.Entry) error {
			attempts++
			if attempts == 1 {
				return &mutationlog.DefiniteWALAbort{Cause: errors.New("injected definite abort")}
			}
			return nil
		}), receiverID, 16, 1<<20)
		bindPublicReceiptFixtureForConcurrencyTest(t, receiver)
		before := receiver.cache.SnapshotReplication()
		if err := receiver.service.ApplyMutation(t.Context(), origin.GraphMutation()); connect.CodeOf(err) != connect.CodeUnavailable || attempts != 1 {
			t.Fatalf("first attempt: err=%v WAL attempts=%d", err, attempts)
		}
		if !reflect.DeepEqual(before, receiver.cache.SnapshotReplication()) || receiver.log.Len() != 0 || receiver.coordinator.store.Stats().Entries != 0 || receiver.service.LocalSeq(originTime.NodeID) != 0 {
			t.Fatal("definite abort published graph, receipts, WAL or origin prefix")
		}
		provisional := receiver.service.pendingMutations[originTime.NodeID][1].localReceipt.(*graphMutationEnvelope)
		newer := originTime
		newer.Logical++
		newer.NodeID[0] ^= 0x40
		overwrite := &pb.Mutation{Origin: append([]byte(nil), newer.NodeID[:]...), Seq: 1, Hlc: prototime.EncodeHLC(newer),
			Op: &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: &pb.ReplicatedPutVertices{
				Entries: []*pb.ReplicatedPutVertex{{Outcome: &pb.ReplicatedPutVertex_Live{Live: &pb.Vertex{Key: "a", Value: &pb.Vertex_String_{String_: "newer"}}}}},
			}}}}
		if err := receiver.service.ApplyMutation(t.Context(), overwrite); err != nil {
			t.Fatal("other origin", err)
		}
		if err := receiver.service.ApplyMutation(t.Context(), origin.GraphMutation()); err != nil {
			t.Fatal("healthy retry pinned provisional projection", err)
		}
		if attempts != 3 || receiver.log.Len() != 2 || receiver.service.LocalSeq(originTime.NodeID) != 1 || receiver.service.LocalSeq(newer.NodeID) != 1 || receiver.coordinator.store.Stats().Entries != 3 {
			t.Fatal("retry did not publish one complete decision")
		}
		local := mustRetainedPayloads(t, receiver.log)[1].Op.(*graphMutationEnvelope)
		if local == provisional || !sameGraphMutationIntent(origin, local) || !reflect.DeepEqual(origin.Receipts, local.Receipts) || len(local.GraphMutation().GetOp().GetGraphMutation().GetProjection()) != 2 {
			t.Fatal("retry changed origin proof or retained obsolete receiver projection")
		}
		for _, original := range origin.Receipts {
			status, receipt, err := receiver.coordinator.Lookup(original.ID, time.Now())
			if err != nil || status != mutationreceipt.Confirmed || !reflect.DeepEqual(receipt, original) {
				t.Fatal("original receipt row/result changed", status, err)
			}
		}
		if err := receiver.service.ApplyMutation(t.Context(), origin.GraphMutation()); err != nil || attempts != 3 || receiver.log.Len() != 2 || receiver.service.LocalSeq(originTime.NodeID) != 1 {
			t.Fatal("duplicate republished", err)
		}
		for key, want := range map[string]string{"a": "newer", "b": "second"} {
			if v, live := receiver.cache.GetVertex(key); !live || v.GetString_() != want {
				t.Fatalf("%s = %v, live=%v", key, v, live)
			}
		}
		if weight, live := receiver.cache.GetWeight("a", "b"); !live || weight != 2 {
			t.Fatal("missing or duplicated contribution", weight, live)
		}
	})
}

func TestGraphMutationPeerGapOwnsOnlyAdmittedOrigin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, _, origin := graphMutationCommittedFixture(t)
		w := origin.GraphMutation()
		w.Seq = 2
		ts := hlcFromProto(w.GetHlc())
		receiver := newReceiptEdgeDeleteFixtureWithLimits(t, nil, hlc.NodeID{0x57}, 16, 1<<20)
		bindPublicReceiptFixtureForConcurrencyTest(t, receiver)
		call := w.GetOp().GetGraphMutation()
		original := call.Items[0].GetOriginal()
		payload := bytes.Repeat([]byte{0x8b}, 64<<10)
		original.GetPutVertex().Value = &pb.Vertex_Bytes{Bytes: payload}
		live := call.Projection[0].GetPutVertex().GetLive()
		live.Value = &pb.Vertex_Bytes{Bytes: bytes.Clone(payload)}
		digest, _, err := graphMutationDigest(original, w.GetNamespaceFormat())
		if err != nil {
			t.Fatal(err)
		}
		call.Items[0].Receipt.IntentSha256 = digest[:]
		apply := func() error { return receiver.service.ApplyMutation(t.Context(), w) }
		assertUnqueued := func() {
			t.Helper()
			if receiver.service.pendingCount != 0 || len(receiver.service.pendingMutations) != 0 ||
				receiver.log.Len() != 0 || receiver.service.LocalSeq(ts.NodeID) != 0 {
				t.Fatal("pre-admission rejection created a pending or a published owner")
			}
		}
		live.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1))
		if err := apply(); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("malformed projection accepted before gap: %v", err)
		}
		assertUnqueued()
		live.ProtoReflect().SetUnknown(nil)
		receiver.service.pendingBytes = maxPendingBytes
		if err := apply(); connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("pending byte limit: %v", err)
		}
		assertUnqueued()
		receiver.service.pendingBytes = 0
		charge := 4*proto.Size(w) + 1024*len(call.Items)
		want := proto.Clone(w).(*pb.Mutation)
		if err := apply(); err != nil {
			t.Fatal(err)
		}
		queued := receiver.service.pendingMutations[ts.NodeID][2]
		intent := queued.receipt.(*graphMutationEnvelope)
		if len(intent.Projection) != 0 || intent.Original[0] == original || queued.localReceipt != nil ||
			queued.size != charge || receiver.service.pendingBytes != charge || receiver.log.Len() != 0 {
			t.Fatal("gap retained anything beyond detached origin evidence or changed its charge")
		}
		payload[0] ^= 1
		live.GetBytes()[0] ^= 1
		if got := intent.Original[0].GetPutVertex().GetBytes()[0]; got != 0x8b {
			t.Fatalf("queued original still borrowed caller DATA: %x", got)
		}
		duplicate := proto.Clone(want).(*pb.Mutation)
		duplicate.GetOp().GetGraphMutation().Projection = nil
		if err := receiver.service.ApplyMutation(t.Context(), duplicate); err != nil ||
			receiver.service.pendingMutations[ts.NodeID][2] != queued || receiver.service.pendingBytes != charge {
			t.Fatalf("same original with a different sender projection changed pending decision: %v", err)
		}
		predecessor := &pb.Mutation{Origin: bytes.Clone(w.GetOrigin()), Seq: 1, Hlc: proto.Clone(w.GetHlc()).(*pb.HLCTimestamp),
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "predecessor"}}}}}
		predecessor.Hlc.WallNs--
		if err := receiver.service.ApplyMutation(t.Context(), predecessor); err != nil {
			t.Fatal(err)
		}
		if receiver.service.pendingCount != 0 || receiver.service.pendingBytes != 0 || receiver.service.LocalSeq(ts.NodeID) != 2 {
			t.Fatal("publication did not release pending charge while advancing original sequence")
		}
		local := mustRetainedPayloads(t, receiver.log)[1].Op.(*graphMutationEnvelope)
		raw, err := encodeGraphMutationWAL(local)
		wantRaw, marshalErr := (proto.MarshalOptions{Deterministic: true}).Marshal(want)
		if err != nil || marshalErr != nil || !bytes.Equal(raw, wantRaw) {
			t.Fatalf("receiver recomputation changed exact original and accepted WAL: %v/%v", err, marshalErr)
		}
	})
}

func TestGraphMutationUnattemptedProjectionDoesNotDropOriginEffects(t *testing.T) {
	// Keep live commit/recovery semantics independent of elapsed budget checks.
	synctest.Test(t, func(t *testing.T) {
		_, _, origin := graphMutationCommittedFixture(t)
		ts := hlcFromProto(origin.GraphMutation().GetHlc())
		receiver := newReceiptEdgeDeleteFixtureWithLimits(t, nil, hlc.NodeID{0x57}, 16, 1<<20)
		bindPublicReceiptFixtureForConcurrencyTest(t, receiver)
		// Seed the pending state left by a pre-WAL budget rejection: a provisional
		// plan omitted a, but no WAL decision exists. With that blocker now absent,
		// the next healthy attempt must reconsider the original Put of a as well.
		m := proto.Clone(origin.GraphMutation()).(*pb.Mutation)
		m.GetOp().GetGraphMutation().Projection = m.GetOp().GetGraphMutation().Projection[1:]
		provisional, err := takeGraphMutation(m)
		if err != nil {
			t.Fatal(err)
		}
		pending := &pendingMutation{receipt: origin, localReceipt: provisional}
		if err := receiver.service.commitReplicatedGraphMutation(t.Context(), ts.NodeID, 1, ts, pending); err != nil {
			t.Fatal(err)
		}
		local := mustRetainedPayloads(t, receiver.log)[0].Op.(*graphMutationEnvelope)
		if !proto.Equal(local.GraphMutation(), origin.GraphMutation()) || receiver.log.Len() != 1 || receiver.service.LocalSeq(ts.NodeID) != 1 || receiver.coordinator.store.Stats().Entries != 3 {
			t.Fatal("unattempted projection constrained the committed decision")
		}
		if v, live := receiver.cache.GetVertex("a"); !live || v.GetString_() != "first" {
			t.Fatal("provisional omission lost an original effect", v, live)
		}
		if weight, live := receiver.cache.GetWeight("a", "b"); !live || weight != 2 {
			t.Fatal(weight, live)
		}
	})
}

// Detached replay in this fixture may expire a previously live Vertex. It
// preserves the recorded admission decisions and immutable origin effects.
func graphMutationReplayProjectionMatches(recorded, replayed []*pb.GraphMutationProjection) bool {
	if len(recorded) != len(replayed) {
		return false
	}
	for i, left := range recorded {
		right := replayed[i]
		if proto.Equal(left, right) {
			continue
		}
		if left.GetItemIndex() != right.GetItemIndex() {
			return false
		}
		live, barrier := left.GetPutVertex().GetLive(), right.GetPutVertex().GetCausalBarrier()
		if live == nil || live.GetExpiration() == nil || live.GetExpiration().CheckValid() != nil || barrier == nil || barrier.GetKey() != live.GetKey() {
			return false
		}
	}
	return true
}

func replayGraphMutation(graph *graphcache.GraphCache[string, *pb.Vertex], e *graphMutationEnvelope) error {
	vertices, vi, edges, ei := graphMutationEffects(e, true)
	tx, err := graph.BeginReplicatedGraphMutation(context.Background(), vertices, edges, e.HLC, uint64(4*e.wireSize))
	if err != nil {
		return err
	}
	defer tx.Abort()
	replayed, err := graphMutationProjection(tx.Result(), vertices, vi, ei)
	if err != nil {
		return err
	}
	if !graphMutationReplayProjectionMatches(e.Projection, replayed) {
		return walwire.Invalidf("mixed graph projection drift")
	}
	tx.Commit()
	return nil
}

func TestGraphMutationCommittedProjectionRejectsDrift(t *testing.T) {
	committed, err := takeGraphMutation(graphMutationEnvelopeFixture(t).GraphMutation())
	if err != nil {
		t.Fatal(err)
	}
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	newer := hlcFromProto(committed.GraphMutation().GetHlc())
	newer.Logical++
	graph.PutVertexWithExpirationHLC("a", &pb.Vertex{Key: "a", Value: &pb.Vertex_String_{String_: "newer"}}, time.Time{}, newer)
	before := graph.SnapshotReplication()
	if err := replayGraphMutation(graph, committed); !errors.Is(err, walwire.ErrInvalidRecord) || !strings.Contains(err.Error(), "mixed graph projection drift") {
		t.Fatalf("committed WAL projection drift was not rejected: %v", err)
	}
	if !reflect.DeepEqual(before, graph.SnapshotReplication()) {
		t.Fatal("failed committed replay leaked a partial decision")
	}
}

func TestGraphMutationReceiverScratchStallKeepsPrefixAndWholeGraph(t *testing.T) {
	// Keep live commit/recovery semantics independent of elapsed budget checks.
	synctest.Test(t, func(t *testing.T) {
		_, _, origin := graphMutationCommittedFixture(t)
		f := newReceiptEdgeDeleteFixtureWithLimits(t, nil, hlc.NodeID{0x56}, 16, 1<<20)
		bindPublicReceiptFixtureForConcurrencyTest(t, f)
		f.cache.EnableSearchIndex(func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) }, strings.Compare)
		if err := f.cache.PutVertex("a", &pb.Vertex{Key: "a", Value: &pb.Vertex_String_{String_: strings.Repeat("old ", 2048)}}); err != nil {
			t.Fatal(err)
		}
		err := f.service.ApplyMutation(t.Context(), origin.GraphMutation())
		if connect.CodeOf(err) != connect.CodeResourceExhausted || f.log.Len() != 0 || f.coordinator.store.Stats().Entries != 0 || f.service.LocalSeq(hlcFromProto(origin.GraphMutation().Hlc).NodeID) != 0 {
			t.Fatal("receiver advanced over an unrepresentable mixed plan", err)
		}
		if _, live := f.cache.GetVertex("b"); live {
			t.Fatal("receiver published half a call")
		}
		if _, live := f.cache.GetWeight("a", "b"); live {
			t.Fatal("receiver published Add while stalled")
		}
	})
}

func TestGraphMutationSubscribeRequiresExplicitAcceptance(t *testing.T) {
	// Seed validated wire input for capability negotiation, without claiming
	// that it proves a live receipt-safe commit.
	original, err := takeGraphMutation(graphMutationEnvelopeFixture(t).GraphMutation())
	if err != nil {
		t.Fatal(err)
	}
	stamp := hlcFromProto(original.GraphMutation().GetHlc())
	log := mutationlog.New(mutationlog.Options{Capacity: 8, SubscriberBuffer: 2})
	runtime, err := newGraphRuntime(
		graphcache.NewGraphCache[string, *pb.Vertex](time.Hour), log,
		hlc.New(stamp.NodeID, hlc.Options{}),
	)
	if err != nil {
		_ = log.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	if _, err := log.Append(original, stamp); err != nil {
		t.Fatal(err)
	}
	peer := runtime.Replication()
	frames := make(chan *pb.SubscribeResponse, 1)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err = peer.Subscribe(ctx, &pb.SubscribeRequest{AcceptReceiptEnvelopes: true}, &replicationSubscribeRecorder{frames: frames})
	if connect.CodeOf(err) != connect.CodeInvalidArgument || len(frames) != 0 {
		t.Fatal("old peer received/advanced over a mixed envelope", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- peer.Subscribe(ctx, &pb.SubscribeRequest{AcceptReceiptEnvelopes: true, AcceptGraphMutations: true}, &replicationSubscribeRecorder{frames: frames})
	}()
	select {
	case frame := <-frames:
		if !proto.Equal(frame.GetMutation(), original.GraphMutation()) {
			t.Fatal("split or altered envelope")
		}
	case <-ctx.Done():
		t.Fatal("accepted peer did not receive envelope")
	}
	cancel()
	<-done
}

func TestGraphMutationRelayPreservesOriginAndRecoveryProjection(t *testing.T) {
	// Keep live commit/recovery semantics independent of elapsed budget checks.
	synctest.Test(t, func(t *testing.T) {
		originRuntime, _, origin := graphMutationCommittedFixture(t)
		receiver := newReceiptEdgeDeleteFixtureWithLimits(t, nil, hlc.NodeID{0x52}, 16, 1<<20)
		bindPublicReceiptFixtureForConcurrencyTest(t, receiver)
		// A local newer Vertex blocks only that Put; the contribution still wins.
		newer := hlcFromProto(origin.GraphMutation().GetHlc())
		newer.Logical++
		receiver.cache.PutVertexWithExpirationHLC("a", &pb.Vertex{Key: "a", Value: &pb.Vertex_String_{String_: "newer"}}, time.Time{}, newer)
		if err := receiver.service.ApplyMutation(t.Context(), proto.Clone(origin.GraphMutation()).(*pb.Mutation)); err != nil {
			t.Fatal(err)
		}
		if v, _ := receiver.cache.GetVertex("a"); v.GetString_() != "newer" {
			t.Fatal(v)
		}
		if w, live := receiver.cache.GetWeight("a", "b"); !live || w != 2 {
			t.Fatal(w, live)
		}
		local := mustRetainedPayloads(t, receiver.log)[0].Op.(*graphMutationEnvelope)
		if !sameGraphMutationIntent(origin, local) || len(local.GraphMutation().GetOp().GetGraphMutation().GetProjection()) != 2 {
			t.Fatal("origin evidence/projection drift")
		}
		// Relay to an unblocked node reconstructs the origin effect, not local loss.
		final := newReceiptEdgeDeleteFixtureWithLimits(t, nil, hlc.NodeID{0x53}, 16, 1<<20)
		bindPublicReceiptFixtureForConcurrencyTest(t, final)
		wire, err := local.ReplicationMutation()
		if err != nil {
			t.Fatal(err)
		}
		if err := final.service.ApplyMutation(t.Context(), wire); err != nil {
			t.Fatal(err)
		}
		if v, live := final.cache.GetVertex("a"); !live || v.GetString_() != "first" {
			t.Fatal(v, live)
		}
		// Recovery uses only recorded effects: a missing old blocker cannot bring
		// back a Put omitted at the receiver. Edge-only replay never creates a.
		replay := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
		if err := replayGraphMutation(replay, local); err != nil {
			t.Fatal(err)
		}
		if _, live := replay.GetVertex("a"); live {
			t.Fatal("replay reconsidered omitted effect")
		}
		if v, live := replay.GetVertex("b"); !live || v.GetString_() != "second" {
			t.Fatal(v, live)
		}
		before := receiver.log.Len()
		if err := receiver.service.ApplyMutation(t.Context(), origin.GraphMutation()); err != nil || receiver.log.Len() != before {
			t.Fatal("duplicate origin reapplied", err)
		}
		if originRuntime.ReceiptStats().Entries != receiver.coordinator.store.Stats().Entries {
			t.Fatal("receipt half lost")
		}
	})
}

func TestSparseReceiptGraphMutationPreservesMixedOriginAndColdEndpoints(t *testing.T) {
	ctx := t.Context()
	cfg := durableRuntimeTestConfig("")
	cfg.ConfigureGraph = func(c *graphcache.GraphCache[string, *pb.Vertex]) error {
		c.RetainDanglingEdgeHistory()
		graphcache.EnableStorageKeyPrefixIndex(c)
		return nil
	}
	origin, source := openTarpReceiptTestRuntimeWithStoragePolicy(t, t.TempDir(), cfg, true, true)
	receiverCfg := cfg
	receiverCfg.NodeID = hlc.NodeID{0x72}
	dir := t.TempDir()
	receiver, sink := openTarpReceiptTestRuntimeWithStoragePolicy(t, dir, receiverCfg, true, true)
	const tail, head = "omitted-tail", "changed-head"
	deadline := time.Now().Add(30 * time.Minute)
	vertex := func(key, value string, expiry time.Time) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}, Expiration: timestamppb.New(expiry)}
	}
	untouched := vertex(tail, "original finite tail", deadline)
	originHead := vertex(head, "origin head", deadline)
	receiverHead := vertex(head, "receiver newer head", deadline.Add(time.Minute))
	if _, err := source.PutVertices(ctx, &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{untouched}, ReceiptContext: publicReceiptContext(t, origin, 0x51, 1),
	}); err != nil {
		t.Fatal(err)
	}
	seed := mustRetainedPayloads(t, origin.log)[0].Op.(*vertexPutReceiptEnvelope)
	seedWire, err := seed.ReplicationMutation()
	if err != nil {
		t.Fatal(err)
	}
	if err = sink.ApplyMutation(ctx, seedWire); err != nil {
		t.Fatal(err)
	}
	readVertex := func(s *Executor, key string, want *pb.Vertex) {
		t.Helper()
		got, err := s.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		if want == nil {
			if connect.CodeOf(err) != connect.CodeNotFound {
				t.Fatalf("Vertex %q = %v/%v, want absent", key, got, err)
			}
		} else if err != nil || !proto.Equal(got.GetVertex(), want) {
			t.Fatalf("Vertex %q = %v/%v, want %v", key, got, err, want)
		}
	}
	readEdge := func(s *Executor, present bool) {
		t.Helper()
		got, err := s.GetEdge(ctx, &pb.GetEdgeRequest{Tail: tail, Head: head})
		if present {
			if err != nil || got.GetEdge().GetWeight() != 2 {
				t.Fatalf("mixed Edge = %v/%v", got, err)
			}
		} else if connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("unpublished Edge = %v/%v", got, err)
		}
	}
	reject := func(rt *ServingRuntime, write func() error) {
		t.Helper()
		stager := rt.tarp.stage
		errNotApplied := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject mixed Receipt WAL")}
		rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
			if _, ok := writer.(*graphcache.GraphMutationTransaction[string, *pb.Vertex]); !ok {
				t.Fatalf("mixed publication writer = %T", writer)
			}
			if err := stager(ctx, gen, snap, batch, keys, writer); err != nil {
				return err
			}
			return errNotApplied
		}
		err := write()
		rt.tarp.stage = stager
		if !errors.Is(err, errNotApplied) || connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("mixed definite rejection = %v", err)
		}
	}
	if len(origin.graph.SnapshotVertices()) != 0 {
		t.Fatal("fixture retained the isolated tail descriptor")
	}
	id := graphcache.ContribID{9}
	req := &pb.MutateGraphRequest{
		ReceiptContext: publicReceiptContext(t, origin, 0x61, 2),
		Items: []*pb.GraphMutationItem{
			{Operation: &pb.GraphMutationItem_PutVertex{PutVertex: originHead}},
			{Operation: &pb.GraphMutationItem_AddEdge{AddEdge: &pb.GraphMutationEdgeAdd{
				Edge: &pb.Edge{Tail: tail, Head: head, Weight: 2}, ContribId: id[:],
			}}},
		},
	}
	reject(origin, func() error {
		_, err := source.MutateGraph(ctx, req)
		return err
	})
	if origin.log.Len() != 1 || source.LocalSeq(cfg.NodeID) != 1 || origin.ReceiptStats().Entries != 1 ||
		origin.graph.VertexCount() != 1 || len(origin.graph.SnapshotVertices()) != 0 || origin.graph.EdgeCount() != 0 {
		t.Fatal("local NotApplied left a Vertex, Edge, receipt, relay, or origin change")
	}
	readVertex(source, tail, untouched)
	readVertex(source, head, nil)
	readEdge(source, false)
	response, err := source.MutateGraph(ctx, req)
	if err != nil || len(response.GetResults()) != 2 || response.GetResults()[1].GetAddEdgeEffectiveWeight() != 2 {
		t.Fatalf("local mixed retry = %v/%v", response, err)
	}
	if duplicate, err := source.MutateGraph(ctx, req); err != nil || !proto.Equal(duplicate, response) || origin.log.Len() != 2 {
		t.Fatalf("same mixed receipt changed local decision: %v/%v", duplicate, err)
	}
	readVertex(source, tail, untouched)
	readVertex(source, head, originHead)
	readEdge(source, true)
	envelope := mustRetainedPayloads(t, origin.log)[1].Op.(*graphMutationEnvelope)
	wire, err := envelope.ReplicationMutation()
	if err != nil {
		t.Fatal(err)
	}
	if err := receiver.clock.RestoreFloor(envelope.HLC); err != nil {
		t.Fatal(err)
	}
	if _, err := sink.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{receiverHead}}); err != nil {
		t.Fatal(err)
	}
	if len(receiver.graph.SnapshotVertices()) != 0 || receiver.graph.VertexCount() != 2 {
		t.Fatal("receiver did not start with two omitted finite descriptors")
	}
	old, err := receiver.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	}()
	reject(receiver, func() error { return sink.ApplyMutation(ctx, wire) })
	if receiver.log.Len() != 2 || sink.LocalSeq(cfg.NodeID) != 1 || receiver.ReceiptStats().Entries != 1 ||
		receiver.graph.VertexCount() != 2 || len(receiver.graph.SnapshotVertices()) != 0 || receiver.graph.EdgeCount() != 0 {
		t.Fatal("peer NotApplied left a Vertex, Edge, receipt, relay, or origin change")
	}
	readVertex(sink, tail, untouched)
	readVertex(sink, head, receiverHead)
	readEdge(sink, false)
	pending := sink.pendingMutations[cfg.NodeID][2]
	if pending == nil || pending.localReceipt == nil {
		t.Fatal("missing exact peer projection for retry")
	}
	intent := pending.receipt.(*graphMutationEnvelope)
	decision := pending.localReceipt.(*graphMutationEnvelope)
	if len(intent.Projection) != 0 || len(decision.Projection) != 1 || intent.Original[0] != decision.Original[0] {
		t.Fatal("native retry did not retain one shared original and only the receiver projection")
	}
	wantRelay, err := encodeRelayRecord(pending.localReceipt, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.ApplyMutation(ctx, wire); err != nil {
		t.Fatal(err)
	}
	checkPeer := func() {
		t.Helper()
		readVertex(sink, tail, untouched)
		readVertex(sink, head, receiverHead)
		readEdge(sink, true)
		if receiver.log.Len() != 3 || sink.LocalSeq(cfg.NodeID) != 2 || receiver.ReceiptStats().Entries != 3 ||
			receiver.graph.VertexCount() != 2 || len(receiver.graph.SnapshotVertices()) != 2 || receiver.graph.EdgeCount() != 1 {
			t.Fatal("peer selected the wrong state or an extra relay position")
		}
		local := mustRetainedPayloads(t, receiver.log)[2].Op.(*graphMutationEnvelope)
		actualRelay, err := encodeRelayRecord(local, 0)
		if err != nil || !bytes.Equal(actualRelay, wantRelay) || len(local.Projection) != 1 ||
			!local.Projection[0].GetAddEdge() || !slices.EqualFunc(envelope.Receipts, local.Receipts, sameReceiptWALDecision) {
			t.Fatalf("peer did not retain origin receipts and one exact Edge projection: %+v/%v", local, err)
		}
		for _, original := range envelope.Receipts {
			status, got, err := lookupTestActiveReceipt(receiver, original.ID, time.Now())
			if err != nil || status != mutationreceipt.Confirmed || !sameReceiptWALDecision(original, got) {
				t.Fatalf("peer changed durable origin receipt: %+v/%v/%v", got, status, err)
			}
		}
	}
	checkPeer()
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if row, found, err := rows.GetVertex(old.Snapshot, old.Generation, tail); err != nil || !found || !proto.Equal(row.Value, untouched) {
		t.Fatalf("old cut lost untouched finite endpoint: %+v/%t/%v", row, found, err)
	}
	if _, found, err := rows.GetEdge(old.Snapshot, old.Generation, graphstore.EdgeKey[string]{Tail: tail, Head: head}); err != nil || found {
		t.Fatalf("old cut saw mixed Edge: %t/%v", found, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := receiver.Close(); err != nil {
		t.Fatal(err)
	}
	receiver, sink = openTarpReceiptTestRuntimeWithStoragePolicy(t, dir, receiverCfg, false, true)
	checkPeer()
}
