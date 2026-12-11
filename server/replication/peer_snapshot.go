package replication

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"google.golang.org/protobuf/proto"
)

// PeerSnapshotReceiver owns the outbound Snapshot slot shared by a runtime's
// Pump and anti-entropy workers. Format validation and publication belong to
// the selected installer, including its separate direct-install admission.
type PeerSnapshotReceiver struct {
	installer SnapshotInstaller
	coverage  *historycoverage.Verified
	active    atomic.Bool
}

// NewPeerSnapshotReceiver binds the selected installer to one receive slot.
func NewPeerSnapshotReceiver(installer SnapshotInstaller) *PeerSnapshotReceiver {
	return NewPeerSnapshotReceiverWithLiveCoverage(installer, nil)
}

// NewPeerSnapshotReceiverWithLiveCoverage requires live Snapshot evidence
// under the same immutable certificate selected by the native runtime.
func NewPeerSnapshotReceiverWithLiveCoverage(installer SnapshotInstaller, coverage *historycoverage.Verified) *PeerSnapshotReceiver {
	return &PeerSnapshotReceiver{installer: installer, coverage: coverage}
}

func peerLiveSnapshotCoverage(installer SnapshotInstaller) *historycoverage.Verified {
	if owner, ok := installer.(*PeerSnapshotReceiver); ok {
		return owner.coverage
	}
	return nil
}

func (s *PeerSnapshotReceiver) RequiredFormat() pb.SnapshotFormat {
	return s.installer.RequiredFormat()
}

func (s *PeerSnapshotReceiver) CompatibleFormat(format pb.SnapshotFormat) bool {
	return s.installer.CompatibleFormat(format)
}

func (s *PeerSnapshotReceiver) Install(ctx context.Context, stream SnapshotStream) (SnapshotInstallResult, error) {
	return s.installer.Install(ctx, stream)
}

type installedPeerSnapshot struct {
	SnapshotInstallResult
	baseURL string
	tail    string
	started time.Time
}

// receivePeerSnapshot keeps the response open through the caller's completion
// step. AntiEntropy carries the Snapshot context into its same-tick tail claim.
func receivePeerSnapshot(
	ctx context.Context, addr string, standalone *http.Client, transport *PeerTransport,
	namespace string, installer SnapshotInstaller, tailReservation string,
	afterInstall func(context.Context, installedPeerSnapshot) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	coverage := peerLiveSnapshotCoverage(installer)
	if owner, ok := installer.(*PeerSnapshotReceiver); ok {
		if !owner.active.CompareAndSwap(false, true) {
			return connect.NewError(connect.CodeResourceExhausted, errors.New("peer Snapshot receive already in progress"))
		}
		// Release only after the response closes, including when completion
		// consumes the native tail or returns an error.
		defer owner.active.Store(false)
		installer = owner.installer
	}
	ctx, open, err := transport.openSnapshot(ctx, addr, standalone, namespace, installer, tailReservation, coverage)
	if err != nil {
		return err
	}
	defer func() { _ = open.close() }()
	if coverage != nil {
		verification := ctx.Value(liveSnapshotVerificationKey{}).(*liveSnapshotVerification)
		defer verification.sealed.Store(nil)
	}

	started := time.Now()
	result, err := installSnapshot(ctx, installer, open.stream)
	if err != nil {
		return err
	}
	if coverage != nil {
		if _, _, err := LiveSnapshotVerification(ctx); err != nil {
			return err
		}
	}
	return afterInstall(ctx, installedPeerSnapshot{SnapshotInstallResult: result, baseURL: open.baseURL, tail: open.tail.token, started: started})
}

type openedPeerSnapshot struct {
	stream  SnapshotStream
	tail    *snapshotTailStream
	close   func() error
	baseURL string
}

// openSnapshot returns the request's original response-admission context for
// both installation and completion on this exact responder.
func (t *PeerTransport) openSnapshot(
	ctx context.Context, addr string, standalone *http.Client, namespace string,
	installer SnapshotInstaller, tailReservation string, coverage *historycoverage.Verified,
) (context.Context, openedPeerSnapshot, error) {
	baseURL, err := peerURL(addr, t)
	if err != nil {
		return ctx, openedPeerSnapshot{}, err
	}
	client := standalone
	native := t != nil
	if native {
		client = t.client
	}
	ctx, admittedClient := snapshotRequestContext(ctx, client, native)
	format := requiredSnapshotFormat(installer)
	graphOriginsAllowed := native && namespace != "" && format == pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1 &&
		(tailReservation == rpcwire.SnapshotTailReserveLive || tailReservation == rpcwire.SnapshotTailReserveFinite)
	cli, limits, err := newSnapshotClient(admittedClient, baseURL, installer, graphOriginsAllowed)
	if err != nil {
		return ctx, openedPeerSnapshot{}, err
	}
	receiptOrigins := native && namespace != "" && tailReservation != "" &&
		format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT && limits.ReceiptOriginSection
	graphOrigins := graphOriginsAllowed && limits.GraphOriginSection
	if coverage != nil && (!native || !receiptOrigins && !graphOrigins ||
		tailReservation != rpcwire.SnapshotTailReserveLive && tailReservation != rpcwire.SnapshotTailReserveFinite) {
		return ctx, openedPeerSnapshot{}, liveSnapshotRefused("counted live Snapshot and reserved tail are required")
	}
	if graphOrigins {
		ctx = context.WithValue(ctx, graphSnapshotOriginRequestKey{}, true)
	}
	request := connect.NewRequest(&pb.SnapshotRequest{
		RequiredFormat:       format,
		NamespaceFormat:      namespace,
		MaxFrameBytes:        uint32(min(uint64(limits.MaxFrameBytes), uint64(math.MaxUint32))),
		ReceiptOriginSection: receiptOrigins,
		GraphOriginSection:   graphOrigins,
	})
	if tailReservation != "" {
		request.Header().Set(snapshotTailHeader, tailReservation)
	}
	stream, err := cli.Snapshot(ctx, request)
	if err != nil {
		return ctx, openedPeerSnapshot{}, err
	}
	tail := &snapshotTailStream{stream: stream, require: tailReservation != ""}
	namespaced := &namespaceSnapshotStream{
		stream: tail, format: namespace, receiptOriginSection: receiptOrigins, graphOriginSection: graphOrigins,
	}
	ctx, verifiedStream := wrapLiveSnapshotStream(ctx, coverage, limits.MaxFrameBytes, namespaced, tail, stream.ResponseTrailer)
	return ctx, openedPeerSnapshot{stream: verifiedStream, tail: tail, close: stream.Close, baseURL: baseURL}, nil
}

func newSnapshotClient(
	httpClient connect.HTTPClient,
	baseURL string,
	installer SnapshotInstaller,
	graphOriginsAllowed bool,
) (graphv1connect.LanternReplicationServiceClient, SnapshotTransportLimits, error) {
	limits, bounded, err := snapshotTransportLimitsFor(installer)
	if err != nil {
		return nil, SnapshotTransportLimits{}, err
	}
	options := make([]connect.ClientOption, 0, 2)
	if bounded {
		options = append(
			options,
			connect.WithReadMaxBytes(limits.MaxFrameBytes),
			connect.WithCodec(&boundedSnapshotProtoCodec{
				remaining: limits.MaxStreamBytes, graphOrigin: graphOriginsAllowed && limits.GraphOriginSection,
			}),
		)
	}
	return graphv1connect.NewLanternReplicationServiceClient(
		httpClient,
		baseURL,
		options...,
	), limits, nil
}

type boundedSnapshotProtoCodec struct {
	mu          sync.Mutex
	remaining   uint64
	graphOrigin bool
}

func (*boundedSnapshotProtoCodec) Name() string { return "proto" }

func (*boundedSnapshotProtoCodec) Marshal(message any) ([]byte, error) {
	value, ok := message.(proto.Message)
	if !ok {
		return nil, fmt.Errorf("snapshot transport: %T is not a protobuf message", message)
	}
	return proto.Marshal(value)
}

func (c *boundedSnapshotProtoCodec) Unmarshal(data []byte, message any) error {
	value, ok := message.(proto.Message)
	if !ok {
		return fmt.Errorf("snapshot transport: %T is not a protobuf message", message)
	}
	size := uint64(len(data))
	c.mu.Lock()
	if size > c.remaining {
		remaining := c.remaining
		c.mu.Unlock()
		return fmt.Errorf(
			"snapshot transport: decompressed payload size %d exceeds remaining stream budget %d",
			size,
			remaining,
		)
	}
	c.remaining -= size
	c.mu.Unlock()
	if err := proto.Unmarshal(data, value); err != nil {
		return err
	}
	if frame, ok := value.(*pb.SnapshotResponse); c.graphOrigin && ok {
		return validateGraphSnapshotOriginWire(data, frame)
	}
	return nil
}
