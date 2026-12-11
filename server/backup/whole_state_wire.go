package backup

import (
	"slices"
	"sync"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
)

// validateArchiveGraphFrameWire validates the protobuf wire shape without
// comparing bytes produced by a particular protobuf runtime. Field order and
// map-entry order are not significant. Unknown fields, ambiguous duplicate
// singular/oneof fields, duplicate map keys, nonminimal varints, wrong wire
// types, and malformed nested messages are rejected before proto.Unmarshal.
// The caller separately validates the decoded graph's domain semantics.
func validateArchiveGraphFrameWire(raw []byte) error {
	descriptor, err := archiveGraphSchema()
	if err != nil {
		return err
	}
	return validateArchiveMessageWire(raw, descriptor, 0)
}

const archiveWireMaxDepth = 32

// Archive v4 must not start accepting a newly generated protobuf field merely
// because the application was rebuilt with a newer proto. Review any reachable
// SnapshotResponse schema change against archive semantics before updating this
// fingerprint or assigning a new archive version.
// SnapshotReceiptKind includes CreateEdge, validated by the receipt frame
// codec with the same stored operation identity and original outcome.
const archiveGraphSchemaFingerprintV4 = "7b648ad4d5661106d70b364ce6cfbd1560e10d415f4badac90a8f7c281659bf5"

var archiveGraphSchema = sync.OnceValues(func() (protoreflect.MessageDescriptor, error) {
	descriptor, err := archiveV4GraphDescriptor((&pb.SnapshotResponse{}).ProtoReflect().Descriptor())
	if err != nil {
		return nil, err
	}
	if digest := protoschema.Fingerprint(descriptor); digest != archiveGraphSchemaFingerprintV4 {
		return nil, wholeStateArchiveError("archive v4 graph schema changed: %s", digest)
	}
	return descriptor, nil
})

// Source parts and ordered Origin chunks belong to the live peer transport.
// The archive retains its fixed graph descriptor and separately framed Origins.
func archiveV4GraphDescriptor(current protoreflect.MessageDescriptor) (protoreflect.MessageDescriptor, error) {
	file := protodesc.ToFileDescriptorProto(current.ParentFile())
	for _, message := range file.MessageType {
		message.Field = slices.DeleteFunc(message.Field, func(field *descriptorpb.FieldDescriptorProto) bool {
			switch message.GetName() {
			case "SnapshotEdge":
				return field.GetNumber() == 7 && field.GetName() == "source_part" ||
					field.GetNumber() == 8 && field.GetName() == "last_source_part"
			case "SnapshotHeader":
				return field.GetNumber() == 6 && field.GetName() == "graph_origin_section" ||
					field.GetNumber() == 7 && field.GetName() == "retired_d4_section"
			case "SnapshotResponse":
				return field.GetNumber() == 11 && field.GetName() == "origin_chunk" ||
					field.GetNumber() == 12 && field.GetName() == "retired_d4_chunk"
			case "SnapshotReceiptMetadata":
				return field.GetNumber() == 5 && field.GetName() == "origin_section"
			default:
				return false
			}
		})
	}
	archiveFile, err := protodesc.NewFile(file, protoregistry.GlobalFiles)
	if err != nil {
		return nil, wholeStateArchiveError("construct archive v4 graph schema: %v", err)
	}
	return archiveFile.Messages().ByName("SnapshotResponse"), nil
}

func validateArchiveMessageWire(raw []byte, descriptor protoreflect.MessageDescriptor, depth int) error {
	if depth > archiveWireMaxDepth {
		return wholeStateArchiveError("graph frame exceeds protobuf nesting limit")
	}
	seenFields := make(map[protoreflect.FieldNumber]struct{})
	seenOneofs := make(map[protoreflect.FullName]struct{})
	mapKeys := make(map[protoreflect.FieldNumber]map[string]struct{})
	for len(raw) != 0 {
		number, wireType, tagSize := protowire.ConsumeTag(raw)
		if tagSize < 0 || tagSize != protowire.SizeTag(number) {
			return wholeStateArchiveError("invalid or nonminimal graph field tag")
		}
		field := descriptor.Fields().ByNumber(protoreflect.FieldNumber(number))
		if field == nil {
			return wholeStateArchiveError("unknown graph field %d in %s", number, descriptor.FullName())
		}
		wantType, ok := archiveFieldWireType(field.Kind())
		if !ok || wireType != wantType {
			return wholeStateArchiveError("wrong graph wire type for %s", field.FullName())
		}
		if !field.IsList() && !field.IsMap() {
			if _, duplicate := seenFields[field.Number()]; duplicate {
				return wholeStateArchiveError("duplicate graph field %s", field.FullName())
			}
			seenFields[field.Number()] = struct{}{}
		}
		if oneof := field.ContainingOneof(); oneof != nil {
			if _, duplicate := seenOneofs[oneof.FullName()]; duplicate {
				return wholeStateArchiveError("duplicate graph oneof %s", oneof.FullName())
			}
			seenOneofs[oneof.FullName()] = struct{}{}
		}
		value := raw[tagSize:]
		var valueSize int
		switch wireType {
		case protowire.VarintType:
			integer, size := protowire.ConsumeVarint(value)
			if size < 0 || size != protowire.SizeVarint(integer) || !validArchiveVarint(field.Kind(), integer) {
				return wholeStateArchiveError("invalid or nonminimal graph varint for %s", field.FullName())
			}
			valueSize = size
		case protowire.Fixed32Type:
			_, valueSize = protowire.ConsumeFixed32(value)
		case protowire.Fixed64Type:
			_, valueSize = protowire.ConsumeFixed64(value)
		case protowire.BytesType:
			payload, size := protowire.ConsumeBytes(value)
			if size < 0 || size-len(payload) != protowire.SizeVarint(uint64(len(payload))) {
				return wholeStateArchiveError("invalid or nonminimal graph length for %s", field.FullName())
			}
			valueSize = size
			switch field.Kind() {
			case protoreflect.StringKind:
				if !utf8.Valid(payload) {
					return wholeStateArchiveError("invalid UTF-8 in graph field %s", field.FullName())
				}
			case protoreflect.MessageKind:
				if err := validateArchiveMessageWire(payload, field.Message(), depth+1); err != nil {
					return err
				}
				if field.IsMap() {
					key, err := archiveStringMapKey(payload, field)
					if err != nil {
						return err
					}
					keys := mapKeys[field.Number()]
					if keys == nil {
						keys = make(map[string]struct{})
						mapKeys[field.Number()] = keys
					}
					if _, duplicate := keys[key]; duplicate {
						return wholeStateArchiveError("duplicate graph map key in %s", field.FullName())
					}
					keys[key] = struct{}{}
				}
			}
		default:
			return wholeStateArchiveError("unsupported graph wire type for %s", field.FullName())
		}
		if valueSize < 0 {
			return wholeStateArchiveError("truncated graph field %s", field.FullName())
		}
		raw = value[valueSize:]
	}
	return nil
}

func validArchiveVarint(kind protoreflect.Kind, value uint64) bool {
	switch kind {
	case protoreflect.BoolKind:
		return value <= 1
	case protoreflect.Uint32Kind, protoreflect.Sint32Kind:
		return value <= uint64(^uint32(0))
	case protoreflect.Int32Kind, protoreflect.EnumKind:
		return uint64(int64(int32(value))) == value
	default:
		return true
	}
}

func archiveFieldWireType(kind protoreflect.Kind) (protowire.Type, bool) {
	switch kind {
	case protoreflect.BoolKind, protoreflect.EnumKind,
		protoreflect.Int32Kind, protoreflect.Int64Kind,
		protoreflect.Uint32Kind, protoreflect.Uint64Kind,
		protoreflect.Sint32Kind, protoreflect.Sint64Kind:
		return protowire.VarintType, true
	case protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind, protoreflect.FloatKind:
		return protowire.Fixed32Type, true
	case protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind, protoreflect.DoubleKind:
		return protowire.Fixed64Type, true
	case protoreflect.StringKind, protoreflect.BytesKind, protoreflect.MessageKind:
		return protowire.BytesType, true
	default:
		return 0, false
	}
}

// Snapshot graph maps currently have string keys. If a future schema adds
// another map-key kind, reject it until the archive contract is reviewed.
func archiveStringMapKey(raw []byte, field protoreflect.FieldDescriptor) (string, error) {
	if field.MapKey().Kind() != protoreflect.StringKind {
		return "", wholeStateArchiveError("unsupported graph map key in %s", field.FullName())
	}
	for len(raw) != 0 {
		number, wireType, tagSize := protowire.ConsumeTag(raw)
		if tagSize < 0 {
			return "", wholeStateArchiveError("invalid graph map tag in %s", field.FullName())
		}
		value := raw[tagSize:]
		if number == 1 {
			if wireType != protowire.BytesType {
				return "", wholeStateArchiveError("invalid graph map key in %s", field.FullName())
			}
			key, size := protowire.ConsumeBytes(value)
			if size < 0 {
				return "", wholeStateArchiveError("truncated graph map key in %s", field.FullName())
			}
			return string(key), nil
		}
		valueSize := protowire.ConsumeFieldValue(number, wireType, value)
		if valueSize < 0 {
			return "", wholeStateArchiveError("invalid graph map value in %s", field.FullName())
		}
		raw = value[valueSize:]
	}
	return "", nil
}
