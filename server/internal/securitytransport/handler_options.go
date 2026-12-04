package securitytransport

import (
	"net/http"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/lantern/server/internal/security"
	"google.golang.org/protobuf/proto"
)

// SecurityHandlerOptions preserves strict JSON decoding and the control service limits.
func SecurityHandlerOptions() []connect.HandlerOption {
	return []connect.HandlerOption{rpcwire.StrictJSONHandlerOption(), connect.WithReadMaxBytes(4 << 20), connect.WithSendMaxBytes(4 << 20)}
}

// CurrentConnectHandler builds Connect state within the admitted request's
// credit. Preserve the Security interceptor first and codecs last so a service
// cannot replace the bounded decoder or encoder with its ordinary defaults.
func CurrentConnectHandler(output *security.CurrentOutput, create func(string, ...connect.HandlerOption) (string, http.Handler), validate func([]byte, proto.Message, bool) error, options ...connect.HandlerOption) http.Handler {
	return output.Handler(func(procedure string, limits security.CurrentOutputLimits, guard connect.HandlerOption) http.Handler {
		_, handler := create(procedure, currentConnectOptions(limits, guard, validate, options...)...)
		return handler
	})
}

func currentConnectOptions(limits security.CurrentOutputLimits, guard connect.HandlerOption, validate func([]byte, proto.Message, bool) error, options ...connect.HandlerOption) []connect.HandlerOption {
	bounded := []connect.HandlerOption{guard}
	bounded = append(bounded, options...)
	return append(bounded, rpcwire.BoundedMessageOptions(limits.ReadBytes, limits.SendBytes, validate)...)
}
