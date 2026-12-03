package rpcwire

import (
	"errors"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// PrepareRequestDecoder certifies the linked request schemas before serving.
func PrepareRequestDecoder() { protoschema.PrepareRequestDecoder() }

// RequestDecodeCharge prices decoder storage for a configured byte limit.
func RequestDecodeCharge(read int) uint64 { return protoschema.RequestDecodeCharge(read) }

// RequestDecodeChargeForInput prices a smaller admitted input.
func RequestDecodeChargeForInput(limit, input int) uint64 {
	return protoschema.RequestDecodeChargeForInput(limit, input)
}

// DecodeRequest checks the request before allocating decoded protobuf state.
func DecodeRequest(raw []byte, message proto.Message, binary bool, maxBytes int, validate func([]byte, proto.Message, bool) error) error {
	return requestDecodeError(protoschema.DecodeRequest(raw, message, binary, maxBytes, validate))
}

func requestDecodeError(err error) error {
	if failure, ok := err.(protoschema.RequestDecodeError); ok {
		code := connect.CodeInvalidArgument
		if failure.LimitExceeded() {
			code = connect.CodeResourceExhausted
		}
		return connect.NewError(code, failure)
	}
	return err
}

// BoundedRequestOptionsForInput enforces the request owner's smaller read
// bound while keeping the normal configured structure limit.
func BoundedRequestOptionsForInput(maxBytes, input int, beforeResponse func(proto.Message, bool) error) []connect.HandlerOption {
	options := []connect.HandlerOption{connect.WithReadMaxBytes(input)}
	for _, name := range []string{"proto", "json", "json; charset=utf-8"} {
		options = append(options, connect.WithCodec(boundedRequestCodec{
			name: name, read: input, limit: maxBytes, beforeResponse: beforeResponse,
		}))
	}
	return options
}

type boundedRequestCodec struct {
	name           string
	read           int
	limit          int
	beforeResponse func(proto.Message, bool) error
}

func (c boundedRequestCodec) Name() string   { return c.name }
func (c boundedRequestCodec) IsBinary() bool { return c.name == "proto" }

func (c boundedRequestCodec) Marshal(value any) ([]byte, error) {
	return c.MarshalAppend(nil, value)
}

func (c boundedRequestCodec) MarshalAppend(dst []byte, value any) ([]byte, error) {
	m, ok := value.(proto.Message)
	if !ok || m == nil {
		return nil, errors.New("response requires protobuf")
	}
	if c.beforeResponse != nil {
		if err := c.beforeResponse(m, c.IsBinary()); err != nil {
			return nil, err
		}
	}
	if c.IsBinary() {
		return proto.MarshalOptions{}.MarshalAppend(dst, m)
	}
	return protojson.MarshalOptions{}.MarshalAppend(dst, m)
}

func (c boundedRequestCodec) Unmarshal(raw []byte, value any) error {
	m, ok := value.(proto.Message)
	if !ok || m == nil {
		return errors.New("request requires protobuf")
	}
	return requestDecodeError(protoschema.DecodeRequestForInput(raw, m, c.IsBinary(), c.limit, c.read))
}
