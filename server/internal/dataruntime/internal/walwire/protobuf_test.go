package walwire

import (
	"errors"
	"testing"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestGraphWireRejectsDuplicateNestedOneofs(t *testing.T) {
	for _, tc := range []struct {
		name       string
		descriptor protoreflect.MessageDescriptor
		raw        []byte
	}{
		{"vertex value", (&pb.Vertex{}).ProtoReflect().Descriptor(), protowire.AppendBytes(protowire.AppendTag(
			protowire.AppendBytes(protowire.AppendTag(nil, 19, protowire.BytesType), nil), 20, protowire.BytesType), nil)},
		{"replicated outcome", (&pb.ReplicatedPutVertex{}).ProtoReflect().Descriptor(), protowire.AppendBytes(protowire.AppendTag(
			protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), nil), 2, protowire.BytesType), nil)},
		{"replicated outcome reverse", (&pb.ReplicatedPutVertex{}).ProtoReflect().Descriptor(), protowire.AppendBytes(protowire.AppendTag(
			protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), nil), 1, protowire.BytesType), nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := scanGraphWire(tc.raw, tc.descriptor, 0, false, new(GraphDecodeShape))
			if !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("duplicate nested oneof = %v", err)
			}
		})
	}
}

func TestGraphWireCountsPackedAndUnpackedElements(t *testing.T) {
	const fieldNumber = 2 // AddEdgesResponse.effective_weights
	raw := protowire.AppendFixed32(protowire.AppendTag(nil, fieldNumber, protowire.Fixed32Type), 0)
	packed := protowire.AppendFixed32(protowire.AppendFixed32(nil, 1), 2)
	raw = protowire.AppendBytes(protowire.AppendTag(raw, fieldNumber, protowire.BytesType), packed)
	var shape GraphDecodeShape
	descriptor := (&pb.AddEdgesResponse{}).ProtoReflect().Descriptor()
	if err := scanGraphWire(raw, descriptor, 0, false, &shape); err != nil {
		t.Fatal(err)
	}
	if shape.Messages != 1 || shape.Fields != 2 || shape.RepeatedElements != 3 {
		t.Fatalf("mixed packed/unpacked shape: %+v", shape)
	}
}
