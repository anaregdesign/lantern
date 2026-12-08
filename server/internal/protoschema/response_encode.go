package protoschema

import (
	"bytes"
	"encoding/json"
	"errors"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// ErrResponseEncodingLimit reports that a message exceeds its encoding budget.
var ErrResponseEncodingLimit = errors.New("encoded message exceeds current output limit")

// EncodeResponse bounds the application encoding before allocation. Stable
// binary encodings are deterministic, and stable JSON encodings are compact.
func EncodeResponse(m proto.Message, binary, stable bool, limit int) ([]byte, error) {
	if binary {
		if proto.Size(m) > limit {
			return nil, ErrResponseEncodingLimit
		}
		return (proto.MarshalOptions{Deterministic: stable}).Marshal(m)
	}
	if _, err := ProtoJSONSizeBound(m.ProtoReflect(), limit); err != nil {
		return nil, ErrResponseEncodingLimit
	}
	raw, err := protojson.Marshal(m)
	if err != nil {
		return nil, err
	}
	if len(raw) > limit { // Guard the sizing contract against codec drift.
		return nil, ErrResponseEncodingLimit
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
