package rpcwire

import (
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// ProtoJSONSizeBound returns a conservative bound without encoding a response.
func ProtoJSONSizeBound(message protoreflect.Message, maxBytes int) (int, bool) {
	return protoschema.ProtoJSONSizeBound(message, maxBytes)
}
