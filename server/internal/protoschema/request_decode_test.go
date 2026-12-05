package protoschema

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
	"unsafe"

	_ "connectrpc.com/grpchealth"
	_ "connectrpc.com/grpcreflect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestCheckedBinaryWireDecodeCharge(t *testing.T) {
	message := &pb.SubscribeWithResumeResponse{Mutation: &pb.Mutation{Seq: 2, Origin: []byte{3}}}
	raw, err := proto.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	// The response, its Mutation field, the nested message and its two
	// populated fields each consume one structural credit.
	want, certified := CheckedBinaryDecodeCharge(message, uint64(len(raw)), 5)
	got, err := CheckedBinaryWireDecodeCharge(raw, &pb.SubscribeWithResumeResponse{})
	if !certified || err != nil || got != want {
		t.Fatalf("wire shape charge = %d/%v, expected %d", got, err, want)
	}
	if _, err := CheckedBinaryWireDecodeCharge(raw, &pb.SubscribeResponse{}); err != ErrUncertifiedRequestSchema {
		t.Fatalf("identity map schema was certified for mutation decode: %v", err)
	}
}

func TestRetainedMessageStructureBytes(t *testing.T) {
	message := &pb.PutVerticesRequest{Vertices: []*pb.Vertex{nil, {
		Key: "key", Value: &pb.Vertex_Timestamp{Timestamp: &timestamppb.Timestamp{Seconds: 1}},
	}}}
	// Account for the request, two slots, two Vertex messages,
	// key field, timestamp field, timestamp message and its seconds field.
	const wish = 9 * decodeNodeBytes
	if charge, err := RetainedMessageStructureBytes(message, wish); charge != wish || err != nil {
		t.Fatalf("retained structure = %d/%v, want %d", charge, err, wish)
	}
	if charge, err := RetainedMessageStructureBytes(message, wish-1); charge != 0 || err != ErrRequestStructureLimit {
		t.Fatalf("insufficient structural allowance = %d/%v", charge, err)
	}
	if charge, err := RetainedMessageStructureBytes(message, int64(proto.Size(message)+1)*decodeNodeBytes); charge != wish || err != nil {
		t.Fatalf("wire bound did not admit the same retained structure: %d/%v", charge, err)
	}
	if _, err := RetainedMessageStructureBytes(&pb.SubscribeResponse{}, wish); err != ErrUncertifiedRequestSchema {
		t.Fatalf("identity map schema was certified for retention: %v", err)
	}
}

func TestRequestDecodeAllPublicSchemasCertified(t *testing.T) {
	methods := 0
	for _, path := range []string{"graph/v1/graph.proto", "graph/v1/security.proto", "graph/v1/native_auth.proto", "graph/v1/changes.proto", "connectext/grpc/health/v1/health.proto", "connectext/grpc/reflection/v1/reflection.proto"} {
		file, err := protoregistry.GlobalFiles.FindFileByPath(path)
		if err != nil {
			t.Fatal(err)
		}
		services := file.Services()
		for i := 0; i < services.Len(); i++ {
			ms := services.Get(i).Methods()
			for j := 0; j < ms.Len(); j++ {
				method := ms.Get(j)
				methods++
				typ := decodeSchemas()[method.Input()]
				if typ == nil || typ.Elem().Size() > decodeMaxStruct {
					t.Fatalf("uncertified public input %s", method.FullName())
				}
			}
		}
	}
	if methods < 50 {
		t.Fatal("public method inventory incomplete", methods)
	}
	t.Logf("certified %d public method input schemas, including health/reflection", methods)
}

func TestRequestDecodeCompactAllocationRegression(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
		count int
		raw   []byte
	}{
		{"review-empty-vertices", 128 << 10, 65536, bytes.Repeat([]byte{0x0a, 0}, 65536)},
		{"review-keyed-vertices", 1 << 20, 200000, bytes.Repeat([]byte{0x0a, 3, 0x0a, 1, 'a'}, 200000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "unchanged"}}}
			message := proto.Clone(original).(*pb.PutVerticesRequest)
			err := DecodeRequest(tc.raw, message, true, tc.limit, nil)
			if err != ErrRequestStructureLimit || !proto.Equal(message, original) {
				t.Fatal("must refuse before destination allocation/reset", err)
			}
			allocations := testing.AllocsPerRun(20, func() { _ = DecodeRequest(tc.raw, message, true, tc.limit, nil) })
			if allocations > 8 {
				t.Fatal("refusal allocates proportional request structures", allocations)
			}
			reservation := uint64(4*tc.limit+10*tc.limit+1<<20) + RequestDecodeCharge(tc.limit)
			minimumOld := uint64(tc.count) * uint64(unsafe.Sizeof(pb.Vertex{})+unsafe.Sizeof((*pb.Vertex)(nil)))
			t.Logf("raw=%d, old_struct_minimum=%d, new_credit=%d, nodes=%d, refused_before_decode=true, allocations=%.0f", len(tc.raw), minimumOld, reservation, decodeNodes(tc.limit), allocations)
		})
	}
}

func TestRequestDecodeStructuralBoundaries(t *testing.T) {
	const read = 128 << 10
	nodes := decodeNodes(read)
	for _, name := range []string{"proto", "json", "json; charset=utf-8"} {
		for _, delta := range []int{-1, 0, 1} {
			t.Run(name+"/"+map[int]string{-1: "below", 0: "at", 1: "above"}[delta], func(t *testing.T) {
				n := nodes - 1 + delta
				raw := bytes.Repeat([]byte{0x0a, 0}, n) // root + each repeated scalar
				if name != "proto" {
					n = nodes - 4 + delta // root + object + field name + array + values
					raw = []byte(`{"keys":[` + strings.TrimSuffix(strings.Repeat(`"",`, n), ",") + `]}`)
				}
				message := &pb.GetVerticesRequest{Keys: []string{"unchanged"}}
				err := DecodeRequest(raw, message, name == "proto", read, nil)
				if delta > 0 {
					if err != ErrRequestStructureLimit || !reflect.DeepEqual(message.Keys, []string{"unchanged"}) {
						t.Fatal("above bound changed destination", err)
					}
				} else if err != nil || len(message.Keys) != n {
					t.Fatal("legal boundary refused", len(message.Keys), n, err)
				}
			})
		}
	}
	// Packed scalars need an element count, not just the containing bytes field.
	for _, kind := range []string{"varint", "fixed32"} {
		for _, delta := range []int{0, 1} {
			n := nodes - 2 + delta
			payload := make([]byte, n)
			var message proto.Message = &pb.DeleteVerticesResponse{}
			if kind == "fixed32" {
				payload = make([]byte, 4*n)
				message = &pb.AddEdgesResponse{}
			}
			raw := protowire.AppendBytes([]byte{0x12}, payload)
			err := DecodeRequest(raw, message, true, read, nil)
			if (err != nil) != (delta > 0) {
				t.Fatal("packed boundary", kind, delta, err)
			}
		}
	}
}

func TestRequestDecodeNestedUnknownAndUnsupported(t *testing.T) {
	const read = 128 << 10
	// A normal nested/oneof request remains supported in both encodings.
	request := &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Name: "ordinary"}}}}}}
	for _, name := range []string{"proto", "json"} {
		raw, err := marshalRequestTest(request, name == "proto")
		if err != nil {
			t.Fatal(err)
		}
		var decoded pb.PrepareSecurityChangesRequest
		if err = DecodeRequest(raw, &decoded, name == "proto", read, nil); err != nil || !proto.Equal(request, &decoded) {
			t.Fatal("nested request", name, err)
		}
	}
	// Opaque unknown bytes do not masquerade as nested messages and remain
	// forward compatible. Their retained/growing storage uses the byte credit.
	raw := protowire.AppendBytes(protowire.AppendTag(nil, 1000, protowire.BytesType), bytes.Repeat([]byte{0xff}, 4096))
	var unknown pb.GetVerticesRequest
	if err := DecodeRequest(raw, &unknown, true, read, nil); err != nil || !bytes.Equal(raw, unknown.ProtoReflect().GetUnknown()) {
		t.Fatal("unknown bytes", err)
	}
	// All unknown tags are still charged, including zero-payload fields.
	var dense []byte
	// Complete each tag with its scalar; do not merely test malformed framing.
	for range decodeNodes(read) {
		dense = protowire.AppendVarint(protowire.AppendTag(dense, 1000, protowire.VarintType), 0)
	}
	if err := DecodeRequest(dense, &unknown, true, read, nil); err != ErrRequestStructureLimit || !bytes.Equal(raw, unknown.ProtoReflect().GetUnknown()) {
		t.Fatal("unknown field budget/reset", err)
	}
	// Public schemas have no maps. Private peer maps and dynamic/custom WKT
	// implementations require a separate allocation proof and must not fall
	// through to the public decoder, even for a tiny wire representation.
	for _, m := range []proto.Message{&pb.SubscribeRequest{FromSeqPerOrigin: map[string]uint64{"unchanged": 1}}, dynamicpb.NewMessage(request.ProtoReflect().Descriptor()), &anypb.Any{TypeUrl: "unchanged"}} {
		before := proto.Clone(m)
		for _, name := range []string{"proto", "json"} {
			input := []byte{}
			if name == "json" {
				input = []byte(`{"fromSeqPerOrigin":{"a":"1"}}`)
			}
			if err := DecodeRequest(input, m, name == "proto", read, nil); err == nil || !proto.Equal(m, before) {
				t.Fatal("uncertified schema allocated/reset", name, err)
			}
		}
	}
	// Existing JSON unknown-field semantics remain rejecting.
	if err := DecodeRequest([]byte(`{"unknown":[{},{},{}]}`), &pb.GetVerticesRequest{}, false, 4096, nil); err == nil {
		t.Fatal("discarded unknown JSON")
	}
	for _, levels := range []int{98, 99, 100} {
		raw = nil
		for range levels {
			raw = protowire.AppendTag(raw, 1000, protowire.StartGroupType)
		}
		for range levels {
			raw = protowire.AppendTag(raw, 1000, protowire.EndGroupType)
		}
		err := DecodeRequest(raw, &pb.GetVerticesRequest{}, true, read, nil)
		if (err != nil) != (levels == 100) {
			t.Fatal("unknown group depth", levels, err)
		}
	}
	for _, levels := range []int{99, 100, 101} {
		b := decodeBudget{remaining: 1000}
		err := b.json([]byte(strings.Repeat("[", levels) + strings.Repeat("]", levels)))
		if (err != nil) != (levels == 101) {
			t.Fatal("JSON container depth", levels, err)
		}
	}
}

func TestRequestDecodeByteBoundaryAndLargePayload(t *testing.T) {
	// Escapes/base64 or long byte payloads do not consume one structural unit
	// per payload byte, and still use the original pre-compression byte bound.
	message := &pb.Vertex{Key: "orders:one", Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{0xff}, 4096)}}
	for _, name := range []string{"proto", "json", "json; charset=utf-8"} {
		raw, err := marshalRequestTest(message, name == "proto")
		if err != nil {
			t.Fatal(err)
		}
		for _, delta := range []int{-1, 0, 1} {
			target := &pb.Vertex{Key: "unchanged"}
			err = DecodeRequest(raw, target, name == "proto", len(raw)+delta, nil)
			if delta < 0 {
				if err == nil || target.Key != "unchanged" {
					t.Fatal("byte overflow changed target", err)
				}
			} else if err != nil || !proto.Equal(message, target) {
				t.Fatal("payload boundary", name, delta, err)
			}
		}
	}
}

func marshalRequestTest(message proto.Message, binary bool) ([]byte, error) {
	if binary {
		return proto.Marshal(message)
	}
	return protojson.Marshal(message)
}
