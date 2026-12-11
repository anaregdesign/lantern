package walwire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestReceiptWALUnionGraphSchemaPinRejectsFutureField(t *testing.T) {
	current := (&pb.Mutation{}).ProtoReflect().Descriptor()
	if got := protoschema.Fingerprint(current); got != graphSchemaFingerprint {
		t.Fatalf("WAL union v10 graph schema changed to %s; review replay and migration", got)
	}
	for _, tc := range []struct {
		name  string
		field *descriptorpb.FieldDescriptorProto
	}{
		{"scalar", &descriptorpb.FieldDescriptorProto{
			Name: proto.String("future_field"), Number: proto.Int32(99),
			Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
			Type:  descriptorpb.FieldDescriptorProto_TYPE_UINT64.Enum(),
		}},
		{"recursive", &descriptorpb.FieldDescriptorProto{
			Name: proto.String("future_cycle"), Number: proto.Int32(99),
			Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
			Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
			TypeName: proto.String(".graph.v1.MutationOp"),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := protodesc.ToFileDescriptorProto(current.ParentFile())
			for _, message := range file.MessageType {
				if message.GetName() == "MutationOp" {
					message.Field = append(message.Field, tc.field)
					break
				}
			}
			changed, err := protodesc.NewFile(file, protoregistry.GlobalFiles)
			if err != nil {
				t.Fatal(err)
			}
			if got := protoschema.Fingerprint(changed.Messages().ByName("Mutation")); got == graphSchemaFingerprint {
				t.Fatal("new graph mutation field did not invalidate WAL union v10 schema")
			}
		})
	}
}

func TestGraphDecodePreflightCountsExactWireOccurrences(t *testing.T) {
	origin := hlc.NodeID{1}
	mutation := &pb.Mutation{Seq: 7, Origin: origin[:], Hlc: &pb.HLCTimestamp{WallNs: 1, NodeId: origin[:]},
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
			nil, {Key: "値", Value: &pb.Vertex_Bytes{Bytes: []byte{0, 0x80, 0xff}}, Expiration: &timestamppb.Timestamp{Seconds: 1}},
		}}}},
	}
	body, err := EncodeGraph(mutation, ValidateGraphShape)
	if err != nil {
		t.Fatal(err)
	}
	// The WAL permits last-value-wins scalar fields. The preflight counts
	// both occurrences while keeping the original decoder's semantics.
	body = protowire.AppendVarint(protowire.AppendTag(body, 1, protowire.VarintType), 19)
	binary.BigEndian.PutUint32(body[:4], uint32(len(body)-GraphHeaderSize-4))
	want := GraphDecodeShape{
		BodyBytes: uint64(len(body)), ProtobufBytes: uint64(len(body) - GraphHeaderSize - 4), DeclaredSlots: 2, NilIndexes: 1,
		Messages: 7, Fields: 14, OneofFields: 2, RepeatedElements: 2, StringFields: 1, StringBytes: 3, ByteFields: 3, ByteFieldBytes: 35,
	}
	refused := errors.New("relay allocation temporarily unavailable")
	decoded, err := DecodeGraphWithPreflight(body, false, func(shape GraphDecodeShape) error {
		if shape != want {
			t.Fatalf("shape = %+v, want %+v", shape, want)
		}
		return refused
	}, func(*pb.Mutation) error {
		t.Fatal("a reservation refusal reached decoded validation")
		return nil
	})
	if err != refused || decoded != nil {
		t.Fatalf("admission refusal did not preserve ownership: %v / %v", decoded, err)
	}
	decoded, err = DecodeGraphWithPreflight(body, false, func(shape GraphDecodeShape) error {
		if shape != want {
			t.Fatalf("accepted shape = %+v, want %+v", shape, want)
		}
		return nil
	}, ValidateGraphShape)
	if err != nil || decoded.GetSeq() != 19 || decoded.GetOp().GetPutVertices().GetVertices()[0] != nil {
		t.Fatalf("new shape scan changed valid Graph decoding: %v / %v", decoded, err)
	}
}

func TestGraphDecodePreflightDoesNotSetANewShapeLimit(t *testing.T) {
	const slots = 128<<10 + 1
	origin := hlc.NodeID{1}
	mutation := &pb.Mutation{Seq: 1, Origin: origin[:], Hlc: &pb.HLCTimestamp{WallNs: 1, NodeId: origin[:]},
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: make([]*pb.Vertex, slots)}}},
	}
	body, err := EncodeGraph(mutation, ValidateGraphShape)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeGraphWithPreflight(body, false, func(shape GraphDecodeShape) error {
		if shape.DeclaredSlots != slots || shape.NilIndexes != slots || shape.RepeatedElements != slots || shape.Messages != slots+4 {
			t.Fatalf("dense Graph shape was not counted exactly: %+v", shape)
		}
		return nil
	}, ValidateGraphShape)
	if err != nil || len(decoded.GetOp().GetPutVertices().GetVertices()) != slots || decoded.GetOp().GetPutVertices().GetVertices()[slots-1] != nil {
		t.Fatalf("dense valid body changed at decode: %v", err)
	}
}

func TestGraphDecodePreflightAcceptsTheMaximumRecordSize(t *testing.T) {
	origin := hlc.NodeID{1}
	value := &pb.Vertex_Bytes{Bytes: make([]byte, MaxRecordBytes-256, MaxRecordBytes)}
	mutation := &pb.Mutation{Seq: 1, Origin: origin[:], Hlc: &pb.HLCTimestamp{WallNs: 1, NodeId: origin[:]},
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "data:large", Value: value}}}},
	}
	initial, err := GraphEncodedSize(mutation, ValidateGraphShape)
	if err != nil {
		t.Fatal(err)
	}
	value.Bytes = value.Bytes[:len(value.Bytes)+MaxRecordBytes-RecordHeaderSize-initial]
	body, err := EncodeGraph(mutation, ValidateGraphShape)
	if err != nil || len(body) != MaxRecordBytes-RecordHeaderSize {
		t.Fatalf("maximum WAL body = %d, %v", len(body), err)
	}
	record, err := EncodeRecord(KindGraph, body, 0)
	if err != nil || len(record) != MaxRecordBytes {
		t.Fatalf("maximum WAL record = %d, %v", len(record), err)
	}
	kind, borrowed, err := DecodeRecord(record)
	if err != nil || kind != KindGraph {
		t.Fatalf("maximum WAL framing = %d, %v", kind, err)
	}
	stop := errors.New("preflight accepted record")
	_, err = DecodeGraphWithPreflight(borrowed, false, func(shape GraphDecodeShape) error {
		if shape.BodyBytes != MaxRecordBytes-RecordHeaderSize || shape.ByteFieldBytes != uint64(len(value.Bytes)+2*len(origin)) {
			t.Fatalf("maximum Graph body shape: %+v", shape)
		}
		return stop
	}, ValidateGraphShape)
	if err != stop {
		t.Fatalf("the maximum valid WAL record never reached preflight: %v", err)
	}
}

func TestGraphDecodePreflightRejectsMalformedFramingBeforeReservation(t *testing.T) {
	origin := hlc.NodeID{1}
	mutation := &pb.Mutation{Seq: 7, Origin: origin[:], Hlc: &pb.HLCTimestamp{WallNs: 1, NodeId: origin[:]},
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{nil, nil}}}},
	}
	body, err := EncodeGraph(mutation, ValidateGraphShape)
	if err != nil {
		t.Fatal(err)
	}
	badIndex := bytes.Clone(body)
	binary.BigEndian.PutUint32(badIndex[GraphHeaderSize+4:], 0)
	badSlots := bytes.Clone(body)
	binary.BigEndian.PutUint32(badSlots[4:8], 3)
	badWireType := protowire.AppendBytes(protowire.AppendTag(bytes.Clone(body), 1, protowire.BytesType), []byte{1})
	binary.BigEndian.PutUint32(badWireType[:4], uint32(len(badWireType)-GraphHeaderSize-8))
	badUTF8 := protowire.AppendBytes(protowire.AppendTag(bytes.Clone(body), 6, protowire.BytesType), []byte{0xff})
	binary.BigEndian.PutUint32(badUTF8[:4], uint32(len(badUTF8)-GraphHeaderSize-8))
	for _, raw := range [][]byte{badIndex, badSlots, badWireType, badUTF8, body[:len(body)-1]} {
		decoded, err := DecodeGraphWithPreflight(raw, false, func(GraphDecodeShape) error {
			t.Fatal("malformed Graph bytes reached the reservation hook")
			return nil
		}, ValidateGraphShape)
		if !errors.Is(err, ErrInvalidRecord) || decoded != nil {
			t.Fatalf("malformed Graph result = %v / %v", decoded, err)
		}
	}
}

func TestGraphBodyPreservesNilSlots(t *testing.T) {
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
			origin := hlc.NodeID{1}
			want := &pb.Mutation{Seq: 7, Origin: origin[:], Op: arm.op,
				Hlc: &pb.HLCTimestamp{WallNs: 1, NodeId: origin[:]},
			}
			raw, err := EncodeGraph(want, ValidateGraphShape)
			if err != nil {
				t.Fatal(err)
			}
			size, err := GraphEncodedSize(want, ValidateGraphShape)
			if err != nil || size != len(raw) {
				t.Fatalf("planned nil-slot body size = %d/%v, encoded %d", size, err, len(raw))
			}
			canonical, err := (proto.MarshalOptions{Deterministic: true}).Marshal(want)
			if err != nil || !bytes.Equal(raw[GraphHeaderSize+2*4:], canonical) {
				t.Fatalf("nil-slot body differs from deterministic protobuf: %v", err)
			}
			got, err := DecodeGraph(raw, false, ValidateGraphShape)
			if err != nil {
				t.Fatal(err)
			}
			gotArm, err := graphArm(got)
			if err != nil {
				t.Fatal(err)
			}
			if gotArm.count != 4 || !nilProtoMessage(gotArm.at(0)) || nilProtoMessage(gotArm.at(1)) ||
				proto.Size(gotArm.at(1)) != 0 || nilProtoMessage(gotArm.at(2)) || !nilProtoMessage(gotArm.at(3)) {
				t.Fatalf("nil slots were lost: %+v", got.Op)
			}
		})
	}
}

func TestGraphEncodedSizeMatchesMarshalUTF8(t *testing.T) {
	invalid := string([]byte{0xff})
	for _, tc := range []struct {
		name      string
		op        *pb.MutationOp
		wantValid bool
	}{
		{name: "string oneof", op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{
			PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "value", Value: &pb.Vertex_String_{String_: invalid}}},
		}}},
		{name: "repeated strings", op: &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{
			DeleteVertices: &pb.DeleteVerticesRequest{Keys: []string{"valid", invalid}},
		}}},
		{name: "nested repeated messages", op: &pb.MutationOp{Op: &pb.MutationOp_AddEdges{
			AddEdges: &pb.AddEdgesRequest{Edges: []*pb.Edge{nil, {Tail: "valid", Head: invalid}}},
		}}},
		{name: "arbitrary bytes", wantValid: true, op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{
			PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "値", Value: &pb.Vertex_Bytes{Bytes: []byte(invalid)}}},
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := hlc.NodeID{1}
			m := &pb.Mutation{Seq: 7, Origin: origin[:], Op: tc.op,
				Hlc: &pb.HLCTimestamp{WallNs: 1, NodeId: origin[:]},
			}
			_, marshalErr := (proto.MarshalOptions{Deterministic: true}).Marshal(m)
			size, sizeErr := GraphEncodedSize(m, ValidateGraphShape)
			raw, encodeErr := EncodeGraph(m, ValidateGraphShape)
			if tc.wantValid {
				if marshalErr != nil || sizeErr != nil || encodeErr != nil || len(raw) != size {
					t.Fatalf("valid field marshal/size/encode = %v/%v/%v, size %d/%d", marshalErr, sizeErr, encodeErr, size, len(raw))
				}
				return
			}
			if marshalErr == nil || !errors.Is(sizeErr, ErrInvalidRecord) || !errors.Is(encodeErr, ErrInvalidRecord) || size != 0 || raw != nil {
				t.Fatalf("invalid field marshal/size/encode = %v/%v/%v, size %d/%d", marshalErr, sizeErr, encodeErr, size, len(raw))
			}
		})
	}
}

func TestGraphOriginalProofWireChecksWidthAndOccurrence(t *testing.T) {
	origin := hlc.NodeID{1}
	proof := bytes.Repeat([]byte{1}, historycoverage.OriginalProofBytes)
	m := &pb.Mutation{Seq: 1, Origin: origin[:], Hlc: &pb.HLCTimestamp{WallNs: 1, NodeId: origin[:]},
		Op:              &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "data:v"}}}},
		D4OriginalProof: proof}
	body, err := EncodeGraph(m, ValidateGraphShape)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeGraph(body, false, ValidateGraphShape)
	if err != nil || !bytes.Equal(decoded.GetD4OriginalProof(), proof) {
		t.Fatalf("proof did not round-trip: %v", err)
	}
	duplicate := protowire.AppendBytes(protowire.AppendTag(body, 7, protowire.BytesType), proof)
	binary.BigEndian.PutUint32(duplicate[:4], uint32(len(duplicate)-GraphHeaderSize))
	if decoded, err := DecodeGraph(duplicate, false, ValidateGraphShape); err == nil || decoded != nil {
		t.Fatalf("duplicate proof was accepted: %v, %v", decoded, err)
	}
	m.D4OriginalProof = proof[1:]
	if _, err := EncodeGraph(m, ValidateGraphShape); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("invalid proof width was accepted: %v", err)
	}
}
