package walwire

import (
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
) error {
	if depth > 32 {
		return Invalidf("protobuf message nesting exceeds limit")
	}
	var oneofs map[protoreflect.FullName]struct{}
	var opCount int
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
		if descriptor.FullName() == "graph.v1.Mutation" && number == 4 {
			opCount++
			if opCount != 1 {
				return Invalidf("duplicate outer Mutation.op field")
			}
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
			if oneofs == nil {
				oneofs = make(map[protoreflect.FullName]struct{})
			}
			if _, seen := oneofs[oneof.FullName()]; seen {
				return Invalidf("duplicate protobuf oneof arm in %s", descriptor.FullName())
			}
			oneofs[oneof.FullName()] = struct{}{}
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
			); err != nil {
				return err
			}
			raw = raw[valueBytes:]
			continue
		}
		if field.Kind() == protoreflect.GroupKind {
			return Invalidf("protobuf group fields are unsupported")
		}
		valueBytes := protowire.ConsumeFieldValue(number, wireType, raw)
		if valueBytes < 0 {
			return Invalidf("malformed protobuf field %s", field.FullName())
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
