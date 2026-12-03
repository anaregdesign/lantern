package security

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Options must be the final composition of a current listener's Connect
// options. All codecs (including Connect's JSON UTF-8 alias) enforce the same
// encoded, pre-compression bound. The outer interceptor also bounds errors and
// trailers, which Connect encodes outside the message codec.
func (p *CurrentOutput) Options(options ...connect.HandlerOption) []connect.HandlerOption {
	return p.OptionsWithRequestValidation(nil, options...)
}

// OptionsWithRequestValidation adds a service-owned rejection check after the
// certified structural/byte preflight and before allocation by protobuf. It
// cannot replace the bounded decoder, encoder, error or final-Write checks.
func (p *CurrentOutput) OptionsWithRequestValidation(validate func([]byte, proto.Message, bool) error, options ...connect.HandlerOption) []connect.HandlerOption {
	result := []connect.HandlerOption{connect.WithInterceptors(currentOutputInterceptor{p})}
	result = append(result, options...)
	for _, name := range []string{"proto", "json", "json; charset=utf-8"} {
		result = append(result, connect.WithCodec(currentOutputCodec{name: name, read: p.limits.ReadBytes, send: p.limits.SendBytes, validate: validate}))
	}
	return result
}

// MarshalBrowserJSON uses the same pre-encoding bound and requires the actual
// request's reserved credit; HTTP session endpoints do not use Connect codecs.
func (p *CurrentOutput) MarshalBrowserJSON(ctx context.Context, message proto.Message) ([]byte, error) {
	if p == nil {
		return nil, ErrAuthorityUnavailable
	}
	if _, err := currentRequest(ctx, p.owner); err != nil {
		return nil, err
	}
	return (currentOutputCodec{name: "json", read: p.limits.ReadBytes, send: p.limits.SendBytes}).Marshal(message)
}

type currentOutputCodec struct {
	name       string
	read, send int
	validate   func([]byte, proto.Message, bool) error
}

func (c currentOutputCodec) Name() string   { return c.name }
func (c currentOutputCodec) IsBinary() bool { return c.name == "proto" }
func (c currentOutputCodec) Marshal(value any) ([]byte, error) {
	return c.marshal(value, false)
}
func (c currentOutputCodec) MarshalStable(value any) ([]byte, error) {
	return c.marshal(value, true)
}
func (c currentOutputCodec) marshal(value any, stable bool) ([]byte, error) {
	m, ok := value.(proto.Message)
	if !ok || m == nil {
		return nil, errCurrentOutput
	}
	if c.IsBinary() {
		if proto.Size(m) > c.send {
			return nil, currentEncodingLimit()
		}
		return (proto.MarshalOptions{Deterministic: stable}).Marshal(m)
	}
	if _, ok := protoschema.ProtoJSONSizeBound(m.ProtoReflect(), c.send); !ok {
		return nil, currentEncodingLimit()
	}
	raw, err := protojson.Marshal(m)
	if err != nil {
		return nil, err
	}
	if len(raw) > c.send { // Guard the sizing contract against codec drift.
		return nil, currentEncodingLimit()
	}
	if stable {
		out := bytes.NewBuffer(raw[:0])
		if err = json.Compact(out, raw); err != nil {
			return nil, err
		}
		raw = out.Bytes()
	}
	return raw, nil
}
func (c currentOutputCodec) Unmarshal(raw []byte, value any) error {
	m, ok := value.(proto.Message)
	if !ok || m == nil {
		return errCurrentOutput
	}
	err := protoschema.DecodeRequest(raw, m, c.IsBinary(), c.read, c.validate)
	if failure, ok := err.(protoschema.RequestDecodeError); ok {
		code := connect.CodeInvalidArgument
		if failure.LimitExceeded() {
			code = connect.CodeResourceExhausted
		}
		return connect.NewError(code, failure)
	}
	return err
}

func currentEncodingLimit() error {
	return connect.NewError(connect.CodeResourceExhausted, errors.New("encoded message exceeds current output limit"))
}
