package walwire

import (
	"testing"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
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
