// Package graphstorage binds Lantern's public vertex representation to the Core disk schema.
package graphstorage

import (
	"bytes"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/anaregdesign/lantern/core/graphstore"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
)

// Rows binds the server's storage format. The graph key owns identity, and
// the row header owns expiration and HLC. Ingress derives both key and expiry
// from an explicit Vertex. Keeping the complete protobuf lets responses,
// backup and replication preserve unknown fields even inside the expiration
// Timestamp. The row header alone could not reconstruct that message.
// The binding checks the embedded fields on write, read and recovery.
// An implicit endpoint has no protobuf and derives all metadata from its row.
func Rows() (*graphstore.Rows[string, *pb.Vertex], error) {
	return graphstore.NewValidatedRows(tarp.StringCodec{}, vertexCodec{}, validateVertex)
}

func validateVertex(key string, value *pb.Vertex, expiry time.Time) error {
	if value == nil {
		return nil
	}
	if value.GetKey() != key {
		return errors.New("vertex key differs from graph row")
	}
	deadline, err := prototime.CheckedExpiration(value.GetExpiration())
	if err != nil {
		return err
	}
	if !deadline.Equal(expiry) {
		return errors.New("vertex expiration differs from graph row")
	}
	return ValidateVertexValue(value)
}

// ValidateVertexValue checks a Vertex's selected value without rewriting its
// variant, floating-point bits or unknown fields. Implicit and unset values
// have no value payload to check.
func ValidateVertexValue(vertex *pb.Vertex) error {
	value := vertex.GetValue()
	if protoschema.IsNilPointer(value) {
		return errors.New("vertex value contains a typed nil")
	}
	switch value := value.(type) {
	case *pb.Vertex_String_:
		if !utf8.ValidString(value.String_) {
			return errors.New("vertex string value must be UTF-8")
		}
	case *pb.Vertex_Timestamp:
		if err := value.Timestamp.CheckValid(); err != nil {
			return fmt.Errorf("invalid vertex timestamp value: %w", err)
		}
	case *pb.Vertex_Duration:
		if err := value.Duration.CheckValid(); err != nil {
			return fmt.Errorf("invalid vertex duration value: %w", err)
		}
	case *pb.Vertex_Nil:
		if !value.Nil {
			return errors.New("vertex nil marker must be true")
		}
	}
	return nil
}

// EqualVertexBytes compares the actual encoded payload, including floating
// point bits and unknown fields.
func EqualVertexBytes(left, right *pb.Vertex) bool {
	if left == right {
		return true
	}
	codec := vertexCodec{}
	a, err := codec.Encode(left)
	if err != nil {
		return false
	}
	b, err := codec.Encode(right)
	return err == nil && bytes.Equal(a, b)
}

type vertexCodec struct{}

func (vertexCodec) EncodedSize(vertex *pb.Vertex) int {
	return 1 + proto.Size(vertex)
}

func (vertexCodec) Encode(vertex *pb.Vertex) ([]byte, error) {
	if vertex == nil {
		return []byte{0}, nil
	}
	return proto.MarshalOptions{Deterministic: true}.MarshalAppend([]byte{1}, vertex)
}

func (vertexCodec) Decode(data []byte) (*pb.Vertex, error) {
	if len(data) == 1 && data[0] == 0 {
		return nil, nil
	}
	if len(data) == 0 || data[0] != 1 {
		return nil, errors.New("graphstorage: invalid vertex presence tag")
	}
	var value pb.Vertex
	if err := proto.Unmarshal(data[1:], &value); err != nil {
		return nil, err
	}
	return &value, nil
}
