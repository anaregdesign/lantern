package rpcwire

import (
	"bytes"
	"errors"
	"testing"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"google.golang.org/protobuf/proto"
)

func TestBoundedRequestCodecMapsPreflightFailures(t *testing.T) {
	codec := boundedRequestCodec{name: "proto", limit: 1024, read: 1024}
	tests := []struct {
		payload []byte
		want    protoschema.RequestDecodeError
		code    connect.Code
	}{
		{make([]byte, 1025), protoschema.ErrRequestEncodedLimit, connect.CodeResourceExhausted},
		{bytes.Repeat([]byte{0x0a, 0}, 300), protoschema.ErrRequestStructureLimit, connect.CodeResourceExhausted},
		{[]byte{0xff}, protoschema.ErrInvalidRequestFraming, connect.CodeInvalidArgument},
	}
	for _, tc := range tests {
		target := &pb.GetVerticesRequest{Keys: []string{"kept"}}
		err := codec.Unmarshal(tc.payload, target)
		if connect.CodeOf(err) != tc.code || !errors.Is(err, tc.want) ||
			!proto.Equal(target, &pb.GetVerticesRequest{Keys: []string{"kept"}}) {
			t.Fatalf("preflight changed its wire outcome or destination: %v", err)
		}
	}
	if err := codec.Unmarshal(nil, &pb.SubscribeRequest{}); connect.CodeOf(err) != connect.CodeInvalidArgument ||
		!errors.Is(err, protoschema.ErrUncertifiedRequestSchema) {
		t.Fatalf("uncertified schema status changed: %v", err)
	}
	// The request owner can bound the bytes below the configured limit
	// without also reducing the allowed structure to that of a small listener.
	codec.limit = 128 << 10
	target := &pb.GetVerticesRequest{}
	if err := codec.Unmarshal(bytes.Repeat([]byte{0x0a, 0}, 300), target); err != nil || len(target.Keys) != 300 {
		t.Fatalf("smaller admitted input changed the configured structural limit: %d/%v", len(target.Keys), err)
	}
	validatorErr := connect.NewError(connect.CodePermissionDenied, errors.New("caller validation"))
	err := DecodeRequest(nil, &pb.GetVerticesRequest{}, true, 1024, func([]byte, proto.Message, bool) error { return validatorErr })
	if err != validatorErr {
		t.Fatalf("caller validation status was remapped: %v", err)
	}
}

func TestBoundedCodecChecksResponseBeforeEncoding(t *testing.T) {
	refused := errors.New("response reservation refused")
	message := &pb.Vertex{Key: "key", Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{255}, 32<<10)}}
	for _, name := range []string{"proto", "json", "json; charset=utf-8"} {
		called := false
		codec := boundedRequestCodec{name: name, beforeResponse: func(m proto.Message, binary bool) error {
			called = true
			if m != message || binary != (name == "proto") {
				t.Fatalf("codec reserved a different message or encoding: %q", name)
			}
			return refused
		}}
		buf := bytes.Repeat([]byte{17}, 64)
		if output, err := codec.MarshalAppend(buf[:3], message); output != nil || !errors.Is(err, refused) ||
			!called || !bytes.Equal(buf, bytes.Repeat([]byte{17}, 64)) {
			t.Fatalf("unreserved %q response reached the encoder: %v", name, err)
		}
	}
}
