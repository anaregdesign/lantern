package rpcwire

import (
	"errors"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"google.golang.org/protobuf/proto"
)

// BoundedMessageOptions installs the final protobuf and JSON codecs for a
// handler with reserved input and output memory.
func BoundedMessageOptions(read, send int, validate func([]byte, proto.Message, bool) error) []connect.HandlerOption {
	var options []connect.HandlerOption
	for _, name := range []string{"proto", "json", "json; charset=utf-8"} {
		options = append(options, connect.WithCodec(boundedMessageCodec{name: name, read: read, send: send, validate: validate}))
	}
	return options
}

type boundedMessageCodec struct {
	name       string
	read, send int
	validate   func([]byte, proto.Message, bool) error
}

var errBoundedMessageType = errors.New("current output unavailable")

func (c boundedMessageCodec) Name() string   { return c.name }
func (c boundedMessageCodec) IsBinary() bool { return c.name == "proto" }

func (c boundedMessageCodec) Marshal(value any) ([]byte, error) {
	return c.marshal(value, false)
}

func (c boundedMessageCodec) MarshalStable(value any) ([]byte, error) {
	return c.marshal(value, true)
}

func (c boundedMessageCodec) marshal(value any, stable bool) ([]byte, error) {
	m, ok := value.(proto.Message)
	if !ok || m == nil {
		return nil, errBoundedMessageType
	}
	raw, err := protoschema.EncodeResponse(m, c.IsBinary(), stable, c.send)
	if errors.Is(err, protoschema.ErrResponseEncodingLimit) {
		return nil, connect.NewError(connect.CodeResourceExhausted, err)
	}
	return raw, err
}

func (c boundedMessageCodec) Unmarshal(raw []byte, value any) error {
	m, ok := value.(proto.Message)
	if !ok || m == nil {
		return errBoundedMessageType
	}
	return requestDecodeError(protoschema.DecodeRequest(raw, m, c.IsBinary(), c.read, c.validate))
}
