package dataruntime

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/anaregdesign/lantern/core/filewal"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
)

func receiptWALUnionGraphFixture(op *pb.MutationOp) *pb.Mutation {
	origin := bytes.Repeat([]byte{0x31}, len(hlc.NodeID{}))
	m := &pb.Mutation{
		Seq: 7, Origin: origin,
		Hlc: &pb.HLCTimestamp{WallNs: 1730000000000000000, Logical: 4, NodeId: append([]byte(nil), origin...)},
		Op:  op,
	}
	switch op.GetOp().(type) {
	case *pb.MutationOp_DeleteVertex, *pb.MutationOp_DeleteVertices,
		*pb.MutationOp_DeleteEdge, *pb.MutationOp_DeleteEdges,
		*pb.MutationOp_DeleteEdgeContribution, *pb.MutationOp_DeleteEdgeContributions:
		m.TombstoneExpiration = timestamppb.New(time.Unix(1730003600, 0))
	}
	return m
}

func TestRelayOriginalProofChangesChainAndPreservesCanonicalDigest(t *testing.T) {
	_, receipt := receiptEdgeDeleteCodecFixture(t, nil)
	graph := receiptWALUnionGraphFixture(&pb.MutationOp{Op: &pb.MutationOp_PutVertex{
		PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "signed"}},
	}})
	for _, tc := range []struct {
		name string
		op   mutationlog.MutationOp
	}{{"Graph", graph}, {"Receipt", receipt}} {
		t.Run(tc.name, func(t *testing.T) {
			const chainPrefix = 32
			unsigned, err := encodeRelayRecordWithProofSpace(tc.op, chainPrefix)
			if err != nil {
				t.Fatal(err)
			}
			m, ok := graphMutationFromLog(tc.op)
			if !ok {
				t.Fatal("fixture has no Original")
			}
			before, err := tarpLocalOriginalForRecord(tc.op, unsigned[chainPrefix:], m)
			if err != nil {
				t.Fatal(err)
			}
			statement, err := historycoverage.OriginalForMutation(m, before.digest)
			if err != nil {
				t.Fatal(err)
			}
			proof, err := (historycoverage.OriginalProof{Domain: [32]byte{1}, Certificate: [32]byte{2},
				Epoch: 3, Original: statement, Signature: [64]byte{4}}).MarshalBinary()
			if err != nil {
				t.Fatal(err)
			}
			unsignedDigest := tarpEntryDigest([32]byte{}, 1, unsigned[chainPrefix:])
			sealed, err := appendTarpRelayProof(unsigned, chainPrefix, proof)
			if err != nil || len(sealed)-len(unsigned) != len(proof) {
				t.Fatalf("seal original: %v", err)
			}
			raw := sealed[chainPrefix:]
			signedDigest := tarpEntryDigest([32]byte{}, 1, raw)
			if signedDigest == unsignedDigest {
				t.Fatal("retained chain did not include the proof")
			}
			decoded, err := decodeReceiptWALUnion(raw)
			carrier, signed := decoded.(*nativeRelayOriginal)
			if err != nil || !signed || !bytes.Equal(carrier.proof[:], proof) {
				t.Fatalf("replay did not retain the exact proof: %T %v", decoded, err)
			}
			frame, err := subscribeMutationFrame(decoded)
			if err != nil || !bytes.Equal(frame.GetMutation().GetD4OriginalProof(), proof) {
				t.Fatalf("private relay lost the retained proof: %v", err)
			}
			projection, ok := graphMutationFromLog(decoded)
			if !ok || len(projection.GetD4OriginalProof()) != 0 {
				t.Fatal("graph projection carried a private relay proof")
			}
			if got, err := tarpLocalOriginalForRecord(decoded, raw, projection); err != nil || got != before {
				t.Fatalf("signed record changed canonical Original: %+v %v", got, err)
			}
			encodedAgain, err := encodeRelayRecord(decoded, chainPrefix)
			if err != nil || !bytes.Equal(encodedAgain, sealed) {
				t.Fatalf("signed record did not round-trip exactly: %v", err)
			}
			raw[len(raw)-1] ^= 1
			if tarpEntryDigest([32]byte{}, 1, raw) == signedDigest || !bytes.Equal(carrier.proof[:], proof) {
				t.Fatal("proof tampering escaped the chain or altered the decoded owner")
			}
		})
	}
}

func receiptWALUnionGraphHLC(m *pb.Mutation) hlc.Timestamp {
	var node hlc.NodeID
	copy(node[:], m.Hlc.NodeId)
	return hlc.Timestamp{WallNs: m.Hlc.WallNs, Logical: m.Hlc.Logical, NodeID: node}
}

func receiptWALUnionRawGraphProto(protobuf []byte, repeatedCount uint32) []byte {
	body := make([]byte, walwire.GraphHeaderSize+len(protobuf))
	binary.BigEndian.PutUint32(body[:4], uint32(len(protobuf)))
	binary.BigEndian.PutUint32(body[4:8], repeatedCount)
	copy(body[walwire.GraphHeaderSize:], protobuf)
	raw := make([]byte, walwire.RecordHeaderSize+len(body))
	copy(raw[:8], walwire.RecordMagic)
	raw[8] = walwire.KindGraph
	binary.BigEndian.PutUint32(raw[12:16], uint32(len(body)))
	copy(raw[walwire.RecordHeaderSize:], body)
	return raw
}

func TestOrdinaryGraphEffectRecordSizeMatchesWAL(t *testing.T) {
	for _, tc := range []struct {
		name       string
		op         *pb.MutationOp
		headerSize int
		itemSize   int
	}{
		{"Put", &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{
			Vertices: []*pb.Vertex{{Key: "same"}, nil, {Key: "same", Value: &pb.Vertex_Bytes{Bytes: []byte{0xff}}}},
		}}}, graphPutEffectWALHeaderSize, graphPutEffectWALItemSize},
		{"Add", &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{
			Edges: []*pb.Edge{{Tail: "t", Head: "h", Weight: 2}, nil, {Tail: "t", Head: "h", Weight: -1}},
		}}}, graphAddEffectWALHeaderSize, graphEffectIndexBytes},
		{"Delete", &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: &pb.DeleteVerticesRequest{
			Keys: []string{"same", "same"},
		}}}, graphDeleteEffectWALHeaderSize, graphEffectIndexBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			effect, err := checkGraphEffectPublicationShape(receiptWALUnionGraphFixture(tc.op))
			if err != nil {
				t.Fatal(err)
			}
			size, err := ordinaryGraphEffectRecordSize(effect)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := encodeReceiptWALUnion(effect)
			if err != nil || len(raw) != size {
				t.Fatalf("ordinary graph effect record = %d/%v, planned %d", len(raw), err, size)
			}
			const count = 2
			maxBody := walwire.MaxRecordBytes - walwire.RecordHeaderSize
			graphLimit := maxBody - tc.headerSize - tc.itemSize*count
			if got, err := graphEffectBodySize(tc.name, graphLimit, tc.headerSize, tc.itemSize, count); err != nil || got != maxBody {
				t.Fatalf("exact effect body limit = %d/%v, want %d", got, err, maxBody)
			}
			if _, err := graphEffectBodySize(tc.name, graphLimit+1, tc.headerSize, tc.itemSize, count); !errors.Is(err, walwire.ErrInvalidRecord) {
				t.Fatalf("over-limit effect body accepted: %v", err)
			}
		})
	}
}

func TestOrdinaryGraphEffectRecordSizeAtEncodedLimit(t *testing.T) {
	payload := make([]byte, walwire.MaxRecordBytes)
	value := &pb.Vertex_Bytes{Bytes: payload}
	m := receiptWALUnionGraphFixture(&pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{nil, {Key: "payload", Value: value}},
	}}})
	// The resized payload stays in the same protobuf varint widths.
	overhead := proto.Size(m) - len(payload) + walwire.GraphHeaderSize + 4 +
		graphPutEffectWALHeaderSize + graphPutEffectWALItemSize + walwire.RecordHeaderSize
	limit := walwire.MaxRecordBytes - overhead
	value.Bytes = payload[:limit]
	effect, err := checkGraphEffectPublicationShape(m)
	if err != nil {
		t.Fatal(err)
	}
	size, err := ordinaryGraphEffectRecordSize(effect)
	if err != nil || size != walwire.MaxRecordBytes {
		t.Fatalf("planned exact WAL limit = %d/%v, want %d", size, err, walwire.MaxRecordBytes)
	}
	raw, err := encodeReceiptWALUnion(effect)
	if err != nil || len(raw) != size {
		t.Fatalf("encoded exact WAL limit = %d/%v, want %d", len(raw), err, size)
	}
	value.Bytes = payload[:limit+1]
	if _, err := checkGraphEffectPublicationShape(m); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("over-limit effect preflight accepted: %v", err)
	}
	if raw, err := encodeReceiptWALUnion(effect); raw != nil || !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("over-limit effect encoder produced %d bytes/%v", len(raw), err)
	}
}

func TestReceiptWALUnionCodecRejectsSupersededVersions(t *testing.T) {
	mutation := receiptWALUnionGraphFixture(&pb.MutationOp{
		Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{}},
	})
	current, err := encodeReceiptWALUnion(mutation)
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []byte{2, 3, 4, 5, 6, 7, 8} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			old := append([]byte(nil), current...)
			old[4] = version
			if _, err := decodeReceiptWALUnion(old); !errors.Is(err, walwire.ErrInvalidRecord) {
				t.Fatalf("superseded WAL union v%d decoded: %v", version, err)
			}
		})
	}
}

func TestReceiptWALUnionV7RefusesUnclassifiedGraphAndReceipts(t *testing.T) {
	graph := receiptWALUnionGraphFixture(&pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{}}})
	_, oldReceipt := receiptEdgeDeleteCodecFixture(t, nil)
	for _, op := range []mutationlog.MutationOp{graph, oldReceipt} {
		raw, err := encodeReceiptWALUnion(op)
		if err != nil {
			t.Fatal(err)
		}
		for _, version := range []byte{4, 5, 6} {
			raw[4] = version
			if _, err := decodeReceiptWALUnion(raw); !errors.Is(err, walwire.ErrInvalidRecord) {
				t.Fatalf("unclassified v%d history accepted: %v", version, err)
			}
		}
	}
}

func TestReceiptWALUnionContributionDeleteNeedsV5Envelope(t *testing.T) {
	entry, envelope := receiptEdgeContributionDeleteCodecFixture(t)
	raw, err := encodeReceiptWALUnion(entry.Op)
	if err != nil || raw[8] != walwire.KindEdgeContributionDelete ||
		string(raw[:8]) != walwire.RecordMagic {
		t.Fatalf("distinct WAL kind/version = %x, %v", raw[:min(len(raw), 16)], err)
	}
	decoded, err := decodeReceiptWALUnion(raw)
	if err != nil {
		t.Fatal(err)
	}
	received, ok := decoded.(*edgeContributionDeleteReceiptEnvelope)
	if !ok || !reflect.DeepEqual(received.Receipts, envelope.Receipts) ||
		!reflect.DeepEqual(received.OriginalKeys, envelope.OriginalKeys) ||
		!reflect.DeepEqual(received.Accepted, envelope.Accepted) {
		t.Fatalf("contribution receipt union roundtrip = %T %+v", decoded, decoded)
	}
	if err := validateReceiptWALUnionEntry(mutationlog.Entry{
		Seq: entry.Seq, HLC: entry.HLC, Op: decoded,
	}); err != nil {
		t.Fatalf("contribution Delete WAL entry invalid: %v", err)
	}
	legacy := append([]byte(nil), raw...)
	legacy[4] = 4
	if _, err := decodeReceiptWALUnion(legacy); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("contribution receipt smuggled into v4: %v", err)
	}
	if _, err := encodeReceiptWALUnion(envelope.GraphMutation()); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("graph-only contribution Delete lost receipt evidence: %v", err)
	}
	wired, err := envelope.ReplicationMutation()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := encodeReceiptWALUnion(wired); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("raw receipt-bearing protobuf bypassed WAL evidence: %v", err)
	}
}

func TestReceiptWALUnionGraphOnlyContributionDeleteEffect(t *testing.T) {
	key := &pb.EdgeContributionKey{Tail: "tail", Head: "head", ContribId: bytes.Repeat([]byte{0x7a}, 24)}
	for _, tc := range []struct {
		name string
		op   *pb.MutationOp
	}{
		{"singular", &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContribution{
			DeleteEdgeContribution: &pb.DeleteEdgeContributionRequest{
				Tail: key.Tail, Head: key.Head, ContribId: append([]byte(nil), key.ContribId...),
			},
		}}},
		{"plural", &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContributions{
			DeleteEdgeContributions: &pb.DeleteEdgeContributionsRequest{
				Contributions: []*pb.EdgeContributionKey{key},
			},
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutation := receiptWALUnionGraphFixture(tc.op)
			effect, err := newGraphDeleteEffectEnvelope(mutation, []int{0})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := encodeReceiptWALUnion(mutation); !errors.Is(err, walwire.ErrInvalidRecord) {
				t.Fatalf("plain contribution Delete bypassed accepted-effect sidecar: %v", err)
			}
			raw, err := encodeReceiptWALUnion(effect)
			if err != nil {
				t.Fatalf("encode graph-only contribution Delete effect: %v", err)
			}
			decoded, err := decodeReceiptWALUnion(raw)
			if err != nil {
				t.Fatalf("decode graph-only contribution Delete effect: %v", err)
			}
			got, ok := decoded.(*graphDeleteEffectEnvelope)
			if !ok || !proto.Equal(got.Mutation, mutation) ||
				!reflect.DeepEqual(got.AcceptedIndexes, effect.AcceptedIndexes) {
				t.Fatalf("graph-only contribution Delete effect = %T %+v", decoded, decoded)
			}
			legacy := append([]byte(nil), raw...)
			legacy[4] = 4
			if _, err := decodeReceiptWALUnion(legacy); !errors.Is(err, walwire.ErrInvalidRecord) {
				t.Fatalf("v5 graph-only contribution Delete smuggled into v4: %v", err)
			}
			withContext := proto.Clone(mutation).(*pb.Mutation)
			switch op := withContext.GetOp().GetOp().(type) {
			case *pb.MutationOp_DeleteEdgeContribution:
				op.DeleteEdgeContribution.ReceiptContext = &pb.MutationReceiptContext{}
			case *pb.MutationOp_DeleteEdgeContributions:
				op.DeleteEdgeContributions.ReceiptContext = &pb.MutationReceiptContext{}
			}
			if _, err := newGraphDeleteEffectEnvelope(withContext, []int{0}); !errors.Is(err, walwire.ErrInvalidRecord) {
				t.Fatalf("receipt context entered graph-only contribution Delete: %v", err)
			}
			if _, err := encodeReceiptWALUnion(&graphDeleteEffectEnvelope{
				Mutation: withContext, AcceptedIndexes: []uint32{0},
			}); !errors.Is(err, walwire.ErrInvalidRecord) {
				t.Fatalf("receipt context entered graph-only WAL: %v", err)
			}
			protobuf, err := proto.Marshal(withContext)
			if err != nil {
				t.Fatal(err)
			}
			count := uint32(len(withContext.GetOp().GetDeleteEdgeContributions().GetContributions()))
			graphBody := receiptWALUnionRawGraphProto(protobuf, count)[walwire.RecordHeaderSize:]
			body := make([]byte, 8+len(graphBody)+4)
			binary.BigEndian.PutUint32(body[:4], uint32(len(graphBody)))
			copy(body[4:], graphBody)
			binary.BigEndian.PutUint32(body[4+len(graphBody):], 1)
			malformed := make([]byte, walwire.RecordHeaderSize+len(body))
			copy(malformed[:8], walwire.RecordMagic)
			malformed[8] = walwire.KindGraphDeleteEffect
			binary.BigEndian.PutUint32(malformed[12:16], uint32(len(body)))
			copy(malformed[walwire.RecordHeaderSize:], body)
			if _, err := decodeReceiptWALUnion(malformed); !errors.Is(err, walwire.ErrInvalidRecord) {
				t.Fatalf("receipt context decoded from graph-only Delete sidecar: %v", err)
			}
		})
	}
}

func TestReceiptWALUnionCodecNonDeleteGraphArms(t *testing.T) {
	// A graph Delete now requires its accepted-effect envelope. Other graph
	// arms retain the existing exact protobuf and nil-slot codec behavior.
	arms := []struct {
		name string
		op   *pb.MutationOp
	}{
		{"put vertex", &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{}}}},
		{"put vertices", &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{}}}},
		{"add edge", &pb.MutationOp{Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{}}}},
		{"add edges", &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{}}}},
		{"put edge", &pb.MutationOp{Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{}}}},
		{"put edges", &pb.MutationOp{Op: &pb.MutationOp_PutEdges{PutEdges: &pb.PutEdgesRequest{}}}},
		{"replicated put vertices", &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: &pb.ReplicatedPutVertices{}}}},
		{"replicated put edges", &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutEdges{ReplicatedPutEdges: &pb.ReplicatedPutEdges{}}}},
	}
	for _, arm := range arms {
		t.Run(arm.name, func(t *testing.T) {
			want := receiptWALUnionGraphFixture(arm.op)
			raw, err := encodeReceiptWALUnion(want)
			if err != nil {
				t.Fatal(err)
			}
			again, err := encodeReceiptWALUnion(want)
			if err != nil || !bytes.Equal(raw, again) {
				t.Fatalf("nondeterministic encode: %v", err)
			}
			decoded, err := decodeReceiptWALUnion(raw)
			if err != nil {
				t.Fatal(err)
			}
			got, ok := decoded.(*pb.Mutation)
			if !ok || !proto.Equal(got, want) {
				t.Fatalf("graph arm roundtrip: got %T %v, want %v", decoded, decoded, want)
			}
			if err := validateReceiptWALUnionEntry(mutationlog.Entry{Seq: 99, HLC: receiptWALUnionGraphHLC(got), Op: got}); err != nil {
				t.Fatalf("relay-local seq must be independent: %v", err)
			}
		})
	}
}

func TestReceiptWALUnionCodecRejectsNonFiniteSourceEdgeWeights(t *testing.T) {
	for _, weight := range []float32{float32(math.NaN()), float32(math.Inf(1)), float32(math.Inf(-1))} {
		for _, tc := range []struct {
			name string
			op   *pb.MutationOp
		}{
			{"singular Put", &pb.MutationOp{Op: &pb.MutationOp_PutEdge{
				PutEdge: &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "a", Head: "b", Weight: weight}},
			}}},
			{"plural Put", &pb.MutationOp{Op: &pb.MutationOp_PutEdges{
				PutEdges: &pb.PutEdgesRequest{Edges: []*pb.Edge{{Tail: "a", Head: "b", Weight: weight}}},
			}}},
			{"singular Add", &pb.MutationOp{Op: &pb.MutationOp_AddEdge{
				AddEdge: &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "a", Head: "b", Weight: weight}},
			}}},
			{"plural Add", &pb.MutationOp{Op: &pb.MutationOp_AddEdges{
				AddEdges: &pb.AddEdgesRequest{Edges: []*pb.Edge{{Tail: "a", Head: "b", Weight: weight}}},
			}}},
		} {
			t.Run(fmt.Sprintf("%s/%08x", tc.name, math.Float32bits(weight)), func(t *testing.T) {
				if _, err := encodeReceiptWALUnion(receiptWALUnionGraphFixture(tc.op)); !errors.Is(err, walwire.ErrInvalidRecord) {
					t.Fatalf("non-finite WAL source encoded: %v", err)
				}
			})
		}
	}
	finite := receiptWALUnionGraphFixture(&pb.MutationOp{Op: &pb.MutationOp_AddEdges{
		AddEdges: &pb.AddEdgesRequest{Edges: []*pb.Edge{
			{Tail: "a", Head: "b", Weight: math.MaxFloat32},
			{Tail: "a", Head: "b", Weight: math.MaxFloat32},
		}},
	}})
	if _, err := encodeReceiptWALUnion(finite); err != nil {
		t.Fatalf("finite contributions whose sum overflows rejected: %v", err)
	}
}

func TestReceiptWALUnionCodecRejectsReceiptContextInGraphArm(t *testing.T) {
	context := &pb.MutationReceiptContext{}
	for _, tc := range []struct {
		name string
		op   *pb.MutationOp
	}{
		{
			"add edge",
			&pb.MutationOp{Op: &pb.MutationOp_AddEdge{
				AddEdge: &pb.AddEdgeRequest{ReceiptContext: context},
			}},
		},
		{
			"add edges",
			&pb.MutationOp{Op: &pb.MutationOp_AddEdges{
				AddEdges: &pb.AddEdgesRequest{ReceiptContext: context},
			}},
		},
		{
			"put vertex",
			&pb.MutationOp{Op: &pb.MutationOp_PutVertex{
				PutVertex: &pb.PutVertexRequest{ReceiptContext: context},
			}},
		},
		{
			"put vertices",
			&pb.MutationOp{Op: &pb.MutationOp_PutVertices{
				PutVertices: &pb.PutVerticesRequest{ReceiptContext: context},
			}},
		},
		{
			"delete vertex",
			&pb.MutationOp{Op: &pb.MutationOp_DeleteVertex{
				DeleteVertex: &pb.DeleteVertexRequest{ReceiptContext: context},
			}},
		},
		{
			"delete vertices",
			&pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{
				DeleteVertices: &pb.DeleteVerticesRequest{ReceiptContext: context},
			}},
		},
		{
			"delete edge",
			&pb.MutationOp{Op: &pb.MutationOp_DeleteEdge{
				DeleteEdge: &pb.DeleteEdgeRequest{ReceiptContext: context},
			}},
		},
		{
			"delete edges",
			&pb.MutationOp{Op: &pb.MutationOp_DeleteEdges{
				DeleteEdges: &pb.DeleteEdgesRequest{ReceiptContext: context},
			}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutation := receiptWALUnionGraphFixture(tc.op)
			if _, err := encodeReceiptWALUnion(mutation); !errors.Is(err, walwire.ErrInvalidRecord) {
				t.Fatalf("receipt context encoded as a graph mutation: %v", err)
			}
			protobuf, err := proto.Marshal(mutation)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeReceiptWALUnion(
				receiptWALUnionRawGraphProto(protobuf, 0),
			); !errors.Is(err, walwire.ErrInvalidRecord) {
				t.Fatalf("receipt context decoded as a graph mutation: %v", err)
			}
		})
	}
}

func TestReceiptWALUnionCodecPreservesGraphNilSlots(t *testing.T) {
	// Ordinary relay batches keep nil elements distinct from empty messages,
	// including their original request indexes.
	arms := []struct {
		name string
		op   *pb.MutationOp
	}{
		{"put vertices", &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{nil, {}, {Key: "v"}, nil}}}}},
		{"add edges", &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{Edges: []*pb.Edge{nil, {}, {Tail: "t", Head: "h"}, nil}}}}},
		{"put edges", &pb.MutationOp{Op: &pb.MutationOp_PutEdges{PutEdges: &pb.PutEdgesRequest{Edges: []*pb.Edge{nil, {}, {Tail: "t", Head: "h"}, nil}}}}},
	}
	for _, arm := range arms {
		t.Run(arm.name, func(t *testing.T) {
			want := receiptWALUnionGraphFixture(arm.op)
			raw, err := encodeReceiptWALUnion(want)
			if err != nil {
				t.Fatal(err)
			}
			gotOp, err := decodeReceiptWALUnion(raw)
			if err != nil {
				t.Fatal(err)
			}
			got := gotOp.(*pb.Mutation)
			if !proto.Equal(got, want) {
				t.Fatalf("graph with nil slots changed: got %+v, want %+v", got, want)
			}
			reencoded, err := encodeReceiptWALUnion(got)
			if err != nil || !bytes.Equal(reencoded, raw) {
				t.Fatalf("noncanonical nil-slot roundtrip: %v", err)
			}
		})
	}
}

func TestReceiptWALUnionCodecRejectsUnservableReplicatedPutSlots(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   *pb.MutationOp
	}{
		{"vertex nil", &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: &pb.ReplicatedPutVertices{Entries: []*pb.ReplicatedPutVertex{nil}}}}},
		{"vertex missing outcome", &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: &pb.ReplicatedPutVertices{Entries: []*pb.ReplicatedPutVertex{{}}}}}},
		{"edge nil", &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutEdges{ReplicatedPutEdges: &pb.ReplicatedPutEdges{Entries: []*pb.ReplicatedPutEdge{nil}}}}},
		{"edge missing outcome", &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutEdges{ReplicatedPutEdges: &pb.ReplicatedPutEdges{Entries: []*pb.ReplicatedPutEdge{{}}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutation := receiptWALUnionGraphFixture(tc.op)
			if _, err := encodeReceiptWALUnion(mutation); !errors.Is(err, walwire.ErrInvalidRecord) {
				t.Fatalf("unservable replicated Put encoded: %v", err)
			}
			protobuf, err := proto.Marshal(mutation)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeReceiptWALUnion(receiptWALUnionRawGraphProto(protobuf, 1)); !errors.Is(err, walwire.ErrInvalidRecord) {
				t.Fatalf("unservable replicated Put decoded: %v", err)
			}
			path := filepath.Join(t.TempDir(), "replicated-put.wal")
			wal, err := filewal.CreateFileWAL(path, encodeReceiptWALUnion)
			if err != nil {
				t.Fatal(err)
			}
			if err := wal.Write(mutationlog.Entry{Seq: 1, HLC: receiptWALUnionGraphHLC(mutation), Op: mutation}); !errors.Is(err, walwire.ErrInvalidRecord) {
				t.Fatalf("unservable replicated Put appended: %v", err)
			}
			if err := wal.Close(); err != nil {
				t.Fatal(err)
			}
			if err := filewal.ReplayFileWAL(path, decodeReceiptWALUnion, func(mutationlog.Entry) error {
				t.Fatal("replay visited an unservable replicated Put")
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestReceiptWALUnionCodecRejectsAliasedSyntheticAddIDs(t *testing.T) {
	edges := make([]*pb.Edge, maxSyntheticContribIndex+2)
	for i := range edges {
		edges[i] = &pb.Edge{Tail: "tail", Head: "head", Weight: 1}
	}
	for _, tc := range []struct {
		name  string
		seq   uint64
		count uint32
		op    *pb.MutationOp
	}{
		{"wire index", 7, uint32(len(edges)), &pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: &pb.AddEdgesRequest{Edges: edges}}}},
		{"origin sequence", maxSyntheticContribSequence + 1, 0, &pb.MutationOp{Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head"}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutation := receiptWALUnionGraphFixture(tc.op)
			mutation.Seq = tc.seq
			if _, err := encodeReceiptWALUnion(mutation); !errors.Is(err, walwire.ErrInvalidRecord) {
				t.Fatalf("aliased Add encoded: %v", err)
			}
			protobuf, err := proto.Marshal(mutation)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeReceiptWALUnion(receiptWALUnionRawGraphProto(protobuf, tc.count)); !errors.Is(err, walwire.ErrInvalidRecord) {
				t.Fatalf("aliased Add decoded: %v", err)
			}
		})
	}
}

func TestReceiptWALUnionCodecMixedFileWALRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mixed.wal")
	wal, err := filewal.CreateFileWAL(path, encodeReceiptWALUnion)
	if err != nil {
		t.Fatal(err)
	}
	graph := receiptWALUnionGraphFixture(&pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{nil, {Key: "v"}}}}})
	graphEntry := mutationlog.Entry{Seq: 1, HLC: receiptWALUnionGraphHLC(graph), Op: graph}
	if err := wal.Write(graphEntry); err != nil {
		t.Fatal(err)
	}
	_, envelope := receiptEdgeDeleteCodecFixture(t, nil)
	receiptEntry := mutationlog.Entry{Seq: 2, HLC: envelope.HLC, Op: envelope}
	if err := wal.Write(receiptEntry); err != nil {
		t.Fatal(err)
	}
	if err := wal.Close(); err != nil {
		t.Fatal(err)
	}
	visits := 0
	check := func(entry mutationlog.Entry) error {
		visits++
		if err := validateReceiptWALUnionEntry(entry); err != nil {
			return err
		}
		switch entry.Seq {
		case 1:
			got, ok := entry.Op.(*pb.Mutation)
			if !ok || got.GetOp().GetPutVertices().Vertices[0] != nil || !proto.Equal(got, graph) {
				return errors.New("graph mutation changed")
			}
		case 2:
			got, ok := entry.Op.(*edgeDeleteReceiptEnvelope)
			if !ok || !reflect.DeepEqual(got.Receipts, envelope.Receipts) || got.OriginSeq != envelope.OriginSeq {
				return errors.New("receipt envelope changed")
			}
		default:
			return errors.New("unexpected local sequence")
		}
		return nil
	}
	if err := filewal.ReplayFileWAL(path, decodeReceiptWALUnion, check); err != nil || visits != 2 {
		t.Fatalf("mixed FileWAL replay = %v, visits=%d", err, visits)
	}
	visits = 0
	resumed, err := filewal.ResumeFileWAL(path, encodeReceiptWALUnion, decodeReceiptWALUnion, check)
	if err != nil || visits != 2 {
		t.Fatalf("mixed FileWAL resume = %v, visits=%d", err, visits)
	}
	if err := resumed.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestReceiptWALUnionCodecDeleteDeadlineAndPhysicalDecisionFailClosed(t *testing.T) {
	graph := receiptWALUnionGraphFixture(&pb.MutationOp{Op: &pb.MutationOp_DeleteEdges{
		DeleteEdges: &pb.DeleteEdgesRequest{Edges: []*pb.EdgeKey{{Tail: "t", Head: "h"}}},
	}})
	envelope, err := newGraphDeleteEffectEnvelope(graph, []int{0})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := encodeReceiptWALUnion(envelope)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeReceiptWALUnion(raw)
	if err != nil || !proto.Equal(decoded.(*graphDeleteEffectEnvelope).Mutation.GetTombstoneExpiration(), graph.GetTombstoneExpiration()) {
		t.Fatalf("Delete deadline WAL round-trip = %v, %v", decoded, err)
	}
	envelope.Mutation.TombstoneExpiration = nil
	if _, err := encodeReceiptWALUnion(envelope); err != nil {
		t.Fatalf("exact graph-only Delete encoded: %v", err)
	}
	envelope.AcceptedIndexes = nil
	if _, err := encodeReceiptWALUnion(envelope); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("incomplete graph-only Delete decision encoded: %v", err)
	}
	envelope.AcceptedIndexes = []uint32{0}
	envelope.Mutation.TombstoneExpiration = &timestamppb.Timestamp{Seconds: 253402300800}
	if _, err := encodeReceiptWALUnion(envelope); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("invalid Delete deadline encoded: %v", err)
	}
}

func TestReceiptWALUnionCodecRejectsMalformedHeaderAndGraphBody(t *testing.T) {
	graph := receiptWALUnionGraphFixture(&pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{nil, {Key: "v"}, nil}}}})
	valid, err := encodeReceiptWALUnion(graph)
	if err != nil {
		t.Fatal(err)
	}
	const base = walwire.RecordHeaderSize
	for _, tc := range []struct {
		name string
		bad  func([]byte) []byte
	}{
		{"short header", func(b []byte) []byte { return b[:walwire.RecordHeaderSize-1] }},
		{"unknown version", func(b []byte) []byte { b[4]++; return b }},
		{"reserved", func(b []byte) []byte { b[9] = 1; return b }},
		{"unknown kind", func(b []byte) []byte { b[8] = 255; return b }},
		{"length drift", func(b []byte) []byte { b[15]++; return b }},
		{"trailing bytes", func(b []byte) []byte { return append(b, 0) }},
		{"short body", func(b []byte) []byte {
			b = b[:len(b)-1]
			binary.BigEndian.PutUint32(b[12:16], uint32(len(b)-base))
			return b
		}},
		{"proto length drift", func(b []byte) []byte { b[base+3]++; return b }},
		{"repeated count drift", func(b []byte) []byte { b[base+7]++; return b }},
		{"nil count drift", func(b []byte) []byte { b[base+11]++; return b }},
		{"unordered nil indexes", func(b []byte) []byte { binary.BigEndian.PutUint32(b[base+16:base+20], 0); return b }},
		{"out of range nil index", func(b []byte) []byte { binary.BigEndian.PutUint32(b[base+16:base+20], 3); return b }},
		{"nil index points at nonempty vertex", func(b []byte) []byte { binary.BigEndian.PutUint32(b[base+16:base+20], 1); return b }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := tc.bad(append([]byte(nil), valid...))
			if _, err := decodeReceiptWALUnion(bad); !errors.Is(err, walwire.ErrInvalidRecord) {
				t.Fatalf("decode malformed payload = %v", err)
			}
		})
	}
	// A receipt body cannot masquerade as a graph payload, or vice versa.
	_, envelope := receiptEdgeDeleteCodecFixture(t, nil)
	receiptRaw, err := encodeReceiptWALUnion(envelope)
	if err != nil {
		t.Fatal(err)
	}
	receiptRaw[8] = walwire.KindGraph
	if _, err := decodeReceiptWALUnion(receiptRaw); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("receipt body as graph = %v", err)
	}
	valid[8] = walwire.KindEdgeDelete
	if _, err := decodeReceiptWALUnion(valid); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("graph body as receipt = %v", err)
	}
}

func TestReceiptWALUnionCodecRejectsUnknownAndAcceptsAlternativeGraphWire(t *testing.T) {
	for _, op := range []mutationlog.MutationOp{nil, 42, (*pb.Mutation)(nil), (*edgeDeleteReceiptEnvelope)(nil)} {
		if _, err := encodeReceiptWALUnion(op); !errors.Is(err, walwire.ErrInvalidRecord) {
			t.Fatalf("unsupported operation %T encoded: %v", op, err)
		}
	}
	graph := receiptWALUnionGraphFixture(&pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "v"}}}}})
	graph.Op.GetPutVertices().Vertices[0].ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
	if _, err := encodeReceiptWALUnion(graph); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("nested unknown field encoded: %v", err)
	}
	graph.Op.GetPutVertices().Vertices[0].ProtoReflect().SetUnknown(nil)
	raw, err := encodeReceiptWALUnion(graph)
	if err != nil {
		t.Fatal(err)
	}
	// Append a valid unknown field to the protobuf, then adjust both lengths.
	withUnknown := append(append([]byte(nil), raw...), 0xa0, 0x06, 0x01)
	binary.BigEndian.PutUint32(withUnknown[12:16], uint32(len(withUnknown)-walwire.RecordHeaderSize))
	binary.BigEndian.PutUint32(withUnknown[walwire.RecordHeaderSize:walwire.RecordHeaderSize+4],
		binary.BigEndian.Uint32(raw[walwire.RecordHeaderSize:walwire.RecordHeaderSize+4])+3)
	if _, err := decodeReceiptWALUnion(withUnknown); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("unknown field decoded: %v", err)
	}
	// A duplicate scalar field is valid protobuf. Replay follows protobuf's
	// last-value-wins semantics rather than pinning one library's marshaling.
	duplicate := append(append([]byte(nil), raw...), 0x08, 0x08)
	binary.BigEndian.PutUint32(duplicate[12:16], uint32(len(duplicate)-walwire.RecordHeaderSize))
	binary.BigEndian.PutUint32(duplicate[walwire.RecordHeaderSize:walwire.RecordHeaderSize+4],
		binary.BigEndian.Uint32(raw[walwire.RecordHeaderSize:walwire.RecordHeaderSize+4])+2)
	decoded, err := decodeReceiptWALUnion(duplicate)
	if err != nil || decoded.(*pb.Mutation).GetSeq() != 8 {
		t.Fatalf("duplicate scalar replay = %v, %v", decoded, err)
	}
}

func TestReceiptWALUnionCodecRejectsHiddenReceiptArmAndDuplicateOneofs(t *testing.T) {
	receiptWire := receiptWALUnionGraphFixture(&pb.MutationOp{Op: &pb.MutationOp_ReplicatedReceiptEdgeDelete{
		ReplicatedReceiptEdgeDelete: &pb.ReplicatedReceiptEdgeDelete{},
	}})
	if _, err := encodeReceiptWALUnion(receiptWire); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("receipt wire arm encoded as graph-only kind: %v", err)
	}
	receiptProto, err := proto.Marshal(receiptWire)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeReceiptWALUnion(receiptWALUnionRawGraphProto(receiptProto, 0)); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("receipt wire arm decoded as graph-only kind: %v", err)
	}
	addEnvelope := committedReceiptEdgeAddEnvelope(t, 1)
	if _, err := encodeReceiptWALUnion(addEnvelope.GraphMutation()); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("receipt Add wire arm encoded as graph-only kind: %v", err)
	}
	addProto, err := proto.Marshal(addEnvelope.GraphMutation())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeReceiptWALUnion(
		receiptWALUnionRawGraphProto(addProto, 1),
	); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("receipt Add wire arm decoded as graph-only kind: %v", err)
	}
	addRaw, err := encodeReceiptWALUnion(addEnvelope)
	if err != nil {
		t.Fatal(err)
	}
	if addRaw[8] != walwire.KindGraphAddEffect {
		t.Fatalf("receipt Add envelope kind = %d", addRaw[8])
	}
	if decoded, err := decodeReceiptWALUnion(addRaw); err != nil {
		t.Fatal(err)
	} else if _, ok := decoded.(*graphAddEffectEnvelope); !ok {
		t.Fatalf("receipt Add envelope decoded as %T", decoded)
	}
	graph := receiptWALUnionGraphFixture(&pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "v"}}}})
	graphArm, err := proto.Marshal(graph.Op)
	if err != nil {
		t.Fatal(err)
	}
	withoutOp := proto.Clone(graph).(*pb.Mutation)
	withoutOp.Op = nil
	prefix, err := proto.Marshal(withoutOp)
	if err != nil {
		t.Fatal(err)
	}
	appendOuterOp := func(raw, inner []byte) []byte {
		raw = protowire.AppendTag(raw, 4, protowire.BytesType)
		return protowire.AppendBytes(raw, inner)
	}
	receiptArm := protowire.AppendBytes(protowire.AppendTag(nil, 15, protowire.BytesType), nil)
	// When the receipt arm comes first, protobuf Unmarshal would keep the
	// later graph arm and discard receipt metadata. Raw WAL admission must
	// reject this regardless of the decoded last-wins value.
	inner := append(append([]byte(nil), receiptArm...), graphArm...)
	unsafe := receiptWALUnionRawGraphProto(appendOuterOp(append([]byte(nil), prefix...), inner), 0)
	if _, err := decodeReceiptWALUnion(unsafe); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("receipt-then-graph oneof downgrade = %v", err)
	}
	// The guard also rejects two otherwise supported graph arms.
	otherGraphArm := protowire.AppendBytes(protowire.AppendTag(nil, 13, protowire.BytesType), nil)
	inner = append(append([]byte(nil), otherGraphArm...), graphArm...)
	if _, err := decodeReceiptWALUnion(receiptWALUnionRawGraphProto(appendOuterOp(append([]byte(nil), prefix...), inner), 0)); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("two graph oneof arms = %v", err)
	}
	// Two outer Mutation.op fields can similarly hide an earlier arm.
	duplicateOuter := appendOuterOp(appendOuterOp(append([]byte(nil), prefix...), graphArm), graphArm)
	if _, err := decodeReceiptWALUnion(receiptWALUnionRawGraphProto(duplicateOuter, 0)); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("duplicate outer Mutation.op = %v", err)
	}
	// Field order is not a security boundary. The decoder accepts an
	// alternate valid protobuf ordering with identical graph semantics.
	hlcWire, err := proto.Marshal(graph.Hlc)
	if err != nil {
		t.Fatal(err)
	}
	reordered := appendOuterOp(nil, graphArm)
	reordered = protowire.AppendBytes(protowire.AppendTag(reordered, 3, protowire.BytesType), graph.Origin)
	reordered = protowire.AppendBytes(protowire.AppendTag(reordered, 2, protowire.BytesType), hlcWire)
	reordered = protowire.AppendVarint(protowire.AppendTag(reordered, 1, protowire.VarintType), graph.Seq)
	decoded, err := decodeReceiptWALUnion(receiptWALUnionRawGraphProto(reordered, 0))
	if err != nil || !proto.Equal(decoded.(*pb.Mutation), graph) {
		t.Fatalf("reordered protobuf fields = %v, %v", decoded, err)
	}
}

func TestReceiptWALUnionCodecRejectsNestedTypedNilOneofPayloads(t *testing.T) {
	// These oneof wrappers survive protobuf serialization but their nil
	// message payloads become non-nil empty messages on decode. The difference
	// is observable to replicated Put replay and typed Vertex values.
	for _, tc := range []struct {
		name string
		op   *pb.MutationOp
	}{
		{"vertex timestamp", &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "v", Value: &pb.Vertex_Timestamp{Timestamp: nil}}}}}},
		{"vertex duration in batch", &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "v", Value: &pb.Vertex_Duration{Duration: nil}}}}}}},
		{"replicated vertex live", &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: &pb.ReplicatedPutVertices{Entries: []*pb.ReplicatedPutVertex{{Outcome: &pb.ReplicatedPutVertex_Live{Live: nil}}}}}}},
		{"replicated vertex barrier", &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: &pb.ReplicatedPutVertices{Entries: []*pb.ReplicatedPutVertex{{Outcome: &pb.ReplicatedPutVertex_CausalBarrier{CausalBarrier: nil}}}}}}},
		{"replicated live vertex value", &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutVertices{
			ReplicatedPutVertices: &pb.ReplicatedPutVertices{Entries: []*pb.ReplicatedPutVertex{
				{Outcome: &pb.ReplicatedPutVertex_Live{Live: &pb.Vertex{Key: "v", Value: &pb.Vertex_Timestamp{Timestamp: nil}}}},
			}},
		}}},
		{"replicated edge live", &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutEdges{ReplicatedPutEdges: &pb.ReplicatedPutEdges{Entries: []*pb.ReplicatedPutEdge{{Outcome: &pb.ReplicatedPutEdge_Live{Live: nil}}}}}}},
		{"replicated edge barrier", &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutEdges{ReplicatedPutEdges: &pb.ReplicatedPutEdges{Entries: []*pb.ReplicatedPutEdge{{Outcome: &pb.ReplicatedPutEdge_CausalBarrier{CausalBarrier: nil}}}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := encodeReceiptWALUnion(receiptWALUnionGraphFixture(tc.op)); !errors.Is(err, walwire.ErrInvalidRecord) {
				t.Fatalf("typed-nil oneof payload encoded: %v", err)
			}
		})
	}
	// A real, present empty Timestamp is a valid epoch value and remains
	// distinct from a nil oneof payload.
	valid := receiptWALUnionGraphFixture(&pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
		Vertex: &pb.Vertex{Key: "v", Value: &pb.Vertex_Timestamp{Timestamp: &timestamppb.Timestamp{}}},
	}}})
	raw, err := encodeReceiptWALUnion(valid)
	if err != nil {
		t.Fatalf("present empty Timestamp rejected: %v", err)
	}
	decoded, err := decodeReceiptWALUnion(raw)
	if err != nil || decoded.(*pb.Mutation).GetOp().GetPutVertex().GetVertex().GetTimestamp() == nil {
		t.Fatalf("present empty Timestamp roundtrip = %v, %v", decoded, err)
	}
}

func TestReceiptWALUnionCodecFrameHLCMismatch(t *testing.T) {
	graph := receiptWALUnionGraphFixture(&pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "k"}}}})
	graphEntry := mutationlog.Entry{Seq: 1, HLC: receiptWALUnionGraphHLC(graph), Op: graph}
	if err := validateReceiptWALUnionEntry(graphEntry); err != nil {
		t.Fatal(err)
	}
	graphEntry.HLC.Logical++
	if err := validateReceiptWALUnionEntry(graphEntry); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("graph frame HLC mismatch = %v", err)
	}
	_, envelope := receiptEdgeDeleteCodecFixture(t, nil)
	receiptEntry := mutationlog.Entry{Seq: 2, HLC: envelope.HLC, Op: envelope}
	if err := validateReceiptWALUnionEntry(receiptEntry); err != nil {
		t.Fatal(err)
	}
	receiptEntry.HLC.Logical++
	if err := validateReceiptWALUnionEntry(receiptEntry); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("receipt frame HLC mismatch = %v", err)
	}
	// FileWAL itself accepts the frame bytes; the replay visitor must fail
	// closed before restoring graph, receipt or origin state.
	path := filepath.Join(t.TempDir(), "bad-hlc.wal")
	wal, err := filewal.CreateFileWAL(path, encodeReceiptWALUnion)
	if err != nil {
		t.Fatal(err)
	}
	if err := wal.Write(graphEntry); err != nil {
		t.Fatal(err)
	}
	if err := wal.Close(); err != nil {
		t.Fatal(err)
	}
	visits := 0
	err = filewal.ReplayFileWAL(path, decodeReceiptWALUnion, func(entry mutationlog.Entry) error {
		visits++
		return validateReceiptWALUnionEntry(entry)
	})
	if !errors.Is(err, walwire.ErrInvalidRecord) || visits != 1 {
		t.Fatalf("mismatched frame replay = %v, visits=%d", err, visits)
	}
}

func TestReceiptWALUnionRejectsObsoleteVersion(t *testing.T) {
	m := receiptWALUnionGraphFixture(&pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "legacy"}}}})
	raw, err := encodeReceiptWALUnion(m)
	if err != nil {
		t.Fatal(err)
	}
	raw[4] = 9
	if _, err := decodeReceiptWALUnion(raw); !errors.Is(err, walwire.ErrInvalidRecord) {
		t.Fatalf("obsolete relay version: %v", err)
	}
}
