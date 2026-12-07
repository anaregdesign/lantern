package protoschema

import (
	"errors"
	"strconv"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
)

var errUnsupportedProtoJSONShape = errors.New("message shape is unsupported by the bounded JSON encoder")

// ProtoJSONSizeBound measures a conservative upper bound without building
// encoded output. ErrResponseEncodingLimit means sizing exceeded maxBytes;
// an unsupported shape has a separate error.
func ProtoJSONSizeBound(message protoreflect.Message, maxBytes int) (int, error) {
	budget := protoJSONBudget{remaining: maxBytes}
	if !budget.message(message, 0) {
		if budget.remaining < 0 {
			return 0, ErrResponseEncodingLimit
		}
		return 0, errUnsupportedProtoJSONShape
	}
	return maxBytes - budget.remaining, nil
}

// This traversal allocates no output-sized buffer. It bounds the actual JSON
// representation, including escaped strings, base64, numeric strings, map keys,
// oneof defaults and the encoder's optional delimiter whitespace. It stops as
// soon as the finite budget is exhausted. No ratio of binary size is assumed.
type protoJSONBudget struct{ remaining int }

func (b *protoJSONBudget) take(n int) bool {
	if n < 0 || n > b.remaining {
		b.remaining = -1
		return false
	}
	b.remaining -= n
	return true
}
func (b *protoJSONBudget) quoted(s string) bool {
	if !b.take(2) {
		return false
	}
	for i := 0; i < len(s); i++ {
		n := 1
		if s[i] < 0x20 {
			n = 6
		} else if s[i] == '"' || s[i] == '\\' {
			n = 2
		}
		if !b.take(n) {
			return false
		}
	}
	return true
}
func (b *protoJSONBudget) message(m protoreflect.Message, depth int) bool {
	if depth > 100 || !b.take(2) {
		return false
	}
	name := m.Descriptor().FullName()
	switch name {
	case "google.protobuf.Timestamp":
		return b.take(40)
	case "google.protobuf.Duration":
		return b.take(32)
	case "google.protobuf.Empty":
		return true
	}
	// Public methods currently use Timestamp/Duration only. An added WKT must
	// supply its real JSON shape before it can enter this listener's encoder.
	if strings.HasPrefix(string(name), "google.protobuf.") && (name == "google.protobuf.Any" || name == "google.protobuf.Value" || name == "google.protobuf.Struct" || name == "google.protobuf.ListValue" || name == "google.protobuf.FieldMask" || strings.HasSuffix(string(name), "Value")) {
		return false
	}
	ok := true
	m.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		ok = b.quoted(field.JSONName()) && b.take(4)
		if !ok {
			return false
		}
		switch {
		case field.IsList():
			ok = b.take(2)
			list := value.List()
			for i := 0; ok && i < list.Len(); i++ {
				ok = b.take(2) && b.scalar(field, list.Get(i), depth+1)
			}
		case field.IsMap():
			ok = b.take(2)
			if ok {
				value.Map().Range(func(key protoreflect.MapKey, value protoreflect.Value) bool {
					var k string
					switch field.MapKey().Kind() {
					case protoreflect.StringKind:
						k = key.String()
					case protoreflect.BoolKind:
						k = strconv.FormatBool(key.Bool())
					case protoreflect.Uint32Kind, protoreflect.Uint64Kind, protoreflect.Fixed32Kind, protoreflect.Fixed64Kind:
						k = strconv.FormatUint(key.Uint(), 10)
					default:
						k = strconv.FormatInt(key.Int(), 10)
					}
					ok = b.quoted(k) && b.take(4) && b.scalar(field.MapValue(), value, depth+1)
					return ok
				})
			}
		default:
			ok = b.scalar(field, value, depth+1)
		}
		return ok
	})
	return ok
}
func (b *protoJSONBudget) scalar(f protoreflect.FieldDescriptor, v protoreflect.Value, depth int) bool {
	switch f.Kind() {
	case protoreflect.StringKind:
		return b.quoted(v.String())
	case protoreflect.BytesKind:
		n := len(v.Bytes())
		if n > b.remaining {
			b.remaining = -1
			return false
		}
		return b.take(2 + 4*((n+2)/3))
	case protoreflect.BoolKind:
		return b.take(5)
	case protoreflect.EnumKind:
		if enum := f.Enum().Values().ByNumber(v.Enum()); enum != nil {
			return b.quoted(string(enum.Name()))
		}
		return b.take(11)
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return b.take(len(strconv.FormatInt(v.Int(), 10)))
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return b.take(len(strconv.FormatUint(v.Uint(), 10)))
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return b.take(2 + len(strconv.FormatInt(v.Int(), 10)))
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return b.take(2 + len(strconv.FormatUint(v.Uint(), 10)))
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		return b.take(32)
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return b.message(v.Message(), depth)
	default:
		return false
	}
}
