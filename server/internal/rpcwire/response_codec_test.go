package rpcwire

import (
	"bytes"
	"errors"
	"math"
	"strings"
	"testing"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestCurrentRequestValidationPreservesBoundsAndDecoder(t *testing.T) {
	calls := 0
	rejected := errors.New("service validation rejection")
	codec := boundedMessageCodec{name: "proto", read: 1024, send: 1024, validate: func(_ []byte, message proto.Message, binary bool) error {
		calls++
		if !binary || message.(*pb.BeginNativeLoginRequest).Issuer != "" {
			t.Fatal("service validation ran after allocation/decoding")
		}
		return rejected
	}}
	for _, rejection := range []struct {
		input []byte
		code  connect.Code
	}{
		{bytes.Repeat([]byte{1}, 1025), connect.CodeResourceExhausted},
		{bytes.Repeat([]byte{0x0a, 0}, 300), connect.CodeResourceExhausted},
		{[]byte{0xff}, connect.CodeInvalidArgument},
	} {
		var message pb.BeginNativeLoginRequest
		if err := codec.Unmarshal(rejection.input, &message); connect.CodeOf(err) != rejection.code || calls != 0 {
			t.Fatalf("service validator bypassed preflight or changed its rejection: %v", err)
		}
	}
	raw, _ := proto.Marshal(&pb.BeginNativeLoginRequest{Issuer: "provider"})
	var message pb.BeginNativeLoginRequest
	if !errors.Is(codec.Unmarshal(raw, &message), rejected) || calls != 1 || message.Issuer != "" {
		t.Fatal("service rejection was ignored")
	}
	codec.validate = func([]byte, proto.Message, bool) error { return nil }
	if codec.Unmarshal(raw, &message) != nil || message.Issuer != "provider" {
		t.Fatal("additional validation replaced the normal decoder")
	}
	if _, err := codec.Marshal(&pb.BeginNativeLoginRequest{Issuer: strings.Repeat("x", 1025)}); err == nil {
		t.Fatal("additional request validation changed output limits")
	}
}

func TestCurrentPublicOutputCodecBoundsBeforeMarshal(t *testing.T) {
	values := []proto.Message{
		&pb.GetCurrentPrincipalResponse{},
		&pb.Vertex{Key: "x\x00\"\\\n日本語", Value: &pb.Vertex_String_{String_: strings.Repeat("escaped\n", 100)}},
		&pb.Vertex{Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{255}, 1025)}},
		&pb.Vertex{Value: &pb.Vertex_Int64{Int64: math.MinInt64}},
		&pb.Vertex{Value: &pb.Vertex_Uint64{Uint64: math.MaxUint64}},
		&pb.Vertex{Value: &pb.Vertex_Float64{Float64: math.Inf(1)}},
		&pb.Vertex{Value: &pb.Vertex_Timestamp{Timestamp: &timestamppb.Timestamp{Seconds: 253402300799, Nanos: 999999999}}},
		&pb.Vertex{Value: &pb.Vertex_Duration{Duration: &durationpb.Duration{Seconds: -315576000000, Nanos: -999999999}}},
		&pb.CurrentSecurityOriginalOutcome{Disposition: pb.CurrentSecurityDisposition(999)},
	}
	for _, message := range values {
		actual, err := protojson.Marshal(message)
		if err != nil {
			t.Fatal(err)
		}
		bound, err := protoschema.ProtoJSONSizeBound(message.ProtoReflect(), 1<<20)
		if err != nil || bound < len(actual) {
			t.Fatalf("JSON bound underestimated %T: %d > %d (%v)", message, len(actual), bound, err)
		}
		for _, name := range []string{"proto", "json", "json; charset=utf-8"} {
			codec := boundedMessageCodec{name: name, read: 1 << 20, send: 1 << 20}
			raw, err := codec.Marshal(message)
			if err != nil {
				t.Fatal(name, err)
			}
			decoded := message.ProtoReflect().Type().New().Interface()
			if err := codec.Unmarshal(raw, decoded); err != nil || !proto.Equal(message, decoded) {
				t.Fatal("round trip", name, err)
			}
		}
	}
	large := &pb.Vertex{Value: &pb.Vertex_String_{String_: strings.Repeat("\x00", 1024)}}
	if _, err := (boundedMessageCodec{name: "json", send: 2048}).Marshal(large); err == nil {
		t.Fatal("binary-sized budget admitted expanded JSON")
	}
	if _, err := (boundedMessageCodec{name: "proto", send: 1024}).Marshal(large); err == nil {
		t.Fatal("oversized protobuf encoded")
	}
	if err := (boundedMessageCodec{name: "json", read: 1024}).Unmarshal([]byte(`{"unrecognized":true}`), &pb.Vertex{}); err == nil {
		t.Fatal("current JSON discarded unknown fields")
	}
}

// Bounded admission/encoding seam, not end-to-end Server ON/OFF throughput.
func BenchmarkCurrentPublicOutputCodec(b *testing.B) {
	message := &pb.GetVerticesResponse{Vertices: []*pb.Vertex{{Key: "orders:one", Value: &pb.Vertex_String_{String_: strings.Repeat("bounded value 日本語\n", 2048)}}}}
	for _, name := range []string{"proto", "json"} {
		b.Run(name, func(b *testing.B) {
			codec := boundedMessageCodec{name: name, read: 1 << 20, send: 1 << 20}
			first, err := codec.Marshal(message)
			if err != nil {
				b.Fatal(err)
			}
			b.SetBytes(int64(len(first)))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := codec.Marshal(message); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
