package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
)

func openByteBoundRelayGraph(t *testing.T, dir string, opts mutationlog.Options) (*ServingRuntime, *Executor) {
	t.Helper()
	ctx := t.Context()
	db, err := graphstore.Open(ctx, dir, hlc.NodeID{0x31})
	if err != nil {
		t.Fatal(err)
	}
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	graph.RetainDanglingEdgeHistory()
	graphcache.EnableStorageKeyPrefixIndex(graph)
	stage, err := RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(errors.Join(err, db.Close()))
	}
	rt, err := NewTarpGraphServingRuntime(ctx, graph, db, opts, stage, keyspace.Version)
	if err != nil {
		t.Fatal(errors.Join(err, db.Close()))
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt, rt.Executor()
}

func TestTarpRelayByteRetentionTightensBeforeReadiness(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	opts := mutationlog.Options{Capacity: 9}
	rt, s := openByteBoundRelayGraph(t, dir, opts)
	payload := make([]byte, 9<<20)
	for range 4 {
		if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: "value", Value: &pb.Vertex_Bytes{Bytes: payload},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	before := readTestRelayRetention(t, rt)
	if before.cut.first != 1 || before.cut.last != 4 {
		t.Fatalf("count-only relay = %+v", before)
	}
	assertRelayRetiredRowsPending(t, rt, 0)
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	opts.RetainedStorageByteLimit = tarpstorage.GraphMaxRecordBytes
	rt, s = openByteBoundRelayGraph(t, dir, opts)
	after := readTestRelayRetention(t, rt)
	first, _ := rt.log.FirstSeq()
	if after.cut.first != 2 || first != after.cut.first || after.physicalFirst != before.physicalFirst ||
		after.cut.last != before.cut.last || after.cut.digest != before.cut.digest ||
		after.cut.originWitness() != before.cut.originWitness() || assertPublishedRelayStorageBytes(t, rt) > opts.RetainedStorageByteLimit {
		t.Fatalf("reopened with tightened retention = %+v, ring first %d", after, first)
	}
	assertRelayRetiredRowsPending(t, rt, 1)
	origin, err := s.CommittedOriginSequence(ctx, rt.NodeID())
	if err != nil || origin != 4 {
		t.Fatalf("reopen changed the accepted Origin sequence: %d/%v", origin, err)
	}
	if err := s.reclaimRelayMaintenanceTurn(ctx); err != nil {
		t.Fatal(err)
	}
	drained := readTestRelayRetention(t, rt)
	if drained.physicalFirst != first || drained.cut != after.cut {
		t.Fatalf("scheduled cleanup changed the tightened logical cut: %+v", drained)
	}
	assertRelayRetiredRowsPending(t, rt, 0)
}

func TestTarpRelayByteRetentionPreservesPinnedHistoryAndExactReplay(t *testing.T) {
	for _, receipt := range []bool{false, true} {
		name := "GraphOnly"
		if receipt {
			name = "Receipt"
		}
		t.Run(name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			const limit = tarpstorage.GraphMaxRecordBytes
			opts := mutationlog.Options{Capacity: 192, RetainedStorageByteLimit: limit}
			var rt *ServingRuntime
			var s *Executor
			cfg := durableRuntimeTestConfig(dir)
			cfg.NamespaceFormat, cfg.Log = keyspace.Version, opts
			cfg.Receipt.MaxEntries = 192
			cfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
				graph.RetainDanglingEdgeHistory()
				graphcache.EnableStorageKeyPrefixIndex(graph)
				return nil
			}
			smallRows := 60
			smallBytes, largeBytes := 480<<10, 26<<20
			if receipt {
				rt, s = openTarpReceiptTestRuntime(t, dir, cfg, true)
				// Receipt Vertex WAL includes both the original and accepted
				// payload under its independent 8 MiB frame limit.
				smallRows = 158
				smallBytes, largeBytes = 105<<10, (4<<20)-(64<<10)
			} else {
				rt, s = openByteBoundRelayGraph(t, dir, opts)
			}

			var original *pb.PutVerticesRequest
			var originalResult *pb.PutVerticesResponse
			payload := bytes.Repeat([]byte{0x31}, smallBytes)
			for i := range smallRows {
				req := &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{
					Key: "value", Value: &pb.Vertex_Bytes{Bytes: payload},
				}}}
				if receipt {
					req.ReceiptContext = publicReceiptContext(t, rt, byte(i+1), 1)
				}
				got, err := s.Public().PutVertices(ctx, req)
				if err != nil {
					t.Fatalf("seed relay row %d: %v", i, err)
				}
				if i == 0 {
					original, originalResult = req, got
				}
			}
			before := readTestRelayRetention(t, rt)
			if before.cut.first != 1 || before.cut.last != uint64(smallRows) || before.physicalFirst != 1 {
				t.Fatalf("seed relay = %+v", before)
			}
			pin, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = pin.Close() })
			initialKey := tarpEntryKey(pin.Generation, 1)
			initial, err := pin.Snapshot.Get(initialKey)
			if err != nil {
				t.Fatal(err)
			}
			large := bytes.Repeat([]byte{0x88}, largeBytes)
			req := &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{
				Key: "value", Value: &pb.Vertex_Bytes{Bytes: large},
			}}}
			if receipt {
				req.ReceiptContext = publicReceiptContext(t, rt, 0xfa, 1)
				beforeBytes := assertPublishedRelayStorageBytes(t, rt)
				refused := errors.New("reject prepared Graph and relay write")
				stage := rt.tarp.stage
				rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
					return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: refused}
				}
				_, err := s.Public().PutVertices(ctx, req)
				rt.tarp.stage = stage
				if !errors.Is(err, refused) || readTestRelayRetention(t, rt) != before || rt.MutationLogRetainedStorageBytes() != beforeBytes {
					t.Fatalf("definite failure changed the selected suffix: %v", err)
				}
				assertRelayRetiredRowsPending(t, rt, 0)
			}
			if _, err := s.Public().PutVertices(ctx, req); err != nil {
				t.Fatal(err)
			}
			after := readTestRelayRetention(t, rt)
			first, _ := rt.log.FirstSeq()
			if first != after.cut.first || after.cut.last != uint64(smallRows+1) || after.physicalFirst != 1+relayReclaimPerAppend ||
				after.cut.first <= after.physicalFirst {
				t.Fatalf("retirement did not separate logical and physical cuts: ring=%d database=%+v", first, after)
			}
			assertRelayRetiredRowsPending(t, rt, first-after.physicalFirst)
			charge := assertPublishedRelayStorageBytes(t, rt)
			if charge > limit || charge+after.previousBytes <= limit {
				t.Fatalf("suffix charge = %d with previous %d, want longest suffix under %d", charge, after.previousBytes, limit)
			}
			gap := rt.Replication().Subscribe(ctx, &pb.SubscribeRequest{
				FromLocalSeq: first - 1, NamespaceFormat: keyspace.Version, AcceptGraphMutations: true, AcceptReceiptEnvelopes: receipt,
			}, subscribeTestSender(func(*pb.SubscribeResponse) error {
				t.Fatal("a new subscriber received physically retained but obsolete history")
				return nil
			}))
			if connect.CodeOf(gap) != connect.CodeFailedPrecondition {
				t.Fatalf("obsolete resume = %v, want a proved replay gap", gap)
			}
			if !receipt {
				if err := s.reclaimRelayMaintenanceTurn(ctx); err != nil {
					t.Fatal(err)
				}
				idle := readTestRelayRetention(t, rt)
				if idle.cut != after.cut || idle.physicalFirst != first || assertPublishedRelayStorageBytes(t, rt) != charge {
					t.Fatalf("idle reclamation changed the selected suffix: %+v", idle)
				}
				assertRelayRetiredRowsPending(t, rt, 0)
			}
			stillPinned, err := pin.Snapshot.Get(initialKey)
			if err != nil || !bytes.Equal(initial, stillPinned) {
				t.Fatalf("byte eviction changed the original pinned row: %v", err)
			}
			if err := pin.Close(); err != nil {
				t.Fatal(err)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}

			opts.RetainedStorageByteLimit = 0
			if receipt {
				cfg.Log = opts
				rt, s = openTarpReceiptTestRuntime(t, dir, cfg, false)
			} else {
				rt, s = openByteBoundRelayGraph(t, dir, opts)
			}
			reopened := readTestRelayRetention(t, rt)
			expectedPhysical := first
			if receipt {
				expectedPhysical = after.physicalFirst
			}
			if reopened.cut != after.cut || reopened.physicalFirst != expectedPhysical || assertPublishedRelayStorageBytes(t, rt) != charge {
				t.Fatalf("count-only reopen changed the selected suffix: %+v", reopened)
			}
			assertRelayRetiredRowsPending(t, rt, first-expectedPhysical)
			if receipt {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				if _, err := rt.MutationLogRetiredRowsPending(canceled); !errors.Is(err, context.Canceled) {
					t.Fatalf("interrupted observation = %v", err)
				}
				if err := s.reclaimRelayMaintenanceTurn(canceled); !errors.Is(err, context.Canceled) || readTestRelayRetention(t, rt) != reopened {
					t.Fatalf("interrupted idle cleanup moved its debt: %v", err)
				}
				got, err := s.Public().PutVertices(ctx, original)
				if err != nil || !proto.Equal(got, originalResult) {
					t.Fatalf("original Receipt after byte eviction = %v/%v", got, err)
				}
				if err := s.reclaimRelayMaintenanceTurn(ctx); err != nil {
					t.Fatal(err)
				}
				drained := readTestRelayRetention(t, rt)
				if drained.physicalFirst != first || drained.cut != after.cut || rt.tarp.reclaimPending.Load() != nil {
					t.Fatalf("count-only resumed maintenance lost its exact debt: %+v", drained)
				}
				assertRelayRetiredRowsPending(t, rt, 0)
			}
			got, err := s.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "value"})
			if err != nil || !bytes.Equal(got.GetVertex().GetBytes(), large) {
				t.Fatalf("reopen lost the selected Graph outcome: %v", err)
			}
			if tip, _ := rt.log.LastSeq(); tip != after.cut.last {
				t.Fatalf("reopen or replay changed relay tip to %d", tip)
			}
		})
	}
}

func assertRelayRetiredRowsPending(t *testing.T, rt *ServingRuntime, want uint64) {
	t.Helper()
	pins := rt.tarp.db.StorageObservation().GraphReadViews
	rows, err := rt.MutationLogRetiredRowsPending(t.Context())
	if err != nil || rows != want {
		t.Fatalf("relay retired rows = %d/%v, want %d", rows, err, want)
	}
	if got := rt.tarp.db.StorageObservation().GraphReadViews; got != pins {
		t.Fatalf("relay observation changed open pins from %d to %d", pins, got)
	}
}

type testRelayRetentionCut struct {
	cut           tarpRelayCut
	physicalFirst uint64
	previousBytes uint64
}

func readTestRelayRetention(t *testing.T, rt *ServingRuntime) testRelayRetentionCut {
	t.Helper()
	var got testRelayRetentionCut
	if err := rt.GraphStore().WithReadView(func(v *graphstore.ReadView) error {
		var err error
		got.cut, err = rt.tarp.readCut(v.Snapshot, v.Generation)
		if err != nil {
			return err
		}
		got.physicalFirst, err = readRelayPhysicalFirst(t.Context(), v.Snapshot, v.Generation, got.cut.first)
		if err != nil {
			return err
		}
		if got.physicalFirst < got.cut.first {
			key := tarpEntryKey(v.Generation, got.cut.first-1)
			prior, err := v.Snapshot.Get(key)
			if err != nil {
				return err
			}
			got.previousBytes = rt.tarp.retainedRelayBytes(key, prior)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return got
}
