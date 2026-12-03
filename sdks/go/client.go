package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/sdks/go/internal/contribid"
	"github.com/anaregdesign/lantern/sdks/go/internal/replay"
)

// ErrNotFound is returned by GetVertex / GetEdge when the requested key or
// edge does not exist. Use errors.Is to detect it; the underlying
// *connect.Error (with connect.CodeNotFound) is joined for callers that
// need the full detail.
var ErrNotFound = errors.New("not found")

// ErrInvalidArgument wraps connect.CodeInvalidArgument responses from the
// server (typically raised by the ValidationInterceptor for empty/oversized
// keys or batch entries above MaxBatchSize). Use errors.Is to branch on
// caller-fixable input errors vs. transient failures.
var ErrInvalidArgument = errors.New("invalid argument")

// ErrResourceExhausted wraps connect.CodeResourceExhausted responses
// (rate limiter, server-side back-pressure). Callers that see this
// should back off before retrying.
var ErrResourceExhausted = errors.New("resource exhausted")

// ErrUnavailable wraps connect.CodeUnavailable responses — the
// "this node could not be reached / is not serving" signal. connect-go
// returns CodeUnavailable both for transport dial failures (connection
// refused) and for server-side UNAVAILABLE replies. Use errors.Is to
// detect it; it is the signal the failover wrapper keys on to rotate to a
// healthy replica (#592). Unlike the other sentinels it is transient — a
// retry against a sibling replica may succeed.
var ErrUnavailable = errors.New("unavailable")

// ErrFailedPrecondition wraps connect.CodeFailedPrecondition responses — the
// "the server is not in a state to serve this call" signal. Its canonical
// source is SearchVertices against a server started without the search index
// (LANTERN_SEARCH_ENABLED=false): the call cannot succeed until an operator
// enables the index, so it is a configuration state, not a transient failure.
// Use errors.Is to present a calm "search is turned off" state rather than
// retrying.
var ErrFailedPrecondition = errors.New("failed precondition")

// ErrUnauthenticated wraps connect.CodeUnauthenticated responses — the
// server requires OIDC or named machine credentials and the request carried
// no valid credential. Configure the client with WithAuthToken.
var ErrUnauthenticated = errors.New("unauthenticated")

// Lantern is a Connect-Go-backed client for the Lantern graph service.
// Construct one via NewLantern; share it across goroutines.
type Lantern struct {
	client            graphv1connect.LanternServiceClient
	replicationClient graphv1connect.LanternReplicationServiceClient
	changeClient      graphv1connect.LanternChangeServiceClient
	opts              options
	httpClient        *http.Client
	baseURL           string
	clock             func() time.Time
	receiptIDs        receiptIdentitySource

	// contribIDs mints the per-call ContribID idempotency keys when
	// WithIdempotentAdds is set (#588). It is always non-nil after
	// NewLantern (seeded with a per-client random nonce) but only consulted
	// on the additive write surface when l.opts.idempotentAdds is set. See
	// nextContribIDs in edge.go.
	contribIDs *contribid.Generator
}

// NewLantern dials the Lantern server at baseURL and returns a
// connected client. baseURL must include the scheme: "http://host:port"
// for h2c (matches the Lantern primary listener default) or
// "https://host[:port]" for TLS. A trailing slash is stripped
// defensively; an empty string or schemeless input is rejected.
//
// Override the default h2c http.Client via WithHTTPClient — for TLS,
// supply an http.Transport with TLSClientConfig and HTTP2 enabled in Protocols.
func NewLantern(baseURL string, opts ...Option) (*Lantern, error) {
	if baseURL == "" {
		return nil, errors.New("client: NewLantern requires a base URL with scheme")
	}
	if !strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://") {
		return nil, fmt.Errorf("client: NewLantern baseURL must start with http:// or https://; got %q", baseURL)
	}
	baseURL = strings.TrimRight(baseURL, "/")

	o := options{batchChunkSize: defaultBatchChunkSize}
	for _, apply := range opts {
		apply(&o)
	}
	if o.httpClient == nil {
		o.httpClient = defaultH2CClient()
	}

	l := &Lantern{
		client:            graphv1connect.NewLanternServiceClient(o.httpClient, baseURL, o.clientOptions...),
		replicationClient: graphv1connect.NewLanternReplicationServiceClient(o.httpClient, baseURL, o.clientOptions...),
		changeClient:      graphv1connect.NewLanternChangeServiceClient(o.httpClient, baseURL, o.clientOptions...),
		opts:              o,
		httpClient:        o.httpClient,
		baseURL:           baseURL,
		clock:             time.Now,
		receiptIDs:        defaultReceiptIdentitySource(),
	}
	// A per-client random nonce namespaces this client's ContribIDs so two
	// processes (or two NewLantern calls) never collide their idempotency
	// keys. Only consulted when WithIdempotentAdds is set, but seeded
	// unconditionally so the generator is always valid.
	gen, err := contribid.New()
	if err != nil {
		return nil, err
	}
	l.contribIDs = gen
	return l, nil
}

func (l *Lantern) now() time.Time {
	if l != nil && l.clock != nil {
		return l.clock()
	}
	return time.Now()
}

// Close releases any idle HTTP/2 connections the SDK is holding. The
// underlying http.Client manages its own connection pool, so Close is
// best-effort and noop-safe to call multiple times.
func (l *Lantern) Close() error {
	if l.httpClient != nil {
		l.httpClient.CloseIdleConnections()
	}
	return nil
}

// applyTimeout returns ctx with the default timeout applied when the caller
// did not already set a deadline. The returned cancel is always safe to call
// (no-op when no timeout was applied).
func (l *Lantern) applyTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if l.opts.defaultTimeout <= 0 {
		return ctx, func() {}
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, l.opts.defaultTimeout)
}

// unary is the forwarding helper every *Lantern RPC method uses. It boxes
// req via connect.NewRequest, runs the typed Connect-Go method, lifts
// errors through wrapConnectErr so the SDK sentinels (ErrNotFound, etc.)
// match, and returns the unwrapped response.
//
// When WithRetry is armed (#849) and the request is replay-eligible
// (replay.AllowsRequest — the code-enforced matrix), the call is driven
// through the policy's bounded backoff loop. The request message is
// built once and re-sent verbatim. Plain Add and Delete are ineligible
// even if a ContribID is present: response loss may hide an applied
// mutation and an intervening Delete removes Add's deduplication key.
//
// Callers are responsible for applyTimeout — unary leaves ctx alone so
// batch helpers can drive a single outer deadline across multiple
// chunks.
func unary[Req, Resp any](
	ctx context.Context,
	l *Lantern,
	req *Req,
	fn func(context.Context, *connect.Request[Req]) (*connect.Response[Resp], error),
) (*Resp, error) {
	do := func() (*Resp, error) { return unaryOnce(ctx, req, fn) }
	if l == nil || l.opts.retry == nil || !replay.AllowsRequest(req) {
		return do()
	}
	var out *Resp
	err := l.opts.retry.Run(ctx, func() error {
		r, e := do()
		if e == nil {
			out = r
		}
		return e
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func unaryOnce[Req, Resp any](
	ctx context.Context,
	req *Req,
	fn func(context.Context, *connect.Request[Req]) (*connect.Response[Resp], error),
) (*Resp, error) {
	resp, err := fn(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, wrapConnectErr(err)
	}
	return resp.Msg, nil
}

// wrapConnectErr lifts a *connect.Error into a joined error that
// satisfies errors.Is against the matching SDK sentinel (ErrNotFound /
// ErrInvalidArgument / ErrResourceExhausted / ErrUnavailable /
// ErrFailedPrecondition) while preserving the original *connect.Error for
// callers that need connect.CodeOf or the per-error metadata. Non-Connect
// errors pass through unchanged.
func wrapConnectErr(err error) error {
	if err == nil {
		return nil
	}
	switch connect.CodeOf(err) {
	case connect.CodeNotFound:
		return errors.Join(ErrNotFound, err)
	case connect.CodeInvalidArgument:
		if SearchFailureReason(err) == SearchErrorReasonCursorInvalid {
			return errors.Join(ErrInvalidArgument, ErrSearchCursorInvalid, err)
		}
		return errors.Join(ErrInvalidArgument, err)
	case connect.CodeResourceExhausted:
		switch SearchFailureReason(err) {
		case SearchErrorReasonWorkBudget:
			return errors.Join(ErrResourceExhausted, ErrSearchWorkBudget, err)
		case SearchErrorReasonAdmission:
			return errors.Join(ErrResourceExhausted, ErrSearchAdmission, err)
		case SearchErrorReasonIndexBudget:
			return errors.Join(ErrResourceExhausted, ErrSearchIndexBudget, err)
		default:
			return errors.Join(ErrResourceExhausted, err)
		}
	case connect.CodeUnavailable:
		return errors.Join(ErrUnavailable, err)
	case connect.CodeFailedPrecondition:
		switch SearchFailureReason(err) {
		case SearchErrorReasonDisabled:
			return errors.Join(ErrFailedPrecondition, ErrSearchDisabled, err)
		case SearchErrorReasonPositionsDisabled:
			return errors.Join(ErrFailedPrecondition, ErrSearchPositionsDisabled, err)
		case SearchErrorReasonIndexIncomplete:
			return errors.Join(ErrFailedPrecondition, ErrSearchIndexIncomplete, err)
		default:
			return errors.Join(ErrFailedPrecondition, err)
		}
	case connect.CodeUnauthenticated:
		return errors.Join(ErrUnauthenticated, err)
	case connect.CodeAborted:
		if SearchFailureReason(err) == SearchErrorReasonCursorStale {
			return errors.Join(ErrSearchCursorStale, err)
		}
	}
	return err
}
