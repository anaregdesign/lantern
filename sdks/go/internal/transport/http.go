package transport

import (
	"context"
	"net/http"

	"connectrpc.com/connect"
)

// DefaultH2CClient creates the default plaintext HTTP/2 client. Its transport
// pools connections and can be shared across goroutines.
func DefaultH2CClient() *http.Client {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Client{Transport: &http.Transport{Protocols: protocols}}
}

// WithBearerToken authenticates unary and streaming Connect calls.
func WithBearerToken(token string) connect.ClientOption {
	return connect.WithInterceptors(bearerToken("Bearer " + token))
}

type bearerToken string

func (token bearerToken) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		req.Header().Set("Authorization", string(token))
		return next(ctx, req)
	}
}

func (token bearerToken) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		conn.RequestHeader().Set("Authorization", string(token))
		return conn
	}
}

func (token bearerToken) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}
