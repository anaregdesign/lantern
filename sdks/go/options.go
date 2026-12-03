// Package client: options.go owns the constructor option set.
package client

import (
	"context"
	"net/http"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/sdks/go/internal/replay"
)

// defaultBatchChunkSize is used by PutVertices / AddEdges / PutEdges
// to slice large input slices into RPC-sized batches. The server's
// MaxBatchSize cap defaults to 10_000 — we stay well below that to
// leave headroom for per-message overhead.
const defaultBatchChunkSize = 1000

// maxBatchChunkSize caps WithBatchChunkSize. Contrib-ID idempotency keys
// (#588) pack a uint16 per-chunk index into their low bytes, so a single
// chunk of more than 65536 edges would wrap index 65536 back to 0 and
// collide two contributions under one seq — silently dropping a weight. We
// clamp rather than error, matching the existing non-positive normalization
// (and the Node SDK's MAX_BATCH_CHUNK_SIZE).
const maxBatchChunkSize = 1 << 16

// options collects the knobs a Connect-backed Lantern client accepts.
// Callers configure them via the WithXxx helpers below.
type options struct {
	httpClient     *http.Client
	clientOptions  []connect.ClientOption
	defaultTimeout time.Duration
	batchChunkSize int
	idempotentAdds bool
	retry          *replay.Policy
}

// Option configures a Lantern client built via NewLantern.
type Option func(*options)

// WithHTTPClient supplies the http.Client used by the Connect
// transport. When omitted, NewLantern builds an h2c-capable client via
// defaultH2CClient (HTTP/2 over plaintext) so the SDK works out of the
// box against the Lantern primary listener.
//
// For TLS / mTLS supply a TLS-configured http.Client: build an
// http.Transport with TLSClientConfig and HTTP2 enabled in Protocols.
func WithHTTPClient(c *http.Client) Option {
	return func(o *options) { o.httpClient = c }
}

// WithConnectClientOption forwards arbitrary connect.ClientOption
// values (interceptors, codec selection, gzip compression, OTel) to
// the generated Connect client constructor. Use this as the escape
// hatch for anything the named WithXxx helpers do not cover, for
// example:
//
//   - connect.WithGRPC()                    — force the gRPC binary wire
//   - connect.WithSendCompression("gzip")   — gzip request bodies
//   - otelconnect.NewInterceptor()          — OTel instrumentation
func WithConnectClientOption(opts ...connect.ClientOption) Option {
	return func(o *options) { o.clientOptions = append(o.clientOptions, opts...) }
}

// WithAuthToken attaches "Authorization: Bearer <token>" to every RPC —
// unary and streaming — using OIDC access tokens or named machine credentials. An empty token is a no-op. Works unchanged through
// NewLanternFailover (each endpoint client inherits the option).
//
// Bearer tokens over plaintext h2c are sniffable: pair with
// WithHTTPClient(TLS-configured client) outside trusted networks.
func WithAuthToken(token string) Option {
	return func(o *options) {
		if token == "" {
			return
		}
		o.clientOptions = append(o.clientOptions, connect.WithInterceptors(authTokenInterceptor(token)))
	}
}

// authTokenInterceptor is the client-side bearer injector behind
// WithAuthToken. It implements all three connect.Interceptor hooks so
// streaming RPCs (Subscribe-style) carry the header too.
type authTokenInterceptor string

func (t authTokenInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		req.Header().Set("Authorization", "Bearer "+string(t))
		return next(ctx, req)
	}
}

func (t authTokenInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		conn.RequestHeader().Set("Authorization", "Bearer "+string(t))
		return conn
	}
}

func (t authTokenInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next // client-side only
}

// WithRetry arms the opt-in retry policy (#849): bounded attempts with
// full-jitter exponential backoff for reads, unconditional Put, and
// continuity-checked receipt mutations (see retry.go / doc.go). Plain Add,
// exact Delete, and prefix Delete are never automatically replayed, even
// with WithIdempotentAdds. Under NewLanternFailover only eligible calls
// rotate on Unavailable; MaxAttempts is their cross-replica budget.
func WithRetry(p RetryPolicy) Option {
	return func(o *options) {
		policy := p.runtimePolicy()
		o.retry = &policy
	}
}

// WithDefaultTimeout applies a per-call timeout to every RPC whose
// context has no deadline. RPCs whose caller already supplied a
// deadline are left alone. Pass 0 (the default) to disable.
func WithDefaultTimeout(d time.Duration) Option {
	return func(o *options) { o.defaultTimeout = d }
}

// WithBatchChunkSize overrides the auto-chunk size used by
// PutVertices, AddEdges, PutEdges, DeleteVertices, DeleteEdges,
// GetVertices, GetEdges, and GetReceiptStatuses. Must be > 0; otherwise
// the default (1000) is kept. Values above 65536 are clamped to 65536,
// because the additive write surface stamps a uint16 per-chunk index onto
// each contrib-ID idempotency key (#588) — a larger chunk would wrap that
// index and collide two contributions. Receipt-status calls apply their
// stricter wire ceiling after this option.
func WithBatchChunkSize(n int) Option {
	return func(o *options) {
		if n > 0 {
			o.batchChunkSize = min(n, maxBatchChunkSize)
		}
	}
}

// WithIdempotentAdds makes AddEdge / AddEdgeAt / AddEdges attach a
// client-generated, per-call contribution ID to every edge (#588). The
// server ignores identical re-deliveries only while that contribution
// remains live. WithRetry and Failover never automatically replay a plain
// Add after an ambiguous response; custom transport retry middleware must
// also exclude it. Use Add*WithReceipt with a persisted operation ID to
// recover the original result.
//
// The SDK bakes the keys into each request once. Calling AddEdge twice
// yourself still creates distinct contributions. Off by default.
//
// Dedup horizon: the server records each ContribID on the contribution it
// belongs to (weightValue{value, expiration, contribID}), not in a separate
// dedup cache, so the no-op-on-replay guarantee lasts exactly as long as that
// contribution is live. A contribution with no TTL is deduped forever; a
// TTL'd one is deduped for precisely the window in which a replay could
// double-count. Once it decays (or the edge is deleted) the id is forgotten
// and a later add with the same id contributes weight again. An intervening
// Delete or expiration can therefore make even a byte-identical Add retry
// recreate an edge and report a different effective weight.
func WithIdempotentAdds() Option {
	return func(o *options) { o.idempotentAdds = true }
}
