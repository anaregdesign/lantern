package dataruntime

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
)

func TestNativePeerD4HistoryGuardsGraphAndCertifiedReceipt(t *testing.T) {
	synctest.Test(t, testNativePeerD4HistoryGuardsGraphAndCertifiedReceipt)
}

func testNativePeerD4HistoryGuardsGraphAndCertifiedReceipt(t *testing.T) {
	ctx := t.Context()
	senderConfig := certifiedReceiptOrdinaryAddConfig(t.TempDir())
	sender, source := openTarpReceiptTestRuntime(t, senderConfig.Path, senderConfig, true)
	receiverConfig := certifiedReceiptOrdinaryAddConfig(t.TempDir())
	receiverConfig.NodeID = hlc.NodeID{0x33}
	seed, _ := openTarpReceiptTestRuntime(t, receiverConfig.Path, receiverConfig, true)

	const stale, other = "stale", "other"
	for i, key := range []string{other, stale} {
		_, err := source.Public().PutVertices(ctx, &pb.PutVerticesRequest{
			Vertices:       []*pb.Vertex{{Key: key, Value: &pb.Vertex_String_{String_: key}}},
			ReceiptContext: publicReceiptContext(t, sender, 0x71+byte(i), 1),
		})
		if err != nil {
			t.Fatalf("produce certified Receipt Original: %v", err)
		}
	}
	var wire []*pb.Mutation
	for _, entry := range mustRetainedPayloads(t, sender.log) {
		original, err := entry.Op.(*vertexPutReceiptEnvelope).ReplicationMutation()
		if err != nil {
			t.Fatal(err)
		}
		wire = append(wire, original)
	}
	if len(wire) != 2 {
		t.Fatalf("sender produced %d Originals", len(wire))
	}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	wall := time.Now()
	retired := hlc.Timestamp{WallNs: wire[1].GetHlc().GetWallNs() + 1, NodeID: seed.NodeID()}
	timedFloor := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: keyspace.DataPrefix + stale}
	if err := seed.GraphStore().UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return rows.PutFloor(writer, gen, timedFloor, graphstore.Floor{
			HLC: retired, Expiration: wall.Add(time.Minute),
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	receiver, target := openCertifiedReceiptGraph(t, receiverConfig)
	target.frames = &certifiedReplicationFrames{maxBytes: 1 << 20}
	if !target.requiresNativeGraphStage() {
		t.Fatal("fixture must use the native peer publication path")
	}
	if err := target.ApplyMutation(ctx, wire[0]); err != nil {
		t.Fatalf("healthy certified peer Receipt: %v", err)
	}

	refuse := func(delivery *pb.Mutation, wantSeq uint64) {
		t.Helper()
		revision, relay := receiver.GraphStore().CommittedRevision(), receiver.log.Len()
		if err := target.ApplyMutation(ctx, delivery); connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, errHistoricalD4Reconciliation) {
			t.Fatalf("stale %T = %v, want D4 reconciliation", delivery.GetOp().GetOp(), err)
		}
		origin := hlc.NodeID(delivery.GetOrigin())
		if seq := requireCommittedOriginSequence(t, target, origin); seq != wantSeq || receiver.log.Len() != relay || receiver.GraphStore().CommittedRevision() != revision {
			t.Fatalf("refusal advanced the selected cut: seq %d, relay %d, revision %d", seq, receiver.log.Len(), receiver.GraphStore().CommittedRevision())
		}
		if pending := target.pendingMutations[origin][delivery.GetSeq()]; pending == nil || pending.applied || pending.released {
			t.Fatal("historical delivery lost its exact unapplied queue owner")
		}
	}
	assertRetirement := func(wantRetired bool) {
		t.Helper()
		if err := receiver.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			_, primary, err := rows.RetainedD4(ctx, view.Rows(), timedFloor)
			if err != nil {
				return err
			}
			stamp, recorded, err := rows.RetiredD4(ctx, view.Rows(), timedFloor)
			if err != nil {
				return err
			}
			if primary == wantRetired || recorded != wantRetired || recorded && stamp != retired {
				t.Fatalf("D4 selected primary=%t, retirement=%t/%v, want retired %t", primary, recorded, stamp, wantRetired)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(2 * time.Minute)
	assertRetirement(false)
	refuse(wire[1], 1) // Deadline has passed, primary still physically selected.
	if err := receiver.Close(); err != nil {
		t.Fatal(err)
	}
	receiver, target = openCertifiedReceiptGraph(t, receiverConfig)
	target.frames = &certifiedReplicationFrames{maxBytes: 1 << 20}
	assertRetirement(true)
	refuse(wire[1], 1) // Startup retired the elapsed primary.

	put := func(origin hlc.NodeID, stamp int64) *pb.Mutation {
		m := observationMutation(origin, 1)
		m.NamespaceFormat = keyspace.Version
		m.Hlc = newHLC(stamp, origin)
		m.GetOp().GetPutVertex().GetVertex().Key = timedFloor.Key
		return m
	}
	refuse(put(hlc.NodeID{0x34}, retired.WallNs-1), 0)
	if err := target.ApplyMutation(ctx, put(hlc.NodeID{0x35}, time.Now().UnixNano())); err != nil {
		t.Fatalf("newer ordered Put may supersede the retired floor: %v", err)
	}
}
