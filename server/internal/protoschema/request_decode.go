package protoschema

import (
	"math"
	"reflect"
	"strings"
	"sync"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

const (
	decodeDepth      = 100
	decodeNodeBytes  = 512
	decodeMaxNodes   = 128 << 10
	decodeMaxStruct  = 256
	decodeFixedBytes = 1 << 20
)

// Structural credit is independent of encoded bytes. Each counted node covers
// a <=256-byte generated message or a field/list element: <=24-byte element,
// slice growth (old and new backing arrays), scalar/oneof/reflection boxes and
// allocator rounding. Message fields count both the field and child message.
// JSON counts containers and ALL tokens, including field names. There are no
// maps, extensions, custom WKT decoders or dynamic messages in this certificate.
// See the derivation and the separately charged byte buffers in the runbook.
func decodeNodes(read int) int {
	return min(decodeMaxNodes, max(256, read/32))
}

// RequestDecodeCharge reserves the allocating decoder, in addition to the
// listener's own compressed and uncompressed input buffers.
func RequestDecodeCharge(read int) uint64 {
	// 8*read covers decoded string/bytes/unknown backing storage, escape/base64
	// scratch and simultaneous growth/copy storage, in addition to Connect's
	// existing 4*read compressed/uncompressed buffers. Nodes are a separate cap.
	return decodeCharge(uint64(read), uint64(decodeNodes(read)))
}

// RequestDecodeChargeForInput prices a verified smaller read bound without
// changing the configured structural cap. Both preflights charge at most one
// node per encoded byte plus the root. Nested protobuf messages and groups
// also consume their length or end tag.
func RequestDecodeChargeForInput(limit, input int) uint64 {
	nodes := min(decodeNodes(limit), input+1)
	return decodeCharge(uint64(input), uint64(nodes))
}

func decodeCharge(encoded, nodes uint64) uint64 {
	return 8*encoded + decodeNodeBytes*nodes + decodeFixedBytes
}

// CheckedBinaryDecodeCharge prices a complete, independently checked wire
// shape for the same certified generated types used by the request decoder.
// The caller supplies the number of message, field and repeated-item
// occurrences and enforces its own protocol's framing and nesting rules.
func CheckedBinaryDecodeCharge(m proto.Message, encoded, nodes uint64) (int64, bool) {
	reflected := m.ProtoReflect()
	if !reflected.IsValid() || decodeSchemas()[reflected.Descriptor()] != reflect.TypeOf(m) {
		return 0, false
	}
	if encoded > (math.MaxInt64-decodeFixedBytes)/8 ||
		nodes > (math.MaxInt64-decodeFixedBytes-8*encoded)/decodeNodeBytes {
		return 0, false
	}
	return int64(decodeCharge(encoded, nodes)), true
}

// CheckedBinaryWireDecodeCharge prices the actual wire shape before the
// allocating decoder runs. The caller owns the encoded-byte limit and can
// admit this charge without adopting the public request decoder's node limit.
func CheckedBinaryWireDecodeCharge(raw []byte, m proto.Message) (int64, error) {
	reflected := m.ProtoReflect()
	if !reflected.IsValid() || decodeSchemas()[reflected.Descriptor()] != reflect.TypeOf(m) {
		return 0, ErrUncertifiedRequestSchema
	}
	// The root and each subsequent field, nested message or packed scalar
	// can be charged to a separate encoded byte.
	if len(raw) == math.MaxInt {
		return 0, ErrRequestStructureLimit
	}
	maxNodes := len(raw) + 1
	b := decodeBudget{remaining: maxNodes}
	if _, err := b.wire(raw, reflected.Descriptor(), 0, 0); err != nil {
		return 0, err
	}
	charge, ok := CheckedBinaryDecodeCharge(m, uint64(len(raw)), uint64(maxNodes-b.remaining))
	if !ok {
		return 0, ErrRequestStructureLimit
	}
	return charge, nil
}

// RetainedMessageStructureBytes prices the generated message graph through its
// clone and retained lifetime. Each counted node has its own byte in the
// encoded message besides the root. The owner separately charges the payload
// and any decoder workspace.
func RetainedMessageStructureBytes(m proto.Message, limit int64) (int64, error) {
	if m == nil {
		return 0, ErrUncertifiedRequestSchema
	}
	reflected := m.ProtoReflect()
	if !reflected.IsValid() || decodeSchemas()[reflected.Descriptor()] != reflect.TypeOf(m) {
		return 0, ErrUncertifiedRequestSchema
	}
	nodes := int(min(int64(math.MaxInt), max(0, limit/decodeNodeBytes)))
	budget := decodeBudget{remaining: nodes}
	if err := budget.retainedMessage(reflected, 0); err != nil {
		return 0, err
	}
	return int64(nodes-budget.remaining) * decodeNodeBytes, nil
}

// Built from linked generated descriptors, never from request data. Only the
// certified generated representation may reach the allocating decoder. Schema
// drift outside the envelope refuses; the all-public-method test requires an
// explicit proof update before such a schema can be added to a public service.
var decodeSchemas = sync.OnceValue(func() map[protoreflect.MessageDescriptor]reflect.Type {
	result := make(map[protoreflect.MessageDescriptor]reflect.Type)
	protoregistry.GlobalTypes.RangeMessages(func(mt protoreflect.MessageType) bool {
		md := mt.Descriptor()
		if decodeSchema(md, make(map[protoreflect.MessageDescriptor]bool)) {
			result[md] = reflect.TypeOf(mt.Zero().Interface())
		}
		return true
	})
	return result
})

func decodeSchema(md protoreflect.MessageDescriptor, seen map[protoreflect.MessageDescriptor]bool) bool {
	if seen[md] {
		return true
	}
	seen[md] = true
	if md.IsMapEntry() || md.ExtensionRanges().Len() != 0 {
		return false
	}
	name := string(md.FullName())
	if !strings.HasPrefix(name, "graph.v1.") && !strings.HasPrefix(name, "connectext.grpc.health.v1.") && !strings.HasPrefix(name, "connectext.grpc.reflection.v1.") && name != "google.protobuf.Timestamp" && name != "google.protobuf.Duration" && name != "google.protobuf.Empty" {
		return false
	}
	mt, err := protoregistry.GlobalTypes.FindMessageByName(md.FullName())
	if err != nil || mt.Descriptor() != md {
		return false
	}
	typ := reflect.TypeOf(mt.Zero().Interface())
	if typ.Kind() != reflect.Pointer || typ.Elem().Kind() != reflect.Struct || typ.Elem().Size() > decodeMaxStruct {
		return false
	}
	// Exclude custom or dynamic implementations, even with a copied descriptor.
	pkg := typ.Elem().PkgPath()
	if pkg != "github.com/anaregdesign/lantern/pb/graph/v1" && pkg != "connectrpc.com/grpchealth/internal/gen/go/connectext/grpc/health/v1" && pkg != "connectrpc.com/grpcreflect/internal/gen/go/connectext/grpc/reflection/v1" && pkg != "google.golang.org/protobuf/types/known/timestamppb" && pkg != "google.golang.org/protobuf/types/known/durationpb" && pkg != "google.golang.org/protobuf/types/known/emptypb" {
		return false
	}
	fields := md.Fields()
	for i := 0; i < fields.Len(); i++ {
		f := fields.Get(i)
		if f.IsMap() || f.Kind() == protoreflect.GroupKind {
			return false
		}
		if f.Kind() == protoreflect.MessageKind && !decodeSchema(f.Message(), seen) {
			return false
		}
	}
	return true
}

// PrepareRequestDecoder certifies the linked schemas before serving traffic.
func PrepareRequestDecoder() { _ = decodeSchemas() }

// RequestDecodeError identifies a preflight rejection before protobuf
// unmarshal or caller-supplied validation runs.
type RequestDecodeError uint8

const (
	ErrRequestEncodedLimit RequestDecodeError = iota + 1
	ErrRequestStructureLimit
	ErrUncertifiedRequestSchema
	ErrInvalidRequestFraming
)

func (e RequestDecodeError) Error() string {
	switch e {
	case ErrRequestEncodedLimit:
		return "encoded message exceeds current output limit"
	case ErrRequestStructureLimit:
		return "decoded request structure exceeds current output limit"
	case ErrUncertifiedRequestSchema:
		return "uncertified current request schema"
	default:
		return "invalid current request framing"
	}
}

// LimitExceeded distinguishes size and allocation failures from invalid input.
func (e RequestDecodeError) LimitExceeded() bool {
	return e == ErrRequestEncodedLimit || e == ErrRequestStructureLimit
}

// DecodeRequest checks the wire structure and optional request validation
// before the allocating decoder can mutate the destination. The transport
// also applies the limit while reading compressed and uncompressed messages.
func DecodeRequest(raw []byte, message proto.Message, binary bool, maxBytes int, validate func([]byte, proto.Message, bool) error) error {
	return decodeRequest(raw, message, binary, maxBytes, decodeNodes(maxBytes), validate)
}

// DecodeRequestForInput applies a smaller admitted byte limit without changing
// the structural limit of the configured public request decoder.
func DecodeRequestForInput(raw []byte, message proto.Message, binary bool, limit, input int) error {
	return decodeRequest(raw, message, binary, input, min(decodeNodes(limit), input+1), nil)
}

func decodeRequest(raw []byte, message proto.Message, binary bool, maxBytes, nodes int, validate func([]byte, proto.Message, bool) error) error {
	if len(raw) > maxBytes {
		return ErrRequestEncodedLimit
	}
	if err := checkDecode(raw, message, binary, nodes); err != nil {
		return err
	}
	if validate != nil {
		if err := validate(raw, message, binary); err != nil {
			return err
		}
	}
	if binary {
		return (proto.UnmarshalOptions{RecursionLimit: decodeDepth}).Unmarshal(raw, message)
	}
	return (protojson.UnmarshalOptions{DiscardUnknown: false, RecursionLimit: decodeDepth}).Unmarshal(raw, message)
}

// No message-sized allocation or destination mutation precedes this complete
// preflight. In particular, repeated empty messages and packed scalars cannot
// exploit an encoded-byte-to-heap multiplier. Unknown binary fields are counted
// and their groups are depth checked; their payload remains opaque byte storage.
func checkDecode(raw []byte, m proto.Message, binary bool, nodes int) error {
	reflected := m.ProtoReflect()
	if !reflected.IsValid() || decodeSchemas()[reflected.Descriptor()] != reflect.TypeOf(m) {
		return ErrUncertifiedRequestSchema
	}
	b := decodeBudget{remaining: nodes}
	var err error
	if binary {
		_, err = b.wire(raw, reflected.Descriptor(), 0, 0)
	} else {
		err = b.json(raw)
	}
	return err
}

type decodeBudget struct{ remaining int }

func (b *decodeBudget) take() error {
	if b.remaining <= 0 {
		return ErrRequestStructureLimit
	}
	b.remaining--
	return nil
}
func (b *decodeBudget) retainedMessage(message protoreflect.Message, depth int) error {
	if depth >= decodeDepth {
		return ErrRequestStructureLimit
	}
	if err := b.take(); err != nil || !message.IsValid() {
		return err
	}
	var err error
	message.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		if field.IsList() {
			list := value.List()
			if list.Len() > b.remaining {
				err = ErrRequestStructureLimit
				return false
			}
			b.remaining -= list.Len()
			if field.Message() != nil {
				for index := range list.Len() {
					if err = b.retainedMessage(list.Get(index).Message(), depth+1); err != nil {
						return false
					}
				}
			}
			return true
		}
		if err = b.take(); err == nil && field.Message() != nil {
			err = b.retainedMessage(value.Message(), depth+1)
		}
		return err == nil
	})
	return err
}

func (b *decodeBudget) wire(raw []byte, md protoreflect.MessageDescriptor, depth int, group protowire.Number) (int, error) {
	if depth >= decodeDepth {
		return 0, ErrInvalidRequestFraming
	}
	if err := b.take(); err != nil {
		return 0, err
	}
	start := len(raw)
	for len(raw) != 0 {
		num, typ, n := protowire.ConsumeTag(raw)
		if n < 0 || !num.IsValid() {
			return 0, ErrInvalidRequestFraming
		}
		raw = raw[n:]
		if typ == protowire.EndGroupType {
			if group == 0 || num != group {
				return 0, ErrInvalidRequestFraming
			}
			return start - len(raw), nil
		}
		if err := b.take(); err != nil {
			return 0, err
		}
		var field protoreflect.FieldDescriptor
		if md != nil {
			field = md.Fields().ByNumber(num)
		}
		switch typ {
		case protowire.BytesType:
			payload, size := protowire.ConsumeBytes(raw)
			if size < 0 {
				return 0, ErrInvalidRequestFraming
			}
			n = size
			if field != nil && field.Kind() == protoreflect.MessageKind {
				if _, err := b.wire(payload, field.Message(), depth+1, 0); err != nil {
					return 0, err
				}
			} else if field != nil && field.IsList() && field.Kind() != protoreflect.StringKind && field.Kind() != protoreflect.BytesKind {
				for len(payload) != 0 {
					if err := b.take(); err != nil {
						return 0, err
					}
					size := PackedScalarSize(payload, field.Kind())
					if size < 0 {
						return 0, ErrInvalidRequestFraming
					}
					payload = payload[size:]
				}
			}
		case protowire.StartGroupType:
			// No supported schema has groups. Unknown groups are retained as bytes,
			// with all nested tags charged and depth bounded before protobuf sees them.
			var err error
			n, err = b.wire(raw, nil, depth+1, num)
			if err != nil {
				return 0, err
			}
		default:
			n = protowire.ConsumeFieldValue(num, typ, raw)
			if n < 0 {
				return 0, ErrInvalidRequestFraming
			}
		}
		raw = raw[n:]
	}
	if group != 0 {
		return 0, ErrInvalidRequestFraming
	}
	return start, nil
}

// PackedScalarSize returns the wire bytes in one element of a packable
// scalar field, or the negative protowire result for a malformed element.
func PackedScalarSize(raw []byte, kind protoreflect.Kind) int {
	switch kind {
	case protoreflect.FloatKind, protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind:
		_, n := protowire.ConsumeFixed32(raw)
		return n
	case protoreflect.DoubleKind, protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind:
		_, n := protowire.ConsumeFixed64(raw)
		return n
	default:
		_, n := protowire.ConsumeVarint(raw)
		return n
	}
}

// This lexical pass deliberately does not replace protojson's grammar or field
// validation. It counts every token, including unknown names/values, without
// unquoting, building a DOM or allocating a decoder stack. Even malformed input
// must fit the structural envelope before the real decoder can allocate.
func (b *decodeBudget) json(raw []byte) error {
	var stack [decodeDepth]byte
	depth := 0
	if err := b.take(); err != nil {
		return err
	} // root generated message
	for i := 0; i < len(raw); {
		c := raw[i]
		switch c {
		case ' ', '\n', '\r', '\t', ',', ':':
			i++
			continue
		case '}', ']':
			if depth == 0 || (c == '}' && stack[depth-1] != '{') || (c == ']' && stack[depth-1] != '[') {
				return ErrInvalidRequestFraming
			}
			depth--
			i++
			continue
		}
		if err := b.take(); err != nil {
			return err
		}
		switch c {
		case '{', '[':
			if depth == len(stack) {
				return ErrInvalidRequestFraming
			}
			stack[depth] = c
			depth++
			i++
		case '"':
			i++
			closed := false
			for i < len(raw) {
				c = raw[i]
				i++
				if c == '"' {
					closed = true
					break
				}
				if c == '\\' {
					i++
				}
			}
			if !closed {
				return ErrInvalidRequestFraming
			}
		default:
			// Strings and punctuation terminate invalid tokens too. This cannot hide
			// later containers from the cost check; protojson owns semantic rejection.
			for i < len(raw) && !strings.ContainsRune(" \n\r\t,:{}[]\"", rune(raw[i])) {
				i++
			}
		}
	}
	if depth != 0 {
		return ErrInvalidRequestFraming
	}
	return nil
}
