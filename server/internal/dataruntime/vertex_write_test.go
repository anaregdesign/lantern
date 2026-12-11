package dataruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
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
	"github.com/anaregdesign/lantern/core/search"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestCertifiedGraphOnlyLocalVertexRefusalRollsBackBatch(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		put, d4, overPending bool
	}{
		{name: "Put", put: true},
		{name: "causal Delete", d4: true},
		{name: "floor-free Delete"},
		{name: "Put over peer Original", put: true, overPending: true},
		{name: "causal Delete over peer Original", d4: true, overPending: true},
		{name: "floor-free Delete over peer Original", overPending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			runtime := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
			executor, public := runtime.Executor(), runtime.Executor().Public()
			if tc.d4 {
				executor.WithTombstoneTTL(time.Hour)
			}
			const key = "vertex"
			value := func(key, text string) *pb.Vertex {
				return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: text}}
			}
			if _, err := public.PutVertex(ctx, &pb.PutVertexRequest{Vertex: value(key, "old")}); err != nil {
				t.Fatal(err)
			}
			write := runtime.tarp.stage
			refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("decline staged local Vertex write")}
			peer := hlc.NodeID{2}
			var original *pb.Mutation
			var held *pendingMutation
			if tc.overPending {
				if _, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: key, Head: "head", Weight: 1}}); err != nil {
					t.Fatal(err)
				}
				original = &pb.Mutation{
					Origin: peer[:], Seq: 1, Hlc: newHLC(runtime.clock.Now().WallNs, peer), NamespaceFormat: keyspace.Version,
					Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
						Vertex: value(keyspace.DataPrefix+"held", "peer"),
					}}},
				}
				runtime.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer,
					graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
					return refusal
				}
				err := retainPeerGraphOriginalForTest(t, executor, original)
				runtime.tarp.stage = write
				held = executor.pendingMutations[peer][1]
				if !errors.Is(err, refusal) || held == nil || !held.applied || !held.faulted || executor.publicationFaultCount != 1 {
					t.Fatalf("fixture did not retain the applied peer Original: %+v/%v", held, err)
				}
			}
			logLen, localSeq := runtime.log.Len(), requireCommittedOriginSequence(t, executor, runtime.NodeID())
			faults, pendingCount, pendingBytes := executor.publicationFaultCount, executor.pendingCount, executor.pendingBytes
			old, err := runtime.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			views := runtime.GraphStore().StorageObservation().GraphReadViews
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			checkVertex := func(want string) {
				t.Helper()
				reply, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
				if executor.publicationFaultCount != 0 {
					if connect.CodeOf(err) != connect.CodeFailedPrecondition {
						t.Fatalf("public read crossed the held peer cut: %v/%v", reply, err)
					}
					v, found, err := runtime.graph.ReadVertex(keyspace.DataPrefix + key)
					if err != nil || found != (want != "") || v.GetString_() != want {
						t.Fatalf("applied Vertex = %v/%t/%v, want %q", v, found, err, want)
					}
				} else if want == "" {
					if connect.CodeOf(err) != connect.CodeNotFound {
						t.Fatalf("public Vertex = %v/%v, want absent", reply, err)
					}
				} else if err != nil || reply.GetVertex().GetString_() != want {
					t.Fatalf("public Vertex = %v/%v, want %q", reply, err, want)
				}
			}
			var got proto.Message
			attempt := func() error {
				if tc.put {
					response, err := public.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
						value(key, "middle"), value(key, "new"),
					}})
					got = response
					return err
				}
				response, err := public.DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: []string{key, key, "absent"}})
				got = response
				return err
			}
			writes := 0
			runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
				keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
			) error {
				local, ok := writer.(*localVertexWALWriter)
				if !ok || local.repairing() {
					t.Fatalf("fresh local Vertex used %T", writer)
				}
				if err := write(ctx, gen, snap, batch, keys, writer); err != nil {
					return err
				}
				writes++
				return refusal
			}
			err = attempt()
			runtime.tarp.stage = write
			if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, refusal) || writes == 0 ||
				executor.pendingLocalMutation != nil || executor.publicationFaultCount != faults || executor.receiptCommitFaulted ||
				executor.pendingCount != pendingCount || executor.pendingBytes != pendingBytes ||
				runtime.GraphStore().CommittedRevision() != old.Revision || runtime.log.Len() != logLen ||
				runtime.GraphStore().StorageObservation().GraphReadViews != views ||
				requireCommittedOriginSequence(t, executor, runtime.NodeID()) != localSeq {
				t.Fatalf("definite refusal changed the selected cut or left repair work: result %v, error %v", got, err)
			}
			checkVertex("old")
			if err := attempt(); err != nil {
				t.Fatal(err)
			}
			switch reply := got.(type) {
			case *pb.PutVerticesResponse:
				if !slices.Equal(reply.GetOutcomes(), []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE, pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE}) {
					t.Fatalf("retry lost request-aligned Put outcomes: %v", reply)
				}
			case *pb.DeleteVerticesResponse:
				if reply.GetDeleted() != 1 || !slices.Equal(reply.GetExisted(), []bool{true, false, false}) {
					t.Fatalf("retry lost request-aligned Delete outcomes: %v", reply)
				}
			}
			if runtime.GraphStore().CommittedRevision() != old.Revision+1 || runtime.log.Len() != logLen+1 ||
				requireCommittedOriginSequence(t, executor, runtime.NodeID()) != localSeq+1 {
				t.Fatal("retry did not select a single Graph, relay and Origin cut")
			}
			want := ""
			if tc.put {
				want = "new"
			}
			checkVertex(want)
			row, found, err := rows.GetVertex(old.Snapshot, old.Generation, keyspace.DataPrefix+key)
			if err != nil || !found || row.Value.GetString_() != "old" {
				t.Fatalf("prior pin lost the preimage: %v/%t/%v", row.Value, found, err)
			}
			if held != nil {
				if executor.pendingMutations[peer][1] != held || executor.publicationFaultCount != faults ||
					requireCommittedOriginSequence(t, executor, peer) != 0 {
					t.Fatal("the disjoint retry selected or replaced the held peer Original")
				}
				if err := executor.ApplyMutation(ctx, original); err != nil {
					t.Fatal(err)
				}
				retained := mustRetainedPayloads(t, runtime.log)
				got, ok := graphMutationFromLog(retained[len(retained)-1].Op)
				if !ok || !proto.Equal(got, original) || executor.pendingCount != 0 || executor.pendingBytes != 0 ||
					executor.publicationFaultCount != 0 || requireCommittedOriginSequence(t, executor, peer) != 1 {
					t.Fatalf("the earlier Original did not settle independently: %v", got)
				}
				checkVertex(want)
			}
		})
	}
}

func TestCertifiedLocalVertexCancellationBeforeWAL(t *testing.T) {
	for _, profile := range []string{"GraphOnly", "Receipt"} {
		t.Run(profile, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			var rt *ServingRuntime
			var executor *Executor
			if profile == "Receipt" {
				rt, executor = openTarpReceiptTestRuntimeWithStoragePolicy(t, dir, certifiedReceiptOrdinaryAddConfig(dir), true, true)
				if executor.sparseReceiptVertexGraph() == nil {
					t.Fatal("expected a certified stored Receipt Vertex cut")
				}
			} else {
				rt = openDurableD3SnapshotTestRuntime(t, dir, 1)
				executor = rt.Executor()
				if !executor.hasCertifiedGraphOnlyVertexOwner(rt.graph) {
					t.Fatal("expected a certified GraphOnly Vertex cut")
				}
			}
			executor.WithTombstoneTTL(time.Hour)
			api := executor.Public()
			const floorFreeKey = "floor-free"
			seed := &pb.Vertex{Key: "seed", Value: &pb.Vertex_String_{String_: "original"}}
			if _, err := api.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{seed, {Key: floorFreeKey}}}); err != nil {
				t.Fatal(err)
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := old.Close(); err != nil {
					t.Error(err)
				}
			})
			type selectedCut struct{ relay, origin, revision uint64 }
			selected := func(t *testing.T) selectedCut {
				t.Helper()
				tip, _ := rt.log.LastSeq()
				return selectedCut{tip, requireCommittedOriginSequence(t, executor, rt.NodeID()), rt.GraphStore().CommittedRevision()}
			}
			checkCanceled := func(t *testing.T, apply func(context.Context, context.CancelFunc) error) selectedCut {
				t.Helper()
				before := selected(t)
				views := rt.GraphStore().StorageObservation().GraphReadViews
				requestCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				err := apply(requestCtx, cancel)
				after := selected(t)
				if connect.CodeOf(err) != connect.CodeCanceled || !errors.Is(err, context.Canceled) ||
					after != before ||
					rt.GraphStore().StorageObservation().GraphReadViews != views ||
					executor.pendingLocalMutation != nil || executor.publicationFaultCount != 0 || executor.receiptCommitFaulted {
					t.Fatalf("canceled Vertex write = %v; selected cut %+v -> %+v", err, before, after)
				}
				return before
			}
			checkRetry := func(t *testing.T, before selectedCut, commits uint64) {
				t.Helper()
				want := selectedCut{before.relay + commits, before.origin + commits, before.revision + commits}
				if after := selected(t); after != want {
					t.Fatalf("retry selected %+v, want %+v", after, want)
				}
			}
			checkCanceledAtBatch := func(t *testing.T, op string, apply func(context.Context) error) selectedCut {
				t.Helper()
				return checkCanceled(t, func(ctx context.Context, cancel context.CancelFunc) error {
					executor.WithHotPathMetrics(cancelOnBatch{operation: op, cancel: cancel})
					defer executor.WithHotPathMetrics(noopHotPathMetrics{})
					return apply(ctx)
				})
			}
			for _, tc := range []struct {
				name    string
				items   []*pb.Vertex
				want    []pb.PutOutcome
				commits uint64
			}{
				{"all-skipped Put", []*pb.Vertex{seed}, []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET}, 0},
				{"conditional Put", []*pb.Vertex{seed, {Key: "fresh"}},
					[]pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET, pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE}, 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					request := &pb.PutVerticesRequest{IfAbsent: true, Vertices: tc.items}
					before := checkCanceledAtBatch(t, "PutVertices", func(ctx context.Context) error {
						_, err := api.PutVertices(ctx, request)
						return err
					})
					reply, err := api.PutVertices(ctx, request)
					if err != nil || !slices.Equal(reply.GetOutcomes(), tc.want) {
						t.Fatalf("conditional Put retry = %v/%v", reply, err)
					}
					checkRetry(t, before, tc.commits)
				})
			}
			for _, tc := range []struct {
				name, key string
				ttl       time.Duration
			}{{"causal Delete", seed.GetKey(), time.Hour}, {"floor-free Delete", floorFreeKey, 0}} {
				t.Run(tc.name, func(t *testing.T) {
					executor.WithTombstoneTTL(tc.ttl)
					request := &pb.DeleteVerticesRequest{Keys: []string{tc.key, tc.key}}
					before := checkCanceledAtBatch(t, "DeleteVertices", func(ctx context.Context) error {
						_, err := api.DeleteVertices(ctx, request)
						return err
					})
					reply, err := api.DeleteVertices(ctx, request)
					if err != nil || reply.GetDeleted() != 1 || !slices.Equal(reply.GetExisted(), []bool{true, false}) {
						t.Fatalf("exact Delete retry = %v/%v", reply, err)
					}
					checkRetry(t, before, 1)
				})
			}
			if profile == "GraphOnly" {
				t.Run("after reversible Delete stage", func(t *testing.T) {
					key := keyspace.DataPrefix + "late"
					if _, err := api.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "late"}}); err != nil {
						t.Fatal(err)
					}
					before := checkCanceled(t, func(ctx context.Context, cancel context.CancelFunc) error {
						gate := executor.lockPublicationGate("local_delete", false)
						defer gate.Unlock()
						if err := executor.prepareLocalMutationLocked(); err != nil {
							t.Fatal(err)
						}
						keys := []string{key}
						publication, err := executor.beginLocalVertexPublication(ctx, rt.graph, keys)
						if err != nil {
							t.Fatal(err)
						}
						defer publication.leave()
						if !publication.rollbackFreshVertex {
							t.Fatal("Delete did not qualify for certified staging")
						}
						stamp := executor.clock.Now()
						stage, err := rt.graph.BeginGraphOnlyVertexDelete(ctx, keys, stamp, time.Time{})
						if err != nil {
							t.Fatal(err)
						}
						publication.graph = stage
						if !slices.Equal(stage.Result().Existed(), []bool{true}) {
							t.Fatal("stage did not own the live Vertex")
						}
						cancel()
						op := &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: &pb.DeleteVerticesRequest{Keys: keys}}}
						_, err = executor.deleteStagedLocalVerticesLocked(ctx, stage, op, stamp, time.Time{}, false, publication)
						if publication.attempted {
							t.Fatal("canceled Delete entered the WAL attempt")
						}
						return err
					})
					reply, err := api.DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: "late"})
					if err != nil || !reply.GetExisted() {
						t.Fatalf("after-stage Delete retry = %v/%v", reply, err)
					}
					checkRetry(t, before, 1)
				})
			}
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			row, found, err := rows.GetVertex(old.Snapshot, old.Generation, keyspace.DataPrefix+seed.GetKey())
			if err != nil || !found || row.Value.GetString_() != seed.GetString_() {
				t.Fatalf("old pin after canceled attempts and retries = %v/%t/%v", row.Value, found, err)
			}
		})
	}
}

func TestVertexPutPublishesOneCutThroughTarpStagedApply(t *testing.T) {
	for _, receipt := range []bool{false, true} {
		name := "GraphOnly"
		if receipt {
			name = "Receipt"
		}
		t.Run(name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			cfg := durableRuntimeTestConfig(dir)
			cfg.NamespaceFormat = keyspace.Version
			cfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
				graph.RetainDanglingEdgeHistory()
				return nil
			}
			open := func(fresh bool) *ServingRuntime {
				if receipt {
					runtime, _ := openTarpReceiptTestRuntime(t, dir, cfg, fresh)
					return runtime
				}
				return openDurableD3SnapshotTestRuntime(t, dir, 1)
			}
			rt := open(true)
			rt.tarp.trackSearch = true
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = old.Close() }()

			// Force both preparations and a real ApplyStaged. Distinct keys
			// keep the effective output over the ordinary Apply entry limit.
			paddingKey := func(generation uint64, i uint32) []byte {
				const testFamily = 0xfe
				return binary.BigEndian.AppendUint32(tarpServiceKey(generation, testFamily), i)
			}
			stage := rt.tarp.stage
			preparations := 0
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
				keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				preparations++
				if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
					return err
				}
				for i := range uint32(tarp.MaxWriteBatchEntries) {
					batch.Put(paddingKey(gen, i), []byte{1})
				}
				return nil
			}
			const liveKey, expiredKey = "same", "terminal"
			live := &pb.Vertex{Key: liveKey, Value: &pb.Vertex_String_{String_: "original"}}
			request := &pb.PutVerticesRequest{IfAbsent: true, Vertices: []*pb.Vertex{
				live,
				{Key: liveKey, Value: &pb.Vertex_String_{String_: "skip"}},
				{Key: expiredKey, Expiration: timestamppb.New(time.Now().Add(-time.Hour))},
			}}
			if receipt {
				request.ReceiptContext = publicReceiptContext(t, rt, 0x91, len(request.Vertices))
			}
			response, err := rt.Executor().Public().PutVertices(ctx, request)
			rt.tarp.stage = stage
			want := []pb.PutOutcome{
				pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE,
				pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET,
				pb.PutOutcome_PUT_OUTCOME_EXPIRED,
			}
			if err != nil || !slices.Equal(response.GetOutcomes(), want) || preparations != 2 {
				t.Fatalf("staged Put = %v/%v after %d preparations", response, err, preparations)
			}
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, keyspace.DataPrefix+liveKey); err != nil || found {
				t.Fatalf("prior pin observed the staged Put: %t/%v", found, err)
			}
			check := func(runtime *ServingRuntime) {
				t.Helper()
				if seq := requireCommittedOriginSequence(t, runtime.Executor(), runtime.NodeID()); seq != 1 || runtime.log.Len() != 1 {
					t.Fatalf("Put selected origin %d and %d relay entries", seq, runtime.log.Len())
				}
				if err := runtime.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
					if gen != old.Generation {
						t.Fatalf("staged Apply changed generation from %d to %d", old.Generation, gen)
					}
					stored, found, err := rows.GetVertex(snap, gen, keyspace.DataPrefix+liveKey)
					if err != nil || !found || stored.Value.GetString_() != live.GetString_() {
						t.Fatalf("selected Vertex = %v/%t/%v", stored, found, err)
					}
					floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: keyspace.DataPrefix + expiredKey})
					if err != nil || !found || floor.HLC != runtime.log.RetainedEntries()[0].HLC {
						t.Fatalf("selected expiration barrier = %v/%t/%v", floor, found, err)
					}
					cut, err := readTarpSearchCut(ctx, snap, gen)
					if err != nil || cut.last != 1 {
						t.Fatalf("selected Search journal = %v/%v", cut, err)
					}
					_, err = snap.Get(paddingKey(gen, tarp.MaxWriteBatchEntries-1))
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			check(rt)
			if err := errors.Join(old.Close(), rt.Close()); err != nil {
				t.Fatal(err)
			}
			rt = open(false)
			check(rt)
			if receipt {
				duplicate, err := rt.Executor().Public().PutVertices(ctx, request)
				if err != nil || !proto.Equal(duplicate, response) {
					t.Fatalf("reopened original Receipt = %v/%v, want %v", duplicate, err, response)
				}
				check(rt)
			}
		})
	}
}

func TestGraphFirstVertexWritesUseCommittedCut(t *testing.T) {
	ctx := t.Context()
	rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	payload := func(key, value string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
	}
	const onlyStored, current = "disk-only", "peer-floor"
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: payload(current, "original")}); err != nil {
		t.Fatal(err)
	}
	peer := hlc.NodeID{7}
	peerWall := rt.clock.Now().WallNs + int64(time.Second)
	// Deliberately separate these planning inputs from the GraphCache
	// mirror to prove the public local and peer paths consult Tarp.
	if err := rt.GraphStore().UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, onlyStored, graphstore.Vertex[*pb.Vertex]{Value: payload(onlyStored, "original")}),
			rows.PutVertex(w, gen, current, graphstore.Vertex[*pb.Vertex]{Value: payload(current, "original"), HLC: hlc.Timestamp{WallNs: peerWall + 2, NodeID: peer}}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	out, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: payload(onlyStored, "replacement"), IfAbsent: true})
	if err != nil || out.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET {
		t.Fatalf("conditional Put = %v, %v", out, err)
	}
	if err := s.ApplyMutation(ctx, &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: newHLC(peerWall, peer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: payload(current, "stale")}}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{onlyStored, current} {
		got, err := s.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		if err != nil || got.GetVertex().GetString_() != "original" {
			t.Fatalf("Vertex %q = %v, %v", key, got, err)
		}
	}
	if s.LocalSeq(peer) != 1 {
		t.Fatal("a superseded peer Put did not advance its origin")
	}
	s.WithTombstoneTTL(time.Hour)
	if err := s.ApplyMutation(ctx, &pb.Mutation{
		Origin: peer[:], Seq: 2, Hlc: newHLC(peerWall+1, peer),
		TombstoneExpiration: timestamppb.New(time.Unix(0, peerWall+1).Add(time.Minute)),
		Op:                  &pb.MutationOp{Op: &pb.MutationOp_DeleteVertex{DeleteVertex: &pb.DeleteVertexRequest{Key: current}}},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetVertex(ctx, &pb.GetVertexRequest{Key: current})
	if err != nil || got.GetVertex().GetString_() != "original" || s.LocalSeq(peer) != 2 {
		t.Fatalf("superseded peer Delete altered the Vertex or skipped origin publication: %v, %v", got, err)
	}
	deleted, err := s.DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: []string{onlyStored, onlyStored}})
	if err != nil || deleted.GetDeleted() != 1 || !slices.Equal(deleted.GetExisted(), []bool{true, false}) {
		t.Fatalf("duplicate Delete from the committed cut = %v, %v", deleted, err)
	}
	if _, err := s.GetVertex(ctx, &pb.GetVertexRequest{Key: onlyStored}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("deleted Vertex remains present: %v", err)
	}
}

func TestStagedLocalVertexDeleteRollsBackWhenLogIsClosed(t *testing.T) {
	for _, profile := range []struct {
		name string
		ttl  time.Duration
	}{{"D4", time.Hour}, {"floor-free", 0}} {
		t.Run(profile.name, func(t *testing.T) {
			ctx := t.Context()
			runtime := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
			service := runtime.Executor().WithTombstoneTTL(profile.ttl)
			api := service.Public()
			vertex := &pb.Vertex{Key: "retained", Value: &pb.Vertex_String_{String_: "original"}}
			if _, err := api.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{vertex}}); err != nil {
				t.Fatal(err)
			}
			revision := runtime.GraphStore().CommittedRevision()
			if err := runtime.log.Close(); err != nil {
				t.Fatal(err)
			}
			_, err := api.DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: []string{vertex.Key}})
			if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, mutationlog.ErrClosed) {
				t.Fatalf("Delete with a closed Log = %v", err)
			}
			if service.pendingLocalMutation != nil || service.publicationFaultCount != 0 ||
				runtime.GraphStore().CommittedRevision() != revision {
				t.Fatal("Delete changed Graph publication or retained an unaccepted repair")
			}
			got, err := api.GetVertex(ctx, &pb.GetVertexRequest{Key: vertex.Key})
			if err != nil || !proto.Equal(got.GetVertex(), vertex) {
				t.Fatalf("unchanged Vertex = %v/%v", got, err)
			}
		})
	}
}

func TestGraphFirstVertexPutPreservesAppliedPendingEffect(t *testing.T) {
	ctx := t.Context()
	rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
	stage := rt.tarp.stage
	rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("injected write rejection")}
	}
	const key = "pending"
	peer := hlc.NodeID{7}
	remote := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: newHLC(time.Now().UnixNano(), peer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "peer"}},
		}}},
	}
	if err := s.ApplyMutation(ctx, remote); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("failed publication = %v", err)
	}
	rt.tarp.stage = stage
	if p := s.pendingMutations[peer][1]; p == nil || !p.applied || s.publicationFaultCount != 1 || s.LocalSeq(peer) != 0 {
		t.Fatalf("original peer effect was not retained for repair: %+v faults=%d seq=%d", p, s.publicationFaultCount, s.LocalSeq(peer))
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		if _, found, err := rows.GetVertexMetadata(snap, gen, key); found || err != nil {
			t.Fatalf("pending key in disk cut: found=%t err=%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	out, err := s.PutVertex(ctx, &pb.PutVertexRequest{IfAbsent: true, Vertex: &pb.Vertex{
		Key: key, Value: &pb.Vertex_String_{String_: "local"},
	}})
	if err != nil || out.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET || s.LocalSeq(rt.clock.NodeID()) != 0 {
		t.Fatalf("conditional Put over the pending effect = %v, %v", out, err)
	}
	if err := s.ApplyMutation(ctx, remote); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
	if err != nil || got.GetVertex().GetString_() != "peer" || s.LocalSeq(peer) != 1 || s.publicationFaultCount != 0 {
		t.Fatalf("exact peer repair = %v, %v", got, err)
	}
}

func newStagedGraphFirstVertexRuntime(t testing.TB, dir string) (*ServingRuntime, *Executor) {
	t.Helper()
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	rt, err := OpenGraphDatabase(t.Context(), dir, hlc.NodeID{1}, graph, mutationlog.Options{Capacity: 16}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt, rt.Executor()
}

func TestSparseLocalVerticesOwnDisjointRowsDuringPeerAddRejection(t *testing.T) {
	t.Run("Put and repair", func(t *testing.T) { checkSparseLocalVertexWritesDuringPeerAddRejection(t, true, true, false, 0) })
	t.Run("Put with Disk Search", func(t *testing.T) { checkSparseLocalVertexWritesDuringPeerAddRejection(t, true, true, true, 0) })
	t.Run("D4 Delete", func(t *testing.T) { checkSparseLocalVertexWritesDuringPeerAddRejection(t, false, true, false, 0) })
	t.Run("floor-free Delete", func(t *testing.T) { checkSparseLocalVertexWritesDuringPeerAddRejection(t, false, false, false, 0) })
	t.Run("Put and repair with byte eviction", func(t *testing.T) {
		checkSparseLocalVertexWritesDuringPeerAddRejection(t, true, true, false, tarpstorage.GraphMaxRecordBytes)
	})
}

func checkSparseLocalVertexWritesDuringPeerAddRejection(t *testing.T, put, d4, diskSearch bool, relayBytes uint64) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	open := func() (*ServingRuntime, *Executor) {
		t.Helper()
		db, err := graphstore.Open(ctx, dir, hlc.NodeID{1})
		if err != nil {
			t.Fatal(err)
		}
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
		graphcache.EnableStorageKeyPrefixIndex(graph)
		stage, err := RestoreGraphOnlyStorage(ctx, graph, db)
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		rt, err := NewTarpGraphServingRuntime(ctx, graph, db, mutationlog.Options{Capacity: 16, RetainedStorageByteLimit: relayBytes}, stage, "")
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		if !graph.OmitsPermanentIsolatedVertices() {
			t.Fatal("test requires actual sparse startup")
		}
		executor := rt.Executor()
		if d4 {
			executor.WithTombstoneTTL(time.Hour)
		}
		if diskSearch {
			err := rt.StartDiskSearch(ctx, dir+".search", true, search.SearchAnalysisLimits{},
				func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) })
			if err != nil {
				t.Fatal(err)
			}
		}
		return rt, executor
	}
	vertex := func(key, value string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
	}
	targetBefore, targetAfter := "before", "after"
	if relayBytes != 0 {
		targetBefore, targetAfter = strings.Repeat("a", 26<<20), strings.Repeat("b", 10<<20)
	}
	rt, s := open()
	if _, err := s.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{vertex("target", targetBefore), vertex("repair", "before")}}); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, s = open()
	local := rt.clock.NodeID()
	start := s.LocalSeq(local)
	old, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	edge := graphstore.EdgeKey[string]{Tail: "pending:tail", Head: "pending:head"}
	stage := rt.tarp.stage
	rejectPeer, rejectLocal := true, false
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject independent original WAL")}
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer,
		scope graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := stage(ctx, gen, snap, w, scope, writer); err != nil {
			return err
		}
		if rejectLocal && slices.Contains(scope.Vertices, "repair") ||
			rejectPeer && slices.Contains(scope.Edges, graphcache.EdgeKey[string](edge)) {
			return rejected
		}
		return nil
	}
	peer, contribution := hlc.NodeID{0x74}, graphcache.ContribID{9}
	add := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs, peer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: edge.Tail, Head: edge.Head, Weight: 4}, ContribId: contribution[:],
		}}}}
	if err := s.ApplyMutation(ctx, add); connect.CodeOf(err) != connect.CodeUnavailable || s.LocalSeq(peer) != 0 || s.publicationFaultCount != 1 {
		t.Fatalf("peer Add did not leave exactly one applied publication fault: %v", err)
	}
	if pending := s.pendingMutations[peer][1]; pending == nil || !pending.applied {
		t.Fatalf("peer Add is not held for exact repair: %+v", pending)
	}
	apply := func(key string, wantErr connect.Code) {
		t.Helper()
		if put {
			value := "after"
			if key == "target" {
				value = targetAfter
			}
			reply, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex(key, value)})
			if wantErr != 0 {
				if connect.CodeOf(err) != wantErr {
					t.Fatalf("rejected local Put %q = %v/%v", key, reply, err)
				}
			} else if err != nil || reply.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("disjoint local Put %q = %v/%v", key, reply, err)
			}
			return
		}
		reply, err := s.DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: []string{key, key}})
		if wantErr != 0 {
			if connect.CodeOf(err) != wantErr {
				t.Fatalf("rejected local Delete %q = %v/%v", key, reply, err)
			}
		} else if err != nil || reply.GetDeleted() != 1 || !slices.Equal(reply.GetExisted(), []bool{true, false}) {
			t.Fatalf("disjoint local Delete %q = %v/%v", key, reply, err)
		}
	}
	checkRows := func(view *graphstore.ReadView, selected int, selectedPeer bool) {
		t.Helper()
		for i, key := range []string{"target", "repair"} {
			value, present, err := rows.GetVertex(view.Snapshot, view.Generation, key)
			wantPresent, wantValue := true, "before"
			if i < selected {
				wantPresent, wantValue = put, "after"
			}
			if key == "target" {
				if i < selected {
					wantValue = targetAfter
				} else {
					wantValue = targetBefore
				}
			}
			if err != nil || present != wantPresent || present && value.Value.GetString_() != wantValue {
				t.Fatalf("Vertex %q after %d local selections = %t/%v, length %d", key, selected, present, err, len(value.Value.GetString_()))
			}
			floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key})
			if err != nil || found != (d4 && !put && i < selected) || found && floor.Expiration.IsZero() {
				t.Fatalf("D4 floor %q after %d local selections = %+v/%t/%v", key, selected, floor, found, err)
			}
		}
		if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, edge); err != nil || found != selectedPeer {
			t.Fatalf("pending peer Edge leaked across local scoped WAL: %t/%v", found, err)
		}
		for _, key := range []string{edge.Tail, edge.Head} {
			if _, found, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, key); err != nil || found != selectedPeer {
				t.Fatalf("pending peer endpoint %q leaked across local scoped WAL: %t/%v", key, found, err)
			}
		}
	}
	checkActive := func(selected int, selectedPeer bool) {
		t.Helper()
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			checkRows(view, selected, selectedPeer)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkActive(0, false)
	apply("target", 0)
	checkActive(1, false)
	if relayBytes != 0 {
		cut := readTestRelayRetention(t, rt)
		if cut.cut.first != start+1 || cut.cut.last != start+1 || assertPublishedRelayStorageBytes(t, rt) > relayBytes {
			t.Fatalf("disjoint local publication did not evict the oversized combined suffix: %+v", cut)
		}
		if _, err := old.Snapshot.Get(tarpEntryKey(old.Generation, start)); err != nil {
			t.Fatalf("disjoint local publication invalidated the older relay pin: %v", err)
		}
	}
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex(edge.Tail, "must wait")}); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("overlapping Vertex Put did not defer: %v", err)
	}
	if _, err := s.DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: edge.Head}); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("overlapping Vertex Delete did not defer: %v", err)
	}
	committed := 1
	var originalFrame []byte
	if !diskSearch {
		rejectLocal = true
		apply("repair", connect.CodeUnavailable)
		pending := s.pendingLocalMutation
		if pending == nil || !pending.applied || s.publicationFaultCount != 2 {
			t.Fatalf("local rejection failed to retain original scoped effect: %+v", pending)
		}
		switch effect := pending.walOp.(type) {
		case *graphPutEffectEnvelope:
			if effect.ownedVertices == nil {
				t.Fatal("Put retry lost exact live ownership")
			}
		case *graphDeleteEffectEnvelope:
			if d4 && (effect.ownedVertices == nil || effect.ownedVertices.absence == nil) || !d4 && effect.vertexAbsence == nil {
				t.Fatal("Delete retry lost exact absence ownership")
			}
		default:
			t.Fatalf("unexpected pending WAL %T", effect)
		}
		originalFrame, err = encodeRelayRecord(pending.walOp, 0)
		if err != nil {
			t.Fatal(err)
		}
		checkActive(1, false)
		rejectLocal = false
		if _, err := s.PutVertices(ctx, &pb.PutVerticesRequest{}); err != nil {
			t.Fatalf("retry original local owner while peer remains pending: %v", err)
		}
		committed++
		checkActive(committed, false)
	}
	if s.LocalSeq(peer) != 0 || s.LocalSeq(local) != start+uint64(committed) || s.publicationFaultCount != 1 {
		t.Fatal("disjoint local scope changed the peer frontier or lost an original local position")
	}
	rejectPeer = false
	if err := s.ApplyMutation(ctx, add); err != nil || s.LocalSeq(peer) != 1 || s.publicationFaultCount != 0 {
		t.Fatalf("original pending peer did not repair separately: %v", err)
	}
	checkActive(committed, true)
	checkRows(old, 0, false)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	wantCount := 4
	if !put {
		wantCount -= committed
	}
	if rt.graph.VertexCount() != wantCount {
		t.Fatalf("applied count = %d, want %d", rt.graph.VertexCount(), wantCount)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, s = open()
	checkActive(committed, true)
	if rt.graph.VertexCount() != wantCount || s.LocalSeq(peer) != 1 || s.LocalSeq(local) != start+uint64(committed) {
		t.Fatal("reopen changed the physical census or either exact origin")
	}
	if originalFrame != nil {
		var matched bool
		if err := rt.log.VisitRetained(func(entry mutationlog.Entry) error {
			mutation, ok := graphMutationFromLog(entry.Op)
			if ok && hlc.NodeID(mutation.GetOrigin()) == local && mutation.GetSeq() == start+uint64(committed) {
				frame, err := encodeRelayRecord(entry.Op, 0)
				if err != nil || !bytes.Equal(frame, originalFrame) {
					t.Fatalf("reopened WAL changed original local acceptance: %v", err)
				}
				matched = true
			}
			return nil
		}); err != nil || !matched {
			t.Fatalf("missing original local acceptance after reopen: %v", err)
		}
	}
}

type queuedFloorFreeDeleteMetrics struct {
	noopHotPathMetrics
	started chan struct{}
}

func (m queuedFloorFreeDeleteMetrics) OnBatch(op string, _ int) {
	if op == "DeleteVertices" {
		close(m.started)
	}
}

func TestFloorFreeVertexDeleteCanceledBeforePublicationAdmission(t *testing.T) {
	runtime, executor := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	ctx := t.Context()
	const key = "seed"
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}); err != nil {
		t.Fatal(err)
	}
	seq := executor.LocalSeq(runtime.clock.NodeID())
	before := executor.log.Len()
	started := make(chan struct{})
	executor.WithHotPathMetrics(queuedFloorFreeDeleteMetrics{started: started})
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan error, 1)
	executor.replicationCutMu.Lock()
	go func() {
		_, err := executor.DeleteVertex(request, &pb.DeleteVertexRequest{Key: key})
		result <- err
	}()
	// The operation has passed its initial context check, but cannot claim
	// the publication cut until we release it.
	<-started
	cancel()
	executor.replicationCutMu.Unlock()
	if err := <-result; connect.CodeOf(err) != connect.CodeCanceled {
		t.Errorf("queued Delete = %v, want Canceled", err)
	}
	if after := executor.LocalSeq(runtime.clock.NodeID()); after != seq || executor.log.Len() != before {
		t.Errorf("canceled Delete advanced origin or relay: origin %d -> %d, relay %d -> %d", seq, after, before, executor.log.Len())
	}
	if got, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); err != nil || got.GetVertex().GetKey() != key {
		t.Errorf("Vertex after canceled Delete = %v/%v", got, err)
	}
}

func TestPendingLocalNoD4VertexDeleteKeepsPeerPutInRelayOrder(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	open := func() (*ServingRuntime, *Executor) {
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
		graph.RetainDanglingEdgeHistory()
		return openTarpTestGraph(t, dir, 16, hlc.NodeID{1}, graph)
	}
	rt, initial := open()
	const key = "same-key"
	put := func(value string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
	}
	if _, err := initial.PutVertex(ctx, &pb.PutVertexRequest{Vertex: put("seed")}); err != nil {
		t.Fatal(err)
	}
	stage := rt.tarp.stage
	rejected := errors.New("definite pre-publication Delete rejection")
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: rejected}
	}
	if _, err := initial.DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: key}); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("injected Delete = %v", err)
	}
	pending := initial.pendingLocalMutation
	if pending == nil || pending.mutation.GetTombstoneExpiration() != nil {
		t.Fatalf("no-D4 Delete was not retained: %+v", pending)
	}
	effect := pending.walOp.(*graphDeleteEffectEnvelope)
	if effect.vertexAbsence == nil {
		t.Fatal("staged Delete did not retain its scoped absence")
	}
	if _, err := initial.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "blocked-retry"}}); connect.CodeOf(err) != connect.CodeUnavailable ||
		initial.pendingLocalMutation != pending || initial.LocalSeq(rt.clock.NodeID()) != 1 {
		t.Fatalf("repeated original WAL rejection changed pending ownership: %v", err)
	}
	rt.tarp.stage = stage
	peer := hlc.NodeID{3}
	remotePut := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: newHLC(pending.mutation.GetHlc().GetWallNs()+1, peer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: put("peer")}}},
	}
	if err := initial.ApplyMutation(ctx, remotePut); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("overlapping peer Put = %v, want Unavailable before application", err)
	}
	if queued := initial.pendingMutations[peer][1]; queued == nil || queued.applied || initial.LocalSeq(peer) != 0 {
		t.Fatalf("overlapping peer Put changed its applied/durable state: %+v", queued)
	}
	if _, found := rt.graph.GetVertex(key); found {
		t.Fatal("overlapping peer Put changed the applied Delete")
	}
	deletingPeer := hlc.NodeID{5}
	remoteDelete := &pb.Mutation{
		Origin: deletingPeer[:], Seq: 1, Hlc: newHLC(remotePut.GetHlc().GetWallNs(), deletingPeer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteVertex{DeleteVertex: &pb.DeleteVertexRequest{Key: key}}},
	}
	if err := initial.ApplyMutation(ctx, remoteDelete); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("overlapping peer Delete = %v, want Unavailable until the owned preimage selects", err)
	}
	if queued := initial.pendingMutations[deletingPeer][1]; queued == nil || queued.applied || initial.LocalSeq(deletingPeer) != 0 {
		t.Fatalf("overlapping peer Delete advanced its applied/durable state: %+v", queued)
	}
	edgeAddPeer, edgePutPeer, protectedPeer := hlc.NodeID{6}, hlc.NodeID{7}, hlc.NodeID{8}
	add := func(origin hlc.NodeID, head string, protected bool) *pb.Mutation {
		id := graphcache.ContribID{origin[0]}
		return &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: newHLC(remotePut.GetHlc().GetWallNs(), origin),
			Op: &pb.MutationOp{NoEndpointCreation: protected, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
				Edge: &pb.Edge{Tail: key, Head: head, Weight: 2}, ContribId: id[:],
			}}}}
	}
	implicitAdd := add(edgeAddPeer, "implicit-add", false)
	implicitPut := &pb.Mutation{Origin: edgePutPeer[:], Seq: 1, Hlc: newHLC(remotePut.GetHlc().GetWallNs(), edgePutPeer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{
			Edge: &pb.Edge{Tail: "implicit-put", Head: key, Weight: 3},
		}}}}
	for _, mutation := range []*pb.Mutation{implicitAdd, implicitPut} {
		origin := hlc.NodeID(mutation.GetOrigin())
		if err := initial.ApplyMutation(ctx, mutation); connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("implicit mutation from %x = %v, want Unavailable", origin, err)
		}
		if queued := initial.pendingMutations[origin][1]; queued == nil || queued.applied || initial.LocalSeq(origin) != 0 {
			t.Fatalf("implicit mutation changed the owned absence: %+v", queued)
		}
	}
	if err := initial.ApplyMutation(ctx, add(protectedPeer, "protected", true)); err != nil || initial.LocalSeq(protectedPeer) != 1 {
		t.Fatalf("endpoint-preserving Add could not publish: %v", err)
	}
	if _, found := rt.graph.GetVertex(key); found {
		t.Fatal("Edge publication revived the applied absence")
	}
	other := hlc.NodeID{4}
	disjoint := &pb.Mutation{
		Origin: other[:], Seq: 1, Hlc: newHLC(remotePut.GetHlc().GetWallNs(), other),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "disjoint"}}}},
	}
	if err := initial.ApplyMutation(ctx, disjoint); err != nil || initial.LocalSeq(other) != 1 || initial.pendingLocalMutation != pending {
		t.Fatalf("disjoint peer Put interrupted the original owner: %v", err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		stored, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
		if err != nil || !found || stored.Value.GetString_() != "seed" {
			t.Fatalf("unrelated append advanced the pending physical Delete: %+v/%t/%v", stored, found, err)
		}
		protected := graphstore.EdgeKey[string]{Tail: key, Head: "protected"}
		if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, protected); err != nil || !found {
			t.Fatalf("protected Add did not select its own Edge: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := initial.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "independent"}}); err != nil {
		t.Fatalf("local exact repair: %v", err)
	}
	if pending := initial.pendingLocalMutation; pending != nil || initial.LocalSeq(peer) != 0 {
		t.Fatalf("original Delete repair did not clear its own pending state: %+v", pending)
	}
	if _, err := initial.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("original Delete did not select physical absence: %v", err)
	}
	if err := initial.ApplyMutation(ctx, remoteDelete); err != nil || initial.LocalSeq(deletingPeer) != 1 {
		t.Fatalf("peer Delete after original Delete selected = %v", err)
	}
	if err := initial.ApplyMutation(ctx, remotePut); err != nil || initial.LocalSeq(peer) != 1 {
		t.Fatalf("peer Put after original Delete selected = %v", err)
	}
	for _, mutation := range []*pb.Mutation{implicitAdd, implicitPut} {
		if err := initial.ApplyMutation(ctx, mutation); err != nil {
			t.Fatalf("implicit Edge retry after original Delete selected = %v", err)
		}
	}
	followerGraph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	followerGraph.RetainDanglingEdgeHistory()
	_, follower := openTarpTestGraph(t, t.TempDir(), 16, hlc.NodeID{9}, followerGraph)
	var relayOrder []string
	if err := rt.log.VisitRetained(func(entry mutationlog.Entry) error {
		mutation, ok := graphMutationFromLog(entry.Op)
		if !ok {
			t.Fatalf("missing relay mutation at position %d", entry.Seq)
		}
		if mutation.GetOp().GetDeleteVertices() != nil {
			relayOrder = append(relayOrder, "delete")
		} else if mutation.GetOrigin()[0] == deletingPeer[0] {
			relayOrder = append(relayOrder, "peer delete")
		} else if mutation.GetOrigin()[0] == peer[0] {
			relayOrder = append(relayOrder, "peer")
		}
		return follower.ApplyMutation(ctx, mutation)
	}); err != nil {
		t.Fatalf("ordered follower replay: %v", err)
	}
	if !slices.Equal(relayOrder, []string{"delete", "peer delete", "peer"}) {
		t.Fatalf("relay overlap order = %v", relayOrder)
	}
	if found, err := follower.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); err != nil || found.GetVertex().GetString_() != "peer" {
		t.Fatalf("follower's relayed result = %v/%v", found, err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	_, reopened := open()
	if found, err := reopened.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); err != nil || found.GetVertex().GetString_() != "peer" || reopened.LocalSeq(peer) != 1 {
		t.Fatalf("reopened graph did not match the relayed result: %v/%v", found, err)
	}
}

func TestStagedGraphFirstVertexRepairWithNewerPendingPeer(t *testing.T) {
	t.Run("LocalRepairsFirst", func(t *testing.T) { checkExactVertexPutRepair(t, false, time.Time{}, false, false) })
	t.Run("PeerRepairsFirst", func(t *testing.T) { checkExactVertexPutRepair(t, true, time.Time{}, false, false) })
	t.Run("BatchLocalRepairsFirst", func(t *testing.T) { checkExactVertexPutRepair(t, false, time.Time{}, false, true) })
	t.Run("BatchPeerRepairsFirst", func(t *testing.T) { checkExactVertexPutRepair(t, true, time.Time{}, false, true) })
	for _, peerFirst := range []bool{false, true} {
		name := "ElapsedLocalRepairsFirst"
		if peerFirst {
			name = "ElapsedPeerRepairsFirst"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkExactVertexPutRepair(t, peerFirst, time.Now().Add(time.Second+789*time.Nanosecond), false, false)
			})
		})
	}
	for _, peerFirst := range []bool{false, true} {
		name := "FinitePeerLocalRepairsFirst"
		if peerFirst {
			name = "FinitePeerRepairsFirst"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkExactVertexPutRepair(t, peerFirst, time.Time{}, true, false)
			})
		})
	}
}

func checkExactVertexPutRepair(t *testing.T, peerFirst bool, deadline time.Time, finitePeer, batch bool) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	rt, s := newStagedGraphFirstVertexRuntime(t, dir)
	stage := rt.tarp.stage
	fail := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("injected write rejection")}
	var approval *localVertexWALApproval
	var original mutationlog.MutationOp
	var repaired, peerCanCommit bool
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		local, ok := writer.(*localVertexWALWriter)
		if !ok {
			if peerCanCommit {
				return nil
			}
			return fail
		}
		if local.repairing() {
			if local.approval != approval || !local.matches(original) {
				t.Fatal("repair lacks the original Graph/Search approval")
			}
			copy := *original.(*graphPutEffectEnvelope)
			if local.matches(&copy) {
				t.Fatal("a separate write borrowed the original approval")
			}
			repaired = true
			return nil
		}
		if original != nil {
			t.Fatal("a retry re-ran the original admission")
		}
		original = local.effect
		return fail
	}
	const key, otherKey = "item", "independent"
	local := &pb.PutVertexRequest{IfAbsent: true, Vertex: &pb.Vertex{
		Key: key, Value: &pb.Vertex_String_{String_: "local"},
	}}
	if !deadline.IsZero() {
		local.Vertex.Expiration = timestamppb.New(deadline)
	}
	var err error
	if batch {
		initial := &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "earlier duplicate"}}
		other := &pb.Vertex{Key: otherKey, Value: &pb.Vertex_String_{String_: "independent value"}}
		_, err = s.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{initial, other, local.Vertex}})
		initial.Value = &pb.Vertex_String_{String_: "caller changed earlier slot"}
		other.Value = &pb.Vertex_String_{String_: "caller changed independent slot"}
	} else {
		_, err = s.PutVertex(ctx, local)
	}
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("failed local publication = %v", err)
	}
	pending := s.pendingLocalMutation
	if pending == nil || pending.walOp != original || pending.vertexApproval == nil || pending.vertexApproval.effect != original {
		t.Fatal("definite failure did not retain the original operation")
	}
	approval = pending.vertexApproval
	if approval.diskApproved {
		t.Fatal("an attempt without Disk Search supplied approval")
	}
	if batch {
		owner := ownedVertexEffect(pending.walOp)
		if owner == nil || len(owner.items) != 2 || owner.items[0].key != key || owner.items[0].vertex.GetString_() != "local" ||
			owner.items[1].key != otherKey || owner.items[1].vertex.GetString_() != "independent value" {
			t.Fatalf("definite failure did not retain the exact batch postimages: %+v", owner)
		}
		entries := pending.mutation.GetOp().GetReplicatedPutVertices().GetEntries()
		if len(entries) != 3 || entries[0].GetLive().GetString_() != "earlier duplicate" {
			t.Fatal("in-memory WAL lost the original duplicate request slot")
		}
	}
	local.Vertex.Value = &pb.Vertex_String_{String_: "caller changed"}
	if !deadline.IsZero() {
		local.Vertex.Expiration = timestamppb.New(deadline.Add(time.Hour))
	}
	if got, found := rt.graph.GetVertex(key); !found || got.GetString_() != "local" {
		t.Fatalf("caller changed the pending Vertex: %v/%t", got, found)
	}
	origin := rt.clock.NodeID()
	peer := hlc.NodeID{7}
	remote := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: newHLC(pending.mutation.GetHlc().GetWallNs(), peer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "peer"}},
		}}},
	}
	// The complete HLC, including the NodeID tie-breaker, decides which
	// publication can skip a newer selected row.
	remote.Hlc.Logical = pending.mutation.Hlc.GetLogical()
	var peerDeadline time.Time
	if finitePeer {
		peerDeadline = time.Now().Add(time.Second + 456*time.Nanosecond)
		remote.GetOp().GetPutVertex().Vertex.Expiration = timestamppb.New(peerDeadline)
	}
	if err := s.ApplyMutation(ctx, remote); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("failed peer publication = %v", err)
	}
	peerPending := s.pendingMutations[peer][1]
	if peerPending == nil {
		t.Fatal("the peer Put was not queued")
	}
	if peerPut, ok := peerPending.walOp.(*graphPutEffectEnvelope); !ok || peerPut.ownedVertices == nil || len(peerPut.ownedVertices.items) != 1 ||
		!peerPut.ownedVertices.items[0].expiration.Equal(peerDeadline) {
		t.Fatal("the newer pending peer Put did not keep its own accepted postimage")
	}
	deleter := hlc.NodeID{8}
	deleteStamp := newHLC(remote.Hlc.GetWallNs()+1, deleter)
	del := &pb.Mutation{Origin: deleter[:], Seq: 1, Hlc: deleteStamp, Op: &pb.MutationOp{
		Op: &pb.MutationOp_DeleteVertex{DeleteVertex: &pb.DeleteVertexRequest{Key: key}},
	}}
	if err := s.ApplyMutation(ctx, del); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("unsupported overlapping Delete = %v, want Unavailable", err)
	}
	if queued := s.pendingMutations[deleter][1]; queued == nil || queued.applied || s.LocalSeq(deleter) != 0 {
		t.Fatalf("unsupported Delete changed graph or origin = %+v", queued)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	checkCut := func(wantValue string, wantLocal, wantPeer uint64) {
		t.Helper()
		if s.LocalSeq(origin) != wantLocal || s.LocalSeq(peer) != wantPeer {
			t.Fatalf("in-memory origins = %d/%d, want %d/%d", s.LocalSeq(origin), s.LocalSeq(peer), wantLocal, wantPeer)
		}
		if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			stored, found, err := rows.GetVertex(snap, gen, key)
			var wantDeadline time.Time
			if wantValue == "local" {
				wantDeadline = deadline
			} else if wantValue == "peer" {
				wantDeadline = peerDeadline
			}
			if err != nil || found != (wantValue != "") ||
				found && (stored.Value.GetString_() != wantValue || !stored.Expiration.Equal(wantDeadline)) {
				t.Fatalf("committed Vertex = %q/%t/%v deadline %v, want %q deadline %v",
					stored.Value.GetString_(), found, err, stored.Expiration, wantValue, wantDeadline)
			}
			if found {
				wantStamp := hlcFromProto(pending.mutation.Hlc)
				if wantValue == "peer" {
					wantStamp = hlcFromProto(remote.Hlc)
				}
				if stored.HLC != wantStamp {
					t.Fatalf("committed timestamp = %+v, want %+v", stored.HLC, wantStamp)
				}
			}
			if batch {
				other, present, err := rows.GetVertex(snap, gen, otherKey)
				if err != nil || present != (wantLocal == 1) || present &&
					(other.Value.GetString_() != "independent value" || other.HLC != hlcFromProto(pending.mutation.Hlc)) {
					t.Fatalf("independent Vertex after local seq %d = %+v/%t/%v", wantLocal, other, present, err)
				}
			}
			for _, origin := range []struct {
				id   hlc.NodeID
				want uint64
			}{{origin, wantLocal}, {peer, wantPeer}} {
				raw, err := snap.Get(tarpOriginKey(gen, origin.id))
				if origin.want == 0 && errors.Is(err, tarp.ErrNotFound) {
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				state, err := readTarpOrigin(raw, origin.id)
				if err != nil || state.LastSeq != origin.want {
					t.Fatalf("durable origin %x = %d/%v, want %d", origin.id, state.LastSeq, err, origin.want)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkCut("", 0, 0)
	if !deadline.IsZero() {
		time.Sleep(time.Until(deadline))
		if now := time.Now(); !now.Equal(deadline) {
			t.Fatalf("repair clock = %v, want exact deadline %v", now, deadline)
		}
	}

	if peerFirst {
		if finitePeer {
			time.Sleep(time.Until(peerDeadline))
		}
		peerCanCommit = true
		if err := s.ApplyMutation(ctx, remote); err != nil {
			t.Fatal(err)
		}
		checkCut("peer", 0, 1)
	}
	if finitePeer && peerFirst {
		// The peer is already expired. Repair the older WAL without
		// submitting a fresh conditional Put that could now succeed.
		err := func() error {
			gate := s.lockPublicationGate("test_vertex_repair", false)
			defer gate.Unlock()
			return s.prepareLocalMutationLocked()
		}()
		if err != nil || !repaired {
			t.Fatalf("older owner repair = %v, repaired=%t", err, repaired)
		}
	} else {
		out, err := s.PutVertex(ctx, local)
		if err != nil || out.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET || !repaired {
			t.Fatalf("retry = %v, %v, repaired=%t", out, err, repaired)
		}
	}
	if s.pendingLocalMutation != nil {
		t.Fatal("local repair remained pending")
	}
	if peerFirst {
		checkCut("peer", 1, 1)
	} else {
		checkCut("local", 1, 0)
		if s.publicationFaultCount != 1 {
			t.Fatal("local repair cleared the peer's pending fault")
		}
		if applied, found := rt.graph.GetVertex(key); !found || applied.GetString_() != "peer" {
			t.Fatalf("local repair released the newer pending payload: %v/%t", applied, found)
		}
		if finitePeer {
			time.Sleep(time.Until(peerDeadline))
		}
		peerCanCommit = true
		if err := s.ApplyMutation(ctx, remote); err != nil {
			t.Fatal(err)
		}
		checkCut("peer", 1, 1)
	}
	if s.publicationFaultCount != 0 {
		t.Fatalf("finished repairs left %d publication faults", s.publicationFaultCount)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, reopened := newStagedGraphFirstVertexRuntime(t, dir)
	if reopened.LocalSeq(origin) != 1 || reopened.LocalSeq(peer) != 1 {
		t.Fatalf("reopened origins = %d/%d", reopened.LocalSeq(origin), reopened.LocalSeq(peer))
	}
	if batch {
		other, err := reopened.GetVertex(ctx, &pb.GetVertexRequest{Key: otherKey})
		if err != nil || other.GetVertex().GetString_() != "independent value" {
			t.Fatalf("reopened independent Vertex = %v/%v", other, err)
		}
		raw, err := encodeRelayRecord(pending.walOp, 0)
		if err != nil {
			t.Fatal(err)
		}
		matched := false
		if err := rt.log.VisitRetained(func(entry mutationlog.Entry) error {
			if m, ok := graphMutationFromLog(entry.Op); ok && hlc.NodeID(m.GetOrigin()) == origin && m.GetSeq() == 1 {
				storedRaw, err := encodeRelayRecord(entry.Op, 0)
				if err != nil || !bytes.Equal(storedRaw, raw) {
					t.Fatalf("reopened batch relay changed the original slots: %v", err)
				}
				matched = true
			}
			return nil
		}); err != nil || !matched {
			t.Fatalf("reopened batch relay = %t/%v", matched, err)
		}
	}
	stored, err := reopened.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
	if !finitePeer {
		if err != nil || stored.GetVertex().GetString_() != "peer" {
			t.Fatalf("reopened Vertex = %v/%v", stored, err)
		}
		return
	}
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("reopened elapsed peer Vertex = %v/%v", stored, err)
	}
	if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key})
		if err != nil || !found || floor.HLC != hlcFromProto(remote.Hlc) || !floor.Expiration.IsZero() {
			t.Fatalf("reclamation changed the peer's original HLC: %+v/%t/%v", floor, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestElapsedAcceptedVertexPutRepairReopensWithOriginalFloor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		dir := t.TempDir()
		rt, executor := newStagedGraphFirstVertexRuntime(t, dir)
		const key = "expires"
		deadline := time.Now().Add(time.Second + 789*time.Nanosecond)
		if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: key, Value: &pb.Vertex_String_{String_: "older committed"},
			Expiration: timestamppb.New(deadline.Add(time.Hour)),
		}}); err != nil {
			t.Fatal(err)
		}
		oldRelayBytes := assertPublishedRelayStorageBytes(t, rt)
		stage := rt.tarp.stage
		rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject accepted live Put")}
		rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
			keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
		) error {
			if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
				return err
			}
			return rejected
		}
		put := &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: key, Value: &pb.Vertex_String_{String_: "accepted live"}, Expiration: timestamppb.New(deadline),
		}}
		_, err := executor.PutVertex(ctx, put)
		rt.tarp.stage = stage
		if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, rejected) {
			t.Fatalf("initial rejected Put = %v", err)
		}
		pending := executor.pendingLocalMutation
		if pending == nil {
			t.Fatal("the original accepted Put was not retained")
		}
		if got := assertPublishedRelayStorageBytes(t, rt); got != oldRelayBytes {
			t.Fatalf("pending original changed committed relay charge from %d to %d", oldRelayBytes, got)
		}
		effect, ok := pending.walOp.(*graphPutEffectEnvelope)
		if !ok || effect.ownedVertices == nil || !effect.ownedVertices.items[0].expiration.Equal(deadline) {
			t.Fatalf("the pending Put lost its absolute deadline: %+v", pending.walOp)
		}
		stamp := hlcFromProto(effect.Mutation.GetHlc())
		origin := rt.clock.NodeID()
		time.Sleep(time.Until(deadline))
		if !time.Now().Equal(deadline) {
			t.Fatal("test did not reach the original deadline exactly")
		}
		peer := hlc.NodeID{8}
		finitePeer := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: newHLC(deadline.UnixNano(), peer), Op: &pb.MutationOp{
			Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
				Key: key, Expiration: timestamppb.New(deadline),
			}}},
		}}
		if err := executor.ApplyMutation(ctx, finitePeer); connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, graphcache.ErrReplicatedVertexPutExpired) {
			t.Fatalf("elapsed finite peer intent = %v, want deferred before producing a barrier", err)
		}
		if queued := executor.pendingMutations[peer][1]; queued == nil || queued.applied || executor.LocalSeq(peer) != 0 {
			t.Fatalf("finite peer intent changed graph or frontier: %+v", queued)
		}
		if err := func() error {
			gate := executor.lockPublicationGate("test_vertex_repair", false)
			defer gate.Unlock()
			return executor.prepareLocalMutationLocked()
		}(); err != nil || executor.LocalSeq(origin) != 2 || executor.publicationFaultCount != 0 {
			t.Fatalf("elapsed owner repair = %v, seq=%d, faults=%d", err, executor.LocalSeq(origin), executor.publicationFaultCount)
		}
		repairedRelayBytes := assertPublishedRelayStorageBytes(t, rt)
		if repairedRelayBytes <= oldRelayBytes {
			t.Fatalf("repair charged %d bytes, want more than prior %d", repairedRelayBytes, oldRelayBytes)
		}
		rows, err := graphstorage.Rows()
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			stored, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
			if err != nil || !found || !stored.Expiration.Equal(deadline) || stored.HLC != stamp || stored.Value.GetString_() != "accepted live" {
				t.Fatalf("repair changed the accepted physical postimage: %+v/%t/%v", stored, found, err)
			}
			if _, visible, err := rows.VertexAt(view.Rows(), key, deadline); err != nil || visible {
				t.Fatalf("Vertex visibility at exact deadline = %t/%v", visible, err)
			}
			if _, visible, err := rows.VertexAt(view.Rows(), key, deadline.Add(-time.Nanosecond)); err != nil || !visible {
				t.Fatalf("Vertex visibility just before deadline = %t/%v", visible, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := rt.Close(); err != nil {
			t.Fatal(err)
		}

		rt, executor = newStagedGraphFirstVertexRuntime(t, dir)
		if executor.LocalSeq(origin) != 2 {
			t.Fatal("recovery lost the accepted Put's origin position")
		}
		if got := assertPublishedRelayStorageBytes(t, rt); got != repairedRelayBytes {
			t.Fatalf("reopen charged %d bytes, want exact repaired %d", got, repairedRelayBytes)
		}
		stale := hlc.NodeID{9}
		old := &pb.Mutation{Origin: stale[:], Seq: 1, Hlc: newHLC(stamp.WallNs-1, stale), Op: &pb.MutationOp{
			Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}},
		}}
		if err := executor.ApplyMutation(ctx, old); err != nil {
			t.Fatal(err)
		}
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			if _, found, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, key); err != nil || found {
				t.Fatalf("startup expiry left or resurrected the Vertex: %t/%v", found, err)
			}
			floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key})
			if err != nil || !found || floor.HLC != stamp || !floor.Expiration.IsZero() {
				t.Fatalf("startup expiry did not retain the original HLC: %+v/%t/%v", floor, found, err)
			}
			watermark, err := graphstore.VertexExpiryWatermark(ctx, view.Snapshot, view.Generation)
			if err != nil || !watermark.Equal(deadline) {
				t.Fatalf("expiry watermark = %v/%v, want %v", watermark, err, deadline)
			}
			if _, visible, err := rows.VertexAt(view.Rows(), key, deadline.Add(-time.Nanosecond)); err != nil || visible {
				t.Fatalf("earlier wall reading resurrected a reclaimed Vertex: %t/%v", visible, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// The recovered expiry barrier still owns one causal slot. A local
		// batch cannot add a second identity or partially update the first.
		rt.graph.SetCausalMetadataLimits(graphcache.CausalMetadataLimits{MaxVertexEntries: 1})
		const extra = "additional"
		replacement := &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "after expiry"}}
		_, err = executor.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{replacement, {Key: extra}}})
		var capacity *graphcache.CausalMetadataCapacityError
		if connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.As(err, &capacity) ||
			capacity.Current != 1 || capacity.Requested != 1 || executor.LocalSeq(origin) != 2 {
			t.Fatalf("admission over the recovered barrier = %v, seq=%d", err, executor.LocalSeq(origin))
		}
		if _, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("rejected batch changed the expired Vertex: %v", err)
		}
		out, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: replacement})
		if err != nil || out.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE || executor.LocalSeq(origin) != 3 {
			t.Fatalf("reuse of the recovered causal slot = %v/%v, seq=%d", out, err, executor.LocalSeq(origin))
		}
		if got := rt.graph.CausalMetadataStats(); got.VertexEntries != 1 || got.VertexRejected != 1 {
			t.Fatalf("usage after reusing the recovered causal slot = %+v", got)
		}
	})
}

func TestLocalVertexPutRetainsExactAcceptedSlotsForRepair(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		dir := t.TempDir()
		rt, executor := newStagedGraphFirstVertexRuntime(t, dir)
		if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "occupied"}}); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(time.Second)
		live := &pb.Vertex{Key: "repeated", Value: &pb.Vertex_Bytes{Bytes: []byte("accepted")}, Expiration: timestamppb.New(deadline)}
		request := &pb.PutVerticesRequest{IfAbsent: true, Vertices: []*pb.Vertex{
			{Key: "occupied"},
			{Key: "repeated", Expiration: timestamppb.New(time.Now().Add(-time.Second))},
			live,
			{Key: "repeated", Value: &pb.Vertex_String_{String_: "skipped"}},
		}}
		stage := rt.tarp.stage
		refusal := errors.New("definite write refusal")
		rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
			keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
		) error {
			if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
				return err
			}
			return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: refusal}
		}
		response, err := executor.PutVertices(ctx, request)
		rt.tarp.stage = stage
		if response != nil || !errors.Is(err, refusal) || executor.pendingLocalMutation == nil || executor.LocalSeq(rt.clock.NodeID()) != 1 {
			t.Fatalf("Put before repair = %v/%v, pending %v", response, err, executor.pendingLocalMutation)
		}
		effect := executor.pendingLocalMutation.walOp.(*graphPutEffectEnvelope)
		entries := effect.Mutation.GetOp().GetReplicatedPutVertices().GetEntries()
		wantAccepted := []graphPutAcceptedEffect{{Index: 0, Kind: graphPutEffectBarrier}, {Index: 1, Kind: graphPutEffectLive}}
		if !slices.Equal(effect.Accepted, wantAccepted) || len(entries) != 2 ||
			entries[0].GetCausalBarrier().GetKey() != "repeated" || !proto.Equal(entries[1].GetLive(), live) {
			t.Fatalf("accepted relay slots = %v, %v", effect.Accepted, entries)
		}
		want, err := encodeGraphPutEffectWAL(effect)
		if err != nil {
			t.Fatal(err)
		}
		live.GetBytes()[0] = 'X'
		time.Sleep(time.Until(deadline))
		if err := func() error {
			gate := executor.lockPublicationGate("test_vertex_repair", false)
			defer gate.Unlock()
			return executor.prepareLocalMutationLocked()
		}(); err != nil {
			t.Fatal(err)
		}
		checkRelay := func(rt *ServingRuntime) {
			t.Helper()
			var found bool
			if err := rt.log.VisitRetained(func(entry mutationlog.Entry) error {
				if entry.Seq == 2 {
					got, err := encodeGraphPutEffectWAL(entry.Op)
					if err != nil || !bytes.Equal(got, want) || entry.HLC != hlcFromProto(effect.Mutation.GetHlc()) {
						t.Fatalf("repaired relay changed original bytes or HLC: %v", err)
					}
					found = true
				}
				return nil
			}); err != nil || !found {
				t.Fatalf("repaired relay missing: %v", err)
			}
		}
		checkRelay(rt)
		if err := rt.Close(); err != nil {
			t.Fatal(err)
		}
		rt, _ = newStagedGraphFirstVertexRuntime(t, dir)
		checkRelay(rt)
	})
}

func TestExpiredPeerVertexOwnerRetriesThroughOrdinaryBarrier(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rt, executor := newStagedGraphFirstVertexRuntime(t, t.TempDir())
		stage := rt.tarp.stage
		rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject first local WAL")}
		rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
			return rejected
		}
		local := &pb.PutVertexRequest{IfAbsent: true, Vertex: &pb.Vertex{
			Key: "k", Value: &pb.Vertex_String_{String_: "pending local"},
		}}
		_, err := executor.PutVertex(ctx, local)
		rt.tarp.stage = stage
		if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, rejected) {
			t.Fatalf("failed original Put = %v", err)
		}
		peer := hlc.NodeID{7}
		deadline := time.Now().Add(time.Second)
		stamp := newHLC(deadline.UnixNano(), peer)
		write := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: stamp, Op: &pb.MutationOp{
			Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
				Key: "k", Expiration: timestamppb.New(deadline),
			}}},
		}}
		time.Sleep(time.Until(deadline))
		err = executor.ApplyMutation(ctx, write)
		if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, graphcache.ErrReplicatedVertexPutExpired) {
			t.Fatalf("overlapping Put at expiry = %v", err)
		}
		queued := executor.pendingMutations[peer][1]
		if queued == nil || queued.applied || queued.faulted || queued.walOp != nil || executor.LocalSeq(peer) != 0 ||
			executor.publicationFaultCount != 1 {
			t.Fatalf("expired Put changed pending state = %+v", queued)
		}
		if value, found := rt.graph.GetVertex("k"); !found || value.GetString_() != "pending local" ||
			len(rt.graph.SnapshotCausalBarriers().Vertices) != 0 {
			t.Fatalf("expired Put changed the graph: %v/%t", value, found)
		}

		out, err := executor.PutVertex(ctx, local)
		if err != nil || out.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET ||
			executor.LocalSeq(rt.clock.NodeID()) != 1 || executor.publicationFaultCount != 0 {
			t.Fatalf("local owner's repair = %v/%v", out, err)
		}
		if err := executor.ApplyMutation(ctx, write); err != nil || executor.LocalSeq(peer) != 1 {
			t.Fatalf("ordinary retry after local repair = %v, origin %d", err, executor.LocalSeq(peer))
		}
		rows, err := graphstorage.Rows()
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			if _, found, err := rows.GetVertexMetadata(snap, gen, "k"); err != nil || found {
				t.Fatalf("expired retry retained a Vertex row: %t/%v", found, err)
			}
			floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "k"})
			if err != nil || !found || floor.HLC != hlcFromProto(stamp) || !floor.Expiration.IsZero() {
				t.Fatalf("expired retry lost its authoritative barrier: %+v/%t/%v", floor, found, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestEqualHLCPeerVertexPutDefersBeforeApply(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt, executor := newStagedGraphFirstVertexRuntime(t, dir)
	const key = "equal"
	local := &pb.PutVertexRequest{IfAbsent: true, Vertex: &pb.Vertex{
		Key: key, Value: &pb.Vertex_String_{String_: "pending local"},
	}}
	stage := rt.tarp.stage
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject original local WAL")}
	rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		return rejected
	}
	_, err := executor.PutVertex(ctx, local)
	rt.tarp.stage = stage
	if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, rejected) {
		t.Fatalf("initial local Put = %v", err)
	}
	pending := executor.pendingLocalMutation
	if pending == nil {
		t.Fatal("local Put was not retained")
	}
	origin, peer := rt.clock.NodeID(), hlc.NodeID{7}
	stamp := newHLC(pending.mutation.GetHlc().GetWallNs(), peer)
	stamp.Logical = pending.mutation.GetHlc().GetLogical()
	put := func(seq uint64, value string) *pb.Mutation {
		return &pb.Mutation{Origin: peer[:], Seq: seq, Hlc: stamp, Op: &pb.MutationOp{
			Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
				Key: key, Value: &pb.Vertex_String_{String_: value},
			}}},
		}}
	}
	if err := executor.ApplyMutation(ctx, put(1, "first peer")); err != nil || executor.LocalSeq(peer) != 1 {
		t.Fatalf("first peer Put = %v, origin %d", err, executor.LocalSeq(peer))
	}
	equal := put(2, "equal later peer")
	err = executor.ApplyMutation(ctx, equal)
	queued := executor.pendingMutations[peer][2]
	value, found := rt.graph.GetVertex(key)
	if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, errPendingVertexPutRepair) ||
		queued == nil || queued.applied || queued.faulted || queued.walOp != nil ||
		executor.LocalSeq(peer) != 1 || executor.LocalSeq(origin) != 0 || executor.publicationFaultCount != 1 ||
		!found || value.GetString_() != "first peer" {
		t.Fatalf("equal Put after first commit = %v, queue %+v, origins %d/%d, faults %d, applied %v/%t",
			err, queued, executor.LocalSeq(origin), executor.LocalSeq(peer), executor.publicationFaultCount, value, found)
	}

	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	checkSelected := func(want string, wantPeerSeq uint64) {
		t.Helper()
		if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			stored, found, err := rows.GetVertex(snap, gen, key)
			if err != nil || !found || stored.Value.GetString_() != want || stored.HLC != hlcFromProto(stamp) {
				t.Fatalf("selected Vertex = %+v/%t/%v, want %q at %+v", stored, found, err, want, stamp)
			}
			raw, err := snap.Get(tarpOriginKey(gen, peer))
			if err != nil {
				return err
			}
			cursor, err := readTarpOrigin(raw, peer)
			if err != nil || cursor.LastSeq != wantPeerSeq {
				t.Fatalf("selected peer seq = %d/%v, want %d", cursor.LastSeq, err, wantPeerSeq)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkSelected("first peer", 1)
	out, err := executor.PutVertex(ctx, local)
	if err != nil || out.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET ||
		executor.LocalSeq(origin) != 1 || executor.publicationFaultCount != 0 {
		t.Fatalf("repair original local Put = %v/%v", out, err)
	}
	checkSelected("first peer", 1)
	if err := executor.ApplyMutation(ctx, equal); err != nil || executor.LocalSeq(peer) != 2 {
		t.Fatalf("ordinary equal-HLC replay = %v, origin %d", err, executor.LocalSeq(peer))
	}
	checkSelected("equal later peer", 2)

	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	_, reopened := newStagedGraphFirstVertexRuntime(t, dir)
	got, err := reopened.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
	if err != nil || got.GetVertex().GetString_() != "equal later peer" ||
		reopened.LocalSeq(origin) != 1 || reopened.LocalSeq(peer) != 2 {
		t.Fatalf("reopened equal-HLC Vertex = %v/%v, origins %d/%d", got, err, reopened.LocalSeq(origin), reopened.LocalSeq(peer))
	}
}

func TestDirtyPeerVertexBatchRepairsIndividualPostimages(t *testing.T) {
	for _, localFirst := range []bool{true, false} {
		name := "PeerFirstWithNewerCommittedIndependentSlot"
		if localFirst {
			name = "LocalFirst"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			rt, executor := newStagedGraphFirstVertexRuntime(t, dir)
			rt.graph.EnableSearchIndex(func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) }, strings.Compare)
			rt.tarp.trackSearch = true
			vertex := func(key, value string) *pb.Vertex {
				return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
			}
			if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex("independent", "seed")}); err != nil {
				t.Fatal(err)
			}
			origin, peer, later := rt.clock.NodeID(), hlc.NodeID{7}, hlc.NodeID{8}
			stage := rt.tarp.stage
			reject := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject WAL after staging")}
			rejectLocal, rejectPeer := true, true
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
					return err
				}
				if owned, ok := writer.(*storedVertexWALWrite); rejectLocal || rejectPeer && ok && owned.owner.stamp.NodeID == peer {
					return reject
				}
				return nil
			}
			_, err := executor.PutVertex(ctx, &pb.PutVertexRequest{IfAbsent: true, Vertex: vertex("shared", "localowner")})
			rejectLocal = false
			if !errors.Is(err, reject) || executor.pendingLocalMutation == nil {
				t.Fatalf("initial local Put did not retain its owner: %v", err)
			}
			localStamp := hlcFromProto(executor.pendingLocalMutation.mutation.GetHlc())
			peerStamp := newHLC(localStamp.WallNs, peer)
			peerStamp.Logical = localStamp.Logical
			batch := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: peerStamp, Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{
				PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
					vertex("shared", "cobalt"), nil, vertex("independent", "vermilion"),
					vertex("shared", "quartz"), vertex("new", "jade"),
				}},
			}}}
			if err := executor.ApplyMutation(ctx, batch); connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, reject) {
				t.Fatalf("peer batch did not reach its own WAL: %v", err)
			}
			pending := executor.pendingMutations[peer][1]
			if pending == nil || !pending.applied || !pending.faulted {
				t.Fatalf("peer batch was not retained after application: %+v", pending)
			}
			effect, ok := pending.walOp.(*graphPutEffectEnvelope)
			if !ok || effect.ownedVertices == nil || len(effect.ownedVertices.items) != 3 || !slices.Equal(effect.Accepted, []graphPutAcceptedEffect{
				{Index: 0, Kind: graphPutEffectLive}, {Index: 2, Kind: graphPutEffectLive},
				{Index: 3, Kind: graphPutEffectLive}, {Index: 4, Kind: graphPutEffectLive},
			}) {
				t.Fatalf("peer WAL evidence = %+v", pending.walOp)
			}
			if hits := rt.graph.SearchVertices("quartz", 10, ""); len(hits) != 1 || hits[0].ID != "shared" {
				t.Fatalf("final duplicate missing from applied Search: %+v", hits)
			}
			if hits := rt.graph.SearchVertices("cobalt", 10, ""); len(hits) != 0 {
				t.Fatalf("overwritten duplicate leaked into applied Search: %+v", hits)
			}
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			laterStamp := newHLC(localStamp.WallNs, later)
			laterStamp.Logical = localStamp.Logical
			check := func(shared string, sharedStamp hlc.Timestamp, independent string, independentStamp hlc.Timestamp, newKey bool, localSeq, peerSeq, laterSeq uint64) {
				t.Helper()
				if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
					for _, want := range []struct {
						key, value string
						stamp      hlc.Timestamp
					}{{"shared", shared, sharedStamp}, {"independent", independent, independentStamp}, {"new", "jade", hlcFromProto(peerStamp)}} {
						if want.key == "new" && !newKey {
							want.value = ""
						}
						row, found, err := rows.GetVertex(snap, gen, want.key)
						if err != nil || found != (want.value != "") || found && (row.Value.GetString_() != want.value || (want.stamp != (hlc.Timestamp{}) && row.HLC != want.stamp)) {
							t.Fatalf("selected Vertex %q = %+v/%t/%v, want %q at %+v", want.key, row, found, err, want.value, want.stamp)
						}
					}
					for _, want := range []struct {
						origin hlc.NodeID
						seq    uint64
					}{{origin, localSeq}, {peer, peerSeq}, {later, laterSeq}} {
						raw, err := snap.Get(tarpOriginKey(gen, want.origin))
						if want.seq == 0 && errors.Is(err, tarp.ErrNotFound) {
							continue
						}
						if err != nil {
							return err
						}
						progress, err := readTarpOrigin(raw, want.origin)
						if err != nil || progress.LastSeq != want.seq {
							t.Fatalf("durable origin %x = %d/%v, want %d", want.origin, progress.LastSeq, err, want.seq)
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			check("", hlc.Timestamp{}, "seed", hlc.Timestamp{}, false, 1, 0, 0)
			repairLocal := func() {
				t.Helper()
				gate := executor.lockPublicationGate("test_vertex_repair", false)
				defer gate.Unlock()
				if err := executor.prepareLocalMutationLocked(); err != nil {
					t.Fatal(err)
				}
			}
			wantIndependent, wantIndependentStamp, localSeq, laterSeq := "vermilion", hlcFromProto(peerStamp), uint64(1), uint64(0)
			if localFirst {
				repairLocal()
				localSeq = 2
				check("localowner", localStamp, "seed", hlc.Timestamp{}, false, localSeq, 0, 0)
			} else {
				newer := &pb.Mutation{Origin: later[:], Seq: 1, Hlc: laterStamp, Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{
					PutVertex: &pb.PutVertexRequest{Vertex: vertex("independent", "laterpeer")},
				}}}
				if err := executor.ApplyMutation(ctx, newer); err != nil {
					t.Fatalf("newer peer Put on one pending batch key: %v", err)
				}
				wantIndependent, wantIndependentStamp, laterSeq = "laterpeer", hlcFromProto(laterStamp), 1
				check("", hlc.Timestamp{}, wantIndependent, wantIndependentStamp, false, 1, 0, laterSeq)
			}
			var searchBefore tarpSearchCut
			if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				var err error
				searchBefore, err = readTarpSearchCut(ctx, snap, gen)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			rejectPeer = false
			if err := executor.ApplyMutation(ctx, batch); err != nil {
				t.Fatalf("peer batch repair: %v", err)
			}
			check("quartz", hlcFromProto(peerStamp), wantIndependent, wantIndependentStamp, true, localSeq, 1, laterSeq)
			if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				after, err := readTarpSearchCut(ctx, snap, gen)
				if err != nil {
					return err
				}
				var changed []string
				if err := visitTarpSearchChanges(ctx, snap, gen, after, searchBefore.last, searchBefore.digest, 1024, 3, func(_ uint64, key string) error {
					changed = append(changed, key)
					return nil
				}); err != nil {
					return err
				}
				want := []string{"new", "shared"}
				if localFirst {
					want = []string{"independent", "new", "shared"}
				}
				if after.last != searchBefore.last+1 || !slices.Equal(changed, want) {
					t.Fatalf("Search journal changed %v, want %v in one transaction", changed, want)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !localFirst {
				repairLocal()
			}
			if executor.publicationFaultCount != 0 {
				t.Fatalf("finished repairs left %d faults", executor.publicationFaultCount)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			rt, executor = newStagedGraphFirstVertexRuntime(t, dir)
			check("quartz", hlcFromProto(peerStamp), wantIndependent, wantIndependentStamp, true, 2, 1, laterSeq)
			got, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: "shared"})
			if err != nil || got.GetVertex().GetString_() != "quartz" || executor.LocalSeq(origin) != 2 ||
				executor.LocalSeq(peer) != 1 || executor.LocalSeq(later) != laterSeq {
				t.Fatalf("reopened Vertex and origins: %v/%v, %d/%d/%d", got, err, executor.LocalSeq(origin), executor.LocalSeq(peer), executor.LocalSeq(later))
			}
		})
	}
}

func TestDirtyPeerVertexBatchDefersUnsupportedPreimages(t *testing.T) {
	for _, barrier := range []bool{false, true} {
		name := "GenericPendingEdgeEndpoint"
		if barrier {
			name = "AcceptedBarrier"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			rt, executor := newStagedGraphFirstVertexRuntime(t, t.TempDir())
			const shared, disjoint = "shared", "disjoint"
			vertex := func(key, value string) *pb.Vertex {
				return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
			}
			if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex(disjoint, "original")}); err != nil {
				t.Fatal(err)
			}
			stage := rt.tarp.stage
			reject := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject original WAL")}
			rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				return reject
			}
			_, err := executor.PutVertex(ctx, &pb.PutVertexRequest{IfAbsent: true, Vertex: vertex(shared, "localowner")})
			if !errors.Is(err, reject) || executor.pendingLocalMutation == nil {
				t.Fatalf("original local Put = %v", err)
			}
			localStamp := hlcFromProto(executor.pendingLocalMutation.mutation.GetHlc())
			peer, edgeOrigin := hlc.NodeID{7}, hlc.NodeID{8}
			stamp := newHLC(localStamp.WallNs, peer)
			stamp.Logical = localStamp.Logical
			var edge *pb.Mutation
			if !barrier {
				edge = &pb.Mutation{Origin: edgeOrigin[:], Seq: 1, Hlc: newHLC(stamp.WallNs, edgeOrigin), Op: &pb.MutationOp{Op: &pb.MutationOp_PutEdge{
					PutEdge: &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: disjoint, Head: "endpoint", Weight: 2}},
				}}}
				if err := executor.ApplyMutation(ctx, edge); !errors.Is(err, reject) {
					t.Fatalf("generic endpoint writer did not reach WAL: %v", err)
				}
				pending := executor.pendingMutations[edgeOrigin][1]
				if pending == nil || !pending.applied || !pending.faulted {
					t.Fatalf("generic endpoint writer did not remain applied: %+v", pending)
				}
			}
			rt.tarp.stage = stage
			batch := &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: stamp, Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{
				PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{vertex(shared, "peer"), vertex(disjoint, "replacement")}},
			}}}
			if barrier {
				batch.Op.Op = &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: &pb.ReplicatedPutVertices{Entries: []*pb.ReplicatedPutVertex{
					{Outcome: &pb.ReplicatedPutVertex_Live{Live: vertex(shared, "peer")}},
					{Outcome: &pb.ReplicatedPutVertex_CausalBarrier{CausalBarrier: &pb.VertexCausalBarrier{Key: disjoint}}},
				}}}
			}
			faults := executor.publicationFaultCount
			err = executor.ApplyMutation(ctx, batch)
			pending := executor.pendingMutations[peer][1]
			if connect.CodeOf(err) != connect.CodeUnavailable || pending == nil || pending.applied || pending.walOp != nil || pending.faulted ||
				executor.LocalSeq(peer) != 0 || executor.publicationFaultCount != faults {
				t.Fatalf("ineligible batch changed publication: %v, %+v", err, pending)
			}
			for key, want := range map[string]string{shared: "localowner", disjoint: "original"} {
				if got, found := rt.graph.GetVertex(key); !found || got.GetString_() != want {
					t.Fatalf("ineligible batch changed %q: %v/%t", key, got, found)
				}
			}
			if barrier {
				gate := executor.lockPublicationGate("test_vertex_repair", false)
				err := executor.prepareLocalMutationLocked()
				gate.Unlock()
				if err != nil {
					t.Fatal(err)
				}
			} else if err := executor.ApplyMutation(ctx, edge); err != nil {
				t.Fatal(err)
			}
			if err := executor.ApplyMutation(ctx, batch); err != nil || executor.LocalSeq(peer) != 1 {
				t.Fatalf("retry after blocking owner repaired = %v, progress %d", err, executor.LocalSeq(peer))
			}
			if barrier {
				if got, found := rt.graph.GetVertex(disjoint); found {
					t.Fatalf("ordinary retry did not apply barrier: %v", got)
				}
			}
		})
	}
}

func TestOwnedPeerVertexBarrierRepairsEitherOrder(t *testing.T) {
	t.Run("EarlierPutRepairsFirst", func(t *testing.T) { checkOwnedPeerVertexAbsence(t, true, false) })
	t.Run("BarrierRepairsFirst", func(t *testing.T) { checkOwnedPeerVertexAbsence(t, false, false) })
}

func TestOwnedPeerVertexDeleteRepairsEitherOrder(t *testing.T) {
	t.Run("EarlierPutRepairsFirst", func(t *testing.T) { checkOwnedPeerVertexAbsence(t, true, true) })
	t.Run("DeleteRepairsFirst", func(t *testing.T) { checkOwnedPeerVertexAbsence(t, false, true) })
}

func TestOwnedPeerVertexDeleteMasksOlderPutAfterD4(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		f := newOwnedPeerVertexAbsenceTest(t, t.TempDir(), true)
		if err := f.executor.ApplyMutation(ctx, f.barrier); err != nil {
			t.Fatalf("select Delete before older Put repair: %v", err)
		}
		stamp := hlcFromProto(f.barrier.GetHlc())
		f.check("", hlc.Timestamp{}, stamp, f.localSeq, 1)
		time.Sleep(time.Until(f.barrier.GetTombstoneExpiration().AsTime()) + time.Nanosecond)

		older := hlc.NodeID{6}
		in := ownedBarrierTestPeerPut(older, 1, newHLC(f.localStamp.WallNs-1, older), "obsolete")
		if err := f.executor.ApplyMutation(ctx, in); connect.CodeOf(err) != connect.CodeUnavailable || f.executor.LocalSeq(older) != 0 {
			t.Fatalf("old Put bypassed the unresolved owner after D4: %v", err)
		}
		f.check("", hlc.Timestamp{}, stamp, f.localSeq, 1)
		f.repairLocal()
		f.check("", hlc.Timestamp{}, stamp, f.localSeq+1, 1)
		if err := f.executor.ApplyMutation(ctx, in); err != nil || f.executor.LocalSeq(older) != 1 {
			t.Fatalf("queued Put may apply under ordinary expired-D4 rules after repair: %v", err)
		}
		f.check("obsolete", hlcFromProto(in.GetHlc()), hlc.Timestamp{}, f.localSeq+1, 1)
	})
}

type ownedPeerVertexBarrierTest struct {
	t           *testing.T
	runtime     *ServingRuntime
	executor    *Executor
	rows        *graphstore.Rows[string, *pb.Vertex]
	old         *graphstore.ReadView
	before      tarpSearchCut
	local, peer hlc.NodeID
	localSeq    uint64
	localStamp  hlc.Timestamp
	barrier     *pb.Mutation
}

const ownedBarrierKey = "barrier-witness"

func ownedBarrierTestVertex(key, value string) *pb.Vertex {
	return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
}

func newOwnedPeerVertexAbsenceTest(t *testing.T, dir string, tombstone bool) *ownedPeerVertexBarrierTest {
	t.Helper()
	ctx := t.Context()
	rt, executor := newStagedGraphFirstVertexRuntime(t, dir)
	rt.graph.EnableSearchIndex(func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) }, strings.Compare)
	rt.tarp.trackSearch = true
	seed := []*pb.Vertex{ownedBarrierTestVertex(ownedBarrierKey, "jasper"), ownedBarrierTestVertex("anchor", "granite")}
	if _, err := executor.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: seed}); err != nil {
		t.Fatal(err)
	}
	if _, err := executor.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: ownedBarrierKey, Head: "anchor", Weight: 1}}); err != nil {
		t.Fatal(err)
	}
	f := &ownedPeerVertexBarrierTest{t: t, runtime: rt, executor: executor, local: rt.clock.NodeID(), peer: hlc.NodeID{7}}
	f.localSeq = executor.LocalSeq(f.local)
	var err error
	f.rows, err = diskRows()
	if err != nil {
		t.Fatal(err)
	}
	f.old, err = rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.old.Close() })
	f.before, err = readTarpSearchCut(ctx, f.old.Snapshot, f.old.Generation)
	if err != nil {
		t.Fatal(err)
	}
	stage := rt.tarp.stage
	defer func() { rt.tarp.stage = stage }()
	reject := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject exact Vertex WAL")}
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		return reject
	}
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: ownedBarrierTestVertex(ownedBarrierKey, "cobalt")}); !errors.Is(err, reject) || executor.pendingLocalMutation == nil {
		t.Fatalf("original Put did not retain its owner: %v", err)
	}
	f.localStamp = hlcFromProto(executor.pendingLocalMutation.mutation.GetHlc())
	stamp := newHLC(f.localStamp.WallNs, f.peer)
	stamp.Logical = f.localStamp.Logical
	f.barrier = &pb.Mutation{Origin: f.peer[:], Seq: 1, Hlc: stamp, Op: &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutVertices{
		ReplicatedPutVertices: &pb.ReplicatedPutVertices{Entries: []*pb.ReplicatedPutVertex{
			{Outcome: &pb.ReplicatedPutVertex_CausalBarrier{CausalBarrier: &pb.VertexCausalBarrier{Key: ownedBarrierKey}}},
		}},
	}}}
	if tombstone {
		executor.WithTombstoneTTL(time.Hour)
		f.barrier.TombstoneExpiration = timestamppb.New(time.Unix(0, stamp.GetWallNs()).Add(time.Hour))
		f.barrier.Op = &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{
			DeleteVertices: &pb.DeleteVerticesRequest{Keys: []string{ownedBarrierKey, "unseen", ownedBarrierKey}},
		}}
	}
	if err := executor.ApplyMutation(ctx, f.barrier); connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, reject) {
		t.Fatalf("barrier did not reach its own WAL: %v", err)
	}
	pending := executor.pendingMutations[f.peer][1]
	if pending == nil || !pending.applied || !pending.faulted {
		t.Fatalf("absence did not retain its owned applied effect: %+v", pending)
	}
	if tombstone {
		effect, ok := pending.walOp.(*graphDeleteEffectEnvelope)
		if !ok || !slices.Equal(effect.AcceptedIndexes, []uint32{0, 1, 2}) || effect.ownedVertices == nil || len(effect.ownedVertices.items) != 2 ||
			!proto.Equal(effect.GraphMutation(), f.barrier) {
			t.Fatalf("retained Delete differs from the original duplicate wire slots: %+v", pending.walOp)
		}
	}
	return f
}

func (f *ownedPeerVertexBarrierTest) checkRows(gen uint64, snap *tarp.Snapshot, value string, stamp, floorStamp hlc.Timestamp) {
	f.t.Helper()
	stored, found, err := f.rows.GetVertex(snap, gen, ownedBarrierKey)
	if err != nil || found != (value != "") || found && (stored.Value.GetString_() != value || stamp != (hlc.Timestamp{}) && stored.HLC != stamp) {
		f.t.Fatalf("selected Vertex = %+v/%t/%v, want %q at %+v", stored, found, err, value, stamp)
	}
	kind := graphstore.VertexBarrier
	var deadline time.Time
	if deadlineProto := f.barrier.GetTombstoneExpiration(); deadlineProto != nil {
		kind, deadline = graphstore.VertexTombstone, deadlineProto.AsTime()
		if _, found, err := f.rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: ownedBarrierKey}); found || err != nil {
			f.t.Fatalf("Delete created an unexpected permanent barrier: %t/%v", found, err)
		}
	}
	floor, found, err := f.rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: kind, Key: ownedBarrierKey})
	if err != nil || found != (floorStamp != (hlc.Timestamp{})) || found && (floor.HLC != floorStamp || !floor.Expiration.Equal(deadline)) {
		f.t.Fatalf("selected floor = %+v/%t/%v, want %+v at %v", floor, found, err, floorStamp, deadline)
	}
	if found && kind == graphstore.VertexTombstone {
		unseen, found, err := f.rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: kind, Key: "unseen"})
		if !found || err != nil || unseen.HLC != floorStamp || !unseen.Expiration.Equal(deadline) {
			f.t.Fatalf("Delete missing absent-key tombstone: %+v/%t/%v", unseen, found, err)
		}
	}
	if _, found, err := f.rows.GetEdge(snap, gen, graphstore.EdgeKey[string]{Tail: ownedBarrierKey, Head: "anchor"}); err != nil || !found {
		f.t.Fatalf("barrier changed incident Edge row: %v/%v", found, err)
	}
}

func (f *ownedPeerVertexBarrierTest) check(value string, stamp, floor hlc.Timestamp, localSeq, peerSeq uint64) {
	f.t.Helper()
	if err := f.runtime.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		f.checkRows(gen, snap, value, stamp, floor)
		for _, want := range []struct {
			id  hlc.NodeID
			seq uint64
		}{{f.local, localSeq}, {f.peer, peerSeq}} {
			raw, err := snap.Get(tarpOriginKey(gen, want.id))
			if want.seq == 0 && errors.Is(err, tarp.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			cursor, err := readTarpOrigin(raw, want.id)
			if err != nil || cursor.LastSeq != want.seq {
				f.t.Fatalf("durable origin %x = %d/%v, want %d", want.id, cursor.LastSeq, err, want.seq)
			}
		}
		return nil
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *ownedPeerVertexBarrierTest) repairLocal() {
	f.t.Helper()
	gate := f.executor.lockPublicationGate("test_vertex_repair", false)
	defer gate.Unlock()
	if err := f.executor.prepareLocalMutationLocked(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *ownedPeerVertexBarrierTest) checkSearchChangeCount(changes uint64) {
	f.t.Helper()
	if err := f.runtime.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		after, err := readTarpSearchCut(f.t.Context(), snap, gen)
		if err == nil && after.last != f.before.last+changes {
			f.t.Fatalf("Search source sequence = %d, want %d", after.last, f.before.last+changes)
		}
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
}

func checkOwnedPeerVertexAbsence(t *testing.T, localFirst, tombstone bool) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	f := newOwnedPeerVertexAbsenceTest(t, dir, tombstone)
	if v, found := f.runtime.graph.GetVertex(ownedBarrierKey); found || len(f.runtime.graph.SearchVertices("cobalt", 10, ownedBarrierKey)) != 0 {
		t.Fatalf("applied barrier left Vertex or Search membership: %v/%t", v, found)
	}
	f.check("jasper", hlc.Timestamp{}, hlc.Timestamp{}, f.localSeq, 0)
	changes := uint64(1)
	if localFirst {
		f.repairLocal()
		f.check("cobalt", f.localStamp, hlc.Timestamp{}, f.localSeq+1, 0)
		changes++
	}
	later := hlc.NodeID{8}
	stamp := f.barrier.GetHlc()
	laterStamp := newHLC(stamp.GetWallNs(), later)
	laterStamp.Logical = stamp.GetLogical()
	next := ownedBarrierTestPeerPut(later, 1, laterStamp, "quartz")
	if err := f.executor.ApplyMutation(ctx, next); connect.CodeOf(err) != connect.CodeUnavailable || f.executor.LocalSeq(later) != 0 {
		t.Fatalf("write crossed unresolved barrier ownership: %v", err)
	}
	if err := f.executor.ApplyMutation(ctx, f.barrier); err != nil {
		t.Fatalf("barrier repair: %v", err)
	}
	floor := hlcFromProto(stamp)
	if !localFirst {
		f.check("", hlc.Timestamp{}, floor, f.localSeq, 1)
		if err := f.executor.ApplyMutation(ctx, next); connect.CodeOf(err) != connect.CodeUnavailable || f.executor.LocalSeq(later) != 0 {
			t.Fatalf("write crossed selected barrier with older owner still pending: %v", err)
		}
		f.repairLocal()
	}
	f.check("", hlc.Timestamp{}, floor, f.localSeq+1, 1)
	if !tombstone {
		if err := f.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			var batch tarp.WriteBatch
			keys := graphcache.StorageKeys[string]{Vertices: []string{ownedBarrierKey}}
			if err := f.runtime.graph.StoreRows(ctx, f.rows, view.Snapshot, &batch, view.Generation, keys); err != nil {
				return err
			}
			if batch.Len() != 2 { // Primary and projection only.
				t.Fatalf("owned D3 WAL did not clear its edit: staged rows=%d", batch.Len())
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	f.checkSearchChangeCount(changes)
	f.checkRows(f.old.Generation, f.old.Snapshot, "jasper", hlc.Timestamp{}, hlc.Timestamp{})
	if err := f.old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.Close(); err != nil {
		t.Fatal(err)
	}
	f.runtime, f.executor = newStagedGraphFirstVertexRuntime(t, dir)
	if tombstone {
		f.executor.WithTombstoneTTL(time.Hour)
	}
	f.check("", hlc.Timestamp{}, floor, f.localSeq+1, 1)
	f.checkOrdinaryWrites(next)
}

func ownedBarrierTestPeerPut(actor hlc.NodeID, seq uint64, stamp *pb.HLCTimestamp, value string) *pb.Mutation {
	return &pb.Mutation{Origin: actor[:], Seq: seq, Hlc: stamp, Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{
		PutVertex: &pb.PutVertexRequest{Vertex: ownedBarrierTestVertex(ownedBarrierKey, value)},
	}}}
}

func (f *ownedPeerVertexBarrierTest) checkOrdinaryWrites(next *pb.Mutation) {
	f.t.Helper()
	ctx := f.t.Context()
	stamp := f.barrier.GetHlc()
	if _, err := f.executor.GetVertex(ctx, &pb.GetVertexRequest{Key: ownedBarrierKey}); connect.CodeOf(err) != connect.CodeNotFound {
		f.t.Fatalf("reopened selected barrier did not hide payload: %v", err)
	}
	older := hlc.NodeID{6}
	olderStamp := newHLC(stamp.GetWallNs(), older)
	olderStamp.Logical = stamp.GetLogical()
	if err := f.executor.ApplyMutation(ctx, ownedBarrierTestPeerPut(older, 1, olderStamp, "obsolete")); err != nil || f.executor.LocalSeq(older) != 1 {
		f.t.Fatalf("ordinary older Put did not publish its no-op: %v", err)
	}
	f.check("", hlc.Timestamp{}, hlcFromProto(stamp), f.localSeq+1, 1)
	if err := f.executor.ApplyMutation(ctx, ownedBarrierTestPeerPut(f.peer, 2, stamp, "equal")); err != nil {
		f.t.Fatalf("ordinary equal reset after both owners repaired: %v", err)
	}
	f.check("equal", hlcFromProto(stamp), hlc.Timestamp{}, f.localSeq+1, 2)
	if err := f.executor.ApplyMutation(ctx, next); err != nil || f.executor.LocalSeq(hlc.NodeID(next.GetOrigin())) != 1 {
		f.t.Fatalf("ordinary newer reset: %v", err)
	}
	f.check("quartz", hlcFromProto(next.GetHlc()), hlc.Timestamp{}, f.localSeq+1, 2)
}

type rejectedLocalGraphWrite struct{}

func (rejectedLocalGraphWrite) Error() string { return "injected admission rejection" }
func (e rejectedLocalGraphWrite) graphWriteRejection() error {
	return connect.NewError(connect.CodeResourceExhausted, e)
}

func TestStagedGraphFirstVertexAdmissionRejectionAbortsGraph(t *testing.T) {
	t.Run("search", func(t *testing.T) {
		testStagedGraphFirstVertexAdmissionRejection(t, rejectedLocalGraphWrite{}, connect.CodeResourceExhausted)
	})
	t.Run("connected_writer_preimage", func(t *testing.T) {
		testStagedGraphFirstVertexAdmissionRejection(t, graphcache.ErrStoredVertexWriterPreimage, connect.CodeUnavailable)
	})
}

func testStagedGraphFirstVertexAdmissionRejection(t *testing.T, refusal error, want connect.Code) {
	t.Helper()
	ctx := t.Context()
	rt, s := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	stage := rt.tarp.stage
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		local, ok := writer.(*localVertexWALWriter)
		if !ok || local.repairing() {
			t.Fatal("fresh write did not supply a reversible staged writer")
		}
		admitted := s.replicationCutMu.admittedOrigin
		node := rt.clock.NodeID()
		if !admitted.owns(node[:], 1) || admitted.prior.view == nil ||
			admitted.previous != (originRow{}) || admitted.prior.acknowledged.localSeq != 0 {
			t.Fatal("prepared WAL did not own the exact prior Origin cut")
		}
		if errors.Is(refusal, graphcache.ErrStoredVertexWriterPreimage) {
			return &mutationlog.DefiniteWALAbort{Cause: refusal}
		}
		if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		return &mutationlog.DefiniteWALAbort{Cause: refusal}
	}
	request := &pb.PutVertexRequest{IfAbsent: true, Vertex: &pb.Vertex{
		Key: "blocked", Value: &pb.Vertex_String_{String_: "value"},
	}}
	if _, err := s.PutVertex(ctx, request); connect.CodeOf(err) != want {
		t.Fatalf("admission rejection = %v", err)
	}
	if s.pendingLocalMutation != nil || s.publicationFaultCount != 0 || s.LocalSeq(rt.clock.NodeID()) != 0 {
		t.Fatal("an unaccepted write became repairable or advanced its origin")
	}
	if _, live := rt.graph.GetVertex("blocked"); live {
		t.Fatal("admission rejection left the staged GraphCache candidate visible")
	}
	rt.tarp.stage = stage
	if out, err := s.PutVertex(ctx, request); err != nil || out.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("retry after rejected admission = %v, %v", out, err)
	}
	origin := rt.clock.NodeID()
	cut, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer cut.Close()
	row, err := cut.Snapshot.Get(tarpOriginKey(cut.Generation, origin))
	if err != nil {
		t.Fatal(err)
	}
	durable, err := readTarpOrigin(row, origin)
	if err != nil || durable.LastSeq != 1 || s.LocalSeq(origin) != durable.LastSeq {
		t.Fatalf("published origin = %v, %v", durable, err)
	}
}

func TestStagedGraphFirstVertexDeleteRepairsOriginalBeforeUsingAppliedView(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt, s := newStagedGraphFirstVertexRuntime(t, dir)
	s.WithTombstoneTTL(time.Hour)
	const overlap, pendingOnly = "overlap", "pending-only"
	vertex := func(key, value string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
	}
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex(overlap, "original")}); err != nil {
		t.Fatal(err)
	}
	stage := rt.tarp.stage
	fail := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("injected write rejection")}
	var original *graphDeleteEffectEnvelope
	var originalApproval *localVertexWALApproval
	var repaired, usedAppliedView bool
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		local, ok := writer.(*localVertexWALWriter)
		if !ok {
			return fail // The peer applies its graph effect but cannot append yet.
		}
		if local.requiresSearchAdmission() {
			t.Fatal("an ordinary exact Delete requested a strict Search admission")
		}
		effect, ok := local.effect.(*graphDeleteEffectEnvelope)
		if !ok || !local.matches(effect) {
			t.Fatal("local Delete lacks its exact graph-effect envelope")
		}
		if local.repairing() {
			if effect != original || local.approval != originalApproval {
				t.Fatal("repair rebuilt the original Delete decision")
			}
			copy := *effect
			if local.matches(&copy) {
				t.Fatal("a separate Delete borrowed the original effect")
			}
			repaired = true
			return nil
		}
		if original == nil {
			if !local.dirtyCut || !slices.Equal(effect.AcceptedIndexes, []uint32{0, 1, 2}) {
				t.Fatalf("dirty original Delete evidence = %+v", effect.AcceptedIndexes)
			}
			original = effect
			return fail
		}
		if !repaired || !local.dirtyCut || !slices.Equal(effect.AcceptedIndexes, []uint32{0, 1}) {
			t.Fatalf("new Delete did not use the applied cut after original repair: repaired=%t dirty=%t accepted=%v",
				repaired, local.dirtyCut, effect.AcceptedIndexes)
		}
		usedAppliedView = true
		return nil
	}
	// An unrelated applied peer fault makes the original local request
	// use the dirty path even when clean floor-bearing batches own their WAL.
	dirtyPeer := hlc.NodeID{8}
	dirty := &pb.Mutation{
		Origin: dirtyPeer[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs, dirtyPeer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: vertex("disjoint-pending", "prior dirty peer"),
		}}},
	}
	if err := s.ApplyMutation(ctx, dirty); connect.CodeOf(err) != connect.CodeUnavailable || s.LocalSeq(dirtyPeer) != 0 {
		t.Fatalf("unrelated dirty peer did not remain pending: %v", err)
	}
	request := &pb.DeleteVerticesRequest{Keys: []string{overlap, "absent", overlap}}
	if _, err := s.DeleteVertices(ctx, request); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("failed local Delete publication = %v", err)
	}
	pending := s.pendingLocalMutation
	if pending == nil || original == nil || pending.walOp != original ||
		pending.vertexApproval == nil || pending.vertexApproval.effect != original || pending.vertexApproval.diskApproved {
		t.Fatal("definite append failure did not keep the original Delete envelope")
	}
	originalApproval = pending.vertexApproval
	if _, live := rt.graph.GetVertex(overlap); live {
		t.Fatal("definite append failure discarded the already-applied Delete")
	}
	request.Keys[0] = "changed after return"
	if got := original.Mutation.GetOp().GetDeleteVertices().GetKeys(); !slices.Equal(got, []string{overlap, "absent", overlap}) {
		t.Fatalf("pending Delete retained caller-owned keys: %q", got)
	}
	origin, peer := rt.clock.NodeID(), hlc.NodeID{7}
	remote := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: newHLC(pending.mutation.GetHlc().GetWallNs()+1, peer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{
			Vertices: []*pb.Vertex{vertex(overlap, "newer peer"), vertex(pendingOnly, "peer pending only")},
		}}},
	}
	if err := s.ApplyMutation(ctx, remote); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("failed peer publication = %v", err)
	}
	deleted, err := s.DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: []string{pendingOnly, pendingOnly}})
	if err != nil || deleted.GetDeleted() != 1 || !slices.Equal(deleted.GetExisted(), []bool{true, false}) || !usedAppliedView {
		t.Fatalf("Delete on applied cut = %v, %v, usedAppliedView=%t", deleted, err, usedAppliedView)
	}
	if s.pendingLocalMutation != nil || s.LocalSeq(origin) != 3 || s.LocalSeq(peer) != 0 ||
		s.LocalSeq(dirtyPeer) != 0 || s.publicationFaultCount != 2 {
		t.Fatal("local repair published the wrong origin or cleared the peer's pending fault")
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		stored, found, err := rows.GetVertex(snap, gen, overlap)
		if err != nil || !found || stored.Value.GetString_() != "newer peer" {
			t.Fatalf("local Delete repair overwrote the newer peer postimage: %+v, %v", stored, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rt.tarp.stage = stage
	if err := s.ApplyMutation(ctx, remote); err != nil || s.LocalSeq(peer) != 1 || s.publicationFaultCount != 1 {
		t.Fatalf("peer repair = %v, seq=%d faults=%d", err, s.LocalSeq(peer), s.publicationFaultCount)
	}
	if err := s.ApplyMutation(ctx, dirty); err != nil || s.LocalSeq(dirtyPeer) != 1 || s.publicationFaultCount != 0 {
		t.Fatalf("disjoint peer repair = %v, seq=%d faults=%d", err, s.LocalSeq(dirtyPeer), s.publicationFaultCount)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	_, reopened := newStagedGraphFirstVertexRuntime(t, dir)
	read, err := reopened.GetVertex(ctx, &pb.GetVertexRequest{Key: overlap})
	if err != nil || read.GetVertex().GetString_() != "newer peer" || reopened.LocalSeq(origin) != 3 ||
		reopened.LocalSeq(peer) != 1 || reopened.LocalSeq(dirtyPeer) != 1 {
		t.Fatalf("reopen = %v, %v", read, err)
	}
	if _, err := reopened.GetVertex(ctx, &pb.GetVertexRequest{Key: pendingOnly}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("reopen resurrected the peer Vertex after a newer local Delete: %v", err)
	}
}

func TestGraphFirstVertexDeleteStillAllowsIncompleteSearch(t *testing.T) {
	ctx := t.Context()
	rt, s := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	s.WithTombstoneTTL(time.Hour)
	rt.graph.EnableSearchIndex(func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) }, strings.Compare)
	const key = "item"
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "value"}}}); err != nil {
		t.Fatal(err)
	}
	rt.graph.BeginSearchIndexRecovery()
	deleted, err := s.DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: []string{key, key, "absent"}})
	if err != nil || deleted.GetDeleted() != 1 || !slices.Equal(deleted.GetExisted(), []bool{true, false, false}) {
		t.Fatalf("Delete with incomplete Search = %v, %v", deleted, err)
	}
	if _, err := s.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); connect.CodeOf(err) != connect.CodeNotFound || s.LocalSeq(rt.clock.NodeID()) != 2 {
		t.Fatalf("Delete with incomplete Search did not publish: %v", err)
	}
}

func TestDirtyPeerVertexDeleteDoesNotPublishRejectedSlot(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt, executor := newStagedGraphFirstVertexRuntime(t, dir)
	executor.WithTombstoneTTL(time.Hour)
	const victim, pendingKey = "committed-victim", "unpublished-vertex"
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: victim}}); err != nil {
		t.Fatal(err)
	}

	owner, deleter := hlc.NodeID{0x45}, hlc.NodeID{0x46}
	stamp := rt.clock.Now().WallNs
	put := &pb.Mutation{Origin: owner[:], Seq: 1, Hlc: newHLC(stamp+2, owner), Op: &pb.MutationOp{
		Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: pendingKey, Value: &pb.Vertex_String_{String_: "not yet committed"},
		}}},
	}}
	original := rt.tarp.stage
	rejection := errors.New("reject newer peer Vertex Put")
	rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: rejection}
	}
	putErr := executor.ApplyMutation(ctx, put)
	rt.tarp.stage = original
	if !errors.Is(putErr, rejection) || executor.LocalSeq(owner) != 0 {
		t.Fatalf("peer Put = %v, seq %d", putErr, executor.LocalSeq(owner))
	}

	request := &pb.DeleteVerticesRequest{Keys: []string{victim, pendingKey, victim}}
	deadline := time.Unix(0, stamp+1).Add(time.Minute)
	del := &pb.Mutation{Origin: deleter[:], Seq: 1, Hlc: newHLC(stamp+1, deleter), TombstoneExpiration: timestamppb.New(deadline),
		Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: request}}}
	if err := executor.ApplyMutation(ctx, del); err != nil || executor.LocalSeq(deleter) != 1 || executor.LocalSeq(owner) != 0 {
		t.Fatalf("peer Delete = %v, origins %d/%d", err, executor.LocalSeq(deleter), executor.LocalSeq(owner))
	}
	if _, exists := rt.graph.GetVertex(pendingKey); !exists {
		t.Fatal("rejected Delete slot changed the applied view")
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, executor = newStagedGraphFirstVertexRuntime(t, dir)
	if executor.LocalSeq(owner) != 0 || executor.LocalSeq(deleter) != 1 {
		t.Fatalf("reopened origin positions %d/%d", executor.LocalSeq(owner), executor.LocalSeq(deleter))
	}
	for _, key := range request.Keys[:2] {
		if v, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("reopened Vertex %q was unexpectedly present: %v, %v", key, v, err)
		}
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		victimFloor := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: victim}
		floor, found, err := rows.GetFloor(snap, gen, victimFloor)
		if err != nil || !found || floor.HLC != hlcFromProto(del.Hlc) || !floor.Expiration.Equal(deadline) {
			t.Fatalf("accepted Delete floor = %+v, %t, %v", floor, found, err)
		}
		victimFloor.Key = pendingKey
		if _, found, err := rows.GetFloor(snap, gen, victimFloor); err != nil || found {
			t.Fatalf("rejected Delete slot left a durable floor: %t, %v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := executor.ApplyMutation(ctx, put); err != nil || executor.LocalSeq(owner) != 1 {
		t.Fatalf("peer Put replay = %v, seq %d", err, executor.LocalSeq(owner))
	}
	got, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: pendingKey})
	if err != nil || got.GetVertex().GetString_() != "not yet committed" {
		t.Fatalf("peer Put replay payload = %v, %v", got, err)
	}
}

func TestPendingPeerFloorFreeVertexDeleteSelectsBeforeOverlappingWrites(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	runtime, executor := newStagedGraphFirstVertexRuntime(t, dir)
	const key = "shared"
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: key, Value: &pb.Vertex_String_{String_: "seed"},
	}}); err != nil {
		t.Fatal(err)
	}
	deleteOrigin, putOrigin, otherOrigin := hlc.NodeID{2}, hlc.NodeID{3}, hlc.NodeID{4}
	at := runtime.clock.Now().WallNs
	remove := &pb.Mutation{Origin: deleteOrigin[:], Seq: 1, Hlc: newHLC(at, deleteOrigin),
		Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: &pb.DeleteVerticesRequest{
			Keys: []string{key, key, "missing"},
		}}}}
	put := func(origin hlc.NodeID, key, value string) *pb.Mutation {
		return &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: newHLC(at+1, origin),
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
				Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}},
			}}}}
	}
	restore := runtime.tarp.stage
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject floor-free peer Delete")}
	runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := restore(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		return rejected
	}
	for range 2 {
		if err := executor.ApplyMutation(ctx, remove); connect.CodeOf(err) != connect.CodeUnavailable || executor.LocalSeq(deleteOrigin) != 0 {
			t.Fatalf("original peer Delete rejection = %v, seq=%d", err, executor.LocalSeq(deleteOrigin))
		}
	}
	runtime.tarp.stage = restore
	pending := executor.pendingMutations[deleteOrigin][1]
	if pending == nil || !pending.applied {
		t.Fatalf("peer Delete was not retained for exact repair: %+v", pending)
	}
	replacement := put(putOrigin, key, "peer replacement")
	if err := executor.ApplyMutation(ctx, replacement); connect.CodeOf(err) != connect.CodeUnavailable || executor.LocalSeq(putOrigin) != 0 {
		t.Fatalf("overlapping peer Put went ahead of the rejected Delete: %v, seq=%d", err, executor.LocalSeq(putOrigin))
	}
	if queued := executor.pendingMutations[putOrigin][1]; queued == nil || queued.applied {
		t.Fatalf("overlapping peer did not stay unapplied: %+v", queued)
	}
	if _, err := executor.PutVertex(ctx, replacement.GetOp().GetPutVertex()); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("overlapping local Put was allowed to publish: %v", err)
	}
	id := graphcache.ContribID{7}
	if _, err := executor.AddEdge(ctx, &pb.AddEdgeRequest{
		Edge: &pb.Edge{Tail: key, Head: "implicit", Weight: 1}, ContribId: id[:],
	}); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("overlapping local implicit Add was allowed to publish: %v", err)
	}
	if err := executor.ApplyMutation(ctx, put(otherOrigin, "other", "disjoint")); err != nil {
		t.Fatalf("disjoint peer Put did not publish: %v", err)
	}
	if effect, ok := pending.walOp.(*graphDeleteEffectEnvelope); !ok || effect.vertexAbsence == nil ||
		!slices.Equal(effect.AcceptedIndexes, []uint32{0, 1, 2}) {
		t.Fatalf("peer Delete did not retain exact absence and request slots: %+v", pending.walOp)
	}
	if err := executor.ApplyMutation(ctx, remove); err != nil || executor.LocalSeq(deleteOrigin) != 1 {
		t.Fatalf("original peer Delete repair = %v", err)
	}
	if _, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("original peer Delete did not select physical absence: %v", err)
	}
	if err := executor.ApplyMutation(ctx, replacement); err != nil || executor.LocalSeq(putOrigin) != 1 {
		t.Fatalf("peer Put after original Delete = %v", err)
	}
	_, follower := openTarpTestGraph(t, t.TempDir(), 16, hlc.NodeID{9}, graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour))
	if err := runtime.log.VisitRetained(func(entry mutationlog.Entry) error {
		mutation, ok := graphMutationFromLog(entry.Op)
		if !ok {
			t.Fatalf("missing relayed operation at %d", entry.Seq)
		}
		return follower.ApplyMutation(ctx, mutation)
	}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	_, reopened := newStagedGraphFirstVertexRuntime(t, dir)
	for _, receiver := range []*Executor{follower, reopened} {
		got, err := receiver.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		if err != nil || got.GetVertex().GetString_() != "peer replacement" {
			t.Fatalf("relay or reopen selected a different Vertex: %v/%v", got, err)
		}
	}
}

func TestRejectedLocalD3PutKeepsApprovedExactTerminalEffect(t *testing.T) {
	t.Run("singleton repeats prepare", func(t *testing.T) {
		checkRejectedLocalD3PutWithFloor(t, []string{"terminal"}, []string{"terminal"}, "", false, 0, true)
	})
	t.Run("batch", func(t *testing.T) {
		checkRejectedLocalD3Put(t, []string{"terminal", "other"}, []string{"terminal", "other", "terminal"}, "", false)
	})
	t.Run("mixed", func(t *testing.T) {
		checkRejectedLocalD3Put(t, []string{"terminal", "live"}, []string{"live", "terminal"}, "live", false)
	})
	t.Run("mixed with newer live owner", func(t *testing.T) {
		checkRejectedLocalD3Put(t, []string{"terminal", "live"}, []string{"live", "terminal"}, "live", true)
	})
	t.Run("same key live then D3", func(t *testing.T) {
		checkRejectedLocalD3Put(t, []string{"terminal"}, []string{"terminal", "terminal"}, "", false, 0)
	})
	t.Run("same key D3 then live", func(t *testing.T) {
		checkRejectedLocalD3Put(t, []string{"terminal"}, []string{"terminal", "terminal"}, "terminal", false, 1)
	})
	t.Run("mixed live clears committed D3", func(t *testing.T) {
		checkRejectedLocalD3PutWithFloor(t, []string{"terminal", "live"}, []string{"terminal", "live", "live"}, "live", false, graphstore.VertexBarrier, false, 2)
	})
	t.Run("mixed live clears committed D4", func(t *testing.T) {
		checkRejectedLocalD3PutWithFloor(t, []string{"terminal", "live"}, []string{"terminal", "live"}, "live", false, graphstore.VertexTombstone, false, 1)
	})
}

func checkRejectedLocalD3Put(t *testing.T, keys, wireKeys []string, liveKey string, supersedeLive bool, liveSlots ...int) {
	t.Helper()
	checkRejectedLocalD3PutWithFloor(t, keys, wireKeys, liveKey, supersedeLive, 0, false, liveSlots...)
}

func checkRejectedLocalD3PutWithFloor(t *testing.T, keys, wireKeys []string, liveKey string, supersedeLive bool, predecessor graphstore.FloorKind, repeatPrepare bool, liveSlots ...int) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	rt, s := newStagedGraphFirstVertexRuntime(t, dir)
	derived, err := tarpstorage.OpenSearch(ctx, t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = derived.Close() }()
	config := tarpSearchStartup{
		corpus: "local-terminal", fingerprint: "local-terminal/v1",
		project:        func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
		analyzer:       search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil),
		maxChangeBytes: 1 << 20, maxChangeKeys: 64,
	}
	if _, err := rt.tarp.openDiskSearch(ctx, derived, config); err != nil {
		t.Fatal(err)
	}
	rt.tarp.diskAdmission = true
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	vertex := func(key, value string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
	}
	initial := make([]*pb.Vertex, 0, len(keys))
	for _, key := range keys {
		if predecessor != 0 && key == liveKey {
			continue
		}
		initial = append(initial, vertex(key, "selected before Put "+key))
	}
	if _, err := s.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: initial}); err != nil {
		t.Fatal(err)
	}
	var priorFloor graphstore.Floor
	if predecessor != 0 {
		s.WithTombstoneTTL(time.Hour)
		prior, deadline := peerTerminalVertexMutation(hlc.NodeID{6}, rt.clock.Now().WallNs, liveKey, predecessor)
		priorFloor = graphstore.Floor{HLC: hlcFromProto(prior.GetHlc()), Expiration: deadline}
		if err := s.ApplyMutation(ctx, prior); err != nil {
			t.Fatal(err)
		}
	}
	old, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	preimages := make(map[string]graphstore.Vertex[[]byte], len(keys))
	for _, key := range keys {
		preimage, found, err := rows.GetVertexBytes(old.Snapshot, old.Generation, key)
		if err != nil || found != (predecessor == 0 || key != liveKey) {
			t.Fatalf("old pinned Vertex %q: %t, %v", key, found, err)
		}
		if found {
			preimages[key] = preimage
		}
	}
	searchBefore, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation)
	if err != nil {
		t.Fatal(err)
	}
	relayBefore, err := rt.TarpBackupWitness(old.Snapshot, old.Generation)
	if err != nil {
		t.Fatal(err)
	}
	checkOldPublication := func(view *graphstore.ReadView) {
		t.Helper()
		searchCut, err := readTarpSearchCut(ctx, view.Snapshot, view.Generation)
		if err != nil || searchCut != searchBefore {
			t.Fatalf("original Graph cut changed its Search journal: %+v, %v", searchCut, err)
		}
		relay, err := rt.TarpBackupWitness(view.Snapshot, view.Generation)
		if err != nil || relay != relayBefore || view.Revision != old.Revision {
			t.Fatalf("original Graph cut changed its relay or revision: %+v, %d, %v", relay, view.Revision, err)
		}
	}
	stage := rt.tarp.stage
	const beforeAdmission, afterAdmission, allowRepair = 0, 1, 2
	fault := beforeAdmission
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject before Search admission")}
	var originalApproval *localVertexWALApproval
	var originalEffect mutationlog.MutationOp
	prepares := 0
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		local, ok := writer.(*localVertexWALWriter)
		if !ok {
			return nil
		}
		if local.repairing() {
			if local.approval != originalApproval || !local.approval.diskApproved {
				t.Fatal("repair did not use the original Disk Search approval")
			}
			effect := local.approval.effect.(*graphPutEffectEnvelope)
			if scoped, ok := local.StorageRowWriter.(*storedVertexWALWrite); !ok || scoped.owner != effect.ownedVertices {
				t.Fatal("repair did not use the original exact terminal owner")
			}
			if fault == afterAdmission {
				return rejected
			}
			return nil
		}
		if local.approval != nil || local.search != (localVertexWALSearchAttempt{}) {
			t.Fatal("repeatable preparation observed pending approval or returned attempt evidence")
		}
		if fault == beforeAdmission {
			prepares++
			if repeatPrepare && prepares == 1 {
				// Force GraphStore to prepare again on its original pin. The
				// first prepare passes real Disk Search admission, and the
				// second one fails before reaching that check.
				key, value := tarpServiceKey(gen, 0xff), []byte{1}
				for range tarp.MaxWriteBatchEntries {
					batch.Put(key, value)
				}
				return nil
			}
			return rejected
		}
		if fault == afterAdmission {
			originalEffect = local.effect
			// The update records the oversized-row error internally. Search
			// can still approve the real Vertex removal before Tarp refuses
			// this batch. The service row can never select.
			batch.Put(tarpServiceKey(gen, 0xff), make([]byte, 33<<20))
		}
		return nil
	}
	expiration := timestamppb.New(time.Now().Add(-time.Minute))
	request := &pb.PutVerticesRequest{}
	var live *pb.Vertex
	isLive := func(i int) bool {
		if len(liveSlots) != 0 {
			return slices.Contains(liveSlots, i)
		}
		return wireKeys[i] == liveKey
	}
	for i, key := range wireKeys {
		item := vertex(key, "never stored")
		item.Expiration = expiration
		if isLive(i) {
			text := "accepted live"
			if key != liveKey {
				text = "intermediate live"
			}
			item = vertex(key, text)
			item.Expiration = timestamppb.New(time.Now().Add(time.Hour))
			if key == liveKey {
				live = item
			}
		}
		request.Vertices = append(request.Vertices, item)
	}
	wantLive := 0
	if live != nil {
		wantLive = 1
	}
	attempt := func() error {
		if len(wireKeys) == 1 {
			_, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: request.Vertices[0]})
			return err
		}
		_, err := s.PutVertices(ctx, request)
		return err
	}
	if err := attempt(); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("rejected terminal Put before Search approval = %v", err)
	}
	if repeatPrepare && prepares != 2 {
		t.Fatalf("repeated prepare ran %d times, want two", prepares)
	}
	local := rt.clock.NodeID()
	if rt.graph.VertexCount() != len(initial) || s.pendingLocalMutation != nil ||
		s.LocalSeq(local) != 1 || s.publicationFaultCount != 0 {
		t.Fatal("failure before Search approval escaped graph rollback")
	}
	for _, key := range keys {
		if _, present := rt.graph.GetVertex(key); present != (predecessor == 0 || key != liveKey) {
			t.Fatalf("rollback changed Vertex membership for %q", key)
		}
	}
	fault = afterAdmission
	if err := attempt(); connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, tarp.ErrTooLarge) {
		t.Fatalf("rejected terminal Put after Search approval = %v", err)
	}
	pending := s.pendingLocalMutation
	if pending == nil || !pending.applied || pending.walOp != originalEffect ||
		pending.vertexApproval == nil || pending.vertexApproval.effect != originalEffect ||
		!pending.vertexApproval.diskApproved || s.LocalSeq(local) != 1 || rt.graph.VertexCount() != wantLive {
		t.Fatal("definite failure did not retain the originally approved applied effect")
	}
	originalApproval = pending.vertexApproval
	envelope, ok := pending.walOp.(*graphPutEffectEnvelope)
	entries := pending.mutation.GetOp().GetReplicatedPutVertices().GetEntries()
	if !ok || len(entries) != len(wireKeys) || len(envelope.Accepted) != len(wireKeys) {
		t.Fatalf("terminal Put lost accepted barrier slots: %+v", pending.walOp)
	}
	for i, key := range wireKeys {
		kind, matches := graphPutEffectBarrier, entries[i].GetCausalBarrier().GetKey() == key
		if isLive(i) {
			kind, matches = graphPutEffectLive, graphstorage.EqualVertexBytes(entries[i].GetLive(), request.Vertices[i])
		}
		if !matches || envelope.Accepted[i] != (graphPutAcceptedEffect{Index: uint32(i), Kind: kind}) {
			t.Fatalf("Put changed accepted slot %d for %q", i, key)
		}
	}
	original, err := encodeRelayRecord(envelope, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if key == liveKey {
			continue
		}
		if err := rt.GraphStore().UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, b graphstore.Writer) error {
			return rt.graph.StoreRows(ctx, rows, snap, b, gen, graphcache.StorageKeys[string]{Vertices: []string{key}})
		}); !errors.Is(err, graphcache.ErrStoredVertexAbsencePending) {
			t.Fatalf("generic writer could select pending local D3 for %q: %v", key, err)
		}
	}
	owner := envelope.ownedVertices
	if owner == nil || len(owner.items) != len(keys) || (owner.absence == nil) != (wantLive == len(keys)) {
		t.Fatalf("original WAL lacks the final per-key scope: %+v", owner)
	}
	if err := attempt(); connect.CodeOf(err) != connect.CodeUnavailable ||
		s.pendingLocalMutation != pending || s.LocalSeq(local) != 1 {
		t.Fatalf("rejected repair replaced or advanced the original local owner: %v", err)
	}
	expectedLive, expectedLiveStamp := live, hlcFromProto(envelope.Mutation.GetHlc())
	searchChanges := uint64(2) // Original repair plus the next fresh local Put.
	checkKey := func(view *graphstore.ReadView, key string, selected bool) {
		t.Helper()
		preimage, wasPresent := preimages[key]
		got, present, err := rows.GetVertexBytes(view.Snapshot, view.Generation, key)
		wantPresent := !selected && wasPresent || selected && key == liveKey
		if err != nil || present != wantPresent || !selected && wasPresent && (got.HLC != preimage.HLC ||
			!got.Expiration.Equal(preimage.Expiration) || !bytes.Equal(got.Value, preimage.Value)) {
			t.Fatalf("primary %q after selection=%t: %+v, %t, %v", key, selected, got, present, err)
		}
		if selected && key == liveKey {
			value, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
			if err != nil || !found || !graphstorage.EqualVertexBytes(value.Value, expectedLive) ||
				got.HLC != expectedLiveStamp || !got.Expiration.Equal(prototime.Expiration(expectedLive.GetExpiration())) {
				t.Fatalf("mixed live postimage: %+v, %t, %v", value, found, err)
			}
		}
		meta, projected, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, key)
		if err != nil || projected != present || present && (meta.HLC != got.HLC || !meta.Expiration.Equal(got.Expiration)) {
			t.Fatalf("metadata after selection=%t: %+v, %t, %v", selected, meta, projected, err)
		}
		for _, kind := range []graphstore.FloorKind{graphstore.VertexBarrier, graphstore.VertexTombstone} {
			want := graphstore.Floor{}
			if !selected && key == liveKey && kind == predecessor {
				want = priorFloor
			} else if selected && key != liveKey && kind == graphstore.VertexBarrier {
				want.HLC = hlcFromProto(envelope.Mutation.GetHlc())
			}
			f, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: kind, Key: key})
			if err != nil || found != (want.HLC != (hlc.Timestamp{})) || f.HLC != want.HLC || !f.Expiration.Equal(want.Expiration) {
				t.Fatalf("floor %d for %q after selection=%t: %+v/%t/%v", kind, key, selected, f, found, err)
			}
		}
	}
	check := func(view *graphstore.ReadView, selected bool) {
		t.Helper()
		for _, key := range keys {
			checkKey(view, key, selected)
		}
	}
	checkCommitted := func(runtime *ServingRuntime, selected bool) {
		t.Helper()
		if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			check(view, selected)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		check(view, false)
		checkOldPublication(view)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var deferred *pb.Mutation
	if predecessor != 0 {
		peer, independent := hlc.NodeID{3}, hlc.NodeID{7}
		wall := envelope.Mutation.GetHlc().GetWallNs()
		deferred = &pb.Mutation{
			Origin: peer[:], Seq: 1, Hlc: newHLC(wall+1, peer),
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
				Vertex: vertex(liveKey, "newer peer"),
			}}},
		}
		if err := s.ApplyMutation(ctx, deferred); connect.CodeOf(err) != connect.CodeUnavailable || s.LocalSeq(peer) != 0 {
			t.Fatalf("newer peer crossed the original live floor clear: %v", err)
		}
		if applied := s.pendingMutations[peer][1]; applied == nil || applied.applied {
			t.Fatal("deferred peer already applied a warm postimage")
		}
		disjoint, _ := peerTerminalVertexMutation(independent, wall+2, "independent-floor", graphstore.VertexBarrier)
		if err := s.ApplyMutation(ctx, disjoint); err != nil || s.LocalSeq(independent) != 1 {
			t.Fatalf("disjoint peer could not publish during the original Put fault: %v", err)
		}
		checkCommitted(rt, false)
	}
	if supersedeLive {
		peer := hlc.NodeID{3}
		expectedLive = vertex(liveKey, "newer peer value")
		newer := &pb.Mutation{
			Origin: peer[:], Seq: 1, Hlc: newHLC(envelope.Mutation.GetHlc().GetWallNs()+1, peer),
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: expectedLive}}},
		}
		expectedLiveStamp = hlcFromProto(newer.GetHlc())
		if err := s.ApplyMutation(ctx, newer); err != nil || s.LocalSeq(peer) != 1 || s.pendingLocalMutation != pending {
			t.Fatalf("newer peer could not independently supersede the owned live key: %v", err)
		}
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			checkKey(view, keys[0], false)
			checkKey(view, liveKey, true)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		searchChanges++
	}
	var beforeRepair tarpSearchCut
	var relayBeforeRepair TarpBackupWitness
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		var err error
		beforeRepair, err = readTarpSearchCut(ctx, view.Snapshot, view.Generation)
		if err != nil {
			return err
		}
		relayBeforeRepair, err = rt.TarpBackupWitness(view.Snapshot, view.Generation)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	fault = allowRepair
	// The new local Put selects the old owner before obtaining its own
	// Search approval. Its key and postimage are independent.
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex("new", "independent")}); err != nil {
		t.Fatalf("repair before next local Put: %v", err)
	}
	if s.pendingLocalMutation != nil || s.LocalSeq(local) != 3 || rt.graph.VertexCount() != wantLive+1 || rt.graph.VertexHLCCount() != 0 {
		t.Fatal("repair changed an unrelated graph effect or skipped relay position")
	}
	probe := errors.New("terminal custody released")
	if err := rt.GraphStore().UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
		if err := rt.graph.StoreRows(ctx, rows, snap, batch, gen, graphcache.StorageKeys[string]{Vertices: []string{keys[0]}}); err != nil {
			return err
		}
		return probe
	}); !errors.Is(err, probe) {
		t.Fatalf("successful mixed repair retained terminal custody: %v", err)
	}
	check(old, false)
	checkOldPublication(old)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		check(view, true)
		after, err := readTarpSearchCut(ctx, view.Snapshot, view.Generation)
		if err != nil || after.last != searchBefore.last+searchChanges {
			t.Fatalf("repair and next Write did not each publish the expected Search change: %+v, %v", after, err)
		}
		relay, err := rt.TarpBackupWitness(view.Snapshot, view.Generation)
		if err != nil || relay.LocalSeq != relayBeforeRepair.LocalSeq+2 {
			t.Fatalf("repair and next Write did not each publish the expected relay entry: %+v, %v", relay, err)
		}
		repairKeys := slices.Clone(keys)
		if supersedeLive {
			repairKeys = slices.DeleteFunc(repairKeys, func(key string) bool { return key == liveKey })
		}
		slices.Sort(repairKeys)
		checkSearchJournalPublications(t, view, beforeRepair, after,
			searchJournalPublication{digest: tarpEntryDigest(relayBeforeRepair.Digest, relayBeforeRepair.LocalSeq+1, original), keys: repairKeys},
			searchJournalPublication{digest: relay.Digest, keys: []string{"new"}},
		)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	checkSearch := func(executor *Executor) {
		t.Helper()
		if len(liveSlots) == 0 {
			return
		}
		for _, term := range []string{"selected", "intermediate", "accepted"} {
			capture, err := (searchReader{service: executor}).Capture(ctx, query.Spec{Query: term, Limit: 5})
			want := 0
			if term == "accepted" && liveKey != "" {
				want = 1
			}
			if err != nil || capture.BackendError != nil || len(capture.Hits) != want ||
				want != 0 && capture.Hits[0].GetKey() != liveKey {
				t.Fatalf("Search %q selected the wrong final postimage: %+v, %v", term, capture, err)
			}
		}
	}
	checkSearch(s)
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, receiver := newStagedGraphFirstVertexRuntime(t, dir)
	if _, err := reopened.tarp.openDiskSearch(ctx, derived, config); err != nil {
		t.Fatal(err)
	}
	checkCommitted(reopened, true)
	checkSearch(receiver)
	if receiver.LocalSeq(local) != 3 || reopened.graph.VertexCount() != wantLive+1 ||
		supersedeLive && receiver.LocalSeq(hlc.NodeID{3}) != 1 {
		t.Fatal("reopen changed the local or superseding origin, or graph count")
	}
	var matched bool
	if err := reopened.log.VisitRetained(func(entry mutationlog.Entry) error {
		if m, ok := graphMutationFromLog(entry.Op); ok && hlc.NodeID(m.GetOrigin()) == local && m.GetSeq() == 2 {
			payload, err := encodeRelayRecord(entry.Op, 0)
			if err != nil || !bytes.Equal(payload, original) {
				t.Fatalf("reopened relay changed original local D3 Put bytes: %v", err)
			}
			matched = true
		}
		return nil
	}); err != nil || !matched {
		t.Fatalf("original local D3 Put relay not found: %t, %v", matched, err)
	}
	peer := hlc.NodeID{2}
	newer := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: newHLC(envelope.Mutation.GetHlc().GetWallNs()+1, peer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: vertex(keys[0], "newer"),
		}}},
	}
	if err := receiver.ApplyMutation(ctx, newer); err != nil || receiver.LocalSeq(peer) != 1 {
		t.Fatalf("newer Put could not publish after D3 repair and reopen: %v", err)
	}
	if deferred != nil {
		if err := receiver.ApplyMutation(ctx, deferred); err != nil || receiver.LocalSeq(hlc.NodeID{3}) != 1 {
			t.Fatalf("deferred peer could not publish after the original live floor clear: %v", err)
		}
	}
}

func TestRejectedLocalD4DeleteOwnsExactCommittedAbsence(t *testing.T) {
	t.Run("singleton", func(t *testing.T) { checkRejectedLocalD4Delete(t, false) })
	t.Run("batch", func(t *testing.T) { checkRejectedLocalD4Delete(t, true) })
}

func checkRejectedLocalD4Delete(t *testing.T, batch bool) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	rt, s := newStagedGraphFirstVertexRuntime(t, dir)
	s.WithTombstoneTTL(time.Hour)
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	const key, other, newer, missing = "shared", "other", "newer", "missing"
	futurePeer := hlc.NodeID{6}
	vertex := func(key string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "selected before Delete " + key}}
	}
	wireKeys, ownedKeys, seed := []string{key}, []string{key}, []*pb.Vertex{vertex(key)}
	accepted, existed := []uint32{0}, []bool{true}
	survives := 0
	if batch {
		wireKeys = []string{key, newer, other, key, missing}
		ownedKeys = []string{key, other, missing}
		seed = append(seed, vertex(other))
		accepted, existed = []uint32{0, 2, 3, 4}, []bool{true, false, true, false, false}
		survives = 1
	}
	if _, err := s.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: seed}); err != nil {
		t.Fatal(err)
	}
	if batch {
		// GraphOnly retains a peer's original HLC in its Vertex while the
		// local clock clamps remote skew. The Delete must skip that slot.
		m := &pb.Mutation{
			Origin: futurePeer[:], Seq: 1, Hlc: newHLC(time.Now().Add(time.Hour).UnixNano(), futurePeer),
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: vertex(newer)}}},
		}
		if err := s.ApplyMutation(ctx, m); err != nil || s.LocalSeq(futurePeer) != 1 {
			t.Fatalf("seed future peer Vertex: %v", err)
		}
	}
	old, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	preimages := make(map[string]graphstore.Vertex[[]byte], len(wireKeys))
	for _, k := range wireKeys {
		preimage, found, err := rows.GetVertexBytes(old.Snapshot, old.Generation, k)
		if err != nil || found != (k != missing) {
			t.Fatalf("old pinned Vertex %q: %t, %v", k, found, err)
		}
		if found {
			preimages[k] = preimage
		}
	}
	stage := rt.tarp.stage
	admitted := false
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject original local D4 Delete")}
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		if local, ok := writer.(*localVertexWALWriter); ok {
			if effect, ok := local.effect.(*graphDeleteEffectEnvelope); ok {
				if local.repairing() {
					if owned, ok := local.StorageRowWriter.(*storedVertexWALWrite); !ok || owned.owner != effect.ownedVertices {
						t.Fatal("retry did not use the original exact owner")
					}
				} else {
					tx, ok := local.StorageRowWriter.(*graphcache.VertexDeleteTransaction[string, *pb.Vertex])
					if !ok || tx.StoredAbsence() != nil || effect.ownedVertices != nil {
						t.Fatal("fresh Delete published through an already-armed owner")
					}
					if !slices.Equal(tx.Result().Existed(), existed) {
						t.Fatalf("fresh Delete changed existed flags: %v", tx.Result())
					}
				}
				if !admitted {
					return &mutationlog.DefiniteWALAbort{Cause: rejectedLocalGraphWrite{}}
				}
				return rejected
			}
		}
		return nil
	}
	attempt := func() error {
		if !batch {
			_, err := s.DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: key})
			return err
		}
		_, err := s.DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: wireKeys})
		return err
	}
	if err := attempt(); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("rejected Delete admission = %v", err)
	}
	if _, live := rt.graph.GetVertex(key); !live || rt.graph.VertexCount() != len(seed)+survives ||
		s.pendingLocalMutation != nil || s.publicationFaultCount != 0 || s.LocalSeq(rt.clock.NodeID()) != 1 {
		t.Fatal("rollback after policy rejection retained the local absence or changed its original frontier")
	}
	admitted = true
	if err := attempt(); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("rejected local Delete = %v", err)
	}
	pending := s.pendingLocalMutation
	if pending == nil || !pending.applied || s.LocalSeq(rt.clock.NodeID()) != 1 || rt.graph.VertexCount() != survives {
		t.Fatalf("expected graph-first applied Delete at original relay frontier, pending=%+v", pending)
	}
	envelope, ok := pending.walOp.(*graphDeleteEffectEnvelope)
	if !ok || !slices.Equal(envelope.AcceptedIndexes, accepted) ||
		!slices.Equal(envelope.Mutation.GetOp().GetDeleteVertices().GetKeys(), wireKeys) {
		t.Fatalf("original local Delete lost its accepted wire slot: %+v", pending.walOp)
	}
	original, err := encodeRelayRecord(envelope, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range ownedKeys {
		if err := rt.GraphStore().UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, b graphstore.Writer) error {
			return rt.graph.StoreRows(ctx, rows, snap, b, gen, graphcache.StorageKeys[string]{Vertices: []string{k}})
		}); !errors.Is(err, graphcache.ErrStoredVertexAbsencePending) {
			t.Fatalf("generic writer could select the pending local Delete for %q: %v", k, err)
		}
	}
	if err := attempt(); connect.CodeOf(err) != connect.CodeUnavailable || s.pendingLocalMutation != pending {
		t.Fatalf("repeat failure replaced the original local owner: %v", err)
	}
	peerPut := func(peer hlc.NodeID, key, text string) *pb.Mutation {
		return &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: newHLC(envelope.Mutation.GetHlc().GetWallNs()+1, peer),
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
				Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: text}},
			}}}}
	}
	replacement, disjoint := peerPut(hlc.NodeID{2}, key, "replacement"), peerPut(hlc.NodeID{3}, "disjoint", "other owner")
	if err := s.ApplyMutation(ctx, replacement); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("overlapping peer Put escaped the pending local absence: %v", err)
	}
	if waiting := s.pendingMutations[hlc.NodeID{2}][1]; waiting == nil || waiting.applied {
		t.Fatalf("overlap did not wait in the unapplied queue: %+v", waiting)
	}
	edgeChange := func(origin hlc.NodeID, protected bool) *pb.Mutation {
		id := graphcache.ContribID{origin[0]}
		return &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: newHLC(replacement.GetHlc().GetWallNs(), origin),
			Op: &pb.MutationOp{NoEndpointCreation: protected, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
				Edge: &pb.Edge{Tail: key, Head: "disjoint", Weight: 2}, ContribId: id[:],
			}}}}
	}
	implicitEdge, protectedEdge := edgeChange(hlc.NodeID{4}, false), edgeChange(hlc.NodeID{5}, true)
	if err := s.ApplyMutation(ctx, implicitEdge); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("implicit Edge escaped the pending local absence: %v", err)
	}
	if waiting := s.pendingMutations[hlc.NodeID{4}][1]; waiting == nil || waiting.applied || s.LocalSeq(hlc.NodeID{4}) != 0 {
		t.Fatalf("implicit Edge changed applied or durable state: %+v", waiting)
	}
	if err := s.ApplyMutation(ctx, protectedEdge); err != nil || s.LocalSeq(hlc.NodeID{5}) != 1 {
		t.Fatalf("endpoint-preserving peer Edge could not durably publish: %v", err)
	}
	if err := s.ApplyMutation(ctx, disjoint); err != nil || s.LocalSeq(hlc.NodeID{3}) != 1 {
		t.Fatalf("disjoint peer could not durably publish: %v", err)
	}
	checkKey := func(view *graphstore.ReadView, k string, selected bool) {
		t.Helper()
		preimage, presentBefore := preimages[k]
		removed := selected && k != newer
		wantPresent := presentBefore && !removed
		v, found, err := rows.GetVertexBytes(view.Snapshot, view.Generation, k)
		if err != nil || found != wantPresent || found && (v.HLC != preimage.HLC ||
			!v.Expiration.Equal(preimage.Expiration) || !bytes.Equal(v.Value, preimage.Value)) {
			t.Fatalf("primary %q after selection=%t: %t, %v", k, selected, found, err)
		}
		got, metaFound, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, k)
		if err != nil || metaFound != found || found && (got.HLC != v.HLC || !got.Expiration.Equal(v.Expiration)) {
			t.Fatalf("metadata %q after selection=%t: %+v, %t, %v", k, selected, got, metaFound, err)
		}
		floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: k})
		if err != nil || found != removed || found && (floor.HLC != hlcFromProto(envelope.Mutation.GetHlc()) ||
			!floor.Expiration.Equal(envelope.Mutation.GetTombstoneExpiration().AsTime())) {
			t.Fatalf("D4 for %q after selection=%t: %+v, %t, %v", k, selected, floor, found, err)
		}
		if _, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: k}); err != nil || found {
			t.Fatalf("unexpected D3 for %q: %t, %v", k, found, err)
		}
	}
	check := func(view *graphstore.ReadView, selected bool) {
		t.Helper()
		for _, k := range ownedKeys {
			checkKey(view, k, selected)
		}
		if batch {
			checkKey(view, newer, selected)
		}
	}
	checkCommitted := func(runtime *ServingRuntime, selected bool) {
		t.Helper()
		if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			check(view, selected)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkCommitted(rt, false)
	rt.tarp.stage = stage
	// A new local write must repair the original Delete first.
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "local"}}); err != nil {
		t.Fatalf("original local Delete repair: %v", err)
	}
	local := rt.clock.NodeID()
	if s.pendingLocalMutation != nil || s.LocalSeq(local) != 3 || s.LocalSeq(hlc.NodeID{2}) != 0 {
		t.Fatal("local repair advanced the wrong relay frontier")
	}
	checkCommitted(rt, true)
	check(old, false)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, receiver := newStagedGraphFirstVertexRuntime(t, dir)
	receiver.WithTombstoneTTL(time.Hour)
	checkCommitted(reopened, true)
	if receiver.LocalSeq(local) != 3 || receiver.LocalSeq(hlc.NodeID{2}) != 0 || receiver.LocalSeq(hlc.NodeID{3}) != 1 || reopened.graph.VertexCount() != 2+survives || batch && receiver.LocalSeq(futurePeer) != 1 {
		t.Fatal("reopen changed the local, deferred or disjoint frontier/count")
	}
	var matched bool
	if err := reopened.log.VisitRetained(func(entry mutationlog.Entry) error {
		if m, ok := graphMutationFromLog(entry.Op); ok && hlc.NodeID(m.GetOrigin()) == local && m.GetSeq() == 2 {
			payload, err := encodeRelayRecord(entry.Op, 0)
			if err != nil || !bytes.Equal(payload, original) {
				t.Fatalf("reopened relay changed original local Delete bytes: %v", err)
			}
			matched = true
		}
		return nil
	}); err != nil || !matched {
		t.Fatalf("original local Delete relay not found: %t, %v", matched, err)
	}
	if err := receiver.ApplyMutation(ctx, replacement); err != nil || receiver.LocalSeq(hlc.NodeID{2}) != 1 {
		t.Fatalf("newer peer could not publish after the original Delete selected: %v", err)
	}
}

func TestLocalTerminalBatchesRepairPredecessorFloors(t *testing.T) {
	t.Run("D3 clears D4", func(t *testing.T) {
		checkLocalTerminalBatchPredecessor(t, graphstore.VertexBarrier, graphstore.VertexTombstone)
	})
	t.Run("D4 clears D3", func(t *testing.T) {
		checkLocalTerminalBatchPredecessor(t, graphstore.VertexTombstone, graphstore.VertexBarrier)
	})
}

func checkLocalTerminalBatchPredecessor(t *testing.T, finalKind, previousKind graphstore.FloorKind) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	rt, s := newStagedGraphFirstVertexRuntime(t, dir)
	s.WithTombstoneTTL(time.Hour)
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	const cold, floored = "cold", "floored"
	seed := &pb.Vertex{Key: cold, Value: &pb.Vertex_String_{String_: "original"}}
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: seed}); err != nil {
		t.Fatal(err)
	}
	previous, previousDeadline := peerTerminalVertexMutation(hlc.NodeID{2}, rt.clock.Now().WallNs, floored, previousKind)
	if err := s.ApplyMutation(ctx, previous); err != nil {
		t.Fatal(err)
	}
	old, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	stage := rt.tarp.stage
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject local terminal batch")}
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		scope graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := stage(ctx, gen, snap, batch, scope, writer); err != nil {
			return err
		}
		return rejected
	}
	keys := []string{cold, floored}
	var resultErr error
	if finalKind == graphstore.VertexBarrier {
		expired := timestamppb.New(time.Now().Add(-time.Minute))
		_, resultErr = s.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
			{Key: cold, Expiration: expired}, {Key: floored, Expiration: expired},
		}})
	} else {
		_, resultErr = s.DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: keys})
	}
	if connect.CodeOf(resultErr) != connect.CodeUnavailable {
		t.Fatalf("rejected local terminal batch: %v", resultErr)
	}
	pending := s.pendingLocalMutation
	if pending == nil || rt.graph.VertexCount() != 0 {
		t.Fatal("accepted terminal batch did not remain applied")
	}
	for _, key := range keys {
		err := rt.GraphStore().UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
			return rt.graph.StoreRows(ctx, rows, snap, batch, gen, graphcache.StorageKeys[string]{Vertices: []string{key}})
		})
		if !errors.Is(err, graphcache.ErrStoredVertexAbsencePending) {
			t.Fatalf("generic writer could select pending terminal key %q: %v", key, err)
		}
	}
	frame, err := encodeRelayRecord(pending.walOp, 0)
	if err != nil {
		t.Fatal(err)
	}
	rt.tarp.stage = stage
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "next"}}); err != nil {
		t.Fatalf("original terminal repair: %v", err)
	}
	check := func(view *graphstore.ReadView, selected bool) {
		t.Helper()
		for _, key := range keys {
			v, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
			if err != nil || found != (!selected && key == cold) || found && !graphstorage.EqualVertexBytes(v.Value, seed) {
				t.Fatalf("Vertex %q after selected=%t: %+v/%t/%v", key, selected, v, found, err)
			}
			for _, kind := range []graphstore.FloorKind{previousKind, finalKind} {
				want := graphstore.Floor{}
				if selected && kind == finalKind {
					want = graphstore.Floor{HLC: hlcFromProto(pending.mutation.GetHlc()),
						Expiration: prototime.Expiration(pending.mutation.GetTombstoneExpiration())}
				} else if !selected && kind == previousKind && key == floored {
					want = graphstore.Floor{HLC: hlcFromProto(previous.GetHlc()), Expiration: previousDeadline}
				}
				f, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: kind, Key: key})
				if err != nil || found != (want.HLC != (hlc.Timestamp{})) || f.HLC != want.HLC || !f.Expiration.Equal(want.Expiration) {
					t.Fatalf("floor %d for %q after selected=%t: %+v/%t/%v", kind, key, selected, f, found, err)
				}
			}
		}
	}
	check(old, false)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, receiver := newStagedGraphFirstVertexRuntime(t, dir)
	if err := reopened.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		check(view, true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var found bool
	if err := reopened.log.VisitRetained(func(entry mutationlog.Entry) error {
		if m, ok := graphMutationFromLog(entry.Op); ok && bytes.Equal(m.GetOrigin(), pending.mutation.GetOrigin()) && m.GetSeq() == pending.mutation.GetSeq() {
			payload, err := encodeRelayRecord(entry.Op, 0)
			if err != nil || !bytes.Equal(payload, frame) {
				t.Fatalf("reopened WAL changed the terminal frame: %v", err)
			}
			found = true
		}
		return nil
	}); err != nil || !found || receiver.LocalSeq(reopened.clock.NodeID()) != 3 {
		t.Fatalf("reopened terminal WAL/frontier: %t, %v", found, err)
	}
}

func TestDisjointPendingPeerD3OwnersRepairInEitherOrder(t *testing.T) {
	for _, order := range [][2]int{{0, 1}, {1, 0}} {
		name := "first then second"
		if order[0] != 0 {
			name = "second then first"
		}
		t.Run(name, func(t *testing.T) {
			checkDisjointPendingPeerD3Owners(t, order)
		})
	}
}

func checkDisjointPendingPeerD3Owners(t *testing.T, order [2]int) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	rt, s := newStagedGraphFirstVertexRuntime(t, dir)
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	keys := [2]string{"first", "second"}
	peers := [2]hlc.NodeID{{2}, {3}}
	values := make([]*pb.Vertex, 0, len(keys))
	for _, key := range keys {
		values = append(values, &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "original " + key}})
	}
	if _, err := s.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: values}); err != nil {
		t.Fatal(err)
	}
	old, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	var preimages [2]graphstore.Vertex[[]byte]
	for i, key := range keys {
		before, found, err := rows.GetVertexBytes(old.Snapshot, old.Generation, key)
		if err != nil || !found {
			t.Fatalf("missing original pinned row for %q: %v", key, err)
		}
		preimages[i] = before
	}
	stage := rt.tarp.stage
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject exact peer D3 owner")}
	reject := map[string]bool{keys[0]: true, keys[1]: true}
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		scope graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := stage(ctx, gen, snap, batch, scope, writer); err != nil {
			return err
		}
		if len(scope.Vertices) == 1 && reject[scope.Vertices[0]] {
			return rejected
		}
		return nil
	}
	var mutations [2]*pb.Mutation
	var owners [2]*graphcache.StoredVertexAbsence[string, *pb.Vertex]
	var frames [2][]byte
	at := rt.clock.Now().WallNs
	checkGenericRefusal := func(key string) {
		t.Helper()
		err := rt.GraphStore().UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
			return rt.graph.StoreRows(ctx, rows, snap, batch, gen, graphcache.StorageKeys[string]{Vertices: []string{key}})
		})
		if !errors.Is(err, graphcache.ErrStoredVertexAbsencePending) {
			t.Fatalf("a generic writer could select pending D3 for %q: %v", key, err)
		}
	}
	for i, key := range keys {
		mutations[i], _ = peerTerminalVertexMutation(peers[i], at+int64(i), key, graphstore.VertexBarrier)
		if err := s.ApplyMutation(ctx, mutations[i]); connect.CodeOf(err) != connect.CodeUnavailable || s.LocalSeq(peers[i]) != 0 {
			t.Fatalf("rejected peer D3 %q advanced its original frontier: %v", key, err)
		}
		pending := s.pendingMutations[peers[i]][1]
		if pending == nil || !pending.applied {
			t.Fatalf("accepted peer D3 %q was not pending: %+v", key, pending)
		}
		// A disjoint peer must also be able to own its exact absence.
		checkGenericRefusal(key)
		owner := ownedVertexEffect(pending.walOp)
		if owner == nil || owner.absence == nil {
			t.Fatalf("pending peer D3 %q lost its scoped owner", key)
		}
		owners[i] = owner.absence
		frames[i], err = encodeRelayRecord(pending.walOp, 0)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			target := []graphcache.VertexItem[string, *pb.Vertex]{{Key: keys[1], CausalBarrier: true}}
			s.replicationCutMu.Lock()
			_, owner, err := s.applyVertexPutsAtCut(canceled, target, hlcFromProto(mutations[0].GetHlc()), nil)
			s.replicationCutMu.Unlock()
			if owner != nil || !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled dirty D3 acquired a target owner: %+v, %v", owner, err)
			}
			if value, live := rt.graph.GetVertex(keys[1]); !live || !graphstorage.EqualVertexBytes(value, values[1]) ||
				rt.graph.VertexCount() != 1 || s.publicationFaultCount != 1 {
				t.Fatal("canceled dirty D3 changed the target or unrelated pending effect")
			}
		}
	}
	if rt.graph.VertexCount() != 0 || s.publicationFaultCount != 2 {
		t.Fatal("the pending Graph effects did not both apply")
	}
	overlap, _ := peerTerminalVertexMutation(hlc.NodeID{4}, at+2, keys[0], graphstore.VertexBarrier)
	if err := s.ApplyMutation(ctx, overlap); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("overlapping peer was admitted before the original owner: %v", err)
	}
	if waiting := s.pendingMutations[hlc.NodeID{4}][1]; waiting == nil || waiting.applied {
		t.Fatalf("overlap changed applied state: %+v", waiting)
	}
	// Neither the wrong ACK nor an attempted Snapshot selection can release
	// either owned key while both original WALs are outstanding.
	owners[0].StorageVerticesPublished(graphcache.StorageKeys[string]{Vertices: []string{keys[1]}})
	for _, key := range keys {
		checkGenericRefusal(key)
	}
	if finish, err := s.beginSnapshotInstallChecked(ctx, func() error { return nil }, nil); finish != nil || connect.CodeOf(err) != connect.CodeFailedPrecondition {
		if finish != nil {
			_ = finish(false)
		}
		t.Fatalf("Snapshot could bypass pending Vertex owners: %v", err)
	}
	if err := rt.graph.CompleteStorageRecovery(ctx); !errors.Is(err, graphcache.ErrStoredVertexAbsencePending) {
		t.Fatalf("recovery could bypass pending Vertex owners: %v", err)
	}
	candidate := rt.graph.NewStorageSnapshotCandidate()
	if install, err := rt.graph.BeginWholeStateInstall(candidate); !errors.Is(err, graphcache.ErrStoredVertexAbsencePending) {
		if install != nil {
			install.Abort()
		}
		t.Fatalf("whole-state install bypassed pending Vertex owners: %v", err)
	}
	hidden, err := rt.GraphStore().BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer hidden.Abort()
	if err := rt.graph.WriteStorageGeneration(ctx, rows, hidden); err != nil {
		t.Fatal(err)
	}
	if err := hidden.Inspect(ctx, func(_, selected graphstore.GenerationRows) error {
		recovery := rows.Recovery(selected)
		for vertex, err := range recovery.Vertices(ctx) {
			t.Fatalf("hidden generation resurrected %q: %v", vertex.Key, err)
		}
		for i, key := range keys {
			floor, found, err := recovery.GetFloor(graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key})
			if err != nil || !found || floor.HLC != hlcFromProto(mutations[i].GetHlc()) {
				t.Fatalf("hidden generation D3 for %q: %+v/%t/%v", key, floor, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	hidden.Abort()
	check := func(view *graphstore.ReadView, selected [2]bool) {
		t.Helper()
		for i, key := range keys {
			row, found, err := rows.GetVertexBytes(view.Snapshot, view.Generation, key)
			before := preimages[i]
			if err != nil || found == selected[i] || found && (row.HLC != before.HLC ||
				!row.Expiration.Equal(before.Expiration) || !bytes.Equal(row.Value, before.Value)) {
				t.Fatalf("%q primary after selections %v: %+v/%t/%v", key, selected, row, found, err)
			}
			floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key})
			if err != nil || found != selected[i] || found && floor.HLC != hlcFromProto(mutations[i].GetHlc()) {
				t.Fatalf("%q D3 after selections %v: %+v/%t/%v", key, selected, floor, found, err)
			}
		}
	}
	checkCommitted := func(runtime *ServingRuntime, selected [2]bool) {
		t.Helper()
		if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			check(view, selected)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	var selected [2]bool
	checkCommitted(rt, selected)
	for _, i := range order {
		if err := s.ApplyMutation(ctx, mutations[i]); connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("repeated WAL rejection for %q: %v", keys[i], err)
		}
		checkCommitted(rt, selected)
		reject[keys[i]] = false
		if err := s.ApplyMutation(ctx, mutations[i]); err != nil || s.LocalSeq(peers[i]) != 1 {
			t.Fatalf("original owner %q could not repair: %v", keys[i], err)
		}
		selected[i] = true
		checkCommitted(rt, selected)
		if other := 1 - i; !selected[other] {
			checkGenericRefusal(keys[other])
			if s.LocalSeq(peers[other]) != 0 || s.publicationFaultCount != 1 {
				t.Fatal("repair of the first owner advanced an unrelated origin")
			}
		}
	}
	check(old, [2]bool{})
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, receiver := newStagedGraphFirstVertexRuntime(t, dir)
	checkCommitted(reopened, [2]bool{true, true})
	if receiver.LocalSeq(peers[0]) != 1 || receiver.LocalSeq(peers[1]) != 1 || reopened.graph.VertexCount() != 0 {
		t.Fatal("reopen changed either original frontier or the final Vertex count")
	}
	var matched [2]bool
	if err := reopened.log.VisitRetained(func(entry mutationlog.Entry) error {
		if m, ok := graphMutationFromLog(entry.Op); ok {
			for i, peer := range peers {
				if hlc.NodeID(m.GetOrigin()) == peer {
					payload, err := encodeRelayRecord(entry.Op, 0)
					if err != nil || !bytes.Equal(payload, frames[i]) {
						t.Fatalf("reopened D3 frame for %q changed: %v", keys[i], err)
					}
					matched[i] = true
				}
			}
		}
		return nil
	}); err != nil || matched != ([2]bool{true, true}) {
		t.Fatalf("missing retained D3 frames: %v, %v", matched, err)
	}
}

func TestDisjointPendingPeerMixedPutsSelectOnlyOriginalRows(t *testing.T) {
	for _, variant := range []struct {
		name   string
		legacy bool
	}{{"explicit effects", false}, {"legacy slots", true}} {
		t.Run(variant.name, func(t *testing.T) {
			for _, order := range [][2]int{{0, 1}, {1, 0}} {
				t.Run([]string{"first then mixed", "mixed then first"}[order[0]], func(t *testing.T) {
					checkDisjointPendingPeerMixedPut(t, variant.legacy, order)
				})
			}
		})
	}
}

func checkDisjointPendingPeerMixedPut(t *testing.T, legacy bool, order [2]int) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	rt, s := newStagedGraphFirstVertexRuntime(t, dir)
	s.WithTombstoneTTL(time.Hour)
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	vertex := func(key, value string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
	}
	if _, err := s.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		vertex("first", "original"), vertex("terminal", "original"), vertex("skipped", "original"),
	}}); err != nil {
		t.Fatal(err)
	}
	at := rt.clock.Now().WallNs
	floor, oldDeadline := peerTerminalVertexMutation(hlc.NodeID{7}, at, "live", graphstore.VertexTombstone)
	if err := s.ApplyMutation(ctx, floor); err != nil {
		t.Fatal(err)
	}
	put := func(peer hlc.NodeID, wall int64, key, value string) *pb.Mutation {
		return &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: newHLC(wall, peer),
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: vertex(key, value)}}}}
	}
	if err := s.ApplyMutation(ctx, put(hlc.NodeID{8}, at+10, "skipped", "newer")); err != nil {
		t.Fatal(err)
	}
	ids := [2]hlc.NodeID{{2}, {3}}
	first, _ := peerTerminalVertexMutation(ids[0], at+1, "first", graphstore.VertexBarrier)
	mixed := &pb.Mutation{Origin: ids[1][:], Seq: 1, Hlc: newHLC(at+2, ids[1]), Op: &pb.MutationOp{}}
	live := vertex("live", "final payload")
	var skipped uint32
	if legacy {
		expired := func(key string) *pb.Vertex {
			v := vertex(key, "expired")
			v.Expiration = timestamppb.New(time.Unix(0, at).Add(-time.Minute))
			return v
		}
		mixed.Op.Op = &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
			vertex("terminal", "intermediate"), nil, expired("live"), expired("terminal"), live, vertex("skipped", "must not win"),
		}}}
		skipped = 1 // The nil slot must remain in the original wire evidence.
	} else {
		asLive := func(v *pb.Vertex) *pb.ReplicatedPutVertex {
			return &pb.ReplicatedPutVertex{Outcome: &pb.ReplicatedPutVertex_Live{Live: v}}
		}
		asBarrier := func(key string) *pb.ReplicatedPutVertex {
			return &pb.ReplicatedPutVertex{Outcome: &pb.ReplicatedPutVertex_CausalBarrier{CausalBarrier: &pb.VertexCausalBarrier{Key: key}}}
		}
		mixed.Op.Op = &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: &pb.ReplicatedPutVertices{Entries: []*pb.ReplicatedPutVertex{
			asLive(vertex("terminal", "intermediate")), asBarrier("live"), asBarrier("terminal"), asLive(live), asLive(vertex("skipped", "must not win")),
		}}}
	}
	old, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()

	stage := rt.tarp.stage
	denied := [2]bool{true, true}
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject exact peer Put")}
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer,
		scope graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := stage(ctx, gen, snap, w, scope, writer); err != nil {
			return err
		}
		if denied[0] && slices.Contains(scope.Vertices, "first") || denied[1] && slices.Contains(scope.Vertices, "terminal") {
			return rejected
		}
		return nil
	}
	mutations := [2]*pb.Mutation{first, mixed}
	for i, mutation := range mutations {
		if err := s.ApplyMutation(ctx, mutation); connect.CodeOf(err) != connect.CodeUnavailable || s.LocalSeq(ids[i]) != 0 {
			t.Fatalf("rejected Put %d changed its frontier: %v", i, err)
		}
	}
	if err := rt.GraphStore().UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return rt.graph.StoreRows(ctx, rows, snap, w, gen, graphcache.StorageKeys[string]{Vertices: []string{"terminal"}})
	}); !errors.Is(err, graphcache.ErrStoredVertexAbsencePending) {
		t.Fatalf("generic writer could select pending mixed Put terminal: %v", err)
	}
	wantAccepted := []graphPutAcceptedEffect{{0, graphPutEffectLive}, {1 + skipped, graphPutEffectBarrier},
		{2 + skipped, graphPutEffectBarrier}, {3 + skipped, graphPutEffectLive}}
	var frames [2][]byte
	for i, id := range ids {
		pending := s.pendingMutations[id][1]
		if pending == nil || !pending.applied {
			t.Fatalf("Put %d was not graph-applied: %+v", i, pending)
		}
		effect, ok := pending.walOp.(*graphPutEffectEnvelope)
		if !ok || effect.ownedVertices == nil || effect.ownedVertices.absence == nil || !proto.Equal(effect.Mutation, mutations[i]) {
			t.Fatalf("Put %d lost original WAL ownership: %+v", i, pending.walOp)
		}
		if i == 1 && !slices.Equal(effect.Accepted, wantAccepted) {
			t.Fatalf("mixed Put lost original request positions: %+v", effect)
		}
		if frames[i], err = encodeRelayRecord(pending.walOp, 0); err != nil {
			t.Fatal(err)
		}
	}
	overlapID := hlc.NodeID{9}
	overlap := put(overlapID, at+11, "live", "later")
	if err := s.ApplyMutation(ctx, overlap); connect.CodeOf(err) != connect.CodeUnavailable || s.LocalSeq(overlapID) != 0 {
		t.Fatalf("intersecting Put escaped predecessor floor custody: %v", err)
	}
	if queued := s.pendingMutations[overlapID][1]; queued == nil || queued.applied {
		t.Fatalf("intersecting Put changed applied state: %+v", queued)
	}
	check := func(view *graphstore.ReadView, selected [2]bool) {
		t.Helper()
		for i, key := range []string{"first", "terminal"} {
			v, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
			if err != nil || found == selected[i] || found && v.Value.GetString_() != "original" {
				t.Fatalf("%q row selected under wrong origin: %+v/%t/%v", key, v, found, err)
			}
			f, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key})
			if err != nil || found != selected[i] || found && f.HLC != hlcFromProto(mutations[i].GetHlc()) {
				t.Fatalf("%q D3 selected under wrong origin: %+v/%t/%v", key, f, found, err)
			}
		}
		v, found, err := rows.GetVertex(view.Snapshot, view.Generation, "live")
		if err != nil || found != selected[1] || found && (!proto.Equal(v.Value, live) || v.HLC != hlcFromProto(mixed.GetHlc())) {
			t.Fatalf("final-live row at %v: %+v/%t/%v", selected, v, found, err)
		}
		f, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "live"})
		if err != nil || found == selected[1] || found && (f.HLC != hlcFromProto(floor.GetHlc()) || !f.Expiration.Equal(oldDeadline)) {
			t.Fatalf("live predecessor D4 at %v: %+v/%t/%v", selected, f, found, err)
		}
		v, found, err = rows.GetVertex(view.Snapshot, view.Generation, "skipped")
		if err != nil || !found || v.Value.GetString_() != "newer" {
			t.Fatalf("superseded input changed its primary: %+v/%t/%v", v, found, err)
		}
	}
	var selected [2]bool
	checkActive := func(runtime *ServingRuntime) {
		t.Helper()
		if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			check(view, selected)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkActive(rt)
	for _, i := range order {
		denied[i] = false
		if err := s.ApplyMutation(ctx, mutations[i]); err != nil || s.LocalSeq(ids[i]) != 1 {
			t.Fatalf("original Put %d repair: %v", i, err)
		}
		selected[i] = true
		checkActive(rt)
	}
	check(old, [2]bool{})
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, receiver := newStagedGraphFirstVertexRuntime(t, dir)
	checkActive(reopened)
	var matched [2]bool
	if err := reopened.log.VisitRetained(func(entry mutationlog.Entry) error {
		if m, ok := graphMutationFromLog(entry.Op); ok {
			for i, id := range ids {
				if hlc.NodeID(m.GetOrigin()) == id {
					frame, err := encodeRelayRecord(entry.Op, 0)
					if err != nil || !bytes.Equal(frame, frames[i]) || receiver.LocalSeq(id) != 1 {
						t.Fatalf("reopened Put %d lost exact origin evidence: %v", i, err)
					}
					matched[i] = true
				}
			}
		}
		return nil
	}); err != nil || matched != [2]bool{true, true} {
		t.Fatalf("reopen lost original Put frames: %v/%v", matched, err)
	}
	if err := receiver.ApplyMutation(ctx, overlap); err != nil || receiver.LocalSeq(overlapID) != 1 {
		t.Fatalf("deferred Put could not retry after owner selection: %v", err)
	}
}

func TestDisjointPendingPeerD4BatchesRepairInEitherOrder(t *testing.T) {
	for _, order := range [][2]int{{0, 1}, {1, 0}} {
		t.Run([]string{"first then second", "second then first"}[order[0]], func(t *testing.T) {
			checkDisjointPendingPeerVertexDeleteBatches(t, order, true)
		})
	}
}

func TestDisjointPendingPeerFloorFreeBatchesRepairInEitherOrder(t *testing.T) {
	for _, order := range [][2]int{{0, 1}, {1, 0}} {
		t.Run([]string{"first then second", "second then first"}[order[0]], func(t *testing.T) {
			checkDisjointPendingPeerVertexDeleteBatches(t, order, false)
		})
	}
}

func checkDisjointPendingPeerVertexDeleteBatches(t *testing.T, order [2]int, withTombstone bool) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	rt, s := newStagedGraphFirstVertexRuntime(t, dir)
	s.WithTombstoneTTL(time.Hour)
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	keys := [2][]string{{"first"}, {"second", "third"}}
	peers := [2]hlc.NodeID{{2}, {3}}
	vertex := func(key, value string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
	}
	if _, err := s.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		vertex("first", "original"), vertex("second", "original"), vertex("third", "original"), vertex("keep", "old"),
	}}); err != nil {
		t.Fatal(err)
	}
	for i, kind := range []graphstore.FloorKind{graphstore.VertexBarrier, graphstore.VertexTombstone} {
		m, _ := peerTerminalVertexMutation(hlc.NodeID{byte(5 + i)}, rt.clock.Now().WallNs, keys[1][i], kind)
		if err := s.ApplyMutation(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	// A normal implicit endpoint revival preserves the previous D3 and D4.
	if _, err := s.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "second", Head: "third", Weight: 1}}); err != nil {
		t.Fatal(err)
	}
	at := rt.clock.Now().WallNs
	put := func(peer hlc.NodeID, wall int64, key, value string) *pb.Mutation {
		return &pb.Mutation{Origin: peer[:], Seq: 1, Hlc: newHLC(wall, peer),
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: vertex(key, value)}}}}
	}
	if err := s.ApplyMutation(ctx, put(hlc.NodeID{7}, at+10, "keep", "newer")); err != nil {
		t.Fatal(err)
	}
	if !withTombstone {
		// Floor-free receivers preserve an already-retained D4.
		s.WithTombstoneTTL(0)
		keys[1] = append(keys[1], "missing")
	}
	old, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	type stored struct {
		vertex graphstore.Vertex[[]byte]
		found  bool
		floor  [2]graphstore.Floor
	}
	read := func(view *graphstore.ReadView, key string) stored {
		t.Helper()
		row, found, err := rows.GetVertexBytes(view.Snapshot, view.Generation, key)
		if err != nil {
			t.Fatal(err)
		}
		result := stored{vertex: row, found: found}
		for i, kind := range []graphstore.FloorKind{graphstore.VertexBarrier, graphstore.VertexTombstone} {
			if result.floor[i], _, err = rows.GetFloor(view.Snapshot, view.Generation,
				graphstore.FloorKey[string]{Kind: kind, Key: key}); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	before := make(map[string]stored)
	for _, key := range []string{"first", "second", "third", "keep"} {
		before[key] = read(old, key)
		if !before[key].found {
			t.Fatalf("missing seed Vertex %q", key)
		}
	}
	if !withTombstone && read(old, "missing").found {
		t.Fatal("the absent request position already has a primary")
	}
	if before["second"].floor[0].HLC == (hlc.Timestamp{}) || before["third"].floor[1].HLC == (hlc.Timestamp{}) {
		t.Fatal("missing retained predecessor floors")
	}
	stage := rt.tarp.stage
	denied := [2]bool{true, true}
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject exact peer Vertex Delete batch")}
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer,
		scope graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := stage(ctx, gen, snap, w, scope, writer); err != nil {
			return err
		}
		for i, group := range keys {
			if denied[i] && slices.Contains(scope.Vertices, group[0]) {
				return rejected
			}
		}
		return nil
	}
	var mutations [2]*pb.Mutation
	var deadlines [2]time.Time
	var frames [2][]byte
	for i, group := range keys {
		mutations[i], deadlines[i] = peerTerminalVertexMutation(peers[i], at+int64(i)+1, group[0], graphstore.VertexTombstone)
		if !withTombstone {
			mutations[i].TombstoneExpiration = nil
		}
		if i == 1 {
			wireKeys := []string{"second", "keep", "second", "third"}
			if !withTombstone {
				wireKeys[1] = "missing"
			}
			mutations[i].GetOp().GetDeleteVertices().Keys = wireKeys
		}
		if err := s.ApplyMutation(ctx, mutations[i]); connect.CodeOf(err) != connect.CodeUnavailable || s.LocalSeq(peers[i]) != 0 {
			t.Fatalf("rejected Delete group %q changed its frontier: %v", group, err)
		}
	}
	checkGenericRefusal := func(i int) {
		t.Helper()
		err := rt.GraphStore().UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return rt.graph.StoreRows(ctx, rows, snap, w, gen, graphcache.StorageKeys[string]{Vertices: keys[i]})
		})
		if !errors.Is(err, graphcache.ErrStoredVertexAbsencePending) {
			t.Fatalf("generic WAL writer could select disjoint pending Delete group %q: %v", keys[i], err)
		}
	}
	// Check the dirty batch first so the old generic writer leak is the failure.
	checkGenericRefusal(1)
	for i, accepted := range [2][]uint32{{0}, {0, 2, 3}} {
		if !withTombstone && i == 1 {
			accepted = []uint32{0, 1, 2, 3}
		}
		pending := s.pendingMutations[peers[i]][1]
		if pending == nil || !pending.applied {
			t.Fatalf("Delete group %q did not apply before rejection: %+v", keys[i], pending)
		}
		effect, ok := pending.walOp.(*graphDeleteEffectEnvelope)
		if !ok || !slices.Equal(effect.AcceptedIndexes, accepted) || !proto.Equal(effect.Mutation, mutations[i]) {
			t.Fatalf("Delete group %q lost original positions: %+v", keys[i], pending.walOp)
		}
		if withTombstone && (effect.ownedVertices == nil || effect.ownedVertices.absence == nil) ||
			!withTombstone && effect.vertexAbsence == nil {
			t.Fatalf("Delete group %q lost exact owner: %+v", keys[i], effect)
		}
		if frames[i], err = encodeRelayRecord(pending.walOp, 0); err != nil {
			t.Fatal(err)
		}
	}
	overlapOrigin := hlc.NodeID{8}
	overlap := put(overlapOrigin, at+11, "third", "later")
	if err := s.ApplyMutation(ctx, overlap); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("intersecting peer crossed pending Delete: %v", err)
	}
	if waiting := s.pendingMutations[overlapOrigin][1]; waiting == nil || waiting.applied || s.LocalSeq(overlapOrigin) != 0 {
		t.Fatalf("intersecting peer changed applied state/frontier: %+v", waiting)
	}
	var selected [2]bool
	check := func(view *graphstore.ReadView, selected [2]bool) {
		t.Helper()
		checkRow := func(key string, want stored) {
			t.Helper()
			got := read(view, key)
			if got.found != want.found || got.vertex.HLC != want.vertex.HLC ||
				!got.vertex.Expiration.Equal(want.vertex.Expiration) || !bytes.Equal(got.vertex.Value, want.vertex.Value) {
				t.Fatalf("%q primary after selections %v: %+v, want %+v", key, selected, got, want)
			}
			for i, floor := range got.floor {
				if floor.HLC != want.floor[i].HLC || !floor.Expiration.Equal(want.floor[i].Expiration) {
					t.Fatalf("%q floor index %d after selections %v: %+v, want %+v", key, i, selected, floor, want.floor[i])
				}
			}
		}
		for i, group := range keys {
			for _, key := range group {
				want := before[key]
				if selected[i] {
					want = stored{floor: [2]graphstore.Floor{{}, want.floor[1]}}
					if withTombstone {
						want.floor[1] = graphstore.Floor{HLC: hlcFromProto(mutations[i].GetHlc()), Expiration: deadlines[i]}
					}
				}
				checkRow(key, want)
			}
		}
		checkRow("keep", before["keep"])
	}
	checkCommitted := func(runtime *ServingRuntime) {
		t.Helper()
		if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			check(view, selected)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkCommitted(rt)
	for _, i := range order {
		if err := s.ApplyMutation(ctx, mutations[i]); connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("repeated WAL rejection for group %q: %v", keys[i], err)
		}
		checkCommitted(rt)
		denied[i] = false
		if err := s.ApplyMutation(ctx, mutations[i]); err != nil || s.LocalSeq(peers[i]) != 1 {
			t.Fatalf("original Delete group %q could not repair: %v", keys[i], err)
		}
		selected[i] = true
		checkCommitted(rt)
		if other := 1 - i; !selected[other] {
			checkGenericRefusal(other)
			if s.LocalSeq(peers[other]) != 0 || s.publicationFaultCount != 1 {
				t.Fatal("repair advanced the unrelated pending origin")
			}
		}
	}
	check(old, [2]bool{})
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, receiver := newStagedGraphFirstVertexRuntime(t, dir)
	checkCommitted(reopened)
	if receiver.LocalSeq(peers[0]) != 1 || receiver.LocalSeq(peers[1]) != 1 || reopened.graph.VertexCount() != 1 {
		t.Fatal("reopen changed either original frontier or the final Vertex count")
	}
	var matched [2]bool
	if err := reopened.log.VisitRetained(func(entry mutationlog.Entry) error {
		if m, ok := graphMutationFromLog(entry.Op); ok {
			for i, peer := range peers {
				if hlc.NodeID(m.GetOrigin()) == peer {
					frame, err := encodeRelayRecord(entry.Op, 0)
					if err != nil || !bytes.Equal(frame, frames[i]) {
						t.Fatalf("reopened Delete frame for group %q changed: %v", keys[i], err)
					}
					matched[i] = true
				}
			}
		}
		return nil
	}); err != nil || matched != ([2]bool{true, true}) {
		t.Fatalf("missing retained Delete frames: %v, %v", matched, err)
	}
	if err := receiver.ApplyMutation(ctx, overlap); err != nil || receiver.LocalSeq(overlapOrigin) != 1 {
		t.Fatalf("originally deferred peer failed after both owners repaired: %v", err)
	}
	if !withTombstone {
		if err := receiver.ApplyMutation(ctx, mutations[1]); err != nil {
			t.Fatal(err)
		}
		if result, err := receiver.GetVertex(ctx, &pb.GetVertexRequest{Key: "third"}); err != nil || result.GetVertex().GetString_() != "later" {
			t.Fatalf("duplicate unconditional Delete erased a later committed Put: %v/%v", result, err)
		}
	}
}

func TestPendingPeerD4DeleteOwnsExactCommittedAbsence(t *testing.T) {
	checkPendingPeerTerminalVertexOwnership(t, graphstore.VertexTombstone, true)
}

func TestPendingPeerD3PutOwnsExactCommittedAbsence(t *testing.T) {
	t.Run("cold primary", func(t *testing.T) { checkPendingPeerTerminalVertexOwnership(t, graphstore.VertexBarrier, true) })
	t.Run("no committed primary", func(t *testing.T) { checkPendingPeerTerminalVertexOwnership(t, graphstore.VertexBarrier, false) })
}

func TestPeerD3PutPreservesActiveFloorFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind graphstore.FloorKind
	}{
		{name: "newer D3 replaces existing D3", kind: graphstore.VertexBarrier},
		{name: "older D3 leaves active D4", kind: graphstore.VertexTombstone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			runtime, executor := newStagedGraphFirstVertexRuntime(t, t.TempDir())
			executor.WithTombstoneTTL(time.Hour)
			const key = "shared"
			at := runtime.clock.Now().WallNs
			previous, deadline := peerTerminalVertexMutation(hlc.NodeID{2}, at, key, tc.kind)
			if err := executor.ApplyMutation(ctx, previous); err != nil {
				t.Fatal(err)
			}
			peer, stamp, want := hlc.NodeID{3}, at+1, previous.GetHlc()
			if tc.kind == graphstore.VertexTombstone {
				stamp = at - 1
			}
			incoming, _ := peerTerminalVertexMutation(peer, stamp, key, graphstore.VertexBarrier)
			if tc.kind == graphstore.VertexBarrier {
				want = incoming.GetHlc()
			}
			stage := runtime.tarp.stage
			runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
				keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
			) error {
				if writer != nil {
					t.Fatalf("active floor used a scoped terminal writer: %T", writer)
				}
				return stage(ctx, gen, snap, batch, keys, writer)
			}
			if err := executor.ApplyMutation(ctx, incoming); err != nil || executor.LocalSeq(peer) != 1 {
				t.Fatalf("fallback peer D3 did not publish its original sequence: %v", err)
			}
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				for _, kind := range []graphstore.FloorKind{graphstore.VertexBarrier, graphstore.VertexTombstone} {
					floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: kind, Key: key})
					if err != nil || found != (kind == tc.kind) || found && (floor.HLC != hlcFromProto(want) || !floor.Expiration.Equal(deadline)) {
						t.Fatalf("kind %d after fallback: %+v/%t/%v", kind, floor, found, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func peerTerminalVertexMutation(origin hlc.NodeID, at int64, key string, kind graphstore.FloorKind) (*pb.Mutation, time.Time) {
	request := &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: newHLC(at, origin)}
	if kind == graphstore.VertexTombstone {
		deadline := time.Unix(0, at).Add(time.Minute)
		request.TombstoneExpiration = timestamppb.New(deadline)
		request.Op = &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: &pb.DeleteVerticesRequest{Keys: []string{key}}}}
		return request, deadline
	}
	request.Op = &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: &pb.ReplicatedPutVertices{
		Entries: []*pb.ReplicatedPutVertex{{Outcome: &pb.ReplicatedPutVertex_CausalBarrier{CausalBarrier: &pb.VertexCausalBarrier{Key: key}}}},
	}}}
	return request, time.Time{}
}

func checkPendingPeerTerminalVertexOwnership(t *testing.T, kind graphstore.FloorKind, seed bool) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	runtime, executor := newStagedGraphFirstVertexRuntime(t, dir)
	executor.WithTombstoneTTL(time.Hour)
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	const key = "shared"
	vertex := func(key, value string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
	}
	if seed {
		if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex(key, "seed")}); err != nil {
			t.Fatal(err)
		}
	}
	old, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	deleteOrigin, putOrigin, otherOrigin := hlc.NodeID{2}, hlc.NodeID{3}, hlc.NodeID{4}
	at := runtime.clock.Now().WallNs
	remove, deadline := peerTerminalVertexMutation(deleteOrigin, at, key, kind)
	put := func(origin hlc.NodeID, key, value string) *pb.Mutation {
		return &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: newHLC(at+1, origin),
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: vertex(key, value)}}}}
	}
	stage := runtime.tarp.stage
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject scoped terminal Vertex effect")}
	runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		return rejected
	}
	for range 2 {
		if err := executor.ApplyMutation(ctx, remove); connect.CodeOf(err) != connect.CodeUnavailable || executor.LocalSeq(deleteOrigin) != 0 {
			t.Fatalf("rejected terminal effect = %v, origin=%d", err, executor.LocalSeq(deleteOrigin))
		}
	}
	runtime.tarp.stage = stage
	pending := executor.pendingMutations[deleteOrigin][1]
	if pending == nil || !pending.applied || runtime.graph.VertexCount() != 0 {
		t.Fatalf("expected one applied, uncommitted absence, pending=%+v count=%d", pending, runtime.graph.VertexCount())
	}
	original, err := encodeRelayRecord(pending.walOp, 0)
	if err != nil {
		t.Fatal(err)
	}
	if kind == graphstore.VertexBarrier {
		effect, ok := pending.walOp.(*graphPutEffectEnvelope)
		if !ok || !proto.Equal(effect.GraphMutation(), remove) || !slices.Equal(effect.Accepted, []graphPutAcceptedEffect{{Index: 0, Kind: graphPutEffectBarrier}}) {
			t.Fatalf("explicit D3 did not retain its original accepted wire slot: %+v", pending.walOp)
		}
	}
	if err := runtime.GraphStore().UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, b graphstore.Writer) error {
		return runtime.graph.StoreRows(ctx, rows, snap, b, gen, graphcache.StorageKeys[string]{Vertices: []string{key}})
	}); !errors.Is(err, graphcache.ErrStoredVertexAbsencePending) {
		t.Fatalf("generic writer could select the pending terminal effect: %v", err)
	}
	replacement := put(putOrigin, key, "replacement")
	if err := executor.ApplyMutation(ctx, replacement); connect.CodeOf(err) != connect.CodeUnavailable || executor.LocalSeq(putOrigin) != 0 {
		t.Fatalf("overlapping peer Put escaped the pending absence: %v", err)
	}
	if queued := executor.pendingMutations[putOrigin][1]; queued == nil || queued.applied {
		t.Fatalf("intersecting peer changed applied state: %+v", queued)
	}
	if err := executor.ApplyMutation(ctx, put(otherOrigin, "other", "disjoint")); err != nil || executor.LocalSeq(otherOrigin) != 1 {
		t.Fatalf("disjoint peer could not publish independently: %v", err)
	}
	floorKey := graphstore.FloorKey[string]{Kind: kind, Key: key}
	otherFloor := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key}
	if kind == graphstore.VertexBarrier {
		otherFloor.Kind = graphstore.VertexTombstone
	}
	check := func(view *graphstore.ReadView, selected bool) {
		t.Helper()
		v, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
		if err != nil || found != (seed && !selected) || found && v.Value.GetString_() != "seed" {
			t.Fatalf("Vertex at selection %t = %+v/%t/%v", selected, v, found, err)
		}
		if meta, present, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, key); err != nil || present != found ||
			present && (meta.HLC != v.HLC || !meta.Expiration.Equal(v.Expiration)) {
			t.Fatalf("Vertex metadata at selection %t = %+v/%t/%v", selected, meta, present, err)
		}
		f, found, err := rows.GetFloor(view.Snapshot, view.Generation, floorKey)
		if err != nil || found != selected || found && (f.HLC != hlcFromProto(remove.GetHlc()) || !f.Expiration.Equal(deadline)) {
			t.Fatalf("terminal floor at selection %t = %+v/%t/%v", selected, f, found, err)
		}
		if _, found, err := rows.GetFloor(view.Snapshot, view.Generation, otherFloor); err != nil || found {
			t.Fatalf("unrelated floor at selection %t = %t/%v", selected, found, err)
		}
	}
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		check(view, false)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := executor.ApplyMutation(ctx, remove); err != nil || executor.LocalSeq(deleteOrigin) != 1 {
		t.Fatalf("exact terminal repair = %v", err)
	}
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		check(view, true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check(old, false)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, receiver := newStagedGraphFirstVertexRuntime(t, dir)
	receiver.WithTombstoneTTL(time.Hour)
	if err := reopened.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		check(view, true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if receiver.LocalSeq(deleteOrigin) != 1 || receiver.LocalSeq(putOrigin) != 0 || receiver.LocalSeq(otherOrigin) != 1 || reopened.graph.VertexCount() != 1 {
		t.Fatal("reopen changed the original, deferred or disjoint peer frontier/count")
	}
	var matched bool
	if err := reopened.log.VisitRetained(func(entry mutationlog.Entry) error {
		if m, ok := graphMutationFromLog(entry.Op); ok && hlc.NodeID(m.GetOrigin()) == deleteOrigin {
			stored, err := encodeRelayRecord(entry.Op, 0)
			if err != nil || !bytes.Equal(stored, original) {
				t.Fatalf("reopened relay changed the original terminal frame: %v", err)
			}
			matched = true
		}
		return nil
	}); err != nil || !matched {
		t.Fatalf("reopened terminal frame = %t/%v", matched, err)
	}
	if err := receiver.ApplyMutation(ctx, replacement); err != nil || receiver.LocalSeq(putOrigin) != 1 {
		t.Fatalf("newer peer could not write after the terminal effect selected: %v", err)
	}
}

func TestSparseOwnedPeerBarrierRepairsAcrossEarlierFinitePut(t *testing.T) {
	for _, earlierFirst := range []bool{true, false} {
		name := "barrier first"
		if earlierFirst {
			name = "earlier Put first"
		}
		t.Run(name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			open := func() (*ServingRuntime, *Executor) {
				t.Helper()
				db, err := graphstore.Open(ctx, dir, hlc.NodeID{1})
				if err != nil {
					t.Fatal(err)
				}
				graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
				graphcache.EnableStorageKeyPrefixIndex(graph)
				stage, err := RestoreGraphOnlyStorage(ctx, graph, db)
				if err != nil {
					t.Fatal(errors.Join(err, db.Close()))
				}
				rt, err := NewTarpGraphServingRuntime(ctx, graph, db, mutationlog.Options{Capacity: 16}, stage, "")
				if err != nil {
					t.Fatal(errors.Join(err, db.Close()))
				}
				t.Cleanup(func() { _ = rt.Close() })
				return rt, rt.Executor()
			}
			rt, s := open()
			s.WithTombstoneTTL(time.Hour)
			const key = "overlapping-finite"
			at := time.Now().UTC()
			vertex := func(value string, expiration time.Time) *pb.Vertex {
				return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}, Expiration: timestamppb.New(expiration)}
			}
			seed := vertex("committed", at.Add(time.Hour))
			if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: seed}); err != nil {
				t.Fatal(err)
			}
			if !rt.graph.OmitsPermanentIsolatedVertices() || rt.graph.VertexCount() != 1 || len(rt.graph.SnapshotVertices()) != 0 {
				t.Fatal("fixture did not start with a selected sparse finite Vertex")
			}
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			earlier, terminal, blocked, blockedDelete := hlc.NodeID{7}, hlc.NodeID{8}, hlc.NodeID{9}, hlc.NodeID{10}
			seen := rt.clock.Now()
			stamp := func(id hlc.NodeID) *pb.HLCTimestamp {
				return prototime.EncodeHLC(hlc.Timestamp{WallNs: seen.WallNs, Logical: seen.Logical + 1, NodeID: id})
			}
			pendingValue := vertex("accepted earlier Put", at.Add(2*time.Hour))
			put := &pb.Mutation{Origin: earlier[:], Seq: 1, Hlc: stamp(earlier), Op: &pb.MutationOp{
				Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: pendingValue}},
			}}
			barrier := func(id hlc.NodeID, extra ...*pb.ReplicatedPutVertex) *pb.Mutation {
				entries := append([]*pb.ReplicatedPutVertex{
					{Outcome: &pb.ReplicatedPutVertex_CausalBarrier{CausalBarrier: &pb.VertexCausalBarrier{Key: key}}},
				}, extra...)
				return &pb.Mutation{Origin: id[:], Seq: 1, Hlc: stamp(id), Op: &pb.MutationOp{
					Op: &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: &pb.ReplicatedPutVertices{Entries: entries}},
				}}
			}
			expiry := barrier(terminal)
			rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject exact overlapping WAL")}
			originalStage := rt.tarp.stage
			reject := map[hlc.NodeID]bool{earlier: true, terminal: true}
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, w graphstore.Writer,
				keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				if err := originalStage(ctx, gen, snap, w, keys, writer); err != nil {
					return err
				}
				if owner, ok := writer.(*storedVertexWALWrite); ok && reject[owner.owner.stamp.NodeID] {
					return rejected
				}
				return nil
			}
			if err := s.ApplyMutation(ctx, put); !errors.Is(err, rejected) {
				t.Fatalf("earlier Put was not accepted before WAL refusal: %v", err)
			}
			mixed := barrier(blocked, &pb.ReplicatedPutVertex{
				Outcome: &pb.ReplicatedPutVertex_Live{Live: &pb.Vertex{Key: "mixed-live"}},
			})
			if err := s.ApplyMutation(ctx, mixed); connect.CodeOf(err) != connect.CodeUnavailable {
				t.Fatalf("mixed overlap should wait for the earlier Put: %v", err)
			}
			if queued := s.pendingMutations[blocked][1]; queued == nil || queued.applied || queued.walOp != nil || s.publicationFaultCount != 1 {
				t.Fatalf("mixed overlap changed applied or WAL ownership: %+v", queued)
			}
			deleteStamp := stamp(blockedDelete)
			tombstone := &pb.Mutation{Origin: blockedDelete[:], Seq: 1, Hlc: deleteStamp,
				TombstoneExpiration: timestamppb.New(time.Unix(0, deleteStamp.GetWallNs()).Add(time.Hour)),
				Op:                  &pb.MutationOp{Op: &pb.MutationOp_DeleteVertex{DeleteVertex: &pb.DeleteVertexRequest{Key: key}}},
			}
			if err := s.ApplyMutation(ctx, tombstone); connect.CodeOf(err) != connect.CodeUnavailable {
				t.Fatalf("D4 overlap should wait for the earlier Put: %v", err)
			}
			if queued := s.pendingMutations[blockedDelete][1]; queued == nil || queued.applied || queued.walOp != nil || s.publicationFaultCount != 1 {
				t.Fatalf("D4 overlap changed applied or WAL ownership: %+v", queued)
			}
			if value, found := rt.graph.GetVertex(key); !found || !proto.Equal(value, pendingValue) {
				t.Fatalf("mixed refusal changed the earlier postimage: %v/%t", value, found)
			}
			if err := s.ApplyMutation(ctx, expiry); !errors.Is(err, rejected) {
				t.Fatalf("singleton D3 did not reach its own WAL: %v", err)
			}
			owner := ownedVertexEffect(s.pendingMutations[terminal][1].walOp)
			if owner == nil || owner.absence == nil || s.publicationFaultCount != 2 {
				t.Fatal("pending sparse expiration did not retain an exact absence")
			}
			originalFrames := make(map[hlc.NodeID][]byte)
			for _, id := range []hlc.NodeID{earlier, terminal} {
				frame, err := encodeRelayRecord(s.pendingMutations[id][1].walOp, 0)
				if err != nil {
					t.Fatal(err)
				}
				originalFrames[id] = frame
			}
			check := func(view *graphstore.ReadView, value *pb.Vertex, floorStamp hlc.Timestamp) {
				t.Helper()
				row, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
				if err != nil || found != (value != nil) || found && !proto.Equal(row.Value, value) {
					t.Fatalf("physical Vertex = %+v/%t/%v, want %v", row, found, err, value)
				}
				if value == pendingValue && row.HLC != hlcFromProto(put.GetHlc()) {
					t.Fatalf("earlier durable HLC = %v, want %v", row.HLC, put.GetHlc())
				}
				meta, found, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, key)
				if err != nil || found != (value != nil) || found && (meta.HLC != row.HLC || !meta.Expiration.Equal(row.Expiration)) {
					t.Fatalf("Vertex metadata = %+v/%t/%v, primary %+v", meta, found, err, row)
				}
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key})
				if err != nil || found != (floorStamp != (hlc.Timestamp{})) || floor.HLC != floorStamp || !floor.Expiration.IsZero() {
					t.Fatalf("D3 = %+v/%t/%v, want %v", floor, found, err, floorStamp)
				}
				if _, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key}); err != nil || found {
					t.Fatalf("overlap exposed D4: %t/%v", found, err)
				}
			}
			checkSelected := func(runtime *ServingRuntime, value *pb.Vertex, floor hlc.Timestamp) {
				t.Helper()
				if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					check(view, value, floor)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if v, found, err := runtime.graph.ReadVertex(key); err != nil || found || runtime.graph.VertexCount() != 0 ||
					runtime.graph.CausalMetadataStats().VertexEntries != 1 {
					t.Fatalf("applied mask lost the exact absence: %v/%t/%v count=%d", v, found, err, runtime.graph.VertexCount())
				}
			}
			checkSelected(rt, seed, hlc.Timestamp{})
			repair := func(id hlc.NodeID, m *pb.Mutation) {
				t.Helper()
				reject[id] = false
				if err := s.ApplyMutation(ctx, m); err != nil || s.LocalSeq(id) != 1 {
					t.Fatalf("owner %x repair = %v, origin %d", id, err, s.LocalSeq(id))
				}
			}
			floor := hlcFromProto(expiry.GetHlc())
			if earlierFirst {
				repair(earlier, put)
				checkSelected(rt, pendingValue, hlc.Timestamp{})
				repair(terminal, expiry)
			} else {
				repair(terminal, expiry)
				checkSelected(rt, nil, floor)
				repair(earlier, put)
			}
			checkSelected(rt, nil, floor)
			check(old, seed, hlc.Timestamp{})
			if err := errors.Join(old.Close(), rt.Close()); err != nil {
				t.Fatal(err)
			}
			reopened, receiver := open()
			checkSelected(reopened, nil, floor)
			if receiver.LocalSeq(earlier) != 1 || receiver.LocalSeq(terminal) != 1 || receiver.LocalSeq(blocked) != 0 || receiver.LocalSeq(blockedDelete) != 0 {
				t.Fatal("reopen changed the original origin frontiers")
			}
			seenWire := make(map[hlc.NodeID]bool)
			if err := reopened.log.VisitRetained(func(entry mutationlog.Entry) error {
				if got, ok := graphMutationFromLog(entry.Op); ok {
					id := hlc.NodeID(got.GetOrigin())
					want := map[hlc.NodeID]*pb.Mutation{earlier: put, terminal: expiry}[id]
					if want != nil {
						frame, err := encodeRelayRecord(entry.Op, 0)
						if err != nil || !bytes.Equal(frame, originalFrames[id]) || !proto.Equal(got, want) {
							t.Fatalf("selected original relay for %x = %v, want %v: %v", id, got, want, err)
						}
						seenWire[id] = true
					}
				}
				return nil
			}); err != nil || len(seenWire) != 2 {
				t.Fatalf("reopened relay did not contain both original mutations: %v/%v", seenWire, err)
			}
		})
	}
}

func TestSparseReceiptRuntimePublishesReceiptlessPeerVertexEffects(t *testing.T) {
	for _, profile := range []struct {
		name string
		ttl  time.Duration
	}{{"causal Delete", time.Hour}, {"floor-free Delete", 0}} {
		t.Run(profile.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			cfg := durableRuntimeTestConfig("")
			cfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
				graphcache.EnableStorageKeyPrefixIndex(graph)
				return nil
			}
			rt, s := openTarpReceiptTestRuntimeWithStoragePolicy(t, dir, cfg, true, true)
			s.WithTombstoneTTL(profile.ttl)
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			const live, terminal = "finite-live", "finite-terminal"
			ttl := time.Now().Add(30 * time.Minute)
			vertex := func(key, value string) *pb.Vertex {
				return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}, Expiration: timestamppb.New(ttl)}
			}
			if _, err := s.PutVertices(ctx, &pb.PutVerticesRequest{
				Vertices:       []*pb.Vertex{vertex(live, "prior"), vertex(terminal, "prior")},
				ReceiptContext: publicReceiptContext(t, rt, 0x60, 2),
			}); err != nil {
				t.Fatal(err)
			}
			if len(rt.graph.SnapshotVertices()) != 0 {
				t.Fatal("fixture retained finite descriptors")
			}
			read := func(key, want string) {
				t.Helper()
				got, err := s.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
				if want == "" {
					if connect.CodeOf(err) != connect.CodeNotFound {
						t.Fatalf("Vertex %q = %v/%v, want absent", key, got, err)
					}
				} else if err != nil || !proto.Equal(got.GetVertex(), vertex(key, want)) {
					t.Fatalf("Vertex %q = %v/%v, want %q with expiration %v", key, got, err, want, ttl)
				}
			}
			origin := hlc.NodeID{0x66}
			rejectAndRetry := func(m *pb.Mutation, want string, deleting bool) {
				t.Helper()
				read(live, want)
				pinned, err := rt.GraphStore().Read()
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := pinned.Close(); err != nil {
						t.Error(err)
					}
				}()
				before := rt.log.Len()
				write := rt.tarp.stage
				rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject exact peer Vertex effect")}
				rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, scope graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
					_, put := writer.(*graphcache.VertexPutTransaction[string, *pb.Vertex])
					_, del := writer.(*graphcache.VertexDeleteTransaction[string, *pb.Vertex])
					if deleting && !del || !deleting && !put {
						t.Fatalf("peer Vertex writer = %T, deleting=%t", writer, deleting)
					}
					if err := write(ctx, gen, snap, batch, scope, writer); err != nil {
						return err
					}
					return rejected
				}
				err = s.ApplyMutation(ctx, m)
				rt.tarp.stage = write
				if !errors.Is(err, rejected) || connect.CodeOf(err) != connect.CodeUnavailable {
					t.Fatalf("peer rejected publication = %v", err)
				}
				if rt.log.Len() != before || s.LocalSeq(origin) != m.GetSeq()-1 || s.publicationFaultCount != 0 ||
					s.receiptCommitFaulted || rt.ReceiptStats().Entries != 2 {
					t.Fatal("definite peer rejection changed published relay, origin, receipt, or fault state")
				}
				read(live, want)
				if err := s.ApplyMutation(ctx, m); err != nil {
					t.Fatal(err)
				}
				if rt.log.Len() != before+1 || s.LocalSeq(origin) != m.GetSeq() || rt.ReceiptStats().Entries != 2 {
					t.Fatal("peer retry did not select exactly one receipt-less effect")
				}
				old, found, err := rows.GetVertex(pinned.Snapshot, pinned.Generation, live)
				if err != nil || !found || !proto.Equal(old.Value, vertex(live, want)) {
					t.Fatalf("old reader lost finite Vertex %q: %v/%t/%v", want, old, found, err)
				}
			}
			putStamp := rt.clock.Now()
			putStamp.NodeID = origin
			put := &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: prototime.EncodeHLC(putStamp), Op: &pb.MutationOp{
				Op: &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: &pb.ReplicatedPutVertices{Entries: []*pb.ReplicatedPutVertex{
					{Outcome: &pb.ReplicatedPutVertex_Live{Live: vertex(live, "peer")}},
					{Outcome: &pb.ReplicatedPutVertex_CausalBarrier{CausalBarrier: &pb.VertexCausalBarrier{Key: terminal}}},
				}}},
			}}
			rejectAndRetry(put, "prior", false)
			read(live, "peer")
			read(terminal, "")
			deleteStamp := rt.clock.Now()
			deleteStamp.NodeID = origin
			del := &pb.Mutation{Origin: origin[:], Seq: 2, Hlc: prototime.EncodeHLC(deleteStamp), Op: &pb.MutationOp{
				Op: &pb.MutationOp_DeleteVertices{DeleteVertices: &pb.DeleteVerticesRequest{Keys: []string{live, live}}},
			}}
			if profile.ttl != 0 {
				del.TombstoneExpiration = timestamppb.New(time.Unix(0, deleteStamp.WallNs).Add(profile.ttl))
			}
			rejectAndRetry(del, "peer", true)
			read(live, "")
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			rt, s = openTarpReceiptTestRuntimeWithStoragePolicy(t, dir, cfg, false, true)
			read(live, "")
			read(terminal, "")
			if s.LocalSeq(origin) != 2 || rt.graph.VertexCount() != 0 || rt.ReceiptStats().Entries != 2 || rt.log.Len() != 3 {
				t.Fatal("reopened peer graph, Receipt, or origin differs from the selected cut")
			}
			if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				d3, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: terminal})
				if err != nil || !found || d3.HLC != putStamp {
					t.Fatalf("peer D3 after reopen = %v/%t/%v", d3, found, err)
				}
				d4, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: live})
				if err != nil || found != (profile.ttl > 0) ||
					found && (d4.HLC != deleteStamp || !d4.Expiration.Equal(del.TombstoneExpiration.AsTime())) {
					t.Fatalf("peer D4 after reopen = %v/%t/%v", d4, found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCertifiedReceiptDisjointPeerVertexDuringAddRepair(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		delete, floorFree, addFirst bool
	}{
		{name: "Put selects first"},
		{name: "Put selects second", addFirst: true},
		{name: "causal Delete selects first", delete: true},
		{name: "causal Delete selects second", delete: true, addFirst: true},
		{name: "floor-free Delete selects first", delete: true, floorFree: true},
		{name: "floor-free Delete selects second", delete: true, floorFree: true, addFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rt, s := openCertifiedReceiptOrdinaryAddRuntime(t)
			cfg := certifiedReceiptOrdinaryAddConfig(rt.GraphStore().Directory())
			if tc.floorFree {
				s.WithTombstoneTTL(0)
			}
			refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse peer Vertex WAL")}
			addPair := graphstore.EdgeKey[string]{Tail: "data:x", Head: "data:y"}
			add := holdPeerProtectedAddForTest(t, rt, s, addPair, true, refusal)
			addOrigin := hlc.NodeID(add.GetOrigin())
			held := s.provedPeerGraphOwner(addOrigin)
			original, err := encodeReceiptWALUnion(held.walOp)
			if err != nil {
				t.Fatal(err)
			}
			beforeTip, _ := rt.log.LastSeq()

			mutation := func(origin hlc.NodeID, key string, wall time.Time) *pb.Mutation {
				m := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1, Hlc: newHLC(wall.UnixNano(), origin)}
				if tc.delete {
					if !tc.floorFree {
						m.TombstoneExpiration = timestamppb.New(wall.Add(time.Hour))
					}
					m.Op = &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: &pb.DeleteVerticesRequest{Keys: []string{key, key}}}}
				} else {
					v := &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "selected peer"}, Expiration: timestamppb.New(wall.Add(time.Hour))}
					m.Op = &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: &pb.ReplicatedPutVertices{
						Entries: []*pb.ReplicatedPutVertex{{Outcome: &pb.ReplicatedPutVertex_Live{Live: v}}},
					}}}
				}
				return m
			}
			overlapOrigin := hlc.NodeID{0xe1}
			overlap := mutation(overlapOrigin, addPair.Tail, s.remoteValidationWall().Add(hlc.DefaultMaxSkew/2))
			highWater, revision := rt.ReceiptStats().HighWaterMillis, rt.GraphStore().CommittedRevision()
			if overlap.GetHlc().GetWallNs()/int64(time.Millisecond) <= highWater {
				t.Fatal("overlap fixture would not observe a new clock")
			}
			if err := s.ApplyMutation(ctx, overlap); connect.CodeOf(err) != connect.CodeUnavailable ||
				rt.ReceiptStats().HighWaterMillis != highWater || rt.GraphStore().CommittedRevision() != revision ||
				requireCommittedOriginSequence(t, s, overlapOrigin) != 0 {
				t.Errorf("overlapping Vertex persisted its clock or acquired publication: %v", err)
			}
			queued := s.pendingMutations[overlapOrigin][1]
			if queued == nil || !proto.Equal(queued.mutation, overlap) || queued.applied || queued.faulted ||
				queued.walOp != nil || queued.originProof != nil {
				t.Errorf("overlapping Vertex did not retain only its delivery: %+v", queued)
			}

			const target = "data:a"
			vertexOrigin := hlc.NodeID{0xe2}
			fresh := mutation(vertexOrigin, target, time.Unix(0, add.GetHlc().GetWallNs()))
			if fresh.GetHlc().GetWallNs()/int64(time.Millisecond) > highWater {
				t.Fatal("independent Vertex fixture needs an already observed wall time")
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			checkCut := func(view *graphstore.ReadView, vertexSelected, addSelected bool) {
				t.Helper()
				vertex, found, err := rows.GetVertex(view.Snapshot, view.Generation, target)
				live := fresh.GetOp().GetReplicatedPutVertices().GetEntries()
				wantPresent := !vertexSelected || !tc.delete
				if err != nil || found != wantPresent ||
					vertexSelected && !tc.delete && !proto.Equal(vertex.Value, live[0].GetLive()) ||
					!vertexSelected && vertex.Value.GetString_() != "" {
					t.Fatalf("Vertex on selected=%t cut = %+v/%t/%v", vertexSelected, vertex, found, err)
				}
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: target})
				if err != nil || found != (vertexSelected && tc.delete && !tc.floorFree) ||
					found && (floor.HLC != hlcFromProto(fresh.GetHlc()) || !floor.Expiration.Equal(fresh.GetTombstoneExpiration().AsTime())) {
					t.Fatalf("Vertex D4 on selected=%t cut = %+v/%t/%v", vertexSelected, floor, found, err)
				}
				degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, target)
				if err != nil || degree != (graphstore.TopologyDegree{Out: 1}) {
					t.Fatalf("Vertex incidence on selected=%t cut = %+v/%v", vertexSelected, degree, err)
				}
				detail, err := rows.OrderedEdgeAt(ctx, view.Rows(), addPair, time.Unix(0, fresh.GetHlc().GetWallNs()))
				want := float32(2)
				if addSelected {
					want = 5
				}
				if err != nil || !detail.Found || detail.Weight != want {
					t.Fatalf("Add on selected=%t cut = %+v/%v, want %g", addSelected, detail, err, want)
				}
			}
			checkSelected := func(vertexSelected, addSelected bool) {
				t.Helper()
				if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					checkCut(view, vertexSelected, addSelected)
					_, err := view.Rows().VerifyTopology(ctx)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			stage := rt.tarp.stage
			rt.tarp.stage = func(ctx context.Context, gen uint64, pin *tarp.Snapshot, w graphstore.Writer,
				keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
			) error {
				_, put := writer.(*graphcache.VertexPutTransaction[string, *pb.Vertex])
				_, del := writer.(*graphcache.VertexDeleteTransaction[string, *pb.Vertex])
				if put != !tc.delete || del != tc.delete {
					t.Fatalf("dirty peer Vertex writer = %T, deleting=%t", writer, tc.delete)
				}
				if err := stage(ctx, gen, pin, w, keys, writer); err != nil {
					return err
				}
				return refusal
			}
			err = s.ApplyMutation(ctx, fresh)
			rt.tarp.stage = stage
			pending := s.pendingMutations[vertexOrigin][1]
			if tip, _ := rt.log.LastSeq(); !errors.Is(err, refusal) || connect.CodeOf(err) != connect.CodeUnavailable ||
				tip != beforeTip || requireCommittedOriginSequence(t, s, vertexOrigin) != 0 || requireCommittedOriginSequence(t, s, addOrigin) != 0 ||
				rt.GraphStore().CommittedRevision() != revision || rt.ReceiptStats().HighWaterMillis != highWater ||
				pending == nil || !proto.Equal(pending.mutation, fresh) || pending.applied || pending.faulted || pending.walOp != nil ||
				pending.originProof != nil || s.publicationFaultCount != 1 || s.receiptCommitFaulted || s.provedPeerGraphOwner(addOrigin) != held {
				t.Fatalf("disjoint peer Vertex did not refuse as its own staged writer: %v", err)
			}
			retained, err := encodeReceiptWALUnion(held.walOp)
			if err != nil || !bytes.Equal(original, retained) {
				t.Fatalf("Vertex stage changed earlier Add Original: %v", err)
			}
			checkSelected(false, false)
			apply := func(m *pb.Mutation) {
				t.Helper()
				if err := s.ApplyMutation(ctx, m); err != nil || requireCommittedOriginSequence(t, s, hlc.NodeID(m.GetOrigin())) != 1 {
					t.Fatalf("retry origin %x: %v", m.GetOrigin(), err)
				}
			}
			if tc.addFirst {
				apply(add)
				checkSelected(false, true)
			}
			apply(fresh)
			checkSelected(true, tc.addFirst)
			if !tc.addFirst {
				apply(add)
			}
			checkSelected(true, true)
			checkCut(old, false, false)
			checkRelay := func() {
				t.Helper()
				entries := mustRetainedPayloads(t, rt.log)
				vertexEntry, addEntry := entries[len(entries)-2], entries[len(entries)-1]
				vertexSeq, addSeq := beforeTip+1, beforeTip+2
				if tc.addFirst {
					vertexEntry, addEntry = addEntry, vertexEntry
					vertexSeq, addSeq = addSeq, vertexSeq
				}
				m, ok := graphMutationFromLog(vertexEntry.Op)
				if vertexEntry.Seq != vertexSeq || !ok || !proto.Equal(m, fresh) {
					t.Fatalf("Vertex retry lost its Original or Relay order: %+v", vertexEntry)
				}
				got, err := encodeReceiptWALUnion(addEntry.Op)
				if addEntry.Seq != addSeq || err != nil || !bytes.Equal(got, original) {
					t.Fatalf("Add repair lost its Original or Relay order: %+v/%v", addEntry, err)
				}
			}
			checkRelay()
			if err := errors.Join(old.Close(), rt.Close()); err != nil {
				t.Fatal(err)
			}
			rt, s = reopenCertifiedReceiptOrdinaryAddRuntime(t, cfg, 2)
			if tc.floorFree {
				s.WithTombstoneTTL(0)
			}
			checkSelected(true, true)
			apply(fresh)
			apply(add)
			if tip, _ := rt.log.LastSeq(); tip != beforeTip+2 {
				t.Fatalf("Full reopen or duplicate replay changed Relay: %d, want %d", tip, beforeTip+2)
			}
			checkRelay()
		})
	}
}

func TestCertifiedReceiptDisjointLocalVertexDuringAddRepair(t *testing.T) {
	for _, tc := range []struct {
		name     string
		delete   bool
		ttl      time.Duration
		addFirst bool
	}{
		{name: "Put selects first"},
		{name: "causal Delete selects first", delete: true, ttl: time.Hour},
		{name: "floor-free Delete selects second", delete: true, addFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rt, s := openCertifiedReceiptOrdinaryAddRuntime(t)
			cfg := certifiedReceiptOrdinaryAddConfig(rt.GraphStore().Directory())
			s.WithTombstoneTTL(tc.ttl)
			refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse local Vertex WAL")}
			add := holdPeerProtectedAddForTest(t, rt, s, graphstore.EdgeKey[string]{Tail: "data:x", Head: "data:y"}, true, refusal)
			addOrigin := hlc.NodeID(add.GetOrigin())
			held := s.provedPeerGraphOwner(addOrigin)
			original, err := encodeReceiptWALUnion(held.walOp)
			if err != nil {
				t.Fatal(err)
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })

			write := func(keys ...string) error {
				t.Helper()
				api := s.Public()
				if tc.delete {
					reply, err := api.DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: keys})
					if err == nil && (reply.GetDeleted() != 1 || !slices.Equal(reply.GetExisted(), []bool{true, false})) {
						t.Fatalf("local Delete lost request-order outcomes: %v", reply)
					}
					return err
				}
				vertices := make([]*pb.Vertex, len(keys))
				for i, key := range keys {
					vertices[i] = &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "local"}}
				}
				reply, err := api.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: vertices})
				if err == nil && !slices.Equal(reply.GetOutcomes(), []pb.PutOutcome{
					pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE, pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE,
				}) {
					t.Fatalf("local Put lost request-order outcomes: %v", reply)
				}
				return err
			}
			local := rt.NodeID()
			beforeOrigin := requireCommittedOriginSequence(t, s, local)
			beforeTip, _ := rt.log.LastSeq()
			beforeViews := rt.GraphStore().StorageObservation().GraphReadViews
			checkRefusal := func(err error) {
				t.Helper()
				tip, _ := rt.log.LastSeq()
				if connect.CodeOf(err) != connect.CodeUnavailable || s.pendingLocalMutation != nil ||
					s.provedPeerGraphOwner(addOrigin) != held || s.publicationFaultCount != 1 || s.receiptCommitFaulted ||
					tip != beforeTip || rt.GraphStore().CommittedRevision() != old.Revision ||
					rt.GraphStore().StorageObservation().GraphReadViews != beforeViews ||
					requireCommittedOriginSequence(t, s, local) != beforeOrigin || requireCommittedOriginSequence(t, s, addOrigin) != 0 {
					t.Errorf("local Vertex refusal changed publication or the earlier Original: %v", err)
				}
			}
			checkRefusal(write("a", "x"))
			stage := rt.tarp.stage
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
				keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
			) error {
				vertexWriter, ok := writer.(*localVertexWALWriter)
				if !ok || vertexWriter.repairing() || vertexWriter.dirtyCut {
					t.Fatalf("local writer did not own a staged selected cut: %T", writer)
				}
				if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
					return err
				}
				return refusal
			}
			err = write("a", "a")
			rt.tarp.stage = stage
			checkRefusal(err)
			if !errors.Is(err, refusal) {
				t.Fatalf("disjoint local Vertex did not reach the selected writer: %v", err)
			}

			repair := func() {
				t.Helper()
				if err := s.ApplyMutation(ctx, add); err != nil {
					t.Fatal(err)
				}
			}
			if tc.addFirst {
				repair()
			}
			if err := write("a", "a"); err != nil {
				t.Fatal(err)
			}
			if !tc.addFirst {
				if s.provedPeerGraphOwner(addOrigin) != held || requireCommittedOriginSequence(t, s, addOrigin) != 0 {
					t.Fatal("selecting the local Vertex consumed the earlier Add")
				}
				repair()
			}

			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			prior, found, err := rows.GetVertex(old.Snapshot, old.Generation, "data:a")
			if err != nil || !found || prior.Value.GetString_() != "" {
				t.Fatalf("old pin lost the original Vertex: %+v/%t/%v", prior, found, err)
			}
			if err := errors.Join(old.Close(), rt.Close()); err != nil {
				t.Fatal(err)
			}
			rt, s = reopenCertifiedReceiptOrdinaryAddRuntime(t, cfg, 2)
			reply, err := s.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "a"})
			if tc.delete && connect.CodeOf(err) != connect.CodeNotFound || !tc.delete && (err != nil || reply.GetVertex().GetString_() != "local") {
				t.Fatalf("reopened local Vertex = %v/%v", reply, err)
			}
			entries := mustRetainedPayloads(t, rt.log)
			vertexEntry, addEntry := entries[len(entries)-2], entries[len(entries)-1]
			if tc.addFirst {
				vertexEntry, addEntry = addEntry, vertexEntry
			}
			got, err := encodeReceiptWALUnion(addEntry.Op)
			m, ok := graphMutationFromLog(vertexEntry.Op)
			tip, _ := rt.log.LastSeq()
			if err != nil || !bytes.Equal(got, original) || !ok || hlc.NodeID(m.GetOrigin()) != local ||
				m.GetSeq() != beforeOrigin+1 || tip != beforeTip+2 ||
				requireCommittedOriginSequence(t, s, addOrigin) != 1 || requireCommittedOriginSequence(t, s, local) != beforeOrigin+1 {
				t.Fatalf("reopened Relay/Origin lost either publication: %v/%v", m, err)
			}
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "data:a"})
				if err != nil || found != (tc.delete && tc.ttl > 0) || found && floor.HLC != vertexEntry.HLC {
					t.Fatalf("reopened local D4 = %+v/%t/%v", floor, found, err)
				}
				_, err = view.Rows().VerifyTopology(ctx)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSparseReceiptRuntimePublishesExactLocalVertexEffects(t *testing.T) {
	for _, profile := range []struct {
		name string
		put  bool
		ttl  time.Duration
	}{{"conditional Put", true, time.Hour}, {"causal Delete", false, time.Hour}, {"floor-free Delete", false, 0}} {
		t.Run(profile.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			cfg := durableRuntimeTestConfig("")
			cfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
				graphcache.EnableStorageKeyPrefixIndex(graph)
				return nil
			}
			rt, s := openTarpReceiptTestRuntimeWithStoragePolicy(t, dir, cfg, true, true)
			s.WithTombstoneTTL(profile.ttl)
			const target, survivor, fresh, terminal = "target", "survivor", "fresh", "terminal"
			expiry := time.Now().Add(30 * time.Minute)
			vertex := func(key, value string, expires time.Time) *pb.Vertex {
				return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}, Expiration: timestamppb.New(expires)}
			}
			original := vertex(target, "prior", expiry)
			retained := vertex(survivor, "retained", expiry)
			created := vertex(fresh, "accepted", expiry)
			if _, err := s.PutVertices(ctx, &pb.PutVerticesRequest{
				Vertices:       []*pb.Vertex{original, retained},
				ReceiptContext: publicReceiptContext(t, rt, 0x53, 2),
			}); err != nil {
				t.Fatal(err)
			}
			beforeReceipts, err := captureTestActiveReceipts(rt)
			if err != nil || len(beforeReceipts.Receipts) != 2 {
				t.Fatalf("original Receipt cut = %v/%v", beforeReceipts, err)
			}
			checkReceipts := func() {
				t.Helper()
				after, err := captureTestActiveReceipts(rt)
				if err != nil || !slices.EqualFunc(beforeReceipts.Receipts, after.Receipts, sameReceiptWALDecision) {
					t.Fatalf("receipt-less publication changed durable receipts: %v/%v", after.Receipts, err)
				}
			}
			read := func(key string, want *pb.Vertex) {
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
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := old.Close(); err != nil {
					t.Error(err)
				}
			}()
			origin := cfg.NodeID
			seq := s.LocalSeq(origin)
			observed := 0
			s.WithAppendObserver(func() { observed++ })
			put := &pb.PutVerticesRequest{IfAbsent: true, Vertices: []*pb.Vertex{
				vertex(target, "must skip", expiry), created,
				vertex(terminal, "already expired", time.Now().Add(-time.Minute)),
			}}
			del := &pb.DeleteVerticesRequest{Keys: []string{target, target, "missing"}}
			write := func() (proto.Message, error) {
				if profile.put {
					return s.PutVertices(ctx, put)
				}
				return s.DeleteVertices(ctx, del)
			}
			read(target, original)
			read(survivor, retained)
			rowStager := rt.tarp.stage
			rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject local Vertex WAL")}
			rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
				if err := rowStager(ctx, gen, snap, batch, keys, writer); err != nil {
					return err
				}
				return rejected
			}
			_, err = write()
			rt.tarp.stage = rowStager
			if !errors.Is(err, rejected) || connect.CodeOf(err) != connect.CodeUnavailable {
				t.Fatalf("definite local publication rejection = %v", err)
			}
			if s.pendingLocalMutation != nil || s.publicationFaultCount != 0 || s.receiptCommitFaulted ||
				rt.log.Len() != 1 || s.LocalSeq(origin) != seq || rt.GraphStore().CommittedRevision() != old.Revision || observed != 0 {
				t.Fatal("definite local rejection changed the cut or entered graph-first repair")
			}
			read(target, original)
			read(survivor, retained)
			read(fresh, nil)
			checkReceipts()
			resp, err := write()
			if err != nil {
				t.Fatal(err)
			}
			switch resp := resp.(type) {
			case *pb.PutVerticesResponse:
				want := []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET, pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE, pb.PutOutcome_PUT_OUTCOME_EXPIRED}
				if !slices.Equal(resp.GetOutcomes(), want) {
					t.Fatalf("retried Put outcomes = %v", resp)
				}
			case *pb.DeleteVerticesResponse:
				if resp.GetDeleted() != 1 || !slices.Equal(resp.GetExisted(), []bool{true, false, false}) {
					t.Fatalf("retried Delete outcomes = %v", resp)
				}
			}
			if s.LocalSeq(origin) != seq+1 || rt.log.Len() != 2 || observed != 1 {
				t.Fatal("retry did not publish exactly one local origin decision")
			}

			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			oldRow, found, err := rows.GetVertex(old.Snapshot, old.Generation, target)
			if err != nil || !found || !proto.Equal(oldRow.Value, original) || !oldRow.Expiration.Equal(expiry) {
				t.Fatalf("inherited read lost finite preimage: %v/%t/%v", oldRow, found, err)
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			checkSelected := func() {
				t.Helper()
				count := 1
				if profile.put {
					read(target, original)
					read(fresh, created)
					count = 3
				} else {
					read(target, nil)
					read(fresh, nil)
				}
				read(survivor, retained)
				read(terminal, nil)
				if rt.graph.VertexCount() != count || len(rt.graph.SnapshotVertices()) != 0 {
					t.Fatalf("selected physical/resident counts after local write = %d/%d", rt.graph.VertexCount(), len(rt.graph.SnapshotVertices()))
				}
				checkReceipts()
			}
			checkSelected()
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			rt, s = openTarpReceiptTestRuntimeWithStoragePolicy(t, dir, cfg, false, true)
			checkSelected()
			if s.LocalSeq(origin) != seq+1 || rt.log.Len() != 2 {
				t.Fatal("full reopen changed the selected origin or relay")
			}
			if err := rt.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				kind, key := graphstore.VertexTombstone, target
				if profile.put {
					kind, key = graphstore.VertexBarrier, terminal
				}
				floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: kind, Key: key})
				want := profile.put || profile.ttl > 0
				if err != nil || found != want || found && floor.HLC != rt.log.RetainedEntries()[1].HLC {
					t.Fatalf("reopened %v = %v/%t/%v, want presence %t", kind, floor, found, err, want)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSparseReceiptOrdinaryVertexWritesOnConnectedTopology(t *testing.T) {
	for _, profile := range []struct {
		name string
		ttl  time.Duration
	}{{"causal Delete", time.Hour}, {"floor-free Delete", 0}} {
		t.Run(profile.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := durableRuntimeTestConfig(t.TempDir())
			cfg.NamespaceFormat, cfg.DefaultTTL = keyspace.Version, 0
			cfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
				graph.RetainDanglingEdgeHistory()
				graphcache.EnableStorageKeyPrefixIndex(graph)
				return nil
			}
			const anchor, local, peer = "anchor", "local", "peer"
			value := func(key, text string) *pb.Vertex {
				return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: text}}
			}
			seed, seedExecutor := openTarpReceiptTestRuntime(t, cfg.Path, cfg, true)
			if _, err := seedExecutor.Public().PutVertices(ctx, &pb.PutVerticesRequest{
				Vertices: []*pb.Vertex{value(anchor, "anchor"), value(local, "old local"), value(peer, "old peer")},
			}); err != nil {
				t.Fatal(err)
			}
			for i, endpoint := range []string{local, peer} {
				sourceID := graphcache.ContribID{byte(i + 1)}
				if _, err := seedExecutor.Public().AddEdge(ctx, &pb.AddEdgeRequest{
					Edge: &pb.Edge{Tail: anchor, Head: endpoint, Weight: float32(i + 1)}, ContribId: sourceID[:],
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := seed.Close(); err != nil {
				t.Fatal(err)
			}
			rt, service := openCertifiedReceiptGraph(t, cfg)
			service.WithTombstoneTTL(profile.ttl)
			api := service.Public()
			if !rt.graph.UsesSettledUnprojectedEdgeHeaders() || len(rt.graph.SnapshotVertices()) != 0 || rt.graph.EdgeCount() != 2 {
				t.Fatal("fixture did not omit settled permanent Vertex descriptors")
			}
			old, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = old.Close() }()
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			checkRejected := func(peer bool, call func() error) {
				t.Helper()
				revision, retained := rt.GraphStore().CommittedRevision(), rt.log.Len()
				stage := rt.tarp.stage
				refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject ordinary connected Vertex WAL")}
				rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
					keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
				) error {
					if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
						return err
					}
					return refusal
				}
				err := call()
				rt.tarp.stage = stage
				if !errors.Is(err, refusal) || connect.CodeOf(err) != connect.CodeUnavailable {
					t.Fatalf("ordinary connected write did not reach the exact writer: %v", err)
				}
				// Peer admission may durably advance the independent Receipt
				// clock before its graph/WAL attempt.
				if got := rt.GraphStore().CommittedRevision(); got != revision && (!peer || got != revision+1) {
					t.Fatalf("definite refusal changed Graph revision from %d to %d (peer=%t)", revision, got, peer)
				}
				if rt.log.Len() != retained || rt.graph.StorageError() != nil ||
					service.publicationFaultCount != 0 || len(rt.graph.SnapshotVertices()) != 0 {
					t.Fatal("definite refusal changed published relay, origin health, or residency")
				}
			}
			read := func(key, want string) {
				t.Helper()
				got, err := api.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
				if want == "" {
					if connect.CodeOf(err) != connect.CodeNotFound {
						t.Fatalf("Vertex %q = %v/%v, want absent", key, got, err)
					}
				} else if err != nil || !proto.Equal(got.GetVertex(), value(key, want)) {
					t.Fatalf("Vertex %q = %v/%v, want %q", key, got, err, want)
				}
			}
			localPut := &pb.PutVertexRequest{Vertex: value(local, "new local")}
			checkRejected(false, func() error {
				_, err := api.PutVertex(ctx, localPut)
				return err
			})
			read(local, "old local")
			put, err := api.PutVertex(ctx, localPut)
			if err != nil || put.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("local connected Put = %v/%v", put, err)
			}
			read(local, "new local")
			origin := hlc.NodeID{0x62}
			mutation := func(seq uint64, op *pb.MutationOp) *pb.Mutation {
				stamp := rt.clock.Now()
				stamp.NodeID = origin
				return &pb.Mutation{Origin: origin[:], Seq: seq, Hlc: prototime.EncodeHLC(stamp), Op: op, NamespaceFormat: keyspace.Version}
			}
			apply := func(m *pb.Mutation, beforeValue string) {
				t.Helper()
				checkRejected(true, func() error { return service.ApplyMutation(ctx, m) })
				if seq, err := service.CommittedOriginSequence(ctx, origin); err != nil || seq != m.GetSeq()-1 {
					t.Fatalf("definite peer failure changed the published Origin: %d/%v", seq, err)
				}
				read(peer, beforeValue)
				pending := service.pendingMutations[origin][m.GetSeq()]
				if pending == nil || pending.applied || !proto.Equal(pending.mutation, m) {
					t.Fatal("definite peer failure lost the original unpublished mutation")
				}
				if err := service.ApplyMutation(ctx, m); err != nil {
					t.Fatal(err)
				}
				if seq, err := service.CommittedOriginSequence(ctx, origin); err != nil || seq != m.GetSeq() {
					t.Fatalf("peer recovery published Origin %d/%v", seq, err)
				}
			}
			peerPut := mutation(1, &pb.MutationOp{
				Op: &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: &pb.ReplicatedPutVertices{Entries: []*pb.ReplicatedPutVertex{
					{Outcome: &pb.ReplicatedPutVertex_Live{Live: value(keyspace.DataPrefix+peer, "new peer")}},
				}}},
			})
			apply(peerPut, "old peer")
			read(peer, "new peer")
			localDelete := &pb.DeleteVerticesRequest{Keys: []string{local, local}}
			checkRejected(false, func() error {
				_, err := api.DeleteVertices(ctx, localDelete)
				return err
			})
			read(local, "new local")
			deleted, err := api.DeleteVertices(ctx, localDelete)
			if err != nil || deleted.GetDeleted() != 1 || !slices.Equal(deleted.GetExisted(), []bool{true, false}) {
				t.Fatalf("local connected Delete = %v/%v", deleted, err)
			}
			peerDelete := mutation(2, &pb.MutationOp{
				Op: &pb.MutationOp_DeleteVertices{DeleteVertices: &pb.DeleteVerticesRequest{Keys: []string{keyspace.DataPrefix + peer, keyspace.DataPrefix + peer}}},
			})
			if profile.ttl != 0 {
				peerDelete.TombstoneExpiration = timestamppb.New(time.Unix(0, peerDelete.GetHlc().GetWallNs()).Add(profile.ttl))
			}
			apply(peerDelete, "new peer")
			if err := rt.log.VisitRetained(func(entry mutationlog.Entry) error {
				if entry.HLC.NodeID != origin {
					return nil
				}
				got, ok := graphMutationFromLog(entry.Op)
				want := map[uint64]*pb.Mutation{1: peerPut, 2: peerDelete}[got.GetSeq()]
				if want == nil || !ok || !proto.Equal(got, want) {
					t.Fatalf("selected peer relay did not preserve its original: %v / %v", got, want)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var originals [2]graphstore.Source
			for i, endpoint := range []string{local, peer} {
				edge := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + anchor, Head: keyspace.DataPrefix + endpoint}
				id := graphstore.SourceID{ContribID: graphcache.ContribID{byte(i + 1)}}
				source, found, err := rows.GetSource(old.Snapshot, old.Generation, edge, id)
				if err != nil || !found {
					t.Fatalf("prior pin Source %v = %v/%t/%v", edge, source, found, err)
				}
				originals[i] = source
			}
			checkSelected := func() {
				t.Helper()
				for i, endpoint := range []string{local, peer} {
					read(endpoint, "")
					edge := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + anchor, Head: keyspace.DataPrefix + endpoint}
					id := graphstore.SourceID{ContribID: graphcache.ContribID{byte(i + 1)}}
					if _, err := api.GetEdge(ctx, &pb.GetEdgeRequest{Tail: anchor, Head: endpoint}); connect.CodeOf(err) != connect.CodeNotFound {
						t.Fatalf("dangling Edge %v remained visible: %v", edge, err)
					}
					if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
						source, found, err := rows.GetSource(view.Snapshot, view.Generation, edge, id)
						if err != nil || !found || !source.Equal(originals[i]) {
							t.Fatalf("retained dangling Source %v = %v/%t/%v", edge, source, found, err)
						}
						floor, found, err := rows.GetFloor(view.Snapshot, view.Generation,
							graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: edge.Head})
						if err != nil || found != (profile.ttl != 0) || found && floor.HLC == (hlc.Timestamp{}) {
							t.Fatalf("D4 %q = %v/%t/%v", edge.Head, floor, found, err)
						}
						return view.Rows().VerifyGraphMetadata(ctx)
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			checkSelected()
			for key, want := range map[string]string{local: "old local", peer: "old peer"} {
				before, found, err := rows.GetVertex(old.Snapshot, old.Generation, keyspace.DataPrefix+key)
				if err != nil || !found || before.Value.GetString_() != want || !before.Expiration.IsZero() {
					t.Fatalf("prior pin %q = %v/%t/%v", key, before, found, err)
				}
			}
			if err := errors.Join(old.Close(), rt.Close()); err != nil {
				t.Fatal(err)
			}
			rt, service = openCertifiedReceiptGraph(t, cfg)
			api = service.Public()
			if seq, err := service.CommittedOriginSequence(ctx, origin); err != nil || seq != 2 ||
				rt.graph.VertexCount() != 1 || rt.graph.EdgeCount() != 2 {
				t.Fatalf("Full reopen changed Origin %d/%v or structural history", seq, err)
			}
			checkSelected()
		})
	}
}
