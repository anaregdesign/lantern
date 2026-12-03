package protoschema

import (
	"errors"
	"reflect"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// RejectUnknownFields checks nested protobuf fields and rejects nil message-valued oneofs.
func RejectUnknownFields(m protoreflect.Message) error {
	if !m.IsValid() {
		return nil
	}
	if len(m.GetUnknown()) != 0 {
		return errors.New("contains unknown protobuf fields")
	}
	// Protobuf encodes a message-valued oneof wrapper with a nil payload in
	// exactly the same bytes as a present empty message. Unmarshal changes
	// nil to non-nil, bypassing replay's nil guards or changing a Vertex value.
	// Repeated-message nil slots are handled separately by the sidecar.
	for i := 0; i < m.Descriptor().Oneofs().Len(); i++ {
		field := m.WhichOneof(m.Descriptor().Oneofs().Get(i))
		if field != nil && (field.Kind() == protoreflect.MessageKind || field.Kind() == protoreflect.GroupKind) &&
			!m.Get(field).Message().IsValid() {
			return errors.New("contains nil message-valued oneof payload")
		}
	}
	var nestedErr error
	m.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		if field.Kind() != protoreflect.MessageKind && field.Kind() != protoreflect.GroupKind {
			return true
		}
		if field.IsList() {
			list := value.List()
			for i := 0; i < list.Len(); i++ {
				if nestedErr = RejectUnknownFields(list.Get(i).Message()); nestedErr != nil {
					return false
				}
			}
			return true
		}
		if field.IsMap() {
			if field.MapValue().Kind() != protoreflect.MessageKind && field.MapValue().Kind() != protoreflect.GroupKind {
				return true
			}
			value.Map().Range(func(_ protoreflect.MapKey, item protoreflect.Value) bool {
				nestedErr = RejectUnknownFields(item.Message())
				return nestedErr == nil
			})
			return nestedErr == nil
		}
		nestedErr = RejectUnknownFields(value.Message())
		return nestedErr == nil
	})
	return nestedErr
}

// IsNilPointer reports whether value contains a typed nil pointer.
func IsNilPointer(value any) bool {
	if value == nil {
		return false
	}
	reflected := reflect.ValueOf(value)
	return reflected.Kind() == reflect.Pointer && reflected.IsNil()
}
