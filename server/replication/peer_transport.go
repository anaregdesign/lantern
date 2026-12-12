package replication

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

// PeerTransport binds a certified workload client to current membership.
// Workload TLS and request admission remain owned by that client.
type PeerTransport struct {
	client                   *http.Client
	approvedOrigin           func(string) bool
	maxMutationResponseBytes int
	activeMutationFrames     *peerMutationReceiveBudget
	mutationWire             *peerMutationWireBudget
	resume                   *nativeResumeTransport
}

// NewVerifiedPeerTransportWithResume adds a procedure-scoped duplex client and
// the per-capture scratch limit. Signed capability status selects its use.
func NewVerifiedPeerTransportWithResume(client, resume *http.Client, approvedOrigin func(string) bool, maxResumeBytes uint64, maxResponseBytes int) (*PeerTransport, error) {
	transport, err := NewVerifiedPeerTransportWithMutationLimit(client, approvedOrigin, maxResponseBytes)
	if err != nil {
		return nil, err
	}
	if resume == nil || resume.Transport == nil || maxResumeBytes == 0 || maxResponseBytes <= 0 {
		return nil, errors.New("native Resume requires owned HTTP/2 transport and finite capture and response capacity")
	}
	// Pump and AntiEntropy share bounded capture space until the request
	// half-closes. Live responses do not retain a sender-side spool.
	transport.resume = &nativeResumeTransport{
		client: resume, maxBytes: maxResumeBytes, responseBytes: maxResponseBytes,
		activeMutationFrames: transport.activeMutationFrames, mutationWire: transport.mutationWire, captures: make(chan struct{}, 2),
	}
	return transport, nil
}

// NewVerifiedPeerTransport binds an already-certified workload HTTP client to
// current operator membership. It never attaches a public credential or turns
// an arbitrary resolved address into an eligible peer.
func NewVerifiedPeerTransport(client *http.Client, approvedOrigin func(string) bool) (*PeerTransport, error) {
	return NewVerifiedPeerTransportWithMutationLimit(client, approvedOrigin, 0)
}

// NewVerifiedPeerTransportWithMutationLimit binds the certified receive limit
// for full Mutation Subscribe responses. Zero leaves those responses uncapped.
func NewVerifiedPeerTransportWithMutationLimit(client *http.Client, approvedOrigin func(string) bool, maxResponseBytes int) (*PeerTransport, error) {
	if client == nil || client.Transport == nil || approvedOrigin == nil {
		return nil, errors.New("verified peer transport requires owned client and current membership")
	}
	if maxResponseBytes < 0 {
		return nil, errors.New("verified peer mutation response limit must be zero or positive")
	}
	return &PeerTransport{
		client: client, approvedOrigin: approvedOrigin, maxMutationResponseBytes: maxResponseBytes,
		activeMutationFrames: newPeerMutationReceiveBudget(maxResponseBytes),
		mutationWire:         newPeerMutationWireBudget(maxResponseBytes),
	}, nil
}

type peerStatusScope struct {
	origin        hlc.NodeID
	responderOnly bool
}

// peerStatusObservation keeps the scoped frontier and metadata, not the
// decoded protobuf or any backing from its Origin vector.
type peerStatusObservation struct {
	namespace         string
	searchFingerprint string
	snapshotFormat    pb.SnapshotFormat
	selfOrigin        hlc.NodeID
	hasSelfOrigin     bool
	scopedSeq         uint64
	scopedFound       bool
	scopedDuplicate   bool
	originsEmpty      bool
	resume            nativeResumeCapability
}

func projectPeerStatus(msg *pb.PeerStatusResponse, scope peerStatusScope) peerStatusObservation {
	rows := msg.GetOrigins()
	status := peerStatusObservation{
		namespace:         msg.GetNamespaceFormat(),
		searchFingerprint: msg.GetSearchConfigFingerprint(),
		snapshotFormat:    msg.GetRequiredSnapshotFormat(),
		originsEmpty:      len(rows) == 0,
	}
	if limits := msg.GetNativeResume(); limits != nil {
		status.resume = nativeResumeCapability{
			present: true, maxFrameBytes: limits.GetMaxFrameBytes(), maxOrigins: limits.GetMaxOrigins(),
		}
	}
	self := msg.GetSelfOrigin()
	if len(self) != len(status.selfOrigin) || hlc.NodeID(self) == (hlc.NodeID{}) {
		return status
	}
	status.selfOrigin, status.hasSelfOrigin = hlc.NodeID(self), true
	origin := scope.origin
	if scope.responderOnly {
		origin = status.selfOrigin
	}
	if origin == (hlc.NodeID{}) {
		return status
	}
	for _, row := range rows {
		if !bytes.Equal(row.GetOrigin(), origin[:]) {
			continue
		}
		if status.scopedFound {
			status.scopedDuplicate = true
			break
		}
		status.scopedSeq, status.scopedFound = row.GetLastSeq(), true
	}
	return status
}

// Fits the durable inline diagnostic vector (128 rows of at most 68 bytes)
// and its status metadata, independently of the configured mutation limit.
const peerStatusInlineResponseLimit = 16 << 10

type peerStatusClient struct {
	client *http.Client
	limit  int
}

func (c peerStatusClient) Do(request *http.Request) (*http.Response, error) {
	response, err := c.client.Do(request)
	if err == nil {
		// Connect can drain past its message limit to find EOF. Bound that
		// read as well, without taking Close away from the workload body.
		response.Body = http.MaxBytesReader(nil, response.Body, int64(c.limit))
	}
	return response, err
}

// peerStatus probes the same origin the workflow can use for follow-up. The
// owned workload client retains the original TLS admission through the unary
// response. Only an unsigned peer uses the standalone client and URL policy.
func (t *PeerTransport) peerStatus(ctx context.Context, addr string, standalone *http.Client, namespace string, scope peerStatusScope) (string, peerStatusObservation, error) {
	baseURL, err := peerURL(addr, t)
	if err != nil {
		return "", peerStatusObservation{}, err
	}
	var client connect.HTTPClient = standalone
	var options []connect.ClientOption
	if t != nil {
		client = peerStatusClient{client: t.client, limit: peerStatusInlineResponseLimit}
		options = append(options, connect.WithReadMaxBytes(peerStatusInlineResponseLimit))
	}
	request := &pb.PeerStatusRequest{NamespaceFormat: namespace}
	switch {
	case scope.responderOnly:
		request.OriginScope = &pb.PeerStatusRequest_ResponderOriginOnly{ResponderOriginOnly: true}
	case scope.origin != (hlc.NodeID{}):
		request.OriginScope = &pb.PeerStatusRequest_Origin{Origin: scope.origin[:]}
	}
	response, err := graphv1connect.NewLanternReplicationServiceClient(client, baseURL, options...).PeerStatus(ctx, connect.NewRequest(request))
	if err != nil {
		return "", peerStatusObservation{}, err
	}
	status := projectPeerStatus(response.Msg, scope)
	if t != nil && request.GetOriginScope() != nil {
		rows := len(response.Msg.GetOrigins())
		if !status.hasSelfOrigin || rows > 1 || (rows == 1 && (!status.scopedFound || status.scopedSeq == 0)) {
			return "", peerStatusObservation{}, connect.NewError(connect.CodeFailedPrecondition, errors.New("peer did not return the requested Origin point"))
		}
	}
	return baseURL, status, nil
}

type peerSubscribeRequest struct {
	namespace      string
	fromOrigins    map[string]uint64
	fromLocalSeq   uint64
	acceptReceipts bool
	tailToken      string
	finiteTail     bool
}

// baseURL is the resolved responder from PeerStatus or Snapshot. The workload
// client checks membership at send time without re-resolving the responder.
func (t *PeerTransport) subscribe(ctx context.Context, baseURL string, standalone *http.Client, input peerSubscribeRequest) (ordinaryMutationStream, error) {
	var client connect.HTTPClient = standalone
	var codec *peerMutationCodec
	var wire *peerMutationWireReceive
	var options []connect.ClientOption
	if t != nil {
		wire = &peerMutationWireReceive{client: t.client, budget: t.mutationWire, frameBytes: uint64(t.maxMutationResponseBytes)}
		client = wire
		if t.maxMutationResponseBytes > 0 {
			codec = &peerMutationCodec{budget: t.activeMutationFrames}
			options = append(options, connect.WithReadMaxBytes(t.maxMutationResponseBytes), connect.WithCodec(codec))
		}
	}
	request := connect.NewRequest(&pb.SubscribeRequest{
		NamespaceFormat:        input.namespace,
		FromSeqPerOrigin:       input.fromOrigins,
		FromLocalSeq:           input.fromLocalSeq,
		AcceptGraphMutations:   true,
		AcceptReceiptEnvelopes: input.acceptReceipts,
	})
	switch {
	case input.finiteTail:
		request.Header().Set(snapshotTailHeader, rpcwire.SnapshotTailFinitePrefix+input.tailToken)
	case input.tailToken != "":
		request.Header().Set(snapshotTailHeader, input.tailToken)
	}
	stream, err := graphv1connect.NewLanternReplicationServiceClient(client, baseURL, options...).Subscribe(ctx, request)
	return ordinaryMutationStream{stream: stream, ctx: ctx, codec: codec, wire: wire}, err
}

type ordinaryMutationStream struct {
	stream *connect.ServerStreamForClient[pb.SubscribeResponse]
	ctx    context.Context
	codec  *peerMutationCodec
	wire   *peerMutationWireReceive
}

func (s ordinaryMutationStream) receiveMutation(ctx context.Context, consume func(context.Context, *pb.Mutation) error) (error, error) {
	if s.codec != nil {
		conn, err := s.stream.Conn()
		if err != nil {
			return peerMutationReceiveError(s.ctx, err), nil
		}
		// Both full-mutation protocols carry Mutation in field 1. Decode
		// the mutation-only envelope so an unrelated identity map cannot
		// allocate, and keep the message out of ServerStream.Msg.
		var response pb.SubscribeWithResumeResponse
		err = conn.Receive(&response)
		s.wire.release()
		if err != nil {
			return peerMutationReceiveError(s.ctx, err), nil
		}
		return consumePeerMutation(&response, s.codec, s.wire.applicationContext(ctx), consume)
	}
	if s.stream.Receive() {
		return nil, consume(s.wire.applicationContext(ctx), s.stream.Msg().GetMutation())
	}
	if err := s.stream.Err(); err != nil {
		return peerMutationReceiveError(s.ctx, err), nil
	}
	return peerMutationReceiveError(s.ctx, io.EOF), nil
}

func (s ordinaryMutationStream) close() error { return s.stream.Close() }

func (s ordinaryMutationStream) ResponseHeader() http.Header { return s.stream.ResponseHeader() }

func (s ordinaryMutationStream) snapshotTailThrough() (uint64, bool) {
	return snapshotTailSequence(s.stream.ResponseHeader().Values(rpcwire.SnapshotTailThroughHeader))
}

func (s ordinaryMutationStream) snapshotTailCompletion() (uint64, bool) {
	return snapshotTailSequence(s.stream.ResponseTrailer().Values(rpcwire.SnapshotTailCompleteTrailer))
}

func snapshotTailSequence(values []string) (uint64, bool) {
	if len(values) != 1 {
		return 0, false
	}
	seq, err := strconv.ParseUint(values[0], 10, 64)
	return seq, err == nil && strconv.FormatUint(seq, 10) == values[0]
}

func validatePeerDNSName(name string) error {
	if len(name) > 253 || name == "" || net.ParseIP(name) != nil {
		return errors.New("expected a nonempty DNS hostname, not an IP address")
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return errors.New("invalid DNS hostname label")
		}
		for _, ch := range label {
			if (ch < 'a' || ch > 'z') && (ch < 'A' || ch > 'Z') &&
				(ch < '0' || ch > '9') && ch != '-' {
				return errors.New("invalid DNS hostname character")
			}
		}
	}
	return nil
}

func validatePeerPort(port string) error {
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return errors.New("port must be a decimal integer from 1 to 65535")
	}
	return nil
}

func parsePeerOrigin(peer string) (*url.URL, error) {
	if !strings.HasPrefix(peer, "https://") {
		return nil, errors.New("workload peers must use explicit https:// URLs")
	}
	u, err := url.Parse(peer)
	if err != nil || u == nil || u.Scheme != "https" || u.Host == "" ||
		u.User != nil || u.Path != "" || u.RawPath != "" || u.RawQuery != "" ||
		u.Fragment != "" || u.Opaque != "" || u.ForceQuery {
		return nil, errors.New("expected an HTTPS host:port without credentials, path, query or fragment")
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil || host == "" {
		return nil, errors.New("expected an HTTPS host:port")
	}
	if err := validatePeerPort(port); err != nil {
		return nil, err
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			return nil, errors.New("scoped IP addresses are not valid peer identities")
		}
	} else if err := validatePeerDNSName(host); err != nil {
		return nil, err
	}
	return u, nil
}

var errUnapprovedWorkloadPeerOrigin = errors.New("unapproved workload peer origin")

// BaseURL admits only strict HTTPS origins in current operator membership.
func (t *PeerTransport) BaseURL(addr string) (string, error) {
	if t == nil || t.approvedOrigin == nil {
		return "", errUnapprovedWorkloadPeerOrigin
	}
	if _, err := parsePeerOrigin(addr); err != nil || !t.approvedOrigin(addr) {
		return "", errUnapprovedWorkloadPeerOrigin
	}
	return addr, nil
}
