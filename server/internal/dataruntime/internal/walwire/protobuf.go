package walwire

import (
	"unicode/utf8"

	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Protobuf Unmarshal takes the last oneof arm and merges repeated singular
// messages. Without inspecting raw field occurrences, an inner receipt arm
// followed by a graph arm could silently downgrade a receipt to graph-only.
// Scalar duplicates retain protobuf's last-value-wins semantics; oneofs and
// the outer Mutation.op field have the stricter WAL admission contract.
func scanGraphWire(
	raw []byte,
	descriptor protoreflect.MessageDescriptor,
	depth int,
	allowEffectArms bool,
	shape *GraphDecodeShape,
) error {
	if depth > 32 {
		return Invalidf("protobuf message nesting exceeds limit")
	}
	if descriptor.Oneofs().Len() > 64 {
		return Invalidf("protobuf oneof set exceeds the pinned graph schema")
	}
	shape.Messages++
	var oneofs uint64
	var opCount int
	var originalProofSeen bool
	var armCount int
	var endpointEffectCount int
	for len(raw) != 0 {
		number, wireType, tagBytes := protowire.ConsumeTag(raw)
		if tagBytes < 0 {
			return Invalidf("malformed protobuf tag")
		}
		raw = raw[tagBytes:]
		field := descriptor.Fields().ByNumber(number)
		if field == nil {
			return Invalidf("unknown protobuf field %d in %s", number, descriptor.FullName())
		}
		shape.Fields++
		if descriptor.FullName() == "graph.v1.Mutation" && number == 4 {
			opCount++
			if opCount != 1 {
				return Invalidf("duplicate outer Mutation.op field")
			}
		}
		if descriptor.FullName() == "graph.v1.Mutation" && number == 7 {
			value, n := protowire.ConsumeBytes(raw)
			if originalProofSeen || wireType != protowire.BytesType || n < 0 || len(value) != historycoverage.OriginalProofBytes {
				return Invalidf("invalid or duplicate Original D4 proof")
			}
			originalProofSeen = true
		}
		if descriptor.FullName() == "graph.v1.MutationOp" && number == 23 {
			endpointEffectCount++
			if endpointEffectCount != 1 {
				return Invalidf("duplicate endpoint effect field")
			}
		}
		if descriptor.FullName() == "graph.v1.MutationOp" && number != 23 {
			if number < 1 || (number > 14 && number != 19 && number != 20 &&
				(!allowEffectArms || number != 18 && number != 22)) {
				return Invalidf("graph kind cannot contain receipt or unknown operation arm %d", number)
			}
			armCount++
		}
		if oneof := field.ContainingOneof(); oneof != nil {
			index := uint64(1) << uint(oneof.Index())
			if oneofs&index != 0 {
				return Invalidf("duplicate protobuf oneof arm in %s", descriptor.FullName())
			}
			oneofs |= index
			if !oneof.IsSynthetic() {
				shape.OneofFields++
			}
		}
		if field.Kind() == protoreflect.MessageKind {
			if wireType != protowire.BytesType {
				return Invalidf("message field %s has wrong wire type", field.FullName())
			}
			value, valueBytes := protowire.ConsumeBytes(raw)
			if valueBytes < 0 {
				return Invalidf("malformed protobuf message field")
			}
			if err := scanGraphWire(
				value,
				field.Message(),
				depth+1,
				allowEffectArms,
				shape,
			); err != nil {
				return err
			}
			if field.IsList() {
				shape.RepeatedElements++
			}
			raw = raw[valueBytes:]
			continue
		}
		valueBytes, err := scanScalarField(raw, field, wireType, shape)
		if err != nil {
			return err
		}
		raw = raw[valueBytes:]
	}
	if descriptor.FullName() == "graph.v1.Mutation" && opCount != 1 {
		return Invalidf("Mutation.op must occur exactly once")
	}
	if descriptor.FullName() == "graph.v1.MutationOp" && armCount != 1 {
		return Invalidf("MutationOp must contain exactly one graph arm")
	}
	return nil
}

func scanScalarField(raw []byte, field protoreflect.FieldDescriptor, wireType protowire.Type, shape *GraphDecodeShape) (int, error) {
	kind := field.Kind()
	if kind == protoreflect.GroupKind || wireType == protowire.StartGroupType || wireType == protowire.EndGroupType {
		return 0, Invalidf("protobuf group fields are unsupported")
	}
	if wireType == protowire.BytesType {
		payload, n := protowire.ConsumeBytes(raw)
		if n < 0 {
			return 0, Invalidf("malformed protobuf field %s", field.FullName())
		}
		switch kind {
		case protoreflect.StringKind:
			if !utf8.Valid(payload) {
				return 0, Invalidf("invalid UTF-8 in protobuf field %s", field.FullName())
			}
			shape.StringFields++
			shape.StringBytes += uint64(len(payload))
		case protoreflect.BytesKind:
			shape.ByteFields++
			shape.ByteFieldBytes += uint64(len(payload))
		default:
			if !field.IsList() {
				return 0, Invalidf("protobuf field %s has wrong wire type", field.FullName())
			}
			for len(payload) != 0 {
				n := protoschema.PackedScalarSize(payload, kind)
				if n < 0 {
					return 0, Invalidf("malformed packed protobuf field %s", field.FullName())
				}
				shape.RepeatedElements++
				payload = payload[n:]
			}
			return n, nil
		}
		if field.IsList() {
			shape.RepeatedElements++
		}
		return n, nil
	}
	if !scalarWireType(kind, wireType) {
		return 0, Invalidf("protobuf field %s has wrong wire type", field.FullName())
	}
	n := protowire.ConsumeFieldValue(field.Number(), wireType, raw)
	if n < 0 {
		return 0, Invalidf("malformed protobuf field %s", field.FullName())
	}
	if field.IsList() {
		shape.RepeatedElements++
	}
	return n, nil
}

func scalarWireType(kind protoreflect.Kind, wireType protowire.Type) bool {
	switch kind {
	case protoreflect.FloatKind, protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind:
		return wireType == protowire.Fixed32Type
	case protoreflect.DoubleKind, protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind:
		return wireType == protowire.Fixed64Type
	case protoreflect.StringKind, protoreflect.BytesKind:
		return false
	default:
		return wireType == protowire.VarintType
	}
}
