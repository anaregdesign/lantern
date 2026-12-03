package graphcodec

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// MarshalVertexJSON renders a Vertex as a stable, human-readable JSON object
// so callers don't have to peek at protobuf-generated oneof field names
// (e.g. "String_", "Int64", "Nil"). The shape is:
//
//	{
//	  "key":        "<key>",                // omitted when empty
//	  "type":       "string"|"int32"|...,   // VertexKind in lowercase
//	  "value":      <typed JSON value>,     // null for nil/unset
//	  "expiration": "<RFC3339Nano>"         // omitted when absent
//	}
//
// Bytes are base64-encoded (Go's default for []byte); timestamps are RFC3339Nano.
func MarshalVertexJSON(v *pb.Vertex) ([]byte, error) {
	out := struct {
		Key        string `json:"key,omitempty"`
		Type       string `json:"type"`
		Value      any    `json:"value"`
		Expiration string `json:"expiration,omitempty"`
	}{}
	if v == nil {
		out.Type = "unset"
		return json.Marshal(out)
	}
	out.Key = v.Key
	if v.Expiration != nil {
		out.Expiration = v.Expiration.AsTime().Format(time.RFC3339Nano)
	}
	switch x := v.Value.(type) {
	case *pb.Vertex_Float32:
		out.Type, out.Value = "float32", x.Float32
	case *pb.Vertex_Float64:
		out.Type, out.Value = "float64", x.Float64
	case *pb.Vertex_Int32:
		out.Type, out.Value = "int32", x.Int32
	case *pb.Vertex_Int64:
		out.Type, out.Value = "int64", x.Int64
	case *pb.Vertex_Uint32:
		out.Type, out.Value = "uint32", x.Uint32
	case *pb.Vertex_Uint64:
		out.Type, out.Value = "uint64", x.Uint64
	case *pb.Vertex_Bool:
		out.Type, out.Value = "bool", x.Bool
	case *pb.Vertex_String_:
		out.Type, out.Value = "string", x.String_
	case *pb.Vertex_Bytes:
		out.Type, out.Value = "bytes", x.Bytes
	case *pb.Vertex_Timestamp:
		out.Type, out.Value = "timestamp", x.Timestamp.AsTime().Format(time.RFC3339Nano)
	case *pb.Vertex_Duration:
		out.Type, out.Value = "duration", x.Duration.AsDuration().String()
	case *pb.Vertex_Nil:
		out.Type, out.Value = "nil", nil
	default:
		out.Type, out.Value = "unset", nil
	}
	return json.Marshal(out)
}

// UnmarshalVertexJSON is the inverse of MarshalVertexJSON: it reconstructs
// a *pb.Vertex from the {key,type,value,expiration} shape. Numbers are decoded
// via json.Number so int64/uint64 magnitudes above 2^53 survive without a
// float64 intermediate. Any extra fields (e.g. the "kind" discriminator the
// NDJSON backup codec adds) are ignored.
//
// Keep the type switch here in lockstep with MarshalVertexJSON's — the two
// are a marshal/unmarshal pair.
func UnmarshalVertexJSON(data []byte) (*pb.Vertex, error) {
	var raw struct {
		Key        string          `json:"key"`
		Type       string          `json:"type"`
		Value      json.RawMessage `json:"value"`
		Expiration string          `json:"expiration"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	expiration, err := parseJSONExpiration(raw.Expiration, "vertex")
	if err != nil {
		return nil, err
	}
	v := &pb.Vertex{Key: raw.Key, Expiration: expiration}
	switch raw.Type {
	case "float32":
		f, err := jsonFloat(raw.Value)
		if err != nil {
			return nil, err
		}
		v.Value = &pb.Vertex_Float32{Float32: float32(f)}
	case "float64":
		f, err := jsonFloat(raw.Value)
		if err != nil {
			return nil, err
		}
		v.Value = &pb.Vertex_Float64{Float64: f}
	case "int32":
		n, err := jsonInt(raw.Value, 32)
		if err != nil {
			return nil, err
		}
		v.Value = &pb.Vertex_Int32{Int32: int32(n)}
	case "int64":
		n, err := jsonInt(raw.Value, 64)
		if err != nil {
			return nil, err
		}
		v.Value = &pb.Vertex_Int64{Int64: n}
	case "uint32":
		u, err := jsonUint(raw.Value, 32)
		if err != nil {
			return nil, err
		}
		v.Value = &pb.Vertex_Uint32{Uint32: uint32(u)}
	case "uint64":
		u, err := jsonUint(raw.Value, 64)
		if err != nil {
			return nil, err
		}
		v.Value = &pb.Vertex_Uint64{Uint64: u}
	case "bool":
		var b bool
		if err := json.Unmarshal(raw.Value, &b); err != nil {
			return nil, err
		}
		v.Value = &pb.Vertex_Bool{Bool: b}
	case "string":
		var s string
		if err := json.Unmarshal(raw.Value, &s); err != nil {
			return nil, err
		}
		v.Value = &pb.Vertex_String_{String_: s}
	case "bytes":
		var b []byte
		if err := json.Unmarshal(raw.Value, &b); err != nil {
			return nil, err
		}
		v.Value = &pb.Vertex_Bytes{Bytes: b}
	case "timestamp":
		var s string
		if err := json.Unmarshal(raw.Value, &s); err != nil {
			return nil, err
		}
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return nil, fmt.Errorf("timestamp value: %w", err)
		}
		v.Value = &pb.Vertex_Timestamp{Timestamp: timestamppb.New(t)}
	case "duration":
		var s string
		if err := json.Unmarshal(raw.Value, &s); err != nil {
			return nil, err
		}
		d, err := time.ParseDuration(s)
		if err != nil {
			return nil, fmt.Errorf("duration value: %w", err)
		}
		v.Value = &pb.Vertex_Duration{Duration: durationpb.New(d)}
	case "nil":
		v.Value = &pb.Vertex_Nil{Nil: true}
	case "unset", "":
		// no value variant
	default:
		return nil, fmt.Errorf("unknown vertex type %q", raw.Type)
	}
	return v, nil
}

// jsonInt / jsonUint / jsonFloat decode a JSON number through json.Number so
// 64-bit integer magnitudes above 2^53 are not corrupted by a float64
// intermediate (#685 backup/restore fidelity).
func jsonInt(raw json.RawMessage, bits int) (int64, error) {
	n, err := jsonNumber(raw)
	if err != nil {
		return 0, err
	}
	// ParseInt with an explicit bit size bounds-checks the value, so the
	// int32 narrowing in UnmarshalVertexJSON cannot silently overflow.
	return strconv.ParseInt(n.String(), 10, bits)
}

func jsonUint(raw json.RawMessage, bits int) (uint64, error) {
	n, err := jsonNumber(raw)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(n.String(), 10, bits)
}

func jsonFloat(raw json.RawMessage) (float64, error) {
	n, err := jsonNumber(raw)
	if err != nil {
		return 0, err
	}
	return n.Float64()
}

func jsonNumber(raw json.RawMessage) (json.Number, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var n json.Number
	if err := dec.Decode(&n); err != nil {
		return "", err
	}
	return n, nil
}
